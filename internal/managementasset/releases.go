package managementasset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
)

// Release is the GitHub release metadata shared by the panel updater and version history.
type Release struct {
	TagName     string         `json:"tag_name"`
	Name        string         `json:"name"`
	Body        string         `json:"body"`
	Draft       bool           `json:"draft"`
	Prerelease  bool           `json:"prerelease"`
	PublishedAt time.Time      `json:"published_at"`
	HTMLURL     string         `json:"html_url"`
	Assets      []releaseAsset `json:"assets"`
}

type releaseAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Digest             string `json:"digest,omitempty"`
}

// FetchReleaseCollection fetches the configured source and validates every continuation.
func FetchReleaseCollection(ctx context.Context, source *url.URL, proxyURL string) ([]Release, error) {
	return fetchReleaseCollection(ctx, newReleaseHTTPClient(proxyURL, source), source)
}

func fetchReleaseCollection(ctx context.Context, client *http.Client, source *url.URL) ([]Release, error) {
	first := *source
	query := first.Query()
	query.Set("per_page", "100")
	first.RawQuery = query.Encode()
	requestURL := first.String()
	seen := make(map[string]struct{})
	releases := make([]Release, 0)
	for requestURL != "" {
		if _, duplicate := seen[requestURL]; duplicate {
			return nil, errors.New("repeated releases continuation")
		}
		seen[requestURL] = struct{}{}
		var page []Release
		headers, err := fetchReleaseJSON(ctx, client, requestURL, 256<<20, &page)
		if err != nil {
			return nil, err
		}
		releases = append(releases, page...)
		requestURL, err = releasesNextURL(headers, requestURL, source)
		if err != nil {
			return nil, err
		}
	}
	return releases, nil
}

func fetchReleaseJSON(
	ctx context.Context, client *http.Client, rawURL string, limit int64, value any,
) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, errors.New("invalid management release request")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", httpUserAgent)
	if IsGitHubAPIRequestURL(rawURL) {
		if token := util.GitHubToken(); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("execute release request: %w", withoutRequestURL(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected release status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read release response: %w", err)
	}
	if int64(len(body)) > limit {
		return nil, errors.New("management release response is too large")
	}
	if err := json.Unmarshal(body, value); err != nil {
		return nil, errors.New("invalid management release response")
	}
	return resp.Header, nil
}

var githubRepositoryReleasesPath = regexp.MustCompile(`^/repositories/[0-9]+/releases$`)

func releasesNextURL(headers http.Header, currentURL string, source *url.URL) (string, error) {
	current, err := url.Parse(currentURL)
	if err != nil {
		return "", fmt.Errorf("invalid releases continuation")
	}
	next := ""
	for _, line := range headers.Values("Link") {
		for link := range strings.SplitSeq(line, ",") {
			link = strings.TrimSpace(link)
			end := strings.IndexByte(link, '>')
			if !strings.HasPrefix(link, "<") || end < 1 {
				return "", fmt.Errorf("invalid releases continuation")
			}
			_, parameters, err := mime.ParseMediaType("link" + link[end+1:])
			if err != nil {
				return "", fmt.Errorf("invalid releases continuation")
			}
			isNext := false
			for relation := range strings.FieldsSeq(parameters["rel"]) {
				isNext = isNext || strings.EqualFold(relation, "next")
			}
			if !isNext {
				continue
			}
			if next != "" {
				return "", fmt.Errorf("multiple releases continuations")
			}
			reference, err := url.Parse(link[1:end])
			if err != nil {
				return "", fmt.Errorf("invalid releases continuation")
			}
			candidate := current.ResolveReference(reference)
			if !allowsReleaseOrigin(source, candidate) {
				return "", fmt.Errorf("invalid releases continuation")
			}
			if candidate.EscapedPath() != source.EscapedPath() {
				if !githubAPIOrigin(source) || !githubRepositoryReleasesPath.MatchString(candidate.EscapedPath()) {
					return "", fmt.Errorf("invalid releases continuation")
				}
				// GitHub 的分页链接可使用数字仓库 ID，请求仍使用配置中的仓库路径
				candidate.Path, candidate.RawPath = source.Path, source.RawPath
			}
			query, err := url.ParseQuery(candidate.RawQuery)
			if err != nil {
				return "", fmt.Errorf("invalid releases continuation")
			}
			candidate.User = source.User
			candidate.RawQuery = query.Encode()
			next = candidate.String()
		}
	}
	return next, nil
}
