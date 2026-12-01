package misc

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	antigravityFallbackVersion = "2.9.1"
	antigravityCLIPlatform     = "darwin/arm64"
	antigravityCLIClientName   = "aidev_client"
	antigravityRefreshInterval = 3 * time.Hour
	antigravityFetchTimeout    = 10 * time.Second
	antigravityNodeAPIClientUA = "google-api-nodejs-client/10.3.0"
	AntigravityGoogAPIClientUA = "gl-node/22.21.1"
)

var (
	antigravityCLIUpdaterBaseURL = "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests"
	antigravityCLILatestURL      = "https://storage.googleapis.com/antigravity-public/antigravity-cli/latest"
	antigravityCLIGCSListURL     = "https://storage.googleapis.com/antigravity-public/" +
		"?prefix=antigravity-cli/&delimiter=/"
)

type antigravityCLIUpdaterManifest struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA512  string `json:"sha512"`
}

type antigravityGCSList struct {
	CommonPrefixes []antigravityGCSPrefix `xml:"CommonPrefixes"`
}

type antigravityGCSPrefix struct {
	Prefix string `xml:"Prefix"`
}

type antigravitySemVersion struct {
	raw   string
	parts [3]int
}

var (
	cachedAntigravityVersion string
	antigravityVersionMu     sync.RWMutex
	antigravityUpdater       struct {
		sync.Mutex
		cancel context.CancelFunc
		done   chan struct{}
	}
)

// StartAntigravityVersionUpdater refreshes the CLI version using the current proxy setting.
// It replaces the existing worker and returns a function that cancels and waits for this worker.
func StartAntigravityVersionUpdater(ctx context.Context, proxyURL func() string) func() {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	antigravityUpdater.Lock()
	if antigravityUpdater.cancel != nil {
		antigravityUpdater.cancel()
		<-antigravityUpdater.done
	}
	antigravityUpdater.cancel = cancel
	antigravityUpdater.done = done
	antigravityUpdater.Unlock()

	go func() {
		ticker := time.NewTicker(antigravityRefreshInterval)
		runAntigravityVersionUpdater(ctx, proxyURL, ticker.C)
		ticker.Stop()
		cancel()
		close(done)

		antigravityUpdater.Lock()
		if antigravityUpdater.done == done {
			antigravityUpdater.cancel = nil
			antigravityUpdater.done = nil
		}
		antigravityUpdater.Unlock()
	}()

	return func() {
		cancel()
		<-done
	}
}

func runAntigravityVersionUpdater(ctx context.Context, proxyURL func() string, ticks <-chan time.Time) {
	for ctx.Err() == nil {
		var proxy string
		if proxyURL != nil {
			proxy = proxyURL()
		}
		refreshAntigravityVersion(ctx, proxy)
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

func refreshAntigravityVersion(ctx context.Context, proxyURL string) {
	version, errFetch := fetchAntigravityLatestVersion(ctx, proxyURL)

	antigravityVersionMu.Lock()
	if ctx.Err() != nil {
		antigravityVersionMu.Unlock()
		return
	}
	firstSuccessPending := cachedAntigravityVersion == ""
	if errFetch == nil {
		cachedAntigravityVersion = version
	}
	antigravityVersionMu.Unlock()

	switch {
	case errFetch == nil:
		log.WithField("version", version).Info("fetched latest antigravity version")
	case firstSuccessPending:
		log.WithError(errFetch).Warn("failed to refresh antigravity version, using built-in version")
	default:
		log.WithError(errFetch).Debug("failed to refresh antigravity version, keeping last successful value")
	}
}

func antigravityLatestVersion() string {
	antigravityVersionMu.RLock()
	version := cachedAntigravityVersion
	antigravityVersionMu.RUnlock()
	if version == "" {
		return antigravityFallbackVersion
	}
	return version
}

func AntigravityUserAgent() string {
	return fmt.Sprintf("antigravity/cli/%s %s", antigravityLatestVersion(), antigravityCLIUserAgentDetails())
}

func antigravityCLIUserAgentDetails() string {
	osType, arch := "darwin", "arm64"
	if platform := strings.TrimSpace(antigravityCLIPlatform); platform != "" {
		if parts := strings.SplitN(platform, "/", 2); len(parts) == 2 {
			if trimmedOS := strings.TrimSpace(parts[0]); trimmedOS != "" {
				osType = trimmedOS
			}
			if trimmedArch := strings.TrimSpace(parts[1]); trimmedArch != "" {
				arch = trimmedArch
			}
		}
	}
	return fmt.Sprintf("(%s; os_type=%s; arch=%s)", antigravityCLIClientName, osType, arch)
}

func isAntigravityFamilyUserAgent(lower string) bool {
	return strings.HasPrefix(lower, "antigravity/cli/") || strings.HasPrefix(lower, "antigravity/")
}

func antigravityBaseUserAgent(userAgent string) string {
	userAgent = strings.TrimSpace(userAgent)
	if userAgent == "" {
		return AntigravityUserAgent()
	}
	lower := strings.ToLower(userAgent)
	if isAntigravityFamilyUserAgent(lower) {
		if idx := strings.Index(lower, " google-api-nodejs-client/"); idx >= 0 {
			trimmed := strings.TrimSpace(userAgent[:idx])
			if trimmed != "" {
				return trimmed
			}
		}
	}
	return userAgent
}

func AntigravityRequestUserAgent(userAgent string) string {
	return antigravityBaseUserAgent(userAgent)
}

func AntigravityLoadCodeAssistUserAgent(userAgent string) string {
	return AntigravityRequestUserAgent(userAgent)
}

func AntigravityOnboardUserUserAgent(userAgent string) string {
	userAgent = strings.TrimSpace(userAgent)
	if userAgent == "" {
		return AntigravityUserAgent() + " " + antigravityNodeAPIClientUA
	}
	lower := strings.ToLower(userAgent)
	if !isAntigravityFamilyUserAgent(lower) {
		return userAgent
	}
	if strings.Contains(lower, "google-api-nodejs-client/") {
		return userAgent
	}
	return antigravityBaseUserAgent(userAgent) + " " + antigravityNodeAPIClientUA
}

func AntigravityVersionFromUserAgent(userAgent string) string {
	base := antigravityBaseUserAgent(userAgent)
	lower := strings.ToLower(base)
	for _, familyPrefix := range []string{"antigravity/cli/", "antigravity/hub/"} {
		if strings.HasPrefix(lower, familyPrefix) {
			rest := base[len(familyPrefix):]
			if idx := strings.IndexAny(rest, " \t"); idx >= 0 {
				rest = rest[:idx]
			}
			rest = strings.TrimSpace(rest)
			if rest == "" {
				return antigravityLatestVersion()
			}
			return rest
		}
	}

	const legacyPrefix = "antigravity/"
	if !strings.HasPrefix(lower, legacyPrefix) {
		return antigravityLatestVersion()
	}
	rest := base[len(legacyPrefix):]
	if idx := strings.IndexAny(rest, " \t"); idx >= 0 {
		rest = rest[:idx]
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return antigravityLatestVersion()
	}
	return rest
}

func antigravityCLIUpdaterManifestName() string {
	return strings.ReplaceAll(antigravityCLIPlatform, "/", "_")
}

func fetchAntigravityLatestVersion(ctx context.Context, proxyURL string) (string, error) {
	client := &http.Client{Timeout: antigravityFetchTimeout}
	transport, _, errTransport := proxyutil.BuildHTTPTransport(proxyURL)
	if errTransport != nil {
		return "", fmt.Errorf("configure antigravity CLI version transport: %w", errTransport)
	}
	if transport != nil {
		client.Transport = transport
		defer transport.CloseIdleConnections()
	}

	version, errManifest := fetchAntigravityCLIUpdaterManifestVersion(ctx, client)
	if errManifest == nil {
		return version, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	log.Debug("failed to fetch antigravity CLI updater manifest, trying CLI latest pointer")
	version, errLatest := fetchAntigravityCLILatestVersion(ctx, client)
	if errLatest == nil {
		return version, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	log.Debug("failed to fetch antigravity CLI latest version, trying CLI GCS prefix list")
	version, errList := fetchAntigravityCLIGCSLatestVersion(ctx, client)
	if errList == nil {
		return version, nil
	}
	return "", errors.Join(errManifest, errLatest, errList)
}

func readAntigravityVersionResponse(body io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("version response exceeds %d bytes", limit)
	}
	return raw, nil
}

func fetchAntigravityCLIUpdaterManifestVersion(ctx context.Context, client *http.Client) (string, error) {
	manifestURL := fmt.Sprintf(
		"%s/%s.json",
		strings.TrimSuffix(antigravityCLIUpdaterBaseURL, "/"),
		antigravityCLIUpdaterManifestName(),
	)
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if errReq != nil {
		return "", fmt.Errorf("build antigravity CLI updater manifest request: %w", errReq)
	}

	resp, errDo := client.Do(httpReq)
	if errDo != nil {
		return "", fmt.Errorf("fetch antigravity CLI updater manifest: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Warn("antigravity CLI updater manifest response body close error")
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("antigravity CLI updater manifest returned status %d", resp.StatusCode)
	}

	raw, errRead := readAntigravityVersionResponse(resp.Body, 4<<10)
	if errRead != nil {
		return "", fmt.Errorf("read antigravity CLI updater manifest: %w", errRead)
	}

	var manifest antigravityCLIUpdaterManifest
	if errDecode := json.Unmarshal(raw, &manifest); errDecode != nil {
		return "", fmt.Errorf("decode antigravity CLI updater manifest: %w", errDecode)
	}

	version := strings.TrimSpace(manifest.Version)
	if version == "" {
		return "", errors.New("antigravity CLI updater manifest returned empty version")
	}
	if _, ok := parseAntigravitySemVersion(version); !ok {
		return "", errors.New("antigravity CLI updater manifest returned an invalid version")
	}
	return version, nil
}

func fetchAntigravityCLILatestVersion(ctx context.Context, client *http.Client) (string, error) {
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodGet, antigravityCLILatestURL, nil)
	if errReq != nil {
		return "", fmt.Errorf("build antigravity CLI latest request: %w", errReq)
	}

	resp, errDo := client.Do(httpReq)
	if errDo != nil {
		return "", fmt.Errorf("fetch antigravity CLI latest: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Warn("antigravity CLI latest response body close error")
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("antigravity CLI latest returned status %d", resp.StatusCode)
	}

	raw, errRead := readAntigravityVersionResponse(resp.Body, 256)
	if errRead != nil {
		return "", fmt.Errorf("read antigravity CLI latest: %w", errRead)
	}
	version := strings.TrimSpace(string(raw))
	if version == "" {
		return "", errors.New("antigravity CLI latest returned empty version")
	}
	semVersion, ok := parseAntigravitySemVersion(version)
	if !ok {
		return "", errors.New("antigravity CLI latest returned an invalid version")
	}
	return semVersion.raw, nil
}

func fetchAntigravityCLIGCSLatestVersion(ctx context.Context, client *http.Client) (string, error) {
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodGet, antigravityCLIGCSListURL, nil)
	if errReq != nil {
		return "", fmt.Errorf("build antigravity CLI GCS request: %w", errReq)
	}

	resp, errDo := client.Do(httpReq)
	if errDo != nil {
		return "", fmt.Errorf("fetch antigravity CLI GCS list: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Warn("antigravity CLI GCS response body close error")
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("antigravity CLI GCS list returned status %d", resp.StatusCode)
	}

	raw, errRead := readAntigravityVersionResponse(resp.Body, 1<<20)
	if errRead != nil {
		return "", fmt.Errorf("read antigravity CLI GCS list: %w", errRead)
	}
	var list antigravityGCSList
	if errDecode := xml.Unmarshal(raw, &list); errDecode != nil {
		return "", fmt.Errorf("decode antigravity CLI GCS list: %w", errDecode)
	}

	prefixes := make([]string, 0, len(list.CommonPrefixes))
	for _, commonPrefix := range list.CommonPrefixes {
		prefixes = append(prefixes, commonPrefix.Prefix)
	}
	return latestAntigravityCLIVersionFromPrefixes(prefixes)
}

func latestAntigravityCLIVersionFromPrefixes(prefixes []string) (string, error) {
	var best antigravitySemVersion
	found := false

	for _, prefix := range prefixes {
		version, ok := antigravityCLIVersionFromPrefix(prefix)
		if !ok {
			continue
		}
		semVersion, ok := parseAntigravitySemVersion(version)
		if !ok {
			continue
		}
		if !found || compareAntigravitySemVersion(semVersion, best) > 0 {
			best = semVersion
			found = true
		}
	}

	if !found {
		return "", errors.New("antigravity-cli GCS list contained no version prefixes")
	}
	return best.raw, nil
}

func antigravityCLIVersionFromPrefix(prefix string) (string, bool) {
	const cliPrefix = "antigravity-cli/"

	prefix = strings.TrimSpace(prefix)
	prefix = strings.TrimSuffix(prefix, "/")
	if !strings.HasPrefix(prefix, cliPrefix) {
		return "", false
	}

	name := strings.TrimPrefix(prefix, cliPrefix)
	if name == "latest" || name == "test" || name == "tools" || strings.HasPrefix(name, "v") {
		return "", false
	}
	separator := strings.LastIndex(name, "-")
	if separator > 0 && separator < len(name)-1 {
		version := strings.TrimSpace(name[:separator])
		executionID := name[separator+1:]
		if version != "" && executionID != "" {
			allDigits := true
			for _, ch := range executionID {
				if ch < '0' || ch > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				if _, ok := parseAntigravitySemVersion(version); ok {
					return version, true
				}
			}
		}
	}

	version := strings.TrimSpace(name)
	if version == "" {
		return "", false
	}
	if _, ok := parseAntigravitySemVersion(version); !ok {
		return "", false
	}
	return version, true
}

func parseAntigravitySemVersion(version string) (antigravitySemVersion, bool) {
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return antigravitySemVersion{}, false
	}

	semVersion := antigravitySemVersion{raw: version}
	for i, part := range parts {
		if part == "" {
			return antigravitySemVersion{}, false
		}
		for _, ch := range part {
			if ch < '0' || ch > '9' {
				return antigravitySemVersion{}, false
			}
		}
		value, errParse := strconv.Atoi(part)
		if errParse != nil {
			return antigravitySemVersion{}, false
		}
		semVersion.parts[i] = value
	}
	return semVersion, true
}

func compareAntigravitySemVersion(left antigravitySemVersion, right antigravitySemVersion) int {
	for i := range left.parts {
		if left.parts[i] > right.parts[i] {
			return 1
		}
		if left.parts[i] < right.parts[i] {
			return -1
		}
	}
	return 0
}
