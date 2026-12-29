package main

import (
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/safemode"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/watcher/synthesizer"
)

// Respect option values, repeated flags and the same argument terminators as flag.Parse.
func configCheckRequested(flags *flag.FlagSet, args []string) bool {
	var text, structured bool
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-" || arg == "--" || !strings.HasPrefix(arg, "-") {
			break
		}
		name, value, assigned := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
		if name == "t" || name == "check-config" {
			enabled := true
			if assigned {
				var err error
				enabled, err = strconv.ParseBool(value)
				if err != nil {
					return true // flag.Parse reports the error without loading plugins.
				}
			}
			if name == "t" {
				text = enabled
			} else {
				structured = enabled
			}
		} else if !assigned {
			f := flags.Lookup(name)
			if f == nil {
				// A plugin option and its value must not hide a later read-only check.
				if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
					i++
				}
				continue
			}
			if b, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !b.IsBoolFlag() {
				i++
			}
		}
	}
	return text || structured
}

type configCheckReport struct {
	config.Diagnostics
	Valid      bool                `json:"valid"`
	ConfigPath string              `json:"config_path"`
	SourceHash string              `json:"source_hash,omitempty"`
	Summary    *configCheckSummary `json:"summary,omitempty"`
}

type configCheckSummary struct {
	Host                  string `json:"host,omitempty"`
	Port                  int    `json:"port"`
	TLSEnabled            bool   `json:"tls_enabled"`
	APIKeyCount           int    `json:"api_key_count"`
	ManagementEnabled     bool   `json:"management_enabled"`
	PluginsEnabled        bool   `json:"plugins_enabled"`
	TrustedProxyCount     int    `json:"trusted_proxy_count"`
	ExampleAPIKeySafeMode bool   `json:"example_api_key_safe_mode"`
	Routing               struct {
		Strategy                string         `json:"strategy"`
		SessionAffinity         bool           `json:"session_affinity"`
		CooldownStatusCode      int            `json:"cooldown_status_code"`
		ForceModelPrefix        bool           `json:"force_model_prefix"`
		SynthesizedCredentials  int            `json:"synthesized_credentials"`
		CredentialsByProvider   map[string]int `json:"credentials_by_provider"`
		OAuthModelAliasChannels int            `json:"oauth_model_alias_channels"`
		OAuthExcludedChannels   int            `json:"oauth_excluded_channels"`
	} `json:"routing"`
}

func checkConfigFile(path string) configCheckReport {
	report := configCheckReport{ConfigPath: path}
	snapshot, err := config.ReadConfigFile(path)
	if err != nil || !snapshot.Exists() {
		report.Errors = []config.Diagnostic{
			{Stage: "load", Code: "config_read_failed", Message: "cannot read configuration file"},
		}
		report.Warnings = []config.Diagnostic{}
		return report
	}
	report.SourceHash = fmt.Sprintf("%x", sha256.Sum256(snapshot.Data))
	cfg, diagnostics := config.CheckConfigBytes(snapshot.Data)
	report.Diagnostics = diagnostics
	if cfg == nil {
		return report
	}
	if _, err := util.ResolveAuthDir(cfg.AuthDir); err != nil {
		report.Errors = append(
			report.Errors, config.Diagnostic{
				Stage: "startup", Code: "invalid_auth_dir", Field: "auth-dir", Message: "cannot resolve auth-dir",
			},
		)
	}
	summary := &configCheckSummary{
		Port: cfg.Port, TLSEnabled: cfg.TLS.Enable, APIKeyCount: len(cfg.APIKeys),
		ManagementEnabled: cfg.RemoteManagement.SecretKey != "", PluginsEnabled: cfg.Plugins.Enabled,
		TrustedProxyCount: len(
			cfg.RemoteManagement.TrustedProxies,
		), ExampleAPIKeySafeMode: safemode.HasExampleAPIKeys(cfg.APIKeys),
	}
	if len(report.Errors) == 0 {
		summary.Host = cfg.Host
	}
	if summary.ExampleAPIKeySafeMode {
		report.Warnings = append(
			report.Warnings, config.Diagnostic{
				Stage: "security", Code: "example_api_keys", Field: "api-keys",
				Message: "template API keys enable safe mode; replace them to enable proxy requests",
			},
		)
	}
	summary.Routing.Strategy = cfg.Routing.NormalizedStrategy()
	summary.Routing.SessionAffinity = cfg.Routing.SessionAffinity
	summary.Routing.CooldownStatusCode = cfg.EffectiveCooldownStatusCode()
	summary.Routing.ForceModelPrefix = cfg.ForceModelPrefix
	summary.Routing.OAuthModelAliasChannels = len(cfg.OAuthModelAlias)
	summary.Routing.OAuthExcludedChannels = len(cfg.OAuthExcludedModels)
	summary.Routing.CredentialsByProvider = make(map[string]int)
	entries, err := synthesizer.NewConfigSynthesizer().Synthesize(
		&synthesizer.SynthesisContext{
			Config: cfg, IDGenerator: synthesizer.NewStableIDGenerator(),
		},
	)
	if err != nil {
		report.Errors = append(
			report.Errors, config.Diagnostic{
				Stage: "routing", Code: "credential_synthesis_failed",
				Message: "cannot build routes from configured provider entries",
			},
		)
	}
	for _, entry := range entries {
		family := entry.Provider
		if _, compatible := entry.Attributes["compat_name"]; compatible {
			family = "openai-compatibility"
		}
		summary.Routing.CredentialsByProvider[family]++
	}
	summary.Routing.SynthesizedCredentials = len(entries)
	report.Summary = summary
	report.Valid = len(report.Errors) == 0
	return report
}

func runConfigCheck(path string, structured bool, out io.Writer) bool {
	report := checkConfigFile(path)
	var err error
	if structured {
		err = json.NewEncoder(out).Encode(report)
	} else {
		err = report.writeText(out)
	}
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "failed to write configuration report:", err)
		return false
	}
	return report.Valid && (structured || len(report.Warnings) == 0)
}

func (report configCheckReport) writeText(out io.Writer) error {
	var err error
	switch {
	case !report.Valid:
		_, err = fmt.Fprintf(out, "%s: failed to load config:\n", report.ConfigPath)
	case len(report.Warnings) > 0:
		_, err = fmt.Fprintf(out, "%s: configuration has %d warning(s):\n", report.ConfigPath, len(report.Warnings))
	default:
		_, err = fmt.Fprintf(out, "%s: configuration is valid\n", report.ConfigPath)
		return err
	}
	if err != nil {
		return err
	}
	for _, issue := range append(report.Errors, report.Warnings...) {
		if _, err = fmt.Fprintf(out, "  - %s\n", issue.Message); err != nil {
			return err
		}
	}
	return nil
}
