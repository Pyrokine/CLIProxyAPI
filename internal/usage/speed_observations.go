package usage

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"
)

// SpeedObservation counts completed generations with evidence of the outgoing speed.
type SpeedObservation struct {
	Provider      string  `json:"provider"`
	Speed         string  `json:"speed"`
	Sent          int64   `json:"sent"`
	Confirmed     int64   `json:"confirmed"`
	Different     int64   `json:"different"`
	Missing       int64   `json:"missing"`
	Unrecognized  int64   `json:"unrecognized"`
	Reference     int64   `json:"reference"`
	MinMultiplier float64 `json:"min_multiplier,omitempty"`
	MaxMultiplier float64 `json:"max_multiplier,omitempty"`
}

// SpeedObservations reads the original response, not a speed inferred from pricing or client preferences.
func (p *Persister) SpeedObservations(
	parent context.Context, model string, from, to time.Time,
) (out []SpeedObservation, err error) {
	if p == nil {
		return nil, errors.New("usage: speed observations require persistence")
	}
	p.mu.RLock()
	s := p.store
	p.mu.RUnlock()
	if s == nil || s.db == nil {
		return nil, errors.New("usage: store not initialized")
	}
	start, err := unixNanoUTC(from)
	if err != nil {
		return nil, err
	}
	end, err := unixNanoUTC(to)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	// 旧 Claude 记录只保存客户端偏好，不能由此推断出站档位
	const query = `WITH samples AS (
		SELECT COALESCE(d.name, '') AS provider,
			json_extract(e.metadata,'$.diagnosis.attempts[#-1].sent_speed') AS sent_speed,
			json_extract(e.metadata,'$.sent_service_tier') AS sent_tier,
			json_extract(e.metadata,'$.response_speed') AS response_speed,
			json_extract(e.metadata,'$.response_service_tier') AS response_tier,
			COALESCE(json_extract(e.metadata,'$.pricing_receipt_v2'), e.pricing_receipt) AS receipt
		FROM events e LEFT JOIN dim_provider d ON d.id=e.provider_id
		WHERE e.model_id=(SELECT id FROM dim_model WHERE name=?) AND e.ts_ns>=? AND e.ts_ns<? AND e.failed=0
			AND CASE WHEN json_valid(e.metadata) THEN json_extract(e.metadata,'$.completed')=1
				AND COALESCE(json_extract(e.metadata,'$.generate'),1)=1 ELSE 0 END
	), tiers AS (
		SELECT provider, lower(trim(COALESCE(NULLIF(sent_speed,''), sent_tier), ?)) AS sent,
			CASE WHEN COALESCE(sent_speed,'') <> '' THEN response_speed ELSE response_tier END AS reported,
			CASE WHEN json_valid(receipt) THEN json_extract(receipt,'$.reference_speed') END AS reference,
			CASE WHEN json_valid(receipt) THEN json_extract(receipt,'$.speed_multiplier') END AS multiplier
		FROM samples
	) SELECT provider, CASE sent WHEN 'priority' THEN 'fast' ELSE sent END AS speed,
		COALESCE(reported, ''), COALESCE(reference,''),
		CASE WHEN typeof(multiplier) IN ('integer','real') THEN multiplier ELSE 0 END, COUNT(*) FROM tiers
		WHERE sent IN ('priority','fast','ultrafast') GROUP BY 1,2,3,4,5 ORDER BY 1,2`
	rows, err := s.db.QueryContext(ctx, query, model, start, end, sqliteSpeedWhitespace)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	out = []SpeedObservation{}
	for rows.Next() {
		var provider, speed, reported, reference string
		var n int64
		var multiplier float64
		if err := rows.Scan(&provider, &speed, &reported, &reference, &multiplier, &n); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].Provider != provider || out[len(out)-1].Speed != speed {
			out = append(out, SpeedObservation{Provider: provider, Speed: speed})
		}
		group := &out[len(out)-1]
		group.Sent += n
		if reference == speed {
			group.Reference += n
			if multiplier > 0 && !math.IsInf(multiplier, 0) {
				if group.MinMultiplier == 0 || multiplier < group.MinMultiplier {
					group.MinMultiplier = multiplier
				}
				group.MaxMultiplier = max(group.MaxMultiplier, multiplier)
			}
		}
		observed, err := parseRequestSpeedFilter(normalizeServiceTierSpeed(reported))
		switch {
		case strings.TrimSpace(reported) == "":
			group.Missing += n
		case err != nil || observed == "unknown":
			group.Unrecognized += n
		case observed == speed:
			group.Confirmed += n
		default:
			group.Different += n
		}
	}
	return out, rows.Err()
}
