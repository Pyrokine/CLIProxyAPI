package auth

import (
	"context"
	"maps"
	"sort"
	"strconv"
	"time"

	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
)

type weightedSelectionKey struct{}

type weightedSelection struct {
	settle           func(*Auth) bool
	executorRevision uint64
}

func withWeightedSelection(ctx context.Context) (context.Context, *weightedSelection) {
	if ctx == nil {
		ctx = context.Background()
	}
	selection := &weightedSelection{}
	return context.WithValue(ctx, weightedSelectionKey{}, selection), selection
}

func weightedSelectionFromContext(ctx context.Context) *weightedSelection {
	if ctx == nil {
		return nil
	}
	selection, _ := ctx.Value(weightedSelectionKey{}).(*weightedSelection)
	return selection
}

// finish counts an accepted choice once; nil discards an abandoned choice.
func (s *weightedSelection) finish(auth *Auth) bool {
	if s == nil || s.settle == nil {
		return auth != nil
	}
	return s.settle(auth)
}

func (m *modelScheduler) restoreReadyBucketCursorsLocked(priority int, cursor readyBucketCursorState) {
	cursor.all.weightedState = m.retainWeightedCredits(cursor.all.weightedState, priority, false)
	cursor.ws.weightedState = m.retainWeightedCredits(cursor.ws.weightedState, priority, true)
	if bucket := m.readyByPriority[priority]; bucket != nil {
		restoreReadyViewCursors(&bucket.all, cursor.all)
		restoreReadyViewCursors(&bucket.ws, cursor.ws)
		delete(m.cursorStatesByPriority, priority)
	} else {
		m.cursorStatesByPriority[priority] = cursor
	}
}

// Keep published members through cooldowns, not members removed from the shard.
func (m *modelScheduler) retainWeightedCredits(
	previous smoothWeightedState, priority int, websocket bool,
) smoothWeightedState {
	if len(previous.weights) == 0 && len(previous.current) == 0 {
		return smoothWeightedState{lastPicked: previous.lastPicked}
	}
	state := smoothWeightedState{
		lastPicked:  previous.lastPicked,
		current:     make(map[string]int64, len(previous.current)),
		weights:     make(map[string]int64, len(previous.weights)),
		generations: make(map[string]uint64, len(previous.weights)),
	}
	changedWeight := false
	for id, entry := range m.entries {
		if entry == nil || entry.meta == nil || entry.auth == nil || entry.meta.priority != priority ||
			websocket && !entry.meta.websocketEnabled || entry.state == scheduledStateDisabled {
			continue
		}
		if old, known := previous.weights[id]; known && old != entry.meta.weight {
			changedWeight = true
		}
		if entry.meta.weight <= 0 {
			continue
		}
		generation := weightedAuthGeneration(entry.auth)
		state.weights[id], state.generations[id] = entry.meta.weight, generation
		if old, known := previous.generations[id]; known && generation != old {
			continue
		}
		if credit, ok := previous.current[id]; ok {
			state.current[id] = credit
		}
	}
	if changedWeight {
		clear(state.current)
	}
	state.peak = len(state.weights)
	return state
}

func sameWeightedAuth(candidate, current *Auth) bool {
	return current != nil && !current.Disabled && current.Status != StatusDisabled && candidate.ID == current.ID &&
		weightedAuthGeneration(candidate) == weightedAuthGeneration(current) &&
		executorKeyFromAuth(candidate) == executorKeyFromAuth(current) &&
		authWeight(candidate) == authWeight(current) && authPriority(candidate) == authPriority(current) &&
		authWebsocketsEnabled(candidate) == authWebsocketsEnabled(current) && candidate.RelayOwner == current.RelayOwner
}

func (s *authScheduler) updateMixedWeightedMemberLocked(next *scheduledAuthMeta) {
	if len(s.mixedWeightedStates) == 0 {
		return
	}
	_, previous := s.scheduledAuthMetaLocked(next.auth.ID)
	if previous == nil {
		return
	}
	weightChanged := previous.weight != next.weight
	if weightChanged || !sameWeightedAuth(previous.auth, next.auth) ||
		(previous.auth.Status == StatusDisabled) != (next.auth.Status == StatusDisabled) ||
		previous.registryEpoch != next.registryEpoch && !maps.Equal(
			previous.supportedModelSet, next.supportedModelSet,
		) {
		s.forgetMixedWeightedMemberLocked(next.auth.ID, weightChanged)
	}
}

func (s *authScheduler) forgetMixedWeightedMemberLocked(id string, weightChanged bool) {
	for _, state := range s.mixedWeightedStates {
		if _, present := state.weights[id]; !present {
			continue
		}
		if weightChanged {
			clear(state.current)
		} else {
			delete(state.current, id)
		}
		delete(state.weights, id)
		delete(state.generations, id)
		state.invalidatePending()
	}
}

// pickWeightedLocked accounts against eligible peers at the selected priority even for a pin.
func (s *authScheduler) pickWeightedLocked(
	ctx context.Context, providers []string, model string, priority int,
	predicate func(*scheduledAuth) bool, bound *Auth, confirmed bool,
) (*Auth, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var state *smoothWeightedState
	var singleBucket *readyBucket
	var candidates []weightedCandidate
	websocketRequest := cliproxyexecutor.DownstreamWebsocket(ctx)
	transport := ""
	now := time.Now()
	for _, provider := range providers {
		providerState := s.providers[provider]
		if providerState == nil {
			continue
		}
		modelKey := routingModelKey(provider, model)
		shard := providerState.modelShards[modelKey]
		if bound != nil {
			shard = providerState.ensureModelLocked(modelKey, now)
		}
		if shard == nil {
			continue
		}
		bucket := shard.readyByPriority[priority]
		if bucket == nil {
			continue
		}
		view := &bucket.all
		httpOnly := false
		if websocketRequest && providerPrefersWebsocketTransport(provider) {
			if transport == "" {
				transport = "ws"
			}
			if bucket.ws.pickFirst(predicate) != nil {
				if bound != nil && executorKeyFromAuth(bound) == provider && !authWebsocketsEnabled(bound) {
					httpOnly = true
					transport = "ws-http"
				} else {
					view = &bucket.ws
				}
			}
		}
		if len(providers) == 1 {
			state, singleBucket = &view.weightedState, bucket
			candidates = make([]weightedCandidate, 0, len(view.flat))
		}
		for _, entry := range view.flat {
			if entry.meta.weight > 0 && (!httpOnly || !entry.meta.websocketEnabled) && predicate(entry) {
				candidates = append(candidates, weightedCandidate{auth: entry.auth, weight: entry.meta.weight})
			}
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	key := ""
	if state == nil {
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].auth.ID < candidates[j].auth.ID })
		legacyKey := mixedSchedulerCursorKey(providers, model)
		key = legacyKey + "\x00" + strconv.Itoa(priority) + ":" + transport
		state = s.mixedWeightedStates[key]
		if state == nil && transport == "" {
			// Older checkpoints recorded one unscoped mixed cursor.
			if legacy := s.mixedWeightedStates[legacyKey]; legacy != nil {
				delete(s.mixedWeightedStates, legacyKey)
				for id := range legacy.weights {
					_, meta := s.scheduledAuthMetaLocked(id)
					if meta == nil || meta.priority != priority {
						delete(legacy.weights, id)
						delete(legacy.current, id)
					}
				}
				state = legacy
				s.mixedWeightedStates[key] = state
			}
		}
		if state == nil {
			const maxMixedWeightedPools = 4096
			if len(s.mixedWeightedStates) >= maxMixedWeightedPools {
				for evicted := range s.mixedWeightedStates {
					delete(s.mixedWeightedStates, evicted)
					break
				}
			}
			state = &smoothWeightedState{}
			s.mixedWeightedStates[key] = state
		}
	}
	boundID := ""
	if bound != nil {
		boundID = bound.ID
	}
	round := state.choose(state.prepareCandidates(candidates), boundID)
	picked := round.selected.auth
	if picked == nil || confirmed && !sameWeightedAuth(picked, bound) {
		return nil, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	state.sequence++
	sequence := state.sequence
	request := weightedSelectionFromContext(ctx)
	if request == nil {
		state.settle(round, sequence)
		s.markCheckpointDirtyLocked()
		return picked, nil
	}

	revision := state.revision
	pending := round.fits(state.current, state.pending)
	if pending {
		state.adjustPending(round, false)
	}
	provider := executorKeyFromAuth(picked)
	modelKey := routingModelKey(provider, model)
	finished, accepted := false, false
	request.settle = func(current *Auth) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		if finished {
			return accepted && sameWeightedAuth(picked, current)
		}
		finished = true
		if state.revision != revision {
			return false
		}
		if pending {
			state.adjustPending(round, true)
		}
		if ctx.Err() != nil || !sameWeightedAuth(picked, current) {
			return false
		}
		if key != "" && s.mixedWeightedStates[key] != state {
			return false
		}
		providerState := s.providers[provider]
		if providerState == nil {
			return false
		}
		shard := providerState.modelShards[modelKey]
		if shard == nil || singleBucket != nil && shard.readyByPriority[priority] != singleBucket {
			return false
		}
		entry := shard.entries[picked.ID]
		if entry == nil || entry.state != scheduledStateReady || !sameWeightedAuth(picked, entry.auth) {
			return false
		}
		state.settle(round, sequence)
		s.markCheckpointDirtyLocked()
		accepted = true
		return true
	}
	return picked, nil
}

func (s *authScheduler) recordWeightedAffinity(
	ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options,
	tried map[string]struct{}, predicate func(*Auth) bool, selected *Auth,
) {
	if s == nil || selected == nil || (ctx != nil && ctx.Err() != nil) {
		return
	}
	if pinned := pinnedAuthIDFromMetadata(opts.Metadata); pinned != "" && pinned != selected.ID {
		return
	}
	identity := coreusage.APIKeyIdentityFromContext(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.strategy != schedulerStrategyWeightedRoundRobin {
		return
	}
	_, _ = s.pickWeightedLocked(
		ctx, normalizeProviderKeys(providers), model, authPriority(selected),
		func(entry *scheduledAuth) bool {
			_, used := tried[entry.auth.ID]
			return !used && entry.auth.allowsRelayOwner(identity) && (predicate == nil || predicate(entry.auth))
		}, selected, true,
	)
}
