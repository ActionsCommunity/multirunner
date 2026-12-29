package pool

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GerardSmit/multirunner/internal/backend"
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

func TestLauncherPropagatesShmAndSeccompInFixedAndAutoscaleModes(t *testing.T) {
	const profile = `{"defaultAction":"SCMP_ACT_ERRNO"}`
	dir := t.TempDir()
	profilePath := filepath.Join(dir, "seccomp.json")
	if err := os.WriteFile(profilePath, []byte(profile), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	body := strings.ReplaceAll(`github: {scope: org, owner: myorg}
auth: {pat: ghp_x}
pools:
  - name: chromium
    os: linux
    container: {shm_size_mb: 512}
    docker: {host: h, seccomp_profile: 'PROFILE'}
`, "PROFILE", filepath.ToSlash(profilePath))
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	c, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg := c.Pools[0]
	srv := successfulJITServer(t)
	client := testClient(t, srv.URL, "repo")
	want := backend.ContainerSettings{
		ShmSizeBytes:   512 * 1024 * 1024,
		SeccompProfile: profile,
	}
	for _, tc := range []struct {
		name   string
		launch func(*Launcher) (int, error)
	}{
		{"fixed", func(l *Launcher) (int, error) { return l.RunOne(context.Background()) }},
		{"autoscale", func(l *Launcher) (int, error) { return l.RunOneOn(context.Background(), client) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := &captureBackend{}
			l := NewLauncher(cfg, "img", be, &countingProvider{next: client}, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), Hooks{})
			if _, err := tc.launch(l); err != nil {
				t.Fatalf("launch: %v", err)
			}
			if got := be.request.Container; got.ShmSizeBytes != want.ShmSizeBytes || got.SeccompProfile != want.SeccompProfile {
				t.Errorf("container settings = shm %d seccomp %q, want shm %d seccomp %q",
					got.ShmSizeBytes, got.SeccompProfile, want.ShmSizeBytes, want.SeccompProfile)
			}
		})
	}
}
