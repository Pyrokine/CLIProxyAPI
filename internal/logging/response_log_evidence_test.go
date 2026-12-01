package logging

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/interfaces"
)

func TestRequestLogSeparatesLocalDiagnostics(t *testing.T) {
	const requestID = "request-evidence"
	const upstream = "=== API RESPONSE 1 ===\nStatus: 502\n\nBody:\nreal upstream body\n"
	const downstream = "\nclient response\n"
	for _, home := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			for _, websocket := range []bool{false, true} {
				if stream && websocket {
					continue // A downstream WebSocket uses the transcript writer.
				}
				t.Run(
					fmt.Sprintf("home=%t/stream=%t/ws=%t", home, stream, websocket), func(t *testing.T) {
						logger := NewFileRequestLogger(true, t.TempDir(), "", 1)
						sink := &recordingRequestLogArtifactSink{}
						logger.SetRequestLogArtifactSink(sink)
						client := &stubHomeRequestLogClient{heartbeatOK: true}
						logger.homeClientProvider = func() homeRequestLogClient { return client }
						logger.SetHomeEnabled(home)
						source, err := logger.NewFileBodySource("api-response")
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = source.Cleanup() })
						if err := source.AppendBytes([]byte(upstream)); err != nil {
							t.Fatal(err)
						}
						terminal := &interfaces.ErrorMessage{
							StatusCode: http.StatusBadGateway,
							Error: errors.New(
								`{"error":"provider rejected","access_token":"synthetic-provider-secret"}`,
							),
						}
						diagnostic := NewResponseDiagnostic(
							errors.New("local response read failed\naccess_token=synthetic-local-secret"),
						)
						diagnostic.Error = fmt.Errorf("reading upstream response: %w", diagnostic.Error)
						entries := []*interfaces.ErrorMessage{terminal, diagnostic}
						status := http.StatusBadGateway
						if stream {
							status = http.StatusOK
							writer, err := logger.LogStreamingRequest(
								"/v1/responses", http.MethodPost, nil, nil, requestID,
							)
							if err != nil {
								t.Fatal(err)
							}
							optional := writer.(interface {
								WriteAPIResponseSource(*FileBodySource) error
								WriteAPIResponseErrors([]*interfaces.ErrorMessage) error
							})
							if err := errors.Join(
								writer.WriteStatus(status, nil), optional.WriteAPIResponseSource(source),
								optional.WriteAPIResponseErrors(entries),
							); err != nil {
								t.Fatal(err)
							}
							terminal.StatusCode = http.StatusUnauthorized
							writer.WriteChunkAsync([]byte(downstream))
							if err := errors.Join(writer.Close(), writer.Close()); err != nil {
								t.Fatal(err)
							}
							if err := optional.WriteAPIResponseErrors(entries); !errors.Is(
								err, errStreamingLogWriterClosed,
							) {
								t.Fatalf("late error write = %v", err)
							}
						} else {
							var ws []byte
							if websocket {
								ws = []byte("downstream WS transcript")
							}
							if err := logger.LogRequestWithOptionsAndAllSources(
								"/v1/responses", http.MethodPost, nil, nil, status,
								nil, []byte(downstream), ws, nil, nil, nil, nil, source, nil, nil, nil, entries, false,
								requestID, time.Time{}, time.Time{},
							); err != nil {
								t.Fatal(err)
							}
						}

						artifacts := sink.artifactsFor(requestID)
						if len(artifacts) != 1 || artifacts[0].State != RequestLogAvailable {
							t.Fatalf("expected one available artifact, got %#v", artifacts)
						}
						var content string
						if home {
							if artifacts[0].Location != RequestLogLocationHome || len(client.pushed) != 1 {
								t.Fatal("Home did not acknowledge exactly one request log")
							}
							var payload homeRequestLogPayload
							if err := json.Unmarshal(
								client.pushed[0], &payload,
							); err != nil || payload.RequestID != requestID {
								t.Fatalf("Home payload = %#v, err = %v", payload, err)
							}
							content = payload.RequestLog
						} else {
							if artifacts[0].Location != RequestLogLocationLocal || !strings.HasPrefix(
								artifacts[0].FileName, "error-",
							) {
								t.Fatalf("failed request filename = %#v", artifacts[0])
							}
							raw, err := os.ReadFile(filepath.Join(logger.logsDir, artifacts[0].FileName))
							if err != nil {
								t.Fatal(err)
							}
							content = string(raw)
						}

						api, response, found := strings.Cut(content, "=== RESPONSE ===\n")
						if !found || strings.Count(api, "=== API ERROR RESPONSE ===\nHTTP Status: 502\n") != 1 ||
							!strings.Contains(api, upstream) || strings.Contains(api, "local response read failed") ||
							!strings.Contains(api, "provider rejected") || strings.Contains(content, "synthetic-") ||
							!strings.Contains(response, "Error: local response read failed access_token=") {
							t.Fatalf("upstream and local evidence was lost or mixed: %q", content)
						}
						if websocket {
							if !strings.Contains(api, "=== WEBSOCKET TIMELINE ===\ndownstream WS transcript") ||
								strings.Contains(response, "Status:") || strings.Contains(response, "Body:") ||
								strings.Contains(response, "Headers:") {
								t.Fatalf("unexpected HTTP details in WebSocket diagnostics: %q", content)
							}
						} else if !strings.HasPrefix(response, fmt.Sprintf("Status: %d\n", status)) ||
							!strings.Contains(response, "\nHeaders:\n<none>\n\nBody:\n"+downstream) {
							t.Fatalf("HTTP status, headers or body layout changed: %q", response)
						}
						if err := source.AppendBytes([]byte("late data")); err == nil {
							t.Fatal("request log source accepted data after publication")
						}
					},
				)
			}
		}
	}
}

func TestRequestLogBoundsErrorEvidence(t *testing.T) {
	diagnostic := NewResponseDiagnostic(errors.New("local read stopped\n" + strings.Repeat("x", 1000)))
	entries := make([]*interfaces.ErrorMessage, maxResponseLogErrors+1)
	for i := range entries {
		entries[i] = diagnostic
	}
	entries = append(
		entries, &interfaces.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      errors.New(strings.Repeat("x", maxMaskedPayloadBytes+1)),
		},
	)
	evidence := captureResponseLogErrors(entries)
	if len(evidence.upstream) != 1 || evidence.upstream[0].body != string(truncatedFileBodySourceLog) ||
		!evidence.failed {
		t.Fatal("large upstream error should retain its status and mark the omitted body")
	}
	if len(evidence.diagnostics) != maxResponseLogErrors+1 ||
		evidence.diagnostics[maxResponseLogErrors] != "[local diagnostics truncated]" {
		t.Fatal("excess local diagnostics were not bounded and marked")
	}
	for _, entry := range evidence.diagnostics {
		if len(entry) > diagnosticLogRuneLimit+3 || strings.ContainsAny(entry, "\n\r") {
			t.Fatalf("unexpected local diagnostic: %q", entry)
		}
	}
}

func TestDiscardedStreamingRequestLogDoesNotPublish(t *testing.T) {
	for _, home := range []bool{false, true} {
		t.Run(
			fmt.Sprint(home), func(t *testing.T) {
				logger := NewFileRequestLogger(true, t.TempDir(), "", 0)
				logger.SetHomeEnabled(home)
				client := &stubHomeRequestLogClient{heartbeatOK: true}
				logger.homeClientProvider = func() homeRequestLogClient { return client }
				sink := &recordingRequestLogArtifactSink{}
				logger.SetRequestLogArtifactSink(sink)
				writer, err := logger.LogStreamingRequest("/missing", http.MethodPost, nil, nil, "discarded-request")
				if err != nil {
					t.Fatal(err)
				}
				writer.WriteChunkAsync([]byte("discarded response"))
				discard := writer.(interface{ Discard() error }).Discard
				if err := errors.Join(discard(), writer.Close(), discard()); err != nil {
					t.Fatal(err)
				}
				files, err := os.ReadDir(logger.logsDir)
				if err != nil || len(files) != 0 || len(client.pushed) != 0 ||
					len(sink.artifactsFor("discarded-request")) != 0 {
					t.Fatalf("discard left a file, Home push, or artifact: files=%v, error=%v", files, err)
				}
			},
		)
	}
}
