// Package semver parses and compares three-part major.minor.patch release
// versions using explicit format profiles for Portolan's update workflows.
package semver

import (
	"cmp"
	"regexp"
	"strconv"
)

var (
	vPrefixPattern    = regexp.MustCompile(`^v([0-9]+)\.([0-9]+)\.([0-9]+)`)
	strictVPattern    = regexp.MustCompile(`^v([0-9]{1,4})\.([0-9]{1,4})\.([0-9]{1,4})$`)
	stablePattern     = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)$`)
	unprefixedPattern = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)(?:-[0-9A-Za-z.]+)?$`)
)

// Version holds the numeric major.minor.patch components of a release version.
type Version struct {
	Major int
	Minor int
	Patch int
}

// Compare orders v relative to other by numeric major, minor, then patch,
// returning -1 if v < other, 0 if v == other, and +1 if v > other.
func (v Version) Compare(other Version) int {
	if c := cmp.Compare(v.Major, other.Major); c != 0 {
		return c
	}
	if c := cmp.Compare(v.Minor, other.Minor); c != 0 {
		return c
	}
	return cmp.Compare(v.Patch, other.Patch)
}

// ParseVPrefix parses a v-prefixed major.minor.patch version without an end
// anchor, allowing unlimited digits per part and ignoring any trailing text or
// prerelease suffix.
func ParseVPrefix(s string) (Version, bool) {
	return parsePattern(vPrefixPattern, s)
}

// ParseStrictV parses a strict v-prefixed major.minor.patch release tag with
// 1 to 4 digits per part and no trailing suffix or newline.
func ParseStrictV(s string) (Version, bool) {
	return parsePattern(strictVPattern, s)
}

// ParseStable parses an unprefixed stable major.minor.patch version with no
// prerelease suffix.
func ParseStable(s string) (Version, bool) {
	return parsePattern(stablePattern, s)
}

// ParseUnprefixed parses an unprefixed major.minor.patch version with an
// optional hyphenated prerelease suffix (-[0-9A-Za-z.]+). Only the numeric
// major, minor, and patch parts are retained.
func ParseUnprefixed(s string) (Version, bool) {
	return parsePattern(unprefixedPattern, s)
}

func parsePattern(pattern *regexp.Regexp, s string) (Version, bool) {
	match := pattern.FindStringSubmatch(s)
	if match == nil {
		return Version{}, false
	}
	major, err := strconv.Atoi(match[1])
	if err != nil {
		return Version{}, false
	}
	minor, err := strconv.Atoi(match[2])
	if err != nil {
		return Version{}, false
	}
	patch, err := strconv.Atoi(match[3])
	if err != nil {
		return Version{}, false
	}
	return Version{Major: major, Minor: minor, Patch: patch}, true
}
