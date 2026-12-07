package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	authfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
)

// Store abstracts persistence of Auth state across restarts.
type Store interface {
	// List returns all auth records stored in the backend.
	List(ctx context.Context) ([]*Auth, error)
	// Save persists the provided auth record, replacing any existing one with same ID.
	// Direct callers own Storage; Manager persistence requires an independent copy.
	// Storage implementations must not mutate shared nested values in place.
	Save(ctx context.Context, auth *Auth) (string, error)
	// Delete removes the auth record identified by id.
	Delete(ctx context.Context, id string) error
}

// EnsureAuthJSONFileName leaves the account ID separate from its persisted name.
func EnsureAuthJSONFileName(name string) string {
	name = strings.TrimSpace(name)
	if base := filepath.Base(name); base == "." || base == ".." || strings.HasSuffix(
		name, "/",
	) || strings.HasSuffix(name, "\\") {
		return ""
	}
	if name == "" || strings.EqualFold(filepath.Ext(name), ".json") {
		return name
	}
	return name + ".json"
}

// ResolvePersistedAuthFileName returns the saved path relative to its store.
func ResolvePersistedAuthFileName(path, baseDir string) string {
	if baseDir != "" {
		if relative, err := filepath.Rel(baseDir, path); err == nil && filepath.IsLocal(relative) && relative != "." {
			return relative
		}
	}
	return filepath.Base(path)
}

// ResolveDeleteAuthPath preserves an exact legacy name before considering .json.
func ResolveDeleteAuthPath(id, baseDir string) (exact, fallback string, err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", "", fmt.Errorf("auth identifier is empty")
	}
	if filepath.IsAbs(id) {
		exact = id
	} else {
		if !filepath.IsLocal(id) || id == "." || strings.Contains(id, "\\") {
			return "", "", fmt.Errorf("invalid auth identifier %q", id)
		}
		if baseDir == "" {
			return "", "", fmt.Errorf("auth directory not configured")
		}
		exact = filepath.Join(baseDir, id)
	}
	if normalized := EnsureAuthJSONFileName(exact); normalized != exact {
		fallback = normalized
	}
	return exact, fallback, nil
}

// ExistingAuthDeletePath checks errors as well as existence before using a fallback.
func ExistingAuthDeletePath(id, baseDir string) (string, error) {
	exact, fallback, err := ResolveDeleteAuthPath(id, baseDir)
	if err != nil {
		return "", err
	}
	if _, err = os.Lstat(exact); err == nil {
		return exact, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if fallback == "" {
		return exact, nil
	}
	return fallback, nil
}

// VersionedAuthDeletePath uses the captured path even when the legacy file is absent.
func VersionedAuthDeletePath(id, baseDir string, version PersistedVersion) (string, error) {
	exact, fallback, err := ResolveDeleteAuthPath(id, baseDir)
	if err != nil {
		return "", err
	}
	expected, err := filepath.Abs(version.Path)
	if err != nil {
		return "", err
	}
	for _, candidate := range []string{exact, fallback} {
		if candidate == "" {
			continue
		}
		absolute, err := filepath.Abs(candidate)
		if err != nil {
			return "", err
		}
		if absolute == expected {
			return version.Path, nil
		}
	}
	return "", nil
}

func credentialIdentityValue(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case json.Number:
		return typed.String()
	case nil:
		return ""
	}
	valueOf := reflect.ValueOf(value)
	switch valueOf.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return fmt.Sprint(value)
	case reflect.Float32, reflect.Float64:
		if number := valueOf.Float(); number > -(1<<53) && number < 1<<53 {
			return fmt.Sprint(value)
		}
	}
	return ""
}

func persistenceMetadata(record *Auth) (map[string]any, error) {
	metadata := make(map[string]any)
	if record.Storage != nil {
		raw, err := json.Marshal(record.Storage)
		if storage, ok := record.Storage.(interface{ RawJSON() []byte }); ok {
			raw, err = storage.RawJSON(), nil
		}
		if err != nil {
			return nil, err
		}
		if len(raw) > 0 {
			metadata, err = DecodeCredentialMetadata(raw)
			if err != nil {
				return nil, err
			}
		}
	}
	maps.Copy(metadata, record.Metadata)
	if record.Provider != "" {
		metadata["type"] = record.Provider
	}
	return metadata, nil
}

// AuthFileIdentityMatches requires the same provider and rejects explicit account conflicts.
func AuthFileIdentityMatches(record *Auth, existing map[string]any, requireIdentity bool) (bool, error) {
	// Explicit metadata overrides Storage, so known conflicts need no serialization.
	storedProvider, _ := existing["type"].(string)
	providerValue, providerKnown := record.Metadata["type"]
	if record.Provider != "" {
		providerValue, providerKnown = record.Provider, true
	}
	if strings.TrimSpace(storedProvider) == "" {
		return false, nil
	}
	if providerKnown {
		provider, _ := providerValue.(string)
		if !strings.EqualFold(strings.TrimSpace(provider), strings.TrimSpace(storedProvider)) {
			return false, nil
		}
	}
	identityKeys := [...]string{
		"account_id", "account_uuid", "sub", "user_id", "uid", "user_name", "organization_uuid", "organization_id",
	}
	storedEmail := credentialIdentityValue(existing["email"])
	identityAvailable := storedEmail != ""
	for _, key := range identityKeys {
		current, previous := credentialIdentityValue(record.Metadata[key]), credentialIdentityValue(existing[key])
		if current != "" && previous != "" && current != previous {
			return false, nil
		}
		if previous != "" && (key != "organization_uuid" && key != "organization_id" || previous == record.ID && !strings.ContainsAny(
			record.ID, "/\\",
		)) {
			identityAvailable = true
		}
	}
	if requireIdentity && !identityAvailable {
		return false, nil
	}
	emailValue, emailKnown := record.Metadata["email"]
	knownEmail := credentialIdentityValue(emailValue)
	if knownEmail == "" && (emailKnown || record.Storage == nil) {
		knownEmail = record.Attributes["email"]
	}
	if knownEmail != "" && storedEmail != "" && !strings.EqualFold(knownEmail, storedEmail) {
		return false, nil
	}
	metadata, err := persistenceMetadata(record)
	if err != nil {
		return false, err
	}
	provider, _ := metadata["type"].(string)
	if strings.TrimSpace(provider) == "" || !strings.EqualFold(
		strings.TrimSpace(provider), strings.TrimSpace(storedProvider),
	) {
		return false, nil
	}
	matched := false
	for _, key := range identityKeys {
		current, previous := credentialIdentityValue(metadata[key]), credentialIdentityValue(existing[key])
		if current != "" && previous != "" {
			if current != previous {
				return false, nil
			}
			if key != "organization_uuid" && key != "organization_id" {
				matched = true
			}
		} else if current == "" && previous != "" && previous == record.ID && !strings.ContainsAny(record.ID, "/\\") {
			matched = true
		}
	}
	current, previous := credentialIdentityValue(metadata["email"]), storedEmail
	if current == "" && record.Attributes != nil {
		current = record.Attributes["email"]
	}
	if current != "" && previous != "" {
		if !strings.EqualFold(current, previous) {
			return false, nil
		}
		matched = true
	}
	return matched || !requireIdentity, nil
}

// NormalizePluginPersistFileName reuses only one verified provider/account file.
func NormalizePluginPersistFileName(authDir string, record *Auth) error {
	if record == nil {
		return fmt.Errorf("auth record is nil")
	}
	if strings.TrimSpace(record.Attributes[AttributePath]) != "" {
		return nil
	}
	name := strings.TrimSpace(record.FileName)
	explicit := name != ""
	if !explicit && (filepath.IsAbs(record.ID) || strings.ContainsAny(record.ID, "/\\")) {
		return fmt.Errorf("invalid auth file name")
	}
	if name == "" && authDir != "" {
		entries, err := os.ReadDir(authDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !strings.EqualFold(filepath.Ext(entry.Name()), ".json") {
				continue
			}
			raw, errRead := authfile.ReadTokenFile(filepath.Join(authDir, entry.Name()))
			if errRead != nil {
				return errRead
			}
			metadata, errDecode := DecodeCredentialMetadata(raw)
			if errDecode != nil {
				continue
			}
			matches, errMatch := AuthFileIdentityMatches(record, metadata, true)
			if errMatch != nil {
				return errMatch
			}
			if matches {
				if name != "" {
					return fmt.Errorf("multiple credential files match the provider and account")
				}
				name = entry.Name()
			}
		}
	}
	if name == "" {
		name = strings.TrimSpace(record.ID)
	}
	if name == "" || name == "." || name == ".." || strings.Contains(name, "\\") || strings.HasSuffix(name, "/") ||
		!explicit && (filepath.IsAbs(name) || strings.Contains(
			name, "/",
		)) || !filepath.IsAbs(name) && !filepath.IsLocal(name) {
		return fmt.Errorf("invalid auth file name")
	}
	name = EnsureAuthJSONFileName(name)
	if authDir != "" || filepath.IsAbs(name) {
		path := name
		if !filepath.IsAbs(path) {
			path = filepath.Join(authDir, path)
		}
		raw, err := authfile.ReadTokenFile(path)
		if err == nil {
			metadata, errDecode := DecodeCredentialMetadata(raw)
			if errDecode != nil {
				return errDecode
			}
			matches, errMatch := AuthFileIdentityMatches(record, metadata, false)
			if errMatch != nil {
				return errMatch
			}
			if !matches {
				return fmt.Errorf("credential file belongs to a different provider or account")
			}
			if errMerge := MergeExistingAuthMetadata(record, metadata); errMerge != nil {
				return errMerge
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	record.FileName = name
	return nil
}

// AuthFileMigration binds cleanup to the legacy contents observed before saving.
type AuthFileMigration struct {
	Version  PersistedVersion
	Metadata map[string]any
}

func LegacyAuthFileCandidatePaths(record *Auth, savedPath, baseDir, originalName string) []string {
	if !strings.EqualFold(filepath.Ext(savedPath), ".json") {
		return nil
	}
	if (originalName == "" || strings.EqualFold(filepath.Ext(originalName), ".json")) &&
		(record.ID == "" || strings.EqualFold(filepath.Ext(record.ID), ".json")) {
		return nil
	}
	var paths []string
	seen := make(map[string]bool)
	for _, name := range []string{originalName, record.ID} {
		name = strings.TrimSpace(name)
		if name == "" || strings.EqualFold(filepath.Ext(name), ".json") {
			continue
		}
		path := name
		if !filepath.IsAbs(path) {
			if baseDir == "" || !filepath.IsLocal(path) || path == "." {
				continue
			}
			path = filepath.Join(baseDir, path)
		}
		clean := filepath.Clean(path)
		if clean == filepath.Clean(savedPath) || seen[clean] {
			continue
		}
		seen[clean] = true
		paths = append(paths, path)
	}
	legacy := strings.TrimSuffix(savedPath, filepath.Ext(savedPath))
	if !seen[filepath.Clean(legacy)] {
		paths = append(paths, legacy)
	}
	return paths
}

// PrepareAuthFileMigration retains user settings from a verified legacy credential.
func PrepareAuthFileMigration(record *Auth, savedPath, baseDir, originalName string) (*AuthFileMigration, error) {
	paths := LegacyAuthFileCandidatePaths(record, savedPath, baseDir, originalName)
	if len(paths) == 0 {
		return nil, nil
	}
	var migration *AuthFileMigration
	for _, path := range paths {
		raw, err := authfile.ReadTokenFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		metadata, err := DecodeCredentialMetadata(raw)
		if err != nil {
			continue
		}
		matches, err := AuthFileIdentityMatches(record, metadata, true)
		if err != nil {
			return nil, err
		}
		if !matches {
			continue
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		if migration != nil {
			if migration.Version.Path == absolute {
				continue
			}
			return nil, fmt.Errorf("multiple legacy credential files match the provider and account")
		}
		digest, err := DigestPersistedJSON(raw)
		if err != nil {
			return nil, err
		}
		migration = &AuthFileMigration{Version: PersistedVersion{Path: absolute, SHA256: digest}, Metadata: metadata}
	}
	if migration == nil {
		return nil, nil
	}
	if err := migration.MergeMetadata(record, savedPath); err != nil {
		return nil, err
	}
	return migration, nil
}

// MergeMetadata retains canonical settings before those of the verified legacy credential.
func (migration *AuthFileMigration) MergeMetadata(record *Auth, savedPath string) error {
	if raw, errRead := authfile.ReadTokenFile(savedPath); errRead == nil {
		metadata, err := DecodeCredentialMetadata(raw)
		if err != nil {
			return err
		}
		matches, err := AuthFileIdentityMatches(record, metadata, false)
		if err != nil {
			return err
		}
		if !matches {
			return fmt.Errorf("canonical credential belongs to a different provider or account")
		}
		if err := MergeExistingAuthMetadata(record, metadata); err != nil {
			return err
		}
	} else if !errors.Is(errRead, os.ErrNotExist) {
		return errRead
	}
	return MergeExistingAuthMetadata(record, migration.Metadata)
}

type authFileCleanupContextKey struct{}
type authFileCleanup struct{ pending []func(context.Context) error }

// DeferAuthFileCleanup keeps legacy files until the caller publishes all new credentials.
func DeferAuthFileCleanup(ctx context.Context) (context.Context, func(context.Context) error) {
	if _, exists := ctx.Value(authFileCleanupContextKey{}).(*authFileCleanup); exists {
		return ctx, func(context.Context) error { return nil }
	}
	cleanup := &authFileCleanup{}
	return context.WithValue(ctx, authFileCleanupContextKey{}, cleanup), func(ctx context.Context) error {
		var result error
		for _, remove := range cleanup.pending {
			result = errors.Join(result, remove(ctx))
		}
		cleanup.pending = nil
		return result
	}
}

// FinishAuthFileMigration reports cleanup failure while retaining the new saved path.
func FinishAuthFileMigration(ctx context.Context, store VersionedStore, migration *AuthFileMigration) error {
	remove := func(ctx context.Context) error {
		deleted, err := store.DeleteIfVersion(ctx, migration.Version.Path, migration.Version)
		if err != nil {
			return fmt.Errorf("credential saved; legacy cleanup failed: %w", err)
		}
		if !deleted {
			return fmt.Errorf("credential saved; legacy credential changed before cleanup")
		}
		return nil
	}
	return FinishAuthFileCleanup(ctx, remove)
}

// FinishAuthFileCleanup defers cleanup until the enclosing publication batch succeeds.
func FinishAuthFileCleanup(ctx context.Context, remove func(context.Context) error) error {
	if cleanup, exists := ctx.Value(authFileCleanupContextKey{}).(*authFileCleanup); exists {
		cleanup.pending = append(cleanup.pending, remove)
		return nil
	}
	return remove(ctx)
}

const (
	// PersistedSHA256Attribute carries the source file digest through watcher synthesis.
	PersistedSHA256Attribute = "persisted_sha256"
	// PersistedReadAtAttribute carries the source file read time through watcher dispatch.
	PersistedReadAtAttribute = "persisted_read_at"
)

// PersistedVersion identifies the exact file content produced by Store.Save.
type PersistedVersion struct {
	Path   string
	SHA256 [sha256.Size]byte
}

// VersionedStore atomically removes a credential only while its persisted version still matches.
type VersionedStore interface {
	DeleteIfVersion(ctx context.Context, id string, version PersistedVersion) (bool, error)
}

// DigestPersistedJSON returns a whitespace-independent digest of persisted JSON.
func DigestPersistedJSON(raw []byte) ([sha256.Size]byte, error) {
	value, err := util.DecodeJSON(raw)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	canonical, err := json.Marshal(normalizeCredentialNumbers(value))
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(canonical), nil
}

// DecodeCredentialMetadata 无损解析凭证对象，保留大整数及高精度小数
func DecodeCredentialMetadata(raw []byte) (map[string]any, error) {
	value, err := util.DecodeJSON(raw)
	if err != nil {
		return nil, err
	}
	metadata, ok := value.(map[string]any)
	if !ok || metadata == nil {
		return nil, fmt.Errorf("credential JSON is not an object")
	}
	for key, item := range metadata {
		metadata[key] = normalizeCredentialNumbers(item)
	}
	return metadata, nil
}

func normalizeCredentialNumbers(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			typed[key] = normalizeCredentialNumbers(item)
		}
	case []any:
		for index, item := range typed {
			typed[index] = normalizeCredentialNumbers(item)
		}
	case json.Number:
		number, err := typed.Float64()
		if err != nil || number >= 1<<53 || number <= -(1<<53) {
			return typed
		}
		encoded, err := json.Marshal(number)
		if err == nil && util.JSONEqual([]byte(typed), encoded) {
			return number
		}
	}
	return value
}

// BindPersistedAuthDigest 保存完整文件摘要，并记录可证明的配额材料对应
// 材料无效时清除旧证明并返回错误，保留文件版本用于 CAS
func BindPersistedAuthDigest(auth *Auth, digest [sha256.Size]byte) error {
	if auth == nil {
		return fmt.Errorf("auth is nil")
	}
	attributes := maps.Clone(auth.Attributes)
	if attributes == nil {
		attributes = make(map[string]string)
	}
	value := hex.EncodeToString(digest[:])
	attributes[PersistedSHA256Attribute] = value
	auth.Attributes = attributes
	auth.quotaPersistedRevision = ""
	auth.quotaPersistedSHA256 = ""
	revision, _, err := QuotaCredentialRevisions(auth)
	if err != nil {
		return err
	}
	auth.quotaPersistedRevision = revision
	auth.quotaPersistedSHA256 = value
	return nil
}

// PrepareAuthForPersistence 准备独占保存对象，支持复制时使用独立 Storage 副本
// Manager 在提交共享 Storage 前要求 PersistenceTokenStorage，直接保存由调用方持有对象所有权
func PrepareAuthForPersistence(auth *Auth) error {
	if auth == nil {
		return nil
	}
	if storage, ok := auth.Storage.(PersistenceTokenStorage); ok {
		copyStorage := storage.CloneForPersistence()
		if copyStorage == nil {
			return fmt.Errorf("token storage %T returned a nil persistence copy", auth.Storage)
		}
		value := reflect.ValueOf(copyStorage)
		// Value-kind copies are valid; these reference kinds must also reject typed nils.
		//goland:noinspection GoSwitchMissingCasesForIotaConsts
		switch value.Kind() {
		case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
			if value.IsNil() {
				return fmt.Errorf("token storage %T returned a nil persistence copy", auth.Storage)
			}
		}
		if original := reflect.ValueOf(auth.Storage); value.Kind() == reflect.Pointer &&
			value.Type().
				Elem().
				Size() !=
				0 && original.Kind() == reflect.Pointer && value.Pointer() == original.Pointer() {
			return fmt.Errorf("token storage %T returned its shared instance as a persistence copy", auth.Storage)
		}
		auth.Storage = copyStorage
	}
	auth.Metadata = clonePersistenceMetadata(auth.Metadata)
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	NormalizeCredentialMetadata(auth.Metadata)
	auth.Metadata["disabled"] = auth.Disabled
	if setter, ok := auth.Storage.(interface{ SetMetadata(map[string]any) }); ok {
		setter.SetMetadata(auth.Metadata)
	}
	return nil
}

// clonePersistenceMetadata 复制 JSON 容器并保留别名和循环，扩展对象仍由其所有者管理
func clonePersistenceMetadata(metadata map[string]any) map[string]any {
	type containerKey struct {
		typ     reflect.Type
		pointer uintptr
		length  int
	}
	copies := make(map[containerKey]any)
	var clone func(any) any
	clone = func(value any) any {
		switch typed := value.(type) {
		case map[string]any:
			if typed == nil {
				return typed
			}
			key := containerKey{typ: reflect.TypeOf(typed), pointer: reflect.ValueOf(typed).Pointer()}
			if copied, exists := copies[key]; exists {
				return copied
			}
			copied := make(map[string]any, len(typed))
			copies[key] = copied
			for name, item := range typed {
				copied[name] = clone(item)
			}
			return copied
		case []any:
			if typed == nil {
				return typed
			}
			key := containerKey{
				typ: reflect.TypeOf(typed), pointer: reflect.ValueOf(typed).Pointer(), length: len(typed),
			}
			if copied, exists := copies[key]; exists {
				return copied
			}
			copied := make([]any, len(typed))
			copies[key] = copied
			for index, item := range typed {
				copied[index] = clone(item)
			}
			return copied
		case map[string]string:
			if typed == nil {
				return typed
			}
			key := containerKey{typ: reflect.TypeOf(typed), pointer: reflect.ValueOf(typed).Pointer()}
			if copied, exists := copies[key]; exists {
				return copied
			}
			copied := maps.Clone(typed)
			copies[key] = copied
			return copied
		case []string:
			if typed == nil {
				return typed
			}
			key := containerKey{
				typ: reflect.TypeOf(typed), pointer: reflect.ValueOf(typed).Pointer(), length: len(typed),
			}
			if copied, exists := copies[key]; exists {
				return copied
			}
			copied := append(typed[:0:0], typed...)
			copies[key] = copied
			return copied
		case []byte:
			if typed == nil {
				return typed
			}
			key := containerKey{
				typ: reflect.TypeOf(typed), pointer: reflect.ValueOf(typed).Pointer(), length: len(typed),
			}
			if copied, exists := copies[key]; exists {
				return copied
			}
			copied := append(typed[:0:0], typed...)
			copies[key] = copied
			return copied
		default:
			return value
		}
	}
	return clone(metadata).(map[string]any)
}

type persistedVersionCaptureContextKey struct{}

type persistedVersionCapture struct {
	version PersistedVersion
	err     error
}

// RecordPersistedAuthVersion 在 Store 的保存锁内记录本次实际文件内容，供 Manager 校验后续更新
// Store 应在成功提交后、Save 返回前调用，独立保存不会创建额外的版本读取
func RecordPersistedAuthVersion(ctx context.Context, path string) {
	if ctx == nil {
		return
	}
	capture, _ := ctx.Value(persistedVersionCaptureContextKey{}).(*persistedVersionCapture)
	if capture == nil {
		return
	}
	capture.version, capture.err = ReadPersistedVersion(path)
	capture.version.Path = path
}

// PersistedVersionForAuth identifies the content Store.Save was asked to persist.
func PersistedVersionForAuth(path string, auth *Auth) (PersistedVersion, error) {
	if auth == nil {
		return PersistedVersion{}, fmt.Errorf("auth is nil")
	}
	var (
		raw []byte
		err error
	)
	if storage, ok := auth.Storage.(interface{ RawJSON() []byte }); ok {
		raw = storage.RawJSON()
	}
	if len(raw) == 0 && auth.Storage != nil {
		storageRaw, errMarshal := json.Marshal(auth.Storage)
		if errMarshal != nil {
			err = errMarshal
		} else {
			merged, errUnmarshal := DecodeCredentialMetadata(storageRaw)
			if errUnmarshal != nil {
				err = errUnmarshal
			} else {
				maps.Copy(merged, auth.Metadata)
				raw, err = json.Marshal(merged)
			}
		}
	}
	if len(raw) == 0 && err == nil {
		raw, err = json.Marshal(auth.Metadata)
	}
	if err != nil {
		return PersistedVersion{}, err
	}
	digest, err := DigestPersistedJSON(raw)
	if err != nil {
		return PersistedVersion{}, err
	}
	return PersistedVersion{Path: path, SHA256: digest}, nil
}

// ReadPersistedVersion reads the exact file content currently stored at path.
func ReadPersistedVersion(path string) (PersistedVersion, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return PersistedVersion{}, err
	}
	digest, err := DigestPersistedJSON(raw)
	if err != nil {
		return PersistedVersion{}, err
	}
	return PersistedVersion{Path: path, SHA256: digest}, nil
}

// CapturedPersistedFile holds an expected credential version outside its live path
// until the caller either commits the deletion or restores it without replacing a
// concurrently created newer file.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
type CapturedPersistedFile struct {
	path     string
	tempPath string
	active   bool
}

// CaptureFileIfVersion atomically moves the current path aside and verifies its
// digest before any remote deletion starts. A missing path is already deleted and
// therefore matches the requested removal.
func CaptureFileIfVersion(
	path string,
	version PersistedVersion,
) (*CapturedPersistedFile, bool, error) {
	if filepath.Clean(path) != filepath.Clean(version.Path) {
		return nil, false, nil
	}
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, ".auth-delete-*")
	if err != nil {
		return nil, false, fmt.Errorf("create versioned delete placeholder: %w", err)
	}
	tempPath := temp.Name()
	if errClose := temp.Close(); errClose != nil {
		_ = os.Remove(tempPath)
		return nil, false, fmt.Errorf("close versioned delete placeholder: %w", errClose)
	}
	if errRemove := os.Remove(tempPath); errRemove != nil {
		return nil, false, fmt.Errorf("remove versioned delete placeholder: %w", errRemove)
	}
	if errRename := os.Rename(path, tempPath); errRename != nil {
		if errors.Is(errRename, os.ErrNotExist) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("capture persisted credential version: %w", errRename)
	}
	captured := &CapturedPersistedFile{path: path, tempPath: tempPath, active: true}
	persisted, errRead := ReadPersistedVersion(tempPath)
	if errRead != nil {
		return nil, false, errors.Join(errRead, captured.Rollback())
	}
	if persisted.SHA256 != version.SHA256 {
		return nil, false, captured.Rollback()
	}
	return captured, true, nil
}

// Commit permanently removes the captured credential version.
func (c *CapturedPersistedFile) Commit() error {
	if c == nil || !c.active {
		return nil
	}
	if errRemove := os.Remove(c.tempPath); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
		return fmt.Errorf("remove matched credential version: %w", errRemove)
	}
	c.active = false
	return nil
}

// Rollback restores the captured credential only when its live path is still
// absent. A concurrently created replacement is preserved.
func (c *CapturedPersistedFile) Rollback() error {
	if c == nil || !c.active {
		return nil
	}
	if errRestore := restoreCapturedFile(c.path, c.tempPath); errRestore != nil {
		return errRestore
	}
	c.active = false
	return nil
}

// RemoveFileIfVersion removes only the captured matching version. A concurrently
// created newer path is never removed or overwritten.
func RemoveFileIfVersion(path string, version PersistedVersion) (bool, error) {
	captured, matched, errCapture := CaptureFileIfVersion(path, version)
	if errCapture != nil || !matched {
		return false, errCapture
	}
	if errCommit := captured.Commit(); errCommit != nil {
		return false, errCommit
	}
	return true, nil
}

func restoreCapturedFile(path, tempPath string) error {
	if errLink := os.Link(tempPath, path); errLink == nil {
		return os.Remove(tempPath)
	} else if errors.Is(errLink, os.ErrExist) {
		return os.Remove(tempPath)
	} else if _, errStat := os.Lstat(path); errStat == nil {
		return os.Remove(tempPath)
	} else if !errors.Is(errStat, os.ErrNotExist) {
		return errors.Join(errLink, errStat)
	} else {
		return fmt.Errorf("restore captured credential without replacement: %w", errLink)
	}
}
