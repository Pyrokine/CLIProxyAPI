package helps

import (
	"container/list"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
)

// DefaultTransportCacheCapacity bounds how many transports a TransportCache keeps
// alive at once. Every cached transport owns an independent connection pool, so an
// unbounded cache would let idle sockets and the goroutines managing them grow
// without limit whenever keys churn.
const DefaultTransportCacheCapacity = 64

// TransportCache memoizes HTTP transports under a comparable key using a bounded
// LRU. Evicting an entry closes its idle connections so neither the pool nor its
// background goroutines outlive the cache entry.
type TransportCache[K comparable] struct {
	mu       sync.Mutex
	capacity int
	order    *list.List
	items    map[K]*list.Element
}

type transportCacheEntry[K comparable] struct {
	key       K
	transport *CachedTransport
}

// CachedTransport retires its idle pool without interrupting existing requests.
type CachedTransport struct {
	*http.Transport
	retired atomic.Bool
	late    func() *http.Transport
}

func (t *CachedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.retired.Load() {
		// A request that already selected this transport can finish without reviving its pool.
		return t.late().RoundTrip(req)
	}
	resp, err := t.Transport.RoundTrip(req)
	if t.retired.Load() {
		t.CloseIdleConnections()
	}
	if resp != nil && resp.Body != nil && resp.Body != http.NoBody && resp.StatusCode != http.StatusSwitchingProtocols {
		resp.Body = &cachedTransportBody{ReadCloser: resp.Body, transport: t}
	}
	return resp, err
}

type cachedTransportBody struct {
	io.ReadCloser
	transport *CachedTransport
}

func (b *cachedTransportBody) Close() error {
	err := b.ReadCloser.Close()
	if b.transport.retired.Load() {
		b.transport.CloseIdleConnections()
	}
	return err
}

func (e *transportCacheEntry[K]) retire() *CachedTransport {
	e.transport.retired.Store(true)
	return e.transport
}

// NewTransportCache returns a cache holding at most capacity transports. A
// non-positive capacity falls back to DefaultTransportCacheCapacity.
func NewTransportCache[K comparable](capacity int) *TransportCache[K] {
	if capacity <= 0 {
		capacity = DefaultTransportCacheCapacity
	}
	return &TransportCache[K]{
		capacity: capacity,
		order:    list.New(),
		items:    make(map[K]*list.Element, capacity),
	}
}

// Get returns the transport cached under key, calling build outside the cache lock
// on a miss. Concurrent builds for one key share the winning cached instance.
// The cache owns the transport returned by build.
func (c *TransportCache[K]) Get(key K, build func() (*http.Transport, error)) (*CachedTransport, error) {
	if c == nil {
		return nil, errors.New("transport cache: nil cache")
	}
	if build == nil {
		return nil, errors.New("transport cache: nil build function")
	}

	c.mu.Lock()
	if element, ok := c.items[key]; ok {
		c.order.MoveToFront(element)
		transport := element.Value.(*transportCacheEntry[K]).transport
		c.mu.Unlock()
		return transport, nil
	}
	c.mu.Unlock()

	transport, errBuild := build()
	if errBuild != nil {
		return nil, errBuild
	}
	if transport == nil {
		return nil, errors.New("transport cache: build returned no transport")
	}

	c.mu.Lock()
	if element, ok := c.items[key]; ok {
		c.order.MoveToFront(element)
		cached := element.Value.(*transportCacheEntry[K]).transport
		c.mu.Unlock()
		if transport != cached.Transport {
			transport.CloseIdleConnections()
		}
		return cached, nil
	}
	cached := &CachedTransport{
		Transport: transport,
		late: sync.OnceValue(
			func() *http.Transport {
				clone := transport.Clone()
				clone.DisableKeepAlives = true
				return clone
			},
		),
	}
	c.items[key] = c.order.PushFront(&transportCacheEntry[K]{key: key, transport: cached})
	evicted := c.evictLocked()
	c.mu.Unlock()

	for _, evictedTransport := range evicted {
		evictedTransport.CloseIdleConnections()
	}
	return cached, nil
}

func (c *TransportCache[K]) evictLocked() []*CachedTransport {
	var evicted []*CachedTransport
	for c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		entry := oldest.Value.(*transportCacheEntry[K])
		delete(c.items, entry.key)
		evicted = append(evicted, entry.retire())
	}
	return evicted
}

// Len reports how many transports the cache currently holds.
func (c *TransportCache[K]) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// Contains reports whether key exists in the cache.
func (c *TransportCache[K]) Contains(key K) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.items[key]
	return ok
}

// CloseKey removes the transport cached under key and closes its idle connections.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (c *TransportCache[K]) CloseKey(key K) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	element, ok := c.items[key]
	if !ok {
		c.mu.Unlock()
		return false
	}
	c.order.Remove(element)
	delete(c.items, key)
	transport := element.Value.(*transportCacheEntry[K]).retire()
	c.mu.Unlock()

	transport.CloseIdleConnections()
	return true
}

// CloseMatching removes every cached transport whose key satisfies predicate
// and closes its idle connections.
func (c *TransportCache[K]) CloseMatching(predicate func(key K) bool) int {
	if c == nil || predicate == nil {
		return 0
	}
	c.mu.Lock()
	var toClose []*CachedTransport
	for element := c.order.Front(); element != nil; {
		next := element.Next()
		entry := element.Value.(*transportCacheEntry[K])
		if predicate(entry.key) {
			c.order.Remove(element)
			delete(c.items, entry.key)
			toClose = append(toClose, entry.retire())
		}
		element = next
	}
	c.mu.Unlock()

	for _, transport := range toClose {
		transport.CloseIdleConnections()
	}
	return len(toClose)
}

// Purge drops every entry and closes all cached idle connections.
func (c *TransportCache[K]) Purge() {
	if c == nil {
		return
	}
	c.mu.Lock()
	toClose := make([]*CachedTransport, 0, c.order.Len())
	for element := c.order.Front(); element != nil; element = element.Next() {
		toClose = append(toClose, element.Value.(*transportCacheEntry[K]).retire())
	}
	c.order.Init()
	c.items = make(map[K]*list.Element, c.capacity)
	c.mu.Unlock()

	for _, transport := range toClose {
		transport.CloseIdleConnections()
	}
}
