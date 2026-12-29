package management

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/modelcatalog"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/usage"
	"github.com/gin-gonic/gin"
)

func reviewedModelRequest(
	t *testing.T, handler gin.HandlerFunc, method, path, revision string, body gin.H,
) *httptest.ResponseRecorder {
	t.Helper()
	return performManagementJSONRequest(
		t, func(c *gin.Context) {
			c.Request.Header.Set("If-Match", revision)
			handler(c)
		}, method, path, body,
	)
}

func TestModelCatalogRuntimeBillingAndImpact(t *testing.T) {
	const client, public, actual = "test-billing-client", "test-public", "test-billed"
	r := registry.GetGlobalRegistry()
	r.RegisterClient(
		client, "fixture", []*registry.ModelInfo{
			{ID: public, CatalogName: actual, DisplayName: "Presentation only"},
		},
	)
	t.Cleanup(func() { r.UnregisterClient(client) })
	h := repairCatalogFixture(
		t, modelcatalog.File{
			Models: []modelcatalog.Model{{Name: "stored", Enabled: true}},
			Prices: map[string]modelcatalog.Price{public: {Prompt: 1}, "unrelated": {Prompt: 10}},
		},
	)
	h.cfg.OpenAICompatibility = []config.OpenAICompatibility{
		{
			Name: "fixture", Models: []config.OpenAICompatibilityModel{
				{Name: actual, Alias: public}, {Name: "alt-billed", Alias: public},
			},
		},
	}
	h.cfg.APIKeys = []string{"fixture-one", "fixture-two"}
	h.cfg.APIKeyRules = map[string]config.APIKeyRule{"fixture-two": {BlockedModels: []string{public}}}
	get := func() modelCatalogResponse {
		resp := performManagementJSONRequest(t, h.GetModelCatalog, http.MethodGet, "/model-catalog", nil)
		if bytes.Contains(resp.Body.Bytes(), []byte("fixture-two")) {
			t.Fatal("key leaked in impact preview")
		}
		return repairCatalogJSON[modelCatalogResponse](t, resp)
	}
	catalog := get()
	row, ok := findModelCatalogResponseRow(catalog.Models, public)
	if !ok || !row.RuntimeOnly || len(row.BillingPrices) != 2 || row.BillingPrices[1].Name != actual ||
		row.BillingPrices[1].Price != nil || row.APIKeyEligibleCount != 1 || row.APIKeyBlockedCount != 1 {
		t.Fatalf("billing and key projection: %+v", row)
	}
	patch := func(rev string) *httptest.ResponseRecorder {
		return reviewedModelRequest(
			t, h.PatchModelCatalogModel, http.MethodPatch, "/model-catalog", rev,
			gin.H{"name": actual, "price": gin.H{"prompt": 0, "completion": 2}, "recalculate_costs": false},
		)
	}
	before, err := os.ReadFile(h.configFilePath)
	if err != nil {
		t.Fatal(err)
	}
	revision := catalog.Meta["revision"].(string)
	updated := repairCatalogJSON[modelCatalogResponse](t, patch(revision))
	row, _ = findModelCatalogResponseRow(updated.Models, public)
	if !row.RuntimeOnly || row.Price.Prompt != 1 || row.BillingPrices[1].Price == nil ||
		!row.BillingPrices[1].Price.PromptRateKnown() || row.BillingPrices[1].Price.Completion != 2 {
		t.Fatalf("lost separate billing data: %+v", row)
	}
	after, err := os.ReadFile(h.configFilePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("price-only save rewrote configuration")
	}
	if patch(revision).Code != http.StatusPreconditionFailed {
		t.Fatal("stale price edit accepted")
	}
	doc, err := modelcatalog.Load(h.configFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Models) != 1 {
		t.Fatalf("price created inventory: %+v", doc.Models)
	}
	enable := func(names []string, rev string) *httptest.ResponseRecorder {
		return reviewedModelRequest(
			t, h.PatchModelCatalogEnabled, http.MethodPatch, "/model-catalog/enabled", rev,
			gin.H{"names": names, "enabled": false},
		)
	}
	targets := []string{"stored", public}
	if enable(targets, "").Code != 428 || enable(targets, catalog.Meta["impact_revision"].(string)).Code != 412 {
		t.Fatal("missing or stale revision accepted")
	}
	impact := updated.Meta["impact_revision"].(string)
	if enable([]string{"stored", "unrelated"}, impact).Code != 400 {
		t.Fatal("price-only ID accepted in batch")
	}
	h.cfg.APIKeys = append(h.cfg.APIKeys, "fixture-three")
	if enable(targets, impact).Code != 412 {
		t.Fatal("changed key impact accepted")
	}
	catalog = repairCatalogJSON[modelCatalogResponse](t, enable(targets, get().Meta["impact_revision"].(string)))
	if actual := get(); catalog.Meta["revision"] != actual.Meta["revision"] {
		t.Fatal("mutation revision did not match the stored catalog")
	}
	for _, name := range targets {
		if row, ok := findModelCatalogResponseRow(catalog.Models, name); !ok || row.Enabled || row.Requestable {
			t.Fatalf("disable %q: %+v", name, row)
		}
	}
}

func TestModelCatalogSelectiveDefaultsKeepPricesAndTombstones(t *testing.T) {
	const keepPrice, keepDeleted = "gpt-6-astra", "gpt-5.6-sol"
	doc := modelcatalog.DefaultFile()
	if !doc.RemoveModel(keepDeleted, modelcatalog.DefaultFile()) {
		t.Fatal("missing model")
	}
	doc.SetPrice(keepPrice, modelcatalog.Price{Prompt: 100})
	doc.EnsureModel("retired-test", false)
	doc.SetPrice("retired-test", modelcatalog.Price{Prompt: 123})
	model, ok := doc.Find(keepPrice)
	if !ok {
		t.Fatal("missing fixture")
	}
	model.DisplayName = "edited"
	model.Enabled = false
	h := repairCatalogFixture(t, doc)
	responsePreview := performManagementJSONRequest(
		t, h.GetModelCatalogDefaultUpdate, http.MethodGet, "/model-catalog/default-update", nil,
	)
	preview := repairCatalogJSON[modelcatalog.DefaultUpdatePreview](t, responsePreview)
	if !preview.Selective {
		t.Fatal("selective update unavailable")
	}
	p := usage.NewPersister(t.TempDir(), config.UsageRetention{Days: -1})
	p.Start(t.Context())
	defer p.Stop()
	h.usagePersister = p
	body := gin.H{
		"decisions": []modelcatalog.ApplyDecision{
			{Name: keepPrice, Action: "use_definition"}, {Name: keepDeleted, Action: "use_price"},
			{Name: "retired-test", Action: "remove_definition"},
		},
	}
	apply := func(revision string) *httptest.ResponseRecorder {
		return reviewedModelRequest(
			t, h.ApplyModelCatalogDefaultUpdate,
			http.MethodPost, "/model-catalog/default-update/apply", revision, body,
		)
	}
	if apply("").Code != 428 {
		t.Fatal("accepted unreviewed decisions")
	}
	response := repairCatalogJSON[struct {
		Result  modelcatalog.ApplyResult
		Catalog modelCatalogResponse
	}](t, apply(preview.Revision))
	if response.Result.Applied != 3 || response.Catalog.RecalculationPending ||
		p.RecalculateCostsStatus().Status != "idle" {
		t.Fatalf("unexpected apply outcome: %+v", response.Result)
	}
	if apply(preview.Revision).Code != 412 {
		t.Fatal("accepted stale decision")
	}
	stored, err := modelcatalog.Load(h.configFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if model, ok = stored.Find(keepPrice); !ok || model.Enabled || model.DisplayName == "edited" ||
		stored.Prices[keepPrice].Prompt != 100 {
		t.Fatal("definition replaced custom price or enablement")
	}
	if _, ok = stored.Find("retired-test"); ok || stored.Prices["retired-test"].Prompt != 123 {
		t.Fatal("removing a retired definition lost the custom price")
	}
	if _, ok = stored.Find(keepDeleted); ok || !slices.Contains(stored.RemovedDefaultModels, keepDeleted) ||
		stored.Prices[keepDeleted].Prompt == 0 {
		t.Fatal("price change restored deleted definition or lost price")
	}
}

func TestModelPricePreviewConfirmUsesReviewedEventsOnly(t *testing.T) {
	p := usage.NewPersister(t.TempDir(), config.UsageRetention{Days: -1})
	p.Start(t.Context())
	defer p.Stop()
	h := repairCatalogFixture(t, modelcatalog.File{Prices: map[string]modelcatalog.Price{"other": {Prompt: 9}}})
	p.SetPriceProvider(usage.BuildModelPriceProvider(h.configFilePath))
	h.usagePersister = p
	seed := func(payload string, count int) {
		t.Helper()
		result, err := p.ImportContext(t.Context(), []byte(payload))
		if err != nil || int(result.Added) != count {
			t.Fatalf("seed: %+v %v", result, err)
		}
	}
	seed(
		`[ {"timestamp":"2026-04-01T00:00:00Z","model":"selected","tokens":{"input_tokens":10,"total_tokens":10}},
	{"timestamp":"2026-04-01T00:20:00Z","model":"other","tokens":{"input_tokens":10,"total_tokens":10}},
	{"timestamp":"2026-04-01T01:00:00Z","model":"selected","tokens":{"input_tokens":10,"total_tokens":10}}]`, 3,
	)
	readCatalog := func() []byte {
		t.Helper()
		data, err := os.ReadFile(modelcatalog.Path(h.configFilePath))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	original := readCatalog()
	catalog := repairCatalogJSON[modelCatalogResponse](
		t,
		performManagementJSONRequest(t, h.GetModelCatalog, http.MethodGet, "/model-catalog", nil),
	)
	rev := catalog.Meta["revision"].(string)
	price := gin.H{"prompt": 3, "completion": 2, "cache_read": 0}
	scope := gin.H{"model": "selected", "from": "2026-04-01T00:00:00Z", "to": "2026-04-01T01:00:00Z"}
	preview := func(revision string) *httptest.ResponseRecorder {
		return reviewedModelRequest(
			t, h.PreviewCostRecalculation, http.MethodPost,
			"/usage/recalculate-costs/preview", revision, gin.H{"scope": scope, "price": price},
		)
	}
	if preview("").Code != 428 || preview("stale").Code != 412 {
		t.Fatal("unversioned candidate accepted")
	}
	result := repairCatalogJSON[struct {
		Preview usage.CostRecalculationPreview
	}](t, preview(rev)).Preview
	if result.EventCount != 1 || result.ChangedEvents != 1 || result.BeforeMicro != 0 || result.AfterMicro != 30 ||
		result.DeltaMicro != 30 || result.UnpricedBefore != 1 || result.UnpricedAfter != 0 ||
		result.FirstRequest == nil || result.LastRequest == nil || !result.FirstRequest.Equal(*result.LastRequest) ||
		result.Revision == "" || result.PriceRevision == "" {
		t.Fatalf("preview result: %+v", result)
	}
	if !bytes.Equal(original, readCatalog()) || p.RecalculateCostsStatus().Status != "idle" {
		t.Fatal("preview wrote data")
	}
	confirm := func(allow bool, preview usage.CostRecalculationPreview, revision string) *httptest.ResponseRecorder {
		return reviewedModelRequest(
			t, h.ConfirmCostRecalculation, http.MethodPost,
			"/usage/recalculate-costs/confirm", revision, gin.H{"confirm": allow, "preview": preview},
		)
	}
	if confirm(false, result, rev).Code != 400 || confirm(true, result, rev).Code != 412 {
		t.Fatal("unconfirmed or unsaved preview accepted")
	}
	seed(`[{"timestamp":"2026-04-01T00:10:00Z","model":"selected","tokens":{"input_tokens":10,"total_tokens":10}}]`, 1)
	catalog = repairCatalogJSON[modelCatalogResponse](
		t, reviewedModelRequest(
			t, h.PatchModelCatalogModel, http.MethodPatch, "/model-catalog", rev,
			gin.H{"name": "selected", "price": price, "recalculate_costs": false},
		),
	)
	if confirm(true, result, rev).Code != 412 {
		t.Fatal("old catalog revision accepted")
	}
	rev = catalog.Meta["revision"].(string)
	tampered := result
	tampered.MaxEventID++
	if confirm(true, tampered, rev).Code != 412 {
		t.Fatal("widened range accepted")
	}
	if response := confirm(true, result, rev); response.Code != 202 {
		t.Fatalf("confirmation: %d %s", response.Code, response.Body.String())
	}
	waitForCatalogRecalculation(t, p)
	if status := p.RecalculateCostsStatus(); status.ProcessedEvents != 1 || status.ChangedEvents != 1 ||
		status.TotalCost != 0.000030 {
		t.Fatalf("repricing scope: %+v", status)
	}
	from := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	events, total, err := p.QueryEventsContext(
		t.Context(), from, from.Add(2*time.Hour), usage.EventFilters{}, 1, 10, "timestamp", false,
	)
	if err != nil || total != 4 || len(events) != 4 {
		t.Fatalf("history: %d %v", total, err)
	}
	for _, event := range events {
		var want float64
		switch {
		case event.Timestamp.Equal(from):
			want = 0.000030
		case event.Model == "other":
			want = 0.000090
		}
		if event.PricingReceipt != nil || event.Cost != want {
			t.Fatalf("unreviewed cost or rewritten receipt: %+v", event)
		}
	}
	if confirm(true, result, rev).Code != 412 {
		t.Fatal("replayed changed preview accepted")
	}
}
