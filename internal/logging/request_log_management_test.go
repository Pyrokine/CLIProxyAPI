package logging_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/api/handlers/management"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/interfaces"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/logging"
	"github.com/gin-gonic/gin"
)

func TestPublishedStreamLogReadBackByManagement(t *testing.T) {
	dir := t.TempDir()
	logger := logging.NewFileRequestLogger(true, dir, "", 0)
	const requestID = "c1cf717cca8548c688c38c945a69dbcb"
	stream, err := logger.LogStreamingRequest("/v1/responses", http.MethodPost, nil, nil, requestID)
	if err != nil {
		t.Fatal(err)
	}
	terminal := stream.(interface {
		WriteAPIResponseErrors([]*interfaces.ErrorMessage) error
	})
	evidence := []*interfaces.ErrorMessage{
		{StatusCode: http.StatusBadGateway, Error: errors.New("synthetic provider error")},
		logging.NewResponseDiagnostic(io.ErrUnexpectedEOF),
	}
	if err := errors.Join(
		stream.WriteStatus(http.StatusOK, nil), terminal.WriteAPIResponseErrors(evidence),
	); err != nil {
		t.Fatal(err)
	}
	stream.WriteChunkAsync([]byte("data: synthetic downstream chunk\n\n"))
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MANAGEMENT_PASSWORD", "")
	handler := management.NewHandler(&config.Config{}, "", nil)
	handler.SetLogDirectory(dir)
	t.Cleanup(func() { _ = handler.Close() })
	engine := gin.New()
	engine.GET("/v0/management/request-log-by-id/:id", handler.GetRequestLogByID)
	engine.GET("/v0/management/request-error-logs", handler.GetRequestErrorLogs)
	engine.GET("/v0/management/request-error-logs/:name", handler.DownloadRequestErrorLog)
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status for %s = %d: %q", path, recorder.Code, recorder.Body.String())
		}
		return recorder
	}

	byID := get("/v0/management/request-log-by-id/" + requestID + "?lines=50")
	var preview struct {
		Content   string `json:"content"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal(byID.Body.Bytes(), &preview); err != nil || preview.Truncated {
		t.Fatalf("unexpected log preview: %#v, %v", preview, err)
	}
	for _, want := range []string{
		"=== API ERROR RESPONSE ===\nHTTP Status: 502",
		"=== RESPONSE ===\nStatus: 200\nError: unexpected EOF",
		"\nBody:\ndata: synthetic downstream chunk",
	} {
		if !strings.Contains(preview.Content, want) {
			t.Fatalf("preview missing %q: %q", want, preview.Content)
		}
	}
	var list struct {
		Files []struct{ Name string } `json:"files"`
	}
	listResponse := get("/v0/management/request-error-logs")
	if err := json.Unmarshal(listResponse.Body.Bytes(), &list); err != nil || len(list.Files) != 1 {
		t.Fatalf("unexpected error log list: %#v, %v", list, err)
	}
	download := get("/v0/management/request-error-logs/" + list.Files[0].Name)
	if strings.TrimSpace(download.Body.String()) != strings.TrimSpace(preview.Content) {
		t.Fatal("error log download differs from the by-ID preview")
	}
}
