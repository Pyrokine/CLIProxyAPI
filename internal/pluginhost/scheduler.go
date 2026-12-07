package pluginhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

// Plugin schedulers registered against the expanded contract may compose their filters.
const schedulerChainSchemaVersion uint32 = 7

func (h *Host) PickAuth(ctx context.Context, req pluginapi.SchedulerPickRequest) (
	pluginapi.SchedulerPickResponse,
	bool,
	error,
) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return pluginapi.SchedulerPickResponse{}, true, err
		}
	}
	snapshot := h.Snapshot()
	remaining := slices.Clone(req.Candidates)
	excluded := make(map[string]bool)
	var exclusions []string
	for _, record := range h.schedulerRecords(snapshot) {
		caps := record.plugin.Capabilities
		if caps.Scheduler == nil || h.isPluginFused(record.id) {
			continue
		}
		offered := remaining
		if len(offered) > 0 && !schedulerWantsAcrossPriorities(caps) {
			priority := offered[0].Priority
			for _, candidate := range offered[1:] {
				priority = max(priority, candidate.Priority)
			}
			offered = slices.DeleteFunc(
				slices.Clone(offered), func(candidate pluginapi.SchedulerAuthCandidate) bool {
					return candidate.Priority != priority
				},
			)
		}
		attempt := cloneSchedulerRequest(req, offered)
		resp, called, err := h.callScheduler(ctx, record, snapshot, attempt)
		if err != nil {
			return resp, true, err
		}
		if !called {
			continue
		}
		if !resp.Handled || !resp.Reject {
			resp.RejectHTTPStatus = 0
			resp.RejectRetryAfterSeconds = 0
			resp.RejectBody = nil
		}
		if resp.Handled {
			var valid bool
			var reason string
			resp, valid, reason = normalizeSchedulerResponse(resp, pluginapi.SchedulerPickRequest{Candidates: offered})
			if !valid {
				log.WithField("plugin_id", record.id).Warnf(
					"pluginhost: scheduler returned invalid response: %s", reason,
				)
				continue
			}
			if resp.Reject || resp.AuthID != "" {
				resp.ExcludeCandidates = nil
				return resp, true, nil
			}
		}
		if h.Snapshot() != snapshot {
			resp.ExcludeCandidates = nil
			return resp, resp.Handled, nil
		}
		for _, id := range resp.ExcludeCandidates {
			id = strings.TrimSpace(id)
			if id != "" && !excluded[id] && schedulerCandidateExists(offered, id) {
				excluded[id] = true
				exclusions = append(exclusions, id)
			}
		}
		if resp.Handled {
			resp.ExcludeCandidates = exclusions
			return resp, true, nil
		}
		if len(exclusions) > 0 {
			remaining = slices.DeleteFunc(
				remaining, func(candidate pluginapi.SchedulerAuthCandidate) bool {
					return excluded[strings.TrimSpace(candidate.ID)]
				},
			)
			if len(remaining) == 0 {
				break
			}
		}
	}
	if h.Snapshot() != snapshot {
		return pluginapi.SchedulerPickResponse{}, false, nil
	}
	return pluginapi.SchedulerPickResponse{ExcludeCandidates: exclusions}, false, nil
}

func cloneSchedulerRequest(
	req pluginapi.SchedulerPickRequest,
	candidates []pluginapi.SchedulerAuthCandidate,
) pluginapi.SchedulerPickRequest {
	req.Providers = slices.Clone(req.Providers)
	req.Options.Headers = cloneHeader(req.Options.Headers)
	req.Options.Metadata = cloneInterceptorMetadata(req.Options.Metadata)
	req.Candidates = slices.Clone(candidates)
	for i := range req.Candidates {
		req.Candidates[i].Attributes = cloneStringMap(req.Candidates[i].Attributes)
		req.Candidates[i].Metadata = cloneInterceptorMetadata(req.Candidates[i].Metadata)
	}
	return req
}

func (h *Host) HasScheduler() bool {
	record, _ := h.schedulerRecord()
	return record != nil
}

func (h *Host) SchedulerWantsAcrossPriorities() bool {
	for _, record := range h.schedulerRecords(h.Snapshot()) {
		if schedulerWantsAcrossPriorities(record.plugin.Capabilities) {
			return true
		}
	}
	return false
}

// SchedulerWantsAllPriorityCandidates includes lower tiers for chained picks.
func (h *Host) SchedulerWantsAllPriorityCandidates() bool {
	records := h.schedulerRecords(h.Snapshot())
	return len(records) > 1 || (len(records) == 1 && schedulerWantsAcrossPriorities(records[0].plugin.Capabilities))
}

func (h *Host) schedulerRecords(snapshot *Snapshot) []capabilityRecord {
	var active []capabilityRecord
	negotiated := false
	for _, record := range h.activeRecordsFromSnapshot(snapshot) {
		if h.isPluginFused(record.id) || record.plugin.Capabilities.Scheduler == nil {
			continue
		}
		active = append(active, record)
		negotiated = negotiated || record.plugin.SchemaVersion >= schedulerChainSchemaVersion
	}
	if !negotiated && len(active) > 1 {
		return active[:1]
	}
	return active
}

func (h *Host) schedulerRecord() (*capabilityRecord, *Snapshot) {
	if h == nil {
		return nil, nil
	}
	snapshot := h.Snapshot()
	for _, record := range h.activeRecordsFromSnapshot(snapshot) {
		if h.isPluginFused(record.id) || record.plugin.Capabilities.Scheduler == nil {
			continue
		}
		copyRecord := record
		return &copyRecord, snapshot
	}
	return nil, snapshot
}

func (h *Host) callScheduler(
	ctx context.Context,
	record capabilityRecord,
	snapshot *Snapshot,
	req pluginapi.SchedulerPickRequest,
) (resp pluginapi.SchedulerPickResponse, handled bool, err error) {
	scheduler := record.plugin.Capabilities.Scheduler
	if h == nil || scheduler == nil || h.isPluginFused(record.id) || h.Snapshot() != snapshot ||
		!h.recordCurrent(record) {
		return pluginapi.SchedulerPickResponse{}, false, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "Scheduler.Pick", recovered)
			resp = pluginapi.SchedulerPickResponse{}
			handled = false
			err = nil
		}
	}()

	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return pluginapi.SchedulerPickResponse{}, true, err
		}
	}
	req.Plugin = clonePluginMetadata(record.meta)
	resp, errPick := scheduler.Pick(ctx, req)
	if ctx != nil && ctx.Err() != nil {
		return pluginapi.SchedulerPickResponse{}, true, ctx.Err()
	}
	if errPick != nil {
		if !errors.Is(errPick, context.Canceled) && !errors.Is(errPick, context.DeadlineExceeded) {
			log.WithField("plugin_id", record.id).WithError(errPick).Warn("pluginhost: scheduler rejected auth pick")
		}
		return pluginapi.SchedulerPickResponse{}, true, errPick
	}
	return resp, true, nil
}

func normalizeSchedulerResponse(
	resp pluginapi.SchedulerPickResponse,
	req pluginapi.SchedulerPickRequest,
) (pluginapi.SchedulerPickResponse, bool, string) {
	resp.AuthID = strings.TrimSpace(resp.AuthID)
	resp.DelegateBuiltin = strings.TrimSpace(resp.DelegateBuiltin)
	resp.RejectCode = strings.TrimSpace(resp.RejectCode)
	resp.RejectReason = strings.TrimSpace(resp.RejectReason)
	if resp.Handled && resp.Reject {
		if resp.RejectHTTPStatus < 400 || resp.RejectHTTPStatus > 599 {
			resp.RejectHTTPStatus = 0
		}
		if resp.RejectRetryAfterSeconds < 0 {
			resp.RejectRetryAfterSeconds = 0
		}
		body := bytes.TrimSpace(resp.RejectBody)
		if len(body) == 0 || body[0] != '{' || !json.Valid(body) {
			resp.RejectBody = nil
		} else {
			resp.RejectBody = bytes.Clone(body)
		}
		if resp.RejectCode == "" {
			resp.RejectCode = "auth_unavailable"
		}
		if resp.RejectReason == "" {
			resp.RejectReason = "scheduler rejected candidate selection"
		}
		return resp, true, ""
	}

	resp.RejectHTTPStatus = 0
	resp.RejectRetryAfterSeconds = 0
	resp.RejectBody = nil
	hasAuthID := resp.AuthID != ""
	hasDelegate := resp.DelegateBuiltin != ""
	if !hasAuthID && !hasDelegate {
		return pluginapi.SchedulerPickResponse{}, false, "missing auth id or delegate"
	}
	if hasAuthID {
		if !schedulerCandidateExists(req.Candidates, resp.AuthID) {
			return pluginapi.SchedulerPickResponse{}, false, "unknown auth id"
		}
		return resp, true, ""
	}
	if !validSchedulerBuiltin(resp.DelegateBuiltin) {
		return pluginapi.SchedulerPickResponse{}, false, "unknown delegate"
	}
	return resp, true, ""
}

func schedulerCandidateExists(candidates []pluginapi.SchedulerAuthCandidate, authID string) bool {
	for _, candidate := range candidates {
		if strings.TrimSpace(candidate.ID) == authID {
			return true
		}
	}
	return false
}

func validSchedulerBuiltin(delegate string) bool {
	switch delegate {
	case pluginapi.SchedulerBuiltinRoundRobin, pluginapi.SchedulerBuiltinFillFirst:
		return true
	default:
		return false
	}
}
