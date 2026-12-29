package backend

import (
	"errors"
	"strings"
	"testing"
)

type seccompStartFailure int

const (
	seccompFailureUnattributed seccompStartFailure = iota
	seccompFailureInvalidAction
	seccompFailureProfileOpen
)

const (
	dockerInvalidActionMessage = `failed to create task for container: failed to create shim task: OCI runtime create failed: runc create failed: string SCMP_ACT_NOT_A_REAL_ACTION is not a valid action for seccomp`
	podmanProfileOpenMessage   = `container create: opening seccomp profile failed: open {"defaultAction":"SCMP_ACT_NOT_A_REAL_ACTION"}: no such file or directory`
	podmanProfileNameTooLong   = `container create: opening seccomp profile failed: open {"defaultAction":"SCMP_ACT_ERRNO","archMap":[{"architecture":"SCMP_ARCH_X86_64"}]}: file name too long`
	podmanCrunInvalidAction    = `start: Error response from daemon: crun: seccomp get action ` + "`SCMP_ACT_NOT_A_REAL_ACTION`" + `: OCI runtime error`
	podmanCrunInvalidActionCLI = `unable to upgrade to tcp, received 500: Error response from daemon: preparing container de0af134d8f21743457d8403e17d604162fc8e3a22fa9dab5095aa8cad7e30e0 for attach: crun: seccomp get action ` + "`SCMP_ACT_NOT_A_REAL_ACTION`" + `: OCI runtime error`
)

func classifySeccompStartError(err error, action string) seccompStartFailure {
	if err == nil {
		return seccompFailureUnattributed
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "opening seccomp profile failed") ||
		strings.Contains(msg, "no such file or directory") ||
		strings.Contains(msg, "file name too long") {
		return seccompFailureProfileOpen
	}
	name := strings.ToLower(action)
	if strings.Contains(msg, "string "+name+" is not a valid action for seccomp") ||
		strings.Contains(msg, "seccomp get action `"+name+"`") {
		return seccompFailureInvalidAction
	}
	return seccompFailureUnattributed
}

func TestClassifySeccompStartErrorUsesDaemonMessages(t *testing.T) {
	const action = "SCMP_ACT_NOT_A_REAL_ACTION"
	tests := map[string]struct {
		message string
		action  string
		want    seccompStartFailure
	}{
		"docker rejects the action":                     {message: dockerInvalidActionMessage, action: action, want: seccompFailureInvalidAction},
		"podman cannot open the inline profile":         {message: podmanProfileOpenMessage, action: action, want: seccompFailureProfileOpen},
		"podman reports the profile name too long":      {message: podmanProfileNameTooLong, action: action, want: seccompFailureProfileOpen},
		"podman 6.2.1 crun rejects the action":          {message: podmanCrunInvalidAction, action: action, want: seccompFailureInvalidAction},
		"podman 6.2.1 crun rejection through the CLI":   {message: podmanCrunInvalidActionCLI, action: action, want: seccompFailureInvalidAction},
		"podman 6.2.1 crun names a different action":    {message: podmanCrunInvalidAction, action: "SCMP_ACT_OTHER", want: seccompFailureUnattributed},
		"crun error without the backtick-quoted action": {message: "crun: seccomp get action SCMP_ACT_NOT_A_REAL_ACTION: OCI runtime error", action: action, want: seccompFailureUnattributed},
		"docker names a different action":               {message: dockerInvalidActionMessage, action: "SCMP_ACT_OTHER", want: seccompFailureUnattributed},
		"unrelated conflict mentioning the action":      {message: "container create: name conflict for " + action, action: action, want: seccompFailureUnattributed},
		"empty message": {message: "", action: action, want: seccompFailureUnattributed},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := errors.New(tc.message)
			if tc.message == "" {
				err = nil
			}
			if got := classifySeccompStartError(err, tc.action); got != tc.want {
				t.Errorf("classifySeccompStartError = %d, want %d for %q", got, tc.want, tc.message)
			}
		})
	}
}

func TestSeccompAttributionRejectsPodmanFalsePositive(t *testing.T) {
	const action = "SCMP_ACT_NOT_A_REAL_ACTION"
	err := errors.New(podmanProfileOpenMessage)

	substringOnly := strings.Contains(strings.ToLower(err.Error()), strings.ToLower(action))
	if !substringOnly {
		t.Fatal("fixture no longer echoes the action name; the false positive is not reproduced")
	}
	if got := classifySeccompStartError(err, action); got == seccompFailureInvalidAction {
		t.Fatalf("Podman 6.1.4 profile-open failure was attributed to the invalid action")
	}
}

func TestInlineSeccompUnsupportedErrorIsDistinguishable(t *testing.T) {
	var unsupported inlineSeccompUnsupportedError

	err := checkInlineSeccompSupport(podmanDaemon("6.1.4"))
	if !errors.As(err, &unsupported) || unsupported.detected != "6.1.4" {
		t.Fatalf("Podman 6.1.4 error = %v, want inlineSeccompUnsupportedError detected 6.1.4", err)
	}
	if !strings.Contains(err.Error(), "requires Podman 6.2.0 or newer; detected Podman 6.1.4") {
		t.Errorf("message changed: %v", err)
	}

	err = checkInlineSeccompSupport(podmanDaemon("not-a-version"))
	if errors.As(err, &unsupported) {
		t.Fatalf("unparseable Podman version must not be treated as an incompatible release: %v", err)
	}
	if err == nil {
		t.Fatal("unparseable Podman version was accepted")
	}
}
