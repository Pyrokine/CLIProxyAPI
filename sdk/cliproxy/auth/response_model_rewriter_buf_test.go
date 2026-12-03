package auth

import (
	"strings"
	"testing"
)

func TestStreamRewriterKeepsSplitTailAfterMalformedEvent(t *testing.T) {
	r := NewStreamRewriter(StreamRewriteOptions{RewriteModel: "alias"})
	malformed := "event: bad\ndata: {invalid}\n\n"
	if got := string(r.RewriteChunk([]byte(malformed + `data: {"interaction":{"model":"up`))); got != malformed {
		t.Fatalf("first chunk = %q, want malformed event unchanged", got)
	}
	const want = "data: {\"interaction\":{\"model\":\"alias\"}}\n\n"
	if got := string(r.RewriteChunk([]byte("stream\"}}\n\n"))); got != want {
		t.Fatalf("second chunk = %q, want %q", got, want)
	}
	if got := r.Finish(); len(got) != 0 {
		t.Fatalf("unexpected flush: %q", got)
	}
}

func TestStreamRewriterRewritesLargeCompleteEventAfterMetadata(t *testing.T) {
	r := NewStreamRewriter(StreamRewriteOptions{RewriteModel: "alias"})
	if got := r.RewriteChunk([]byte("id: 1")); len(got) != 0 {
		t.Fatalf("metadata emitted early: %q", got)
	}
	value := strings.Repeat("x", maxPendingBufSize)
	got := string(
		r.RewriteChunk([]byte("data: {\"interaction\":{\"model\":\"upstream\"},\"text\":\"" + value + "\"}\n\n")),
	)
	want := "id: 1\ndata: {\"interaction\":{\"model\":\"alias\"},\"text\":\"" + value + "\"}\n\n"
	if got != want {
		t.Fatal("large frame lost its metadata, alias, or payload")
	}
}

func TestStreamRewriterRewritesOversizedCompleteChunks(t *testing.T) {
	const model = `"model":"upstream"`
	const alias = `"model":"alias"`
	body := "{" + model + `,"text":"` + strings.Repeat("x", maxPendingBufSize) + `"}`
	for _, tc := range []struct{ name, chunk string }{
		{"raw JSON", body},
		{"undelimited SSE", "data: " + body},
		{"framed SSE", "event: response.completed\ndata: " + body + "\n\n"},
		{"complete LF frame and oversized tail", "data: {" + model + "}\n\n" + "data: " + body[:len(body)-2]},
		{"complete CRLF frame and oversized tail", "data: {" + model + "}\r\n\r\n" + "data: " + body[:len(body)-2]},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				r := NewStreamRewriter(StreamRewriteOptions{RewriteModel: "alias"})
				got := r.RewriteChunk([]byte(tc.chunk))
				want := strings.Replace(tc.chunk, model, alias, 1)
				if string(got) != want || len(r.pendingBuf) != 0 || len(r.Finish()) != 0 {
					t.Fatalf("large chunk lost its alias or payload, or was retained; got %d bytes", len(got))
				}
			},
		)
	}
}

func TestRewriteModelInResponseUsesInteractionAlias(t *testing.T) {
	const want = `{"interaction":{"model":"alias","id":"interaction-1"}}`
	got := string(rewriteModelInResponse([]byte(`{"interaction":{"model":"actual","id":"interaction-1"}}`), "alias"))
	if got != want {
		t.Fatalf("response = %q, want %q", got, want)
	}
}
