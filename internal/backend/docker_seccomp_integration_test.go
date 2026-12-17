package backend

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

func createIntegrationContainer(t *testing.T, be *dockerBackend, cfg *container.Config, host *container.HostConfig, name string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	created, err := be.cli.ContainerCreate(ctx, cfg, host, nil, nil, name)
	if err != nil {
		t.Fatalf("ContainerCreate: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		if err := be.cli.ContainerRemove(cleanupCtx, created.ID, container.RemoveOptions{Force: true}); err != nil && !client.IsErrNotFound(err) {
			t.Errorf("ContainerRemove(%s): %v", created.ID, err)
		}
	})
	return created.ID
}

func TestDockerLinuxSeccompAndShmControls(t *testing.T) {
	be := dockerIntegrationBackend(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if osType, err := be.OSType(ctx); err != nil {
		t.Fatalf("OSType: %v", err)
	} else if osType != "linux" {
		t.Skipf("seccomp and shm integration test requires a Linux daemon, got %q", osType)
	}
	if err := be.EnsureImage(ctx, dockerIntegrationImage); err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}

	const profile = `{"defaultAction":"SCMP_ACT_ALLOW"}`
	const shmBytes = 128 * 1024 * 1024
	req := LaunchRequest{
		Name:  fmt.Sprintf("multirunner-seccomp-%d", time.Now().UnixNano()),
		Image: dockerIntegrationImage,
		Container: ContainerSettings{
			ShmSizeBytes:   shmBytes,
			SeccompProfile: profile,
		},
	}
	cfg, host, err := be.launchConfigs(req)
	if err != nil {
		t.Fatalf("launchConfigs: %v", err)
	}
	cfg.Cmd = []string{"true"}
	host.AutoRemove = false
	id := createIntegrationContainer(t, be, cfg, host, req.Name)

	inspected, err := be.cli.ContainerInspect(ctx, id)
	if err != nil {
		t.Fatalf("ContainerInspect: %v", err)
	}
	if inspected.HostConfig == nil {
		t.Fatal("ContainerInspect returned no host configuration")
	}
	if got := inspected.HostConfig.ShmSize; got != shmBytes {
		t.Errorf("ShmSize = %d, want %d", got, shmBytes)
	}
	if want := "seccomp=" + profile; !strings.Contains(strings.Join(inspected.HostConfig.SecurityOpt, "\n"), want) {
		t.Errorf("SecurityOpt = %v, want it to contain %q", inspected.HostConfig.SecurityOpt, want)
	}
	if err := be.cli.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		t.Fatalf("ContainerStart with custom seccomp profile: %v", err)
	}
	statusCh, errCh := be.cli.ContainerWait(ctx, id, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		t.Fatalf("ContainerWait: %v", err)
	case st := <-statusCh:
		if st.StatusCode != 0 {
			t.Errorf("exit code = %d, want 0", st.StatusCode)
		}
	}
}

func TestDockerLinuxChromiumSandboxRendersWithSeccompProfile(t *testing.T) {
	image := os.Getenv("MULTIRUNNER_TEST_CHROME_IMAGE")
	profilePath := os.Getenv("MULTIRUNNER_TEST_SECCOMP_PROFILE")
	if image == "" || profilePath == "" {
		t.Skip("set MULTIRUNNER_TEST_CHROME_IMAGE and MULTIRUNNER_TEST_SECCOMP_PROFILE to run")
	}
	profile, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatalf("read seccomp profile: %v", err)
	}
	be := dockerIntegrationBackend(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if osType, err := be.OSType(ctx); err != nil {
		t.Fatalf("OSType: %v", err)
	} else if osType != "linux" {
		t.Skipf("Chromium integration test requires a Linux daemon, got %q", osType)
	}

	const marker = "multirunner-chromium-ok"
	const script = `printf '<!doctype html><title>t</title><h1>multirunner-chromium-ok</h1>' > /tmp/page.html && ` +
		`google-chrome --headless=new --no-first-run --disable-gpu --dump-dom file:///tmp/page.html`
	req := LaunchRequest{
		Name:  fmt.Sprintf("multirunner-chromium-%d", time.Now().UnixNano()),
		Image: image,
		Container: ContainerSettings{
			ShmSizeBytes:   1024 * 1024 * 1024,
			SeccompProfile: string(profile),
		},
	}
	cfg, host, err := be.launchConfigs(req)
	if err != nil {
		t.Fatalf("launchConfigs: %v", err)
	}
	cfg.User = "1001"
	cfg.Entrypoint = []string{"sh", "-c"}
	cfg.Cmd = []string{script}
	host.AutoRemove = false
	if err := be.EnsureImage(ctx, image); err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}
	id := createIntegrationContainer(t, be, cfg, host, req.Name)
	if err := be.cli.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		t.Fatalf("ContainerStart: %v", err)
	}
	statusCh, errCh := be.cli.ContainerWait(ctx, id, container.WaitConditionNotRunning)
	var status int64
	select {
	case err := <-errCh:
		t.Fatalf("ContainerWait: %v", err)
	case st := <-statusCh:
		status = st.StatusCode
	}

	logs, err := be.cli.ContainerLogs(ctx, id, container.LogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		t.Fatalf("ContainerLogs: %v", err)
	}
	defer logs.Close()
	out, err := io.ReadAll(logs)
	if err != nil {
		t.Fatalf("read logs: %v", err)
	}
	if status != 0 {
		t.Fatalf("Chromium exit code = %d, want 0; logs:\n%s", status, out)
	}
	if !strings.Contains(string(out), marker) {
		t.Errorf("rendered DOM does not contain %q; logs:\n%s", marker, out)
	}
}
