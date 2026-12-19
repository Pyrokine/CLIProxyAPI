package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

var (
	ErrUsageDeliveryPending     = errors.New("plugin usage delivery is pending")
	ErrUsageDeliveryUnavailable = errors.New("plugin usage consumer is unavailable")
)

const (
	externalUsageReceiptTTL = 15 * time.Minute
	maxExternalUsageEvents  = 32768
)

type externalUsageCompletionKey struct{}

type externalUsageReceipt struct {
	done chan struct{}
	err  error
}

type externalUsageEvent struct {
	consumers []string
	receipts  map[string]*externalUsageReceipt
	expires   time.Time
	users     int
}

// HasUsagePlugins reports whether new events have a configured consumer.
func (h *Host) HasUsagePlugins() bool {
	if h == nil {
		return false
	}
	for _, record := range h.Snapshot().records {
		if record.plugin.Capabilities.UsagePlugin != nil {
			return true
		}
	}
	return false
}

// HandleUsage delivers an embedding caller's event without publishing it to the local usage queue.
func (h *Host) HandleUsage(ctx context.Context, usage pluginapi.UsageRecord) error {
	if h == nil {
		return ErrUsageDeliveryUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	usage.RequestID = strings.TrimSpace(usage.RequestID)
	snapshot := h.Snapshot()
	event, err := h.retainExternalUsageEvent(usage.RequestID, snapshot)
	if err != nil || event == nil {
		return err
	}
	defer func() {
		h.usageMu.Lock()
		event.users--
		h.usageMu.Unlock()
	}()

	usage.APIKey = ""
	usage.BaseURL = strings.TrimSpace(usage.BaseURL)
	if usage.BaseURL != "" {
		usage.BaseURL = redactedProxyURL(usage.BaseURL)
	}
	usage.Failure.Body = string(util.MaskSensitivePayload([]byte(usage.Failure.Body)))
	if use := cloneHeader(usage.ResponseHeaders); use != nil {
		for key, values := range use {
			if strings.EqualFold(key, "Set-Cookie") {
				delete(use, key)
				continue
			}
			for i := range values {
				values[i] = util.MaskSensitiveHeaderValue(key, values[i])
			}
		}
		usage.ResponseHeaders = use
	}

	for _, consumer := range event.consumers {
		if err := h.deliverExternalUsage(ctx, snapshot, event, consumer, usage); err != nil {
			return err
		}
	}
	return nil
}

func (h *Host) retainExternalUsageEvent(id string, snapshot *Snapshot) (*externalUsageEvent, error) {
	now := time.Now()
	h.usageMu.Lock()
	defer h.usageMu.Unlock()
	if previous := h.externalUsageEvents[id]; previous != nil {
		if previous.users != 0 || now.Before(previous.expires) {
			previous.users++
			return previous, nil
		}
		delete(h.externalUsageEvents, id)
	}
	var consumers []string
	for _, record := range snapshot.records {
		if record.plugin.Capabilities.UsagePlugin != nil {
			consumers = append(consumers, record.id)
		}
	}
	if len(consumers) == 0 {
		return nil, nil
	}
	if id == "" || len(id) > 128 {
		return nil, fmt.Errorf("external plugin usage requires a stable execution ID")
	}
	if len(h.externalUsageEvents) >= maxExternalUsageEvents {
		for key, previous := range h.externalUsageEvents {
			if previous.users == 0 && !now.Before(previous.expires) {
				delete(h.externalUsageEvents, key)
			}
		}
		if len(h.externalUsageEvents) >= maxExternalUsageEvents {
			return nil, ErrUsageDeliveryPending
		}
	}
	if h.externalUsageEvents == nil {
		h.externalUsageEvents = make(map[string]*externalUsageEvent)
	}
	event := &externalUsageEvent{
		consumers: consumers, receipts: make(map[string]*externalUsageReceipt),
		expires: now.Add(externalUsageReceiptTTL), users: 1,
	}
	h.externalUsageEvents[id] = event
	return event, nil
}

func (h *Host) deliverExternalUsage(
	ctx context.Context,
	snapshot *Snapshot,
	event *externalUsageEvent,
	consumer string,
	usage pluginapi.UsageRecord,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.usageMu.Lock()
	if receipt := event.receipts[consumer]; receipt != nil {
		h.usageMu.Unlock()
		return waitUsageReceipt(ctx, receipt)
	}
	var record capabilityRecord
	for _, active := range snapshot.records {
		if active.id == consumer && active.plugin.Capabilities.UsagePlugin != nil {
			record = active
			break
		}
	}
	if record.id == "" {
		h.usageMu.Unlock()
		return ErrUsageDeliveryUnavailable
	}
	if h.usageHolds[consumer] != nil {
		h.usageMu.Unlock()
		return ErrUsageDeliveryPending
	}
	for _, retirement := range h.usageRetirements[consumer] {
		if !retirement.Drained() {
			h.usageMu.Unlock()
			return ErrUsageDeliveryPending
		}
	}
	receipt := &externalUsageReceipt{done: make(chan struct{})}
	event.receipts[consumer] = receipt
	event.users++
	h.usageMu.Unlock()

	usage.ResponseHeaders = cloneHeader(usage.ResponseHeaders)
	if usage.Detail.Measurements != nil {
		usage.Detail.Measurements = pluginapi.UsageMeasurementsPtr(*usage.Detail.Measurements)
	}
	for _, sample := range []**int64{
		&usage.Detail.CacheCreation5mTokens, &usage.Detail.CacheCreation1hTokens,
		&usage.Detail.TextInputTokens, &usage.Detail.ImageInputTokens, &usage.Detail.AudioInputTokens,
		&usage.Detail.VideoInputTokens, &usage.Detail.FileInputTokens,
		&usage.Detail.CachedTextTokens, &usage.Detail.CachedImageTokens, &usage.Detail.CachedAudioTokens,
		&usage.Detail.TextOutputTokens, &usage.Detail.ImageOutputTokens, &usage.Detail.AudioOutputTokens,
	} {
		if *sample != nil {
			*sample = new(**sample)
		}
	}
	go func() {
		delivery, cancel := usageDeliveryContext(h, ctx)
		defer cancel()
		delivery = context.WithValue(delivery, externalUsageCompletionKey{}, true)
		err := h.invokeUsagePlugin(delivery, snapshot, record, usage)
		h.usageMu.Lock()
		receipt.err = err
		if err != nil {
			delete(event.receipts, consumer)
		}
		event.users--
		event.expires = time.Now().Add(externalUsageReceiptTTL)
		close(receipt.done)
		h.usageMu.Unlock()
	}()
	return waitUsageReceipt(ctx, receipt)
}

func pluginUsageDetail(record coreusage.Record, responseTier string) pluginapi.UsageDetail {
	observed := record.Detail
	detail := pluginapi.UsageDetail{
		InputTokens: observed.InputTokens, OutputTokens: observed.OutputTokens,
		ReasoningTokens: observed.ReasoningTokens,
		CachedTokens:    observed.CachedTokens, CacheReadTokens: observed.CacheReadTokens,
		CacheCreationTokens: observed.CacheCreationTokens, TotalTokens: observed.TotalTokens,
		ResponseServiceTier: responseTier,
	}
	if observed.Measurements != nil {
		detail.Measurements = pluginapi.UsageMeasurementsPtr(*observed.Measurements)
	}
	if observed.CacheCreation5mInputTokens > 0 {
		detail.CacheCreation5mTokens = new(observed.CacheCreation5mInputTokens)
	}
	if observed.CacheCreation1hInputTokens > 0 {
		detail.CacheCreation1hTokens = new(observed.CacheCreation1hInputTokens)
	}
	billing := observed.BillingMetadata
	if billing == nil {
		billing = record.BillingMetadata
	}
	if billing == nil || !billing.Valid() || len(billing.Modalities) == 0 {
		return detail
	}
	counts := make(map[[2]string]*int64, len(billing.Modalities))
	for _, entry := range billing.Modalities {
		key := [2]string{entry.Category, entry.Modality}
		if _, duplicate := counts[key]; duplicate {
			counts[key] = nil
		} else {
			counts[key] = new(entry.Tokens)
		}
	}
	count := func(category, modality string) *int64 { return counts[[2]string{category, modality}] }
	input := func(modality string) *int64 {
		uncached := count("uncached_input", modality)
		if uncached == nil {
			return nil
		}
		if cached, supplied := counts[[2]string{"cache_read", modality}]; supplied {
			if cached == nil {
				return nil
			}
			if total, ok := coreusage.AddNonNegativeInt64(*uncached, *cached); ok {
				return &total
			}
			return nil
		}
		if (observed.CacheReadReported || record.CacheReadReported) && observed.CacheReadTokens == 0 {
			return uncached
		}
		return nil
	}
	detail.TextInputTokens, detail.ImageInputTokens = input("text"), input("image")
	detail.AudioInputTokens, detail.VideoInputTokens, detail.FileInputTokens = input(
		"audio",
	), input(
		"video",
	), input(
		"file",
	)
	detail.CachedTextTokens, detail.CachedImageTokens, detail.CachedAudioTokens = count(
		"cache_read", "text",
	), count("cache_read", "image"), count("cache_read", "audio")
	detail.TextOutputTokens, detail.ImageOutputTokens, detail.AudioOutputTokens = count(
		"output", "text",
	), count("output", "image"), count("output", "audio")
	return detail
}

const maxHeldPluginUsage = 512

type pluginUsageHold struct {
	mu       sync.Mutex
	pending  []pluginapi.UsageRecord
	missed   uint64
	resumed  bool
	consumer pluginapi.UsagePlugin
}

func (hold *pluginUsageHold) HandleUsage(ctx context.Context, record pluginapi.UsageRecord) {
	hold.mu.Lock()
	if !hold.resumed {
		if len(hold.pending) < maxHeldPluginUsage {
			hold.pending = append(hold.pending, record)
		} else {
			hold.missed++
		}
		hold.mu.Unlock()
		return
	}
	consumer := hold.consumer
	hold.mu.Unlock()
	if consumer != nil {
		consumer.HandleUsage(ctx, record)
	}
}

func (h *Host) beginPluginUsageHold(ctx context.Context, previous *loadedPlugin) (*pluginUsageHold, error) {
	id := previous.id
	key := h.usagePluginKey(id)
	h.usageMu.Lock()
	if _, active := h.usagePluginKeys[key]; !active {
		h.usageMu.Unlock()
		return nil, nil
	}
	if h.usageHolds == nil {
		h.usageHolds = make(map[string]*pluginUsageHold)
	}
	hold := &pluginUsageHold{}
	h.usageHolds[id] = hold
	retirement := h.usageDispatcher().RegisterNamedWithRetirement(
		key, &usageAdapter{host: h, pluginID: id, plugin: hold},
	)
	h.addUsageRetirementLocked(id, retirement)
	retirements := slices.Clone(h.usageRetirements[id])
	var external []<-chan struct{}
	for _, event := range h.externalUsageEvents {
		if receipt := event.receipts[id]; receipt != nil {
			select {
			case <-receipt.done:
			default:
				external = append(external, receipt.done)
			}
		}
	}
	h.usageMu.Unlock()
	wait, cancel := boundedPluginShutdownContext(ctx)
	defer cancel()
	for _, previous := range retirements {
		if err := previous.WaitContext(wait); err != nil {
			return hold, err
		}
	}
	for _, done := range external {
		select {
		case <-done:
		case <-wait.Done():
			return hold, wait.Err()
		}
	}
	if client, ok := previous.client.(*guardedPluginClient); ok {
		return hold, client.waitUsage(wait)
	}
	return hold, wait.Err()
}

func (h *Host) finishPluginUsageHold(id string, hold *pluginUsageHold, allow bool) {
	snapshot := h.Snapshot()
	var record capabilityRecord
	if allow {
		for _, candidate := range h.activeRecordsFromSnapshot(snapshot) {
			if candidate.id == id && candidate.plugin.Capabilities.UsagePlugin != nil {
				record = candidate
				break
			}
		}
	}
	ctx, cancel := usageDeliveryContext(h, context.Background())
	defer cancel()
	for {
		valid := record.id != "" && h.Snapshot() == snapshot && !h.isPluginFused(id)
		hold.mu.Lock()
		if !valid || ctx.Err() != nil || len(hold.pending) == 0 {
			dropped := hold.missed + uint64(len(hold.pending))
			hold.pending = nil
			hold.resumed = true
			if valid {
				hold.consumer = record.plugin.Capabilities.UsagePlugin
			}
			hold.mu.Unlock()
			if dropped != 0 {
				log.WithField("plugin_id", id).WithField(
					"record_count", dropped,
				).Warn("pluginhost: usage records left unconfirmed during replacement")
			}
			if !valid {
				h.unregisterUsagePlugin(id)
			}
			break
		}
		usage := hold.pending[0]
		hold.pending[0] = pluginapi.UsageRecord{}
		hold.pending = hold.pending[1:]
		hold.mu.Unlock()
		if err := h.invokeUsagePlugin(ctx, snapshot, record, usage); err != nil {
			log.WithField("plugin_id", id).Warn("pluginhost: replayed usage record was not confirmed")
		}
	}
	h.usageMu.Lock()
	if h.usageHolds[id] == hold {
		delete(h.usageHolds, id)
	}
	h.usageMu.Unlock()
}

func waitUsageReceipt(ctx context.Context, receipt *externalUsageReceipt) error {
	select {
	case <-receipt.done:
		return receipt.err
	case <-ctx.Done():
		return errors.Join(ErrUsageDeliveryPending, ctx.Err())
	}
}

func (h *Host) invokeUsagePlugin(
	ctx context.Context,
	snapshot *Snapshot,
	record capabilityRecord,
	usage pluginapi.UsageRecord,
) (err error) {
	if ctx.Err() != nil || h.Snapshot() != snapshot || h.isPluginFused(record.id) || !h.recordCurrent(record) {
		return ErrUsageDeliveryUnavailable
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "UsagePlugin.HandleUsage", recovered)
			err = ErrUsageDeliveryUnavailable
		}
	}()
	plugin := record.plugin.Capabilities.UsagePlugin
	if rpc, ok := plugin.(*rpcPluginAdapter); ok {
		return rpc.deliverUsage(ctx, usage)
	}
	plugin.HandleUsage(ctx, usage)
	return nil
}
