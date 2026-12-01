package executor

import (
	"strings"
	"testing"
)

func TestStreamResponseModelObserver_RepeatedEmptyDataBounded(t *testing.T) {
	reporter := &usageReporter{provider: "openai-compat", model: "dall-e-3"}
	buffer := streamUsageBuffer{modelReporter: reporter}
	emptyDataChunk := []byte(strings.Repeat("data:\n", 100))
	for range 50 {
		buffer.observeOpenAIStreamChunk(emptyDataChunk)
		if len(buffer.modelLines) > maxStreamModelEventLines || buffer.modelBytes > maxStreamModelEventBytes {
			t.Fatalf("model event exceeded budget: lines=%d bytes=%d", len(buffer.modelLines), buffer.modelBytes)
		}
	}
	if len(buffer.modelLines) != 0 || buffer.modelBytes != 0 || !buffer.modelOverflow {
		t.Fatalf(
			"overflow event retained state: lines=%d bytes=%d overflow=%t",
			len(buffer.modelLines), buffer.modelBytes, buffer.modelOverflow,
		)
	}

	buffer.observeOpenAIStreamChunk([]byte("\n\nevent: completion\ndata: {\"model\":\"dall-e-3\"}\n\n"))
	buffer.flushOpenAIStream()
	if served, _ := reporter.responseModelSnapshot(); served != "dall-e-3" {
		t.Fatalf("response model = %q, want dall-e-3", served)
	}
	if len(buffer.modelLines) != 0 || buffer.modelBytes != 0 || buffer.modelOverflow {
		t.Fatal("valid event did not clear the model observation overflow state")
	}
}

func TestStreamResponseModelObserver_EventOverflowDropsEventUntilBoundary(t *testing.T) {
	reporter := &usageReporter{provider: "openai-compat", model: "dall-e-3"}
	buffer := streamUsageBuffer{modelReporter: reporter}
	buffer.observeOpenAIStreamChunk(
		[]byte(`data: {"type":"response.completed",` +
			`"response":{"model":"wrong-leading-model"}}` + "\n"),
	)
	line := []byte("data: " + strings.Repeat("x", 1024) + "\n")
	for range 100 {
		buffer.observeOpenAIStreamChunk(line)
		if len(buffer.modelLines) > maxStreamModelEventLines || buffer.modelBytes > maxStreamModelEventBytes {
			t.Fatalf("model event exceeded budget: lines=%d bytes=%d", len(buffer.modelLines), buffer.modelBytes)
		}
	}
	if len(buffer.modelLines) != 0 || buffer.modelBytes != 0 || !buffer.modelOverflow {
		t.Fatalf(
			"overflow event retained state: lines=%d bytes=%d overflow=%t",
			len(buffer.modelLines), buffer.modelBytes, buffer.modelOverflow,
		)
	}
	buffer.observeOpenAIStreamChunk([]byte("data: {\"model\":\"wrong-before-boundary\"}\n"))
	if served, _ := reporter.responseModelSnapshot(); served != "" {
		t.Fatalf("model from overflowed event was observed before its boundary: %q", served)
	}

	buffer.observeOpenAIStreamChunk([]byte("\n\ndata: {\"model\":\"dall-e-3\"}\n\n"))
	buffer.flushOpenAIStream()
	if served, _ := reporter.responseModelSnapshot(); served != "dall-e-3" {
		t.Fatalf("response model = %q, want dall-e-3", served)
	}
	if len(buffer.modelLines) != 0 || buffer.modelBytes != 0 || buffer.modelOverflow {
		t.Fatal("event boundary did not restore model observation")
	}
}

func TestStreamResponseModelObserver_ReporterStaysDiscardedUntilBlankLine(t *testing.T) {
	ctx, records := requestObservationCapture(t)
	reporter := newUsageReporter(ctx, "openai-compat", "requested", nil)
	ctx = reporter.withContext(ctx)
	appendAPIResponseChunk(ctx, nil, []byte("data: {\"model\":\"before-overflow\"}\r\n"))
	appendAPIResponseChunk(ctx, nil, []byte("data: "+strings.Repeat("x", maxStreamModelEventBytes)))
	appendAPIResponseChunk(ctx, nil, []byte("\r\n \r\ndata: {\"model\":\"still-discarded\"}"))
	if served, _ := reporter.responseModelSnapshot(); served != "" {
		t.Fatalf("discarded event reported a model: %q", served)
	}
	appendAPIResponseChunk(ctx, nil, []byte("\r\n\r\ndata: {\"model\":\"retained\"}\r\n\r\n"))
	reporter.ensurePublished(ctx)
	if record := requestObservationRecord(t, records); record.ResponseModel != "retained" {
		t.Fatalf("published response model = %q, want retained", record.ResponseModel)
	}
}

func TestStreamResponseModelObserver_OversizedSinglePayloadKeepsUsage(t *testing.T) {
	reporter := &usageReporter{provider: "openai-compat", model: "dall-e-3"}
	buffer := streamUsageBuffer{modelReporter: reporter}
	buffer.observeOpenAIStreamChunk(
		[]byte(`data: {"model":"oversized",` +
			`"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5},"data":"` +
			strings.Repeat("x", maxStreamModelEventBytes) + "\"}\n\n"),
	)
	if served, _ := reporter.responseModelSnapshot(); served != "" {
		t.Fatalf("oversized event reported a model: %q", served)
	}
	if detail, ok := buffer.detailValue(); !ok || detail.TotalTokens != 5 {
		t.Fatalf("observed usage = %+v, present=%t, want 5 tokens", detail, ok)
	}
}
