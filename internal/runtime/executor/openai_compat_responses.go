package executor

import (
	"bufio"
	"bytes"
	"context"
	"net/http"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (e *OpenAICompatExecutor) textEndpoint(
	auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseModel string,
) (translator.Format, string) {
	if opts.Alt == "responses/compact" {
		return translator.FormatOpenAIResponse, "/responses/compact"
	}
	if channel := e.resolveCompatConfig(auth, req); channel != nil {
		format := channel.APIFormat
		model := helps.OpenAICompatibilityModelFor(channel, baseModel, payloadRequestedModel(opts, req.Model))
		if model != nil && model.APIFormat != "" {
			format = model.APIFormat
		}
		if format == "responses" {
			return translator.FormatOpenAIResponse, "/responses"
		}
	}
	return translator.FormatOpenAI, "/chat/completions"
}

func isResponsesWireFormat(format translator.Format) bool {
	return format == translator.FormatOpenAIResponse || format == translator.FormatCodex
}

func prepareOpenAIResponsesBody(
	body, source []byte, from translator.Format, model string, stream bool,
) ([]byte, error) {
	body = helps.SetStringIfDifferent(body, "model", model)
	body = helps.SetBoolIfDifferent(body, "stream", stream)
	if isResponsesWireFormat(from) {
		return body, nil
	}
	// The checked Chat and Claude translators target Codex. Retain the caller's controls on a generic endpoint.
	var err error
	for _, key := range []string{"temperature", "top_p", "store", "service_tier", "prompt_cache_key", "include"} {
		if value := gjson.GetBytes(source, key); value.Exists() {
			body, err = sjson.SetRawBytes(body, key, []byte(value.Raw))
			if err != nil {
				return nil, err
			}
		}
	}
	if !gjson.GetBytes(source, "include").Exists() {
		body, err = sjson.DeleteBytes(body, "include")
		if err != nil {
			return nil, err
		}
	}
	if !gjson.GetBytes(source, "reasoning_effort").Exists() && !gjson.GetBytes(source, "thinking").Exists() &&
		!gjson.GetBytes(source, "output_config.effort").Exists() {
		body, err = sjson.DeleteBytes(body, "reasoning.effort")
	}
	return body, err
}

func openAICompatResponsesStatus(body []byte) error {
	root := gjson.ParseBytes(body)
	status := root.Get("status").String()
	if (status == "completed" || status == "incomplete") && root.Get("output").IsArray() {
		return nil
	}
	return openAICompatResponseFailure(
		statusErr{code: http.StatusBadGateway, msg: "upstream did not return a terminal Responses object"},
		cliproxyexecutor.ExecutionOutcomeUnknown,
	)
}

func (e *OpenAICompatExecutor) forwardResponsesStream(
	ctx context.Context, response *http.Response, out chan<- cliproxyexecutor.StreamChunk,
	req cliproxyexecutor.Request, opts cliproxyexecutor.Options, translated []byte, reporter *usageReporter,
) {
	defer close(out)
	defer closeOpenAICompatBody(response.Body)
	downstream := cliproxyexecutor.ResponseFormatOrSource(opts)
	var observed streamUsageBuffer
	var state any
	fail := func(err error, outcome cliproxyexecutor.ExecutionOutcome) {
		err = openAICompatResponseFailure(err, outcome)
		recordAPIResponseError(ctx, e.cfg, err)
		reporter.publishFailureWithDetail(ctx, observed.detail, err)
		_ = sendStreamChunk(ctx, out, cliproxyexecutor.StreamChunk{Err: err})
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Split(scanSSEFrame)
	scanner.Buffer(nil, maxStreamUsageLineBytes)
	for scanner.Scan() {
		frame := scanner.Bytes()
		appendAPIResponseChunk(ctx, e.cfg, frame)
		data, hasData, valid := sseDataPayload(frame)
		if !hasData {
			if payload := bytes.TrimSpace(frame); gjson.ValidBytes(payload) && gjson.ParseBytes(payload).IsObject() {
				observeOpenAICompatUsage(&observed, reporter, payload)
				if err := openAICompatJSONError(payload, response.Header); err != nil {
					fail(err, cliproxyexecutor.ExecutionOutcomeFailed)
					return
				}
				break
			}
			if openAICompatSSEErrorEvent(frame) {
				fail(
					statusErr{code: http.StatusBadGateway, msg: "upstream error event without data"},
					cliproxyexecutor.ExecutionOutcomeFailed,
				)
				return
			}
			continue
		}
		if !valid || !gjson.ParseBytes(data).IsObject() {
			break
		}
		observeResponseTokenEvent(ctx, data)
		observeOpenAICompatUsage(&observed, reporter, data)
		if !isCompleteSSEFrame(frame) {
			break
		}
		var header string
		for line := range bytes.SplitSeq(frame, []byte("\n")) {
			if name, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("event:")); ok {
				header = string(bytes.TrimSpace(name))
			}
		}
		originalKind := gjson.GetBytes(data, "type").String()
		if originalKind == "" && header != "" {
			data = helps.SetStringIfDifferent(data, "type", header)
		}
		data = normalizeResponsesDone(data)
		root := gjson.ParseBytes(data)
		kind := root.Get("type").String()
		if openAICompatErrorEvent(kind) || openAICompatHasResponseError(root) {
			fail(
				openAICompatStatusError(openAICompatEnvelopeStatus(root), data, response.Header),
				cliproxyexecutor.ExecutionOutcomeFailed,
			)
			return
		}
		terminal := kind == "response.completed" || kind == "response.incomplete"
		if terminal {
			status := root.Get("response.status").String()
			if !root.Get("response").IsObject() || status != "" && "response."+status != kind {
				break
			}
		}
		upstream := translator.FormatCodex
		var input []byte
		if isResponsesWireFormat(downstream) {
			upstream = downstream
			if kind == originalKind && (header == "" || header == kind) {
				input = bytes.Clone(frame)
			} else if header != "" && kind != "" && !strings.ContainsAny(kind, "\r\n") {
				input = append([]byte("event: "+kind+"\n"), encodeSSEDataFrame(data)...)
			}
		}
		if input == nil {
			input = encodeSSEDataFrame(data)
		}
		chunks := translator.TranslateStream(
			ctx, upstream, downstream, req.Model, opts.OriginalRequest, translated, input, &state,
		)
		if err := translator.ResponseTranslationError(&state); err != nil {
			fail(err, cliproxyexecutor.ExecutionOutcomeFailed)
			return
		}
		if !sendStreamPayloads(ctx, out, chunks) {
			break
		}
		if terminal && len(chunks) > 0 {
			completed := context.WithoutCancel(ctx)
			if !observed.publish(completed, reporter) {
				reporter.ensurePublished(completed)
			}
			return
		}
	}
	err := scannerOrContextError(ctx, scanner)
	if err == nil {
		err = statusErr{code: http.StatusBadGateway, msg: "Responses stream ended without a valid terminal event"}
	}
	fail(err, cliproxyexecutor.ExecutionOutcomeUnknown)
}
