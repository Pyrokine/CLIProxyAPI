package executor

import (
	"net/http"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/thinking"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
)

var antigravityVariantOrder = [...]string{"high", "medium", "xhigh", "low", "max", "minimal", "tiered"}

func antigravityFamily(model string) (family, variant string) {
	model = strings.ToLower(strings.TrimSpace(model))
	i := strings.LastIndexByte(model, '-')
	if !strings.HasPrefix(model, "gemini-") || i <= len("gemini-") || strings.HasSuffix(model[:i], "-tiered") {
		return "", ""
	}
	if slices.Contains(antigravityVariantOrder[:], model[i+1:]) {
		return model[:i], model[i+1:]
	}
	return "", ""
}

// A real bare model takes precedence over an inferred family. Keep its members as separate routes.
func antigravityModelFamilies(
	models []*registry.ModelInfo,
	auth *cliproxyauth.Auth,
	cfg *config.Config,
) []*registry.ModelInfo {
	var excluded []string
	var aliases []config.OAuthModelAlias
	if auth != nil {
		aliases = cliproxyauth.OAuthModelAliasesFromAttributes(auth.Attributes)
	}
	if cfg != nil {
		excluded = cfg.OAuthExcludedModels[antigravityAuthType]
		aliases = append(aliases, cfg.OAuthModelAlias[antigravityAuthType]...)
	}
	if auth != nil && strings.TrimSpace(auth.Attributes["excluded_models"]) != "" {
		excluded = strings.Split(auth.Attributes["excluded_models"], ",")
	}
	unavailable := func(id string) bool {
		return cfg != nil && !cfg.ModelCatalogModelEnabled(id) ||
			slices.ContainsFunc(
				excluded, func(pattern string) bool {
					return matchModelPattern(strings.ToLower(pattern), id)
				},
			)
	}
	claimed := make(map[string]bool, len(models))
	for _, alias := range aliases {
		claimed[strings.ToLower(strings.TrimSpace(alias.Alias))] = true
	}
	families := make(map[string]map[string]*registry.ModelInfo)
	for _, model := range models {
		if model == nil {
			continue
		}
		id := strings.ToLower(model.ID)
		claimed[id] = true
		family, variant := antigravityFamily(id)
		if family == "" || unavailable(id) || slices.ContainsFunc(
			aliases, func(entry config.OAuthModelAlias) bool {
				return !entry.Fork && strings.EqualFold(entry.Name, id) && !strings.EqualFold(entry.Alias, id)
			},
		) {
			continue
		}
		if families[family] == nil {
			families[family] = make(map[string]*registry.ModelInfo)
		}
		families[family][variant] = model
	}
	for family, variants := range families {
		if claimed[family] || unavailable(family) {
			continue
		}
		var levels []string
		for _, level := range []string{"minimal", "low", "medium", "high", "xhigh", "max"} {
			if variants[level] != nil {
				levels = append(levels, level)
			}
		}
		for _, level := range antigravityVariantOrder {
			member := variants[level]
			if member == nil {
				continue
			}
			alias := *member
			alias.ID, alias.DisplayName = family, family
			alias.Name, alias.CatalogName = member.ID, member.ID
			if len(levels) > 0 {
				alias.Thinking = &registry.ThinkingSupport{Levels: levels}
			}
			models = append(models, &alias)
			break
		}
	}
	return models
}

func resolveAntigravityModel(auth *cliproxyauth.Auth, req *core.Request, opts core.Options) error {
	if auth == nil || auth.ID == "" {
		return nil
	}
	if _, home := cliproxyauth.ResolvedHomeModelInfo(*req); home {
		return nil
	}
	base := strings.ToLower(thinking.ParseSuffix(req.Model).ModelName)
	prefix := strings.TrimSpace(auth.Prefix)
	if prefix != "" {
		prefix += "/"
		base = strings.TrimPrefix(base, strings.ToLower(prefix))
	}
	if !strings.HasPrefix(base, "gemini-") {
		return nil
	}
	if _, variant := antigravityFamily(base); variant != "" {
		return nil
	}
	catalog := registry.GetGlobalRegistry()
	info := catalog.GetModelInfoForClient(auth.ID, prefix+base)
	if info == nil && prefix != "" {
		prefix = ""
		info = catalog.GetModelInfoForClient(auth.ID, base)
	}
	if info == nil {
		return nil
	}
	if family, _ := antigravityFamily(info.CatalogName); family != base || info.Name != info.CatalogName {
		return nil
	}
	requested := thinking.ExtractReasoningEffort(req.Payload, opts.SourceFormat.String(), req.Model)
	if !slices.Contains(antigravityVariantOrder[:], requested) {
		requested = ""
	}
	for _, level := range append([]string{requested}, antigravityVariantOrder[:]...) {
		if level == "" {
			continue
		}
		id := base + "-" + level
		member := catalog.GetModelInfoForClient(auth.ID, prefix+id)
		if member == nil || member.CatalogName != "" && !strings.EqualFold(member.CatalogName, id) ||
			catalog.IsModelSuspendedForClient(auth.ID, member.ID) ||
			catalog.IsModelQuotaExceededForClient(auth.ID, member.ID) {
			continue
		}
		if requested != "" && requested != level && level != "tiered" {
			id += "(" + level + ")"
		}
		req.Model = thinking.PreserveRequestModelDecorations(id, req.Model)
		return nil
	}
	return statusErr{
		code:          http.StatusServiceUnavailable,
		msg:           "No available Antigravity variant for the selected model",
		requestScoped: true,
	}
}
