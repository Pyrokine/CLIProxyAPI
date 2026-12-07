package helps

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type idleTransportFixture struct {
	url       string
	transport *http.Transport
	closed    <-chan struct{}
	cleanup   func()
}

func newIdleTransportFixture(t *testing.T) idleTransportFixture {
	t.Helper()

	idle := make(chan struct{}, 1)
	closed := make(chan struct{}, 1)
	server := httptest.NewUnstartedServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "ok")
			},
		),
	)
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		// Only idle and closed transitions signal the fixture; other states are ignored.
		//goland:noinspection GoSwitchMissingCasesForIotaConsts
		switch state {
		case http.StateIdle:
			select {
			case idle <- struct{}{}:
			default:
			}
		case http.StateClosed:
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	server.Start()

	transport := http.DefaultTransport.(*http.Transport).Clone()
	client := &http.Client{Transport: transport}
	response, err := client.Get(server.URL)
	if err != nil {
		server.Close()
		t.Fatalf("GET idle transport fixture: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	select {
	case <-idle:
	case <-time.After(2 * time.Second):
		transport.CloseIdleConnections()
		server.Close()
		t.Fatal("timed out waiting for idle connection")
	}

	return idleTransportFixture{
		url:       server.URL,
		transport: transport,
		closed:    closed,
		cleanup: func() {
			transport.CloseIdleConnections()
			server.Close()
		},
	}
}

func waitForIdleTransportClose(t *testing.T, closed <-chan struct{}) {
	t.Helper()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for idle connection to close")
	}
}

func TestTransportCacheBoundedLRUClosesEvictedTransport(t *testing.T) {
	first := newIdleTransportFixture(t)
	defer first.cleanup()
	second := newIdleTransportFixture(t)
	defer second.cleanup()
	third := newIdleTransportFixture(t)
	defer third.cleanup()

	cache := NewTransportCache[string](2)
	if _, err := cache.Get("first", func() (*http.Transport, error) { return first.transport, nil }); err != nil {
		t.Fatalf("cache first transport: %v", err)
	}
	if _, err := cache.Get("second", func() (*http.Transport, error) { return second.transport, nil }); err != nil {
		t.Fatalf("cache second transport: %v", err)
	}
	if _, err := cache.Get(
		"first", func() (*http.Transport, error) {
			t.Fatal("cache hit rebuilt first transport")
			return nil, nil
		},
	); err != nil {
		t.Fatalf("reuse first transport: %v", err)
	}
	if _, err := cache.Get("third", func() (*http.Transport, error) { return third.transport, nil }); err != nil {
		t.Fatalf("cache third transport: %v", err)
	}

	if cache.Len() != 2 {
		t.Fatalf("cache length = %d, want 2", cache.Len())
	}
	if !cache.Contains("first") || !cache.Contains("third") || cache.Contains("second") {
		t.Fatalf(
			"cache keys after LRU eviction: first=%t second=%t third=%t", cache.Contains("first"),
			cache.Contains("second"), cache.Contains("third"),
		)
	}
	waitForIdleTransportClose(t, second.closed)
	select {
	case <-first.closed:
		t.Fatal("most recently used transport was closed")
	default:
	}
}

func TestTransportCacheConcurrentSameKeyReuse(t *testing.T) {
	cache := NewTransportCache[string](4)
	defer cache.Purge()
	want := &http.Transport{}
	var builds atomic.Int32

	const callers = 32
	start := make(chan struct{})
	entered := make(chan struct{}, callers)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	results := make(chan *CachedTransport, callers)
	errorsCh := make(chan error, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	defer wg.Wait()
	defer unblock()
	for range callers {
		go func() {
			defer wg.Done()
			<-start
			transport, err := cache.Get(
				"shared", func() (*http.Transport, error) {
					builds.Add(1)
					entered <- struct{}{}
					<-release
					return want, nil
				},
			)
			results <- transport
			errorsCh <- err
		}()
	}
	close(start)
	for range callers {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent builders did not all enter before release")
		}
	}
	unblock()
	wg.Wait()
	close(results)
	close(errorsCh)

	for err := range errorsCh {
		if err != nil {
			t.Fatalf("Get error = %v", err)
		}
	}
	var shared *CachedTransport
	for transport := range results {
		if transport == nil || transport.Transport != want || shared != nil && transport != shared {
			t.Fatalf("Get did not return the shared cached transport: %p", transport)
		}
		shared = transport
	}
	if builds.Load() != callers {
		t.Fatalf("build count = %d, want %d", builds.Load(), callers)
	}
}

func TestTransportCacheBuildDoesNotBlockOtherOperations(t *testing.T) {
	for _, operation := range []string{"hit", "miss", "contains", "len", "close key", "close matching", "purge"} {
		t.Run(
			operation, func(t *testing.T) {
				cache := NewTransportCache[string](4)
				defer cache.Purge()
				build := func() (*http.Transport, error) { return &http.Transport{}, nil }
				existing, err := cache.Get("existing", build)
				if err != nil {
					t.Fatal(err)
				}
				entered, release, built := make(chan struct{}), make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer func() { <-built }()
				defer unblock()
				go func() {
					defer close(built)
					if _, err := cache.Get(
						"slow", func() (*http.Transport, error) {
							close(entered)
							<-release
							return build()
						},
					); err != nil {
						t.Error(err)
					}
				}()
				<-entered
				completed := make(chan bool, 1)
				go func() {
					switch operation {
					case "hit":
						got, err := cache.Get(
							"existing", func() (*http.Transport, error) {
								return nil, errors.New("cache hit rebuilt the transport")
							},
						)
						completed <- err == nil && got == existing
					case "miss":
						got, err := cache.Get("other", build)
						completed <- err == nil && got != nil
					case "contains":
						completed <- cache.Contains("existing")
					case "len":
						completed <- cache.Len() == 1
					case "close key":
						completed <- cache.CloseKey("existing")
					case "close matching":
						completed <- cache.CloseMatching(func(key string) bool { return key == "existing" }) == 1
					case "purge":
						cache.Purge()
						completed <- cache.Len() == 0
					}
				}()
				select {
				case ok := <-completed:
					if !ok {
						t.Fatalf("%s returned an unexpected result during build", operation)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("%s waited for an unrelated build", operation)
				}
			},
		)
	}
}

func TestTransportCacheConcurrentBuildRetainsWinnerAndClosesDuplicate(t *testing.T) {
	for _, sameTransport := range []bool{false, true} {
		t.Run(
			fmt.Sprint(sameTransport), func(t *testing.T) {
				winner := newIdleTransportFixture(t)
				defer winner.cleanup()
				duplicate := winner
				if !sameTransport {
					duplicate = newIdleTransportFixture(t)
					defer duplicate.cleanup()
				}
				cache := NewTransportCache[string](2)
				defer cache.Purge()
				entered, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				result := make(chan *CachedTransport, 1)
				finished := make(chan struct{})
				defer func() { <-finished }()
				defer unblock()
				go func() {
					defer close(finished)
					got, err := cache.Get(
						"shared", func() (*http.Transport, error) {
							close(entered)
							<-release
							return duplicate.transport, nil
						},
					)
					if err != nil {
						t.Error(err)
					}
					result <- got
				}()
				<-entered
				cached, err := cache.Get("shared", func() (*http.Transport, error) { return winner.transport, nil })
				if err != nil {
					t.Fatal(err)
				}
				if _, err := cache.Get(
					"other", func() (*http.Transport, error) { return &http.Transport{}, nil },
				); err != nil {
					t.Fatal(err)
				}
				unblock()
				if got := <-result; got != cached {
					t.Fatalf("duplicate build returned %p, want winner %p", got, cached)
				}
				if !sameTransport {
					waitForIdleTransportClose(t, duplicate.closed)
				}
				reused := make(chan bool, 1)
				ctx := httptrace.WithClientTrace(
					t.Context(), &httptrace.ClientTrace{
						GotConn: func(info httptrace.GotConnInfo) { reused <- info.Reused },
					},
				)
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, winner.url, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := cached.RoundTrip(req)
				if err != nil {
					t.Fatal(err)
				}
				_, readErr := io.Copy(io.Discard, resp.Body)
				closeErr := resp.Body.Close()
				if readErr != nil || closeErr != nil || !<-reused {
					t.Fatalf("winner's idle connection was not retained: read=%v close=%v", readErr, closeErr)
				}
				if _, err := cache.Get(
					"new", func() (*http.Transport, error) { return &http.Transport{}, nil },
				); err != nil {
					t.Fatal(err)
				}
				if !cache.Contains("shared") || cache.Contains("other") || cache.Len() != 2 {
					t.Fatal("concurrent cache hit did not update LRU or preserve capacity")
				}
			},
		)
	}
}

func TestTransportCacheBuildPanicReleasesLock(t *testing.T) {
	cache := NewTransportCache[string](1)
	func() {
		defer func() {
			if got := recover(); got != "build panic" {
				t.Errorf("recovered %v, want build panic", got)
			}
		}()
		_, _ = cache.Get("panic", func() (*http.Transport, error) { panic("build panic") })
	}()
	finished := make(chan error, 1)
	go func() {
		if cache.Len() != 0 {
			finished <- errors.New("panicking build was cached")
			return
		}
		_, err := cache.Get("panic", func() (*http.Transport, error) { return &http.Transport{}, nil })
		finished <- err
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("build panic left the cache locked")
	}
}

func TestTransportCacheDoesNotCacheBuildFailures(t *testing.T) {
	t.Run(
		"original same-key retry", func(t *testing.T) {
			cache := NewTransportCache[cacheKey](4)
			key := cacheKey{"auth", "broken"}
			for _, build := range []func() (*http.Transport, error){
				func() (*http.Transport, error) { return nil, errors.New("boom") },
				func() (*http.Transport, error) { return nil, nil },
			} {
				if transport, err := cache.Get(key, build); transport != nil || err == nil || cache.Len() != 0 {
					t.Fatalf(
						"failed build changed the cache: transport=%p error=%v length=%d", transport, err, cache.Len(),
					)
				}
			}
			if transport, err := cache.Get(
				key, func() (*http.Transport, error) { return &http.Transport{}, nil },
			); err != nil || transport == nil {
				t.Fatalf("retry after original failure sequence: transport=%p error=%v", transport, err)
			}
		},
	)
	cache := NewTransportCache[string](2)
	wantErr := errors.New("build failed")
	if transport, err := cache.Get(
		"error", func() (*http.Transport, error) { return nil, wantErr },
	); transport != nil || !errors.Is(err, wantErr) {
		t.Fatalf("error build = (%v, %v), want (nil, %v)", transport, err, wantErr)
	}
	if cache.Contains("error") {
		t.Fatal("build error was cached")
	}
	if transport, err := cache.Get(
		"nil", func() (*http.Transport, error) { return nil, nil },
	); transport != nil || err == nil {
		t.Fatalf("nil build = (%v, %v), want (nil, error)", transport, err)
	}
	if cache.Contains("nil") || cache.Len() != 0 {
		t.Fatalf("failed builds changed cache: len=%d", cache.Len())
	}
	for _, key := range []string{"error", "nil"} {
		want := &http.Transport{}
		transport, err := cache.Get(key, func() (*http.Transport, error) { return want, nil })
		if err != nil || transport == nil || transport.Transport != want || !cache.Contains(key) {
			t.Fatalf("retry after failed build for %q = (%p, %v)", key, transport, err)
		}
	}
}

func TestTransportCacheCloseOperations(t *testing.T) {
	closeKey := newIdleTransportFixture(t)
	defer closeKey.cleanup()
	closeMatch := newIdleTransportFixture(t)
	defer closeMatch.cleanup()
	keep := newIdleTransportFixture(t)
	defer keep.cleanup()
	purge := newIdleTransportFixture(t)
	defer purge.cleanup()

	cache := NewTransportCache[string](8)
	fixtures := map[string]idleTransportFixture{
		"close-key":   closeKey,
		"close-match": closeMatch,
		"keep":        keep,
		"purge":       purge,
	}
	for key, fixture := range fixtures {
		if _, err := cache.Get(key, func() (*http.Transport, error) { return fixture.transport, nil }); err != nil {
			t.Fatalf("cache %q: %v", key, err)
		}
	}

	if !cache.CloseKey("close-key") || cache.CloseKey("missing") {
		t.Fatal("CloseKey return values did not identify removed key")
	}
	waitForIdleTransportClose(t, closeKey.closed)

	if removed := cache.CloseMatching(func(key string) bool { return key == "close-match" }); removed != 1 {
		t.Fatalf("CloseMatching removed %d entries, want 1", removed)
	}
	waitForIdleTransportClose(t, closeMatch.closed)
	if !cache.Contains("keep") || !cache.Contains("purge") {
		t.Fatal("CloseMatching removed non-matching entries")
	}

	cache.Purge()
	if cache.Len() != 0 {
		t.Fatalf("cache length after Purge = %d, want 0", cache.Len())
	}
	waitForIdleTransportClose(t, keep.closed)
	waitForIdleTransportClose(t, purge.closed)
}

func TestTransportCacheRetiredInstanceCannotRebuildIdlePool(t *testing.T) {
	t.Run("HTTP/1.1", func(t *testing.T) { checkRetiredTransport(t, false) })
	t.Run("HTTP/2", func(t *testing.T) { checkRetiredTransport(t, true) })
}

func checkRetiredTransport(t *testing.T, http2 bool) {
	t.Helper()
	inFlight, release := make(chan struct{}), make(chan struct{})
	closed := make(chan struct{}, 4)
	observed := make(chan string, 4)
	server := httptest.NewUnstartedServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, req *http.Request) {
				observed <- req.RemoteAddr
				if req.URL.Path == "/in-flight" {
					close(inFlight)
					<-release
				}
				_, _ = io.WriteString(w, "ok")
			},
		),
	)
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
	server.EnableHTTP2 = http2
	if http2 {
		server.StartTLS()
	} else {
		server.Start()
	}
	defer server.Close()
	var releaseOnce sync.Once
	complete := func() { releaseOnce.Do(func() { close(release) }) }
	defer complete()

	cache := NewTransportCache[string](1)
	build := func() (*http.Transport, error) { return server.Client().Transport.(*http.Transport).Clone(), nil }
	old, err := cache.Get("credential", build)
	if err != nil {
		t.Fatal(err)
	}
	oldClient := &http.Client{Transport: old, Timeout: 2 * time.Second}
	get := func(path string) (err error) {
		resp, err := oldClient.Get(server.URL + path)
		if err != nil {
			return err
		}
		defer func() {
			if closeErr := resp.Body.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close response body: %w", closeErr))
			}
		}()
		if (resp.ProtoMajor == 2) != http2 {
			return fmt.Errorf("unexpected response protocol: %s", resp.Proto)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	result := make(chan error, 1)
	go func() { result <- get("/in-flight") }()
	select {
	case <-inFlight:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach the transport fixture")
	}
	if !cache.CloseKey("credential") {
		t.Fatal("credential transport did not retire")
	}
	fresh, err := cache.Get("credential", build)
	if err != nil || fresh == old {
		t.Fatalf("current generation transport = %p, err = %v", fresh, err)
	}
	for range 2 {
		if err := get("/already-selected"); err != nil {
			t.Fatalf("request that already held the old instance: %v", err)
		}
		waitForIdleTransportClose(t, closed)
	}
	complete()
	if err := <-result; err != nil {
		t.Fatalf("retirement interrupted the request: %v", err)
	}
	waitForIdleTransportClose(t, closed)
	active, firstLate, secondLate := <-observed, <-observed, <-observed
	if active == firstLate || firstLate == secondLate || active == secondLate {
		t.Fatal("a late request reused a connection from the retired transport")
	}
}
