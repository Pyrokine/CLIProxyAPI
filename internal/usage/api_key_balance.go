package usage

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
)

// APIKeyBalance keeps int64 policy amounts exact for management clients.
type APIKeyBalance struct {
	Limit        int64 `json:"limit,string"`
	Used         int64 `json:"used,string"`
	Reserved     int64 `json:"reserved,string"`
	MissingPrice int64 `json:"missing_price,string"`
	Uncertain    int64 `json:"uncertain,string"`
	Available    int64 `json:"available,string"`
}

type APIKeyWindowBalance struct {
	Window    string         `json:"window"`
	StartsAt  time.Time      `json:"starts_at"`
	EndsAt    time.Time      `json:"ends_at"`
	Requests  *APIKeyBalance `json:"requests,omitempty"`
	Tokens    *APIKeyBalance `json:"tokens,omitempty"`
	CostMicro *APIKeyBalance `json:"cost_micro,omitempty"`
	Exhausted bool           `json:"exhausted"`
}

// APIKeyBalances reads the reservation clock without advancing it or expiring leases.
func (p *Persister) APIKeyBalances(
	ctx context.Context, identity, profile string, limits []coreusage.APIKeyPolicyLimit, now time.Time,
) ([]APIKeyWindowBalance, error) {
	store := p.apiKeyReservationStore()
	if store == nil || store.db == nil || !validAPIKeyIdentity(identity) {
		return nil, errors.New("usage: API key balance unavailable")
	}
	nowNs, err := unixNanoUTC(now)
	if err != nil {
		return nil, err
	}
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var clock string
	err = tx.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", apiKeyReservationClockKey).Scan(&clock)
	if err == nil {
		persisted, errClock := strconv.ParseInt(strings.TrimSpace(clock), 10, 64)
		if errClock != nil {
			return nil, errClock
		}
		nowNs = max(nowNs, persisted)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	windows := make([]APIKeyWindowBalance, 0, len(limits))
	for _, limit := range limits {
		window, errWindow := readAPIKeyBalance(ctx, tx, identity, profile, limit, nowNs)
		if errWindow != nil {
			return nil, errWindow
		}
		windows = append(windows, window)
	}
	return windows, tx.Commit()
}

func readAPIKeyBalance(
	ctx context.Context, tx *sql.Tx, identity, profile string, limit coreusage.APIKeyPolicyLimit, nowNs int64,
) (APIKeyWindowBalance, error) {
	var window APIKeyWindowBalance
	windowNs := int64(limit.Window)
	start, end, err := apiKeyWindowBounds(nowNs, windowNs)
	if err != nil {
		return window, err
	}
	total, err := apiKeyWindowUsage(ctx, tx, identity, profile, windowNs, start)
	if err != nil {
		return window, err
	}
	// Settlement can retain more than the known cost. Only the unpriced difference is a price hold.
	var known, pending coreusage.APIKeyPolicyLimit
	var missing int64
	err = tx.QueryRowContext(
		ctx, `WITH balances AS (
		SELECT w.*, r.state = 'open' AND r.expires_at_ns > ? AS pending,
		       COALESCE(SUM(e.total_tokens), 0) AS tokens, COALESCE(SUM(e.cost_micro), 0) AS cost,
		       MAX(e.cost_status != 'complete') AS incomplete,
		       CASE WHEN r.state = 'committed' OR COUNT(e.reservation_id) > 0
		            THEN w.actual_requests ELSE 0 END AS processed
		  FROM api_key_reservation_window w
		  JOIN api_key_reservation r ON r.id = w.reservation_id
		  LEFT JOIN api_key_reservation_event e ON e.reservation_id = r.id
		 WHERE r.key_identity = ? AND r.policy_profile = ? AND r.state != 'released'
		   AND w.window_ns = ? AND w.window_start_ns = ?
		 GROUP BY w.reservation_id
	)
	SELECT COALESCE(SUM(processed), 0), COALESCE(SUM(tokens), 0), COALESCE(SUM(cost), 0),
	       COALESCE(SUM(CASE WHEN pending THEN reserved_requests END), 0),
	       COALESCE(SUM(CASE WHEN pending THEN reserved_tokens END), 0),
	       COALESCE(SUM(CASE WHEN pending THEN reserved_cost_micro END), 0),
	       COALESCE(SUM(CASE WHEN incomplete THEN MAX(0, actual_cost_micro - cost) END), 0)
	  FROM balances`, nowNs, identity, profile, windowNs, start,
	).Scan(
		&known.Requests, &known.Tokens, &known.CostMicro,
		&pending.Requests, &pending.Tokens, &pending.CostMicro, &missing,
	)
	if err != nil {
		return window, err
	}
	balance := func(maximum, occupied, used, reserved, hold int64) *APIKeyBalance {
		if maximum == 0 {
			return nil
		}
		window.Exhausted = window.Exhausted || occupied >= maximum
		return &APIKeyBalance{
			Limit: maximum, Used: used, Reserved: reserved, MissingPrice: hold,
			Uncertain: occupied - used - reserved - hold, Available: max(0, maximum-occupied),
		}
	}
	window.Window = limit.Window.String()
	window.StartsAt, window.EndsAt = time.Unix(0, start).UTC(), time.Unix(0, end).UTC()
	window.Requests = balance(limit.Requests, total.Requests, known.Requests, pending.Requests, 0)
	window.Tokens = balance(limit.Tokens, total.Tokens, known.Tokens, pending.Tokens, 0)
	window.CostMicro = balance(limit.CostMicro, total.CostMicro, known.CostMicro, pending.CostMicro, missing)
	return window, nil
}
