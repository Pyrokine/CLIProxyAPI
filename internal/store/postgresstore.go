package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	internalauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	sdkauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	_ "github.com/jackc/pgx/v5/stdlib"
	log "github.com/sirupsen/logrus"
)

const (
	// PostgresDataFormatVersion identifies the config, auth, and cooldown table layout.
	PostgresDataFormatVersion = 1

	defaultConfigTable   = "config_store"
	defaultAuthTable     = "auth_store"
	defaultCooldownTable = "cooldown_store"
	defaultConfigKey     = "config"
)

// PostgresStoreConfig captures configuration required to initialize a Postgres-backed store.
type PostgresStoreConfig struct {
	DSN           string
	Schema        string
	ConfigTable   string
	AuthTable     string
	CooldownTable string
	SpoolDir      string
}

// PostgresStore persists configuration and authentication metadata using PostgreSQL as backend
// while mirroring data to a local workspace so existing file-based workflows continue to operate.
type PostgresStore struct {
	db            *sql.DB
	cfg           PostgresStoreConfig
	spoolRoot     string
	configPath    string
	authDir       string
	cooldownStore *postgresCooldownStateStore
	mu            sync.Mutex
	configContent *string
	configKnown   bool
}

// NewPostgresStore establishes a connection to PostgreSQL and prepares the local workspace.
func NewPostgresStore(ctx context.Context, cfg PostgresStoreConfig) (*PostgresStore, error) {
	trimmedDSN := strings.TrimSpace(cfg.DSN)
	if trimmedDSN == "" {
		return nil, fmt.Errorf("postgres store: DSN is required")
	}
	cfg.DSN = trimmedDSN
	if cfg.ConfigTable == "" {
		cfg.ConfigTable = defaultConfigTable
	}
	if cfg.AuthTable == "" {
		cfg.AuthTable = defaultAuthTable
	}
	if cfg.CooldownTable == "" {
		cfg.CooldownTable = defaultCooldownTable
	}

	spoolRoot := strings.TrimSpace(cfg.SpoolDir)
	if spoolRoot == "" {
		if cwd, err := os.Getwd(); err == nil {
			spoolRoot = filepath.Join(cwd, "pgstore")
		} else {
			spoolRoot = filepath.Join(os.TempDir(), "pgstore")
		}
	}
	absSpool, err := filepath.Abs(spoolRoot)
	if err != nil {
		return nil, fmt.Errorf("postgres store: resolve spool directory: %w", err)
	}
	configDir := filepath.Join(absSpool, "config")
	authDir := filepath.Join(absSpool, "auths")
	if err = secureAuthDirectory(configDir); err != nil {
		return nil, fmt.Errorf("postgres store: secure config directory: %w", err)
	}
	if err = secureAuthDirectory(authDir); err != nil {
		return nil, fmt.Errorf("postgres store: secure auth directory: %w", err)
	}

	db, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("postgres store: open database connection: %w", err)
	}
	if err = db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("postgres store: ping database: %w", err)
	}

	store := &PostgresStore{
		db:         db,
		cfg:        cfg,
		spoolRoot:  absSpool,
		configPath: filepath.Join(configDir, "config.yaml"),
		authDir:    authDir,
	}
	store.cooldownStore = &postgresCooldownStateStore{store: store}
	return store, nil
}

// Close releases the underlying database connection.
func (s *PostgresStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// CheckUpdateReadiness checks the configured column types without loading stored content.
func (s *PostgresStore) CheckUpdateReadiness(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("postgres store: not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, table := range []struct {
		name    string
		columns []string
		types   []string
	}{
		{
			s.cfg.ConfigTable, []string{"id", "content", "created_at", "updated_at"},
			[]string{"text", "text", "timestamp with time zone", "timestamp with time zone"},
		},
		{
			s.cfg.AuthTable, []string{"id", "content", "created_at", "updated_at"},
			[]string{"text", "jsonb", "timestamp with time zone", "timestamp with time zone"},
		},
		{
			s.cfg.CooldownTable, []string{"auth_id", "model", "content", "deleted", "created_at", "updated_at"},
			[]string{"text", "text", "jsonb", "boolean", "timestamp with time zone", "timestamp with time zone"},
		},
	} {
		projections := make([]string, len(table.columns))
		values := make([]string, len(table.columns))
		destinations := make([]any, len(table.columns))
		for index, column := range table.columns {
			projections[index] = fmt.Sprintf(
				"pg_typeof((SELECT %s FROM %s LIMIT 1))::text", quoteIdentifier(column), s.fullTableName(table.name),
			)
			destinations[index] = &values[index]
		}
		rows, err := s.db.QueryContext(ctx, "SELECT "+strings.Join(projections, ", ")+" LIMIT 1")
		if err != nil {
			return fmt.Errorf("postgres store: check update readiness for %s: %w", table.name, err)
		}
		if rows.Next() {
			err = rows.Scan(destinations...)
		} else {
			err = sql.ErrNoRows
		}
		if rows.Next() {
			err = errors.Join(err, fmt.Errorf("readiness query returned more than one row"))
		}
		err = errors.Join(err, rows.Err(), rows.Close(), ctx.Err())
		if err != nil {
			return fmt.Errorf("postgres store: scan update readiness for %s: %w", table.name, err)
		}
		for index, value := range values {
			if value != table.types[index] {
				return fmt.Errorf(
					"postgres store: incompatible column %s.%s type %q, expected %q", table.name, table.columns[index],
					value, table.types[index],
				)
			}
		}
	}
	return nil
}

// ensureSchema creates the required tables (and schema when provided).
func (s *PostgresStore) ensureSchema(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("postgres store: not initialized")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("postgres store: begin schema initialization: %w", err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			log.WithError(err).Warn("postgres store: roll back schema initialization")
		}
	}()
	if _, err := tx.ExecContext(
		ctx, "SELECT pg_advisory_xact_lock(hashtext('cliproxyapi:store-schema')::bigint)",
	); err != nil {
		return fmt.Errorf("postgres store: lock schema initialization: %w", err)
	}
	if schema := strings.TrimSpace(s.cfg.Schema); schema != "" {
		query := fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s", quoteIdentifier(schema))
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("postgres store: create schema: %w", err)
		}
	}
	configTable := s.fullTableName(s.cfg.ConfigTable)
	if _, err := tx.ExecContext(
		ctx, fmt.Sprintf(
			`
		CREATE TABLE IF NOT EXISTS %s (
			id TEXT PRIMARY KEY,
			content TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`, configTable,
		),
	); err != nil {
		return fmt.Errorf("postgres store: create config table: %w", err)
	}
	authTable := s.fullTableName(s.cfg.AuthTable)
	if _, err := tx.ExecContext(
		ctx, fmt.Sprintf(
			`
		CREATE TABLE IF NOT EXISTS %s (
			id TEXT PRIMARY KEY,
			content JSONB NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`, authTable,
		),
	); err != nil {
		return fmt.Errorf("postgres store: create auth table: %w", err)
	}
	cooldownTable := s.fullTableName(s.cfg.CooldownTable)
	if _, err := tx.ExecContext(
		ctx,
		fmt.Sprintf(
			`
		CREATE TABLE IF NOT EXISTS %s (
			auth_id TEXT NOT NULL,
			model TEXT NOT NULL DEFAULT '',
			content JSONB NOT NULL,
			deleted BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (auth_id, model)
		)
	`, cooldownTable,
		),
	); err != nil {
		return fmt.Errorf("postgres store: create cooldown table: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("postgres store: commit schema initialization: %w", err)
	}
	return nil
}

// Bootstrap synchronizes configuration and auth records between PostgreSQL and the local workspace.
func (s *PostgresStore) Bootstrap(ctx context.Context, exampleConfigPath string, optional bool) (
	*config.Config,
	error,
) {
	if err := s.ensureSchema(ctx); err != nil {
		return nil, err
	}
	cfg, err := s.syncConfigFromDatabase(ctx, exampleConfigPath, optional)
	if err != nil {
		return nil, err
	}
	if err := s.recoverAuthDeletions(ctx); err != nil {
		return nil, err
	}
	if err := s.syncAuthFromDatabase(ctx); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ConfigPath returns the managed configuration file path inside the spool directory.
func (s *PostgresStore) ConfigPath() string {
	if s == nil {
		return ""
	}
	return s.configPath
}

// AuthDir returns the local directory containing mirrored auth files.
func (s *PostgresStore) AuthDir() string {
	if s == nil {
		return ""
	}
	return s.authDir
}

// WorkDir exposes the root spool directory used for mirroring.
func (s *PostgresStore) WorkDir() string {
	if s == nil {
		return ""
	}
	return s.spoolRoot
}

// SetBaseDir implements the optional token-store directory protocol. The
// PostgreSQL store controls its own workspace, so runtime updates are ignored.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (s *PostgresStore) SetBaseDir(_ string) {}

// Save persists authentication metadata to disk and PostgreSQL.
func (s *PostgresStore) Save(ctx context.Context, auth *cliproxyauth.Auth) (savedPath string, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var migration *cliproxyauth.AuthFileMigration
	defer func() {
		if err == nil && savedPath != "" && migration != nil {
			err = cliproxyauth.FinishAuthFileMigration(ctx, s, migration)
		}
	}()
	if auth == nil {
		return "", fmt.Errorf("postgres store: auth is nil")
	}

	path, err := s.resolveAuthPath(auth)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("postgres store: missing file path attribute for %s", auth.ID)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}

	migration, err = s.prepareAuthFileMigration(ctx, auth, path, auth.FileName)
	if err != nil {
		return "", err
	}
	if auth.Disabled && !cliproxyauth.HasAuthCreationIntent(ctx) && migration == nil {
		if _, errStat := os.Stat(path); errors.Is(errStat, fs.ErrNotExist) {
			return "", nil
		} else if errStat != nil {
			return "", fmt.Errorf("postgres store: stat disabled credential: %w", errStat)
		}
	}
	if err = secureAuthDirectory(filepath.Dir(path)); err != nil {
		return "", fmt.Errorf("postgres store: secure auth directory: %w", err)
	}
	fileSnapshot, errSnapshot := captureFileMutationSnapshot(path)
	if errSnapshot != nil {
		return "", errSnapshot
	}
	fileMutated := false
	remoteAttempted := false
	mutationComplete := false
	defer func() {
		if mutationComplete {
			return
		}
		if fileMutated {
			err = errors.Join(err, restoreFileMutationSnapshot(path, fileSnapshot))
		}
		if remoteAttempted || err != nil && fileMutated {
			err = errors.Join(cliproxyauth.ErrAuthDurableStateUncertain, err)
		}
		if err != nil {
			savedPath = ""
		}
	}()

	if errPrepare := cliproxyauth.PrepareAuthForPersistence(auth); errPrepare != nil {
		return "", errPrepare
	}
	switch {
	case auth.Storage != nil:
		fileMutated = true
		if err = auth.Storage.SaveTokenToFile(path); err != nil {
			return "", err
		}
		if err = secureAuthFilePath(path); err != nil {
			return "", fmt.Errorf("postgres store: secure stored token: %w", err)
		}
	case auth.Metadata != nil:
		raw, errMarshal := json.Marshal(auth.Metadata)
		if errMarshal != nil {
			return "", fmt.Errorf("postgres store: marshal metadata: %w", errMarshal)
		}
		existing, errRead := os.ReadFile(path)
		if err = ctx.Err(); err != nil {
			return "", err
		}
		if errRead == nil && util.JSONEqual(existing, raw) {
			if err = secureAuthFilePath(path); err != nil {
				return "", fmt.Errorf("postgres store: secure existing metadata: %w", err)
			}
			break
		}
		if errRead != nil && !errors.Is(errRead, fs.ErrNotExist) {
			return "", fmt.Errorf("postgres store: read existing metadata: %w", errRead)
		}
		fileMutated = true
		if errWrite := writeAuthFile(path, raw); errWrite != nil {
			return "", fmt.Errorf("postgres store: write auth file: %w", errWrite)
		}
	default:
		return "", fmt.Errorf("postgres store: nothing to persist for %s", auth.ID)
	}

	relID, err := s.relativeAuthID(path)
	if err != nil {
		return "", err
	}
	data, err := readAuthSavePayload(path)
	if err != nil {
		return "", err
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}
	remoteAttempted = true
	if err = s.persistAuth(ctx, relID, data); err != nil {
		return "", err
	}
	mutationComplete = true
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes["path"] = path
	auth.FileName = cliproxyauth.ResolvePersistedAuthFileName(path, s.authDir)
	cliproxyauth.RecordPersistedAuthVersion(ctx, path)
	return path, nil
}

// List enumerates all auth records stored in PostgreSQL.
func (s *PostgresStore) List(ctx context.Context) ([]*cliproxyauth.Auth, error) {
	query := fmt.Sprintf(
		"SELECT id, content, created_at, updated_at FROM %s ORDER BY id", s.fullTableName(s.cfg.AuthTable),
	)
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("postgres store: list auth: %w", err)
	}
	defer func() { _ = rows.Close() }()

	auths := make([]*cliproxyauth.Auth, 0, 32)
	for rows.Next() {
		var (
			id        string
			payload   string
			createdAt time.Time
			updatedAt time.Time
		)
		if err = rows.Scan(&id, &payload, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("postgres store: scan auth row: %w", err)
		}
		path, errPath := s.absoluteAuthPath(id)
		if errPath != nil {
			log.WithError(errPath).Warnf("postgres store: skipping auth %s outside spool", id)
			continue
		}
		metadata, errDecode := cliproxyauth.DecodeCredentialMetadata([]byte(payload))
		if errDecode != nil {
			log.WithError(errDecode).Warnf("postgres store: skipping auth %s with invalid json", id)
			continue
		}
		cliproxyauth.NormalizeCredentialMetadata(metadata)
		if errWeight := cliproxyauth.ValidateAuthWeight(&cliproxyauth.Auth{Metadata: metadata}); errWeight != nil {
			log.WithError(errWeight).Warnf("postgres store: skipping auth %s with invalid weight", id)
			continue
		}
		provider := strings.TrimSpace(valueAsString(metadata["type"]))
		fileName := internalauth.FileAuthID(path, s.authDir)
		pluginAuths, handled, errParse := sdkauth.ParsePluginAuthFiles(
			ctx, provider, path, fileName, []byte(payload),
		)
		if errParse != nil {
			return nil, errParse
		}
		if handled {
			for _, pluginAuth := range pluginAuths {
				pluginAuth.CreatedAt = createdAt
				pluginAuth.UpdatedAt = updatedAt
			}
			auths = append(auths, pluginAuths...)
			continue
		}
		if provider == "" {
			provider = "unknown"
		}
		attr := map[string]string{"path": path}
		if email := strings.TrimSpace(valueAsString(metadata["email"])); email != "" {
			attr["email"] = email
		}
		disabled, _ := metadata["disabled"].(bool)
		status := cliproxyauth.StatusActive
		if disabled {
			status = cliproxyauth.StatusDisabled
		}
		auth := &cliproxyauth.Auth{
			ID:               fileName,
			Provider:         provider,
			FileName:         fileName,
			Label:            labelFor(metadata),
			Status:           status,
			Disabled:         disabled,
			Attributes:       attr,
			Metadata:         metadata,
			CreatedAt:        createdAt,
			UpdatedAt:        updatedAt,
			LastRefreshedAt:  time.Time{},
			NextRefreshAfter: time.Time{},
		}
		if err := sdkauth.ApplyFileRouting(auth); err != nil {
			log.WithError(err).Warnf("postgres store: skipping auth %s with invalid routing", id)
			continue
		}
		auths = append(auths, auth)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres store: iterate auth rows: %w", err)
	}
	return auths, nil
}

func (s *PostgresStore) recoverAuthDeletions(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	deletions, errRecover := cliproxyauth.RecoverDurablePersistedFileDeletions(s.authDir)
	if errRecover != nil {
		return errRecover
	}
	for _, deletion := range deletions {
		deleted, errDelete := s.deleteAuthRowIfVersion(ctx, deletion.Path(), deletion.Version())
		if errDelete != nil {
			return fmt.Errorf("postgres store: resume auth deletion: %w", errDelete)
		}
		if !deleted {
			log.Warnf("postgres store: interrupted auth deletion preserved a newer credential at %s", deletion.Path())
		}
		if errCommit := deletion.Commit(); errCommit != nil {
			return errors.Join(cliproxyauth.ErrAuthDurableStateUncertain, errCommit)
		}
	}
	return nil
}

// DeleteIfVersion removes the local file and database record only when the mirrored version matches.
func (s *PostgresStore) DeleteIfVersion(
	ctx context.Context,
	id string,
	version cliproxyauth.PersistedVersion,
) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, fmt.Errorf("postgres store: id is empty")
	}
	path, err := cliproxyauth.VersionedAuthDeletePath(id, s.authDir, version)
	if err != nil || path == "" {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	deletion, matched, errPrepare := cliproxyauth.PrepareDurablePersistedFileDeletion(path, version)
	if errPrepare != nil || !matched {
		return false, errPrepare
	}
	deleted, errDelete := s.deleteAuthRowIfVersion(ctx, path, version)
	if errDelete != nil {
		return false, errors.Join(errDelete, deletion.Rollback())
	}
	if !deleted {
		return false, deletion.Rollback()
	}
	if errCommit := deletion.Commit(); errCommit != nil {
		return false, errors.Join(cliproxyauth.ErrAuthDurableStateUncertain, errCommit)
	}
	return true, nil
}

func (s *PostgresStore) deleteAuthRowIfVersion(
	ctx context.Context,
	path string,
	version cliproxyauth.PersistedVersion,
) (bool, error) {
	relID, err := s.relativeAuthID(path)
	if err != nil {
		return false, err
	}
	tx, errBegin := s.db.BeginTx(ctx, nil)
	if errBegin != nil {
		return false, fmt.Errorf("postgres store: begin versioned auth delete: %w", errBegin)
	}
	defer func() { _ = tx.Rollback() }()
	query := fmt.Sprintf("SELECT content FROM %s WHERE id = $1 FOR UPDATE", s.fullTableName(s.cfg.AuthTable))
	var payload string
	errQuery := tx.QueryRowContext(ctx, query, relID).Scan(&payload)
	if errQuery != nil && !errors.Is(errQuery, sql.ErrNoRows) {
		return false, fmt.Errorf("postgres store: read versioned auth: %w", errQuery)
	}
	if errQuery == nil {
		digest, errDigest := cliproxyauth.DigestPersistedJSON([]byte(payload))
		if errDigest != nil {
			return false, fmt.Errorf("postgres store: digest versioned auth: %w", errDigest)
		}
		if digest != version.SHA256 {
			return false, nil
		}
		statement := fmt.Sprintf("DELETE FROM %s WHERE id = $1", s.fullTableName(s.cfg.AuthTable))
		if _, errExec := tx.ExecContext(ctx, statement, relID); errExec != nil {
			return false, fmt.Errorf("postgres store: delete versioned auth: %w", errExec)
		}
	}
	if errCommit := tx.Commit(); errCommit != nil {
		return false, errors.Join(
			cliproxyauth.ErrAuthDurableStateUncertain,
			fmt.Errorf("postgres store: commit versioned auth delete: %w", errCommit),
		)
	}
	return true, nil
}

// Delete removes an auth file and the corresponding database record.
func (s *PostgresStore) Delete(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("postgres store: id is empty")
	}
	exact, fallback, err := cliproxyauth.ResolveDeleteAuthPath(id, s.authDir)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	path := exact
	if _, errStat := os.Lstat(exact); errors.Is(errStat, fs.ErrNotExist) && fallback != "" {
		relative, errRel := s.relativeAuthID(exact)
		if errRel != nil {
			return errRel
		}
		count, errDelete := s.deleteAuthRecordAffected(ctx, relative)
		if errDelete != nil {
			return errors.Join(cliproxyauth.ErrAuthDurableStateUncertain, errDelete)
		}
		if count > 0 {
			return nil
		}
		path = fallback
	} else if errStat != nil && !errors.Is(errStat, fs.ErrNotExist) {
		return errStat
	}

	fileSnapshot, errSnapshot := captureFileMutationSnapshot(path)
	if errSnapshot != nil {
		return errSnapshot
	}
	if err = os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("postgres store: delete auth file: %w", err)
	}
	relID, err := s.relativeAuthID(path)
	if err != nil {
		return errors.Join(err, restoreFileMutationSnapshot(path, fileSnapshot))
	}
	if err = s.deleteAuthRecord(ctx, relID); err != nil {
		errRestore := restoreFileMutationSnapshot(path, fileSnapshot)
		return errors.Join(cliproxyauth.ErrAuthDurableStateUncertain, err, errRestore)
	}
	return nil
}

// PersistAuthFiles stores the provided auth file changes in PostgreSQL.
func (s *PostgresStore) PersistAuthFiles(ctx context.Context, _ string, paths ...string) error {
	if len(paths) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, p := range paths {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		relID, err := s.relativeAuthID(trimmed)
		if err != nil {
			// Attempt to resolve absolute path under authDir.
			abs := trimmed
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(s.authDir, trimmed)
			}
			relID, err = s.relativeAuthID(abs)
			if err != nil {
				log.WithError(err).Warnf("postgres store: ignoring auth path %s", trimmed)
				continue
			}
			trimmed = abs
		}
		if err = s.syncAuthFile(ctx, relID, trimmed); err != nil {
			return err
		}
	}
	return nil
}

// PersistConfig mirrors the local configuration file to PostgreSQL.
func (s *PostgresStore) PersistConfig(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.configKnown {
		return errors.New("postgres store: configuration version is unknown")
	}
	local, err := readConfigMirror(s.configPath)
	if err != nil {
		return fmt.Errorf("postgres store: read config mirror: %w", err)
	}
	data, _, err := config.PrepareRemoteConfig(local.Data, false)
	if err != nil {
		return err
	}
	content := string(data)
	if err := s.persistConfig(ctx, content, s.configContent); err != nil {
		return err
	}
	s.configContent = &content
	return local.install(s.configPath, data)
}

// syncConfigFromDatabase mirrors the current row or creates the initial row conditionally.
func (s *PostgresStore) syncConfigFromDatabase(ctx context.Context, example string, optional bool) (
	*config.Config,
	error,
) {
	s.mu.Lock()
	defer s.mu.Unlock()
	local, err := readConfigMirror(s.configPath)
	if err != nil {
		return nil, fmt.Errorf("postgres store: read config mirror: %w", err)
	}
	query := fmt.Sprintf("SELECT content FROM %s WHERE id = $1", s.fullTableName(s.cfg.ConfigTable))
	var content string
	err = s.db.QueryRowContext(ctx, query, defaultConfigKey).Scan(&content)
	var cfg *config.Config
	var data []byte
	var version *string
	switch {
	case err == nil:
		data, cfg, err = config.PrepareRemoteConfig([]byte(content), optional)
		if err != nil {
			return nil, err
		}
		if prepared := string(data); prepared != content {
			if err := s.persistConfig(ctx, prepared, &content); err != nil {
				return nil, err
			}
			content = prepared
		}
		version = &content
	case errors.Is(err, sql.ErrNoRows):
		data, cfg, err = local.seed(example, optional)
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(data)) == 0 {
			s.configContent, s.configKnown = nil, true
			return cfg, nil
		}
		content = string(data)
		if err := s.persistConfig(ctx, content, nil); err != nil {
			return nil, err
		}
		version = &content
	default:
		return nil, fmt.Errorf("postgres store: load config: %w", err)
	}
	if err := local.install(s.configPath, data); err != nil {
		return nil, fmt.Errorf("postgres store: install config mirror: %w", err)
	}
	s.configContent, s.configKnown = version, true
	return cfg, nil
}

// syncAuthFromDatabase populates the local auth directory from PostgreSQL data.
func (s *PostgresStore) syncAuthFromDatabase(ctx context.Context) error {
	query := fmt.Sprintf("SELECT id, content FROM %s", s.fullTableName(s.cfg.AuthTable))
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("postgres store: load auth from database: %w", err)
	}
	defer func() { _ = rows.Close() }()

	if err = os.RemoveAll(s.authDir); err != nil {
		return fmt.Errorf("postgres store: reset auth directory: %w", err)
	}
	if err = secureAuthDirectory(s.authDir); err != nil {
		return fmt.Errorf("postgres store: secure recreated auth directory: %w", err)
	}

	for rows.Next() {
		var (
			id      string
			payload string
		)
		if err = rows.Scan(&id, &payload); err != nil {
			return fmt.Errorf("postgres store: scan auth row: %w", err)
		}
		path, errPath := s.absoluteAuthPath(id)
		if errPath != nil {
			log.WithError(errPath).Warnf("postgres store: skipping auth %s outside spool", id)
			continue
		}
		if err = secureAuthDirectory(filepath.Dir(path)); err != nil {
			return fmt.Errorf("postgres store: secure auth subdir: %w", err)
		}
		if err = writeAuthFile(path, []byte(payload)); err != nil {
			return fmt.Errorf("postgres store: write auth file: %w", err)
		}
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("postgres store: iterate auth rows: %w", err)
	}
	return nil
}

func (s *PostgresStore) syncAuthFile(ctx context.Context, relID, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return s.deleteAuthRecord(ctx, relID)
		}
		return fmt.Errorf("postgres store: read auth file: %w", err)
	}
	if len(data) == 0 {
		return s.deleteAuthRecord(ctx, relID)
	}
	return s.persistAuth(ctx, relID, data)
}

func (s *PostgresStore) persistAuth(ctx context.Context, relID string, data []byte) error {
	jsonPayload := json.RawMessage(data)
	query := fmt.Sprintf(
		`
		INSERT INTO %s (id, content, created_at, updated_at)
		VALUES ($1, $2, NOW(), NOW())
		ON CONFLICT (id)
		DO UPDATE SET content = EXCLUDED.content, updated_at = NOW()
	`, s.fullTableName(s.cfg.AuthTable),
	)
	if _, err := s.db.ExecContext(ctx, query, relID, jsonPayload); err != nil {
		return fmt.Errorf("postgres store: upsert auth record: %w", err)
	}
	return nil
}

func (s *PostgresStore) deleteAuthRecord(ctx context.Context, relID string) error {
	_, err := s.deleteAuthRecordAffected(ctx, relID)
	return err
}

func (s *PostgresStore) deleteAuthRecordAffected(ctx context.Context, relID string) (int64, error) {
	query := fmt.Sprintf("DELETE FROM %s WHERE id = $1", s.fullTableName(s.cfg.AuthTable))
	result, err := s.db.ExecContext(ctx, query, relID)
	if err != nil {
		return 0, fmt.Errorf("postgres store: delete auth record: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("postgres store: confirm auth deletion: %w", err)
	}
	return count, nil
}

func (s *PostgresStore) persistConfig(ctx context.Context, content string, previous *string) error {
	table := s.fullTableName(s.cfg.ConfigTable)
	var result sql.Result
	var err error
	if previous == nil {
		query := fmt.Sprintf(
			`INSERT INTO %s (id, content, created_at, updated_at)
			VALUES ($1, $2, NOW(), NOW()) ON CONFLICT (id) DO NOTHING`, table,
		)
		result, err = s.db.ExecContext(ctx, query, defaultConfigKey, content)
	} else {
		query := fmt.Sprintf(
			`UPDATE %s SET content = $2, updated_at = NOW()
			WHERE id = $1 AND content COLLATE "C" = $3`, table,
		)
		result, err = s.db.ExecContext(ctx, query, defaultConfigKey, content, *previous)
	}
	if err != nil {
		return fmt.Errorf("postgres store: save config: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("postgres store: confirm config write: %w", err)
	}
	if count != 1 {
		return errConfigMirrorChanged
	}
	return nil
}

func (s *PostgresStore) prepareAuthFileMigration(
	ctx context.Context, record *cliproxyauth.Auth, path, originalName string,
) (*cliproxyauth.AuthFileMigration, error) {
	migration, err := cliproxyauth.PrepareAuthFileMigration(record, path, s.authDir, originalName)
	if err != nil || migration != nil {
		return migration, err
	}
	for _, legacyPath := range cliproxyauth.LegacyAuthFileCandidatePaths(record, path, s.authDir, originalName) {
		if _, errStat := os.Lstat(legacyPath); errStat == nil {
			continue
		} else if !errors.Is(errStat, fs.ErrNotExist) {
			return nil, errStat
		}
		relative, errRel := s.relativeAuthID(legacyPath)
		if errRel != nil {
			return nil, errRel
		}
		var payload string
		query := fmt.Sprintf("SELECT content FROM %s WHERE id = $1", s.fullTableName(s.cfg.AuthTable))
		if errQuery := s.db.QueryRowContext(ctx, query, relative).Scan(&payload); errors.Is(errQuery, sql.ErrNoRows) {
			continue
		} else if errQuery != nil {
			return nil, fmt.Errorf("postgres store: read legacy credential: %w", errQuery)
		}
		metadata, errDecode := cliproxyauth.DecodeCredentialMetadata([]byte(payload))
		if errDecode != nil {
			return nil, errDecode
		}
		matches, errMatch := cliproxyauth.AuthFileIdentityMatches(record, metadata, true)
		if errMatch != nil {
			return nil, errMatch
		}
		if !matches {
			continue
		}
		if migration != nil {
			return nil, fmt.Errorf("postgres store: multiple legacy credentials match the provider and account")
		}
		digest, errDigest := cliproxyauth.DigestPersistedJSON([]byte(payload))
		if errDigest != nil {
			return nil, errDigest
		}
		migration = &cliproxyauth.AuthFileMigration{
			Version: cliproxyauth.PersistedVersion{Path: legacyPath, SHA256: digest}, Metadata: metadata,
		}
	}
	if migration != nil {
		if errMerge := migration.MergeMetadata(record, path); errMerge != nil {
			return nil, errMerge
		}
	}
	return migration, nil
}

func (s *PostgresStore) resolveAuthPath(auth *cliproxyauth.Auth) (string, error) {
	if auth == nil {
		return "", fmt.Errorf("postgres store: auth is nil")
	}
	if path := strings.TrimSpace(auth.Attributes["path"]); path != "" {
		return path, nil
	}
	name := auth.FileName
	if strings.TrimSpace(name) == "" {
		name = auth.ID
	}
	name = cliproxyauth.EnsureAuthJSONFileName(name)
	if name == "" {
		return "", fmt.Errorf("postgres store: missing id")
	}
	if filepath.IsAbs(name) {
		return name, nil
	}
	if !filepath.IsLocal(name) || strings.Contains(name, "\\") {
		return "", fmt.Errorf("postgres store: invalid id")
	}
	return filepath.Join(s.authDir, name), nil
}

func (s *PostgresStore) relativeAuthID(path string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("postgres store: store not initialized")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.authDir, path)
	}
	clean := filepath.Clean(path)
	rel, err := filepath.Rel(s.authDir, clean)
	if err != nil {
		return "", fmt.Errorf("postgres store: compute relative path: %w", err)
	}
	if strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("postgres store: path %s outside managed directory", path)
	}
	return filepath.ToSlash(rel), nil
}

func (s *PostgresStore) absoluteAuthPath(id string) (string, error) {
	if s == nil {
		return "", fmt.Errorf("postgres store: store not initialized")
	}
	clean := filepath.Clean(filepath.FromSlash(id))
	if strings.HasPrefix(clean, "..") {
		return "", fmt.Errorf("postgres store: invalid auth identifier %s", id)
	}
	path := filepath.Join(s.authDir, clean)
	rel, err := filepath.Rel(s.authDir, path)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("postgres store: resolved auth path escapes auth directory")
	}
	return path, nil
}

func (s *PostgresStore) fullTableName(name string) string {
	if strings.TrimSpace(s.cfg.Schema) == "" {
		return quoteIdentifier(name)
	}
	return quoteIdentifier(s.cfg.Schema) + "." + quoteIdentifier(name)
}

func quoteIdentifier(identifier string) string {
	replaced := strings.ReplaceAll(identifier, "\"", "\"\"")
	return "\"" + replaced + "\""
}

func valueAsString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case fmt.Stringer:
		return t.String()
	default:
		return ""
	}
}

func labelFor(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	if v := strings.TrimSpace(valueAsString(metadata["label"])); v != "" {
		return v
	}
	if v := strings.TrimSpace(valueAsString(metadata["email"])); v != "" {
		return v
	}
	if v := strings.TrimSpace(valueAsString(metadata["project_id"])); v != "" {
		return v
	}
	return ""
}
