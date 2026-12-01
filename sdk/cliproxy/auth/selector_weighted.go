package auth

import (
	"math"
	"sort"
)

type weightedCandidate struct {
	auth   *Auth
	weight int64
}

type weightedRound struct {
	selected   weightedCandidate
	candidates []weightedCandidate
	total      int64
	bound      bool
}

func weightedAuthGeneration(auth *Auth) uint64 {
	if auth.credentialGeneration != 0 {
		return auth.credentialGeneration
	}
	return auth.Generation
}

func (s *smoothWeightedState) invalidatePending() {
	s.revision++
	s.pending = nil
}

func (s *smoothWeightedState) reset() {
	*s = smoothWeightedState{revision: s.revision + 1}
}

// Routine result publications keep the same credential generation.
func (s *smoothWeightedState) prepareCandidates(candidates []weightedCandidate) []weightedCandidate {
	if s.generations == nil {
		s.generations = make(map[string]uint64, len(candidates))
	}
	if s.weights == nil {
		s.weights = make(map[string]int64, len(candidates))
	}
	if s.current == nil {
		s.current = make(map[string]int64, len(candidates))
	}
	weightsChanged := false
	eligible := candidates[:0]
	for _, candidate := range candidates {
		id := candidate.auth.ID
		if len(eligible) > 0 && eligible[len(eligible)-1].auth.ID == id {
			continue
		}
		generation := weightedAuthGeneration(candidate.auth)
		previous, known := s.generations[id]
		if known && previous > generation {
			continue
		}
		if !known || previous != generation {
			if known {
				delete(s.current, id)
				s.invalidatePending()
			}
			s.generations[id] = generation
		}
		if weight := s.weights[id]; weight != candidate.weight {
			weightsChanged = weightsChanged || weight != 0
			s.weights[id] = candidate.weight
		}
		eligible = append(eligible, candidate)
	}
	if weightsChanged {
		clear(s.current)
		s.invalidatePending()
	}
	s.peak = max(s.peak, len(eligible))
	if s.overCapacity() {
		active := make(map[string]int64, len(eligible))
		for _, candidate := range eligible {
			active[candidate.auth.ID] = candidate.weight
		}
		s.pruneStale(active)
	}
	return eligible
}

func (s *smoothWeightedState) choose(candidates []weightedCandidate, boundID string) weightedRound {
	start := sort.Search(len(candidates), func(i int) bool { return candidates[i].auth.ID > s.lastPicked })
	round := weightedRound{candidates: candidates, bound: boundID != ""}
	var best int64
	for offset := range candidates {
		candidate := candidates[(start+offset)%len(candidates)]
		id := candidate.auth.ID
		round.total = saturatingAddInt64(round.total, candidate.weight)
		if round.bound {
			if id == boundID {
				round.selected = candidate
			}
			continue
		}
		score := saturatingAddInt64(saturatingAddInt64(s.current[id], s.pending[id]), candidate.weight)
		if round.selected.auth == nil || score > best {
			round.selected, best = candidate, score
		}
	}
	return round
}

func (r weightedRound) delta(candidate weightedCandidate) int64 {
	if candidate.auth.ID == r.selected.auth.ID {
		return candidate.weight - r.total
	}
	return candidate.weight
}

func (r weightedRound) fits(current, pending map[string]int64) bool {
	if !r.bound {
		return true
	}
	const creditRounds = 32
	limit := int64(math.MaxInt64)
	if r.total <= math.MaxInt64/creditRounds {
		limit = r.total * creditRounds
	}
	for _, candidate := range r.candidates {
		id := candidate.auth.ID
		credit := saturatingAddInt64(saturatingAddInt64(current[id], pending[id]), r.delta(candidate))
		if credit > limit || credit < -limit {
			return false
		}
	}
	return true
}

func (s *smoothWeightedState) settle(round weightedRound, sequence uint64) {
	// Oversubscribed bindings still route; a saturated charge changes no balances.
	if round.fits(s.current, nil) {
		for _, candidate := range round.candidates {
			id := candidate.auth.ID
			s.current[id] = saturatingAddInt64(s.current[id], candidate.weight)
		}
		id := round.selected.auth.ID
		s.current[id] = saturatingAddInt64(s.current[id], -round.total)
	}
	if sequence > s.committed {
		s.lastPicked = round.selected.auth.ID
		s.committed = sequence
	}
}

func (s *smoothWeightedState) adjustPending(round weightedRound, release bool) {
	if s.pending == nil {
		s.pending = make(map[string]int64, len(round.candidates))
	}
	for _, candidate := range round.candidates {
		id := candidate.auth.ID
		delta := round.delta(candidate)
		if release {
			delta = -delta
		}
		if value := s.pending[id] + delta; value != 0 {
			s.pending[id] = value
		} else {
			delete(s.pending, id)
		}
	}
}
