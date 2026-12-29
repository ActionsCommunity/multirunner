package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

const linkDenyProfile = `{"defaultAction":"SCMP_ACT_ALLOW","syscalls":[{"names":["link","linkat"],"action":"SCMP_ACT_ERRNO","errnoRet":1}]}`

const linkProbeScript = `grep '^Seccomp:' /proc/self/status && ` +
	`printf data > /tmp/src && echo create-ok && ` +
	`ln /tmp/src /tmp/dst && echo link-ok`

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

func runAndCollect(t *testing.T, be *dockerBackend, id string) (int64, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := be.cli.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		t.Fatalf("ContainerStart: %v", err)
	}
	return waitAndCollect(t, be, id)
}

func waitAndCollect(t *testing.T, be *dockerBackend, id string) (int64, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	statusCh, errCh := be.cli.ContainerWait(ctx, id, container.WaitConditionNotRunning)
	var status int64
	select {
	case err := <-errCh:
		t.Fatalf("ContainerWait: %v", err)
	case st := <-statusCh:
		if st.Error != nil {
			t.Fatalf("ContainerWait response error: %s", st.Error.Message)
		}
		status = st.StatusCode
	case <-ctx.Done():
		t.Fatalf("waiting for container %s: %v", id, ctx.Err())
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
		t.Fatalf("MULTIRUNNER_TEST_DOCKER_HOST must point at a Linux daemon, got %q", osType)
	}
}

func skipUnlessInlineSeccompSupported(t *testing.T, be *dockerBackend) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	version, err := be.cli.ServerVersion(ctx)
	if err != nil {
		t.Fatalf("query daemon version: %v", err)
	}
	err = checkInlineSeccompSupport(version)
	var unsupported inlineSeccompUnsupportedError
	if errors.As(err, &unsupported) {
		t.Skipf("skipped: the daemon cannot read inline seccomp profiles: %v", err)
	}
	if err != nil {
		t.Fatalf("inline seccomp capability cannot be established: %v", err)
	}
}

func runLinkProbe(t *testing.T, be *dockerBackend, name, profile string) (string, int64, string, string) {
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
	host.NetworkMode = container.NetworkMode("none")
	cfg.Entrypoint = []string{"sh", "-c"}
	cfg.Cmd = []string{linkProbeScript}
	host.AutoRemove = false
	id := createIntegrationContainer(t, be, cfg, host, name)
	status, stdout, stderr := runAndCollect(t, be, id)
	return id, status, stdout, stderr
}

func TestDockerLinuxSeccompProfileBlocksLinkSyscall(t *testing.T) {
	be := dockerIntegrationBackend(t)
	requireLinuxDaemon(t, be)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := be.EnsureImage(ctx, dockerIntegrationImage); err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}
	stamp := time.Now().UnixNano()

	skipUnlessInlineSeccompSupported(t, be)
	_, controlStatus, controlStdout, controlStderr := runLinkProbe(t, be, fmt.Sprintf("multirunner-link-control-%d", stamp), "")
	if controlStatus != 0 || !strings.Contains(controlStdout, "link-ok") {
		t.Fatalf("control under the default profile must create a hard link: exit %d\nstdout:\n%s\nstderr:\n%s",
			controlStatus, controlStdout, controlStderr)
	}

	id, status, stdout, stderr := runLinkProbe(t, be, fmt.Sprintf("multirunner-link-denied-%d", stamp), linkDenyProfile)
	inspected, err := be.cli.ContainerInspect(ctx, id)
	if err != nil {
		t.Fatalf("ContainerInspect: %v", err)
	}
	if want := "seccomp=" + linkDenyProfile; !strings.Contains(strings.Join(inspected.HostConfig.SecurityOpt, "\n"), want) {
		t.Errorf("SecurityOpt does not carry the configured profile")
	}
	if !strings.Contains(stdout, "Seccomp:\t2") {
		t.Errorf("process is not under a seccomp filter (want Seccomp: 2); stdout:\n%s", stdout)
	}
	if !strings.Contains(stdout, "create-ok") {
		t.Fatalf("file creation failed, so the link failure cannot be attributed to link; stdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if strings.Contains(stdout, "link-ok") || status == 0 {
		t.Fatalf("hard link succeeded under a profile that denies link and linkat (exit %d); stdout:\n%s", status, stdout)
	}
	if !strings.Contains(stderr, "ln:") || !strings.Contains(stderr, "Operation not permitted") {
		t.Errorf("failure is not the EPERM returned by the denied link call; stderr:\n%s", stderr)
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
	host.NetworkMode = container.NetworkMode("none")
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

	skipUnlessInlineSeccompSupported(t, be)
	_, err := createAndStartWithProfile(t, be, fmt.Sprintf("multirunner-badaction-%d", stamp),
		`{"defaultAction":"`+action+`"}`)
	if err == nil {
		t.Fatal("daemon accepted an unknown seccomp action; Multirunner's structural check must not be the only guard")
	}
	switch classifySeccompStartError(err, action) {
	case seccompFailureInvalidAction:
	case seccompFailureProfileOpen:
		t.Fatalf("the daemon could not read the profile, so the rejection is not attributable to the action: %v", err)
	default:
		t.Fatalf("start failed without an attributable invalid-action error: %v", err)
	}

	id, err := createAndStartWithProfile(t, be, fmt.Sprintf("multirunner-validaction-%d", stamp),
		`{"defaultAction":"SCMP_ACT_ALLOW"}`)
	if err != nil {
		t.Fatalf("control profile with a valid action failed to start, so the earlier failure cannot be attributed to the action: %v", err)
	}
	status, _, stderr := waitAndCollect(t, be, id)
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
	skipUnlessInlineSeccompSupported(t, be)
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
	host.NetworkMode = container.NetworkMode("none")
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
