package pluginhost

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginabi"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

type streamBridge struct {
	next    atomic.Uint64
	mu      sync.Mutex
	streams map[string]*streamEntry
}

type streamInput struct {
	chunk    pluginapi.ExecutorStreamChunk
	accepted chan bool
}

type streamEntry struct {
	pluginID     string
	instanceID   uintptr
	owner        *hostCallbackInstance
	input        chan streamInput
	chunks       chan pluginapi.ExecutorStreamChunk
	done         chan struct{}
	abort        chan struct{}
	finished     chan struct{}
	measurements *executorMeasurements
	abortOnce    sync.Once
	onDone       func()
	mu           sync.Mutex
	closed       bool
	closeErr     error
}

type rpcStreamEmitRequest struct {
	StreamID          string                       `json:"stream_id"`
	UsageMeasurements []pluginapi.UsageMeasurement `json:"usage_measurements,omitempty"`
	Payload           []byte                       `json:"payload,omitempty"`
	Error             string                       `json:"error,omitempty"`
	ErrorDetail       *pluginabi.Error             `json:"error_detail,omitempty"`
}

type rpcStreamCloseRequest struct {
	StreamID          string                       `json:"stream_id"`
	UsageMeasurements []pluginapi.UsageMeasurement `json:"usage_measurements,omitempty"`
	Error             string                       `json:"error,omitempty"`
	ErrorDetail       *pluginabi.Error             `json:"error_detail,omitempty"`
}

func pluginStreamFailure(message string, detail *pluginabi.Error) error {
	if detail != nil {
		errorDetail := *detail
		if errorDetail.Message == "" {
			errorDetail.Message = message
		}
		return decodePluginError(&errorDetail)
	}
	if message != "" {
		return fmt.Errorf("%s", message)
	}
	return nil
}

func newStreamBridge() *streamBridge {
	return &streamBridge{streams: make(map[string]*streamEntry)}
}

func newStreamEntry(onDone func()) *streamEntry {
	entry := &streamEntry{
		input:    make(chan streamInput),
		chunks:   make(chan pluginapi.ExecutorStreamChunk),
		done:     make(chan struct{}),
		abort:    make(chan struct{}),
		finished: make(chan struct{}),
		onDone:   onDone,
	}
	go entry.forward()
	return entry
}

func (e *streamEntry) forward() {
	defer close(e.finished)
	defer close(e.chunks)
	defer func() {
		if e.onDone != nil {
			e.onDone()
		}
	}()
	// Keep accepted chunks private so cancellation can discard undelivered data.
	const queueCapacity = 17
	pending := make([]pluginapi.ExecutorStreamChunk, 0, queueCapacity)
	closing := false
	for {
		select {
		case <-e.abort:
			return
		default:
		}
		if closing && len(pending) == 0 {
			return
		}
		var input chan streamInput
		if len(pending) < queueCapacity {
			input = e.input
		}
		var output chan pluginapi.ExecutorStreamChunk
		var next pluginapi.ExecutorStreamChunk
		if len(pending) > 0 {
			output = e.chunks
			next = pending[0]
		}
		if closing {
			select {
			case <-e.abort:
				return
			case output <- next:
				pending = pending[1:]
			}
			continue
		}
		select {
		case <-e.abort:
			return
		case <-e.done:
			e.mu.Lock()
			closeErr := e.closeErr
			e.mu.Unlock()
			if closeErr != nil {
				pending = append(pending, pluginapi.ExecutorStreamChunk{Err: closeErr})
			}
			closing = true
		case request := <-input:
			e.mu.Lock()
			if e.closed || (e.owner != nil && e.owner.closed.Load()) ||
				!e.measurements.observe(request.chunk.UsageMeasurements, false) {
				request.accepted <- false
				e.mu.Unlock()
				continue
			}
			if len(request.chunk.UsageMeasurements) == 0 || len(request.chunk.Payload) > 0 || request.chunk.Err != nil {
				request.chunk.UsageMeasurements = nil
				pending = append(pending, request.chunk)
			}
			request.accepted <- true
			e.mu.Unlock()
		case output <- next:
			pending = pending[1:]
		}
	}
}

func (e *streamEntry) ownedBy(ctx context.Context) bool {
	pluginID, id := modelStreamOwner(ctx)
	return e.pluginID == pluginID && e.instanceID == id && e.owner == hostCallbackInstanceFromContext(ctx)
}

func (e *streamEntry) emit(ctx context.Context, chunk pluginapi.ExecutorStreamChunk) error {
	if ctx == nil {
		ctx = context.Background()
	}
	request := streamInput{chunk: chunk, accepted: make(chan bool, 1)}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-e.done:
		return fmt.Errorf("stream is closed")
	case <-e.abort:
		return fmt.Errorf("stream is closed")
	case e.input <- request:
	}
	if <-request.accepted {
		return nil
	}
	return fmt.Errorf("stream is closed")
}

func (e *streamEntry) close(err error, items []pluginapi.UsageMeasurement) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.owner != nil && e.owner.closed.Load() {
		return fmt.Errorf("plugin stream owner is no longer active")
	}
	if len(items) > 0 && (e.closed || !e.measurements.observe(items, false)) {
		return fmt.Errorf("stream measurements are no longer accepted")
	}
	if !e.closed {
		e.closed = true
		e.closeErr = err
		close(e.done)
	}
	return nil
}

func (e *streamEntry) cancel() {
	if e == nil {
		return
	}
	e.abortOnce.Do(
		func() {
			e.mu.Lock()
			e.closed = true
			close(e.abort)
			e.mu.Unlock()
		},
	)
	<-e.finished
}

func (b *streamBridge) open(
	ctx context.Context,
	onDone ...func(),
) (string, <-chan pluginapi.ExecutorStreamChunk, func()) {
	if b == nil || (ctx != nil && ctx.Err() != nil) {
		chunks := make(chan pluginapi.ExecutorStreamChunk)
		close(chunks)
		return "", chunks, func() {}
	}
	id := strconv.FormatUint(b.next.Add(1), 10)
	var entry *streamEntry
	entry = newStreamEntry(
		func() {
			if len(onDone) > 0 && onDone[0] != nil {
				onDone[0]()
			}
			b.remove(id, entry)
		},
	)
	entry.pluginID, entry.instanceID = modelStreamOwner(ctx)
	entry.owner = hostCallbackInstanceFromContext(ctx)
	entry.measurements = measurementsFromContext(ctx)
	b.mu.Lock()
	if entry.owner != nil && entry.owner.closed.Load() {
		b.mu.Unlock()
		entry.cancel()
		return "", entry.chunks, func() {}
	}
	b.streams[id] = entry
	b.mu.Unlock()
	cleanup := func() {
		b.abort(id)
	}
	if ctx != nil && ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				b.abort(id)
			case <-entry.finished:
			}
		}()
	}
	return id, entry.chunks, cleanup
}

func (b *streamBridge) emit(ctx context.Context, id string, chunk pluginapi.ExecutorStreamChunk) error {
	if b == nil || id == "" {
		return fmt.Errorf("stream id is required")
	}
	b.mu.Lock()
	entry := b.streams[id]
	b.mu.Unlock()
	if entry == nil {
		return fmt.Errorf("stream %s is not open", id)
	}
	if !entry.ownedBy(ctx) {
		return fmt.Errorf("stream does not belong to the calling plugin instance")
	}
	if err := entry.emit(ctx, chunk); err != nil {
		return fmt.Errorf("stream %s: %w", id, err)
	}
	return nil
}

func (b *streamBridge) close(id string, errorMessage string) {
	if b == nil || id == "" {
		return
	}
	b.mu.Lock()
	entry := b.streams[id]
	b.mu.Unlock()
	if entry != nil {
		_ = entry.close(pluginStreamFailure(errorMessage, nil), nil)
	}
}

func (b *streamBridge) closeOwned(
	ctx context.Context, id string, err error, items []pluginapi.UsageMeasurement,
) error {
	var entry *streamEntry
	if b != nil && id != "" {
		b.mu.Lock()
		entry = b.streams[id]
		b.mu.Unlock()
	}
	if entry == nil {
		if len(items) != 0 {
			return fmt.Errorf("stream measurements are no longer accepted")
		}
		return nil
	}
	if !entry.ownedBy(ctx) {
		return fmt.Errorf("stream does not belong to the calling plugin instance")
	}
	return entry.close(err, items)
}

func (b *streamBridge) closeInstance(pluginID string, instanceID uintptr) {
	if b == nil {
		return
	}
	b.mu.Lock()
	var entries []*streamEntry
	for id, entry := range b.streams {
		if entry.pluginID == pluginID && entry.instanceID == instanceID {
			delete(b.streams, id)
			entries = append(entries, entry)
		}
	}
	b.mu.Unlock()
	for _, entry := range entries {
		entry.cancel()
	}
}

func (b *streamBridge) abort(id string) {
	if b == nil || id == "" {
		return
	}
	b.mu.Lock()
	entry := b.streams[id]
	b.mu.Unlock()
	entry.cancel()
}

func (b *streamBridge) remove(id string, expected *streamEntry) {
	if b == nil || id == "" || expected == nil {
		return
	}
	b.mu.Lock()
	if b.streams[id] == expected {
		delete(b.streams, id)
	}
	b.mu.Unlock()
}
