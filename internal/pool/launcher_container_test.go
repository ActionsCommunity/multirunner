package pool

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GerardSmit/multirunner/internal/config"
)

func TestNewLauncherCarriesShmAndSeccomp(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, "seccomp.json")
	if err := os.WriteFile(profile, []byte(`{"defaultAction":"SCMP_ACT_ERRNO"}`), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	body := strings.ReplaceAll(`github: {scope: org, owner: myorg}
auth: {pat: ghp_x}
pools:
  - name: chromium
    os: linux
    container: {shm_size_mb: 1024}
    docker: {host: h, seccomp_profile: 'PROFILE'}
`, "PROFILE", filepath.ToSlash(profile))
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	c, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	l := NewLauncher(c.Pools[0], "image", nil, nil, nil, nil, slog.Default(), Hooks{})
	if l.container.ShmSizeBytes != 1_073_741_824 {
		t.Errorf("ShmSizeBytes = %d, want 1073741824", l.container.ShmSizeBytes)
	}
	if l.container.SeccompProfile != `{"defaultAction":"SCMP_ACT_ERRNO"}` {
		t.Errorf("SeccompProfile = %q, want the validated profile contents", l.container.SeccompProfile)
	}
}
