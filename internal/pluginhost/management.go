package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

const (
	managementBasePath          = "/v0/management"
	resourcePluginBasePath      = "/v0/resource/plugins"
	pluginResourceSessionCookie = "cpa_plugin_resource_session"
	legacyPluginRoutePrefix     = "/plugins"
)

type managementRouteRecord struct {
	registration uint64
	owner        *pluginOperationLease
	pluginID     string
	route        pluginapi.ManagementRoute
}

type resourceRouteRecord struct {
	owner    *pluginOperationLease
	pluginID string
	route    pluginapi.ResourceRoute
}

// RegisterManagementRoutes rebuilds the plugin-owned Management API and resource route tables.
func (h *Host) RegisterManagementRoutes(ctx context.Context, reserved map[string]struct{}) {
	if h == nil {
		return
	}

	h.mu.Lock()
	h.managementRebuildSeq++
	registration := h.managementRebuildSeq
	h.mu.Unlock()
	token := h.capturePublicationToken()
	nextRoutes := make(map[string]managementRouteRecord)
	nextResources := make(map[string]resourceRouteRecord)
	for _, record := range h.activeRecordsFromSnapshot(token.snapshot) {
		plugin := record.plugin.Capabilities.ManagementAPI
		if plugin == nil || h.isPluginFused(record.id) {
			continue
		}
		h.mu.Lock()
		if h.managementRebuildSeq != registration || h.Snapshot() != token.snapshot ||
			h.applyGeneration != token.applyGeneration {
			h.mu.Unlock()
			return
		}
		owner := h.pluginOperationLeaseLocked(record.id)
		h.mu.Unlock()
		resp, errRegister := h.callManagementRegistrar(ctx, record, plugin, owner)
		if errRegister != nil {
			log.Warnf("pluginhost: management registrar %s failed: %v", record.id, errRegister)
			continue
		}

		for _, item := range resp.Routes {
			method, path, okRoute := normalizeManagementRoute(item)
			if !okRoute {
				log.Warnf(
					"pluginhost: plugin %s declared invalid management route %s %s", record.id, item.Method, item.Path,
				)
				continue
			}
			if routeDeclaresLegacyMenuResource(method, item) {
				if !registerResourceRoute(nextResources, record.id, owner, resourceRouteFromManagementRoute(item)) {
					log.Warnf("pluginhost: plugin %s declared invalid resource route %s", record.id, item.Path)
				}
				continue
			}
			key := managementRouteKey(method, path)
			if managementRouteReserved(reserved, method, path) {
				log.Warnf(
					"pluginhost: plugin %s management route %s conflicts with an existing route and was skipped",
					record.id, key,
				)
				continue
			}
			if _, exists := nextRoutes[key]; exists {
				log.Warnf(
					"pluginhost: plugin %s management route %s conflicts with a higher-priority plugin and was skipped",
					record.id, key,
				)
				continue
			}
			item.Method = method
			item.Path = path
			nextRoutes[key] = managementRouteRecord{
				registration: registration, owner: owner,
				pluginID: record.id,
				route:    item,
			}
		}

		for _, item := range resp.Resources {
			if !registerResourceRoute(nextResources, record.id, owner, item) {
				log.Warnf("pluginhost: plugin %s declared invalid resource route %s", record.id, item.Path)
			}
		}
	}

	h.publicationMu.Lock()
	h.mu.Lock()
	if h.managementRebuildSeq != registration || !h.publicationTokenCurrentLocked(token) {
		h.mu.Unlock()
		h.publicationMu.Unlock()
		return
	}
	h.managementRoutes = nextRoutes
	h.resourceRoutes = nextResources
	h.mu.Unlock()
	h.publicationMu.Unlock()
}

func (h *Host) callManagementRegistrar(
	ctx context.Context,
	record capabilityRecord,
	plugin pluginapi.ManagementAPI,
	owner *pluginOperationLease,
) (resp pluginapi.ManagementRegistrationResponse, err error) {
	if h == nil || plugin == nil || h.isPluginFused(record.id) {
		return pluginapi.ManagementRegistrationResponse{}, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fuseCurrentPlugin(record.id, "ManagementAPI.RegisterManagement", recovered, owner)
			resp = pluginapi.ManagementRegistrationResponse{}
			err = fmt.Errorf("management registrar panic: %v", recovered)
		}
	}()
	return plugin.RegisterManagement(
		ctx, pluginapi.ManagementRegistrationRequest{
			Plugin:           record.meta,
			BasePath:         managementBasePath,
			ResourceBasePath: resourcePluginBasePath + "/" + record.id,
		},
	)
}

func managementRouteReserved(reserved map[string]struct{}, method, path string) bool {
	if _, ok := reserved[managementRouteKey(method, path)]; ok {
		return true
	}
	for key := range reserved {
		verb, pattern, ok := strings.Cut(key, " ")
		if !ok || verb != method || !strings.ContainsAny(pattern, ":*") {
			continue
		}
		remaining := path
		for pattern != "" && remaining != "" {
			part, rest, _ := strings.Cut(strings.TrimPrefix(pattern, "/"), "/")
			value, restValue, _ := strings.Cut(strings.TrimPrefix(remaining, "/"), "/")
			if strings.HasPrefix(part, "*") {
				return true
			}
			if part != value && !strings.HasPrefix(part, ":") {
				break
			}
			pattern, remaining = rest, restValue
		}
		if pattern == "" && remaining == "" {
			return true
		}
	}
	return false
}

func normalizeManagementRoute(item pluginapi.ManagementRoute) (string, string, bool) {
	if item.Handler == nil {
		return "", "", false
	}
	method := strings.ToUpper(strings.TrimSpace(item.Method))
	if method == "" {
		method = http.MethodGet
	}
	if strings.ContainsAny(method, " \t\r\n") {
		return "", "", false
	}

	path := strings.TrimSpace(item.Path)
	if path == "" {
		return "", "", false
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if strings.HasPrefix(path, managementBasePath+"/") {
		path = strings.TrimPrefix(path, managementBasePath)
	}
	path = strings.TrimRight(path, "/")
	if path == "" || !utf8.ValidString(path) || strings.ContainsAny(path, `:*%\;?#`) ||
		strings.Contains(path, "..") || strings.Contains(path, "//") || strings.Contains(path+"/", "/./") ||
		strings.ContainsFunc(path, unicode.IsSpace) || strings.ContainsFunc(path, unicode.IsControl) {
		return "", "", false
	}
	return method, managementBasePath + path, true
}

func routeDeclaresLegacyMenuResource(method string, item pluginapi.ManagementRoute) bool {
	return strings.EqualFold(strings.TrimSpace(method), http.MethodGet) && strings.TrimSpace(item.Menu) != ""
}

func resourceRouteFromManagementRoute(item pluginapi.ManagementRoute) pluginapi.ResourceRoute {
	return pluginapi.ResourceRoute{
		Path:        item.Path,
		Menu:        item.Menu,
		Description: item.Description,
		Handler:     item.Handler,
	}
}

func registerResourceRoute(
	routes map[string]resourceRouteRecord, pluginID string, owner *pluginOperationLease, item pluginapi.ResourceRoute,
) bool {
	path, okRoute := normalizeResourceRoute(pluginID, item)
	if !okRoute {
		return false
	}
	key := managementRouteKey(http.MethodGet, path)
	if _, exists := routes[key]; exists {
		log.Warnf(
			"pluginhost: plugin %s resource route %s conflicts with a higher-priority plugin and was skipped", pluginID,
			key,
		)
		return true
	}
	item.Path = path
	routes[key] = resourceRouteRecord{
		owner:    owner,
		pluginID: pluginID,
		route:    item,
	}
	return true
}

func normalizeResourceRoute(pluginID string, item pluginapi.ResourceRoute) (string, bool) {
	if item.Handler == nil {
		return "", false
	}
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return "", false
	}

	path := strings.TrimSpace(item.Path)
	if path == "" {
		return "", false
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	pluginBasePath := resourcePluginBasePath + "/" + pluginID
	if strings.HasPrefix(path, pluginBasePath+"/") {
		path = strings.TrimPrefix(path, pluginBasePath)
	} else if strings.HasPrefix(path, legacyPluginRoutePrefix+"/"+pluginID+"/") {
		path = strings.TrimPrefix(path, legacyPluginRoutePrefix+"/"+pluginID)
	}
	path = strings.TrimRight(path, "/")
	if path == "" {
		return "", false
	}

	fullPath := pluginBasePath + path
	if !strings.HasPrefix(fullPath, pluginBasePath+"/") {
		return "", false
	}
	if strings.ContainsAny(fullPath, " \t\r\n") || strings.Contains(fullPath, ":") || strings.Contains(
		fullPath, "*",
	) || strings.Contains(fullPath, "..") {
		return "", false
	}
	return fullPath, true
}

func managementRouteKey(method, path string) string {
	return strings.ToUpper(strings.TrimSpace(method)) + " " + strings.TrimSpace(path)
}

// ResolveManagementRoute pins the selected handler across authentication and request-body reads.
func (h *Host) ResolveManagementRoute(method, path string) http.HandlerFunc {
	if h == nil {
		return nil
	}
	key := managementRouteKey(method, path)
	h.mu.Lock()
	record, ok := h.managementRoutes[key]
	_, fused := h.fused[record.pluginID]
	h.mu.Unlock()
	if !ok || fused || record.route.Handler == nil {
		return nil
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method || r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		h.serveManagementRoute(w, r, key, record)
	}
}

// HasResourceRoute reports whether a plugin owns the exact browser resource route.
func (h *Host) HasResourceRoute(method, path string) bool {
	if h == nil || !strings.EqualFold(method, http.MethodGet) {
		return false
	}
	key := managementRouteKey(http.MethodGet, path)
	h.mu.Lock()
	record, okRoute := h.resourceRoutes[key]
	h.mu.Unlock()
	return okRoute && record.route.Handler != nil && !h.isPluginFused(record.pluginID)
}

func (h *Host) serveManagementRoute(w http.ResponseWriter, r *http.Request, key string, record managementRouteRecord) {
	var body []byte
	if r.Body != nil {
		bounded := http.MaxBytesReader(w, r.Body, maxPluginRequestBodyBytes)
		defer func() {
			if err := bounded.Close(); err != nil {
				log.WithError(err).Warn("pluginhost: failed to close plugin management request body")
			}
		}()
		var errRead error
		body, errRead = io.ReadAll(bounded)
		if errRead != nil {
			if _, tooLarge := errors.AsType[*http.MaxBytesError](errRead); tooLarge {
				http.Error(w, "plugin management request body too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "failed to read plugin management request body", http.StatusBadRequest)
			}
			return
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))

	h.mu.Lock()
	current, ok := h.managementRoutes[key]
	_, fused := h.fused[record.pluginID]
	valid := ok && !fused && current.registration == record.registration &&
		h.pluginOperationTokenCurrent(pluginOperationToken{pluginID: record.pluginID, lease: record.owner})
	h.mu.Unlock()
	if !valid {
		http.Error(w, "plugin management route changed", http.StatusConflict)
		return
	}
	resp, errHandle := h.callManagementHandler(
		r.Context(), record, pluginapi.ManagementRequest{
			Method:  r.Method,
			Path:    r.URL.Path,
			Headers: resourceRequestHeaders(r.Header),
			Query:   cloneValues(r.URL.Query()),
			Body:    bytes.Clone(body),
		},
	)
	if errHandle != nil {
		log.Warnf("pluginhost: management handler %s failed: %v", record.pluginID, errHandle)
		http.Error(w, "plugin management handler failed", http.StatusBadGateway)
		return
	}

	for keyHeader, values := range resp.Headers {
		for _, value := range values {
			w.Header().Add(keyHeader, value)
		}
	}
	statusCode := resp.StatusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	w.WriteHeader(statusCode)
	if _, errWrite := w.Write(resp.Body); errWrite != nil {
		log.Warnf("pluginhost: failed to write plugin management response: %v", errWrite)
	}
}

func resourceRequestHeaders(headers http.Header) http.Header {
	out := cloneHeader(headers)
	out.Del("Authorization")
	out.Del("X-Management-Key")
	out.Del("Set-Cookie")
	filterPluginResourceSessionCookie(out)
	return out
}

func filterPluginResourceSessionCookie(headers http.Header) {
	values := headers.Values("Cookie")
	if len(values) == 0 {
		return
	}
	headers.Del("Cookie")
	for _, value := range values {
		parts := strings.Split(value, ";")
		kept := make([]string, 0, len(parts))
		for _, part := range parts {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			name := trimmed
			if index := strings.Index(name, "="); index >= 0 {
				name = name[:index]
			}
			if name == pluginResourceSessionCookie {
				continue
			}
			kept = append(kept, trimmed)
		}
		if len(kept) > 0 {
			headers.Add("Cookie", strings.Join(kept, "; "))
		}
	}
}

// ServeResourceHTTP dispatches an authenticated browser-navigable resource request to a plugin route.
func (h *Host) ServeResourceHTTP(w http.ResponseWriter, r *http.Request) bool {
	if h == nil || w == nil || r == nil || r.URL == nil {
		return false
	}
	if !strings.EqualFold(r.Method, http.MethodGet) {
		return false
	}
	key := managementRouteKey(http.MethodGet, r.URL.Path)
	h.mu.Lock()
	record, okRoute := h.resourceRoutes[key]
	h.mu.Unlock()
	if !okRoute || record.route.Handler == nil || h.isPluginFused(record.pluginID) {
		return false
	}

	resp, errHandle := h.callResourceHandler(
		r.Context(), record, pluginapi.ManagementRequest{
			Method:  http.MethodGet,
			Path:    r.URL.Path,
			Headers: resourceRequestHeaders(r.Header),
			Query:   cloneValues(r.URL.Query()),
		},
	)
	if errHandle != nil {
		log.Warnf("pluginhost: resource handler %s failed: %v", record.pluginID, errHandle)
		http.Error(w, "plugin resource handler failed", http.StatusBadGateway)
		return true
	}

	for keyHeader, values := range resp.Headers {
		for _, value := range values {
			w.Header().Add(keyHeader, value)
		}
	}
	statusCode := resp.StatusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	w.WriteHeader(statusCode)
	if _, errWrite := w.Write(resp.Body); errWrite != nil {
		log.Warnf("pluginhost: failed to write plugin resource response: %v", errWrite)
	}
	return true
}

func (h *Host) callManagementHandler(
	ctx context.Context,
	record managementRouteRecord,
	req pluginapi.ManagementRequest,
) (resp pluginapi.ManagementResponse, err error) {
	if h == nil || record.route.Handler == nil || h.isPluginFused(record.pluginID) {
		return pluginapi.ManagementResponse{}, errors.New("plugin route is no longer active")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fuseCurrentPlugin(record.pluginID, "ManagementHandler.HandleManagement", recovered, record.owner)
			resp = pluginapi.ManagementResponse{}
			err = fmt.Errorf("management handler panic: %v", recovered)
		}
	}()
	return record.route.Handler.HandleManagement(ctx, req)
}

func (h *Host) callResourceHandler(
	ctx context.Context,
	record resourceRouteRecord,
	req pluginapi.ManagementRequest,
) (resp pluginapi.ManagementResponse, err error) {
	if h == nil || record.route.Handler == nil || h.isPluginFused(record.pluginID) {
		return pluginapi.ManagementResponse{}, errors.New("plugin route is no longer active")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fuseCurrentPlugin(record.pluginID, "ResourceHandler.HandleManagement", recovered, record.owner)
			resp = pluginapi.ManagementResponse{}
			err = fmt.Errorf("resource handler panic: %v", recovered)
		}
	}()
	return record.route.Handler.HandleManagement(ctx, req)
}
