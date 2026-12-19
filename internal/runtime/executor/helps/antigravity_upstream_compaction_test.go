package helps

import (
	"strings"
	"testing"
)

func TestAntigravitySummaryCandidateArrayPriority(t *testing.T) {
	const candidates = `[{"content":{"parts":[{"thought":true,"text":"private thought"},{"text":"summary"}]}}]`
	for _, value := range []string{`null`, `{}`, `"invalid"`} {
		body := []byte(`{"response":{"candidates":` + value + `},"candidates":` + candidates + `}`)
		got, err := ExtractAntigravitySummaryText(body)
		if err != nil || got != "summary" {
			t.Fatalf("non-array nested candidate masked summary: %q, %v", got, err)
		}
	}
	for _, body := range []string{
		`{"response":{"candidates":[]},"candidates":` + candidates + `}`,
		`{"response":{"candidates":{}},"candidates":null}`,
	} {
		if got, err := ExtractAntigravitySummaryText([]byte(body)); err == nil || strings.Contains(got, "summary") {
			t.Fatalf("missing/empty authoritative candidates produced summary: %q, %v", got, err)
		}
	}
	body := []byte(`{"response":{"candidates":` + candidates +
		`},"candidates":[{"content":{"parts":[{"text":"hidden"}]}}]}`)
	if got, err := ExtractAntigravitySummaryText(body); err != nil || got != "summary" {
		t.Fatalf("nested candidate array lost priority: %q, %v", got, err)
	}
}
