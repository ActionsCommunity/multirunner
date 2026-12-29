package main

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const startupPodmanVersionJSON = `{"Platform":{"Name":"linux/amd64/fedora-43"},` +
	`"Components":[{"Name":"Podman Engine","Version":"%s","Details":{"APIVersion":"5.0.0","Os":"linux"}}],` +
	`"Version":"%s","ApiVersion":"1.41","MinAPIVersion":"1.24","Os":"linux","Arch":"amd64"}`

const startupDockerVersionJSON = `{"Platform":{"Name":"Docker Engine - Community"},` +
	`"Components":[{"Name":"Engine","Version":"29.10.2","Details":{"Os":"linux"}}],` +
	`"Version":"29.10.2","ApiVersion":"1.54","MinAPIVersion":"1.24","Os":"linux","Arch":"amd64"}`

func startupFakeDaemon(t *testing.T, versionBody string) (string, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.41")
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/info"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"OSType":"linux"}`))
		case strings.HasSuffix(r.URL.Path, "/version"):
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(versionBody))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return "tcp://" + strings.TrimPrefix(srv.URL, "http://"), calls
}

func TestPreparePoolSeccompStartupCompatibility(t *testing.T) {
	podman := func(v string) string { return fmt.Sprintf(startupPodmanVersionJSON, v, v) }
	tests := map[string]struct {
		versionBody  string
		poolExtra    string
		wantErr      string
		wantVersions int32
	}{
		"podman 5.8.3 rejects custom seccomp": {
			versionBody: podman("5.8.3"), poolExtra: "    docker: {host: %s, seccomp_profile: 'PROFILE'}\n",
			wantErr:      `pool "chromium": docker.seccomp_profile requires Podman 6.2.0 or newer; detected Podman 5.8.3`,
			wantVersions: 1,
		},
		"podman 6.1.0 rejects custom seccomp": {
			versionBody: podman("6.1.0"), poolExtra: "    docker: {host: %s, seccomp_profile: 'PROFILE'}\n",
			wantErr:      `detected Podman 6.1.0`,
			wantVersions: 1,
		},
		"podman 6.2.0 accepts custom seccomp": {
			versionBody: podman("6.2.0"), poolExtra: "    docker: {host: %s, seccomp_profile: 'PROFILE'}\n",
			wantVersions: 1,
		},
		"podman 5.8.3 accepts shm size without seccomp": {
			versionBody: podman("5.8.3"), poolExtra: "    container: {shm_size_mb: 128}\n    docker: {host: %s}\n",
			wantVersions: 0,
		},
		"podman 5.8.3 accepts a pool without custom settings": {
			versionBody: podman("5.8.3"), poolExtra: "    docker: {host: %s}\n",
			wantVersions: 0,
		},
		"docker accepts custom seccomp": {
			versionBody: startupDockerVersionJSON, poolExtra: "    docker: {host: %s, seccomp_profile: 'PROFILE'}\n",
			wantVersions: 1,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			host, versionCalls := startupFakeDaemon(t, tc.versionBody)
			pc := loadPoolForSettings(t, fmt.Sprintf(tc.poolExtra, host))
			be, err := preparePool(t.Context(), pc, false, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("preparePool: %v", err)
				}
				if be == nil {
					t.Fatal("preparePool returned no backend")
				}
				_ = be.Close()
			} else {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("preparePool error = %v, want it to contain %q", err, tc.wantErr)
				}
				if be != nil {
					t.Errorf("preparePool returned a backend alongside the error")
				}
			}
			if got := versionCalls.Load(); got != tc.wantVersions {
				t.Errorf("version requests = %d, want %d", got, tc.wantVersions)
			}
		})
	}
}
