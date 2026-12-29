package backend

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/docker/docker/api/types"
)

const podmanEngineComponent = "Podman Engine"

var podmanInlineSeccompMinimum = engineVersion{major: 6, minor: 2, patch: 0}

var prereleaseTag = regexp.MustCompile(`(?i)^(alpha|beta|rc|pre|preview|dev|snapshot|nightly)`)

type engineVersion struct {
	major, minor, patch int
	prerelease          bool
}

func (v engineVersion) String() string {
	return fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch)
}

func (v engineVersion) compare(w engineVersion) int {
	for _, pair := range [3][2]int{{v.major, w.major}, {v.minor, w.minor}, {v.patch, w.patch}} {
		if pair[0] != pair[1] {
			if pair[0] < pair[1] {
				return -1
			}
			return 1
		}
	}
	switch {
	case v.prerelease == w.prerelease:
		return 0
	case v.prerelease:
		return -1
	default:
		return 1
	}
}

func parseEngineVersion(raw string) (engineVersion, error) {
	invalid := fmt.Errorf("invalid version %q", raw)
	s := strings.TrimSpace(raw)
	if s != "" && (s[0] == 'v' || s[0] == 'V') {
		s = s[1:]
	}
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	core, suffix, hasSuffix := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return engineVersion{}, invalid
	}
	var nums [3]int
	for i, part := range parts {
		n, err := parseVersionNumber(part)
		if err != nil {
			return engineVersion{}, invalid
		}
		nums[i] = n
	}
	v := engineVersion{major: nums[0], minor: nums[1], patch: nums[2]}
	if hasSuffix {
		if suffix == "" {
			return engineVersion{}, invalid
		}
		v.prerelease = prereleaseTag.MatchString(suffix)
	}
	return v, nil
}

func parseVersionNumber(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty number")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("non-numeric %q", s)
		}
	}
	return strconv.Atoi(s)
}

func podmanEngineVersion(version types.Version) (string, bool) {
	for _, component := range version.Components {
		if component.Name == podmanEngineComponent {
			return component.Version, true
		}
	}
	return "", false
}

func checkInlineSeccompSupport(version types.Version) error {
	raw, isPodman := podmanEngineVersion(version)
	if !isPodman {
		return nil
	}
	detected, err := parseEngineVersion(raw)
	if err != nil {
		return fmt.Errorf("docker.seccomp_profile cannot be verified: the daemon identifies as Podman but reports version %q; upgrade Podman to %s or newer, or remove docker.seccomp_profile", raw, podmanInlineSeccompMinimum)
	}
	if detected.compare(podmanInlineSeccompMinimum) < 0 {
		return inlineSeccompUnsupportedError{detected: strings.TrimSpace(raw)}
	}
	return nil
}

type inlineSeccompUnsupportedError struct {
	detected string
}

func (e inlineSeccompUnsupportedError) Error() string {
	return fmt.Sprintf("docker.seccomp_profile requires Podman %s or newer; detected Podman %s. Upgrade Podman or remove docker.seccomp_profile.", podmanInlineSeccompMinimum, e.detected)
}
