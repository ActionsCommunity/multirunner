// Package scaleset provisions runners from a GitHub Actions runner scale set.
//
// The other provisioning modes decide when to launch a runner themselves: pool
// keeps a fixed number idle, and autoscale reacts to workflow_job events it
// polls for or receives by webhook. This mode does neither. It holds a
// long-poll session open through github.com/actions/scaleset and lets GitHub
// report how many runners the scale set should have, which is the same
// mechanism actions-runner-controller uses.
//
// Only the source of the decision changes. Runners are still ephemeral, still
// carry a JIT config, and are still started through backend.Backend, so every
// existing backend works here unchanged.
package scaleset

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"

	"github.com/GerardSmit/multirunner/internal/backend"
	"github.com/GerardSmit/multirunner/internal/runner"
)

// jitGenerator is the part of *scaleset.Client this package needs. Narrowing it
// keeps the launcher testable without a live GitHub session.
type jitGenerator interface {
	GenerateJitRunnerConfig(
		ctx context.Context,
		setting *scaleset.RunnerScaleSetJitRunnerSetting,
		scaleSetID int,
	) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	RemoveRunner(ctx context.Context, runnerID int64) error
}

// jobAcquirer claims available jobs on the active message session.
type jobAcquirer interface {
	AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error)
}

// Options configures a Launcher.
type Options struct {
	// ScaleSetID identifies the scale set this launcher provisions for.
	ScaleSetID int
	// Image is the runner container image to launch.
	Image string
	// WorkFolder is the runner work directory inside the container.
	WorkFolder string
	// Labels are informational; they are already baked into the JIT config.
	Labels []string
	// Env is injected into every runner (cache redirect, tool cache, ...).
	Env map[string]string
	// Mounts are tool-cache volumes, git mirror, and similar.
	Mounts []backend.Mount
	// Container contains normalized resource and network controls.
	Container backend.ContainerSettings
	// MaxRunners caps concurrent runners regardless of what GitHub asks for.
	// Zero means the host will honour any requested count.
	MaxRunners int
	// Ownership is attached to backend resources for restart reconciliation.
	Ownership backend.RunnerOwnership
	// Repository is known only for repository-scoped registration.
	Repository string
	Observer   runner.LifecycleObserver
	// OnStart and OnStop report runner lifecycle events.
	OnStart func()
	OnStop  func(exitCode int, err error)
	// Logger records runner lifecycle and recoverable launch and cleanup failures.
	Logger *slog.Logger
	// cleanupTimeout bounds each kill and deregistration operation.
	cleanupTimeout time.Duration
	// launchTimeout bounds JIT generation and backend launch together.
	launchTimeout time.Duration
	// reconcileInterval controls periodic reconciliation.
	reconcileInterval time.Duration
}

// Launcher implements the scale set listener's handler interface by translating
// a desired runner count into backend launches.
//
// A Launcher is safe for concurrent use.
type Launcher struct {
	ctx  context.Context
	jit  jitGenerator
	be   backend.Backend
	opts Options

	mu                   sync.Mutex
	removeMu             sync.Mutex
	acquirer             jobAcquirer
	running              map[string]*runnerState
	pendingRegistrations map[int64]string
	// Successful exits remain in the previous broker count until the matching
	// completion event and statistics are applied. Subtract them for refill.
	pendingExits map[string]int64
	completions  map[string]struct{}
	seq          int
	// desired is the count GitHub last asked for. A runner that exits frees a
	// slot straight away, but the listener only re-asks on its next message, so
	// without this the freed slot idles until then.
	desired int
	// stopped marks that Shutdown has begun. Refilling past that point would
	// start runners the shutdown is trying to tear down, and they would outlive
	// it.
	stopped         bool
	reconciliations map[string]struct{}
}

type runnerState struct {
	handle              backend.RunnerHandle
	runnerID            int64
	busy                bool
	completionAccounted bool
	occupiesCapacity    bool
	cleanupStarted      bool
	needsDeregistration bool
	registrationRemoved bool
	cleanupMu           sync.Mutex
	terminated          bool
	cleaned             bool
	stopReported        bool
	exitCode            int
	waitErr             error
	lifecycle           runner.LifecycleEvent
	terminalObserved    bool
	launchErr           error
}

// New returns a Launcher that provisions onto be.
func New(ctx context.Context, jit jitGenerator, be backend.Backend, opts Options) *Launcher {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Ownership.ScaleSetID == 0 {
		opts.Ownership.ScaleSetID = opts.ScaleSetID
	}
	if opts.Ownership.Pool == "" {
		opts.Ownership.Pool = fmt.Sprintf("scaleset-%d", opts.ScaleSetID)
	}
	if opts.Repository == "" {
		target := opts.Ownership.Target
		if parsed, err := url.Parse(target); err == nil && parsed.Host != "" {
			target = strings.Trim(parsed.Path, "/")
		}
		if parts := strings.Split(target, "/"); len(parts) == 2 && parts[0] != "" && parts[0] != "enterprises" && parts[1] != "" {
			opts.Repository = target
		}
	}
	return &Launcher{
		ctx:                  ctx,
		jit:                  jit,
		be:                   be,
		opts:                 opts,
		running:              make(map[string]*runnerState),
		pendingRegistrations: make(map[int64]string),
		pendingExits:         make(map[string]int64),
		completions:          make(map[string]struct{}),
		reconciliations:      make(map[string]struct{}),
	}
}

// allowedLocked reports how many runners may be started to reach want, given
// how many are already running and the configured cap. Callers hold l.mu.
func (l *Launcher) allowedLocked(want int) int {
	want -= len(l.pendingExits)
	have := l.runningLocked()
	if want <= have {
		return 0
	}
	start := want - have
	if l.opts.MaxRunners > 0 {
		free := l.opts.MaxRunners - have
		if free <= 0 {
			return 0
		}
		if start > free {
			start = free
		}
	}
	return start
}

// SetJobAcquirer binds the active message session so Scale can acquire jobs
// advertised in JobAvailableMessages.
func (l *Launcher) SetJobAcquirer(acquirer jobAcquirer) {
	l.mu.Lock()
	l.acquirer = acquirer
	l.mu.Unlock()
}

// Scale implements listener.Scaler for github.com/actions/scaleset/listener.
func (l *Launcher) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	if msg == nil {
		l.mu.Lock()
		desired := l.desired
		l.mu.Unlock()
		_, err := l.HandleDesiredRunnerCount(ctx, desired)
		return err
	}

	if len(msg.JobAvailableMessages) > 0 {
		ids := make([]int64, 0, len(msg.JobAvailableMessages))
		for _, job := range msg.JobAvailableMessages {
			if job != nil {
				ids = append(ids, job.RunnerRequestID)
			}
		}
		l.mu.Lock()
		acquirer := l.acquirer
		l.mu.Unlock()
		if len(ids) > 0 && acquirer != nil {
			l.opts.Logger.Info("acquiring jobs", slog.Int("count", len(ids)))
			acquired, err := acquirer.AcquireJobs(ctx, ids)
			if err != nil {
				return fmt.Errorf("acquire available jobs: %w", err)
			}
			l.opts.Logger.Info("jobs acquired", slog.Int("count", len(acquired)))
		}
	}

	for _, jobStarted := range msg.JobStartedMessages {
		if err := l.HandleJobStarted(ctx, jobStarted); err != nil {
			return fmt.Errorf("handle job started: %w", err)
		}
	}
	for _, jobCompleted := range msg.JobCompletedMessages {
		if err := l.HandleJobCompleted(ctx, jobCompleted); err != nil {
			return fmt.Errorf("handle job completed: %w", err)
		}
	}

	if msg.Statistics != nil {
		if _, err := l.HandleDesiredRunnerCount(ctx, msg.Statistics.TotalAssignedJobs); err != nil {
			return fmt.Errorf("handle desired runner count: %w", err)
		}
	}
	return nil
}

// HandleDesiredRunnerCount starts runners until the desired count is met and
// reports how many this host is actually serving. Returning a smaller number
// tells GitHub the host is at capacity rather than silently dropping work.
//
// Runners are ephemeral: each exits after one job, then convergent cleanup
// removes its registration and backend record. A runner still up may be mid-job.
func (l *Launcher) HandleDesiredRunnerCount(ctx context.Context, count int) (int, error) {
	l.mu.Lock()
	if l.stopped {
		running := l.runningLocked()
		l.mu.Unlock()
		return running, nil
	}
	// The listener invokes completion callbacks before this statistics callback.
	// Only now is it safe to stop subtracting those local exits from demand.
	for name := range l.completions {
		delete(l.pendingExits, name)
		if state := l.running[name]; state != nil {
			state.completionAccounted = true
		}
	}
	clear(l.completions)
	if count == 0 {
		clear(l.pendingExits)
	}
	l.desired = count
	l.mu.Unlock()

	if err := l.retryPendingRegistrations(ctx); err != nil {
		if isPermanentSessionError(err) {
			return l.Running(), err
		}
		l.opts.Logger.Error("unused registration cleanup retry failed; listener remains active",
			slog.Any("error", err))
	}
	if err := l.retryPendingCleanup(ctx); err != nil {
		l.mu.Lock()
		running := l.runningLocked()
		l.mu.Unlock()
		if isPermanentSessionError(err) {
			return running, err
		}
		l.opts.Logger.Error("runner cleanup retry failed; listener remains active",
			slog.Int("running", running),
			slog.Any("error", err))
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.stopped {
		return l.runningLocked(), nil
	}
	l.opts.Logger.Info("github asked for runners",
		slog.Int("desired", count),
		slog.Int("running", len(l.running)),
		slog.Int("max", l.opts.MaxRunners),
	)
	for n := l.allowedLocked(count); n > 0; n-- {
		if err := l.launchLocked(); err != nil {
			if isPermanentSessionError(err) {
				return l.runningLocked(), err
			}
			// actions/scaleset acknowledges the message before this callback.
			// Keep the listener alive so its next statistics update can retry.
			l.opts.Logger.Error("runner launch failed; listener remains active",
				slog.Int("running", l.runningLocked()),
				slog.Any("error", err))
			return l.runningLocked(), nil
		}
	}
	return l.runningLocked(), nil
}

// launchLocked generates a JIT config and starts one runner. Callers hold l.mu.
func (l *Launcher) launchLocked() (err error) {
	event := runner.LifecycleEvent{
		LocalSessionID: runner.NewLocalSessionID(), Pool: l.opts.Ownership.Pool,
		Target: l.lifecycleTarget(), Repository: l.opts.Repository, ExitCode: -1,
	}
	deferredTerminal := false
	if l.opts.Observer == nil && l.opts.OnStart != nil {
		l.opts.OnStart()
	}
	defer func() {
		if err != nil {
			if !deferredTerminal {
				l.observeTerminal(event, -1, err)
			}
			if l.opts.Observer == nil && l.opts.OnStop != nil {
				l.opts.OnStop(-1, err)
			}
		}
	}()

	l.seq++
	id, err := shortID()
	if err != nil {
		return fmt.Errorf("scaleset: generate runner name: %w", err)
	}
	name := fmt.Sprintf("mr-scaleset-%d-%s", l.opts.ScaleSetID, id)
	event.RunnerName = name
	l.observe(event, runner.LifecyclePlanned)

	launchCtx, cancel := context.WithTimeout(l.ctx, l.launchDuration())
	defer cancel()
	jit, err := l.jit.GenerateJitRunnerConfig(
		launchCtx,
		&scaleset.RunnerScaleSetJitRunnerSetting{
			Name:       name,
			WorkFolder: backend.JITWorkFolder(l.be, l.opts.WorkFolder),
		},
		l.opts.ScaleSetID,
	)
	if err != nil {
		return fmt.Errorf("scaleset: generate JIT config for %s: %w", name, err)
	}
	if jit == nil {
		return fmt.Errorf("scaleset: generate JIT config for %s returned nil", name)
	}
	if jit.Runner == nil || jit.Runner.ID == 0 {
		return fmt.Errorf("scaleset: generate JIT config for %s returned no runner identity", name)
	}
	runnerID := int64(jit.Runner.ID)
	event.GitHubRegistrationID = runnerID
	l.observe(event, runner.LifecycleRegistered)
	ownership := l.opts.Ownership
	ownership.RunnerID = runnerID

	// This is the whole integration point. The scale set listener hands back
	// the same base64 blob generate-jitconfig returns, which is exactly what
	// LaunchRequest already carries, so no backend needs to change.
	l.opts.Logger.Info("starting runner",
		slog.String("runner", name),
		slog.String("image", l.opts.Image),
		slog.Int("running", len(l.running)),
	)

	handle, err := l.be.Launch(launchCtx, backend.LaunchRequest{
		Name:             name,
		Image:            l.opts.Image,
		EncodedJITConfig: jit.EncodedJITConfig,
		WorkFolder:       l.opts.WorkFolder,
		Labels:           l.opts.Labels,
		Env:              l.opts.Env,
		Mounts:           l.opts.Mounts,
		Container:        l.opts.Container,
		Index:            l.seq,
		Ownership:        ownership,
	})
	if err != nil {
		launchErr := fmt.Errorf("scaleset: launch %s: %w", name, err)
		if handle != nil {
			event.BackendInstanceID = handle.ID()
			// A non-nil handle means the backend cannot prove the resource is
			// absent. Count it until detached cleanup confirms termination, then
			// converge registration and backend deletion in the normal order.
			state := &runnerState{
				handle:           handle,
				runnerID:         runnerID,
				occupiesCapacity: true,
				stopReported:     true,
				lifecycle:        event,
				launchErr:        launchErr,
			}
			deferredTerminal = true
			l.running[name] = state
			go func() {
				if cleanupErr := l.finishRunner(name, state, -1, nil, true); cleanupErr != nil {
					l.opts.Logger.Error("partial runner launch cleanup failed",
						slog.String("runner", name),
						slog.Any("error", cleanupErr))
				}
			}()
			return launchErr
		}
		if removeErr := l.removeRunner(context.WithoutCancel(l.ctx), int64(jit.Runner.ID)); removeErr != nil {
			l.pendingRegistrations[int64(jit.Runner.ID)] = name
			return errors.Join(launchErr, fmt.Errorf("scaleset: remove unused runner %s: %w", name, removeErr))
		}
		l.opts.Logger.Error("start runner failed", slog.String("runner", name), slog.Any("error", launchErr))
		return launchErr
	}

	event.BackendInstanceID = handle.ID()
	l.observe(event, runner.LifecycleLaunched)
	state := &runnerState{handle: handle, runnerID: runnerID, occupiesCapacity: true, lifecycle: event}
	l.running[name] = state
	go l.awaitExit(name, state)
	return nil
}

func (l *Launcher) lifecycleTarget() string {
	target := l.opts.Ownership.Target
	if parsed, err := url.Parse(target); err == nil && parsed.Host != "" {
		target = strings.Trim(parsed.Path, "/")
	}
	return strings.TrimPrefix(target, "enterprises/")
}

func (l *Launcher) observe(event runner.LifecycleEvent, kind runner.LifecycleEventType) {
	if l.opts.Observer == nil {
		return
	}
	event.Type = kind
	event.Timestamp = time.Now().UTC()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), l.cleanupDuration())
	defer cancel()
	l.opts.Observer.ObserveRunnerLifecycle(ctx, event)
}

func (l *Launcher) observeTerminal(event runner.LifecycleEvent, code int, err error) {
	event.ExitCode = code
	event.Error = runner.SanitizeLifecycleError(err)
	kind := runner.LifecycleStopped
	if err != nil {
		kind = runner.LifecycleFailed
	}
	l.observe(event, kind)
}

func (l *Launcher) launchDuration() time.Duration {
	if l.opts.launchTimeout > 0 {
		return l.opts.launchTimeout
	}
	return 2 * time.Minute
}

// awaitExit frees the slot once the runner finishes. Each runner is ephemeral,
// so exactly one exit is expected per launch.
func (l *Launcher) awaitExit(name string, state *runnerState) {
	started := time.Now()
	code, err := state.handle.Wait(context.Background())
	lived := time.Since(started)

	// A runner that fails to start is the failure mode that reads as "nothing
	// happens": GitHub holds the job, the listener re-launches on the next poll,
	// and the loop repeats. The runner's exit code is the signal - entrypoint.sh
	// waits on run.sh and propagates it - because elapsed time is not: an
	// ephemeral runner can legitimately finish a small job in seconds.
	switch {
	case err != nil:
		l.opts.Logger.Error("runner exited with an error",
			slog.String("runner", name), slog.Duration("lived", lived), slog.Any("error", err))
	case code != 0:
		l.opts.Logger.Error("runner exited without completing a job",
			slog.String("runner", name), slog.Int("exitCode", code), slog.Duration("lived", lived),
			slog.String("hint", "the job stays queued and another runner starts on the next poll; inspect the container logs for "+name+" - a runner that dies in seconds usually means the image's runner build was rejected by GitHub"))
	default:
		l.opts.Logger.Info("runner finished", slog.String("runner", name), slog.Duration("lived", lived))
	}

	if err == nil && code == 0 {
		l.mu.Lock()
		if !state.completionAccounted && l.desired > 0 {
			l.pendingExits[name] = state.runnerID
		}
		l.mu.Unlock()
	}
	if cleanupErr := l.finishRunner(name, state, code, err, err != nil); cleanupErr != nil {
		l.opts.Logger.Error("runner cleanup failed", slog.String("runner", name), slog.Any("error", cleanupErr))
	}
	// Only a runner that completed its job earns an immediate replacement. A
	// runner that died - rejected image, deprecated runner build, unusable JIT
	// config - would be replaced by another that dies the same way, as fast as
	// containers can start, each one registering a runner with GitHub first.
	// Those cases wait for the listener's next message, which paces the retry.
	if err == nil && code == 0 {
		l.refill()
	}
}

// refill starts runners for work GitHub has already asked for but that this host
// had no free slot to serve. Two runners finishing moments apart otherwise leave
// one slot filled and one idle until the listener's next message, which halves
// throughput for the rest of a queue.
//
// It never exceeds the count GitHub last asked for, so a drained queue starts
// nothing: desired is refreshed on every message, including job completions.
func (l *Launcher) refill() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped || l.ctx.Err() != nil {
		return
	}
	for n := l.allowedLocked(l.desired); n > 0; n-- {
		if err := l.launchLocked(); err != nil {
			l.opts.Logger.Error("refill after a runner exit failed", slog.Any("error", err))
			return
		}
	}
}

// HandleJobStarted records that an assignment became a running job. The runner
// was already started in response to the desired count, so there is nothing to
// provision here.
func (l *Launcher) HandleJobStarted(_ context.Context, job *scaleset.JobStarted) error {
	if job == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for name, state := range l.running {
		if (job.RunnerID != 0 && state.runnerID == int64(job.RunnerID)) ||
			(job.RunnerName != "" && name == job.RunnerName) {
			state.busy = true
			break
		}
	}
	return nil
}

// HandleJobCompleted records which exits the next broker statistics account
// for. It must not refill before those statistics arrive.
func (l *Launcher) HandleJobCompleted(_ context.Context, job *scaleset.JobCompleted) error {
	if job == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for name, state := range l.running {
		if (job.RunnerID != 0 && state.runnerID == int64(job.RunnerID)) || (job.RunnerName != "" && name == job.RunnerName) {
			l.completions[name] = struct{}{}
			return nil
		}
	}
	for name, id := range l.pendingExits {
		if (job.RunnerID != 0 && id == int64(job.RunnerID)) || (job.RunnerName != "" && name == job.RunnerName) {
			l.completions[name] = struct{}{}
			return nil
		}
	}
	return nil
}

// Running reports how many runners are currently alive.
func (l *Launcher) Running() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.runningLocked()
}

func (l *Launcher) runningLocked() int {
	running := 0
	for _, state := range l.running {
		if state.occupiesCapacity {
			running++
		}
	}
	return running
}

// Shutdown terminates runners still owned by this listener and removes their
// registrations. Each runner is cleaned up concurrently, and each kill and
// deregistration receives its own bounded context.
func (l *Launcher) Shutdown(ctx context.Context) error {
	l.mu.Lock()
	l.stopped = true
	runners := make(map[string]*runnerState, len(l.running))
	for name, state := range l.running {
		runners[name] = state
	}
	l.mu.Unlock()

	errCh := make(chan error, len(runners))
	var wg sync.WaitGroup
	for name, state := range runners {
		wg.Add(1)
		go func(name string, state *runnerState) {
			defer wg.Done()
			if err := l.finishRunner(name, state, -1, nil, true); err != nil {
				errCh <- err
			}
		}(name, state)
	}

	wg.Wait()
	close(errCh)

	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}
	if err := l.retryPendingRegistrations(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Reconcile removes registrations for backend resources carrying the complete
// ownership boundary, then removes the resources. This order leaves a
// discoverable retry record when GitHub cleanup fails.
func (l *Launcher) Reconcile(ctx context.Context) (int, error) {
	reconcileCtx, cancel := context.WithTimeout(ctx, l.cleanupDuration())
	defer cancel()
	return l.reconcile(reconcileCtx)
}

func (l *Launcher) reconcile(ctx context.Context) (int, error) {
	store := backend.OwnedRunnerStoreFor(l.be)
	if store == nil {
		return 0, fmt.Errorf("backend %q does not support scale-set ownership reconciliation", l.be.Name())
	}

	owned, err := store.ListOwnedRunners(ctx, l.opts.Ownership)
	if err != nil {
		return 0, fmt.Errorf("list owned runners: %w", err)
	}

	l.mu.Lock()
	activeResources := make(map[string]struct{}, len(l.running))
	for _, state := range l.running {
		activeResources[state.handle.ID()] = struct{}{}
	}
	l.mu.Unlock()

	reconciled := 0
	var errs []error
	for _, runner := range owned {
		if _, active := activeResources[runner.ResourceID]; active {
			continue
		}
		event, report := l.reconciliationEvent(runner)
		if err := l.removeRunner(ctx, runner.RunnerID); err != nil {
			if report {
				l.observeTerminal(event, -1, err)
			}
			errs = append(errs, fmt.Errorf("remove registration for %s: %w", runner.Name, err))
			continue
		}
		removeErr := store.RemoveOwnedRunner(ctx, runner.ResourceID)
		if removeErr != nil {
			if report {
				l.observeTerminal(event, -1, removeErr)
			}
			errs = append(errs, fmt.Errorf("remove backend runner %s: %w", runner.Name, removeErr))
			continue
		}
		if report {
			event.Conclusion = "reconciled"
			l.observeTerminal(event, 0, nil)
		}
		reconciled++
	}

	return reconciled, errors.Join(errs...)
}

func (l *Launcher) reconciliationEvent(owned backend.OwnedRunner) (runner.LifecycleEvent, bool) {
	l.mu.Lock()
	_, reported := l.reconciliations[owned.ResourceID]
	l.reconciliations[owned.ResourceID] = struct{}{}
	l.mu.Unlock()
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%s/%d/%s",
		l.opts.Ownership.Instance, l.opts.Ownership.Target, l.opts.Ownership.Pool,
		l.opts.ScaleSetID, owned.ResourceID)))
	event := runner.LifecycleEvent{
		LocalSessionID: "reconciled-" + hex.EncodeToString(sum[:16]),
		Pool:           l.opts.Ownership.Pool, Target: l.lifecycleTarget(),
		Repository: l.opts.Repository, RunnerName: owned.Name,
		GitHubRegistrationID: owned.RunnerID, BackendInstanceID: owned.ResourceID, ExitCode: -1,
	}
	if !reported {
		l.observe(event, runner.LifecyclePlanned)
	}
	return event, !reported
}
func shortID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
