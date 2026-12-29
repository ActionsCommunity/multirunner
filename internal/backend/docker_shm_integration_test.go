package backend

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

func parseDfPOSIX(t *testing.T, output string) (totalKiB, usedKiB, availableKiB int64) {
	t.Helper()
	if !strings.Contains(output, "1024-blocks") {
		t.Fatalf("df output lacks the POSIX header; stdout:\n%s", output)
	}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 6 || fields[5] != "/dev/shm" {
			continue
		}
		values := make([]int64, 3)
		for i := range values {
			n, err := strconv.ParseInt(fields[i+1], 10, 64)
			if err != nil {
				t.Fatalf("parse df field %q: %v", fields[i+1], err)
			}
			values[i] = n
		}
		return values[0], values[1], values[2]
	}
	t.Fatalf("df output has no /dev/shm row; stdout:\n%s", output)
	return 0, 0, 0
}

func TestDockerLinuxShmSizeIsEnforcedInsideContainer(t *testing.T) {
	be := dockerIntegrationBackend(t)
	requireLinuxDaemon(t, be)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := be.EnsureImage(ctx, dockerIntegrationImage); err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}

	const shmBytes = 128 * 1024 * 1024
	req := LaunchRequest{
		Name:      fmt.Sprintf("multirunner-shm-%d", time.Now().UnixNano()),
		Image:     dockerIntegrationImage,
		Container: ContainerSettings{ShmSizeBytes: shmBytes},
	}
	cfg, host, err := be.launchConfigs(req)
	if err != nil {
		t.Fatalf("launchConfigs: %v", err)
	}
	cfg.Entrypoint = []string{"sh", "-c"}
	cfg.Cmd = []string{"df -Pk /dev/shm"}
	host.NetworkMode = container.NetworkMode("none")
	host.AutoRemove = false
	id := createIntegrationContainer(t, be, cfg, host, req.Name)

	inspected, err := be.cli.ContainerInspect(ctx, id)
	if err != nil {
		t.Fatalf("ContainerInspect: %v", err)
	}
	if got := inspected.HostConfig.ShmSize; got != shmBytes {
		t.Errorf("HostConfig.ShmSize = %d, want %d", got, shmBytes)
	}
	if len(inspected.HostConfig.SecurityOpt) != 0 {
		t.Errorf("shm-only container received SecurityOpt %v; shm must not imply a seccomp profile", inspected.HostConfig.SecurityOpt)
	}

	status, stdout, stderr := runAndCollect(t, be, id)
	if status != 0 {
		t.Fatalf("df exit = %d, want 0; stderr:\n%s", status, stderr)
	}
	totalKiB, usedKiB, availableKiB := parseDfPOSIX(t, stdout)
	if want := int64(shmBytes / 1024); totalKiB != want {
		t.Errorf("/dev/shm total = %d KiB (%d bytes), want %d KiB (%d bytes)",
			totalKiB, totalKiB*1024, want, shmBytes)
	}
	if usedKiB < 0 || usedKiB > totalKiB {
		t.Errorf("/dev/shm used = %d KiB outside [0, total %d KiB]", usedKiB, totalKiB)
	}
	if availableKiB < 0 || availableKiB > totalKiB {
		t.Errorf("/dev/shm available = %d KiB outside [0, total %d KiB]", availableKiB, totalKiB)
	}
}
