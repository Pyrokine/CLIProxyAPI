package managementasset

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/buildinfo"
	"golang.org/x/net/html"
)

// ErrIncompatiblePanel marks a release whose backend requirement cannot be met.
var ErrIncompatiblePanel = errors.New("management panel is incompatible with this backend")

// IsOfficialPanelSource reports whether source uses this fork's release collection.
func IsOfficialPanelSource(source *url.URL) bool {
	official, err := ResolveReleasesURL("")
	return err == nil && source != nil && source.User == nil && githubAPIOrigin(source) &&
		strings.EqualFold(source.EscapedPath(), official.EscapedPath())
}

func legacyPanelMinimum(tag string) string {
	switch tag {
	case "v1.23.1-aug.1":
		return "7.3.2-aug.1"
	case "v1.26.0-aug.6":
		return "8.0.23-aug.1"
	case "v1.26.0-aug.7":
		return "8.0.23-aug.7"
	default:
		return ""
	}
}

func requiresPanelBuildMetadata(tag string, official bool) bool {
	order, ok := buildinfo.CompareReleaseVersions(tag, "v1.26.0-aug.7")
	return official && ok && order > 0
}

func releaseMinimumServer(release Release, official bool) (string, error) {
	minimum := ""
	for line := range strings.SplitSeq(release.Body, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "-") || strings.HasPrefix(line, "*") {
			line = strings.TrimSpace(line[1:])
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "Required server") {
			continue
		}
		fields := strings.Fields(value)
		if n := len(fields); n >= 3 && strings.EqualFold(fields[n-2], "or") && strings.EqualFold(fields[n-1], "newer") {
			fields = fields[:n-2]
		}
		if len(fields) == 2 && strings.EqualFold(fields[0], "CLIProxyAPI") {
			fields = fields[1:]
		}
		if len(fields) != 1 || minimum != "" {
			return "", errors.New("invalid or duplicate management panel backend requirement")
		}
		if _, ok := buildinfo.CompareReleaseVersions(fields[0], fields[0]); !ok {
			return "", errors.New("invalid management panel backend requirement")
		}
		minimum = fields[0]
	}
	if legacy := legacyPanelMinimum(release.TagName); official && legacy != "" {
		if minimum != "" {
			if order, ok := buildinfo.CompareReleaseVersions(minimum, legacy); !ok || order != 0 {
				return "", errors.New("legacy management panel backend requirement was changed")
			}
		}
		return legacy, nil
	}
	if minimum == "" && requiresPanelBuildMetadata(release.TagName, official) {
		return "", errors.New("management panel release does not declare a minimum CPA version")
	}
	return minimum, nil
}

func checkPanelMinimum(server, minimum string) error {
	if minimum == "" {
		return nil
	}
	order, ok := buildinfo.CompareReleaseVersions(server, minimum)
	if !ok || order < 0 {
		return fmt.Errorf("%w: requires CPA %s or newer", ErrIncompatiblePanel, minimum)
	}
	return nil
}

func managementReleaseAsset(release Release) (*releaseAsset, string, error) {
	var selected *releaseAsset
	for i := range release.Assets {
		if strings.EqualFold(release.Assets[i].Name, managementAssetName) {
			if selected != nil {
				return nil, "", errors.New("ambiguous management panel assets")
			}
			selected = &release.Assets[i]
		}
	}
	if selected == nil {
		return nil, "", fmt.Errorf("management asset %s not found in release", managementAssetName)
	}
	digest, err := parseDigest(selected.Digest)
	return selected, digest, err
}

// SelectCompatiblePanelRelease finds the newest stable official panel supported by serverVersion.
func SelectCompatiblePanelRelease(source *url.URL, releases []Release, serverVersion string) *Release {
	var best *Release
	for i := range releases {
		release := &releases[i]
		if release.Draft || release.Prerelease {
			continue
		}
		order, ok := buildinfo.CompareReleaseVersions(release.TagName, buildinfo.MinimumPanelVersion)
		if !ok || order < 0 {
			continue
		}
		minimum, err := releaseMinimumServer(*release, true)
		if err != nil || minimum == "" || checkPanelMinimum(serverVersion, minimum) != nil {
			continue
		}
		asset, _, err := managementReleaseAsset(*release)
		if err != nil {
			continue
		}
		assetURL, err := url.Parse(asset.BrowserDownloadURL)
		if err != nil || !allowsAssetTarget(source, assetURL) {
			continue
		}
		if best == nil {
			best = release
		} else if order, ok := buildinfo.CompareReleaseVersions(release.TagName, best.TagName); ok && order > 0 {
			best = release
		}
	}
	return best
}

type panelBuildMetadata struct {
	version string
	minimum string
}

func readPanelBuildMetadata(reader io.Reader) (panelBuildMetadata, error) {
	tokenizer := html.NewTokenizer(reader)
	tokenizer.SetMaxBuf(maxManagementAssetBytes)
	var result panelBuildMetadata
	complete := func() (panelBuildMetadata, error) {
		if result == (panelBuildMetadata{}) {
			return result, nil
		}
		_, ok := buildinfo.CompareReleaseVersions(result.minimum, result.minimum)
		if result.version == "" || !ok {
			return panelBuildMetadata{}, errors.New("incomplete management panel build metadata")
		}
		return result, nil
	}
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			if errors.Is(tokenizer.Err(), io.EOF) {
				return complete()
			}
			return panelBuildMetadata{}, fmt.Errorf("read management panel build metadata: %w", tokenizer.Err())
		case html.EndTagToken:
			if tag, _ := tokenizer.TagName(); string(tag) == "head" {
				return complete()
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			tag, more := tokenizer.TagName()
			if string(tag) == "body" {
				return complete()
			}
			if string(tag) != "meta" {
				continue
			}
			name, content := "", ""
			for more {
				key, value, next := tokenizer.TagAttr()
				switch string(key) {
				case "name":
					name = string(value)
				case "content":
					content = string(value)
				}
				more = next
			}
			var field *string
			switch name {
			case "cpam-version":
				field = &result.version
			case "cpam-minimum-server-version":
				field = &result.minimum
			}
			if field != nil {
				if *field != "" || content == "" {
					return panelBuildMetadata{}, errors.New("invalid or duplicate management panel build metadata")
				}
				*field = content
			}
		case html.TextToken, html.CommentToken, html.DoctypeToken:
			// Only tags carry panel build metadata.
		}
	}
}

func shouldInstallOfficialPanel(localPath, tag, targetHash string, releases []Release) (bool, error) {
	localHash, err := fileSHA256(localPath)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read current management panel: %w", err)
	}
	if localHash == targetHash {
		return false, nil
	}
	current, err := installedPanelVersion(localPath, localHash, releases)
	if err != nil {
		return false, fmt.Errorf("read current management panel version: %w", err)
	}
	order, ok := buildinfo.CompareReleaseVersions(tag, current)
	if !ok {
		return false, errors.New(
			"installed management panel version is unknown; select a released version to update it",
		)
	}
	return order > 0, nil
}

func installedPanelVersion(localPath, localHash string, releases []Release) (string, error) {
	for _, release := range releases {
		if _, digest, err := managementReleaseAsset(release); err == nil && localHash == digest {
			return release.TagName, nil
		}
	}
	file, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	meta, err := readPanelBuildMetadata(io.LimitReader(file, maxManagementAssetBytes))
	if err != nil {
		return "", err
	}
	return meta.version, nil
}
