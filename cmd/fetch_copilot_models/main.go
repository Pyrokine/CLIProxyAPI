// Command fetch_copilot_models exports the selected Copilot account's model directory.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	authfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	copilotauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	sdkauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth/copilot"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("fetch_copilot_models", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "config.yaml", "Configuration file path")
	authDir := flags.String("auths-dir", "", "Credential directory (overrides config auth-dir)")
	authID := flags.String("auth-id", "", "File ID relative to auth-dir (default: first enabled Copilot account)")
	output := flags.String("output", "copilot_models.json", "Output JSON file path")
	pretty := flags.Bool("pretty", true, "Indent the exported JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("fetch_copilot_models accepts flags only")
	}
	cfg, err := config.LoadConfig(*configPath)
	if err != nil {
		return err
	}
	if *authDir == "" {
		*authDir = cfg.AuthDir
	}
	dir, err := util.ResolveAuthDir(*authDir)
	if err != nil {
		return err
	}
	if *authID != "" {
		if !filepath.IsLocal(*authID) {
			return errors.New("the Copilot auth-id must be relative to auth-dir")
		}
		*authID = authfile.FileAuthID(filepath.Join(dir, *authID), dir)
	}
	outputPath, err := catalogOutputPath(*output, *configPath, dir)
	if err != nil {
		return err
	}
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	accounts, err := store.List(ctx)
	if err != nil {
		return err
	}
	for _, account := range accounts {
		if account == nil || account.Disabled || account.Status == coreauth.StatusDisabled ||
			!strings.EqualFold(account.Provider, copilot.Provider) || account.AuthKind() != coreauth.AuthKindOAuth ||
			coreauth.IsPluginVirtualAuth(account) || account.AuthSourceKind() != coreauth.AuthSourceFile ||
			(*authID != "" && account.ID != *authID) {
			continue
		}
		raw, err := fetchCatalog(ctx, cfg, account)
		if err != nil {
			return err
		}
		if err = writeCatalog(ctx, outputPath, raw, *pretty); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(stdout, "Copilot model directory written to: %s\n", *output); err != nil {
			return fmt.Errorf("could not report the location of the saved Copilot model directory: %w", err)
		}
		return nil
	}
	return errors.New("no matching enabled Copilot OAuth credential")
}

func fetchCatalog(ctx context.Context, cfg *config.Config, account *coreauth.Auth) (json.RawMessage, error) {
	client := executor.NewProxyAwareHTTPClient(ctx, cfg, account, 30*time.Second)
	base, _ := account.Metadata["base_url"].(string)
	access, _ := account.Metadata["access_token"].(string)
	grant, _ := account.Metadata["refresh_token"].(string)
	expires, hasExpiry := account.AccessTokenExpirationTime()
	if access != grant && copilotauth.ValidCredential(access) && copilot.TrustedAPI(base) &&
		hasExpiry && expires.After(time.Now()) {
		raw, err := copilot.FetchModels(ctx, client, base, access)
		var status copilot.HTTPError
		if !errors.As(err, &status) || status.Code != http.StatusUnauthorized || !copilotauth.ValidCredential(grant) {
			if err != nil {
				return nil, err
			}
			return raw, validateCatalog(raw, access, grant)
		}
	}

	// Refresh checks the GitHub account binding and returns an in-memory copy.
	fresh, err := executor.NewCopilotExecutor(cfg).Refresh(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("prepare Copilot inference credential: %w", err)
	}
	freshBase, _ := fresh.Metadata["base_url"].(string)
	freshAccess, _ := fresh.Metadata["access_token"].(string)
	if freshAccess == grant {
		return nil, errors.New("the Copilot token exchange did not issue a separate inference credential")
	}
	raw, err := copilot.FetchModels(ctx, client, freshBase, freshAccess)
	if err != nil {
		return nil, err
	}
	return raw, validateCatalog(raw, access, grant, freshAccess)
}

func validateCatalog(raw []byte, secrets ...string) error {
	var directory struct {
		Models json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &directory); err != nil || len(directory.Models) == 0 || directory.Models[0] != '[' {
		return errors.New("the Copilot response does not contain a model directory")
	}
	// Decode JSON strings so escaped credential characters are checked too.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return errors.New("invalid Copilot model directory")
		}
		if value, ok := token.(string); ok {
			for _, secret := range secrets {
				if secret != "" && strings.Contains(value, secret) {
					return errors.New("the Copilot model directory contains credential material")
				}
			}
		}
	}
}

func catalogOutputPath(output, configPath, authDir string) (string, error) {
	if strings.TrimSpace(output) == "" {
		return "", errors.New("the Copilot output path is empty")
	}
	absolute, err := filepath.Abs(output)
	if err != nil {
		return "", err
	}
	// Resolve the nearest existing parent before creating missing output directories.
	for parent := filepath.Dir(absolute); ; parent = filepath.Dir(parent) {
		resolved, err := filepath.EvalSymlinks(parent)
		if err == nil {
			rest, err := filepath.Rel(parent, absolute)
			if err != nil {
				return "", err
			}
			absolute = filepath.Join(resolved, rest)
			break
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(parent) == parent {
			return "", err
		}
	}
	resolvedAuth, err := filepath.EvalSymlinks(authDir)
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(resolvedAuth, absolute); err == nil && filepath.IsLocal(rel) {
		return "", errors.New("the Copilot output must be outside auth-dir")
	}
	absoluteConfig, err := filepath.Abs(configPath)
	if err != nil {
		return "", err
	}
	resolvedConfig, err := filepath.EvalSymlinks(absoluteConfig)
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(resolvedConfig, absolute); err == nil && rel == "." {
		return "", errors.New("the Copilot output must not replace the configuration file")
	}
	if info, err := os.Lstat(absolute); err == nil && !info.Mode().IsRegular() {
		return "", errors.New("the Copilot output must be a regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return absolute, nil
}

func writeCatalog(ctx context.Context, output string, raw []byte, pretty bool) (err error) {
	if pretty {
		var formatted bytes.Buffer
		if err := json.Indent(&formatted, raw, "", "  "); err != nil {
			return err
		}
		formatted.WriteByte('\n')
		raw = formatted.Bytes()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Dir(output)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".copilot-models-*")
	if err != nil {
		return err
	}
	tempPath := file.Name()
	defer func() {
		if err != nil {
			if removeErr := os.Remove(tempPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("remove temporary Copilot catalog: %w", removeErr))
			}
		}
	}()
	_, errWrite := file.Write(raw)
	if err := errors.Join(errWrite, file.Close(), ctx.Err()); err != nil {
		return err
	}
	return os.Rename(tempPath, output)
}
