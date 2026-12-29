package openai

import (
	"math"
	"testing"

	"github.com/tidwall/gjson"
)

func TestGeminiUsageValidatesAndAddsOutputTokens(t *testing.T) {
	var usage GeminiUsage
	usage.Update(
		gjson.Parse(
			`{
		"promptTokenCount":12,
		"candidatesTokenCount":7,
		"thoughtsTokenCount":5,
		"totalTokenCount":24,
		"cachedContentTokenCount":3
	}`,
		),
	)

	if !usage.Seen || usage.PromptTokens != 12 || usage.OutputTokens() != 12 ||
		usage.ThoughtTokens != 5 || usage.TotalTokens != 24 || usage.CachedTokens != 3 {
		t.Fatalf("unexpected usage: %#v", usage)
	}
}

func TestGeminiUsageRejectsInvalidCountsAndOverflow(t *testing.T) {
	var usage GeminiUsage
	usage.Update(
		gjson.Parse(
			`{
		"promptTokenCount":-1,
		"candidatesTokenCount":1.5,
		"thoughtsTokenCount":"4",
		"totalTokenCount":null
	}`,
		),
	)
	if usage.PromptTokens != 0 || usage.CandidateTokens != 0 || usage.ThoughtTokens != 0 ||
		usage.TotalTokens != 0 || usage.OutputTokens() != 0 {
		t.Fatalf("invalid counters were accepted: %#v", usage)
	}

	usage.CandidateTokens = math.MaxInt64
	usage.ThoughtTokens = 1
	if got := usage.OutputTokens(); got != 0 {
		t.Fatalf("overflowing output total = %d, want 0", got)
	}
}

func TestGeminiUsageAccumulatesAcrossChunks(t *testing.T) {
	var usage GeminiUsage
	usage.Update(gjson.Parse(`{"promptTokenCount":9,"candidatesTokenCount":2}`))
	usage.Update(gjson.Parse(`{"thoughtsTokenCount":4,"candidatesTokenCount":-1}`))

	if usage.PromptTokens != 9 || usage.CandidateTokens != 2 || usage.ThoughtTokens != 4 ||
		usage.OutputTokens() != 6 {
		t.Fatalf("usage was not accumulated: %#v", usage)
	}
}

func TestGeminiUsageTypedSnakeAliases(t *testing.T) {
	var usage GeminiUsage
	usage.Update(
		gjson.Parse(
			`{"promptTokenCount":null,"prompt_token_count":3,` +
				`"candidatesTokenCount":false,"candidates_token_count":2,` +
				`"thoughts_token_count":1,"total_token_count":6,` +
				`"cachedContentTokenCount":0,"cached_content_token_count":2}`,
		),
	)
	if usage.PromptTokens != 3 || usage.CandidateTokens != 2 || usage.ThoughtTokens != 1 ||
		usage.TotalTokens != 6 || !usage.HasCachedTokens || usage.CachedTokens != 0 {
		t.Fatalf("usage aliases: %#v", usage)
	}
	usage.Update(gjson.Parse(`{"candidatesTokenCount":"wrong","candidates_token_count":4}`))
	if usage.CandidateTokens != 4 {
		t.Fatalf("invalid canonical hid valid alias: %#v", usage)
	}
}
