package backend

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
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

// runAndCollect starts a container, waits for it, and returns its exit code and
// demultiplexed stdout and stderr.
func runAndCollect(t *testing.T, be *dockerBackend, id string) (int64, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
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
	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, logs); err != nil {
		t.Fatalf("demultiplex logs: %v", err)
	}
	return status, stdout.String(), stderr.String()
}

func seccompProfileFromEnv(t *testing.T) string {
	t.Helper()
	path := os.Getenv("MULTIRUNNER_TEST_SECCOMP_PROFILE")
	if path == "" {
		t.Skip("set MULTIRUNNER_TEST_SECCOMP_PROFILE to a restrictive allowlist profile to run")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read seccomp profile: %v", err)
	}
	return string(data)
}

func requireLinuxDaemon(t *testing.T, be *dockerBackend) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	osType, err := be.OSType(ctx)
	if err != nil {
		t.Fatalf("OSType: %v", err)
	}
	if osType != "linux" {
		t.Skipf("requires a Linux daemon, got %q", osType)
	}
}

func TestDockerLinuxSeccompProfileIsEnforced(t *testing.T) {
	profile := seccompProfileFromEnv(t)
	be := dockerIntegrationBackend(t)
	requireLinuxDaemon(t, be)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := be.EnsureImage(ctx, dockerIntegrationImage); err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}

	const shmBytes = 128 * 1024 * 1024
	req := LaunchRequest{
		Name:      fmt.Sprintf("multirunner-seccomp-%d", time.Now().UnixNano()),
		Image:     dockerIntegrationImage,
		Container: ContainerSettings{ShmSizeBytes: shmBytes, SeccompProfile: profile},
	}
	cfg, host, err := be.launchConfigs(req)
	if err != nil {
		t.Fatalf("launchConfigs: %v", err)
	}
	cfg.User = "1001"
	cfg.Entrypoint = []string{"sh", "-c"}
	cfg.Cmd = []string{`grep '^Seccomp:' /proc/self/status && echo multirunner-sh-ok`}
	host.AutoRemove = false
	id := createIntegrationContainer(t, be, cfg, host, req.Name)

	inspected, err := be.cli.ContainerInspect(ctx, id)
	if err != nil {
		t.Fatalf("ContainerInspect: %v", err)
	}
	if got := inspected.HostConfig.ShmSize; got != shmBytes {
		t.Errorf("ShmSize = %d, want %d", got, shmBytes)
	}
	if want := "seccomp=" + profile; !strings.Contains(strings.Join(inspected.HostConfig.SecurityOpt, "\n"), want) {
		t.Errorf("SecurityOpt does not carry the profile contents")
	}

	status, stdout, stderr := runAndCollect(t, be, id)
	if status != 0 {
		t.Fatalf("exit code = %d, want 0; stderr:\n%s", status, stderr)
	}
	if !strings.Contains(stdout, "Seccomp:\t2") {
		t.Errorf("process is not under a seccomp filter (want Seccomp: 2); stdout:\n%s", stdout)
	}
	if !strings.Contains(stdout, "multirunner-sh-ok") {
		t.Errorf("shell did not complete under the profile; stdout:\n%s", stdout)
	}
}

func createAndStartWithProfile(t *testing.T, be *dockerBackend, name, profile string) (string, error) {
	t.Helper()
	req := LaunchRequest{
		Name:      name,
		Image:     dockerIntegrationImage,
		Container: ContainerSettings{SeccompProfile: profile},
	}
	cfg, host, err := be.launchConfigs(req)
	if err != nil {
		t.Fatalf("launchConfigs: %v", err)
	}
	cfg.Cmd = []string{"true"}
	host.AutoRemove = false
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	created, err := be.cli.ContainerCreate(ctx, cfg, host, nil, nil, name)
	if err != nil {
		return "", fmt.Errorf("create: %w", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		if err := be.cli.ContainerRemove(cleanupCtx, created.ID, container.RemoveOptions{Force: true}); err != nil && !client.IsErrNotFound(err) {
			t.Errorf("ContainerRemove(%s): %v", created.ID, err)
		}
	})
	if err := be.cli.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return created.ID, fmt.Errorf("start: %w", err)
	}
	return created.ID, nil
}

func TestDockerDaemonRejectsUnknownSeccompAction(t *testing.T) {
	be := dockerIntegrationBackend(t)
	requireLinuxDaemon(t, be)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := be.EnsureImage(ctx, dockerIntegrationImage); err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}
	const action = "SCMP_ACT_NOT_A_REAL_ACTION"
	stamp := time.Now().UnixNano()

	_, err := createAndStartWithProfile(t, be, fmt.Sprintf("multirunner-badaction-%d", stamp),
		`{"defaultAction":"`+action+`"}`)
	if err == nil {
		t.Fatal("daemon accepted an unknown seccomp action; Multirunner's structural check must not be the only guard")
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "seccomp") || (!strings.Contains(msg, strings.ToLower(action)) && !strings.Contains(msg, "not a valid action")) {
		t.Fatalf("start failed, but not because of the seccomp action: %v", err)
	}

	id, err := createAndStartWithProfile(t, be, fmt.Sprintf("multirunner-validaction-%d", stamp),
		`{"defaultAction":"SCMP_ACT_ALLOW"}`)
	if err != nil {
		t.Fatalf("control profile with a valid action failed to start, so the earlier failure cannot be attributed to the action: %v", err)
	}
	status, _, stderr := runAndCollect(t, be, id)
	if status != 0 {
		t.Fatalf("control container exit = %d, want 0; stderr:\n%s", status, stderr)
	}
}

func TestDockerLinuxChromiumSandboxRendersWithSeccompProfile(t *testing.T) {
	image := os.Getenv("MULTIRUNNER_TEST_CHROME_IMAGE")
	if image == "" {
		t.Skip("set MULTIRUNNER_TEST_CHROME_IMAGE and MULTIRUNNER_TEST_SECCOMP_PROFILE to run")
	}
	profile := seccompProfileFromEnv(t)
	be := dockerIntegrationBackend(t)
	requireLinuxDaemon(t, be)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := be.EnsureImage(ctx, image); err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}

	const marker = "multirunner-chromium-ok"
	const script = `printf '<!doctype html><title>t</title><h1>multirunner-chromium-ok</h1>' > /tmp/page.html && ` +
		`google-chrome --headless=new --no-first-run --disable-gpu --dump-dom file:///tmp/page.html`
	req := LaunchRequest{
		Name:      fmt.Sprintf("multirunner-chromium-%d", time.Now().UnixNano()),
		Image:     image,
		Container: ContainerSettings{ShmSizeBytes: 1024 * 1024 * 1024, SeccompProfile: profile},
	}
	cfg, host, err := be.launchConfigs(req)
	if err != nil {
		t.Fatalf("launchConfigs: %v", err)
	}
	cfg.User = "1001"
	cfg.Entrypoint = []string{"sh", "-c"}
	cfg.Cmd = []string{script}
	host.AutoRemove = false
	id := createIntegrationContainer(t, be, cfg, host, req.Name)

	status, stdout, stderr := runAndCollect(t, be, id)
	if status != 0 {
		t.Fatalf("Chromium exit code = %d, want 0; stderr:\n%s", status, stderr)
	}
	if !strings.Contains(stdout, "<h1>"+marker+"</h1>") {
		t.Errorf("stdout does not contain the rendered DOM marker %q; stdout:\n%s\nstderr:\n%s", marker, stdout, stderr)
	}
}
