package executor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	vertexauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/vertex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

// VertexModelRoute chooses the endpoint and wire model for the selected credential.
func VertexModelRoute(
	cfg *config.Config, auth *cliproxyauth.Auth, req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) (model string, openAPI bool, err error) {
	parsed := thinking.ParseSuffix(strings.TrimSpace(req.Model))
	if auth == nil || isImagenModel(parsed.ModelName) {
		return req.Model, false, nil
	}
	requested := payloadRequestedModel(opts, req.Model)
	setting := vertexOAuthOpenAPISetting(cfg, auth, req.Model, requested)
	isImage := openAICompatImageEndpointPath(opts) != ""
	if isImage && setting == nil {
		return req.Model, false, nil
	}
	publisher, id := vertexOpenAPIModelParts(parsed.ModelName)
	if setting != nil {
		reject := func(message string) (string, bool, error) {
			return "", false, statusErr{
				code: http.StatusBadRequest, msg: message, requestScoped: true,
				dispatchPhase: cliproxyexecutor.DispatchPhaseNotSent,
			}
		}
		serviceAccount, _ := auth.Metadata["service_account"].(map[string]any)
		if len(serviceAccount) == 0 {
			return reject("Vertex OAuth route overrides require service account credentials")
		}
		if publisher == "" {
			return reject("invalid Vertex model resource for the configured endpoint")
		}
		if !*setting {
			if publisher != "google" {
				return reject("OpenAPI is disabled for this Vertex partner model")
			}
			if key, _ := vertexAPICreds(auth); key != "" {
				return reject("Vertex native route override requires service account authentication")
			}
			return thinking.PreserveRequestModelDecorations(id, req.Model), false, nil
		}
		if isImage {
			return reject("Vertex OpenAPI does not handle this image endpoint")
		}
	} else {
		if publisher == "" {
			return req.Model, false, nil
		}
		enabled, explicit := vertexOpenAPISetting(auth, req.Model, requested)
		if explicit && !enabled || !explicit && publisher == "google" {
			return req.Model, false, nil
		}
	}
	model = publisher + "/" + id
	if parsed.HasSuffix {
		model += "(" + parsed.RawSuffix + ")"
	}
	return model, true, nil
}

func vertexOpenAPIModelParts(model string) (publisher, id string) {
	publisher, id = "google", model
	parts := strings.Split(model, "/")
	switch len(parts) {
	case 1:
	case 2:
		publisher, id = parts[0], parts[1]
		if publisher == "models" {
			publisher = "google"
		} else if publisher == "publishers" {
			return "", ""
		}
	case 4:
		if parts[0] != "publishers" || parts[2] != "models" {
			return "", ""
		}
		publisher, id = parts[1], parts[3]
	default:
		return "", ""
	}
	if !validVertexResourcePart(publisher) || !validVertexResourcePart(id) {
		return "", ""
	}
	return strings.ToLower(publisher), id
}

func vertexOAuthOpenAPISetting(cfg *config.Config, auth *cliproxyauth.Auth, model, requested string) *bool {
	if cfg == nil || cfg.Home.Enabled || !strings.EqualFold(auth.Provider, "vertex") ||
		auth.AuthKind() == cliproxyauth.AuthKindAPIKey || strings.TrimSpace(auth.Attributes["api_key"]) != "" {
		return nil
	}
	if key, _ := auth.Metadata["api_key"].(string); strings.TrimSpace(key) != "" {
		return nil
	}
	requested = strings.TrimPrefix(requested, auth.Prefix+"/")
	alias := cliproxyauth.ConfiguredOAuthModelAlias(auth, cfg.OAuthModelAlias["vertex"], requested)
	if alias != nil && alias.OpenAPI != nil &&
		strings.EqualFold(model, thinking.PreserveRequestModelDecorations(alias.Name, requested)) {
		return alias.OpenAPI
	}
	match := func(actual, configured string) int {
		if strings.EqualFold(actual, configured) {
			return 1
		}
		if strings.EqualFold(thinking.ParseSuffix(actual).ModelName, configured) {
			return 0
		}
		return -1
	}
	var selected *bool
	best := -1
	for _, rule := range slices.Backward(cfg.OAuthSettings["vertex"]) {
		if rule.OpenAPI == nil || rule.Name == "" {
			continue
		}
		score := match(model, rule.Name)
		if score < 0 {
			continue
		}
		if rule.Alias != "" && !strings.EqualFold(rule.Alias, rule.Name) {
			aliasScore := match(requested, rule.Alias)
			if aliasScore < 0 {
				continue
			}
			score += 2 + 2*aliasScore
		}
		if score > best {
			selected, best = rule.OpenAPI, score
		}
	}
	return selected
}

func vertexOpenAPISetting(auth *cliproxyauth.Auth, model, requested string) (bool, bool) {
	var modelSettings []struct {
		Name, Alias string
		OpenAPI     *bool
	}
	if raw := auth.Attributes["vertex_model_openapi"]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &modelSettings); err != nil {
			return false, true
		}
	}
	resolved := thinking.ParseSuffix(model)
	requested = strings.TrimPrefix(requested, auth.Prefix+"/")
	original := thinking.ParseSuffix(requested)
	var selected *bool
	best := -1
	for _, rule := range modelSettings {
		name := thinking.ParseSuffix(rule.Name)
		if rule.OpenAPI == nil || name.ModelName != resolved.ModelName ||
			name.HasSuffix && name.RawSuffix != resolved.RawSuffix {
			continue
		}
		score := 0
		if name.HasSuffix {
			score++
		}
		if rule.Alias != "" && rule.Alias != rule.Name {
			alias := thinking.ParseSuffix(rule.Alias)
			if alias.ModelName != original.ModelName || alias.HasSuffix && alias.RawSuffix != original.RawSuffix {
				continue
			}
			score += 2
			if alias.HasSuffix {
				score++
			}
		}
		if score > best {
			selected, best = rule.OpenAPI, score
		}
	}
	if selected != nil {
		return *selected, true
	}
	if raw, exists := auth.Attributes["openapi"]; exists {
		enabled, err := strconv.ParseBool(strings.TrimSpace(raw))
		return enabled && err == nil, true
	}
	enabled, ok := auth.Metadata["openapi"].(bool)
	return enabled, ok
}

func validVertexResourcePart(part string) bool {
	return part != "" && part != "." && part != ".." && strings.IndexFunc(
		part, func(r rune) bool {
			return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || strings.ContainsRune(
				"-_.@", r,
			))
		},
	) == -1
}

func (e *GeminiVertexExecutor) vertexOpenAPIAuth(
	ctx context.Context,
	auth *cliproxyauth.Auth,
) (*cliproxyauth.Auth, error) {
	const endpointSuffix = "/endpoints/openapi"
	badRequest := func(message string) error { return statusErr{code: http.StatusBadRequest, msg: message} }
	key := strings.TrimSpace(auth.Attributes["api_key"])
	_, serviceAccount := auth.Metadata["service_account"]
	if key != "" && serviceAccount {
		return nil, badRequest("vertex OpenAPI requires a single credential type")
	}
	baseURL := strings.TrimSpace(auth.Attributes["base_url"])
	if serviceAccount && baseURL == "" {
		baseURL, _ = auth.Metadata["base_url"].(string)
		baseURL = strings.TrimSpace(baseURL)
	}
	override := strings.TrimSpace(auth.Attributes["openapi_location"])
	if override == "" && auth.Metadata["openapi_location"] != nil {
		var ok bool
		override, ok = auth.Metadata["openapi_location"].(string)
		if !ok {
			return nil, badRequest("vertex OpenAPI location must be a string")
		}
		override = strings.TrimSpace(override)
	}
	if override != "" {
		location, err := vertexauth.NormalizeLocation(override)
		if err != nil {
			return nil, badRequest(err.Error())
		}
		override = location
	}

	var endpoint *url.URL
	if baseURL != "" {
		var err error
		endpoint, err = url.Parse(baseURL)
		if err != nil || endpoint.Hostname() == "" || endpoint.Opaque != "" || endpoint.User != nil ||
			endpoint.Fragment != "" || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.RawPath != "" ||
			(endpoint.Scheme != "https" && endpoint.Scheme != "http") {
			return nil, badRequest("invalid Vertex OpenAPI base URL")
		}
	}
	if key == "" {
		project, location, serviceJSON, err := vertexCreds(auth)
		if err != nil {
			return nil, err
		}
		if !validVertexResourcePart(project) {
			return nil, badRequest("invalid Vertex project ID")
		}
		if endpoint != nil &&
			(endpoint.Scheme != "https" ||
				effectiveHTTPPort(endpoint) != "443" || !isVertexGoogleHost(endpoint.Hostname())) {
			return nil, badRequest("Vertex service accounts require a trusted Google Vertex endpoint")
		}
		if defaulted, _ := auth.Metadata["location_defaulted"].(bool); defaulted &&
			location == vertexauth.DefaultLocation {
			location = "global"
		}
		if override != "" {
			location = override
		}
		if endpoint != nil {
			path := strings.TrimRight(endpoint.Path, "/")
			versionPath := "/" + vertexAPIVersion
			if path != "" && path != versionPath {
				resourceProject, resourceLocation, pathOK := vertexOpenAPIResource(path)
				if !pathOK || !strings.HasPrefix(path, versionPath+"/projects/") || resourceProject != project {
					return nil, badRequest("invalid Vertex service account resource path")
				}
				if override == "" && resourceLocation != location {
					return nil, badRequest("Vertex resource location conflicts with credential location")
				}
			}
		}
		baseURL = vertexBaseURL(
			location,
		) + "/" + vertexAPIVersion + "/projects/" + project + "/locations/" + location + endpointSuffix
		key, err = vertexAccessToken(ctx, e.cfg, auth, serviceJSON)
		if err != nil {
			if ctx != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, statusErr{
				code:          http.StatusBadGateway,
				msg:           "Vertex access token exchange failed",
				requestScoped: true,
			}
		}
		if strings.TrimSpace(key) == "" {
			return nil, statusErr{code: http.StatusUnauthorized, msg: "missing Vertex access token"}
		}
	} else {
		if endpoint == nil || isVertexGoogleHost(endpoint.Hostname()) {
			return nil, badRequest("Vertex OpenAPI on Google requires a service account")
		}
		path := strings.TrimRight(endpoint.Path, "/")
		project, location, pathOK := vertexOpenAPIResource(path)
		if !pathOK {
			return nil, badRequest("invalid Vertex OpenAPI resource path")
		}
		switch {
		case project != "":
			if override != "" {
				location = override
			}
			path = path[:strings.Index(path, "/projects/")] + "/projects/" + project + "/locations/" + location
		case path == "":
			path = "/" + vertexAPIVersion
		default:
			path = strings.TrimSuffix(path, endpointSuffix)
		}
		endpoint.Path = path + endpointSuffix
		baseURL = endpoint.String()
	}

	// Preserve the selected credential index when passing the short-lived token to the compatibility executor.
	auth.EnsureIndex()
	selected := auth.Clone()
	if selected.Attributes == nil {
		selected.Attributes = make(map[string]string, 2)
	}
	selected.Attributes["base_url"], selected.Attributes["api_key"] = baseURL, key
	return selected, nil
}

func isVertexGoogleHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == "aiplatform.googleapis.com" || strings.HasSuffix(host, "-aiplatform.googleapis.com") ||
		strings.HasSuffix(host, ".aiplatform.googleapis.com") || isVertexMultiRegionHost(host)
}

func isVertexMultiRegionHost(host string) bool {
	return host == "aiplatform.us.rep.googleapis.com" || host == "aiplatform.eu.rep.googleapis.com"
}

func vertexOpenAPIResource(path string) (project, location string, valid bool) {
	for part := range strings.SplitSeq(strings.Trim(path, "/"), "/") {
		if part == "." || part == ".." {
			return "", "", false
		}
	}
	_, resource, found := strings.Cut(path, "/projects/")
	if !found {
		return "", "", true
	}
	fields := strings.Split(strings.TrimRight(resource, "/"), "/")
	if len(fields) < 3 || fields[1] != "locations" || !validVertexResourcePart(fields[0]) || fields[2] == "" {
		return "", "", false
	}
	location, err := vertexauth.NormalizeLocation(fields[2])
	if err != nil {
		return "", "", false
	}
	switch {
	case len(fields) == 3:
	case len(fields) == 5 && fields[3] == "endpoints" && fields[4] == "openapi":
	case len(fields) == 7 && fields[3] == "publishers" && fields[5] == "models" &&
		validVertexResourcePart(fields[4]) && validVertexResourcePart(fields[6]):
	default:
		return "", "", false
	}
	return fields[0], location, true
}
