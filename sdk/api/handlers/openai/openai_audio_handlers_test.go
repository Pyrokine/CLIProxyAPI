package openai

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	runtimeexecutor "github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/gin-gonic/gin"
)

const (
	metaASRFixturePath  = "/v1/asr/transcribe"
	metaASRFixtureModel = "muse-voice-transcribe-1.0"
	metaASRFixtureWire  = "data: {\"transcript\":\"synthetic\"}\r\n\r\n"
)

type metaASRFixtureReader func([]byte) (int, error)

func (read metaASRFixtureReader) Read(p []byte) (int, error) { return read(p) }

type metaASRFixtureWriter struct {
	*openAIStreamDeliveryWriter
	flush func() error
}

func (w *metaASRFixtureWriter) FlushError() error { return w.flush() }

func metaASRFixtureRequest(t *testing.T, ctx context.Context) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("request", `{"model":"`+metaASRFixtureModel+`"}`); err != nil {
		t.Fatal(err)
	}
	if err := form.WriteField("audio", "RIFFsyntheticWAVE"); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, metaASRFixturePath+"?sessionId=fixture", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Accept", "text/event-stream")
	return req
}

func metaASRFixtureHandler(
	t *testing.T, transport http.RoundTripper, hook coreauth.Hook,
) *APIHandler {
	t.Helper()
	manager := coreauth.NewManager(nil, nil, hook)
	manager.RegisterExecutor(
		&mediaTransportExecutor{
			ProviderExecutor: runtimeexecutor.NewMetaExecutor(&config.Config{}), transport: transport,
		},
	)
	auth := &coreauth.Auth{
		ID: t.Name(), Provider: "meta", Status: coreauth.StatusActive,
		Attributes: map[string]string{"auth_kind": "apikey", "api_key": "fixture", "base_url": "https://meta.test/v1"},
	}
	if _, err := manager.Register(t.Context(), auth); err != nil {
		t.Fatal(err)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: metaASRFixtureModel}})
	manager.RefreshSchedulerEntry(auth.ID)
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	return NewAPIHandler(handlers.NewBaseAPIHandlers(&config.SDKConfig{}, manager))
}

func TestMetaASRStreamDeliveryOutcome(t *testing.T) {
	gin.SetMode(gin.TestMode)
	writeFailure := errors.New("fixture ASR write failure")
	flushFailure := errors.New("fixture ASR flush failure")
	for _, scenario := range []struct {
		name      string
		failure   error
		flushes   int
		status    int
		body      string
		mediaType string
	}{
		{"success", nil, 2, 200, metaASRFixtureWire, "text/event-stream"},
		{"write", writeFailure, 0, 200, "", "text/event-stream"},
		{"short write", io.ErrShortWrite, 0, 200, "", "text/event-stream"},
		{"payload flush", flushFailure, 1, 200, metaASRFixtureWire, "text/event-stream"},
		{"terminal flush", flushFailure, 2, 200, metaASRFixtureWire, "text/event-stream"},
		{"cancel", context.Canceled, 1, 200, metaASRFixtureWire, "text/event-stream"},
		{"upstream bootstrap", errors.New("meta upstream returned HTTP 400"), 1, 400, `"error":`, "application/json"},
		{
			"upstream read", io.ErrUnexpectedEOF, 2, 200, metaASRFixtureWire + "\nevent: error\ndata: ",
			"text/event-stream",
		},
	} {
		t.Run(
			scenario.name, func(t *testing.T) {
				wantSuccess := scenario.failure == nil
				canceled := errors.Is(scenario.failure, context.Canceled)
				ctx, stop := context.WithTimeout(t.Context(), 4*time.Second)
				defer stop()
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				upstreamCanceled := make(chan struct{})
				hook := &responsesImagesDeliveryHook{results: make(chan coreauth.Result, 2)}
				transport := mediaRegressionTransport(
					func(r *http.Request) (*http.Response, error) {
						if r.URL.Path != metaASRFixturePath || r.URL.Query().Get("sessionId") != "fixture" ||
							r.Header.Get("Accept") != "text/event-stream" {
							t.Errorf("upstream request: %s %v", r.URL, r.Header)
						}
						var body io.Reader = strings.NewReader(metaASRFixtureWire)
						status, mediaType := http.StatusOK, "text/event-stream"
						switch scenario.name {
						case "cancel":
							body = io.MultiReader(
								body, metaASRFixtureReader(
									func([]byte) (int, error) {
										<-r.Context().Done()
										close(upstreamCanceled)
										return 0, r.Context().Err()
									},
								),
							)
						case "upstream bootstrap":
							status, mediaType = http.StatusBadRequest, "application/json"
							body = strings.NewReader(`{"error":{"message":"fixture upstream rejection"}}`)
						case "upstream read":
							body = io.MultiReader(body, iotest.ErrReader(io.ErrUnexpectedEOF))
						}
						return &http.Response{
							StatusCode: status, Header: http.Header{"Content-Type": {mediaType}},
							Body: io.NopCloser(body), Request: r,
						}, nil
					},
				)
				h := metaASRFixtureHandler(t, transport, hook)
				h.UsageManager = coreusage.NewManager(8)
				records := make(mediaUsageRecorder, 2)
				h.UsageManager.Register(records)
				t.Cleanup(h.UsageManager.Stop)

				flushes := 0
				var events []string
				router := gin.New()
				router.POST(
					metaASRFixturePath, func(c *gin.Context) {
						writer := &openAIStreamDeliveryWriter{ResponseWriter: c.Writer, events: &events}
						if errors.Is(scenario.failure, writeFailure) {
							writer.writeErr = writeFailure
						}
						writer.shortWrite = errors.Is(scenario.failure, io.ErrShortWrite)
						c.Writer = &metaASRFixtureWriter{
							openAIStreamDeliveryWriter: writer, flush: func() error {
								flushes++
								if scenario.status == http.StatusOK && scenario.name != "upstream read" {
									select {
									case result := <-hook.results:
										t.Errorf("result before flush %d: %+v", flushes, result)
									default:
									}
									select {
									case record := <-records:
										t.Errorf("usage before flush %d: %+v", flushes, record)
									default:
									}
								}
								if errors.Is(scenario.failure, flushFailure) && flushes == scenario.flushes {
									return flushFailure
								}
								if canceled {
									cancel()
								}
								return nil
							},
						}
						h.MetaAudioTranscribe(c)
					},
				)
				response := httptest.NewRecorder()
				router.ServeHTTP(response, metaASRFixtureRequest(t, ctx))
				if flushes != scenario.flushes || response.Code != scenario.status ||
					!strings.HasPrefix(response.Header().Get("Content-Type"), scenario.mediaType) {
					t.Errorf("status=%d headers=%v flushes=%d", response.Code, response.Header(), flushes)
				}
				wire := response.Body.String()
				matchesBody := wire == scenario.body
				switch scenario.name {
				case "upstream bootstrap":
					matchesBody = strings.Contains(wire, scenario.body)
				case "upstream read":
					matchesBody = strings.HasPrefix(wire, scenario.body)
				}
				if !matchesBody {
					t.Errorf("response body = %q, expected %q", wire, scenario.body)
				}
				wait, done := context.WithTimeout(t.Context(), time.Second)
				defer done()
				select {
				case result := <-hook.results:
					if result.Success != wantSuccess || (wantSuccess &&
						result.Disposition.DispatchPhase != coreexecutor.DispatchPhaseDownstreamCommitted) ||
						(scenario.failure != nil && (result.Error == nil ||
							!strings.Contains(result.Error.Message, scenario.failure.Error()))) {
						t.Errorf(
							"delivery succeeded=%t disposition=%+v error=%v, want failure %v",
							result.Success, result.Disposition, result.Error, scenario.failure,
						)

					}
				case <-wait.Done():
					t.Error("missing stream delivery result")
				}
				select {
				case record := <-records:
					if !record.Stream || record.Completed != wantSuccess || record.Failed == record.Completed {
						t.Errorf(
							"usage completed/failed = %t/%t, wanted failure %v", record.Completed, record.Failed,
							scenario.failure,
						)
					}
				case <-wait.Done():
					t.Error("missing stream usage outcome")
				}
				if canceled {
					select {
					case <-upstreamCanceled:
					case <-wait.Done():
						t.Error("upstream did not receive client cancellation")
					}
				}
			},
		)
	}
}

func TestMetaASRProtocolSDKByteStream(t *testing.T) {
	h := metaASRFixtureHandler(
		t, mediaRegressionTransport(
			func(r *http.Request) (*http.Response, error) {
				if coreexecutor.StreamDeliveryAcknowledgement(r.Context()) {
					t.Error("SDK byte stream inherited HTTP delivery acknowledgement")
				}
				return &http.Response{
					StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(metaASRFixtureWire)), Request: r,
				}, nil
			},
		), nil,
	)
	ctx, stop := context.WithTimeout(t.Context(), 4*time.Second)
	defer stop()
	req := metaASRFixtureRequest(t, ctx)
	body, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	stream, errMsg := h.ExecuteProtocolStreamWithAuthManager(
		coreexecutor.WithStreamDeliveryAcknowledgement(ctx), handlers.ProtocolExecutionRequest{
			EntryProtocol: "meta-audio", ForcedProvider: "meta", Model: metaASRFixtureModel,
			Stream: true, Body: body, Headers: req.Header, Query: req.URL.Query(), Path: metaASRFixturePath,
		},
	)
	if errMsg != nil {
		t.Fatalf("SDK stream: %v", errMsg)
	}
	var wire bytes.Buffer
	for chunk := range stream.Chunks {
		if chunk.Err != nil || len(chunk.Payload) == 0 {
			t.Fatalf("unexpected SDK stream chunk %+v", chunk)
		}
		wire.Write(chunk.Payload)
	}
	if wire.String() != metaASRFixtureWire {
		t.Errorf("SDK wire = %q", wire.String())
	}
}
