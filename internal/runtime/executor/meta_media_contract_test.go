package executor

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	core "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestMetaImageResponsesKeepsNativeToolContract(t *testing.T) {
	for _, stream := range []bool{false, true} {
		request := []byte(
			(`{"model":"muse-image-1.0","input":"synthetic","safety_identifier":"opaque-id","store":false,` +
				`"tools":[{"type":"image_generation","enable_image_search":false,"enable_web_search":false,` +
				`"enable_shell":false,"reasoning_strength":"low","size":"1792x1024","output_format":"webp"}]}`),
		)
		ctx := util.WithRoundTripper(
			t.Context(), devinTestRoundTripper(
				func(r *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					if r.URL.Path != "/v1/responses" || gjson.GetBytes(
						body, "model",
					).String() != "muse-image-1.0" || gjson.GetBytes(
						body, "safety_identifier",
					).String() != "opaque-id" || gjson.GetBytes(
						body, "tools.0.reasoning_strength",
					).String() != "low" || !gjson.GetBytes(
						body, "tools.0.enable_image_search",
					).Exists() || gjson.GetBytes(body, "tools.0.enable_image_search").Bool() {
						t.Fatalf("Meta Responses contract changed: %s", body)
					}
					wire := "data: " +
						(`{"type":"response.completed","response":{"id":"resp_image","object":"response",` +
							`"status":"completed","model":"muse-image-1.0","output":[{` +
							`"type":"image_generation_call","id":"ig_synthetic","status":"completed",` +
							`"result":"QUFB"}]}}`) + "\n\n"
					return &http.Response{
						StatusCode: 200, Request: r, Header: http.Header{"Content-Type": {"text/event-stream"}},
						Body: io.NopCloser(strings.NewReader(wire)),
					}, nil
				},
			),
		)
		executor := NewMetaExecutor(&config.Config{})
		auth := &coreauth.Auth{
			Provider: "meta", Attributes: map[string]string{
				"auth_kind": "apikey", "api_key": "synthetic-meta", "base_url": "https://api.meta.ai/v1",
			},
		}
		req := core.Request{Model: "muse-image-1.0", Payload: request}
		opts := core.Options{SourceFormat: translator.FormatOpenAIResponse, Stream: stream}
		payload := requireExecutorPayload(t, ctx, executor, auth, req, opts, stream)
		if !bytes.Contains(payload, []byte("image_generation_call")) || !bytes.Contains(payload, []byte("QUFB")) {
			t.Fatalf("Meta image Responses output lost: %s", payload)
		}
	}
}

func TestMuseImage2DedicatedEndpointsBillReturnedImages(t *testing.T) {
	const model = "muse-image-2.0"
	executor := NewMetaExecutor(&config.Config{})
	auth := &coreauth.Auth{
		Provider: "meta", Attributes: map[string]string{
			"auth_kind": "apikey", "api_key": "synthetic-meta", "base_url": "https://synthetic.example.test/v1",
		},
	}
	for _, path := range []string{codexImagesGenerationsPath, codexImagesEditsPath} {
		body := `{"model":"muse-image-2.0","prompt":"synthetic","n":3,"size":"1024x1536"}`
		if path == codexImagesEditsPath {
			body = `{"model":"muse-image-2.0","prompt":"edit","n":3,"images":[{"file_id":"source"}]}`
		}
		ctx, records := requestObservationCapture(t)
		ctx = util.WithRoundTripper(
			ctx, devinTestRoundTripper(
				func(r *http.Request) (*http.Response, error) {
					got, err := io.ReadAll(r.Body)
					if err != nil || r.URL.Path != path || string(got) != body {
						t.Fatalf("unexpected image request %s: %s (%v)", r.URL.Path, got, err)
					}
					return &http.Response{
						StatusCode: 200, Request: r, Header: http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(strings.NewReader(`{"data":[{"b64_json":"AA=="},{"b64_json":"AQ=="}]}`)),
					}, nil
				},
			),
		)
		req := core.Request{Model: model, Payload: []byte(body)}
		if _, err := executor.Execute(ctx, auth, req, codexOpenAIImageTestOptions(path, false)); err != nil {
			t.Fatal(err)
		}
		billing := requestObservationRecord(t, records).BillingMetadata
		if billing == nil || !billing.ChargesReported || len(billing.Charges) != 1 ||
			billing.Charges[0].Kind != "generated_image" || billing.Charges[0].Unit != "image" ||
			billing.Charges[0].Quantity != 2 {
			t.Fatalf("%s billing = %+v", path, billing)
		}
	}
}

func TestMuseImage2RejectsResponses(t *testing.T) {
	req := core.Request{Model: "muse-image-2.0", Payload: []byte(`{"model":"muse-image-2.0","input":"test"}`)}
	opts := core.Options{SourceFormat: translator.FormatOpenAIResponse}
	_, err := NewMetaExecutor(&config.Config{}).prepareResponsesRequest(t.Context(), req, opts, true)
	if err == nil || statusErrCode(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "images/edits") {
		t.Fatalf("unsupported Responses request: %v", err)
	}
}

func TestMetaTranscriptionErrorsRemainFailures(t *testing.T) {
	body, contentType := mediaSyntheticAudio(t)
	auth := &coreauth.Auth{
		Provider: "meta", Attributes: map[string]string{
			"auth_kind": "apikey", "api_key": "synthetic-meta", "base_url": "https://api.meta.ai/v1",
		},
	}
	opts := core.Options{
		SourceFormat: translator.FromString(metaAudioFormat),
		Headers:      http.Header{"Content-Type": {contentType}, "Accept": {"application/json"}},
	}
	req := core.Request{Model: "muse-voice-transcribe-1.0", Payload: body}
	for _, code := range []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusInternalServerError} {
		ctx := util.WithRoundTripper(
			t.Context(), devinTestRoundTripper(
				func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: code, Request: r,
						Header: http.Header{"Content-Type": {"application/json"}, "Retry-After": {"5"}},
						Body:   io.NopCloser(strings.NewReader(`{"error":{"message":"synthetic provider rejection"}}`)),
					}, nil
				},
			),
		)
		if _, err := NewMetaExecutor(&config.Config{}).Execute(
			ctx, auth, req, opts,
		); err == nil || statusErrCode(err) != code {
			t.Fatalf("status %d returned error %v", code, err)
		}
	}
	ctx := util.WithRoundTripper(
		t.Context(), devinTestRoundTripper(
			func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: 200, Request: r, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(
						&auditImageFinalRead{
							payload: []byte(`{"transcript":"partial"`), err: io.ErrUnexpectedEOF,
						},
					),
				}, nil
			},
		),
	)
	if _, err := NewMetaExecutor(&config.Config{}).Execute(ctx, auth, req, opts); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("partial transcription became success: %v", err)
	}
}
