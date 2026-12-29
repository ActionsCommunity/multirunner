package backend

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

func TestDockerLaunchConfigsLinuxControls(t *testing.T) {
	b := &dockerBackend{name: "docker-linux"}
	req := LaunchRequest{
		Name:             "runner",
		Image:            "runner:latest",
		EncodedJITConfig: "jit",
		Container: ContainerSettings{
			CPUCount:        2,
			MemoryBytes:     4_294_967_296,
			MemorySwapBytes: 8_589_934_592,
			DNS:             []string{"1.1.1.1", "2001:db8::1"},
		},
	}

	_, host, err := b.launchConfigs(req)
	if err != nil {
		t.Fatalf("launchConfigs: %v", err)
	}
	if host.NanoCPUs != 2_000_000_000 || host.CPUCount != 0 {
		t.Errorf("CPU resources = NanoCPUs %d, CPUCount %d", host.NanoCPUs, host.CPUCount)
	}
	if host.Memory != req.Container.MemoryBytes || host.MemorySwap != req.Container.MemorySwapBytes {
		t.Errorf("memory resources = %d/%d, want %d/%d", host.Memory, host.MemorySwap, req.Container.MemoryBytes, req.Container.MemorySwapBytes)
	}
	if len(host.DNS) != 2 || host.DNS[0] != "1.1.1.1" || host.DNS[1] != "2001:db8::1" {
		t.Errorf("DNS = %v", host.DNS)
	}
}

func TestDockerLaunchConfigsWindowsControls(t *testing.T) {
	b := &dockerBackend{name: "docker-windows", isolation: container.IsolationProcess}
	req := LaunchRequest{
		Name: "runner",
		Container: ContainerSettings{
			CPUCount:    4,
			MemoryBytes: 4_294_967_296,
			DNS:         []string{"10.0.0.10"},
		},
	}

	_, host, err := b.launchConfigs(req)
	if err != nil {
		t.Fatalf("launchConfigs: %v", err)
	}
	if host.CPUCount != 4 || host.NanoCPUs != 0 {
		t.Errorf("CPU resources = CPUCount %d, NanoCPUs %d", host.CPUCount, host.NanoCPUs)
	}
	if host.Memory != req.Container.MemoryBytes || host.MemorySwap != 0 {
		t.Errorf("memory resources = %d/%d", host.Memory, host.MemorySwap)
	}
	if len(host.DNS) != 1 || host.DNS[0] != "10.0.0.10" {
		t.Errorf("DNS = %v", host.DNS)
	}
	if host.Isolation != container.IsolationProcess {
		t.Errorf("Isolation = %q, want process", host.Isolation)
	}
}

func TestDockerLaunchConfigsOmittedControls(t *testing.T) {
	b := &dockerBackend{name: "docker-linux"}
	_, host, err := b.launchConfigs(LaunchRequest{Name: "runner"})
	if err != nil {
		t.Fatalf("launchConfigs: %v", err)
	}
	if host.NanoCPUs != 0 || host.CPUCount != 0 || host.Memory != 0 || host.MemorySwap != 0 || host.DNS != nil {
		t.Errorf("omitted controls changed Docker defaults: %+v", host.Resources)
	}
}

func TestDockerLaunchConfigsRejectsInvalidControls(t *testing.T) {
	cases := map[string]struct {
		backend string
		req     LaunchRequest
		want    string
	}{
		"negative CPU": {
			backend: "docker-linux",
			req:     LaunchRequest{Container: ContainerSettings{CPUCount: -1}},
			want:    "cpu count",
		},
		"overflowed CPU": {
			backend: "docker-linux",
			req:     LaunchRequest{Container: ContainerSettings{CPUCount: math.MaxInt64/nanoCPUsPerCPU + 1}},
			want:    "overflows",
		},
		"negative memory": {
			backend: "docker-linux",
			req:     LaunchRequest{Container: ContainerSettings{MemoryBytes: -1}},
			want:    "memory",
		},
		"swap without memory": {
			backend: "docker-linux",
			req:     LaunchRequest{Container: ContainerSettings{MemorySwapBytes: 1024}},
			want:    "requires",
		},
		"swap below memory": {
			backend: "docker-linux",
			req:     LaunchRequest{Container: ContainerSettings{MemoryBytes: 2048, MemorySwapBytes: 1024}},
			want:    "greater than or equal",
		},
		"hostname DNS": {
			backend: "docker-linux",
			req:     LaunchRequest{Container: ContainerSettings{DNS: []string{"resolver.example.com"}}},
			want:    "IP address",
		},
		"Windows swap": {
			backend: "docker-windows",
			req:     LaunchRequest{Container: ContainerSettings{MemoryBytes: 1024, MemorySwapBytes: 1024}},
			want:    "unsupported",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			b := &dockerBackend{name: tc.backend}
			_, _, err := b.launchConfigs(tc.req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("launchConfigs error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestStopOptionsLeavesTimeForStopToReturn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	opts := stopOptions(ctx)
	if opts.Timeout == nil || *opts.Timeout < 4 || *opts.Timeout > 5 {
		t.Fatalf("Timeout = %v, want 4-5 seconds for a 10s deadline", opts.Timeout)
	}

	expired, cancelExpired := context.WithTimeout(t.Context(), -time.Second)
	defer cancelExpired()
	if opts := stopOptions(expired); opts.Timeout == nil || *opts.Timeout != 0 {
		t.Fatalf("expired deadline Timeout = %v, want 0", opts.Timeout)
	}

	if opts := stopOptions(t.Context()); opts.Timeout != nil {
		t.Fatalf("no deadline Timeout = %v, want daemon default", *opts.Timeout)
	}
}
