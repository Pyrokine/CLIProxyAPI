package buildinfo

import (
	"regexp"
	"strconv"
	"strings"
)

var comparableUpdateVersion = regexp.MustCompile(
	`(?i)^v?([0-9]+)\.([0-9]+)\.([0-9]+)(?:-aug\.([0-9]+))?(?:\+[a-z0-9-]+(?:\.[a-z0-9-]+)*)?$`,
)

type parsedUpdateVersion struct {
	major        uint64
	minor        uint64
	patch        uint64
	augmented    bool
	augmentation uint64
}

// CompareReleaseVersions orders stable releases and their aug revisions.
func CompareReleaseVersions(left, right string) (int, bool) {
	leftVersion, okLeft := parseUpdateVersion(left)
	rightVersion, okRight := parseUpdateVersion(right)
	if !okLeft || !okRight {
		return 0, false
	}
	leftParts := [...]uint64{leftVersion.major, leftVersion.minor, leftVersion.patch}
	rightParts := [...]uint64{rightVersion.major, rightVersion.minor, rightVersion.patch}
	for i := range leftParts {
		switch {
		case leftParts[i] < rightParts[i]:
			return -1, true
		case leftParts[i] > rightParts[i]:
			return 1, true
		}
	}
	if leftVersion.augmented != rightVersion.augmented {
		if leftVersion.augmented {
			return 1, true
		}
		return -1, true
	}
	switch {
	case leftVersion.augmentation < rightVersion.augmentation:
		return -1, true
	case leftVersion.augmentation > rightVersion.augmentation:
		return 1, true
	default:
		return 0, true
	}
}

func parseUpdateVersion(raw string) (parsedUpdateVersion, bool) {
	matches := comparableUpdateVersion.FindStringSubmatch(strings.TrimSpace(raw))
	if len(matches) != 5 {
		return parsedUpdateVersion{}, false
	}
	var parts [4]uint64
	for i := range parts {
		if matches[i+1] == "" {
			continue
		}
		part, err := strconv.ParseUint(matches[i+1], 10, 64)
		if err != nil {
			return parsedUpdateVersion{}, false
		}
		parts[i] = part
	}
	return parsedUpdateVersion{
		major:        parts[0],
		minor:        parts[1],
		patch:        parts[2],
		augmented:    matches[4] != "",
		augmentation: parts[3],
	}, true
}
