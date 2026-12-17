package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSeccompActionNameIsStructuralNotClosedList(t *testing.T) {
	for _, action := range []string{"SCMP_ACT_ERRNO", "SCMP_ACT_ALLOW", "SCMP_ACT_NOTIFY", "SCMP_ACT_SOME_FUTURE_ACTION"} {
		t.Run(action, func(t *testing.T) {
			path := writeSeccompProfile(t, fmt.Sprintf(`{"defaultAction":%q}`, action))
			if _, err := Load(writeConfig(t, seccompConfig(path))); err != nil {
				t.Fatalf("Load rejected a structurally valid action %q: %v", action, err)
			}
		})
	}
}

func TestSeccompProfileRejectsMalformedStructure(t *testing.T) {
	cases := map[string]string{
		"lowercase action name":  `{"defaultAction":"scmp_act_errno"}`,
		"bare prefix":            `{"defaultAction":"SCMP_ACT_"}`,
		"numeric action":         `{"defaultAction":1}`,
		"null profile":           `null`,
		"syscalls not an array":  `{"defaultAction":"SCMP_ACT_ERRNO","syscalls":{}}`,
		"syscalls explicit null": `{"defaultAction":"SCMP_ACT_ERRNO","syscalls":null}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, seccompConfig(writeSeccompProfile(t, body)))); err == nil {
				t.Fatalf("Load accepted %s", name)
			}
		})
	}
}

func TestSeccompProfileRejectsOversizedFile(t *testing.T) {
	big := `{"defaultAction":"SCMP_ACT_ERRNO","padding":"` + strings.Repeat("x", maxSeccompProfileBytes) + `"}`
	if _, err := Load(writeConfig(t, seccompConfig(writeSeccompProfile(t, big)))); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("Load error = %v, want a size-limit error", err)
	}
}

func TestSeccompProfileRejectsNonRegularFilesWithoutBlocking(t *testing.T) {
	cases := map[string]func(t *testing.T) string{
		"directory": func(t *testing.T) string { return t.TempDir() },
	}
	if special := specialSeccompPath(t); special != "" {
		cases["special device or FIFO"] = func(t *testing.T) string { return special }
	}
	for name, makePath := range cases {
		t.Run(name, func(t *testing.T) {
			path := makePath(t)
			done := make(chan error, 1)
			go func() {
				_, err := Load(writeConfig(t, seccompConfig(path)))
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("Load accepted %s as a seccomp profile", name)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("Load blocked on %s", name)
			}
		})
	}
}

func TestSeccompProfileRevalidationClearsStaleContents(t *testing.T) {
	path := writeSeccompProfile(t, `{"defaultAction":"SCMP_ACT_ERRNO"}`)
	c, err := Load(writeConfig(t, seccompConfig(path)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Pools[0].Docker.SeccompProfileJSON() == "" {
		t.Fatal("precondition: first validation did not load the profile")
	}

	c.Pools[0].Docker.SeccompProfile = ""
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate after removing the profile: %v", err)
	}
	if got := c.Pools[0].Docker.SeccompProfileJSON(); got != "" {
		t.Errorf("removed profile still stored as %q", got)
	}

	c.Pools[0].Docker.SeccompProfile = path
	if err := os.WriteFile(path, []byte(`{"defaultAction":"SCMP_ACT_ERRNO","syscalls":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate after rewriting the file: %v", err)
	}
	if got := c.Pools[0].Docker.SeccompProfileJSON(); !strings.Contains(got, "syscalls") {
		t.Errorf("revalidation kept stale contents: %q", got)
	}

	c.Pools[0].Docker.SeccompProfile = filepath.Join(t.TempDir(), "gone.json")
	if err := c.Validate(); err == nil {
		t.Fatal("Validate accepted a missing profile")
	}
	if got := c.Pools[0].Docker.SeccompProfileJSON(); got != "" {
		t.Errorf("failed validation left contents %q behind", got)
	}
}

func TestSeccompProfileAcceptsOmittedSyscalls(t *testing.T) {
	path := writeSeccompProfile(t, `{"defaultAction":"SCMP_ACT_ERRNO"}`)
	c, err := Load(writeConfig(t, seccompConfig(path)))
	if err != nil {
		t.Fatalf("Load rejected a profile that omits syscalls: %v", err)
	}
	if c.Pools[0].Docker.SeccompProfileJSON() == "" {
		t.Fatal("profile contents were not loaded")
	}
}
