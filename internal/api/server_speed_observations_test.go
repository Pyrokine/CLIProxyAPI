package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/usage"
)

func TestSpeedObservationsManagementRoute(t *testing.T) {
	s := newInFlightServer(t)
	const path = "/v0/management/usage/speed-observations"
	for _, test := range []struct {
		query, key string
		status     int
	}{
		{"?model=sample", "", http.StatusUnauthorized},
		{"", inFlightManagementKey, http.StatusBadRequest},
		{"?model=%20", inFlightManagementKey, http.StatusBadRequest},
		{"?model=a&model=b", inFlightManagementKey, http.StatusBadRequest},
		{"?model=" + strings.Repeat("a", 513), inFlightManagementKey, http.StatusBadRequest},
	} {
		got := requestInFlightManagement(s, http.MethodGet, path+test.query, test.key, "")
		if got.Code != test.status {
			t.Fatalf("%s: status %d; want %d", test.query, got.Code, test.status)
		}
	}
	read := func() string {
		res := requestInFlightManagement(s, http.MethodGet, path+"?model=a%2Fb", inFlightManagementKey, "")
		if res.Code != 200 || res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("speed observations: %d %s", res.Code, res.Body)
		}
		return res.Body.String()
	}
	s.mgmt.SetUsagePersister(nil)
	if read() != `{"available":false}` {
		t.Fatal("memory-only statistics reported as persistent")
	}
	p := usage.NewPersister(t.TempDir(), config.UsageRetention{})
	p.Start(t.Context())
	t.Cleanup(p.Stop)
	s.mgmt.SetUsagePersister(p)
	var result struct {
		Available bool
		Model     string
		From, To  time.Time
		Groups    []usage.SpeedObservation
	}
	body := read()
	if err := json.Unmarshal([]byte(body), &result); err != nil || !result.Available || result.Model != "a/b" ||
		result.To.Sub(result.From) != 24*time.Hour || result.Groups == nil || len(result.Groups) != 0 {
		t.Fatalf("unexpected result %s, %v", body, err)
	}
}
