package usage

import (
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
)

func TestPublishedReferencePricesByChannel(t *testing.T) {
	pricing := defaultConditionalSnapshot()
	for _, tc := range []struct {
		model, provider, region, speed string
		input, read, five, hour, micro int64
		status                         CostStatus
	}{
		{"claude-opus-5-6", "claude", "global", "standard", 1000, 1000, 1000, 1000, 37200, costStatusComplete},
		{"claude-sonnet-5-6", "claude", "us", "batch", 1000, 1000, 1000, 1000, 10230, costStatusComplete},
		{"glm-5.4", "openai-compatibility", "global", "standard", 1000, 1000, 0, 0, 6060, costStatusComplete},
		{"MiniMax-M4", "openai-compatibility", "us", "standard", 1000, 1000, 0, 0, 5925, costStatusComplete},
		{"MiniMax-M4-Highspeed", "claude", "global", "standard", 1000, 1000, 0, 0, 7900, costStatusComplete},
		{
			"kimi-k3.2-flash", "openai-compatibility", "global", "standard",
			1000, 1000, 1000, 1000, 2406, costStatusComplete,
		},
		{"kimi-k3.2-flash", "kimi", "global", "standard", 1000, 1000, 1000, 1000, 0, CostStatusUnpriced},
		{"qwen4-35b-a3b", "qwen-api", "Singapore", "standard", 1000, 1000, 1000, 1000, 618, costStatusComplete},
		{"qwen4-35b-a3b", "qwen-api", "Global", "standard", 1000, 1000, 1000, 1000, 583, costStatusComplete},
		{"qwen4-max", "qwen-api", "Singapore", "standard", 1000, 1000, 0, 0, 0, CostStatusUnpriced},
		{"qwen4-max", "qwen-api", "US (Virginia)", "standard", 1000, 1000, 0, 0, 0, CostStatusUnpriced},
		{"qwen4-max", "qwen-api", "Virginia", "standard", 1000, 0, 0, 0, 6000, costStatusComplete},
		{"qwen4-max", "qwen-api", "Virginia", "standard", 1000, 2000, 2000, 2000, 6000, costStatusPartial},
		{"qwen4-max", "qwen-api", "International", "standard", 1000, 2000, 2000, 2000, 15900, costStatusComplete},
		{"qwen3.8-omni-flash", "qwen-api", "Global", "standard", 1000, 1000, 0, 0, 509, costStatusComplete},
		{"qwen3.7-plus", "qwen-api", "International", "standard", 256000, 0, 0, 0, 104000, costStatusComplete},
		{"qwen3.7-plus", "qwen-api", "International", "standard", 256001, 0, 0, 0, 312001, costStatusComplete},
		{"qwen3.7-plus", "qwen-api", "International", "standard", 1000, 1000, 0, 0, 2000, costStatusPartial},
		{"grok-4.7", "xai", "us", "fast", 199000, 1000, 0, 0, 1779800, costStatusComplete},
		{"grok-4.7-build-fast", "xai", "global", "standard", 199000, 1000, 0, 0, 1213500, costStatusComplete},
		{"muse-ember-1.1", "meta", "global", "standard", 201000, 1000, 0, 0, 14422, costStatusComplete},
	} {
		detail := conditionalPricingDetail(tc.model, tc.provider, tc.input, tc.read, tc.five, tc.hour, 0, 0, 1000)
		detail.Timestamp = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		detail.BillingMetadata.Region = tc.region
		detail.ResponseSpeed = tc.speed
		if tc.speed == "fast" {
			detail.ResponseSpeed, detail.ResponseServiceTier = "", "priority"
		}
		cost, _, err := buildPricingReceipt(&detail, pricing, detail.Timestamp)
		if err != nil || cost.Status != tc.status || cost.Micro != tc.micro {
			t.Errorf("%s/%s/%s: %+v, %v; want %d/%s", tc.model, tc.provider, tc.region, cost, err, tc.micro, tc.status)
		}
	}
}

func TestNanoBananaThinkingAndImageCharges(t *testing.T) {
	const prompt = `"promptTokenCount":1000,"cachedContentTokenCount":0,` +
		`"promptTokensDetails":[{"modality":"TEXT","tokenCount":1000}]`
	const image = `"candidatesTokenCount":1000,"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1000}]`
	const thoughts = `"thoughtsTokenCount":200`
	pricing := defaultConditionalSnapshot()
	for _, protocol := range []string{"gemini", "interactions"} {
		check := func(name string, parsed coreusage.Detail, wantCost, unpriced int64) {
			t.Helper()
			provider := "gemini"
			if protocol == "interactions" {
				provider = "gemini-interactions"
			}
			parsed = coreusage.EnsureTokenBreakdownForProvider(parsed, provider, "")
			if parsed.BillingMetadata == nil {
				t.Fatalf("%s/%s: missing billing metadata", protocol, name)
			}
			parsed.BillingMetadata.Region, parsed.BillingMetadata.ChargesReported = "global", true
			detail := FlatDetail{
				Timestamp: time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC), Model: "gemini-nano-banana-3",
				Provider: provider, ResponseServiceTier: "default", BillingMetadata: parsed.BillingMetadata,
				CacheReadReported: parsed.CacheReadReported, CacheWriteReported: parsed.CacheWriteReported,
				AccountingVersion: coreusage.TokenAccountingSchemaVersion, TokenBreakdown: parsed.TokenBreakdown,
				Tokens: normaliseDetail(parsed),
			}
			cost, receipt, err := buildPricingReceipt(&detail, pricing, detail.Timestamp)
			status := costStatusComplete
			if unpriced > 0 {
				status = costStatusPartial
			}
			if err != nil || cost.Micro != wantCost || cost.Status != status ||
				receipt.Coverage.ReasoningTokens != 200 || receipt.Coverage.UnpricedTokens != unpriced ||
				receipt.Coverage.TotalTokens != 2200 {
				t.Errorf("%s/%s: cost=%+v, receipt=%+v, error=%v", protocol, name, cost, receipt, err)
			}
		}
		full := `{"usageMetadata":{` + prompt + `,` + image + `,` + thoughts + `,"totalTokenCount":2200}}`
		check("full", executor.ParsePluginExecutorResponseUsage(protocol, []byte(full)), 33000, 0)
		missing := `{"usageMetadata":{` + prompt + `,"candidatesTokenCount":1000,` + thoughts + `}}`
		check("unknown output", executor.ParsePluginExecutorResponseUsage(protocol, []byte(missing)), 3000, 1000)
		stream := executor.NewPluginExecutorStreamUsage(protocol)
		for _, fields := range []string{prompt, `"thoughtsTokenCount":75`, thoughts, thoughts, image} {
			stream.ObserveLine([]byte(`data: {"usageMetadata":{` + fields + `}}`))
		}
		parsed, ok := stream.Detail()
		if !ok {
			t.Fatal("missing stream usage")
		}
		check("stream", parsed, 33000, 0)
	}
}

func TestMetaPublishedUnitPrices(t *testing.T) {
	pricing := defaultConditionalSnapshot()
	for _, tc := range []struct {
		model, at, kind, unit string
		input, micro          int64
	}{
		{"muse-ember-1.1", "2026-12-16T07:59:59Z", "web_search", "query", 1000, 5000},
		{"muse-ember-1.1", "2026-12-16T08:00:00Z", "web_search", "query", 1000, 5070},
		{"muse-image-2.0", "2026-12-24T00:00:00Z", "generated_image", "image", 0, 20000},
		{"muse-video-2.0", "2026-12-24T00:00:00Z", "video_input", "second", 0, 160000},
		{"muse-video-2.0", "2026-12-24T00:00:00Z", "video_output", "second", 0, 160000},
	} {
		at, err := time.Parse(time.RFC3339, tc.at)
		if err != nil {
			t.Fatal(err)
		}
		detail := conditionalPricingDetail(tc.model, "meta", tc.input, 0, 0, 0, 0, 0, 0)
		detail.Timestamp = at
		detail.BillingMetadata.Charges = []coreusage.BillingQuantity{{Kind: tc.kind, Unit: tc.unit, Quantity: 2}}
		cost, _, err := buildPricingReceipt(&detail, pricing, at)
		if err != nil || cost.Micro != tc.micro || cost.Status != costStatusComplete {
			t.Errorf("%s/%s at %s: %+v, %v; want %d", tc.model, tc.kind, tc.at, cost, err, tc.micro)
		}
	}
}
