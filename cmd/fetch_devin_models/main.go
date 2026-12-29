// Command fetch_devin_models fetches and aggregates Devin model catalogs for offline inspection.
// The aggregate groups SWE-2 Lightning by model and lists its efforts; --raw keeps each upstream UID.
//
// Usage:
//
//	go run ./cmd/fetch_devin_models [flags]
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	authfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	devinauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/devin"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/httpwire"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	sdkauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	devinGetCliModelConfigsPath = "/exa.api_server_pb.ApiServerService/GetCliModelConfigs"
	devinDefaultUserAgent       = "connect-go/1.19.1 (go1.25.0)"
)

func init() {
	logging.SetupBaseLogger()
	log.SetLevel(log.InfoLevel)
}

type devinCatalogOutput struct {
	Devin []devinModelJSON `json:"devin"`
}

type devinModelJSON struct {
	ID                        string             `json:"id"`
	Object                    string             `json:"object"`
	Type                      string             `json:"type"`
	OwnedBy                   string             `json:"owned_by"`
	DisplayName               string             `json:"display_name"`
	ContextLength             int                `json:"context_length,omitempty"`
	MaxCompletionTokens       int                `json:"max_completion_tokens,omitempty"`
	SupportedInputModalities  []string           `json:"supportedInputModalities,omitempty"`
	SupportedOutputModalities []string           `json:"supportedOutputModalities,omitempty"`
	Thinking                  *devinThinkingJSON `json:"thinking,omitempty"`
}

type devinThinkingJSON struct {
	Levels []string `json:"levels,omitempty"`
}

type rawDevinModel struct {
	UID                 string
	Label               string
	EffortTier          string
	ContextLength       int
	MaxCompletionTokens int
	VendorID            uint64
	DisplayOption       uint64
	Multimodal          bool
	Disabled            bool
	IsRouter            bool
	HasHarness          bool
	OneMillionContext   bool
	hasFeatures         bool
}

type devinCredential struct {
	auth       *coreauth.Auth
	authIndex  string
	identity   string
	token      string
	baseURL    string
	deviceSeed string
}

type devinHTTPClientFactory func(*coreauth.Auth) *http.Client

//goland:noinspection DuplicatedCode
func main() {
	var authsDir string
	var configPath string
	var outputPath string
	var rawOutput bool
	var pretty bool

	flag.StringVar(&authsDir, "auths-dir", "", "Directory containing auth JSON files (overrides config auth-dir)")
	flag.StringVar(&configPath, "config", "", "Configure File Path")
	flag.StringVar(&outputPath, "output", "devin_models.json", "Output JSON file path")
	flag.BoolVar(&rawOutput, "raw", false, "Dump all raw model configurations without aggregation")
	flag.BoolVar(&pretty, "pretty", true, "Pretty-print the output JSON")
	flag.Parse()

	authsDirOverridden := false
	flag.Visit(
		func(f *flag.Flag) {
			if f.Name == "auths-dir" {
				authsDirOverridden = true
			}
		},
	)

	wd, err := os.Getwd()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: cannot get working directory: %v\n", err)
		os.Exit(1)
	}
	if strings.TrimSpace(configPath) == "" {
		configPath = filepath.Join(wd, "config.yaml")
	}
	cfg, err := config.LoadConfigOptional(configPath, false)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: failed to load config file %s: %v\n", configPath, err)
		os.Exit(1)
	}
	if cfg == nil {
		cfg = &config.Config{}
	}

	if !authsDirOverridden {
		authsDir = cfg.AuthDir
	} else if strings.TrimSpace(authsDir) != "" &&
		!strings.HasPrefix(strings.TrimSpace(authsDir), "~") &&
		!filepath.IsAbs(authsDir) {
		authsDir = filepath.Join(wd, authsDir)
	}
	if authsDir, err = util.ResolveAuthDir(authsDir); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: failed to resolve auth directory: %v\n", err)
		os.Exit(1)
	}
	if !filepath.IsAbs(outputPath) {
		outputPath = filepath.Join(wd, outputPath)
	}

	fmt.Printf("Scanning auth files in: %s\n", authsDir)
	fileStore := sdkauth.NewFileTokenStore()
	fileStore.SetBaseDir(authsDir)

	ctx := context.Background()
	authList, err := fileStore.List(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: failed to list auth files: %v\n", err)
		os.Exit(1)
	}
	credentials, err := enabledDevinCredentials(authList)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: failed to prepare Devin credentials: %v\n", err)
		os.Exit(1)
	}
	if len(credentials) == 0 {
		_, _ = fmt.Fprintf(os.Stderr, "error: no enabled devin auth found in %s\n", authsDir)
		os.Exit(1)
	}
	for _, credential := range credentials {
		fmt.Printf("Using auth: auth_index=%s identity=%s\n", credential.authIndex, credential.identity)
	}
	fmt.Println("Fetching Devin model catalogs from upstream...")

	clientFactory := func(auth *coreauth.Auth) *http.Client {
		return executor.NewProxyAwareHTTPClient(ctx, cfg, auth, 30*time.Second)
	}
	rawModels, err := fetchAllRawDevinModels(ctx, credentials, clientFactory)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: fetch failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Fetched %d raw model configs from %d enabled credentials.\n", len(rawModels), len(credentials))

	output := devinCatalogOutput{}
	if rawOutput {
		output.Devin = formatRawModels(rawModels)
	} else {
		output.Devin = aggregateModels(rawModels)
	}

	var encoded []byte
	if pretty {
		encoded, err = json.MarshalIndent(output, "", "  ")
	} else {
		encoded, err = json.Marshal(output)
	}
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: failed to encode JSON: %v\n", err)
		os.Exit(1)
	}
	if containsAnySecret(encoded, credentialSecrets(credentials)) {
		_, _ = fmt.Fprintln(os.Stderr, "error: encoded model catalog contains credential material")
		os.Exit(1)
	}
	if len(output.Devin) == 0 {
		_, _ = fmt.Fprintln(os.Stderr, "error: no Devin models to export")
		os.Exit(1)
	}
	if !rawOutput {
		if err = registry.ValidateDevinModelsJSON(encoded); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "error: invalid Devin catalog: %v\n", err)
			os.Exit(1)
		}
	}
	if err = os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: failed to create output directory: %v\n", err)
		os.Exit(1)
	}
	if err = os.WriteFile(outputPath, encoded, 0o644); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: failed to write output file: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Catalog written to: %s (%d models)\n", outputPath, len(output.Devin))
}

func enabledDevinCredentials(auths []*coreauth.Auth) ([]devinCredential, error) {
	credentials := make([]devinCredential, 0, len(auths))
	var credentialErrors []error
	for _, auth := range auths {
		if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled ||
			!strings.EqualFold(strings.TrimSpace(auth.Provider), "devin") {
			continue
		}
		identity := authfile.FileAuthDisplayName(auth.FileName, auth.ID, auth.Provider)
		authIndex := auth.EnsureIndex()
		token, baseURL, deviceSeed := devinauth.CredentialsFromAuth(auth)
		if token == "" {
			credentialErrors = append(
				credentialErrors,
				fmt.Errorf("auth_index=%s identity=%s: missing session token", authIndex, identity),
			)
			continue
		}
		credentials = append(
			credentials, devinCredential{
				auth:       auth,
				authIndex:  authIndex,
				identity:   identity,
				token:      token,
				baseURL:    baseURL,
				deviceSeed: deviceSeed,
			},
		)
	}
	if len(credentialErrors) > 0 {
		return nil, errors.Join(credentialErrors...)
	}
	slices.SortFunc(credentials, func(a, b devinCredential) int {
		return cmp.Or(cmp.Compare(a.authIndex, b.authIndex), cmp.Compare(a.identity, b.identity))
	})
	return credentials, nil
}

func fetchAllRawDevinModels(
	ctx context.Context,
	credentials []devinCredential,
	clientFactory devinHTTPClientFactory,
) ([]rawDevinModel, error) {
	allModels := make([]rawDevinModel, 0)
	fetchErrors := make([]error, 0)
	for _, credential := range credentials {
		var client *http.Client
		if clientFactory != nil {
			client = clientFactory(credential.auth)
		}
		models, err := fetchRawDevinModels(ctx, credential, client)
		if err != nil {
			fetchErrors = append(
				fetchErrors, fmt.Errorf(
					"auth_index=%s identity=%s: %w",
					credential.authIndex,
					credential.identity,
					err,
				),
			)
			continue
		}
		allModels = append(allModels, models...)
	}
	if len(fetchErrors) > 0 {
		return nil, errors.Join(fetchErrors...)
	}
	slices.SortStableFunc(allModels, func(a, b rawDevinModel) int {
		return cmp.Or(cmp.Compare(a.UID, b.UID), cmp.Compare(a.Label, b.Label))
	})
	return allModels, nil
}

func fetchRawDevinModels(
	ctx context.Context,
	credential devinCredential,
	client *http.Client,
) ([]rawDevinModel, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	endpoint, err := devinModelsURL(credential.baseURL)
	if err != nil {
		return nil, err
	}
	metadata := helps.BuildDevinClientMetadataBytes(credential.token, credential.deviceSeed, "")
	// Field 30 lists the model display options understood by the catalog reader.
	metadata = protowire.AppendTag(metadata, 30, protowire.BytesType)
	metadata = protowire.AppendBytes(metadata, []byte{3, 4, 6, 7, 8})
	requestBody := make([]byte, 0, len(metadata)+16)
	requestBody = protowire.AppendTag(requestBody, 1, protowire.BytesType)
	requestBody = protowire.AppendBytes(requestBody, metadata)

	req, err := http.NewRequestWithContext(fetchCtx, http.MethodPost, endpoint, bytes.NewReader(requestBody))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Basic "+credential.token+"-"+credential.token)
	req.Header.Set("Content-Type", "application/proto")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("User-Agent", devinDefaultUserAgent)
	if credential.auth != nil {
		util.ApplyCustomHeadersFromAttrs(req, credential.auth.Attributes)
	}
	if client == nil {
		return nil, errors.New("HTTP client is nil")
	}

	secrets := devinCredentialSecrets(credential)
	resp, err := client.Do(req)
	if err != nil {
		return nil, util.RedactRequestError(err, secrets...)
	}
	body, err := httpwire.ReadResponseBodyAndClose(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}
	if containsAnySecret(body, secrets) {
		return nil, errors.New("model response contains credential material")
	}
	return parseRawDevinModelsProto(body)
}

func devinModelsURL(baseURL string) (string, error) {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		baseURL = devinauth.DefaultServerURL
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("parse Devin base URL: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return "", errors.New("invalid Devin base URL")
	}
	u.Path = strings.TrimRight(u.Path, "/") + devinGetCliModelConfigsPath
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

type catalogField struct {
	number protowire.Number
	kind   protowire.Type
	value  uint64
	data   []byte
}

func scanCatalogFields(data []byte, consume func(catalogField) error) error {
	for len(data) != 0 {
		number, kind, size := protowire.ConsumeTag(data)
		if size < 0 {
			return protowire.ParseError(size)
		}
		data = data[size:]
		field := catalogField{number: number, kind: kind}
		switch kind {
		case protowire.BytesType:
			field.data, size = protowire.ConsumeBytes(data)
		case protowire.VarintType:
			field.value, size = protowire.ConsumeVarint(data)
		default:
			size = protowire.ConsumeFieldValue(number, kind, data)
		}
		if size < 0 {
			return fmt.Errorf("model catalog field %d: %w", number, protowire.ParseError(size))
		}
		if kind == protowire.BytesType || kind == protowire.VarintType {
			if err := consume(field); err != nil {
				return err
			}
		}
		data = data[size:]
	}
	return nil
}

func parseRawDevinModelsProto(data []byte) ([]rawDevinModel, error) {
	var models []rawDevinModel
	err := scanCatalogFields(
		data, func(field catalogField) error {
			if field.number != 1 || field.kind != protowire.BytesType {
				return nil
			}
			model, err := parseSingleModelConfig(field.data)
			if err != nil {
				return fmt.Errorf("model %d: %w", len(models), err)
			}
			if model.UID != "" {
				models = append(models, model)
			}
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	return models, nil
}

func parseSingleModelConfig(data []byte) (rawDevinModel, error) {
	var model rawDevinModel
	var legacyImages bool
	var contextLimit int
	err := scanCatalogFields(
		data, func(field catalogField) error {
			if field.kind == protowire.VarintType {
				switch field.number {
				case 4:
					model.Disabled = field.value != 0
				case 5:
					legacyImages = field.value != 0
				case 10:
					model.VendorID = field.value
				case 18:
					contextLimit = int(int32(field.value))
				}
				return nil
			}
			switch field.number {
			case 1:
				model.Label = strings.TrimSpace(string(field.data))
			case 22:
				model.UID = strings.TrimSpace(string(field.data))
			case 23:
				return model.readCapabilities(field.data)
			case 30:
				return model.readFamily(field.data)
			}
			return nil
		},
	)
	if err != nil {
		return rawDevinModel{}, err
	}
	if contextLimit > 0 {
		model.ContextLength = contextLimit
	}
	if !model.hasFeatures {
		model.Multimodal = legacyImages
	}
	return model, nil
}

func (model *rawDevinModel) readCapabilities(data []byte) error {
	return scanCatalogFields(
		data, func(field catalogField) error {
			if field.kind == protowire.VarintType {
				switch field.number {
				case 4:
					model.ContextLength = int(int32(field.value))
				case 13:
					model.MaxCompletionTokens = int(int32(field.value))
				case 22:
					model.DisplayOption = field.value
				case 25:
					model.IsRouter = field.value != 0
				}
				return nil
			}
			switch field.number {
			case 6:
				// A present feature list supersedes the legacy image flag, even if empty.
				model.hasFeatures = true
				return scanCatalogFields(
					field.data, func(feature catalogField) error {
						if feature.number == 11 && feature.kind == protowire.VarintType {
							model.Multimodal = feature.value != 0
						}
						return nil
					},
				)
			case 20:
				model.HasHarness = model.HasHarness || len(field.data) != 0
			}
			return nil
		},
	)
}

func (model *rawDevinModel) readFamily(data []byte) error {
	var thinkingOff bool
	err := scanCatalogFields(
		data, func(field catalogField) error {
			if field.number != 2 || field.kind != protowire.BytesType {
				return nil
			}
			var key, name string
			var order uint64
			err := scanCatalogFields(
				field.data, func(entry catalogField) error {
					switch entry.number {
					case 1:
						key = strings.ToLower(strings.TrimSpace(string(entry.data)))
					case 2:
						return scanCatalogFields(
							entry.data, func(option catalogField) error {
								switch option.number {
								case 1:
									order = option.value
								case 2:
									name = strings.ToLower(strings.Join(strings.Fields(string(option.data)), ""))
								}
								return nil
							},
						)
					}
					return nil
				},
			)
			if err != nil {
				return err
			}
			switch key {
			case "1m context":
				model.OneMillionContext = order == 1
			case "thinking":
				thinkingOff = order == 0
			case "effort", "reasoning effort":
				switch name {
				case "nothinking", "none":
					model.EffortTier = "none"
				case "minimal", "low", "medium", "high", "xhigh", "max":
					model.EffortTier = name
				}
			}
			return nil
		},
	)
	if thinkingOff {
		model.EffortTier = "none"
	}
	return err
}

func vendorName(id uint64, uid string) string {
	switch id {
	case 1:
		return "cognition"
	case 2:
		return "openai"
	case 3:
		return "anthropic"
	case 4:
		return "google"
	case 6:
		return "deepseek"
	case 7:
		return "moonshot"
	case 9:
		return "zhipu"
	case 11:
		return "nvidia"
	default:
		if strings.Contains(strings.ToLower(uid), "grok") {
			return "xai"
		}
		return "devin"
	}
}

func (model *rawDevinModel) catalogModel() devinModelJSON {
	entry := devinModelJSON{
		ID: model.UID, Object: "model", Type: "devin", OwnedBy: vendorName(model.VendorID, model.UID),
		DisplayName: model.Label, ContextLength: model.ContextLength, MaxCompletionTokens: model.MaxCompletionTokens,
		SupportedInputModalities: []string{"text"}, SupportedOutputModalities: []string{"text"},
	}
	if model.Multimodal {
		entry.SupportedInputModalities = append(entry.SupportedInputModalities, "image")
	}
	if entry.ContextLength <= 0 {
		entry.ContextLength = 200000
	}
	if entry.MaxCompletionTokens <= 0 {
		entry.MaxCompletionTokens = helps.DevinDefaultMaxTokens
	}
	return entry
}

func formatRawModels(raw []rawDevinModel) []devinModelJSON {
	models := make([]devinModelJSON, 0, len(raw))
	for i := range raw {
		models = append(models, raw[i].catalogModel())
	}
	slices.SortStableFunc(models, func(a, b devinModelJSON) int {
		return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(a.DisplayName, b.DisplayName))
	})
	return models
}

func splitDevinUID(uid string) (string, string) {
	if stem, ok := strings.CutSuffix(strings.ToLower(uid), "-lightning"); ok {
		if i := strings.LastIndexByte(stem, '-'); i > 0 {
			base := stem[:i] + "-lightning"
			wireUID, model, err := helps.ResolveDevinChatModel(uid, "", 0)
			if err == nil && model != nil && model.ID == "devin/"+base && strings.EqualFold(wireUID, uid) {
				return base, stem[i+1:]
			}
		}
	}
	if uid == "swe-1-6-slow" {
		return uid, ""
	}
	if uid == "swe-1-6-fast" {
		return "swe-1-6", ""
	}
	upper := strings.ToUpper(uid)
	for _, suffix := range []struct {
		name   string
		effort string
	}{
		{"_NONE", "none"}, {"_MINIMAL", "minimal"}, {"_LOW", "low"},
		{"_MEDIUM", "medium"}, {"_HIGH", "high"}, {"_XHIGH", "xhigh"},
		{"_MAX", "max"}, {"_THINKING", "high"},
	} {
		if strings.HasSuffix(upper, suffix.name) {
			return uid[:len(uid)-len(suffix.name)], suffix.effort
		}
	}
	for _, suffix := range []struct {
		name   string
		effort string
		readd  string
	}{
		{"-low-fast", "low", ""}, {"-medium-fast", "medium", ""},
		{"-high-fast", "high", ""}, {"-xhigh-fast", "xhigh", ""},
		{"-max-fast", "max", ""}, {"-none-fast", "none", ""},
		{"-low-priority", "low", ""}, {"-medium-priority", "medium", ""},
		{"-high-priority", "high", ""}, {"-xhigh-priority", "xhigh", ""},
		{"-max-priority", "max", ""}, {"-none-priority", "none", ""},
		{"-thinking-1m", "", "-1m"}, {"-thinking", "", ""},
		{"-max-1m", "max", "-1m"}, {"-none-1m", "none", "-1m"},
	} {
		if before, ok := strings.CutSuffix(uid, suffix.name); ok {
			return before + suffix.readd, suffix.effort
		}
	}
	for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"} {
		if before, ok := strings.CutSuffix(uid, "-"+effort); ok {
			return before, effort
		}
	}
	return uid, ""
}

func (model *rawDevinModel) selectable() bool {
	if model.UID == "" || model.Disabled || model.DisplayOption == 4 || model.DisplayOption == 6 ||
		strings.HasPrefix(strings.ToLower(model.UID), "model_") {
		return false
	}
	if (model.IsRouter || model.DisplayOption == 3) && !model.HasHarness {
		return false
	}
	// Paired Fusion entries do not have a single chat UID.
	lead, paired := strings.CutPrefix(model.UID, "fusion-")
	return !paired || !strings.Contains(lead, "-sidekick-")
}

func aggregateModels(raw []rawDevinModel) []devinModelJSON {
	type aggregateEntry struct {
		rawDevinModel
		levels map[string]struct{}
	}
	grouped := make(map[string]*aggregateEntry)
	seen := make(map[string]bool, len(raw))
	for _, source := range raw {
		if !source.selectable() || seen[source.UID] {
			continue
		}
		seen[source.UID] = true
		baseID, level := splitDevinUID(source.UID)
		if baseID == "" {
			baseID = source.UID
		}
		if level == "" && !strings.HasSuffix(baseID, "-priority") {
			level = source.EffortTier
		}
		entry := grouped[baseID]
		if entry == nil {
			entry = &aggregateEntry{levels: make(map[string]struct{})}
			entry.UID = baseID
			if known := registry.LookupDevinModel(baseID); known != nil && known.Thinking != nil {
				for _, knownLevel := range known.Thinking.Levels {
					if knownLevel != "" && knownLevel != "priority" {
						entry.levels[knownLevel] = struct{}{}
					}
				}
			}
			grouped[baseID] = entry
		}
		if source.Label != "" && (entry.Label == "" || baseID == source.UID) {
			entry.Label = source.Label
		}
		if source.VendorID != 0 && (entry.VendorID == 0 || baseID == source.UID) {
			entry.VendorID = source.VendorID
		}
		entry.Multimodal = entry.Multimodal || source.Multimodal
		entry.OneMillionContext = entry.OneMillionContext || source.OneMillionContext
		entry.ContextLength = max(entry.ContextLength, source.ContextLength)
		entry.MaxCompletionTokens = max(entry.MaxCompletionTokens, source.MaxCompletionTokens)
		if level != "" && level != "priority" {
			entry.levels[level] = struct{}{}
		}
	}

	models := make([]devinModelJSON, 0, len(grouped))
	for id, entry := range grouped {
		// SWE-1.6 discards images despite its legacy multimodal flag.
		if id == "swe-1-6" {
			entry.Multimodal = false
		}
		model := entry.catalogModel()
		model.DisplayName = cleanDisplayName(id, entry.Label)
		if entry.OneMillionContext && model.DisplayName != "" && !strings.HasSuffix(model.DisplayName, " 1M") {
			model.DisplayName += " 1M"
		}
		if len(entry.levels) > 0 {
			levels := make([]string, 0, len(entry.levels))
			for level := range entry.levels {
				levels = append(levels, level)
			}
			sortLevels(levels)
			model.Thinking = &devinThinkingJSON{Levels: levels}
		}
		models = append(models, model)
	}
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	return models
}

func cleanDisplayName(id, label string) string {
	name, million := strings.CutSuffix(strings.TrimSpace(label), " 1M")
	lightning := strings.HasSuffix(id, "-lightning")
	for {
		if lightning && strings.HasSuffix(strings.ToLower(name), " lightning") {
			name = strings.TrimSpace(name[:len(name)-len(" Lightning")])
			continue
		}
		changed := false
		for _, suffix := range []string{
			" Low Thinking Fast", " Medium Thinking Fast", " High Thinking Fast",
			" XHigh Thinking Fast", " Max Thinking Fast", " No Thinking Fast",
			" Low Fast", " Medium Fast", " High Fast", " XHigh Fast", " Max Fast",
			" Low Thinking", " Medium Thinking", " High Thinking",
			" XHigh Thinking", " Max Thinking", " No Thinking",
			" Low", " Medium", " High", " XHigh", " Max", " None", " Minimal",
			" Thinking", " Fast", " Ultrafast",
		} {
			if strings.HasSuffix(strings.ToLower(name), strings.ToLower(suffix)) {
				name = strings.TrimSpace(name[:len(name)-len(suffix)])
				changed = true
				break
			}
		}
		if !changed {
			if !strings.HasSuffix(id, "-priority") && strings.HasSuffix(strings.ToLower(name), " priority") {
				name = strings.TrimSpace(name[:len(name)-len(" Priority")])
				continue
			}
			if million && name != "" {
				name += " 1M"
			}
			if lightning && name != "" {
				return name + " Lightning"
			}
			return name
		}
	}
}

func sortLevels(levels []string) {
	rank := map[string]int{
		"none":    0,
		"minimal": 1,
		"low":     2,
		"medium":  3,
		"high":    4,
		"xhigh":   5,
		"max":     6,
		"fast":    7,
	}
	sort.SliceStable(
		levels, func(i, j int) bool {
			left, leftKnown := rank[levels[i]]
			if !leftKnown {
				left = 99
			}
			right, rightKnown := rank[levels[j]]
			if !rightKnown {
				right = 99
			}
			if left == right {
				return levels[i] < levels[j]
			}
			return left < right
		},
	)
}

func credentialSecrets(credentials []devinCredential) []string {
	var secrets []string
	for _, credential := range credentials {
		secrets = append(secrets, devinCredentialSecrets(credential)...)
	}
	return secrets
}

func devinCredentialSecrets(credential devinCredential) []string {
	secrets := []string{credential.token}
	if credential.auth == nil {
		return secrets
	}
	for _, value := range credential.auth.Attributes {
		secrets = append(secrets, strings.TrimSpace(value))
	}
	for _, raw := range credential.auth.Metadata {
		if value, ok := raw.(string); ok {
			secrets = append(secrets, strings.TrimSpace(value))
		}
	}
	return secrets
}

func containsAnySecret(raw []byte, secrets []string) bool {
	for _, secret := range secrets {
		secret = strings.TrimSpace(secret)
		if len(secret) >= 8 && bytes.Contains(raw, []byte(secret)) {
			return true
		}
	}
	return false
}
