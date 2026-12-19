package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	internalauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/kimi"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

// AttributePluginOwned marks parsed plugin credentials, including a single non-virtual result.
const AttributePluginOwned = "plugin_owned"

type PluginAuthParser interface {
	ParseAuth(context.Context, pluginapi.AuthParseRequest) (*cliproxyauth.Auth, bool, error)
}

// PluginMultiAuthParser expands one source into multiple plugin runtime auths.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
type PluginMultiAuthParser interface {
	ParseAuths(context.Context, pluginapi.AuthParseRequest) ([]*cliproxyauth.Auth, bool, error)
}

type pluginAuthParserHolder struct {
	parser PluginAuthParser
}

type pluginAuthParserContextKey struct{}

var pluginAuthParserValue atomic.Value

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func RegisterPluginAuthParser(parser PluginAuthParser) {
	pluginAuthParserValue.Store(pluginAuthParserHolder{parser: parser})
}

func currentPluginAuthParser() PluginAuthParser {
	value := pluginAuthParserValue.Load()
	if value == nil {
		return nil
	}
	holder, ok := value.(pluginAuthParserHolder)
	if !ok {
		return nil
	}
	return holder.parser
}

func WithPluginAuthParser(ctx context.Context, parser PluginAuthParser) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, pluginAuthParserContextKey{}, pluginAuthParserHolder{parser: parser})
}

func pluginAuthParserForContext(ctx context.Context) PluginAuthParser {
	if ctx != nil {
		if holder, ok := ctx.Value(pluginAuthParserContextKey{}).(pluginAuthParserHolder); ok {
			return holder.parser
		}
	}
	return currentPluginAuthParser()
}

// ApplyFileAuthKind keeps a parser's explicit classification and inherits missing file metadata.
func ApplyFileAuthKind(a *cliproxyauth.Auth, fileMeta map[string]any) {
	if a == nil {
		return
	}
	const key = cliproxyauth.AttributeAuthKind
	if kind, _ := fileMeta[key].(string); strings.TrimSpace(kind) != "" {
		if existing, _ := a.Metadata[key].(string); strings.TrimSpace(existing) == "" {
			if a.Metadata == nil {
				a.Metadata = make(map[string]any)
			}
			a.Metadata[key] = kind
		}
	}
	if a.Attributes == nil {
		a.Attributes = make(map[string]string)
	}
	if raw := strings.TrimSpace(a.Attributes[key]); raw != "" &&
		(&cliproxyauth.Auth{Attributes: map[string]string{key: raw}}).AuthKind() == "" {
		return
	}
	// Legacy iFlow logins carry a derived API key alongside the renewable grant.
	if strings.EqualFold(a.Provider, "iflow") && strings.TrimSpace(a.Attributes[key]) == "" {
		declared, _ := a.Metadata[key].(string)
		refresh, _ := a.Metadata["refresh_token"].(string)
		if strings.TrimSpace(declared) == "" && strings.TrimSpace(refresh) != "" {
			a.Attributes[key] = cliproxyauth.AuthKindOAuth
			return
		}
	}
	kind := a.AuthKind()
	if kind == "" {
		kind = cliproxyauth.AuthKindOAuth
	}
	a.Attributes[key] = kind
}

// ParseCredentialBool accepts JSON booleans and their string forms in credential files.
func ParseCredentialBool(value any) (bool, bool) {
	switch v := value.(type) {
	case bool:
		return v, true
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(v))
		return parsed, err == nil
	}
	return false, false
}

func applyFileTransport(a *cliproxyauth.Auth, metadata map[string]any) {
	for _, key := range []string{"websockets", "using_api", "http_to_websockets"} {
		if key == "http_to_websockets" && (!strings.EqualFold(a.Provider, "codex") ||
			a.AuthKind() != cliproxyauth.AuthKindOAuth) {
			continue
		}
		if enabled, ok := ParseCredentialBool(metadata[key]); ok {
			a.Attributes[key] = strconv.FormatBool(enabled)
		} else if a.Attributes[AttributePluginOwned] != "true" {
			delete(a.Attributes, key)
		}
	}
}

func applyFileProvider(a *cliproxyauth.Auth) {
	switch strings.ToLower(strings.TrimSpace(a.Provider)) {
	case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
		domain := kimi.ResolveKimiDomainFromAuth(a)
		a.Provider = "kimi"
		if domain == kimi.AIDomain {
			a.Provider = "kimi-ai"
		}
		a.Attributes["domain"] = domain
		base, _ := a.Metadata["base_url"].(string)
		if base = strings.TrimSpace(base); base == "" {
			base = kimi.ResolveKimiAPIBaseURL(domain)
		}
		a.Attributes["base_url"] = base
	case "codex":
		plan, _ := a.Metadata["plan_type"].(string)
		if plan = strings.TrimSpace(plan); plan == "" {
			plan = codex.DefaultPlanType
			if token, _ := a.Metadata["id_token"].(string); strings.TrimSpace(token) != "" {
				if claims, err := codex.ParseJWTToken(token); err == nil {
					plan = claims.GetPlanType()
				}
			}
		}
		a.Attributes["plan_type"] = plan
	case "copilot":
		if a.Label == "" || a.Label == a.Provider {
			if user, _ := a.Metadata["username"].(string); strings.TrimSpace(user) != "" {
				a.Label = strings.TrimSpace(user)
			}
		}
	}
}

// ApplyFileRouting restores native credential routing from a normalized file or store mirror.
func ApplyFileRouting(a *cliproxyauth.Auth) error {
	if a == nil {
		return errors.New("missing file credential")
	}
	ApplyFileAuthKind(a, a.Metadata)
	applyFileProvider(a)
	applyFileTransport(a, a.Metadata)
	proxy, _ := a.Metadata["proxy_url"].(string)
	a.ProxyURL = strings.TrimSpace(proxy)
	prefix, _ := a.Metadata["prefix"].(string)
	a.Prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if strings.Contains(a.Prefix, "/") {
		a.Prefix = ""
	}
	if err := cliproxyauth.ApplyCustomHeadersFromMetadata(a); err != nil {
		return err
	}
	if err := cliproxyauth.ApplyAuthWeightMetadata(a, a.Metadata); err != nil {
		return err
	}
	cliproxyauth.ApplyAuthPriorityMetadata(a, a.Metadata)
	if err := cliproxyauth.ApplyClaudeFingerprintProfileMetadata(a, a.Metadata); err != nil {
		return err
	}
	aliases, err := cliproxyauth.OAuthModelAliasesFromMetadata(a.Metadata)
	if err != nil {
		return err
	}
	return cliproxyauth.SetOAuthModelAliasesAttribute(a, aliases)
}

// ParsePluginAuthFiles applies the registered plugin parser to file-backed auth material.
func ParsePluginAuthFiles(
	ctx context.Context,
	provider,
	path,
	fileName string,
	data []byte,
) ([]*cliproxyauth.Auth, bool, error) {
	parser := pluginAuthParserForContext(ctx)
	if parser == nil {
		return nil, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	metadata, errUnmarshal := cliproxyauth.DecodeCredentialMetadata(data)
	if errUnmarshal != nil {
		return nil, true, fmt.Errorf("parse plugin auth metadata: %w", errUnmarshal)
	}
	cliproxyauth.NormalizeCredentialMetadata(metadata)
	if errWeight := cliproxyauth.ValidateAuthWeight(&cliproxyauth.Auth{Metadata: metadata}); errWeight != nil {
		return nil, true, errWeight
	}
	aliases, errAliases := cliproxyauth.OAuthModelAliasesFromMetadata(metadata)
	if errAliases != nil {
		return nil, true, errAliases
	}
	auths, handled, errParse := parsePluginAuthFile(
		ctx,
		parser,
		pluginapi.AuthParseRequest{
			Provider: strings.TrimSpace(provider),
			Path:     path,
			FileName: fileName,
			RawJSON:  data,
		},
	)
	if errParse != nil || !handled {
		return auths, handled, errParse
	}
	single := len(auths) == 1
	auths = compactPluginAuths(auths)
	if len(auths) == 0 {
		return nil, true, nil
	}
	persistedDigest, errDigest := cliproxyauth.DigestPersistedJSON(data)
	if errDigest != nil {
		return nil, true, errDigest
	}
	path = strings.TrimSpace(path)
	disabled, _ := metadata["disabled"].(bool)
	seenIDs := make(map[string]struct{}, len(auths))
	for index, auth := range auths {
		cliproxyauth.NormalizeCredentialMetadata(auth.Metadata)
		if strings.TrimSpace(auth.ID) == "" {
			return nil, true, fmt.Errorf("plugin auth parser returned an auth without an id")
		}
		if _, exists := seenIDs[auth.ID]; exists {
			return nil, true, fmt.Errorf("plugin auth parser returned duplicate auth id %q", auth.ID)
		}
		seenIDs[auth.ID] = struct{}{}
		if len(auths) > 1 {
			cliproxyauth.MarkPluginVirtualAuth(auth, path, index)
		} else if single && auth.Storage == nil {
			// A metadata-only parser may omit file fields that must survive a later PATCH.
			combined := maps.Clone(metadata)
			maps.Copy(combined, auth.Metadata)
			auth.Metadata = combined
		}
		ApplyFileAuthKind(auth, metadata)
		auth.Attributes[AttributePluginOwned] = "true"
		applyFileTransport(auth, metadata)
		cliproxyauth.SavePluginOAuthModelAliasDefaults(auth)
		if raw, specified := metadata["model_aliases"]; specified {
			if err := cliproxyauth.SetOAuthModelAliasesAttribute(auth, aliases); err != nil {
				return nil, true, err
			}
			if auth.Metadata == nil {
				auth.Metadata = make(map[string]any)
			}
			auth.Metadata["model_aliases"] = raw
		}
		if path != "" {
			auth.Attributes[cliproxyauth.AttributePath] = path
			auth.Attributes[cliproxyauth.AttributeSource] = path
			auth.Attributes[cliproxyauth.AttributeSourceBackend] = cliproxyauth.AuthSourceFile
		}
		if disabled {
			auth.Disabled = true
			auth.Status = cliproxyauth.StatusDisabled
			if auth.Metadata == nil {
				auth.Metadata = make(map[string]any)
			}
			auth.Metadata["disabled"] = true
		}
		if proxyURL, ok := metadata["proxy_url"].(string); ok && strings.TrimSpace(auth.ProxyURL) == "" {
			auth.ProxyURL = strings.TrimSpace(proxyURL)
		}
		if prefix, ok := metadata["prefix"].(string); ok && strings.TrimSpace(auth.Prefix) == "" {
			auth.Prefix = strings.Trim(strings.TrimSpace(prefix), "/")
		}
		if errHeaders := cliproxyauth.ApplyCustomHeadersFromMetadata(auth); errHeaders != nil {
			return nil, true, errHeaders
		}
		if errWeight := cliproxyauth.ApplyAuthWeightMetadata(auth, metadata); errWeight != nil {
			return nil, true, errWeight
		}
		cliproxyauth.ApplyAuthPriorityMetadata(auth, metadata)
		if _, inherited := auth.Attributes[cliproxyauth.AttributeFilePriority]; inherited {
			if setter, ok := auth.Storage.(interface{ SetMetadata(map[string]any) }); ok {
				setter.SetMetadata(auth.Metadata)
			}
		}
		if errProfile := cliproxyauth.ApplyClaudeFingerprintProfileMetadata(auth, metadata); errProfile != nil {
			return nil, true, errProfile
		}
		if errBind := cliproxyauth.BindPersistedAuthDigest(auth, persistedDigest); errBind != nil {
			log.WithError(errBind).Warn("auth file: quota material proof unavailable")
		}
	}
	return auths, true, nil
}

// ParsePluginAuthFile preserves the legacy single-auth parser contract.
func ParsePluginAuthFile(
	ctx context.Context,
	provider,
	path,
	fileName string,
	data []byte,
) (*cliproxyauth.Auth, bool, error) {
	auths, handled, errParse := ParsePluginAuthFiles(ctx, provider, path, fileName, data)
	if errParse != nil || !handled || len(auths) == 0 {
		return nil, handled, errParse
	}
	return auths[0], true, nil
}

func parsePluginAuthFile(
	ctx context.Context,
	parser PluginAuthParser,
	req pluginapi.AuthParseRequest,
) ([]*cliproxyauth.Auth, bool, error) {
	if multiParser, ok := parser.(PluginMultiAuthParser); ok {
		return multiParser.ParseAuths(ctx, req)
	}
	auth, handled, errParse := parser.ParseAuth(ctx, req)
	if errParse != nil || !handled || auth == nil {
		return nil, handled, errParse
	}
	return []*cliproxyauth.Auth{auth}, true, nil
}

func compactPluginAuths(auths []*cliproxyauth.Auth) []*cliproxyauth.Auth {
	if len(auths) == 0 {
		return nil
	}
	out := auths[:0]
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		if errWeight := cliproxyauth.ValidateAuthWeight(auth); errWeight != nil {
			continue
		}
		out = append(out, auth)
	}
	return out
}

// FileTokenStore persists token records and auth metadata using the filesystem as backing storage.
type FileTokenStore struct {
	mu      sync.Mutex
	dirLock sync.RWMutex
	baseDir string
}

// NewFileTokenStore creates a token store that saves credentials to disk through the
// TokenStorage implementation embedded in the token record.
func NewFileTokenStore() *FileTokenStore {
	return &FileTokenStore{}
}

// SetBaseDir updates the default directory used for auth JSON persistence when no explicit path is provided.
func (s *FileTokenStore) SetBaseDir(dir string) {
	s.dirLock.Lock()
	s.baseDir = strings.TrimSpace(dir)
	s.dirLock.Unlock()
}

// Save persists token storage and metadata to the resolved auth file path.
func (s *FileTokenStore) Save(ctx context.Context, auth *cliproxyauth.Auth) (string, error) {
	return s.saveWithBaseDir(ctx, s.baseDirSnapshot(), auth)
}

// SaveWithBaseDir persists an auth record using an operation-scoped base directory.
func (s *FileTokenStore) SaveWithBaseDir(
	ctx context.Context,
	baseDir string,
	auth *cliproxyauth.Auth,
) (string, error) {
	return s.saveWithBaseDir(ctx, strings.TrimSpace(baseDir), auth)
}

func (s *FileTokenStore) saveWithBaseDir(
	ctx context.Context,
	baseDir string,
	auth *cliproxyauth.Auth,
) (savedPath string, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var migration *cliproxyauth.AuthFileMigration
	defer func() {
		if err == nil && savedPath != "" && migration != nil {
			err = cliproxyauth.FinishAuthFileMigration(ctx, s, migration)
		}
	}()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if auth == nil {
		return "", fmt.Errorf("auth filestore: auth is nil")
	}
	if errWeight := cliproxyauth.ValidateAuthWeight(auth); errWeight != nil {
		return "", errWeight
	}

	path, err := s.resolveAuthPath(auth, baseDir)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("auth filestore: missing file path attribute for %s", auth.ID)
	}
	defer func() {
		var publication *internalauth.TokenFilePublicationError
		if errors.As(err, &publication) && filepath.Clean(publication.Path) == filepath.Clean(path) {
			err = errors.Join(cliproxyauth.ErrAuthDurableStateUncertain, err)
		}
	}()
	if cliproxyauth.IsPluginVirtualAuth(auth) {
		return path, nil
	}

	disabledUpdate := auth.Disabled && !cliproxyauth.HasAuthCreationIntent(ctx)
	if disabledUpdate {
		if _, errStat := os.Lstat(filepath.Dir(path)); errors.Is(errStat, os.ErrNotExist) {
			return "", nil
		} else if errStat != nil {
			return "", fmt.Errorf("auth filestore: stat disabled credential: %w", errStat)
		}
	}
	_, unlockFile, errLock := internalauth.LockTokenFile(ctx, path)
	if errLock != nil {
		return "", errLock
	}
	defer unlockFile()
	s.mu.Lock()
	defer s.mu.Unlock()
	migration, err = cliproxyauth.PrepareAuthFileMigration(auth, path, baseDir, auth.FileName)
	if err != nil {
		return "", err
	}
	if disabledUpdate && migration == nil {
		if _, errStat := os.Lstat(path); errors.Is(errStat, os.ErrNotExist) {
			return "", nil
		} else if errStat != nil {
			return "", fmt.Errorf("auth filestore: stat disabled credential: %w", errStat)
		}
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}
	root, errRoot := internalauth.OpenTokenDirectory(filepath.Dir(path))
	if errRoot != nil {
		return "", fmt.Errorf("auth filestore: secure dir failed: %w", errRoot)
	}
	if errCloseRoot := root.Close(); errCloseRoot != nil {
		return "", fmt.Errorf("auth filestore: close dir root failed: %w", errCloseRoot)
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}

	if errPrepare := cliproxyauth.PrepareAuthForPersistence(auth); errPrepare != nil {
		return "", errPrepare
	}
	switch {
	case auth.Storage != nil:
		if err = ctx.Err(); err != nil {
			return "", err
		}
		if err = internalauth.PublishTokenFile(path, auth.Storage.SaveTokenToFile); err != nil {
			return "", err
		}
	case auth.Metadata != nil:
		auth.Metadata["disabled"] = auth.Disabled
		raw, errMarshal := json.Marshal(auth.Metadata)
		if errMarshal != nil {
			return "", fmt.Errorf("auth filestore: marshal metadata failed: %w", errMarshal)
		}
		if err = ctx.Err(); err != nil {
			return "", err
		}
		if existing, errRead := internalauth.ReadTokenFile(path); errRead == nil {
			if err = ctx.Err(); err != nil {
				return "", err
			}
			if util.JSONEqual(existing, raw) {
				if errSecure := internalauth.SecureTokenFile(path); errSecure != nil {
					return "", fmt.Errorf("auth filestore: secure existing file failed: %w", errSecure)
				}
				break
			}
			if errWrite := internalauth.WriteTokenFileAtomic(path, raw); errWrite != nil {
				return "", fmt.Errorf("auth filestore: write existing failed: %w", errWrite)
			}
			break
		} else if !os.IsNotExist(errRead) {
			return "", fmt.Errorf("auth filestore: read existing failed: %w", errRead)
		}
		if err = ctx.Err(); err != nil {
			return "", err
		}
		if errWrite := internalauth.WriteTokenFileAtomic(path, raw); errWrite != nil {
			return "", fmt.Errorf("auth filestore: write file failed: %w", errWrite)
		}
	default:
		return "", fmt.Errorf("auth filestore: nothing to persist for %s", auth.ID)
	}

	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes[cliproxyauth.AttributePath] = path
	auth.Attributes[cliproxyauth.AttributeSource] = path
	auth.Attributes[cliproxyauth.AttributeSourceBackend] = cliproxyauth.AuthSourceFile

	auth.FileName = cliproxyauth.ResolvePersistedAuthFileName(path, baseDir)
	cliproxyauth.RecordPersistedAuthVersion(ctx, path)

	return path, nil
}

// ValidateCodexFileRenewalPath restricts local renewal to the store's credential directory.
func (s *FileTokenStore) ValidateCodexFileRenewalPath(path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	base := s.baseDirSnapshot()
	if base == "" {
		base = filepath.Dir(path)
	}
	absolute, err := filepath.Abs(base)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(absolute, path)
	if err != nil || !filepath.IsLocal(rel) || !strings.EqualFold(filepath.Ext(path), ".json") {
		return fmt.Errorf("the Codex renewal requires a file in the credential directory")
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if same, errRel := filepath.Rel(path, canonical); errRel != nil || same != "." {
		return fmt.Errorf("the Codex renewal credential path is redirected")
	}
	return nil
}

// PrepareCodexFileRenewal builds a candidate from the locked file, retaining disk-owned fields.
func (s *FileTokenStore) PrepareCodexFileRenewal(raw []byte, before, after *cliproxyauth.Auth) (
	[]byte,
	*cliproxyauth.Auth,
	error,
) {
	disk, err := cliproxyauth.DecodeCredentialMetadata(raw)
	if err != nil {
		return nil, nil, err
	}
	classification := maps.Clone(disk)
	cliproxyauth.NormalizeCredentialMetadata(classification)
	if before == nil || after == nil || before.AuthKind() == cliproxyauth.AuthKindAPIKey ||
		after.AuthKind() == cliproxyauth.AuthKindAPIKey ||
		(&cliproxyauth.Auth{Provider: "codex", Metadata: classification}).AuthKind() != cliproxyauth.AuthKindOAuth ||
		!codex.ApplyFileRenewal(disk, before.Metadata, after.Metadata) {
		return nil, nil, cliproxyauth.ErrAuthGenerationConflict
	}
	candidate, err := json.Marshal(disk)
	if err != nil {
		return nil, nil, err
	}
	next := after.Clone()
	next.Metadata = disk
	cliproxyauth.NormalizeCredentialMetadata(next.Metadata)
	// Loaded Codex credentials use the file metadata, including fields removed by a concurrent writer.
	next.Storage = nil
	oldDisabled, _ := before.Metadata["disabled"].(bool)
	if disabled, _ := disk["disabled"].(bool); disabled != oldDisabled {
		next.Disabled = disabled
		if disabled {
			next.Status = cliproxyauth.StatusDisabled
		} else if next.Status == cliproxyauth.StatusDisabled {
			next.Status = cliproxyauth.StatusActive
		}
	}
	oldProxy, _ := before.Metadata["proxy_url"].(string)
	if proxy, _ := disk["proxy_url"].(string); proxy != oldProxy {
		next.ProxyURL = strings.TrimSpace(proxy)
	}
	oldPrefix, _ := before.Metadata["prefix"].(string)
	if prefix, _ := disk["prefix"].(string); prefix != oldPrefix {
		next.Prefix = strings.Trim(strings.TrimSpace(prefix), "/")
		if strings.Contains(next.Prefix, "/") {
			next.Prefix = ""
		}
	}
	if next.Attributes == nil {
		next.Attributes = make(map[string]string)
	}
	applyFileTransport(next, disk)
	if !maps.Equal(
		cliproxyauth.ExtractCustomHeadersFromMetadata(before.Metadata),
		cliproxyauth.ExtractCustomHeadersFromMetadata(disk),
	) {
		for key := range next.Attributes {
			if strings.HasPrefix(key, "header:") {
				delete(next.Attributes, key)
			}
		}
		if err = cliproxyauth.ApplyCustomHeadersFromMetadata(next); err != nil {
			return nil, nil, err
		}
	}
	if _, configured := before.Metadata[cliproxyauth.AttributeWeight]; configured {
		delete(next.Attributes, cliproxyauth.AttributeWeight)
	}
	if err = cliproxyauth.ApplyAuthWeightMetadata(next, disk); err != nil {
		return nil, nil, err
	}
	if next.Attributes[cliproxyauth.AttributeFilePriority] != "" {
		delete(next.Attributes, "priority")
	}
	cliproxyauth.ApplyAuthPriorityMetadata(next, disk)
	if _, added := disk["model_aliases"]; added || before.Metadata["model_aliases"] != nil {
		aliases, err := cliproxyauth.OAuthModelAliasesFromMetadata(disk)
		if err != nil {
			return nil, nil, err
		}
		if err = cliproxyauth.SetOAuthModelAliasesAttribute(next, aliases); err != nil {
			return nil, nil, err
		}
	}
	if email, _ := disk["email"].(string); email != "" {
		next.Attributes["email"] = email
	} else if before.Metadata["email"] != nil {
		delete(next.Attributes, "email")
	}
	applyFileProvider(next)
	return candidate, next, nil
}

// List enumerates all auth JSON files under the configured directory.
func (s *FileTokenStore) List(ctx context.Context) ([]*cliproxyauth.Auth, error) {
	dir := s.baseDirSnapshot()
	if dir == "" {
		return nil, fmt.Errorf("auth filestore: directory not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	entries := make([]*cliproxyauth.Auth, 0)
	err := filepath.WalkDir(
		dir, func(path string, d fs.DirEntry, walkErr error) error {
			if errCtx := ctx.Err(); errCtx != nil {
				return errCtx
			}
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(strings.ToLower(d.Name()), ".json") {
				return nil
			}
			auths, errRead := s.readAuthFiles(ctx, path, dir)
			if errRead != nil {
				if errCtx := ctx.Err(); errCtx != nil {
					return errCtx
				}
				log.WithError(errRead).Warnf("auth filestore: skip auth %s", path)
				return nil
			}
			entries = append(entries, auths...)
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// DeleteIfVersion removes the auth file only while its exact persisted content matches.
func (s *FileTokenStore) DeleteIfVersion(
	ctx context.Context,
	id string,
	version cliproxyauth.PersistedVersion,
) (bool, error) {
	return s.deleteFile(ctx, id, &version)
}

// Delete removes the auth file.
func (s *FileTokenStore) Delete(ctx context.Context, id string) error {
	_, err := s.deleteFile(ctx, id, nil)
	return err
}

func (s *FileTokenStore) deleteFile(ctx context.Context, id string, version *cliproxyauth.PersistedVersion) (
	bool,
	error,
) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, fmt.Errorf("auth filestore: id is empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var path string
	var err error
	if strings.ContainsRune(id, os.PathSeparator) {
		id, err = filepath.Abs(id)
		if err != nil {
			return false, err
		}
	}
	if version != nil {
		path, err = cliproxyauth.VersionedAuthDeletePath(id, s.baseDirSnapshot(), *version)
	} else {
		path, err = s.resolveDeletePath(id)
	}
	if err != nil || path == "" {
		return false, err
	}
	if _, err = os.Lstat(filepath.Dir(path)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, err
	}
	_, unlockFile, err := internalauth.LockTokenFile(ctx, path)
	if err != nil {
		return false, err
	}
	defer unlockFile()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = ctx.Err(); err != nil {
		return false, err
	}
	if version != nil {
		info, errStat := os.Lstat(path)
		if errors.Is(errStat, os.ErrNotExist) {
			return true, nil
		}
		if errStat != nil {
			return false, errStat
		}
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("auth filestore: credential is not a regular file")
		}
		return cliproxyauth.RemoveFileIfVersion(path, *version)
	}
	if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("auth filestore: delete failed: %w", err)
	}
	return true, nil
}

func (s *FileTokenStore) resolveDeletePath(id string) (string, error) {
	return cliproxyauth.ExistingAuthDeletePath(id, s.baseDirSnapshot())
}

func readAuthFileData(ctx context.Context, path string) ([]byte, map[string]any, error) {
	if errCtx := ctx.Err(); errCtx != nil {
		return nil, nil, errCtx
	}
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		return nil, nil, fmt.Errorf("read file: %w", errRead)
	}
	if len(data) == 0 {
		return nil, nil, nil
	}
	metadata, errJSON := cliproxyauth.DecodeCredentialMetadata(data)
	if errJSON != nil {
		return nil, nil, fmt.Errorf("unmarshal auth json: %w", errJSON)
	}
	cliproxyauth.NormalizeCredentialMetadata(metadata)
	return data, metadata, nil
}

func (s *FileTokenStore) readAuthFiles(ctx context.Context, path, baseDir string) ([]*cliproxyauth.Auth, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	data, metadata, err := readAuthFileData(ctx, path)
	if err != nil || len(data) == 0 {
		return nil, err
	}
	provider, _ := metadata["type"].(string)
	info, errStat := os.Stat(path)
	if errStat != nil {
		return nil, fmt.Errorf("stat file: %w", errStat)
	}
	auths, handled, errParse := ParsePluginAuthFiles(ctx, provider, path, s.idFor(path, baseDir), data)
	if errParse != nil {
		return nil, errParse
	}
	if handled {
		for _, auth := range auths {
			auth.CreatedAt = info.ModTime()
			auth.UpdatedAt = info.ModTime()
		}
		return auths, nil
	}
	auth, errBuiltIn := s.readAuthFile(WithPluginAuthParser(ctx, nil), path, baseDir)
	if errBuiltIn != nil || auth == nil {
		return nil, errBuiltIn
	}
	return []*cliproxyauth.Auth{auth}, nil
}

func (s *FileTokenStore) readAuthFile(ctx context.Context, path, baseDir string) (*cliproxyauth.Auth, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	data, metadata, err := readAuthFileData(ctx, path)
	if err != nil || len(data) == 0 {
		return nil, err
	}
	if errWeight := cliproxyauth.ValidateAuthWeight(&cliproxyauth.Auth{Metadata: metadata}); errWeight != nil {
		return nil, errWeight
	}
	provider, _ := metadata["type"].(string)
	provider = strings.TrimSpace(provider)
	info, errStat := os.Stat(path)
	if errStat != nil {
		return nil, fmt.Errorf("stat file: %w", errStat)
	}
	pluginAuth, handled, errParse := ParsePluginAuthFile(
		ctx,
		provider,
		path,
		s.idFor(path, baseDir),
		data,
	)
	if errParse != nil {
		return nil, errParse
	}
	if handled {
		if pluginAuth == nil {
			return nil, nil
		}
		pluginAuth.CreatedAt = info.ModTime()
		pluginAuth.UpdatedAt = info.ModTime()
		return pluginAuth, nil
	}
	if provider == "" {
		provider = "unknown"
	}
	id := s.idFor(path, baseDir)
	disabled, _ := metadata["disabled"].(bool)
	status := cliproxyauth.StatusActive
	if disabled {
		status = cliproxyauth.StatusDisabled
	}
	auth := &cliproxyauth.Auth{
		ID:               id,
		Provider:         provider,
		FileName:         id,
		Label:            s.labelFor(metadata),
		Status:           status,
		Disabled:         disabled,
		Attributes:       map[string]string{"path": path},
		Metadata:         metadata,
		CreatedAt:        info.ModTime(),
		UpdatedAt:        info.ModTime(),
		LastRefreshedAt:  time.Time{},
		NextRefreshAfter: time.Time{},
	}
	if err := ApplyFileRouting(auth); err != nil {
		return nil, err
	}
	if email, ok := metadata["email"].(string); ok && email != "" {
		auth.Attributes["email"] = email
	}
	digest, errDigest := cliproxyauth.DigestPersistedJSON(data)
	if errDigest != nil {
		return nil, errDigest
	}
	if errBind := cliproxyauth.BindPersistedAuthDigest(auth, digest); errBind != nil {
		log.WithError(errBind).Warn("auth file: quota material proof unavailable")
	}
	return auth, nil
}

func (s *FileTokenStore) idFor(path, baseDir string) string {
	return internalauth.FileAuthID(path, baseDir)
}

func (s *FileTokenStore) resolveAuthPath(auth *cliproxyauth.Auth, baseDir string) (string, error) {
	if auth == nil {
		return "", fmt.Errorf("auth filestore: auth is nil")
	}
	if auth.Attributes != nil {
		if p := strings.TrimSpace(auth.Attributes["path"]); p != "" {
			return p, nil
		}
	}
	if strings.TrimSpace(auth.FileName) != "" {
		fileName := cliproxyauth.EnsureAuthJSONFileName(auth.FileName)
		if fileName == "" {
			return "", fmt.Errorf("auth filestore: invalid file name")
		}
		if filepath.IsAbs(fileName) {
			return fileName, nil
		}
		if !filepath.IsLocal(fileName) || strings.Contains(fileName, "\\") {
			return "", fmt.Errorf("auth filestore: invalid file name")
		}
		if baseDir != "" {
			return filepath.Join(baseDir, fileName), nil
		}
		return fileName, nil
	}
	id := cliproxyauth.EnsureAuthJSONFileName(auth.ID)
	if id == "" {
		return "", fmt.Errorf("auth filestore: missing id")
	}
	if filepath.IsAbs(id) {
		return id, nil
	}
	if !filepath.IsLocal(id) || strings.Contains(id, "\\") {
		return "", fmt.Errorf("auth filestore: invalid id")
	}
	if baseDir == "" {
		return "", fmt.Errorf("auth filestore: directory not configured")
	}
	return filepath.Join(baseDir, id), nil
}

func (s *FileTokenStore) labelFor(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	if v, ok := metadata["label"].(string); ok && v != "" {
		return v
	}
	if v, ok := metadata["email"].(string); ok && v != "" {
		return v
	}
	if project, ok := metadata["project_id"].(string); ok && project != "" {
		return project
	}
	return ""
}

func (s *FileTokenStore) baseDirSnapshot() string {
	s.dirLock.RLock()
	defer s.dirLock.RUnlock()
	return s.baseDir
}
