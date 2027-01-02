// Package runner runs the lifecycle of a single ephemeral runner instance:
// fetch a fresh JIT config, launch it on a backend, stream its logs, and wait
// for it to finish its one job.
package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"

	"github.com/GerardSmit/multirunner/internal/backend"
	"github.com/GerardSmit/multirunner/internal/github"
)

// Spec describes one runner to launch.
type Spec struct {
	Name             string
	LocalSessionID   string
	Pool             string
	Target           string
	Repository       string
	QueuedRunID      int64
	QueuedRunAttempt int
	QueuedJobID      int64
	Observer         LifecycleObserver
	Image            string
	RunnerGroupID    int64
	Labels           []string
	WorkFolder       string
	Env              map[string]string
	Mounts           []backend.Mount
	Container        backend.ContainerSettings
	Index            int
}

// RunOnce provisions a fresh JIT config, launches the runner on the backend,
// streams its logs, and blocks until it exits (after its single job). The
// returned exit code is the runner process exit code.
func RunOnce(ctx context.Context, gh *github.Client, be backend.Backend, spec Spec, logger *slog.Logger) (code int, err error) {
	event := LifecycleEvent{
		Type:             LifecyclePlanned,
		LocalSessionID:   spec.LocalSessionID,
		Pool:             spec.Pool,
		Target:           spec.Target,
		Repository:       spec.Repository,
		RunnerName:       spec.Name,
		QueuedRunID:      spec.QueuedRunID,
		QueuedRunAttempt: spec.QueuedRunAttempt,
		QueuedJobID:      spec.QueuedJobID,
		Timestamp:        time.Now().UTC(),
		ExitCode:         -1,
	}
	observe(ctx, spec.Observer, event)
	defer func() {
		if err != nil && intentionalStop(ctx) != "" && cancellationOnly(err) {
			code, err = 0, nil
		}
		event.Timestamp = time.Now().UTC()
		event.ExitCode = code
		event.Error = sanitizeLifecycleError(err)
		if err != nil {
			event.Type = LifecycleFailed
		} else {
			event.Type = LifecycleStopped
			event.Conclusion = intentionalStop(ctx)
		}
		terminalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		observe(terminalCtx, spec.Observer, event)
	}()

	jit, err := gh.GenerateJITConfig(ctx, github.JITConfigRequest{
		Name:          spec.Name,
		RunnerGroupID: spec.RunnerGroupID,
		Labels:        spec.Labels,
		WorkFolder:    backend.JITWorkFolder(be, spec.WorkFolder),
	})
	if err != nil {
		return -1, fmt.Errorf("jit config: %w", err)
	}
	event.Type = LifecycleRegistered
	event.GitHubRegistrationID = jit.Runner.ID
	event.Timestamp = time.Now().UTC()
	observe(ctx, spec.Observer, event)

	handle, err := be.Launch(ctx, backend.LaunchRequest{
		Name:             spec.Name,
		Image:            spec.Image,
		EncodedJITConfig: jit.EncodedJITConfig,
		WorkFolder:       spec.WorkFolder,
		Labels:           spec.Labels,
		Env:              spec.Env,
		Mounts:           spec.Mounts,
		Container:        spec.Container,
		Index:            spec.Index,
	})
	if err != nil {
		launchErr := fmt.Errorf("launch: %w", err)
		if handle != nil {
			event.BackendInstanceID = handle.ID()
			// A non-nil handle means Launch could not prove the instance is absent,
			// so terminate it before reclaiming the registration. If even that
			// fails the runner may be alive and already on a job, so GitHub
			// decides, exactly as after a wait failure.
			if killErr := terminate(ctx, handle); killErr != nil {
				reclaimAfterFailedKill(ctx, gh, jit.Runner.ID, spec.Name, logger)
				return -1, errors.Join(launchErr, fmt.Errorf("kill runner: %w", killErr))
			}
		}
		if cleanupErr := deregister(ctx, gh, jit.Runner.ID, spec.Name, logger); cleanupErr != nil {
			return -1, errors.Join(launchErr, fmt.Errorf("deregister runner: %w", cleanupErr))
		}
		return -1, launchErr
	}

	event.Type = LifecycleLaunched
	event.BackendInstanceID = handle.ID()
	event.Timestamp = time.Now().UTC()
	observe(ctx, spec.Observer, event)
	logger.Info("runner launched", "name", spec.Name, "container", short(handle.ID()), "runner_id", jit.Runner.ID)

	logCtx, cancelLogs := context.WithCancel(ctx)
	go streamLogs(logCtx, handle, logger.With("runner", spec.Name))

	code, waitErr := handle.Wait(ctx)
	cancelLogs()

	if ctx.Err() != nil {
		if killErr := terminate(ctx, handle); killErr != nil {
			reclaimAfterFailedKill(ctx, gh, jit.Runner.ID, spec.Name, logger)
			return code, errors.Join(ctx.Err(), fmt.Errorf("kill runner: %w", killErr))
		}
		if cleanupErr := deregister(ctx, gh, jit.Runner.ID, spec.Name, logger); cleanupErr != nil {
			return code, errors.Join(ctx.Err(), fmt.Errorf("deregister runner: %w", cleanupErr))
		}
		if waitErr != nil && !cancellationOnly(waitErr) {
			return code, fmt.Errorf("wait: %w", waitErr)
		}
		return code, ctx.Err()
	}
	if waitErr != nil {
		// A wait error does not prove that the runner stopped. Terminate it first
		// and only remove its registration after the backend confirms the kill.
		if killErr := terminate(ctx, handle); killErr != nil {
			reclaimAfterFailedKill(ctx, gh, jit.Runner.ID, spec.Name, logger)
			return code, errors.Join(fmt.Errorf("wait: %w", waitErr), fmt.Errorf("kill runner: %w", killErr))
		}
		deregister(ctx, gh, jit.Runner.ID, spec.Name, logger)
		return code, fmt.Errorf("wait: %w", waitErr)
	}
	deregister(ctx, gh, jit.Runner.ID, spec.Name, logger)
	logger.Info("runner exited", "name", spec.Name, "exit_code", code)
	return code, nil
}

func observe(
	ctx context.Context, observer LifecycleObserver, event LifecycleEvent,
) {
	if observer != nil {
		observer.ObserveRunnerLifecycle(ctx, event)
	}
}

// cleanupTimeout bounds the detached cleanup calls made once the job context is
// already cancelled.
const cleanupTimeout = 10 * time.Second

func terminate(ctx context.Context, handle backend.RunnerHandle) error {
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	return handle.Kill(detached)
}

// deregister removes a runner registration best-effort. A registration that is
// already gone is the expected outcome for a runner that completed its job, so
// that case is not worth a warning.
func deregister(ctx context.Context, gh *github.Client, runnerID int64, name string, logger *slog.Logger) error {
	if runnerID == 0 {
		return nil
	}
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()

	err := gh.DeleteRunner(detached, runnerID)
	switch {
	case err == nil:
		logger.Debug("reclaimed unused runner registration", "name", name, "runner_id", runnerID)
	case errors.Is(err, github.ErrRunnerNotFound):
	default:
		logger.Warn("deregister runner failed", "name", name, "runner_id", runnerID, "err", err)
		return err
	}
	return nil
}

// reclaimAfterFailedKill decides what to do with the registration of a runner
// whose termination could not be confirmed. Nothing retries this cleanup and
// the next launch uses a fresh name, so a kept registration leaks forever; but
// deleting the registration of a runner that is still executing a job would
// sever that job. GitHub arbitrates: an idle or offline runner is reclaimed, a
// busy one is kept, and an unknown state keeps it and says so.
func reclaimAfterFailedKill(ctx context.Context, gh *github.Client, runnerID int64, name string, logger *slog.Logger) {
	if runnerID == 0 {
		return
	}
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()

	busy, err := gh.RunnerBusy(detached, runnerID)
	switch {
	case errors.Is(err, github.ErrRunnerNotFound):
		return
	case err != nil:
		logger.Warn("could not confirm runner state after failed kill; keeping registration",
			"name", name, "runner_id", runnerID, "err", err)
		return
	case busy:
		logger.Warn("runner still busy after failed kill; keeping registration",
			"name", name, "runner_id", runnerID)
		return
	}
	deregister(ctx, gh, runnerID, name, logger)
}

func streamLogs(ctx context.Context, handle backend.RunnerHandle, logger *slog.Logger) {
	rc, err := handle.Logs(ctx)
	if err != nil {
		logger.Debug("logs unavailable", "err", err)
		return
	}
	if rc == nil {
		return // backend provides no log stream (e.g. VM backend)
	}
	defer rc.Close()

	pr, pw := io.Pipe()
	go func() {
		// Container logs (no TTY) are multiplexed; demux stdout+stderr into pw.
		_, _ = stdcopy.StdCopy(pw, pw, rc)
		_ = pw.Close()
	}()

	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		logger.Debug("job", "line", sc.Text())
	}
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
