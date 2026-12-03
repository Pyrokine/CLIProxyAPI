package management

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/buildinfo"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executionregistry"
	"github.com/gin-gonic/gin"
)

func TestUpdateGuardSessionBuildMetadata(t *testing.T) {
	now := time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	executable := filepath.Join(dir, "cli-proxy-api")
	host := updateGuardHost{
		ExecutablePath: executable,
		StateDBPath:    filepath.Join(dir, "management-state.db"),
		ServiceUnit:    defaultUpdateServiceUnit,
		HealthBaseURL:  "http://127.0.0.1:8317",
	}
	for _, test := range []struct {
		previous string
		target   string
		valid    bool
	}{
		{"v7.2.67-aug.3", "v7.2.127-aug.1", true},
		{"v7.2.67-aug.3+dirty.8f1a76e34d62", "v7.2.127-aug.1", true},
		{"v7.2.67+linux-amd64.123", "v7.2.127-aug.1", true},
		{"dev", "v7.2.127-aug.1", true},
		{"v7.2.67+", "v7.2.127-aug.1", false},
		{"v7.2.67+dirty..hash", "v7.2.127-aug.1", false},
		{"v7.2.67+dirty/hash", "v7.2.127-aug.1", false},
		{"v7.2.67+dirty_hash", "v7.2.127-aug.1", false},
		{"v7.2.67+dirty+hash", "v7.2.127-aug.1", false},
		{"v7.2.67+dirty\n", "v7.2.127-aug.1", false},
		{"v7.2.67", "v7.2.127-aug.1+dirty.123", false},
	} {
		t.Run(
			test.previous+"->"+test.target, func(t *testing.T) {
				session := newUpdateGuardSession(host, "0123456789abcdef0123456789abcdef", test.target, false, now)
				session.PreviousVersion = test.previous
				err := validateUpdateGuardSession(session, host.StateDBPath, executable, false, now)
				if (err == nil) != test.valid {
					t.Fatalf("validate session: %v, want valid=%t", err, test.valid)
				}
			},
		)
	}
}

func TestManualDowngradeQueuesVerificationAndRejectsDraft(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd host validation requires Linux")
	}
	binDir := t.TempDir()
	for _, name := range []string{"systemctl", "systemd-run"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\nexit 91\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir)
	t.Setenv("INVOCATION_ID", "test-update-invocation")
	t.Setenv("GITHUB_TOKEN", "")
	version, state, transport := buildinfo.Version, snapshotSelfUpdate(), http.DefaultTransport
	t.Cleanup(
		func() {
			buildinfo.Version = version
			http.DefaultTransport = transport
			setSelfUpdate(state.status, state.message, state.version, state.attemptID, state.percent)
		},
	)
	buildinfo.Version = "v7.2.67-aug.3+dirty.8f1a76e34d62"
	setSelfUpdate("idle", "", "", "", 0)
	const target = "v7.2.67-aug.2"
	http.DefaultTransport = updateGuardRoundTripFunc(
		func(r *http.Request) (*http.Response, error) {
			data := `{"tag_name":"` + target + `"}`
			if strings.HasSuffix(r.URL.Path, "/releases/tags/"+target) {
				data = `{"tag_name":"` + target + `","draft":true}`
			} else if !strings.HasSuffix(r.URL.Path, "/releases/latest") {
				t.Errorf("unexpected release request: %s", r.URL.Path)
				return nil, io.ErrUnexpectedEOF
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data))}, nil
		},
	)
	store := openUpdateGuardTestStore(t)
	cfg := &config.Config{Port: 8317, UsageDataDir: t.TempDir()}
	cfg.RemoteManagement.AutoCheckUpdate, cfg.RemoteManagement.AutoUpdateCPA = true, true
	h := &Handler{cfg: cfg, stateStore: store, inferenceAdmission: executionregistry.NewAdmission()}
	h.tryAutoUpdateCPA(t.Context(), cfg)
	if session, err := store.loadUpdateSession(t.Context()); err != nil || session != nil {
		t.Fatalf("automatic update must not start a downgrade: %#v, %v", session, err)
	}

	router := gin.New()
	router.GET("/update-compatibility", h.GetUpdateCompatibility)
	router.POST("/update", h.PostUpdate)
	response := schemaYAMLRequest(router, http.MethodGet, "/update-compatibility?version="+target, "", "")
	var compat updateCompatibilityResponse
	if err := json.Unmarshal(response.Body.Bytes(), &compat); err != nil || response.Code != http.StatusOK ||
		!compat.Compatible || compat.Direction != "downgrade" || compat.TargetVersion != target {
		t.Fatalf("preflight: %d %s (decode: %v)", response.Code, response.Body, err)
	}
	for _, test := range []struct {
		tag    string
		status int
	}{
		{"master", http.StatusBadRequest},
		{"7.2.67-aug.3", http.StatusBadRequest},
		{target, http.StatusAccepted},
	} {
		response = schemaYAMLRequest(router, http.MethodPost, "/update", `{"version":"`+test.tag+`"}`, "")
		if response.Code != test.status {
			t.Fatalf("request %q: %d %s", test.tag, response.Code, response.Body)
		}
	}

	deadline := time.Now().Add(3 * time.Second)
	for snapshotSelfUpdate().status != "error" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	stored, err := store.loadUpdateSession(t.Context())
	if err != nil || stored == nil || stored.Automatic || stored.PreviousVersion != buildinfo.Version ||
		stored.TargetVersion != target || stored.Phase != updatePhaseError || stored.ResultCode != "download_failed" ||
		stored.CandidatePath != "" {
		t.Fatalf("draft verification did not reject before replacement: %#v, %v", stored, err)
	}
	if _, err := os.Stat(stored.BackupPath); !os.IsNotExist(err) {
		t.Fatalf("draft verification created a backup or reached replacement: %v", err)
	}
}

func TestCompareUpdateVersionsBuildMetadata(t *testing.T) {
	for _, test := range []struct {
		left       string
		right      string
		order      int
		comparable bool
	}{
		{"v7.2.127-aug.1", "v7.2.67-aug.3+dirty.8f1a76e34d62", 1, true},
		{"v7.2.67-aug.2", "v7.2.67-aug.3+dirty.8f1a76e34d62", -1, true},
		{"v7.2.127-aug.1+build.20260915", "v7.2.127-aug.1+dirty.123", 0, true},
		{"v7.2.127-aug.1", "v7.2.127-aug.1+linux-amd64.123", 0, true},
		{"v7.2.127", "v7.2.127+", 0, false},
		{"v7.2.127", "v7.2.127+dirty..hash", 0, false},
		{"v7.2.127", "v7.2.127+dirty/hash", 0, false},
	} {
		t.Run(
			test.left+"/"+test.right, func(t *testing.T) {
				order, canCompare := buildinfo.CompareReleaseVersions(test.left, test.right)
				if order != test.order || canCompare != test.comparable {
					t.Fatalf("comparison=(%d,%t), want (%d,%t)", order, canCompare, test.order, test.comparable)
				}
			},
		)
	}
}
