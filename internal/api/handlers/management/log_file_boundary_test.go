package management

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/gin-gonic/gin"
)

func TestRequestErrorLogPreviewsAndDownloadsWithinLogDirectory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	const content = "first fixture line\nlast fixture line\n"
	if err := os.WriteFile(filepath.Join(dir, "error-fixture.log"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "error-archive.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(&config.Config{}, "", nil, withEnvSecret(""), withLogDir(dir))
	t.Cleanup(func() { _ = handler.Close() })
	router := gin.New()
	router.GET("/error-logs/:name", handler.DownloadRequestErrorLog)
	request := func(path string) *httptest.ResponseRecorder {
		record := httptest.NewRecorder()
		router.ServeHTTP(record, httptest.NewRequest(http.MethodGet, path, nil))
		return record
	}
	preview := request("/error-logs/error-fixture.log?lines=1")
	if preview.Code != http.StatusOK || !strings.Contains(preview.Body.String(), `"content":"last fixture line"`) ||
		!strings.Contains(preview.Body.String(), `"truncated":true`) {
		t.Fatalf("preview = %d %s", preview.Code, preview.Body.String())
	}
	download := request("/error-logs/error-fixture.log")
	if download.Code != http.StatusOK || download.Body.String() != content ||
		!strings.Contains(download.Header().Get("Content-Disposition"), "error-fixture.log") {
		t.Fatalf("download = %d %v %s", download.Code, download.Header(), download.Body.String())
	}
	if response := request("/error-logs/error-missing.log"); response.Code != http.StatusNotFound {
		t.Fatalf("missing file status = %d", response.Code)
	}
	if response := request("/error-logs/error-archive.log"); response.Code != http.StatusBadRequest {
		t.Fatalf("directory status = %d", response.Code)
	}
}
