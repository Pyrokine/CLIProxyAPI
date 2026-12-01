package misc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func overrideAntigravityVersionURLsForTest(t *testing.T, manifestURL string, latestURL string, gcsURL string) func() {
	t.Helper()

	oldManifestURL := antigravityCLIUpdaterBaseURL
	oldLatestURL := antigravityCLILatestURL
	oldGCSURL := antigravityCLIGCSListURL
	antigravityCLIUpdaterBaseURL = manifestURL
	antigravityCLILatestURL = latestURL
	antigravityCLIGCSListURL = gcsURL

	return func() {
		antigravityCLIUpdaterBaseURL = oldManifestURL
		antigravityCLILatestURL = oldLatestURL
		antigravityCLIGCSListURL = oldGCSURL
	}
}

func overrideAntigravityVersionCacheForTest(t *testing.T, version string) func() {
	t.Helper()

	antigravityVersionMu.Lock()
	oldVersion := cachedAntigravityVersion
	cachedAntigravityVersion = version
	antigravityVersionMu.Unlock()

	return func() {
		antigravityVersionMu.Lock()
		cachedAntigravityVersion = oldVersion
		antigravityVersionMu.Unlock()
	}
}

func TestAntigravityLatestVersionUsesCurrentCLIFallback(t *testing.T) {
	restore := overrideAntigravityVersionCacheForTest(t, "")
	defer restore()

	if version := antigravityLatestVersion(); version != "2.9.1" {
		t.Fatalf("AntigravityLatestVersion() = %q, want %q", version, "2.9.1")
	}
}

func TestAntigravityUserAgentUsesAgyCLIFamily(t *testing.T) {
	for _, version := range []string{"1.2.3", "1.0.8"} {
		t.Run(
			version, func(t *testing.T) {
				restore := overrideAntigravityVersionCacheForTest(t, version)
				defer restore()

				want := "antigravity/cli/" + version + " (aidev_client; os_type=darwin; arch=arm64)"
				if got := AntigravityUserAgent(); got != want {
					t.Fatalf("AntigravityUserAgent() = %q, want %q", got, want)
				}
				if got := AntigravityLoadCodeAssistUserAgent(""); got != want {
					t.Fatalf("AntigravityLoadCodeAssistUserAgent() = %q, want %q", got, want)
				}
				if got := AntigravityOnboardUserUserAgent(""); got != want+" google-api-nodejs-client/10.3.0" {
					t.Fatalf("AntigravityOnboardUserUserAgent() = %q", got)
				}
			},
		)
	}
}

func TestAntigravityVersionFromUserAgentParsesAidevClientSuffix(t *testing.T) {
	ua := "antigravity/cli/1.0.13 (aidev_client; os_type=darwin; arch=arm64)"
	if got := AntigravityVersionFromUserAgent(ua); got != "1.0.13" {
		t.Fatalf("AntigravityVersionFromUserAgent() = %q, want %q", got, "1.0.13")
	}
}

func TestAntigravityLoadCodeAssistUserAgentUsesShortUA(t *testing.T) {
	restore := overrideAntigravityVersionCacheForTest(t, "1.0.13")
	defer restore()

	want := "antigravity/cli/1.0.13 (aidev_client; os_type=darwin; arch=arm64)"
	if got := AntigravityLoadCodeAssistUserAgent(""); got != want {
		t.Fatalf("AntigravityLoadCodeAssistUserAgent() = %q, want %q", got, want)
	}
	if got := AntigravityLoadCodeAssistUserAgent(want); got != want {
		t.Fatalf("AntigravityLoadCodeAssistUserAgent(configured) = %q, want %q", got, want)
	}
}

func TestFetchAntigravityLatestVersionPrefersCLIUpdaterManifest(t *testing.T) {
	var latestRequests atomic.Int32
	var gcsRequests atomic.Int32

	server := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/manifests/darwin_arm64.json":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"version":"1.0.9","url":"https://example.test/agy","sha512":"abc"}`))
				case "/latest":
					latestRequests.Add(1)
					_, _ = w.Write([]byte("1.0.8"))
				case "/gcs":
					gcsRequests.Add(1)
					http.Error(w, "unused", http.StatusInternalServerError)
				default:
					http.NotFound(w, r)
				}
			},
		),
	)
	defer server.Close()

	restore := overrideAntigravityVersionURLsForTest(
		t, server.URL+"/manifests", server.URL+"/latest", server.URL+"/gcs",
	)
	defer restore()

	version, errFetch := fetchAntigravityLatestVersion(t.Context(), "direct")
	if errFetch != nil {
		t.Fatalf("fetchAntigravityLatestVersion() error = %v", errFetch)
	}
	if version != "1.0.9" {
		t.Fatalf("fetchAntigravityLatestVersion() = %q, want %q", version, "1.0.9")
	}
	if got := latestRequests.Load(); got != 0 {
		t.Fatalf("CLI latest requests = %d, want 0", got)
	}
	if got := gcsRequests.Load(); got != 0 {
		t.Fatalf("CLI GCS requests = %d, want 0", got)
	}
}

func TestFetchAntigravityLatestVersionFallsBackToCLILatest(t *testing.T) {
	var gcsRequests atomic.Int32

	server := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/manifests/darwin_arm64.json":
					http.Error(w, "temporary outage", http.StatusInternalServerError)
				case "/latest":
					_, _ = w.Write([]byte("1.1.0\n"))
				case "/gcs":
					gcsRequests.Add(1)
					http.Error(w, "unused", http.StatusInternalServerError)
				default:
					http.NotFound(w, r)
				}
			},
		),
	)
	defer server.Close()

	restore := overrideAntigravityVersionURLsForTest(
		t, server.URL+"/manifests", server.URL+"/latest", server.URL+"/gcs",
	)
	defer restore()

	version, errFetch := fetchAntigravityLatestVersion(t.Context(), "direct")
	if errFetch != nil {
		t.Fatalf("fetchAntigravityLatestVersion() error = %v", errFetch)
	}
	if version != "1.1.0" {
		t.Fatalf("fetchAntigravityLatestVersion() = %q, want %q", version, "1.1.0")
	}
	if got := gcsRequests.Load(); got != 0 {
		t.Fatalf("CLI GCS requests = %d, want 0", got)
	}
}

func TestFetchAntigravityLatestVersionFallsBackToCLIGCSList(t *testing.T) {
	server := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/manifests/darwin_arm64.json":
					http.Error(w, "temporary outage", http.StatusInternalServerError)
				case "/latest":
					http.Error(w, "temporary outage", http.StatusInternalServerError)
				case "/gcs":
					w.Header().Set("Content-Type", "application/xml")
					//goland:noinspection HttpUrlsUsage
					_, _ = w.Write(
						[]byte(`<?xml version='1.0' encoding='UTF-8'?>
<ListBucketResult xmlns='http://doc.s3.amazonaws.com/2006-03-01'>
  <CommonPrefixes><Prefix>antigravity-cli/1.0.8/</Prefix></CommonPrefixes>
  <CommonPrefixes><Prefix>antigravity-cli/1.0.10-6560309696135168/</Prefix></CommonPrefixes>
  <CommonPrefixes><Prefix>antigravity-cli/latest/</Prefix></CommonPrefixes>
</ListBucketResult>`),
					)
				default:
					http.NotFound(w, r)
				}
			},
		),
	)
	defer server.Close()

	restore := overrideAntigravityVersionURLsForTest(
		t, server.URL+"/manifests", server.URL+"/latest", server.URL+"/gcs",
	)
	defer restore()

	version, errFetch := fetchAntigravityLatestVersion(t.Context(), "direct")
	if errFetch != nil {
		t.Fatalf("fetchAntigravityLatestVersion() error = %v", errFetch)
	}
	if version != "1.0.10" {
		t.Fatalf("fetchAntigravityLatestVersion() = %q, want %q", version, "1.0.10")
	}
}

func TestLatestAntigravityCLIVersionFromPrefixesSortsByNumericSemver(t *testing.T) {
	prefixes := []string{
		"antigravity-cli/1.0.9/",
		"antigravity-cli/1.0.10/",
		"antigravity-cli/1.0.11-6560309696135168/",
		"antigravity-cli/not-a-version/",
	}

	version, errParse := latestAntigravityCLIVersionFromPrefixes(prefixes)
	if errParse != nil {
		t.Fatalf("latestAntigravityCLIVersionFromPrefixes() error = %v", errParse)
	}
	if version != "1.0.11" {
		t.Fatalf("latestAntigravityCLIVersionFromPrefixes() = %q, want %q", version, "1.0.11")
	}
}

func TestAntigravityCLIVersionFromPrefixIgnoresNonVersionNames(t *testing.T) {
	for _, prefix := range []string{
		"antigravity-cli/latest/",
		"antigravity-cli/test/",
		"antigravity-cli/tools/",
		"antigravity-cli/v1/",
		"antigravity-hub/2.1.0-6066040229199872/",
	} {
		t.Run(
			strings.Trim(prefix, "/"), func(t *testing.T) {
				if got, ok := antigravityCLIVersionFromPrefix(prefix); ok || got != "" {
					t.Fatalf("antigravityCLIVersionFromPrefix(%q) = %q, %v; want empty false", prefix, got, ok)
				}
			},
		)
	}
}

func TestFetchAntigravityRejectsOversizedVersionResponses(t *testing.T) {
	server := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				var content string
				var limit int
				switch r.URL.Path {
				case "/manifests/darwin_arm64.json":
					content, limit = `{"version":"3.2.1"}`, 4<<10
				case "/latest":
					content, limit = "3.2.1", 256
				case "/gcs":
					content, limit = `<ListBucketResult><CommonPrefixes>`+
						`<Prefix>antigravity-cli/3.2.1/</Prefix></CommonPrefixes></ListBucketResult>`, 1<<20
				default:
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(content + strings.Repeat(" ", limit)))
			},
		),
	)
	defer server.Close()
	defer overrideAntigravityVersionURLsForTest(t, server.URL+"/manifests", server.URL+"/latest", server.URL+"/gcs")()

	version, err := fetchAntigravityLatestVersion(t.Context(), "direct")
	if version != "" || err == nil || strings.Count(err.Error(), "version response exceeds") != 3 {
		t.Fatalf("catalog returned version %q with error %v", version, err)
	}
}

func TestAntigravityRefreshReadsCurrentProxyAndKeepsLastValidVersion(t *testing.T) {
	origin := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				t.Error("catalog request unexpectedly used the direct connection")
				http.Error(w, "unexpected direct connection", http.StatusBadGateway)
			},
		),
	)
	defer origin.Close()
	defer overrideAntigravityVersionURLsForTest(t, origin.URL+"/manifests", origin.URL+"/latest", origin.URL+"/gcs")()
	defer overrideAntigravityVersionCacheForTest(t, "")()

	startProxy := func(version string) *httptest.Server {
		return httptest.NewServer(
			http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/manifests/darwin_arm64.json" || r.URL.Host != origin.Listener.Addr().String() {
						t.Error("proxy did not receive the catalog manifest request")
						http.NotFound(w, r)
						return
					}
					_, _ = w.Write([]byte(`{"version":"` + version + `"}`))
				},
			),
		)
	}
	first := startProxy("3.10.1")
	defer first.Close()
	second := startProxy("3.10.2")
	defer second.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	ticks := make(chan time.Time)
	done := make(chan struct{})
	seen := make(chan string, 4)
	go func() {
		defer close(done)
		proxies := []string{first.URL, second.URL, "invalid-synthetic-proxy", second.URL}
		runAntigravityVersionUpdater(
			ctx, func() string {
				seen <- antigravityLatestVersion()
				proxy := proxies[0]
				proxies = proxies[1:]
				return proxy
			}, ticks,
		)
	}()
	defer func() {
		cancel()
		<-done
	}()

	for i, want := range []string{antigravityFallbackVersion, "3.10.1", "3.10.2", "3.10.2"} {
		if i != 0 {
			select {
			case ticks <- time.Now():
			case <-ctx.Done():
				t.Fatal("refresh did not finish")
			}
		}
		select {
		case got := <-seen:
			if got != want {
				t.Fatalf("before refresh %d current version = %q, want %q", i, got, want)
			}
		case <-ctx.Done():
			t.Fatal("refresh did not resolve its proxy")
		}
	}
}

func TestAntigravityUpdaterReplacesWorkerAndStopsOnCancellation(t *testing.T) {
	started := make(chan int, 2)
	finished := make(chan int, 2)
	makeProxy := func(id int) *httptest.Server {
		return httptest.NewServer(
			http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					started <- id
					<-r.Context().Done()
					finished <- id
				},
			),
		)
	}
	first := makeProxy(1)
	defer first.Close()
	second := makeProxy(2)
	defer second.Close()
	defer overrideAntigravityVersionURLsForTest(t, first.URL+"/manifests", first.URL+"/latest", first.URL+"/gcs")()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	waitFor := func(event <-chan int, want int) {
		t.Helper()
		select {
		case got := <-event:
			if got != want {
				t.Fatalf("worker %d, want %d", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("worker %d did not signal", want)
		}
	}
	stopFirst := StartAntigravityVersionUpdater(ctx, func() string { return first.URL })
	defer stopFirst()
	waitFor(started, 1)

	secondCtx, cancelSecond := context.WithCancel(ctx)
	defer cancelSecond()
	stopSecond := StartAntigravityVersionUpdater(secondCtx, func() string { return second.URL })
	defer stopSecond()
	waitFor(finished, 1)
	waitFor(started, 2)
	stopFirst()
	select {
	case <-finished:
		t.Fatal("stopping the first worker also stopped its replacement")
	default:
	}
	cancelSecond()
	stopSecond()
	waitFor(finished, 2)
}
