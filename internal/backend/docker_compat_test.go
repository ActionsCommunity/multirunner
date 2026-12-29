package backend

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	dockerDaemonVersionJSON = `{"Platform":{"Name":"Docker Engine - Community"},` +
		`"Components":[{"Name":"Engine","Version":"29.10.2","Details":{"ApiVersion":"1.54","Os":"linux"}},` +
		`{"Name":"containerd","Version":"2.2.0"},{"Name":"runc","Version":"1.3.4"},{"Name":"docker-init","Version":"0.19.0"}],` +
		`"Version":"29.10.2","ApiVersion":"1.54","MinAPIVersion":"1.24","Os":"linux","Arch":"amd64","KernelVersion":"6.8.0"}`

	podmanDaemonVersionJSON = `{"Platform":{"Name":"linux/amd64/fedora-43"},` +
		`"Components":[{"Name":"Podman Engine","Version":"%s","Details":{"APIVersion":"5.0.0","Arch":"amd64",` +
		`"GoVersion":"go1.25.5","KernelVersion":"6.17.0","MinAPIVersion":"1.24","Os":"linux"}}],` +
		`"Version":"%s","ApiVersion":"1.41","MinAPIVersion":"1.24","GoVersion":"go1.25.5","Os":"linux","Arch":"amd64","KernelVersion":"6.17.0"}`
)

const compatTestProfile = `{"defaultAction":"SCMP_ACT_ERRNO"}`

type fakeDaemon struct {
	URL          string
	versionCalls *atomic.Int32
}

func newFakeDaemon(t *testing.T, versionStatus int, versionBody string) fakeDaemon {
	t.Helper()
	calls := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.41")
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/version"):
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(versionStatus)
			_, _ = w.Write([]byte(versionBody))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return fakeDaemon{URL: "tcp://" + strings.TrimPrefix(srv.URL, "http://"), versionCalls: calls}
}

func newCompatBackend(t *testing.T, host string) *dockerBackend {
	t.Helper()
	be, err := newDockerBackend("docker-linux", host, "", DockerTLSConfig{})
	if err != nil {
		t.Fatalf("newDockerBackend: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })
	return be
}

func TestDockerCheckContainerSettingsAgainstDaemonVersion(t *testing.T) {
	tests := map[string]struct {
		status       int
		body         string
		settings     ContainerSettings
		wantErr      string
		wantRequests int32
	}{
		"docker with custom profile": {
			status: 200, body: dockerDaemonVersionJSON,
			settings: ContainerSettings{SeccompProfile: compatTestProfile}, wantRequests: 1,
		},
		"docker without custom profile never queries the version": {
			status: 200, body: dockerDaemonVersionJSON,
			settings: ContainerSettings{ShmSizeBytes: 128 << 20}, wantRequests: 0,
		},
		"podman 5.8.3 with custom profile": {
			status: 200, body: fmt.Sprintf(podmanDaemonVersionJSON, "5.8.3", "5.8.3"),
			settings: ContainerSettings{SeccompProfile: compatTestProfile}, wantErr: "detected Podman 5.8.3", wantRequests: 1,
		},
		"podman 6.0.0 with custom profile": {
			status: 200, body: fmt.Sprintf(podmanDaemonVersionJSON, "6.0.0", "6.0.0"),
			settings: ContainerSettings{SeccompProfile: compatTestProfile}, wantErr: "detected Podman 6.0.0", wantRequests: 1,
		},
		"podman 6.1.0 with custom profile": {
			status: 200, body: fmt.Sprintf(podmanDaemonVersionJSON, "6.1.0", "6.1.0"),
			settings: ContainerSettings{SeccompProfile: compatTestProfile}, wantErr: "detected Podman 6.1.0", wantRequests: 1,
		},
		"podman 6.2.0 with custom profile": {
			status: 200, body: fmt.Sprintf(podmanDaemonVersionJSON, "6.2.0", "6.2.0"),
			settings: ContainerSettings{SeccompProfile: compatTestProfile}, wantRequests: 1,
		},
		"podman 6.2.1 with custom profile": {
			status: 200, body: fmt.Sprintf(podmanDaemonVersionJSON, "6.2.1", "6.2.1"),
			settings: ContainerSettings{SeccompProfile: compatTestProfile}, wantRequests: 1,
		},
		"podman 6.10.0 with custom profile": {
			status: 200, body: fmt.Sprintf(podmanDaemonVersionJSON, "6.10.0", "6.10.0"),
			settings: ContainerSettings{SeccompProfile: compatTestProfile}, wantRequests: 1,
		},
		"podman 7.0.0 with custom profile": {
			status: 200, body: fmt.Sprintf(podmanDaemonVersionJSON, "7.0.0", "7.0.0"),
			settings: ContainerSettings{SeccompProfile: compatTestProfile}, wantRequests: 1,
		},
		"podman 6.2.0-rc.1 with custom profile": {
			status: 200, body: fmt.Sprintf(podmanDaemonVersionJSON, "6.2.0-rc.1", "6.2.0-rc.1"),
			settings: ContainerSettings{SeccompProfile: compatTestProfile}, wantErr: "detected Podman 6.2.0-rc.1", wantRequests: 1,
		},
		"podman 6.1.0 with only shm size is accepted without a version check": {
			status: 200, body: fmt.Sprintf(podmanDaemonVersionJSON, "6.1.0", "6.1.0"),
			settings: ContainerSettings{ShmSizeBytes: 128 << 20}, wantRequests: 0,
		},
		"podman without parseable version": {
			status: 200, body: fmt.Sprintf(podmanDaemonVersionJSON, "", ""),
			settings: ContainerSettings{SeccompProfile: compatTestProfile}, wantErr: "cannot be verified", wantRequests: 1,
		},
		"version endpoint failure": {
			status: 500, body: `{"message":"boom"}`,
			settings: ContainerSettings{SeccompProfile: compatTestProfile}, wantErr: "query version", wantRequests: 1,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			daemon := newFakeDaemon(t, tc.status, tc.body)
			be := newCompatBackend(t, daemon.URL)
			err := be.CheckContainerSettings(t.Context(), tc.settings)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("CheckContainerSettings: %v", err)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("CheckContainerSettings error = %v, want it to contain %q", err, tc.wantErr)
				}
				if strings.Contains(err.Error(), "defaultAction") {
					t.Errorf("error leaks profile contents: %v", err)
				}
			}
			if got := daemon.versionCalls.Load(); got != tc.wantRequests {
				t.Errorf("version requests = %d, want %d", got, tc.wantRequests)
			}
		})
	}
}

func TestDockerCheckContainerSettingsReportsUnreachableDaemon(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	host := "tcp://" + strings.TrimPrefix(srv.URL, "http://")
	srv.Close()
	be := newCompatBackend(t, host)
	err := be.CheckContainerSettings(t.Context(), ContainerSettings{SeccompProfile: compatTestProfile})
	if err == nil || !strings.Contains(err.Error(), "query version") {
		t.Fatalf("CheckContainerSettings error = %v, want a version query failure", err)
	}
}
