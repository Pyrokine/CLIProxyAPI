package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"google.golang.org/protobuf/encoding/protowire"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestEnabledDevinCredentialsFiltersDisabledAndKeepsStableIdentity(t *testing.T) {
	disabled := devinAuth("disabled.json", "disabled-token-for-test", "disabled-seed", true)
	authA := devinAuth("devin-user-a.json", "enabled-token-a-for-test", "stable-user-a", false)
	authB := devinAuth("devin-user-b.json", "enabled-token-b-for-test", "stable-user-b", false)
	disabledCopy := devinAuth("disabled.json", "disabled-token-for-test", "disabled-seed", true)
	authACopy := devinAuth("devin-user-a.json", "enabled-token-a-for-test", "stable-user-a", false)
	authBCopy := devinAuth("devin-user-b.json", "enabled-token-b-for-test", "stable-user-b", false)

	first, err := enabledDevinCredentials([]*coreauth.Auth{disabled, authB, authA})
	if err != nil {
		t.Fatalf("enabledDevinCredentials() error = %v", err)
	}
	second, err := enabledDevinCredentials([]*coreauth.Auth{authACopy, disabledCopy, authBCopy})
	if err != nil {
		t.Fatalf("enabledDevinCredentials(reordered) error = %v", err)
	}
	if len(first) != 2 || len(second) != 2 {
		t.Fatalf("credential counts = %d/%d, want 2/2", len(first), len(second))
	}
	for index := range first {
		if first[index].authIndex == "" || first[index].authIndex != second[index].authIndex {
			t.Fatalf("auth_index[%d] = %q/%q", index, first[index].authIndex, second[index].authIndex)
		}
		if first[index].identity != second[index].identity {
			t.Fatalf("identity[%d] = %q/%q", index, first[index].identity, second[index].identity)
		}
		if first[index].identity == "disabled.json" {
			t.Fatal("disabled credential was retained")
		}
	}
}

func TestEnabledDevinCredentialsRejectsEnabledTokenlessCredential(t *testing.T) {
	auth := &coreauth.Auth{
		Provider: "devin",
		FileName: "tokenless.json",
		Attributes: map[string]string{
			coreauth.AttributeAuthIndexSeed: "tokenless-user",
		},
	}
	credentials, err := enabledDevinCredentials([]*coreauth.Auth{auth})
	if err == nil {
		t.Fatal("enabledDevinCredentials() error = nil")
	}
	if credentials != nil {
		t.Fatalf("credentials = %#v, want nil", credentials)
	}
	if !strings.Contains(err.Error(), "auth_index=") || !strings.Contains(err.Error(), "identity=tokenless.json") {
		t.Fatalf("error = %q", err)
	}
}

func TestFetchAllRawDevinModelsAggregatesEnabledCredentialsWithFakeTransport(t *testing.T) {
	const tokenA = "enabled-token-a-for-test"
	const tokenB = "enabled-token-b-for-test"
	credentials, err := enabledDevinCredentials(
		[]*coreauth.Auth{
			devinAuth("devin-user-b.json", tokenB, "stable-user-b", false),
			devinAuth("disabled.json", "disabled-token-for-test", "disabled-user", true),
			devinAuth("devin-user-a.json", tokenA, "stable-user-a", false),
		},
	)
	if err != nil {
		t.Fatalf("enabledDevinCredentials() error = %v", err)
	}

	var mu sync.Mutex
	var authorizations []string
	client := &http.Client{
		Transport: roundTripFunc(
			func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "server.codeium.com" || req.URL.Path != devinGetCliModelConfigsPath {
					t.Fatalf("request URL = %s", req.URL)
				}
				if req.Header.Get("Content-Type") != "application/proto" ||
					req.Header.Get("Connect-Protocol-Version") != "1" {
					t.Fatalf("Connect headers = %#v", req.Header)
				}
				authorization := req.Header.Get("Authorization")
				mu.Lock()
				authorizations = append(authorizations, authorization)
				mu.Unlock()

				switch authorization {
				case "Basic " + tokenA + "-" + tokenA:
					return response(
						http.StatusOK, devinFixture(
							rawDevinModel{
								UID: "gpt-6-astra-low", Label: "GPT-6 Astra Low", ContextLength: 100000, VendorID: 2,
							},
						),
					), nil
				case "Basic " + tokenB + "-" + tokenB:
					return response(
						http.StatusOK, devinFixture(
							rawDevinModel{
								UID: "gpt-6-astra-high", Label: "GPT-6 Astra High",
								ContextLength: 200000, Multimodal: true, VendorID: 2,
							},
							rawDevinModel{
								UID: "glm-5-2-none", Label: "GLM-5.2 None",
								ContextLength: 128000, VendorID: 9,
							},
						),
					), nil
				default:
					return nil, errors.New("unexpected credential")
				}
			},
		),
	}
	models, err := fetchAllRawDevinModels(
		context.Background(), credentials, func(*coreauth.Auth) *http.Client {
			return client
		},
	)
	if err != nil {
		t.Fatalf("fetchAllRawDevinModels() error = %v", err)
	}
	if len(models) != 3 || len(authorizations) != 2 {
		t.Fatalf("models/calls = %d/%d, want 3/2", len(models), len(authorizations))
	}
	for _, authorization := range authorizations {
		if strings.Contains(authorization, "disabled-token-for-test") {
			t.Fatalf("disabled credential was used: %q", authorization)
		}
	}

	aggregated := aggregateModels(models)
	byID := make(map[string]devinModelJSON, len(aggregated))
	for _, model := range aggregated {
		byID[model.ID] = model
	}
	astra := byID["gpt-6-astra"]
	if astra.ContextLength != 200000 || astra.MaxCompletionTokens != helps.DevinDefaultMaxTokens {
		t.Fatalf("Astra limits = %#v", astra)
	}
	if !reflect.DeepEqual(astra.SupportedInputModalities, []string{"text", "image"}) {
		t.Fatalf("Astra modalities = %#v", astra.SupportedInputModalities)
	}
	if astra.Thinking == nil || !reflect.DeepEqual(
		astra.Thinking.Levels, []string{"low", "medium", "high", "xhigh", "max"},
	) {
		t.Fatalf("Astra thinking = %#v", astra.Thinking)
	}

	encoded, err := json.Marshal(devinCatalogOutput{Devin: aggregated})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	for _, secret := range []string{tokenA, tokenB, "disabled-token-for-test", "Authorization"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("catalog leaked %q: %s", secret, encoded)
		}
	}
}

func TestCatalogModelDefaultsLeaveRawLimitsUnchanged(t *testing.T) {
	source := rawDevinModel{UID: "test", Multimodal: true, ContextLength: -1}
	before := source
	entry := source.catalogModel()
	if source != before || entry.ContextLength != 200000 || entry.MaxCompletionTokens != helps.DevinDefaultMaxTokens ||
		!reflect.DeepEqual(entry.SupportedInputModalities, []string{"text", "image"}) {
		t.Fatalf("source = %+v, catalog entry = %+v", source, entry)
	}
}

func TestAggregateDevinModelsPreservesEffortsAndGrokOwner(t *testing.T) {
	raw := []rawDevinModel{
		{UID: "grok-test-9-low-fast", Label: "Grok Test 9 Low Thinking Fast", ContextLength: 100000},
		{UID: "grok-test-9-high-priority", Label: "Grok Test 9 High Priority", ContextLength: 200000},
		{UID: "grok-test-9", Label: "Grok Test 9", ContextLength: 150000},
		{UID: "claude-test-max-1m", Label: "Claude Test Max", ContextLength: 1000000, VendorID: 3},
		{UID: "glm-test_HIGH", Label: "GLM Test High", ContextLength: 200000, VendorID: 9},
		{UID: "swe-1-6-slow", Label: "SWE-1.6 Slow", ContextLength: 200000, VendorID: 1},
	}
	models := aggregateModels(raw)
	byID := make(map[string]devinModelJSON, len(models))
	for _, model := range models {
		byID[model.ID] = model
	}
	grok := byID["grok-test-9"]
	if len(models) != 4 || grok.OwnedBy != "xai" || grok.DisplayName != "Grok Test 9" ||
		grok.ContextLength != 200000 || grok.Thinking == nil ||
		!reflect.DeepEqual(grok.Thinking.Levels, []string{"low", "high"}) {
		t.Fatalf("Grok model = %+v; all = %+v", grok, models)
	}
	claude := byID["claude-test-1m"]
	if claude.OwnedBy != "anthropic" || claude.Thinking == nil ||
		!reflect.DeepEqual(claude.Thinking.Levels, []string{"max"}) {
		t.Fatalf("Claude 1m model = %+v", claude)
	}
	glm := byID["glm-test"]
	if glm.OwnedBy != "zhipu" || glm.Thinking == nil ||
		!reflect.DeepEqual(glm.Thinking.Levels, []string{"high"}) {
		t.Fatalf("GLM model = %+v", glm)
	}
	if byID["swe-1-6-slow"].ID != "swe-1-6-slow" {
		t.Fatalf("SWE slow model missing: %+v", models)
	}
	rawModels := formatRawModels(raw)
	for _, model := range rawModels {
		if model.ID == raw[0].UID {
			if model.OwnedBy != "xai" {
				t.Fatalf("raw Grok model = %+v", model)
			}
			return
		}
	}
	t.Fatal("raw Grok model missing")
}

func TestDevinLightningCatalogRoundTrip(t *testing.T) {
	const devinLightningID = "swe-2-lightning"
	levels := []string{"medium", "high", "max"}
	labels := []string{"SWE-2 Medium Lightning", "SWE-2 Lightning High", "SWE-2 Max Thinking Lightning"}
	sources := []rawDevinModel{{UID: "swe-2-flash-medium", Label: "SWE-2 Flash Medium", VendorID: 1}}
	for i, level := range levels {
		uid, model, err := helps.ResolveDevinChatModel("devin/"+devinLightningID, level, 0)
		if err != nil || uid != "swe-2-"+level+"-lightning" || model == nil || model.ID != "devin/"+devinLightningID {
			t.Fatalf("runtime Lightning lookup for %s = %q, %v", level, uid, err)
		}
		if level == "max" {
			uid = strings.ToUpper(uid)
		}
		sources = append(
			sources, rawDevinModel{
				UID: uid, Label: labels[i], ContextLength: 262144, Multimodal: true, VendorID: 1,
			},
		)
	}
	const fixtureSession = "synthetic-lightning-session"
	account := devinAuth("synthetic.json", fixtureSession, "synthetic-seed", false)
	credentials, err := enabledDevinCredentials([]*coreauth.Auth{account})
	if err != nil || len(credentials) != 1 {
		t.Fatalf("credential selection: %v", err)
	}
	client := &http.Client{
		Transport: roundTripFunc(
			func(request *http.Request) (*http.Response, error) {
				wantAuth := "Basic " + fixtureSession + "-" + fixtureSession
				if request.URL.Path != devinGetCliModelConfigsPath || request.Header.Get("Authorization") != wantAuth {
					t.Fatal("unexpected catalog request")
				}
				body, err := io.ReadAll(request.Body)
				if err != nil {
					t.Fatal(err)
				}
				var displays []byte
				err = scanCatalogFields(
					body, func(field catalogField) error {
						if field.number != 1 {
							return nil
						}
						return scanCatalogFields(
							field.data, func(meta catalogField) error {
								if meta.number == 30 {
									displays = meta.data
								}
								return nil
							},
						)
					},
				)
				if err != nil || !reflect.DeepEqual(displays, []byte{3, 4, 6, 7, 8}) {
					t.Fatalf("catalog display options %v: %v", displays, err)
				}
				return response(http.StatusOK, devinFixture(sources...)), nil
			},
		),
	}
	fetched, err := fetchRawDevinModels(t.Context(), credentials[0], client)
	if err != nil {
		t.Fatal(err)
	}
	models := aggregateModels(fetched)
	if len(models) != 2 || models[0].ID != "swe-2-flash" || models[0].DisplayName != "SWE-2 Flash" {
		t.Fatalf("unexpected aggregated model list: %+v", models)
	}
	lightning := models[1]
	if lightning.ID != devinLightningID || lightning.DisplayName != "SWE-2 Lightning" ||
		lightning.MaxCompletionTokens != helps.DevinDefaultMaxTokens || lightning.ContextLength != 262144 ||
		lightning.Thinking == nil || !reflect.DeepEqual(lightning.Thinking.Levels, levels) {
		t.Fatalf("unexpected Lightning list entry: %+v", lightning)
	}
	byUID := make(map[string]string)
	for _, entry := range formatRawModels(fetched) {
		byUID[entry.ID] = entry.DisplayName
	}
	for i, source := range sources[1:] {
		if byUID[source.UID] != source.Label {
			t.Fatalf("raw export lost UID or label %q", source.UID)
		}
		base, level := splitDevinUID(source.UID)
		if base != lightning.ID || level != levels[i] {
			t.Fatalf("splitDevinUID(%q) = %q/%q", source.UID, base, level)
		}
		explicit, _, err := helps.ResolveDevinChatModel("devin/"+source.UID, "low", 0)
		if err != nil || !strings.EqualFold(explicit, source.UID) {
			t.Fatalf("explicit Lightning UID changed: got %q, error %v", explicit, err)
		}
	}
	for _, uid := range []string{"swe-2-none-lightning", "swe-2-low-lightning", "custom-max-lightning"} {
		if base, level := splitDevinUID(uid); base != uid || level != "" {
			t.Fatalf("unroutable UID %q became %q/%q", uid, base, level)
		}
	}
}

func TestFetchAllRawDevinModelsPreservesSafeCredentialErrors(t *testing.T) {
	const tokenA = "enabled-token-a-for-test"
	const tokenB = "enabled-token-b-for-test"
	credentials, err := enabledDevinCredentials(
		[]*coreauth.Auth{
			devinAuth("devin-user-a.json", tokenA, "stable-user-a", false),
			devinAuth("devin-user-b.json", tokenB, "stable-user-b", false),
		},
	)
	if err != nil {
		t.Fatalf("enabledDevinCredentials() error = %v", err)
	}
	client := &http.Client{
		Transport: roundTripFunc(
			func(req *http.Request) (*http.Response, error) {
				if strings.Contains(req.Header.Get("Authorization"), tokenA) {
					return nil, errors.New("transport rejected " + tokenA)
				}
				return response(http.StatusUnauthorized, `{"token":"`+tokenB+`"}`), nil
			},
		),
	}

	models, err := fetchAllRawDevinModels(
		context.Background(), credentials, func(*coreauth.Auth) *http.Client {
			return client
		},
	)
	if err == nil {
		t.Fatal("fetchAllRawDevinModels() error = nil")
	}
	if models != nil {
		t.Fatalf("models = %#v, want nil", models)
	}
	message := err.Error()
	for _, credential := range credentials {
		if !strings.Contains(message, "auth_index="+credential.authIndex) ||
			!strings.Contains(message, "identity="+credential.identity) {
			t.Errorf("error %q missing credential %s/%s", message, credential.authIndex, credential.identity)
		}
	}
	if strings.Contains(message, tokenA) || strings.Contains(message, tokenB) {
		t.Fatalf("error leaked credential: %q", message)
	}
}

func TestDevinCatalogCapabilitiesFromNestedFields(t *testing.T) {
	info := appendVarintField(nil, 4, 1048576)
	info = appendVarintField(info, 13, 384000)
	info = appendStringField(info, 6, string(appendVarintField(nil, 11, 1)))
	entry := appendStringField(nil, 23, string(info))
	entry = appendStringField(entry, 22, "  deepseek-v4-1-flash-1214-high  ")
	entry = appendVarintField(entry, 5, 0)
	payload := appendStringField(nil, 1, string(entry))
	raw, err := parseRawDevinModelsProto(payload)
	if err != nil || len(raw) != 1 {
		t.Fatalf("nested catalog: %v, count=%d", err, len(raw))
	}
	for _, models := range [][]devinModelJSON{formatRawModels(raw), aggregateModels(raw)} {
		if len(models) != 1 || models[0].MaxCompletionTokens != 384000 || models[0].ContextLength != 1048576 ||
			strings.Join(models[0].SupportedInputModalities, ",") != "text,image" {
			t.Fatalf("discovered limits and inputs: %+v", models)
		}
	}
	models := aggregateModels(raw)
	data, err := json.Marshal(devinCatalogOutput{Devin: models})
	if err != nil || models[0].ID != "deepseek-v4-1-flash-1214" || registry.ValidateDevinModelsJSON(data) != nil {
		t.Fatalf("catalog rejected: %s, error=%v", data, err)
	}
	legacy := appendVarintField(nil, 5, 1)
	legacy = appendVarintField(legacy, 18, 262144)
	info = appendStringField(appendVarintField(nil, 4, 1000000), 6, "")
	nested := appendStringField(nil, 23, string(info))
	for _, fields := range [][]byte{append(legacy, nested...), append(nested, legacy...)} {
		model, err := parseSingleModelConfig(fields)
		if err != nil || model.ContextLength != 262144 || model.Multimodal {
			t.Fatalf("nested features and top-level context must take precedence: %+v %v", model, err)
		}
	}
	for _, malformed := range [][]byte{
		appendStringField(nil, 23, "\x68\x80"), appendStringField(nil, 30, "\x12\x01\x80"),
		appendStringField(nil, 23, string(appendStringField(nil, 6, "\x58\x80"))),
	} {
		partial, err := parseRawDevinModelsProto(appendStringField(payload, 1, string(malformed)))
		if err == nil || len(partial) != 0 {
			t.Fatalf("truncated nested message produced %d entries: %v", len(partial), err)
		}
	}
}

func TestDevinCatalogFamilyVariants(t *testing.T) {
	option := func(dst []byte, key, label string, order uint64) []byte {
		value := appendVarintField(appendStringField(nil, 2, label), 1, order)
		pair := appendStringField(appendStringField(nil, 1, key), 2, string(value))
		return appendStringField(dst, 2, string(pair))
	}
	family := option(nil, "Reasoning Effort", "High", 2)
	family = option(family, "1M Context", "On", 1)
	entry := appendStringField(appendStringField(nil, 1, "Example High 1M"), 22, "example-1m")
	base, err := parseSingleModelConfig(appendStringField(entry, 30, string(family)))
	if err != nil || !base.OneMillionContext || base.EffortTier != "high" {
		t.Fatalf("family: %+v, %v", base, err)
	}
	disabled := option(nil, "Thinking", "Off", 0)
	model, err := parseSingleModelConfig(appendStringField(entry, 30, string(append(disabled, family...))))
	if err != nil || model.EffortTier != "none" {
		t.Fatalf("thinking off: %+v, %v", model, err)
	}
	models := aggregateModels(
		[]rawDevinModel{
			base, {UID: "example-max-1m", ContextLength: 1000000, MaxCompletionTokens: 8192},
		},
	)
	if len(models) != 1 || models[0].DisplayName != "Example 1M" || models[0].MaxCompletionTokens != 8192 ||
		models[0].Thinking == nil || strings.Join(models[0].Thinking.Levels, ",") != "high,max" {
		t.Fatalf("family variants: %+v", models)
	}
}

func TestDevinCatalogSkipsNonChatAndDeduplicates(t *testing.T) {
	info := appendVarintField(nil, 25, 1)
	info = appendStringField(info, 20, "chat")
	info = appendVarintField(info, 22, 3)
	entry := appendStringField(appendStringField(nil, 22, "fusion-sidekick-example"), 23, string(info))
	withHarness, err := parseSingleModelConfig(entry)
	if err != nil || !withHarness.IsRouter || !withHarness.HasHarness || withHarness.DisplayOption != 3 {
		t.Fatalf("router with harness: %+v, %v", withHarness, err)
	}
	raw := []rawDevinModel{
		{UID: "disabled", Disabled: true}, {UID: "quick-review", DisplayOption: 4}, {UID: "internal", DisplayOption: 6},
		{UID: "adaptive", DisplayOption: 3}, {UID: "router", IsRouter: true}, {UID: "fusion-lead-sidekick-second"},
		{UID: "MODEL_PRIVATE_11"}, withHarness, {UID: withHarness.UID, Multimodal: true},
		{UID: "swe-1-6", Multimodal: true}, {UID: "swe-2-1-priority", EffortTier: "high", Label: "SWE-2.1 Priority"},
		{UID: "swe-2-1-high-lightning", Label: "SWE-2.1 High Ultrafast Lightning"},
	}
	models := aggregateModels(raw)
	if len(models) != 4 || models[0].ID != withHarness.UID || models[1].ID != "swe-1-6" ||
		len(models[0].SupportedInputModalities) != 1 || len(models[1].SupportedInputModalities) != 1 ||
		models[2].ID != "swe-2-1-lightning" || models[2].DisplayName != "SWE-2.1 Lightning" ||
		models[3].DisplayName != "SWE-2.1 Priority" || models[3].Thinking != nil {
		t.Fatalf("public chat models: %+v", models)
	}
	if got := formatRawModels(raw); len(got) != len(raw) {
		t.Fatalf("raw export kept %d/%d configurations", len(got), len(raw))
	}
}

func TestParseRawDevinModelsProtoRejectsMalformedFixture(t *testing.T) {
	if _, err := parseRawDevinModelsProto([]byte{0xff}); err == nil {
		t.Fatal("parseRawDevinModelsProto() error = nil")
	}
}

func TestDevinModelsURL(t *testing.T) {
	got, err := devinModelsURL("https://server.codeium.com/")
	if err != nil {
		t.Fatalf("devinModelsURL() error = %v", err)
	}
	want := "https://server.codeium.com" + devinGetCliModelConfigsPath
	if got != want {
		t.Fatalf("devinModelsURL() = %q, want %q", got, want)
	}
	if _, err = devinModelsURL("not-a-url"); err == nil {
		t.Fatal("devinModelsURL(invalid) error = nil")
	}
}

func devinAuth(fileName, token, seed string, disabled bool) *coreauth.Auth {
	return &coreauth.Auth{
		ID:       fileName,
		FileName: fileName,
		Provider: "devin",
		Disabled: disabled,
		Attributes: map[string]string{
			"session_token":                 token,
			"base_url":                      "https://server.codeium.com",
			coreauth.AttributeAuthIndexSeed: seed,
		},
		Metadata: map[string]any{"type": "devin", "session_token": token, "disabled": disabled},
	}
}

func devinFixture(models ...rawDevinModel) string {
	var payload []byte
	for _, model := range models {
		var entry []byte
		entry = appendStringField(entry, 1, model.Label)
		if model.Multimodal {
			entry = appendVarintField(entry, 5, 1)
		}
		entry = appendVarintField(entry, 10, model.VendorID)
		entry = appendVarintField(entry, 18, uint64(model.ContextLength))
		entry = appendStringField(entry, 22, model.UID)
		payload = protowire.AppendTag(payload, 1, protowire.BytesType)
		payload = protowire.AppendBytes(payload, entry)
	}
	return string(payload)
}

func appendStringField(dst []byte, number protowire.Number, value string) []byte {
	dst = protowire.AppendTag(dst, number, protowire.BytesType)
	return protowire.AppendString(dst, value)
}

func appendVarintField(dst []byte, number protowire.Number, value uint64) []byte {
	dst = protowire.AppendTag(dst, number, protowire.VarintType)
	return protowire.AppendVarint(dst, value)
}

func response(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}
