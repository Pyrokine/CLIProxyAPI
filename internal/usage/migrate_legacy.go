package usage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

// migrateMetaKey marks the database as having absorbed every legacy JSON file
// under baseDir. Once present the migration becomes a no-op on every restart.
const migrateMetaKey = "migrated_from_json"

// MigrationStatus reports the persisted migration marker. From=="" means no
// migration has been recorded yet.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
type MigrationStatus struct {
	From string
	At   time.Time
}

// checkMigrationStatus reads the meta row that flags a completed JSON import.
func checkMigrationStatus(ctx context.Context, store *sqliteStore) (MigrationStatus, error) {
	var status MigrationStatus
	if store == nil || store.db == nil {
		return status, errors.New("usage: nil store")
	}
	var raw string
	err := store.db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", migrateMetaKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return status, nil
	}
	if err != nil {
		return status, fmt.Errorf("query migration meta: %w", err)
	}
	parts := strings.SplitN(raw, "@", 2)
	status.From = parts[0]
	if len(parts) == 2 {
		if t, err := time.Parse(time.RFC3339, parts[1]); err == nil {
			status.At = t
		}
	}
	return status, nil
}

// migrateLegacyToSQLite imports every JSON file the v1/v2 era left behind in
// baseDir into the store. Old JSON files remain in place; events.db becomes the
// authoritative data source after migration. A persisted migration marker makes
// subsequent restarts skip the rescan.
//
// A successful run records the marker, and subsequent invocations return
// immediately without scanning disk.
//
// On a scan or import failure the migration returns the error without writing
// the marker, so the next startup can retry.
func migrateLegacyToSQLite(ctx context.Context, store *sqliteStore, pricing pricingSnapshot, baseDir string) error {
	if store == nil || store.db == nil {
		return errors.New("usage: nil store")
	}
	if baseDir == "" {
		return errors.New("usage: empty base dir")
	}

	status, err := checkMigrationStatus(ctx, store)
	if err != nil {
		return fmt.Errorf("check migration status: %w", err)
	}
	if status.From != "" {
		log.Infof(
			"usage: migration already done (%s @ %s), skipping",
			status.From, status.At.Format(time.RFC3339),
		)
		return nil
	}

	paths, err := collectLegacyPaths(baseDir)
	if err != nil {
		return fmt.Errorf("scan legacy files: %w", err)
	}
	if len(paths) == 0 {
		log.Infof("usage: no legacy JSON files found under %s", baseDir)
	} else {
		log.Infof("usage: migrating %d legacy files from %s", len(paths), baseDir)
	}

	var totalAdded, totalSkipped int64
	for _, p := range paths {
		result, err := importFile(ctx, store, pricing, p)
		if err != nil {
			return fmt.Errorf("import %s: %w", p, err)
		}
		totalAdded += result.Added
		totalSkipped += result.Skipped
		log.Infof(
			"usage: imported %s (format=%s, added=%d, skipped=%d)",
			filepath.Base(p), result.Format, result.Added, result.Skipped,
		)
	}

	// Record the marker even when zero files were found — that way a fresh
	// install never re-scans baseDir on every restart.
	metaValue := fmt.Sprintf("v1+v2-json@%s", time.Now().UTC().Format(time.RFC3339))
	if _, err := store.db.ExecContext(
		ctx,
		"INSERT INTO meta(key, value) VALUES (?, ?) "+
			"ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		migrateMetaKey, metaValue,
	); err != nil {
		return fmt.Errorf("write migration meta: %w", err)
	}

	// Truncate WAL so the on-disk db is compact right after the big import.
	if err := store.checkpoint(ctx, "TRUNCATE"); err != nil {
		log.Warnf("usage: wal_checkpoint failed: %v", err)
	}

	log.Infof(
		"usage: migration complete (files=%d, added=%d, skipped=%d)",
		len(paths), totalAdded, totalSkipped,
	)
	return nil
}

var (
	archiveFileRegexp = regexp.MustCompile(`^usage-archive-\d{4}-\d{2}\.json$`)
	monthDirRegexp    = regexp.MustCompile(`^\d{4}-\d{2}$`)
)

// collectLegacyPaths returns every JSON file we know how to migrate, in an
// order that mirrors the natural arrival sequence (oldest archives first,
// today.json last) so SQLite caches warm naturally.
func collectLegacyPaths(baseDir string) ([]string, error) {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read base dir: %w", err)
	}

	var paths []string

	// 1) v1 usage-statistics.json
	statisticsPath := filepath.Join(baseDir, "usage-statistics.json")
	if exists, err := fileExists(statisticsPath); err != nil {
		return nil, err
	} else if exists {
		paths = append(paths, statisticsPath)
	}

	// 2) v1 usage-archive-YYYY-MM.json
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if archiveFileRegexp.MatchString(entry.Name()) {
			paths = append(paths, filepath.Join(baseDir, entry.Name()))
		}
	}

	// 3) v2 detail/YYYY-MM/YYYY-MM-DD.json
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if !monthDirRegexp.MatchString(entry.Name()) {
			continue
		}
		monthDir := filepath.Join(baseDir, entry.Name())
		dayEntries, err := os.ReadDir(monthDir)
		if err != nil {
			return nil, fmt.Errorf("read month dir %s: %w", monthDir, err)
		}
		for _, dayEntry := range dayEntries {
			if dayEntry.IsDir() {
				continue
			}
			name := dayEntry.Name()
			if strings.HasSuffix(name, ".json") {
				paths = append(paths, filepath.Join(monthDir, name))
			}
		}
	}

	// 4) v2 today.json
	todayPath := filepath.Join(baseDir, "today.json")
	if exists, err := fileExists(todayPath); err != nil {
		return nil, err
	} else if exists {
		paths = append(paths, todayPath)
	}

	return paths, nil
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
