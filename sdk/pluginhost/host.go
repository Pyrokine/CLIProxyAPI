// Package pluginhost exposes the plugin runtime to SDK embedding applications.
package pluginhost

import (
	"context"

	internal "github.com/Pyrokine/CLIProxyAPI/v6/internal/pluginhost"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

var (
	// ErrUsageDeliveryPending leaves event ownership with the caller.
	ErrUsageDeliveryPending = internal.ErrUsageDeliveryPending
	// ErrUsageDeliveryUnavailable reports that a selected consumer is unavailable.
	ErrUsageDeliveryUnavailable = internal.ErrUsageDeliveryUnavailable
)

// Host manages the configured native plugins of an embedding application.
type Host struct{ runtime *internal.Host }

// New constructs a host without starting a service.
func New() *Host { return &Host{runtime: internal.New()} }

// ApplyConfig reconciles plugins from the application's current configuration.
func (h *Host) ApplyConfig(ctx context.Context, cfg *config.Config) error {
	return h.runtime.ApplyConfig(ctx, cfg)
}

// ShutdownAllContext stops the configured plugins.
func (h *Host) ShutdownAllContext(ctx context.Context) error {
	return h.runtime.ShutdownAllContext(ctx)
}

// HasScheduler reports whether the host has an active scheduler.
func (h *Host) HasScheduler() bool {
	return h != nil && h.runtime != nil && h.runtime.HasScheduler()
}

// SchedulerWantsAcrossPriorities reports whether an active scheduler opted into lower priority tiers.
func (h *Host) SchedulerWantsAcrossPriorities() bool {
	return h != nil && h.runtime != nil && h.runtime.SchedulerWantsAcrossPriorities()
}

// SchedulerWantsAllPriorityCandidates reports whether the scheduler chain needs every eligible priority tier.
func (h *Host) SchedulerWantsAllPriorityCandidates() bool {
	return h != nil && h.runtime != nil && h.runtime.SchedulerWantsAllPriorityCandidates()
}

// PickAuth runs the active scheduler chain for the candidates admitted by the caller.
func (h *Host) PickAuth(ctx context.Context, req pluginapi.SchedulerPickRequest) (
	pluginapi.SchedulerPickResponse,
	bool,
	error,
) {
	if h == nil || h.runtime == nil {
		return pluginapi.SchedulerPickResponse{}, false, nil
	}
	return h.runtime.PickAuth(ctx, req)
}

// HasUsagePlugins reports whether the host has a configured usage consumer.
func (h *Host) HasUsagePlugins() bool { return h != nil && h.runtime.HasUsagePlugins() }

// HandleUsage waits for plugin acknowledgements without publishing the event to a usage store.
// Retry the same execution ID after an error. Successful consumers deduplicate retries within this
// process for 15 minutes; persistence and cross-process deduplication belong to the embedding application.
func (h *Host) HandleUsage(ctx context.Context, record pluginapi.UsageRecord) error {
	if h == nil || h.runtime == nil {
		return ErrUsageDeliveryUnavailable
	}
	return h.runtime.HandleUsage(ctx, record)
}
