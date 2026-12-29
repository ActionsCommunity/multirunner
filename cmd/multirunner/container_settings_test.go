package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GerardSmit/multirunner/internal/config"
)

func loadPoolForSettings(t *testing.T, poolBody string) config.Pool {
	t.Helper()
	dir := t.TempDir()
	profile := filepath.Join(dir, "seccomp.json")
	if err := os.WriteFile(profile, []byte(`{"defaultAction":"SCMP_ACT_ERRNO"}`), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	body := "github: {scope: org, owner: myorg}\nauth: {pat: ghp_x}\npools:\n  - name: chromium\n    os: linux\n" + poolBody
	body = strings.ReplaceAll(body, "PROFILE", filepath.ToSlash(profile))
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	c, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return c.Pools[0]
}

func TestNormalizedContainerSettingsCarriesShmAndSeccomp(t *testing.T) {
	p := loadPoolForSettings(t, "    container: {shm_size_mb: 1024}\n    docker: {host: h, seccomp_profile: 'PROFILE'}\n")
	got := normalizedContainerSettings(p)
	if got.ShmSizeBytes != 1_073_741_824 {
		t.Errorf("ShmSizeBytes = %d, want 1073741824", got.ShmSizeBytes)
	}
	if got.SeccompProfile != `{"defaultAction":"SCMP_ACT_ERRNO"}` {
		t.Errorf("SeccompProfile = %q, want the validated profile contents", got.SeccompProfile)
	}
}

func TestNormalizedContainerSettingsOmittedIsZero(t *testing.T) {
	p := loadPoolForSettings(t, "    docker: {host: h}\n")
	if got := normalizedContainerSettings(p); got.ShmSizeBytes != 0 || got.SeccompProfile != "" {
		t.Errorf("omitted settings = %+v, want zero shm and seccomp", got)
	}
}
