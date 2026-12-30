package usage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

var ErrSummaryPrecisionUnavailable = errors.New("usage: detailed historical summary precision is unavailable")

var summaryMetricColumns = strings.Fields(
	"requests success failure input_tokens output_tokens reasoning_tokens " +
		"cached_tokens cache_read_tokens cache_write_tokens total_tokens cost_micro " +
		"complete_requests partial_requests unpriced_requests complete_tokens partial_tokens unpriced_tokens " +
		"latency_ms_total latency_samples cache_hit_input_tokens cache_hit_read_tokens",
)

const summaryGrainsSQL = "(SELECT 1 AS grain_ns UNION ALL SELECT 600000000000 UNION ALL SELECT 3600000000000)"
const summaryGrainsMigrationKey = "summary_grains_v1"

func cacheHitSampleSQL(prefix string) string {
	return prefix + "input_tokens>0 AND " + prefix + "cache_read_tokens<=" + prefix + "input_tokens" +
		" AND CASE WHEN json_valid(" + prefix + "metadata) THEN json_type(" + prefix +
		"metadata,'$.cache_read_reported')='true' ELSE 0 END"
}

func addCacheHitBucketColumns(ctx context.Context, tx *sql.Tx, table string) error {
	for _, column := range []string{"cache_hit_input_tokens", "cache_hit_read_tokens"} {
		exists, err := columnExists(ctx, tx, table, column)
		if err != nil {
			return err
		}
		if !exists {
			statement := fmt.Sprintf(
				"ALTER TABLE %[1]s ADD COLUMN %[2]s INTEGER NOT NULL DEFAULT 0 "+
					"CHECK(typeof(%[2]s)='integer' AND %[2]s>=0)", table, column,
			)
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("add %s.%s: %w", table, column, err)
			}
		}
	}
	return nil
}

func backfillCacheHitBucket(ctx context.Context, tx *sql.Tx, table string, grain int64) error {
	source := "events e"
	dimensions := "e.model_id,e.credential_id,e.api_key_id,e.provider_id"
	match := "bucket.model_id=s.model_id AND bucket.credential_id IS s.credential_id AND " +
		"bucket.api_key_id IS s.api_key_id AND bucket.provider_id IS s.provider_id"
	grainSQL := strconv.FormatInt(grain, 10)
	if grain == 0 {
		source += " CROSS JOIN " + summaryGrainsSQL + " g"
		dimensions += ",g.grain_ns,e.auth_index_id"
		match += " AND bucket.grain_ns=s.grain_ns AND bucket.auth_index_id IS s.auth_index_id"
		grainSQL = "g.grain_ns"
	}
	statement := fmt.Sprintf(
		`
		WITH samples AS (
			SELECT %s AS bucket_ts_ns, %s, SUM(e.input_tokens) AS input, SUM(e.cache_read_tokens) AS hit
			FROM %s WHERE %s GROUP BY bucket_ts_ns,%s
		)
		UPDATE %s AS bucket SET cache_hit_input_tokens=s.input,cache_hit_read_tokens=s.hit
		FROM samples s WHERE bucket.bucket_ts_ns=s.bucket_ts_ns AND %s`,
		summaryGrainFloor("e.ts_ns", grainSQL), dimensions, source, cacheHitSampleSQL("e."), dimensions, table, match,
	)
	if _, err := tx.ExecContext(ctx, statement); err != nil {
		return fmt.Errorf("backfill %s cache-hit samples: %w", table, err)
	}
	return nil
}

func ensureSummaryCacheHit(ctx context.Context, db *sql.DB) error {
	const versionKey = "summary_cache_hit_v1"
	var current bool
	// Older binaries replace these triggers at startup without maintaining the paired counts.
	if err := db.QueryRowContext(
		ctx, `SELECT
		EXISTS(SELECT 1 FROM meta WHERE key=? AND value='complete') AND
		NOT EXISTS(SELECT 1 FROM sqlite_master WHERE type='trigger' AND name='summary_bucket_event_insert'
		           AND instr(sql, 'cache_hit_input_tokens')=0)`, versionKey,
	).Scan(&current); err != nil {
		return err
	}
	if current {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Projections are rebuilt from the updated source buckets during initialization.
	for _, table := range []string{"hour_bucket", "day_bucket"} {
		for _, operation := range []string{"insert", "delete", "update"} {
			if _, err := tx.ExecContext(
				ctx, "DROP TRIGGER IF EXISTS summary_projection_"+table+"_"+operation,
			); err != nil {
				return err
			}
		}
	}
	for _, bucket := range []struct {
		table string
		grain int64
	}{
		{"hour_bucket", nsPerHour}, {"day_bucket", nsPerDay}, {"summary_bucket", 0}, {"summary_projection", 0},
	} {
		var exists bool
		if err := tx.QueryRowContext(
			ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)",
			bucket.table,
		).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			continue
		}
		if err := addCacheHitBucketColumns(ctx, tx, bucket.table); err != nil {
			return err
		}
		if bucket.table != "summary_projection" {
			if _, err := tx.ExecContext(
				ctx, "UPDATE "+bucket.table+" SET cache_hit_input_tokens=0,cache_hit_read_tokens=0 "+
					"WHERE cache_hit_input_tokens<>0 OR cache_hit_read_tokens<>0",
			); err != nil {
				return err
			}
			if err := backfillCacheHitBucket(ctx, tx, bucket.table, bucket.grain); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(
		ctx, "UPDATE meta SET value='pending' WHERE key=?", summaryProjectionMigrationKey,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx, "INSERT OR REPLACE INTO meta(key,value) VALUES(?,'complete')", versionKey,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func summaryGrainFloor(column, grain string) string {
	return "(CASE WHEN " +
		column +
		" < 0 THEN ((" +
		column +
		" + 1) / " +
		grain +
		" - 1) * " +
		grain +
		" ELSE " +
		column +
		" / " +
		grain +
		" * " +
		grain +
		" END)"
}
func summaryEventMetrics(prefix string) []string {
	values := []string{"1", "1-" + prefix + "failed", prefix + "failed"}
	for _, name := range []string{
		"input_tokens", "output_tokens", "reasoning_tokens", "cached_tokens", "cache_read_tokens", "cache_write_tokens",
		"total_tokens", "cost_micro",
	} {
		values = append(values, prefix+name)
	}
	for _, kind := range []string{"complete", "partial", "unpriced"} {
		values = append(values, "CASE WHEN "+prefix+"cost_status='"+kind+"' THEN 1 ELSE 0 END")
	}
	for _, kind := range []string{"complete", "partial", "unpriced"} {
		values = append(
			values,
			"CASE WHEN "+prefix+"cost_status='"+kind+"' THEN "+prefix+"total_tokens ELSE 0 END",
		)
	}
	valid := "json_valid(" +
		prefix +
		"metadata) AND json_type(" +
		prefix +
		"metadata,'$.latency_ms')='integer' AND json_extract(" +
		prefix +
		"metadata,'$.latency_ms')>=0"
	cacheHitSample := cacheHitSampleSQL(prefix)
	return append(
		values, "CASE WHEN "+valid+" THEN json_extract("+prefix+"metadata,'$.latency_ms') ELSE 0 END",
		"CASE WHEN "+valid+" THEN 1 ELSE 0 END",
		"CASE WHEN "+cacheHitSample+" THEN "+prefix+"input_tokens ELSE 0 END",
		"CASE WHEN "+cacheHitSample+" THEN "+prefix+"cache_read_tokens ELSE 0 END",
	)
}
func summaryInsertSQL(prefix, from string) string {
	dimensions := []string{
		prefix + "model_id", prefix + "credential_id", prefix + "api_key_id", prefix + "provider_id",
		prefix + "auth_index_id",
	}
	bucket := summaryGrainFloor(prefix+"ts_ns", "g.grain_ns")
	values := append([]string{"g.grain_ns", bucket}, dimensions...)
	values = append(values, summaryEventMetrics(prefix)...)
	query := "INSERT INTO summary_bucket(grain_ns,bucket_ts_ns,model_id," +
		"credential_id,api_key_id,provider_id,auth_index_id," +
		strings.Join(
			summaryMetricColumns,
			",",
		) + ") SELECT " + strings.Join(
		values,
		",",
	) + " FROM " + from + " WHERE 1"
	updates := make([]string, 0, len(summaryMetricColumns))
	for _, name := range summaryMetricColumns {
		updates = append(updates, name+"=summary_bucket."+name+"+excluded."+name)
	}
	return query + (" ON CONFLICT(grain_ns,bucket_ts_ns,model_id,ifnull(credential_id,0),ifnull(api_key_id,0)," +
		"ifnull(provider_id,0),ifnull(auth_index_id,0)) DO UPDATE SET ") + strings.Join(
		updates, ",",
	) + ";"
}
func summaryDeleteSQL() string {
	values := summaryEventMetrics("OLD.")
	updates := make([]string, 0, len(summaryMetricColumns))
	for i, name := range summaryMetricColumns {
		updates = append(updates, name+"="+name+"-("+values[i]+")")
	}
	var body strings.Builder
	for _, grainNS := range []int64{1, nsPerTenMinute, nsPerHour} {
		grain := strconv.FormatInt(grainNS, 10)
		var where strings.Builder
		where.WriteString(
			"grain_ns=" + grain + " AND bucket_ts_ns=" + summaryGrainFloor("OLD.ts_ns", grain) +
				" AND model_id=OLD.model_id",
		)
		for _, name := range []string{"credential_id", "api_key_id", "provider_id", "auth_index_id"} {
			// Match the expression index while retaining the original NULL-versus-zero comparison.
			where.WriteString(" AND ifnull(" + name + ",0)=ifnull(OLD." + name + ",0) AND " + name + " IS OLD." + name)
		}
		body.WriteString(
			"UPDATE summary_bucket SET " + strings.Join(updates, ",") + " WHERE " + where.String() +
				"; DELETE FROM summary_bucket WHERE requests=0 AND " + where.String() + ";",
		)
	}
	return body.String()
}
func ensureSummaryGrains(ctx context.Context, db *sql.DB) error {
	status, err := summaryMigrationStatus(ctx, db, summaryGrainsMigrationKey)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	columns := []string{
		"grain_ns INTEGER NOT NULL", "bucket_ts_ns INTEGER NOT NULL CHECK(typeof(bucket_ts_ns)='integer')",
		"model_id INTEGER NOT NULL REFERENCES dim_model(id)", "credential_id INTEGER REFERENCES dim_credential(id)",
		"api_key_id INTEGER REFERENCES dim_api_key(id)", "provider_id INTEGER REFERENCES dim_provider(id)",
		"auth_index_id INTEGER REFERENCES dim_auth_index(id)",
	}
	for _, name := range summaryMetricColumns {
		columns = append(
			columns,
			name+" INTEGER NOT NULL DEFAULT 0 CHECK(typeof("+name+")='integer' AND "+name+">=0)",
		)
	}
	if _, err := tx.ExecContext(
		ctx, "CREATE TABLE IF NOT EXISTS summary_bucket(id INTEGER PRIMARY KEY,"+strings.Join(columns, ",")+")",
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		"CREATE UNIQUE INDEX IF NOT EXISTS uq_summary_bucket_key ON summary_buc"+
			"ket(grain_ns,bucket_ts_ns,model_id,ifnull(credential_id,0),ifnull(api_"+
			"key_id,0),ifnull(provider_id,0),ifnull(auth_index_id,0))",
	); err != nil {
		return err
	}
	for _, dimension := range []string{"", "model_id,", "credential_id,", "api_key_id,", "auth_index_id,"} {
		name := strings.TrimSuffix(dimension, ",")
		if name == "" {
			name = "time"
		}
		if _, err := tx.ExecContext(
			ctx,
			"CREATE INDEX IF NOT EXISTS idx_summary_bucket_"+
				name+
				" ON summary_bucket(grain_ns,"+
				dimension+
				"bucket_ts_ns)",
		); err != nil {
			return err
		}
	}
	for _, table := range []string{"hour_bucket", "day_bucket"} {
		if _, err := tx.ExecContext(
			ctx,
			"CREATE INDEX IF NOT EXISTS idx_"+
				table+
				"_dimensions_time ON "+
				table+
				"(credential_id,provider_id,model_id,api_key_id,bucket_ts_ns)",
		); err != nil {
			return err
		}
	}
	insert := summaryInsertSQL("NEW.", summaryGrainsSQL+" g")
	remove := summaryDeleteSQL()
	for _, trigger := range []struct{ name, event, body string }{
		{"insert", "INSERT", insert}, {"delete", "DELETE", remove}, {"update", "UPDATE", remove + insert},
	} {
		// Completed stores also need current trigger definitions without rebuilding their history.
		if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS summary_bucket_event_"+trigger.name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			"CREATE TRIGGER summary_bucket_event_"+
				trigger.name+
				" AFTER "+
				trigger.event+
				" ON events BEGIN "+
				trigger.body+
				" END",
		); err != nil {
			return err
		}
	}
	if status != "complete" {
		if _, err := tx.ExecContext(ctx, "DELETE FROM summary_bucket"); err != nil {
			return err
		}
		// Stream the trigger UPSERT so full-history sorting never copies retained event metadata.
		if _, err := tx.ExecContext(
			ctx, summaryInsertSQL("e.", "events e CROSS JOIN "+summaryGrainsSQL+" g"),
		); err != nil {
			return fmt.Errorf("backfill exact summary: %w", err)
		}
		var events int64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM events").Scan(&events); err != nil {
			return err
		}
		for _, grain := range []int64{1, nsPerTenMinute, nsPerHour} {
			var requests int64
			if err := tx.QueryRowContext(
				ctx, "SELECT COALESCE(SUM(requests),0) FROM summary_bucket WHERE grain_ns=?", grain,
			).Scan(&requests); err != nil {
				return err
			}
			if requests != events {
				return fmt.Errorf(
					"summary backfill grain %d has %d requests for %d events",
					grain,
					requests,
					events,
				)
			}
		}
		if _, err := tx.ExecContext(
			ctx, "UPDATE meta SET value='complete' WHERE key=?", summaryGrainsMigrationKey,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type summaryProjectionRange struct {
	dimension    string
	dirtyWindows []int64
}

// Full buckets retain historical aggregates; only incomplete boundaries use exact persisted rows.
func summaryRangeSource(
	grain, outputGrain, from, to int64,
	authIndex bool,
	projection ...summaryProjectionRange,
) (string, error) {
	if authIndex && grain == nsPerDay {
		return summaryRangeSource(nsPerHour, outputGrain, from, to, true)
	}
	columns := summaryBucketValueColumns
	if authIndex {
		columns += ",auth_index_id"
	}
	project := sqliteFloorBucketExpr("bucket_ts_ns", outputGrain) + " AS bucket_ts_ns," + columns
	if grain == 1 {
		return fmt.Sprintf(
			"(SELECT %s FROM summary_bucket WHERE grain_ns=1 AND bucket_ts_ns >= %d AND bucket_ts_ns <= %d)",
			project,
			from,
			to,
		), nil
	}
	lower, err := floorUnixNano(from, grain)
	if err != nil {
		return "", err
	}
	upper, err := floorUnixNano(to, grain)
	if err != nil {
		return "", err
	}
	first, last := lower, upper
	full := true
	if from != lower {
		if lower > math.MaxInt64-grain {
			full = false
		} else {
			first += grain
		}
	}
	if to-upper != grain-1 {
		if upper < math.MinInt64+grain {
			full = false
		} else {
			last -= grain
		}
	}
	smaller := int64(1)
	if grain == nsPerDay {
		smaller = nsPerHour
	} else if grain == nsPerSummaryWindow {
		smaller = nsPerDay
	} else if authIndex && grain == nsPerHour {
		smaller = nsPerTenMinute
	}
	if !full || first > last {
		return summaryRangeSource(smaller, outputGrain, from, to, authIndex, projection...)
	}
	table := "hour_bucket"
	if grain == nsPerDay {
		table = daySummaryBucketSource()
	}
	if len(projection) > 0 {
		scope := projection[0].dimension
		table = summaryProjectionTable(grain, scope)
		if grain == nsPerDay {
			table = daySummaryBucketSource(table, summaryProjectionTable(nsPerHour, scope))
		}
	}
	if authIndex {
		table = fmt.Sprintf("(SELECT * FROM summary_bucket WHERE grain_ns=%d)", grain)
	}
	parts := []string{
		fmt.Sprintf(
			"SELECT %s FROM %s WHERE bucket_ts_ns >= %d AND bucket_ts_ns <= %d", project, table, first, last,
		),
	}
	if grain == nsPerSummaryWindow && len(projection) > 0 {
		for _, window := range projection[0].dirtyWindows {
			if window < first || window > last {
				continue
			}
			parts[0] += fmt.Sprintf(" AND bucket_ts_ns<>%d", window)
			finer, err := summaryRangeSource(
				nsPerDay,
				outputGrain,
				window,
				window+grain-1,
				false,
				projection...,
			)
			if err != nil {
				return "", err
			}
			parts = append(parts, "SELECT * FROM "+finer)
		}
	}
	if from < first {
		left, err := summaryRangeSource(smaller, outputGrain, from, first-1, authIndex, projection...)
		if err != nil {
			return "", err
		}
		parts = append(parts, "SELECT * FROM "+left)
	}
	if last <= math.MaxInt64-grain && last+grain <= to {
		right, err := summaryRangeSource(smaller, outputGrain, last+grain, to, authIndex, projection...)
		if err != nil {
			return "", err
		}
		parts = append(parts, "SELECT * FROM "+right)
	}
	return "(" + strings.Join(parts, " UNION ALL ") + ")", nil
}

func filteredSummaryRows(
	ctx context.Context, tx *sql.Tx, buckets string, from, to int64,
	scopeSQL string, scopeArgs []any, outcomeSQL string, outcomeArgs []any,
) (*sql.Rows, error) {
	source, err := eventFieldsSource(ctx, tx)
	if err != nil {
		return nil, err
	}
	// Historical buckets can outlive details. Check the selected dimensions before filtering individual requests.
	where := " WHERE events.ts_ns >= ? AND events.ts_ns <= ?" + scopeSQL
	args := append([]any{from, to}, scopeArgs...)
	var retained, detailed int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(requests),0) FROM "+buckets+" AS events WHERE 1"+scopeSQL,
		scopeArgs...).Scan(&retained); err != nil {
		return nil, fmt.Errorf("usage: count summary requests: %w", err)
	}
	if err := tx.QueryRowContext(
		ctx, "SELECT COUNT(*) FROM "+source+" AS events"+where, args...,
	).Scan(&detailed); err != nil {
		return nil, fmt.Errorf("usage: count summary details: %w", err)
	}
	if retained != detailed {
		return nil, ErrSummaryPrecisionUnavailable
	}

	query := `SELECT events.ts_ns, m.name, COALESCE(c.name,''), COALESCE(p.name,''), COALESCE(k.name,''),
		COALESCE(a.name,''), events.failed, events.input_tokens, events.output_tokens, events.reasoning_tokens,
		events.cached_tokens, events.cache_read_tokens, events.cache_write_tokens, events.total_tokens,
		events.cost_micro, events.cost_status,
CASE WHEN json_valid(raw.metadata) AND json_type(raw.metadata,'$.latency_ms')='integer'
THEN events.latency_ms END,
		CASE WHEN ` + cacheHitSampleSQL("raw.") + ` THEN 1 ELSE 0 END
		FROM ` + source + ` AS events JOIN events raw ON raw.id=events.id
		JOIN dim_model m ON m.id=events.model_id
		LEFT JOIN dim_credential c ON c.id=events.credential_id
		LEFT JOIN dim_provider p ON p.id=events.provider_id
		LEFT JOIN dim_api_key k ON k.id=events.api_key_id
		LEFT JOIN dim_auth_index a ON a.id=events.auth_index_id` + where + outcomeSQL
	rows, err := tx.QueryContext(ctx, query, append(args, outcomeArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("usage: query filtered summary: %w", err)
	}
	return rows, nil
}

func summaryRowReader(rows *sql.Rows) func() (*FlatDetail, error) {
	var detail FlatDetail
	var ns int64
	var latency sql.NullInt64
	return func() (*FlatDetail, error) {
		if !rows.Next() {
			return nil, rows.Err()
		}
		if err := rows.Scan(
			&ns, &detail.Model, &detail.Source, &detail.Provider, &detail.APIKey, &detail.AuthIndex,
			&detail.Failed, &detail.Tokens.InputTokens, &detail.Tokens.OutputTokens, &detail.Tokens.ReasoningTokens,
			&detail.Tokens.CachedTokens, &detail.Tokens.CacheReadTokens, &detail.Tokens.CacheWriteTokens,
			&detail.Tokens.TotalTokens, &detail.costMicro, &detail.CostStatus, &latency, &detail.CacheReadReported,
		); err != nil {
			return nil, fmt.Errorf("usage: scan filtered summary: %w", err)
		}
		detail.Timestamp = time.Unix(0, ns)
		detail.LatencyMs, detail.latencyRecorded = latency.Int64, latency.Valid
		return &detail, nil
	}
}

func ensureBoundarySummaryPrecision(
	ctx context.Context,
	q dbQueryer,
	from, to int64,
	model resolvedFilter,
	credential resolvedCredentialFilter,
	apiKey resolvedFilter,
	daily bool,
) error {
	dayFrom, err := floorUnixNano(from, nsPerDay)
	if err != nil {
		return err
	}
	dayTo, err := floorUnixNano(to, nsPerDay)
	if err != nil {
		return err
	}
	dayFilter, dayArgs := composeFilterSQL(model, credential, apiKey, "d.")
	dayBounds := "d.bucket_ts_ns>=? AND d.bucket_ts_ns<=?"
	if daily {
		dayBounds = "(d.bucket_ts_ns=? AND ?<>0 OR d.bucket_ts_ns=? AND ?<>86400000000000-1)"
		dayArgs = append([]any{dayFrom, from - dayFrom, dayTo, to - dayTo}, dayArgs...)
	} else {
		dayArgs = append([]any{dayFrom, dayTo}, dayArgs...)
	}
	var missingDays bool
	dayQuery := "SELECT EXISTS(SELECT 1 FROM day_bucket d WHERE " +
		dayBounds +
		dayFilter +
		(" AND d.requests>COALESCE((SELECT SUM(h.requests) FROM hour_bucket h WHERE h.bucket_ts_ns>=d." +
			"bucket_ts_ns AND h.bucket_ts_ns-d.bucket_ts_ns<86400000000000 AND h.model_id=d.model_id AND h." +
			"credential_id IS d.credential_id AND h.api_key_id IS d.api_key_id AND h.provider_id IS d." +
			"provider_id),0))")
	if err := q.QueryRowContext(ctx, dayQuery, dayArgs...).Scan(&missingDays); err != nil {
		return err
	}
	if missingDays {
		return ErrSummaryPrecisionUnavailable
	}
	filter, args := composeFilterSQL(model, credential, apiKey, "h.")
	hours := make([]int64, 0, 2)
	first, err := floorUnixNano(from, nsPerHour)
	if err != nil {
		return err
	}
	last, err := floorUnixNano(to, nsPerHour)
	if err != nil {
		return err
	}
	if first != from {
		hours = append(hours, first)
	}
	if to-last != nsPerHour-1 && (len(hours) == 0 || hours[0] != last) {
		hours = append(hours, last)
	}
	for _, hour := range hours {
		query := "SELECT EXISTS(SELECT 1 FROM hour_bucket h WHERE h.bucket_ts_ns=?" +
			filter +
			(" AND h.requests > COALESCE((SELECT SUM(f.requests) FROM summary_bucket" +
				" f WHERE f.grain_ns=3600000000000 AND f.bucket_ts_ns=h.bucket_ts_ns AN" +
				"D f.model_id=h.model_id AND f.credential_id IS h.credential_id AND f.a" +
				"pi_key_id IS h.api_key_id AND f.provider_id IS h.provider_id),0))")
		var missing bool
		if err := q.QueryRowContext(ctx, query, append([]any{hour}, args...)...).Scan(&missing); err != nil {
			return err
		}
		if missing {
			return ErrSummaryPrecisionUnavailable
		}
	}
	return nil
}
