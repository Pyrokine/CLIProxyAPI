package codex

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
)

// RefreshJournal keeps a claim and its outcome in the credential store's trust boundary.
// A pre-send claim error guarantees the attempted claim is absent.
type RefreshJournal interface {
	RefreshClaim(context.Context, string) (bool, error)
	RefreshRead(context.Context, string) ([]byte, error)
	RefreshComplete(context.Context, string, []byte) error
	RefreshRelease(context.Context, string) error
}

type refreshJournalKey struct{}

func WithRefreshJournal(ctx context.Context, journal RefreshJournal) context.Context {
	return context.WithValue(ctx, refreshJournalKey{}, journal)
}

type legacyGrantKey struct{}

func WithFileRefreshJournal(ctx context.Context, dir string, metadata map[string]any) context.Context {
	if journal, _ := ctx.Value(refreshJournalKey{}).(RefreshJournal); journal == nil {
		ctx = WithRefreshJournal(ctx, FileRefreshJournal{Dir: dir})
	}
	outcomes, _ := metadata["codex_refresh_outcomes"].(map[string]any)
	outer, _ := outcomes["outer"].(map[string]any)
	stage, _ := outer["stage"].(string)
	grant, _ := metadata["refresh_token"].(string)
	if grant = strings.TrimSpace(grant); stage != "" && grant != "" {
		key := refreshGrantKey(ClientID, grant)
		if outer["grant_sha256"] == key {
			ctx = context.WithValue(ctx, legacyGrantKey{}, key)
		}
	}
	return ctx
}

func refreshJournalFromContext(ctx context.Context) RefreshJournal {
	if journal, _ := ctx.Value(refreshJournalKey{}).(RefreshJournal); journal != nil {
		return journal
	}
	return &processRefreshJournal
}

type refreshOutcomeUnknownError struct {
	Stage string
	Cause error
}

func (e *refreshOutcomeUnknownError) Error() string {
	return "refresh_outcome_unknown: " + e.Stage + "; reconcile the credential or sign in again"
}

func (e *refreshOutcomeUnknownError) Unwrap() error { return e.Cause }

func IsRefreshOutcomeUnknown(err error) bool {
	var target *refreshOutcomeUnknownError
	return errors.As(err, &target)
}

type refreshPreSendError struct {
	Stage string
	Cause error
}

func (e *refreshPreSendError) Error() string { return "token refresh stopped before send: " + e.Stage }
func (e *refreshPreSendError) Unwrap() error { return e.Cause }

func IsRefreshPreSendError(err error) bool {
	var target *refreshPreSendError
	return !IsRefreshOutcomeUnknown(err) && errors.As(err, &target)
}

type refreshGrantRejected struct{ Code string }

func (e *refreshGrantRejected) Error() string {
	if e.Code == "invalid_grant" {
		return "credential refresh rejected: invalid_grant"
	}
	return "credential refresh rejected: invalid_grant (" + e.Code + ")"
}

func refreshGrantKey(clientID, token string) string {
	sum := sha256.Sum256([]byte(clientID + "\x00" + token))
	return hex.EncodeToString(sum[:])
}

const pendingRefreshReceipt = `{"state":"pending"}`

type refreshReceipt[T any] struct {
	State     string    `json:"state,omitempty"`
	Rejected  string    `json:"rejected,omitempty"`
	Value     *T        `json:"value,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	Successor string    `json:"successor,omitempty"`
}

const macOSReadinessStage = "macos-readiness"

func isRefreshReadinessError(err error) bool {
	var preSend *refreshPreSendError
	return !IsRefreshOutcomeUnknown(err) && errors.As(err, &preSend) && preSend.Stage == macOSReadinessStage
}

var pendingGrants sync.Map

type grantAttempt[T any] struct {
	done  chan struct{}
	value *T
	err   error
}

func renewGrant[T any](
	ctx context.Context, clientID, grant string, exchange func(context.Context) (*T, error),
	rotation func(*T) (nextGrant, expiry string),
) (*T, error) {
	readiness := auth.MacOSRefreshReadiness(ctx)
	key := refreshGrantKey(clientID, grant)
	attempt := &grantAttempt[T]{done: make(chan struct{})}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		active, joined := pendingGrants.LoadOrStore(key, attempt)
		if !joined {
			break
		}
		other, ok := active.(*grantAttempt[T])
		if !ok {
			return nil, errors.New("conflicting credential refresh partitions")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-other.done:
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if readiness == nil && isRefreshReadinessError(other.err) {
			// The background worker released its claim without dispatching.
			continue
		}
		return other.value, other.err
	}
	defer close(attempt.done)
	defer pendingGrants.Delete(key)
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codexRefreshTimeout)
	defer cancel()
	attempt.value, attempt.err = journalRefresh(
		refreshCtx, clientID, grant, func() (*T, error) {
			if readiness != nil {
				if err := readiness(ctx); err != nil {
					return nil, &refreshPreSendError{Stage: macOSReadinessStage, Cause: err}
				}
				if err := ctx.Err(); err != nil {
					return nil, &refreshPreSendError{Stage: macOSReadinessStage, Cause: err}
				}
			}
			return exchange(refreshCtx)
		}, rotation,
	)
	return attempt.value, attempt.err
}

func journalRefresh[T any](
	ctx context.Context, clientID, grant string, exchange func() (*T, error),
	rotation func(*T) (nextGrant, expiry string),
) (*T, error) {
	journal := refreshJournalFromContext(ctx)
	key := refreshGrantKey(clientID, grant)
	claimed, err := journal.RefreshClaim(ctx, key)
	if ctx.Value(legacyGrantKey{}) == key && (claimed || err != nil) {
		// An imported unknown outcome reserves this grant; a completed local receipt still wins.
		return nil, &refreshOutcomeUnknownError{Stage: "legacy-claim", Cause: err}
	}
	if err != nil {
		if IsRefreshPreSendError(err) {
			return nil, err
		}
		return nil, &refreshOutcomeUnknownError{Stage: "claim", Cause: err}
	}
	if !claimed {
		return readRefreshReceipt[T](ctx, journal, key)
	}

	value, exchangeErr := exchange()
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), codexRefreshTimeout)
	defer cancel()
	if IsRefreshPreSendError(exchangeErr) {
		if err = journal.RefreshRelease(persistCtx, key); err != nil {
			return nil, &refreshOutcomeUnknownError{Stage: "release", Cause: err}
		}
		return nil, exchangeErr
	}
	var receipt refreshReceipt[T]
	switch {
	case exchangeErr == nil:
		nextGrant, expiry := rotation(value)
		receipt.Value = value
		receipt.ExpiresAt, err = time.Parse(time.RFC3339Nano, expiry)
		if err != nil || !receipt.ExpiresAt.After(time.Now()) {
			receipt = refreshReceipt[T]{State: "invalid_expiry"}
			exchangeErr = &refreshOutcomeUnknownError{Stage: receipt.State, Cause: err}
		} else if nextGrant != "" && nextGrant != grant {
			receipt.Successor = refreshGrantKey(clientID, nextGrant)
		}
	default:
		if rejected, ok := errors.AsType[*refreshGrantRejected](exchangeErr); ok {
			receipt.Rejected = rejected.Code
		} else if unknown, ok := errors.AsType[*refreshOutcomeUnknownError](exchangeErr); ok {
			receipt.State = unknown.Stage
		} else {
			receipt.State = "exchange"
			exchangeErr = &refreshOutcomeUnknownError{Stage: receipt.State, Cause: exchangeErr}
		}
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return nil, &refreshOutcomeUnknownError{Stage: "receipt-encode", Cause: err}
	}
	if err = journal.RefreshComplete(persistCtx, key, raw); err != nil {
		return nil, &refreshOutcomeUnknownError{Stage: "receipt-write", Cause: err}
	}
	if exchangeErr != nil {
		return nil, exchangeErr
	}
	return value, nil
}

func readRefreshReceipt[T any](ctx context.Context, journal RefreshJournal, key string) (*T, error) {
	var last refreshReceipt[T]
	seen := make(map[string]struct{})
	for len(seen) < 1024 {
		if _, exists := seen[key]; exists {
			return nil, &refreshOutcomeUnknownError{Stage: "receipt-cycle"}
		}
		seen[key] = struct{}{}
		raw, err := journal.RefreshRead(ctx, key)
		if err != nil {
			return nil, &refreshOutcomeUnknownError{Stage: "receipt-read", Cause: err}
		}
		if raw == nil {
			if last.Value == nil {
				return nil, &refreshPreSendError{Stage: "peer-released-claim"}
			}
			break
		}
		var receipt refreshReceipt[T]
		if err = json.Unmarshal(raw, &receipt); err != nil {
			return nil, &refreshOutcomeUnknownError{Stage: "receipt-decode", Cause: err}
		}
		if receipt.State != "" {
			return nil, &refreshOutcomeUnknownError{Stage: "recorded-outcome"}
		}
		if receipt.Rejected != "" {
			if code := recognizedGrantRejection(receipt.Rejected); code != "" {
				return nil, &refreshGrantRejected{Code: code}
			}
			return nil, &refreshOutcomeUnknownError{Stage: "receipt-decode"}
		}
		if receipt.Value == nil || receipt.ExpiresAt.IsZero() {
			return nil, &refreshOutcomeUnknownError{Stage: "invalid-receipt"}
		}
		last = receipt
		if receipt.Successor == "" {
			break
		}
		key = receipt.Successor
	}
	if len(seen) == 1024 {
		return nil, &refreshOutcomeUnknownError{Stage: "receipt-chain-limit"}
	}
	if !last.ExpiresAt.After(time.Now()) {
		return nil, &refreshOutcomeUnknownError{Stage: "receipt-expired"}
	}
	return last.Value, nil
}

func recognizedGrantRejection(code string) string {
	switch code {
	case "invalid_grant",
		"refresh_token_reused",
		"refresh_token_expired",
		"refresh_token_invalidated",
		"refresh_token_revoked":
		return code
	default:
		return ""
	}
}

func refreshHTTPError(status int, raw []byte) error {
	if status == http.StatusBadRequest || status == http.StatusUnauthorized {
		var failure struct {
			Error json.RawMessage `json:"error"`
			Code  string          `json:"code"`
		}
		if json.Unmarshal(raw, &failure) == nil {
			var name string
			var detail struct {
				Code string `json:"code"`
			}
			_ = json.Unmarshal(failure.Error, &name)
			_ = json.Unmarshal(failure.Error, &detail)
			for _, candidate := range []string{failure.Code, detail.Code, name} {
				if code := recognizedGrantRejection(candidate); code != "" {
					return &refreshGrantRejected{Code: code}
				}
			}
		}
	}
	return &refreshOutcomeUnknownError{Stage: fmt.Sprintf("http-%d", status)}
}

var processRefreshJournal = memoryRefreshJournal{entries: make(map[string][]byte)}

type memoryRefreshJournal struct {
	mu      sync.Mutex
	entries map[string][]byte
}

func (j *memoryRefreshJournal) RefreshClaim(_ context.Context, key string) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, exists := j.entries[key]; exists {
		return false, nil
	}
	j.entries[key] = []byte(pendingRefreshReceipt)
	return true, nil
}

func (j *memoryRefreshJournal) RefreshRead(_ context.Context, key string) ([]byte, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.entries[key], nil
}

func (j *memoryRefreshJournal) RefreshComplete(_ context.Context, key string, receipt []byte) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.entries[key] = receipt
	return nil
}

func (j *memoryRefreshJournal) RefreshRelease(_ context.Context, key string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.entries, key)
	return nil
}

type refreshRequestBody struct {
	io.ReadCloser
	started *atomic.Bool
}

func (b refreshRequestBody) Read(p []byte) (int, error) {
	b.started.Store(true)
	return b.ReadCloser.Read(p)
}

type refreshWriteProbe struct {
	net.Conn
	written atomic.Int64
	writing atomic.Int64
	stopped atomic.Bool
}

func (c *refreshWriteProbe) Write(p []byte) (int, error) {
	c.writing.Add(1)
	defer c.writing.Add(-1)
	if c.stopped.Load() {
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Write(p)
	c.written.Add(int64(n))
	return n, err
}

func (c *refreshWriteProbe) noWritesSince(start int64) bool {
	c.stopped.Store(true)
	_ = c.Conn.Close()
	return c.writing.Load() == 0 && c.written.Load() == start
}

func isolateRefreshTransport(base http.RoundTripper) *http.Transport {
	if base == nil {
		base = http.DefaultTransport
	}
	transport, ok := base.(*http.Transport)
	if !ok || transport == nil {
		return nil
	}
	isolated := transport.Clone()
	// Some proxies truncate a response when the request advertises Connection: close.
	isolated.DisableKeepAlives = false
	isolated.MaxIdleConnsPerHost = -1
	//lint:ignore SA1019 Caller-provided transports may still use the legacy DialTLS callback.
	if isolated.DialTLSContext != nil || isolated.DialTLS != nil ||
		isolated.Protocols != nil && isolated.Protocols.UnencryptedHTTP2() {
		return isolated
	}
	dial := isolated.DialContext
	if dial == nil {
		//lint:ignore SA1019 Caller-provided transports may still use the legacy Dial callback.
		if legacyDial := isolated.Dial; legacyDial != nil {
			dial = func(_ context.Context, network, address string) (net.Conn, error) {
				return legacyDial(network, address)
			}
		} else {
			dial = new(net.Dialer).DialContext
		}
	}
	isolated.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil || conn == nil {
			return conn, err
		}
		return &refreshWriteProbe{Conn: conn}, nil
	}
	return isolated
}

type refreshResponseBody struct {
	io.ReadCloser
	transport *http.Transport
}

func (b refreshResponseBody) Close() error {
	err := b.ReadCloser.Close()
	b.transport.CloseIdleConnections()
	return err
}

func (o *Auth) sendRefresh(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, &refreshPreSendError{Stage: "request-context", Cause: err}
	}
	type writeBaseline struct {
		probe *refreshWriteProbe
		bytes int64
	}
	var baseline atomic.Pointer[writeBaseline]
	var acquiring, mayHaveSent atomic.Bool
	req.GetBody = nil
	req.Body = refreshRequestBody{ReadCloser: req.Body, started: &mayHaveSent}
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { acquiring.Store(true) },
		GotConn: func(info httptrace.GotConnInfo) {
			mayHaveSent.Store(true)
			conn := info.Conn
			if tlsConn, ok := conn.(*tls.Conn); ok {
				// HTTP/2 writes frames independently of this request.
				if tlsConn.ConnectionState().NegotiatedProtocol == "h2" {
					return
				}
				conn = tlsConn.NetConn()
			}
			if probe, ok := conn.(*refreshWriteProbe); ok && !info.Reused && probe.writing.Load() == 0 {
				baseline.CompareAndSwap(nil, &writeBaseline{probe: probe, bytes: probe.written.Load()})
			}
		},
		WroteHeaders: func() { mayHaveSent.Store(true) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				mayHaveSent.Store(true)
			}
		},
	}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	client := *o.httpClient
	isolated := isolateRefreshTransport(client.Transport)
	if isolated != nil {
		client.Transport = isolated
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err == nil {
		if isolated != nil {
			resp.Body = refreshResponseBody{ReadCloser: resp.Body, transport: isolated}
		}
		return resp, nil
	}
	if isolated != nil {
		isolated.CloseIdleConnections()
	}
	var dns *net.DNSError
	var conn *net.OpError
	if !mayHaveSent.Load() && (acquiring.Load() || errors.As(err, &dns) || errors.As(err, &conn) && conn.Op == "dial") {
		return nil, &refreshPreSendError{Stage: "connect", Cause: err}
	}
	if start := baseline.Load(); start != nil && start.probe.noWritesSince(start.bytes) {
		return nil, &refreshPreSendError{Stage: "write-zero", Cause: err}
	}
	return nil, &refreshOutcomeUnknownError{Stage: "transport", Cause: err}
}
