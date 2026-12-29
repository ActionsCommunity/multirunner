package backend

import (
	"strings"
	"testing"

	"github.com/docker/docker/api/types"
)

func TestParseEngineVersion(t *testing.T) {
	tests := map[string]struct {
		raw        string
		want       engineVersion
		prerelease bool
	}{
		"plain":                 {raw: "6.2.0", want: engineVersion{6, 2, 0, false}},
		"two parts":             {raw: "6.2", want: engineVersion{6, 2, 0, false}},
		"v prefix":              {raw: "v6.2.0", want: engineVersion{6, 2, 0, false}},
		"surrounding space":     {raw: "  6.2.1 ", want: engineVersion{6, 2, 1, false}},
		"build metadata":        {raw: "6.2.0+ubi9", want: engineVersion{6, 2, 0, false}},
		"distribution revision": {raw: "6.2.0-1.fc42", want: engineVersion{6, 2, 0, false}},
		"rc prerelease":         {raw: "6.2.0-rc.1", want: engineVersion{6, 2, 0, true}, prerelease: true},
		"beta prerelease":       {raw: "6.2.1-beta", want: engineVersion{6, 2, 1, true}, prerelease: true},
		"numeric ten":           {raw: "6.10.0", want: engineVersion{6, 10, 0, false}},
		"seven":                 {raw: "7.0.0", want: engineVersion{7, 0, 0, false}},
		"uppercase v and build": {raw: "V5.8.3+git", want: engineVersion{5, 8, 3, false}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parseEngineVersion(tc.raw)
			if err != nil {
				t.Fatalf("parseEngineVersion(%q): %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("parseEngineVersion(%q) = %+v, want %+v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParseEngineVersionRejectsInvalid(t *testing.T) {
	for _, raw := range []string{
		"", "   ", "abc", "6", "6..2", "6.x.0", "6.2.0.1", "6.2.0-",
		"-6.2.0", "6.-2.0", "99999999999999999999999.0.0", "6.2.0rc1",
	} {
		t.Run(raw, func(t *testing.T) {
			if got, err := parseEngineVersion(raw); err == nil {
				t.Errorf("parseEngineVersion(%q) = %+v, want an error", raw, got)
			}
		})
	}
}

func TestEngineVersionCompareIsNumeric(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"6.10.0", "6.2.0", 1},
		{"6.2.0", "6.10.0", -1},
		{"5.8.3", "6.0.0", -1},
		{"6.1.0", "6.2.0", -1},
		{"6.2.0", "6.2.0", 0},
		{"6.2.1", "6.2.0", 1},
		{"7.0.0", "6.2.1", 1},
		{"6.2.0-rc.1", "6.2.0", -1},
		{"6.2.0", "6.2.0-rc.1", 1},
		{"6.2.1-rc.1", "6.2.0", 1},
		{"6.2.0-rc.1", "6.2.0-rc.2", 0},
	}
	for _, tc := range tests {
		a, err := parseEngineVersion(tc.a)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.a, err)
		}
		b, err := parseEngineVersion(tc.b)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.b, err)
		}
		if got := a.compare(b); got != tc.want {
			t.Errorf("compare(%s, %s) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func podmanDaemon(version string) types.Version {
	return types.Version{
		Version: "docker-compatible-version-must-be-ignored",
		Components: []types.ComponentVersion{
			{Name: podmanEngineComponent, Version: version},
		},
	}
}

func TestCheckInlineSeccompSupport(t *testing.T) {
	dockerEngine := types.Version{
		Version: "29.10.2",
		Components: []types.ComponentVersion{
			{Name: "Engine", Version: "29.10.2"},
			{Name: "containerd", Version: "2.2.0"},
			{Name: "runc", Version: "1.3.4"},
		},
	}
	tests := map[string]struct {
		version types.Version
		wantErr string
	}{
		"docker engine": {version: dockerEngine},
		"docker without components": {
			version: types.Version{Version: "29.10.2"},
		},
		"top-level version is not podman identity": {
			version: types.Version{Version: "6.1.0", Components: []types.ComponentVersion{{Name: "Engine", Version: "29.10.2"}}},
		},
		"podman 5.8.3":               {version: podmanDaemon("5.8.3"), wantErr: "requires Podman 6.2.0 or newer; detected Podman 5.8.3"},
		"podman 6.0.0":               {version: podmanDaemon("6.0.0"), wantErr: "requires Podman 6.2.0 or newer; detected Podman 6.0.0"},
		"podman 6.1.0":               {version: podmanDaemon("6.1.0"), wantErr: "requires Podman 6.2.0 or newer; detected Podman 6.1.0"},
		"podman 6.2.0":               {version: podmanDaemon("6.2.0")},
		"podman 6.2.1":               {version: podmanDaemon("6.2.1")},
		"podman 6.10.0":              {version: podmanDaemon("6.10.0")},
		"podman 7.0.0":               {version: podmanDaemon("7.0.0")},
		"podman v prefix":            {version: podmanDaemon("v6.2.0")},
		"podman distribution suffix": {version: podmanDaemon("6.2.0-1.fc42")},
		"podman 6.2.0-rc.1 is not 6.2.0": {
			version: podmanDaemon("6.2.0-rc.1"),
			wantErr: "detected Podman 6.2.0-rc.1",
		},
		"podman 6.2.1-rc.1 is above 6.2.0": {version: podmanDaemon("6.2.1-rc.1")},
		"podman empty version": {
			version: podmanDaemon(""),
			wantErr: "cannot be verified",
		},
		"podman garbage version": {
			version: podmanDaemon("latest"),
			wantErr: "cannot be verified",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := checkInlineSeccompSupport(tc.version)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("checkInlineSeccompSupport: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("checkInlineSeccompSupport error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}
