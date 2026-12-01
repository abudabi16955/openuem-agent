package dsc

import (
	"strconv"
	"strings"
)

// VersionsMatch checks whether two version strings match according to MSI version semantics.
// If either version is empty, it returns true (version check cannot be strictly enforced).
// Trailing zero segments (e.g. "1.0" vs "1.0.0.0") are considered equal.
func VersionsMatch(v1, v2 string) bool {
	v1 = strings.TrimSpace(v1)
	v2 = strings.TrimSpace(v2)
	if v1 == "" || v2 == "" {
		return true
	}
	if v1 == v2 {
		return true
	}

	p1 := parseVersionSegments(v1)
	p2 := parseVersionSegments(v2)

	// If either version cannot be parsed into numbers, fall back to string comparison
	if p1 == nil || p2 == nil {
		return strings.EqualFold(v1, v2)
	}

	maxLen := len(p1)
	if len(p2) > maxLen {
		maxLen = len(p2)
	}

	for i := 0; i < maxLen; i++ {
		s1 := 0
		if i < len(p1) {
			s1 = p1[i]
		}
		s2 := 0
		if i < len(p2) {
			s2 = p2[i]
		}
		if s1 != s2 {
			return false
		}
	}
	return true
}

func parseVersionSegments(v string) []int {
	parts := strings.Split(v, ".")
	var segs []int
	for _, p := range parts {
		p = strings.TrimSpace(p)
		val, err := strconv.Atoi(p)
		if err != nil {
			return nil
		}
		segs = append(segs, val)
	}
	return segs
}
