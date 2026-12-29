package config

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	"gopkg.in/yaml.v3"
)

// Diagnostic identifies a configuration problem without including the submitted value.
type Diagnostic struct {
	Stage   string `json:"stage"`
	Code    string `json:"code"`
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

type Diagnostics struct {
	Errors   []Diagnostic `json:"errors"`
	Warnings []Diagnostic `json:"warnings"`
}

func (d *Diagnostics) reject(stage, code, field, message string) {
	d.Errors = append(d.Errors, Diagnostic{stage, code, field, message})
}

// CheckConfigBytes validates the active document and uses the runtime parser for the full stream.
func CheckConfigBytes(data []byte) (*Config, Diagnostics) {
	d := Diagnostics{Errors: []Diagnostic{}, Warnings: []Diagnostic{}}
	cfg, err := ParseConfigBytes(data)
	if err != nil {
		d.Errors = append(d.Errors, parseDiagnostic(err))
		return nil, d
	}

	// Check original indexes before normalization discards inactive or duplicate routes.
	view, err := yamlParsingBytes(data)
	var submitted Config
	if err == nil {
		err = yaml.Unmarshal(view, &submitted)
	}
	if err != nil {
		d.Errors = append(d.Errors, parseDiagnostic(err))
		return nil, d
	}
	d.checkListener(cfg, true)
	d.checkRoutes(&submitted)
	if err := ValidateCredentialConcurrency(cfg.CredentialConcurrency); err != nil {
		d.reject("parse", "invalid_credential_concurrency", "credential-concurrency", err.Error())
	}
	if info, err := os.Stat(cfg.Plugins.Dir); !os.IsNotExist(err) && (err != nil || !info.IsDir()) {
		d.reject(
			"startup", "invalid_plugins_dir", "plugins.dir",
			"failed to apply bootstrap plugin config: plugins.dir must be a directory",
		)
	}
	if submitted.RedisUsageQueueRetentionSeconds > 3600 {
		d.Warnings = append(
			d.Warnings, Diagnostic{
				"parse", "retention_clamped", "redis-usage-queue-retention-seconds",
				"redis-usage-queue-retention-seconds exceeds the maximum; using 3600",
			},
		)
	}
	for _, section := range []struct {
		name  string
		rules []PayloadRule
	}{{"default-raw", submitted.Payload.DefaultRaw}, {"override-raw", submitted.Payload.OverrideRaw}} {
		for i, rule := range section.rules {
			if _, invalid := InvalidRawPayloadParam(rule); invalid {
				field := fmt.Sprintf("payload.%s[%d].params", section.name, i)
				d.Warnings = append(
					d.Warnings,
					Diagnostic{"parse", "invalid_raw_payload", field, field + ": invalid JSON; rule skipped"},
				)
			}
		}
	}
	warnings := configAdvisories(cfg)
	slices.Sort(warnings)
	for _, message := range warnings {
		field, _, _ := strings.Cut(message, " ")
		field = strings.TrimSuffix(field, ":")
		if strings.HasPrefix(message, "no api-keys configured:") {
			field = "api-keys"
		}
		if strings.HasPrefix(field, "oauth-request-scoped-errors.") {
			field, message = "oauth-request-scoped-errors", "invalid action or pattern in oauth-request-scoped-errors"
		}
		d.Warnings = append(d.Warnings, Diagnostic{"validation", "config_warning", field, message})
	}
	for _, issues := range [][]Diagnostic{d.Errors, d.Warnings} {
		for index := range issues {
			issues[index].Message = quotedConfigValue.ReplaceAllString(issues[index].Message, "<redacted>")
		}
	}
	return cfg, d
}

var (
	quotedConfigValue = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	portError         = regexp.MustCompile(`^port -?[0-9]+ is out of range \[0, 65535]$`)
	parseField        = regexp.MustCompile(
		`^(?:(?:parse|validate) config payload: )?([a-z][a-z0-9-]*(?:\[[0-9]+]|\.[a-z][a-z0-9-]*)*)[ :]`,
	)
	yamlLine = regexp.MustCompile(`(?:^|yaml: |\n {2})line ([0-9]+):`)
)

func parseDiagnostic(err error) Diagnostic {
	text := err.Error()
	if portError.MatchString(text) {
		return Diagnostic{"listener", "invalid_port", "port", text}
	}
	if strings.HasPrefix(text, "parse config payload: routing.session-affinity-rebind-on ") {
		return Diagnostic{
			"routing",
			"invalid_session_affinity_rebind_on",
			"routing.session-affinity-rebind-on",
			"routing.session-affinity-rebind-on must be any, quota, or never",
		}
	}
	// Parser errors can quote arbitrary YAML scalars, including credentials.
	issue := Diagnostic{Stage: "parse", Code: "config_parse_failed", Message: "failed to parse config"}
	if line := yamlLine.FindStringSubmatch(text); line != nil {
		issue.Message += " at line " + line[1]
	} else if parts := parseField.FindStringSubmatch(text); parts != nil && parts[1] != "yaml" {
		issue.Field = parts[1]
		issue.Message += ": invalid " + issue.Field
		if strings.HasSuffix(issue.Field, ".base-url") {
			issue.Stage, issue.Code = "routing", "invalid_base_url"
		} else if strings.HasSuffix(issue.Field, ".proxy-url") {
			issue.Stage, issue.Code = "routing", "invalid_proxy_url"
		}
	}
	return issue
}

func (d *Diagnostics) checkListener(cfg *Config, loadTLS bool) {
	if cfg.Port < 0 || cfg.Port > 65535 {
		d.reject("listener", "invalid_port", "port", fmt.Sprintf("port %d is out of range [0, 65535]", cfg.Port))
	} else if cfg.Port == 0 {
		d.Warnings = append(
			d.Warnings, Diagnostic{
				"listener", "ephemeral_port", "port", "port is 0; the operating system will choose a port",
			},
		)
	}
	if _, _, err := net.SplitHostPort(fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)); err != nil ||
		strings.ContainsAny(cfg.Host, " \t\r\n/@?#") {
		d.reject(
			"listener",
			"invalid_listen_address",
			"host",
			"invalid listener host; enclose IPv6 addresses in brackets",
		)
	}
	if cfg.Pprof.Enable {
		_, port, err := net.SplitHostPort(cfg.Pprof.Addr)
		n, errPort := strconv.Atoi(port)
		if err != nil || errPort != nil || n < 0 || n > 65535 {
			d.reject(
				"listener",
				"invalid_pprof_addr",
				"pprof.addr",
				"pprof.addr must contain a host and port in [0, 65535]",
			)
		}
	}
	if !cfg.TLS.Enable {
		return
	}
	cert, key := strings.TrimSpace(cfg.TLS.Cert), strings.TrimSpace(cfg.TLS.Key)
	if cert == "" || key == "" {
		d.reject("listener", "invalid_tls_config", "tls", "tls.cert and tls.key are required when TLS is enabled")
		return
	}
	for _, path := range []string{cert, key} {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			d.reject("listener", "invalid_tls_keypair", "tls", "tls.cert and tls.key must reference regular files")
			return
		}
	}
	// Only local preflight may open files named in the configuration.
	if loadTLS {
		if _, err := tls.LoadX509KeyPair(cert, key); err != nil {
			d.reject(
				"listener",
				"invalid_tls_keypair",
				"tls",
				"tls.cert and tls.key must be a readable matching certificate and key pair",
			)
		}
	}
}

func (r routingConfig) NormalizedStrategy() string {
	switch strings.ToLower(strings.TrimSpace(r.Strategy)) {
	case "", "round-robin", "roundrobin", "rr":
		return "round-robin"
	case "weighted-round-robin", "weightedroundrobin", "wrr":
		return "weighted-round-robin"
	case "quota-aware", "quotaaware", "qa":
		return "quota-aware"
	case "fill-first", "fillfirst", "ff":
		return "fill-first"
	default:
		return ""
	}
}

func (d *Diagnostics) checkRoutes(cfg *Config) {
	if cfg.Routing.NormalizedStrategy() == "" {
		d.reject(
			"routing", "invalid_routing_strategy", "routing.strategy", fmt.Sprintf(
				"routing.strategy %q is invalid (use round-robin, weighted-round-robin, quota-aware, or fill-first)",
				cfg.Routing.Strategy,
			),
		)
	}
	if ttl := strings.TrimSpace(cfg.Routing.SessionAffinityTTL); ttl != "" {
		if duration, err := time.ParseDuration(ttl); err != nil || duration <= 0 {
			d.reject(
				"routing", "invalid_session_affinity_ttl", "routing.session-affinity-ttl", fmt.Sprintf(
					"routing.session-affinity-ttl %q is not a positive duration", cfg.Routing.SessionAffinityTTL,
				),
			)
		}
	}
	if code := cfg.CooldownStatusCode; code != 0 && code != cfg.EffectiveCooldownStatusCode() {
		d.reject(
			"routing",
			"invalid_cooldown_status_code",
			"cooldown-status-code",
			"cooldown-status-code must be 0 or 400..599; using 429",
		)
	}
	d.checkProxy("proxy-url", cfg.ProxyURL)
	checkProviderRoutes(d, "gemini-api-key", cfg.GeminiKey)
	checkProviderRoutes(d, "interactions-api-key", cfg.InteractionsKey)
	checkProviderRoutes(d, "claude-api-key", cfg.ClaudeKey)
	checkProviderRoutes(d, "codex-api-key", cfg.CodexKey)
	checkProviderRoutes(d, "xai-api-key", cfg.XAIKey)
	checkProviderRoutes(d, "meta-api-key", cfg.MetaKey)
	checkProviderRoutes(d, "vertex-api-key", cfg.VertexCompatAPIKey)
	for i, provider := range cfg.OpenAICompatibility {
		prefix := fmt.Sprintf("openai-compatibility[%d]", i)
		d.checkBaseURL(prefix+".base-url", provider.BaseURL, true)
		for j, key := range provider.APIKeyEntries {
			d.checkProxy(fmt.Sprintf("%s.api-key-entries[%d].proxy-url", prefix, j), key.ProxyURL)
		}
	}
}

func checkProviderRoutes[T interface {
	GetBaseURL() string
	GetProxyURL() string
}](d *Diagnostics, family string, entries []T) {
	for index, entry := range entries {
		prefix := fmt.Sprintf("%s[%d]", family, index)
		d.checkBaseURL(prefix+".base-url", entry.GetBaseURL(), family == "codex-api-key" || family == "xai-api-key")
		d.checkProxy(prefix+".proxy-url", entry.GetProxyURL())
	}
}

func (d *Diagnostics) checkBaseURL(field, value string, required bool) {
	value = strings.TrimSpace(value)
	if !required && value == "" {
		return
	}
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !validRouteHost(u) {
		d.reject("routing", "invalid_base_url", field, field+" must be an HTTP(S) URL with a host and a valid port")
	}
}

func (d *Diagnostics) checkProxy(field, value string) {
	setting, err := proxyutil.Parse(value)
	if err != nil || setting.Mode == proxyutil.ModeProxy && !validRouteHost(setting.URL) {
		d.reject("routing", "invalid_proxy_url", field, field+" must be a supported proxy URL, direct, none, or empty")
	}
}

func validRouteHost(u *url.URL) bool {
	if u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		return err == nil && n > 0 && n <= 65535
	}
	return true
}
