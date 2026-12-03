package buildinfo

import (
	"cmp"
	"regexp"
	"strconv"
	"strings"
)

var comparableUpdateVersion = regexp.MustCompile(
	`(?i)^v?([0-9]+)\.([0-9]+)(?:\.([0-9]+))?` +
		`(?:-(rc\.?[0-9]+|sync\.[0-9]{8}|(?:aug|augmented)\.[0-9]+|augmented))?` +
		`(?:\+[a-z0-9-]+(?:\.[a-z0-9-]+)*)?$`,
)

// CompareReleaseVersions orders stable releases and their aug revisions.
func CompareReleaseVersions(left, right string) (int, bool) {
	return compareVersions(left, right, true)
}

// CompareUpdateVersions orders history labels, including release candidates and dated sync builds.
func CompareUpdateVersions(left, right string) (int, bool) {
	return compareVersions(left, right, false)
}

func compareVersions(left, right string, stableOnly bool) (int, bool) {
	a, okA := parseUpdateVersion(left, stableOnly)
	b, okB := parseUpdateVersion(right, stableOnly)
	if !okA || !okB {
		return 0, false
	}
	for i := range a {
		if order := cmp.Compare(a[i], b[i]); order != 0 {
			return order, true
		}
	}
	return 0, true
}

func parseUpdateVersion(raw string, stableOnly bool) ([5]uint64, bool) {
	var parts [5]uint64
	matches := comparableUpdateVersion.FindStringSubmatch(strings.TrimSpace(raw))
	if matches == nil {
		return parts, false
	}
	suffix := strings.ToLower(matches[4])
	channel, revision, _ := strings.Cut(suffix, ".")
	bits := 53 // Release history in the panel compares numeric components as JavaScript numbers.
	if stableOnly {
		if matches[3] == "" || (channel != "" && channel != "aug") {
			return parts, false
		}
		bits = 64
	}
	switch {
	case strings.HasPrefix(channel, "rc"):
		parts[3] = 0
		revision = strings.TrimPrefix(suffix[2:], ".")
	case channel == "sync":
		parts[3] = 1
	case channel == "":
		parts[3] = 2
	default:
		parts[3] = 3
	}
	for i, value := range [...]string{matches[1], matches[2], matches[3], "", revision} {
		if value == "" {
			continue
		}
		number, err := strconv.ParseUint(value, 10, bits)
		if err != nil {
			return parts, false
		}
		parts[i] = number
	}
	return parts, true
}
