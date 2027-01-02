// Package autoscale scales ephemeral runners on demand: it launches runners when
// jobs are queued (via webhook events and/or API polling), up to each pool's max.
// Polling is outbound-only, so it works behind NAT where webhooks cannot reach.
package autoscale

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/GerardSmit/multirunner/internal/config"
	"github.com/GerardSmit/multirunner/internal/github"
	"github.com/GerardSmit/multirunner/internal/pool"
)

// Scaler launches runners on demand across a set of pool launchers.
type Scaler struct {
	states    []*state
	gh        github.ClientProvider
	scope     config.Scope
	pollEvery time.Duration
	logger    *slog.Logger
	baseCtx   context.Context // long-lived launch context (set in Run)
	// freed wakes the poller when a runner releases its slot, so work queued
	// behind a full pool starts now rather than on the next poll tick.
	freed     chan struct{}
	refillGap time.Duration // 0 = defaultRefillGap
}

type state struct {
	l   *pool.Launcher
	sem chan struct{} // capacity = launcher max
}

// New builds a Scaler. pollSec <= 0 disables API polling (webhook-only).
func New(ctx context.Context, launchers []*pool.Launcher, gh github.ClientProvider, scope config.Scope, pollSec int, logger *slog.Logger) *Scaler {
	if ctx == nil {
		ctx = context.Background()
	}
	states := make([]*state, len(launchers))
	for i, l := range launchers {
		states[i] = &state{l: l, sem: make(chan struct{}, l.Max())}
	}
	every := time.Duration(pollSec) * time.Second
	return &Scaler{states: states, gh: gh, scope: scope, pollEvery: every,
		logger: logger.With("component", "autoscale"), baseCtx: ctx, freed: make(chan struct{}, 1)}
}

// EnsureImages prepares every pool before a webhook can accept work.
func (s *Scaler) EnsureImages(ctx context.Context) error {
	s.baseCtx = ctx // launched runners use this long-lived context, not a request ctx
	for _, st := range s.states {
		if err := st.l.EnsureImage(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Run ensures images are present, starts the poller (if enabled), and blocks
// until ctx is cancelled.
func (s *Scaler) Run(ctx context.Context) error {
	if err := s.EnsureImages(ctx); err != nil {
		return err
	}
	return s.RunPrepared(ctx)
}

// RunPrepared starts polling after EnsureImages has completed.
func (s *Scaler) RunPrepared(ctx context.Context) error {
	s.logger.Info("autoscaler running", "pools", len(s.states), "poll", s.pollEvery.String())
	if s.pollEvery > 0 {
		s.reconcile() // initial top-up
		go s.pollLoop(ctx)
	}
	<-ctx.Done()
	return nil
}

// OnQueued launches one runner for the first matching pool with spare capacity,
// registered to repo ("owner/repo") so the runner can actually serve the job
// that triggered it. Empty or unmanaged repositories are ignored.
// Launches use the scaler's long-lived context (NOT the caller's), so a webhook
// handler returning does not cancel the runner.
func (s *Scaler) OnQueued(repo string, runID int64, labels []string) {
	if s.baseCtx.Err() != nil {
		s.logger.Debug("ignoring queued job after autoscaler shutdown", "repo", repo, "run_id", runID)
		return
	}
	client := s.gh.ClientFor(repo)
	if client == nil {
		s.logger.Warn("ignoring queued job for unmanaged repository", "repo", repo)
		return
	}
	job := github.QueuedJob{
		Client: client, Repository: repo, Labels: append([]string(nil), labels...),
	}
	requiresMetadata := false
	for _, st := range s.states {
		if labelsMatch(st.l.Labels(), labels) && st.l.RequiresWorkflowMetadata() {
			requiresMetadata = true
			break
		}
	}
	if !requiresMetadata {
		s.launchFor(job)
		return
	}
	ctx := s.baseCtx
	go func() {
		resolved, err := client.ResolveQueuedJob(ctx, repo, runID, labels)
		if err != nil {
			s.logger.Warn("ignoring queued job whose workflow metadata could not be resolved",
				"repo", repo, "run_id", runID, "err", err)
			return
		}
		s.launchFor(resolved)
	}()
}

// launchFor launches one runner for the first authorized matching pool with
// spare capacity.
func (s *Scaler) launchFor(job github.QueuedJob) {
	for _, st := range s.states {
		if st.l.Allows(job) && labelsMatch(st.l.Labels(), job.Labels) {
			if s.tryLaunch(st, job) {
				return
			}
		}
	}
	s.logger.Debug("queued job: no authorized matching pool with spare capacity",
		"repo", job.Repository, "workflow", job.WorkflowPath,
		"event", job.Event, "actor", job.Actor, "labels", job.Labels)
}

func (s *Scaler) tryLaunch(st *state, job github.QueuedJob) bool {
	select {
	case st.sem <- struct{}{}:
		target := job.Client.Target()
		s.logger.Info("scaling up", "pool", st.l.Name(), "target", target)
		go func() {
			defer func() {
				<-st.sem
				select {
				case s.freed <- struct{}{}:
				default:
				}
			}()
			if _, err := st.l.RunJob(s.baseCtx, job); err != nil && s.baseCtx.Err() == nil {
				s.logger.Error("runner failed", "pool", st.l.Name(), "err", err)
			}
		}()
		return true
	default:
		return false
	}
}

func (s *Scaler) pollLoop(ctx context.Context) {
	t := time.NewTicker(s.pollEvery)
	defer t.Stop()
	gap := s.refillGap
	if gap <= 0 {
		gap = defaultRefillGap
	}
	last := time.Now() // RunPrepared reconciled just before starting this loop
	var deferred <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-deferred:
		case <-s.freed:
			// A runner that fails at once frees its slot at once; space these
			// refills so a broken launch can't loop on the GitHub API.
			if wait := gap - time.Since(last); wait > 0 {
				if deferred == nil {
					deferred = time.After(wait)
				}
				continue
			}
		}
		deferred = nil
		last = time.Now()
		s.reconcile()
	}
}

// defaultRefillGap is the minimum spacing between reconciles a freed slot triggers.
const defaultRefillGap = 5 * time.Second

// reconcile queries queued work (repo/repos scope) and tops up runners to capacity.
// Each job carries the client for the repo that queued it, so the runner is
// registered there rather than wherever rotation happens to point.
func (s *Scaler) reconcile() {
	if s.scope != config.ScopeRepo && s.scope != config.ScopeRepos {
		return // org/enterprise: rely on webhook (no cheap queued-jobs endpoint)
	}
	jobs, err := s.gh.QueuedJobs(s.baseCtx)
	if err != nil {
		s.logger.Warn("poll queued jobs failed", "err", err)
		var pollErr *github.RepoPollError
		if errors.As(err, &pollErr) && pollErr.AllFailed() {
			return
		}
	}
	for _, job := range jobs {
		s.launchFor(job)
	}
}

// labelsMatch reports whether a pool with poolLabels can serve a job requesting
// jobLabels (the pool must carry every requested label).
//
// Matching is case-insensitive because GitHub treats runner labels that way: a
// job requesting the standard `[self-hosted, Windows, X64]` is served by a runner
// registered as `windows`/`x64`. Comparing case-sensitively here made autoscale
// silently match nothing for any workflow using GitHub's default label casing.
func labelsMatch(poolLabels, jobLabels []string) bool {
	for _, jl := range jobLabels {
		found := false
		for _, pl := range poolLabels {
			if strings.EqualFold(pl, jl) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
