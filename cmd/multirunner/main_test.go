package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/GerardSmit/multirunner/internal/backend"
	"github.com/GerardSmit/multirunner/internal/buildinfo"
	"github.com/GerardSmit/multirunner/internal/config"
	"github.com/GerardSmit/multirunner/internal/consoleauth"
	"github.com/GerardSmit/multirunner/internal/ghapp"
	"github.com/GerardSmit/multirunner/internal/github"
	"github.com/GerardSmit/multirunner/internal/securefile"
	"github.com/GerardSmit/multirunner/internal/winvm"
)

func TestPrepareServiceConsoleSecretCreatesOnInstallAndRequiresOnStart(t *testing.T) {
	database := filepath.Join(t.TempDir(), "history.db")
	cfg := &config.Config{}
	cfg.History.Enabled = true
	cfg.History.DatabasePath = database
	cfg.Auth.TokenPath = filepath.Join(t.TempDir(), "github-user-token.json")
	var calls []string
	checkPaths := func(path string, tokens []string) {
		t.Helper()
		if path != database || !reflect.DeepEqual(tokens, []string{cfg.Auth.TokenPath}) {
			t.Fatalf("identity paths = %q, %q", path, tokens)
		}
	}
	bootstrap := func(path string, tokens ...string) error {
		checkPaths(path, tokens)
		calls = append(calls, "bootstrap")
		return nil
	}
	prepare := func(path string, create bool, tokens ...string) error {
		checkPaths(path, tokens)
		calls = append(calls, fmt.Sprintf("prepare:%t", create))
		if err := securefile.Check(consoleauth.SecretPath(path)); err != nil {
			t.Fatalf("identity preparation preceded secure secret creation: %v", err)
		}
		return nil
	}
	if err := prepareServiceConsoleSecretWithIdentity(cfg, "start", bootstrap, prepare); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing start secret error = %v", err)
	}
	if err := prepareServiceConsoleSecretWithIdentity(cfg, "install", bootstrap, prepare); err != nil {
		t.Fatal(err)
	}
	path := consoleauth.SecretPath(database)
	if err := securefile.Check(path); err != nil {
		t.Fatalf("installed secret policy: %v", err)
	}
	if err := prepareServiceConsoleSecretWithIdentity(cfg, "start", bootstrap, prepare); err != nil {
		t.Fatal(err)
	}
	if want := []string{"bootstrap", "bootstrap", "prepare:true", "bootstrap", "prepare:false"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("identity calls = %q, want %q", calls, want)
	}
}

func TestPrepareServiceConsoleSecretPropagatesIdentityErrors(t *testing.T) {
	sentinel := errors.New("identity validation failed")
	for _, stage := range []string{"bootstrap", "prepare"} {
		t.Run(stage, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.History.Enabled = true
			cfg.History.DatabasePath = filepath.Join(t.TempDir(), "history.db")
			prepareCalled := false
			bootstrap := func(string, ...string) error {
				if stage == "bootstrap" {
					return sentinel
				}
				return nil
			}
			prepare := func(string, bool, ...string) error {
				prepareCalled = true
				return sentinel
			}
			if err := prepareServiceConsoleSecretWithIdentity(cfg, "install", bootstrap, prepare); !errors.Is(err, sentinel) {
				t.Fatalf("identity error = %v", err)
			}
			if stage == "bootstrap" {
				if prepareCalled {
					t.Fatal("identity preparation continued after bootstrap failure")
				}
				if _, err := os.Stat(consoleauth.SecretPath(cfg.History.DatabasePath)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("bootstrap failure created a secret: %v", err)
				}
			} else if !prepareCalled {
				t.Fatal("identity preparation was not reached")
			}
		})
	}
}

func TestConsoleCommandHasNoCompatibilitySubcommands(t *testing.T) {
	root := rootCmd()
	console, _, err := root.Find([]string{"console"})
	if err != nil {
		t.Fatal(err)
	}
	if len(console.Commands()) != 0 {
		t.Fatalf("console subcommands = %d, want none", len(console.Commands()))
	}
}

func TestVersionOutputIncludesVersionAndCommit(t *testing.T) {
	originalVersion, originalCommit := buildinfo.Version, buildinfo.Commit
	buildinfo.Version, buildinfo.Commit = "v1.2.3", "abc123"
	t.Cleanup(func() {
		buildinfo.Version, buildinfo.Commit = originalVersion, originalCommit
	})

	var out strings.Builder
	cmd := rootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--version"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute --version: %v", err)
	}
	if got, want := out.String(), "multirunner version v1.2.3 (commit abc123)\n"; got != want {
		t.Fatalf("--version output = %q, want %q", got, want)
	}
}

func TestNormalizedContainerSettings(t *testing.T) {
	configured := config.ContainerConfig{
		CPUs:         4,
		MemoryMB:     4096,
		MemorySwapMB: 8192,
		DNS:          []string{"1.1.1.1", "2001:db8::1"},
	}
	want := backend.ContainerSettings{
		CPUCount:        4,
		MemoryBytes:     4_294_967_296,
		MemorySwapBytes: 8_589_934_592,
		DNS:             []string{"1.1.1.1", "2001:db8::1"},
	}
	if got := normalizedContainerSettings(configured); !reflect.DeepEqual(got, want) {
		t.Errorf("normalized settings = %+v, want %+v", got, want)
	}
	if got := normalizedContainerSettings(config.ContainerConfig{}); !reflect.DeepEqual(got, backend.ContainerSettings{}) {
		t.Errorf("omitted settings = %+v, want zero value", got)
	}
}

func TestBakeCommandExposesIntegrityFlags(t *testing.T) {
	cmd := bakeCmd()
	for _, name := range []string{"iso-sha256", "runner-sha256", "vnc", "vnc-web"} {
		if cmd.Flags().Lookup(name) == nil {
			t.Errorf("bake flag --%s is missing", name)
		}
	}
}

func TestInstallerDryRunFlagsExist(t *testing.T) {
	root := rootCmd()
	found := 0
	for _, cmd := range root.Commands() {
		if !strings.HasPrefix(cmd.Name(), "install-") {
			continue
		}
		found++
		if cmd.Flags().Lookup("dry-run") == nil {
			t.Errorf("%s flag --dry-run is missing", cmd.Name())
		}
	}
	if found == 0 {
		t.Fatal("no install-* commands found")
	}
}

func TestNewBackendUsesDockerTLSConfiguration(t *testing.T) {
	pool := config.Pool{
		OS: "linux",
		Docker: config.Docker{
			Host: "tcp://127.0.0.1:2376",
			TLS: config.DockerTLS{
				CAFile: "missing-ca.pem", CertFile: "missing-cert.pem", KeyFile: "missing-key.pem",
			},
		},
	}
	if _, err := newBackend(pool); err == nil {
		t.Fatal("Linux backend ignored Docker TLS certificate paths")
	}

	pool.OS = "windows"
	pool.Docker.Isolation = "process"
	if _, err := newBackend(pool); err == nil {
		t.Fatal("Windows backend ignored Docker TLS certificate paths")
	}
}

func TestOtherMutatingCommandsExposeDryRun(t *testing.T) {
	root := rootCmd()
	if root.Flags().Lookup("dry-run") == nil {
		t.Error("default run flag --dry-run is missing")
	}
	for _, path := range [][]string{{"run"}, {"connect"}, {"bake"}, {"service", "install"}, {"service", "uninstall"}, {"service", "start"}, {"service", "stop"}, {"service", "restart"}} {
		cmd, _, err := root.Find(path)
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Flag("dry-run") == nil {
			t.Errorf("%s flag --dry-run is missing", strings.Join(path, " "))
		}
	}
}

func TestPlanRunReportsStartupMutationsWithoutCreatingThem(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	configYAML := `github:
  scope: repo
  owner: octo
  repo: hello
auth:
  pat: test
pools:
  - name: linux
    os: linux
    size: 1
    docker:
      host: unix:///var/run/docker.sock
`
	if err := os.WriteFile(configPath, []byte(configYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := planRun(&out, configPath, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"no changes", "image=", "runner registrations", "without --dry-run"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("plan missing %q:\n%s", want, out.String())
		}
	}
}

func TestRunAutoscaleReturnsWebhookBindError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	cfg := &config.Config{
		GitHub: config.GitHub{Scope: config.ScopeRepo},
		Webhook: config.Webhook{
			Listen: listener.Addr().String(),
			Path:   "/webhook",
			Secret: "test-secret",
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = runAutoscale(ctx, cfg, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "listen on") {
		t.Fatalf("runAutoscale error = %v, want webhook bind failure", err)
	}
}

type blockingPollProvider struct {
	called chan struct{}
}

func (*blockingPollProvider) ClientForSlot(int) *github.Client { return nil }
func (*blockingPollProvider) ClientFor(string) *github.Client  { return nil }
func (*blockingPollProvider) Scope() config.Scope              { return config.ScopeRepo }
func (p *blockingPollProvider) QueuedJobs(ctx context.Context) ([]github.QueuedJob, error) {
	close(p.called)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestRunAutoscaleWebhookFailureCancelsInitialPoll(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &blockingPollProvider{called: make(chan struct{})}
	cfg := &config.Config{
		GitHub:  config.GitHub{Scope: config.ScopeRepo},
		Webhook: config.Webhook{Listen: listener.Addr().String(), Path: "/webhook", Secret: "test-secret", PollIntervalSec: 1},
	}
	result := make(chan error, 1)
	go func() { result <- runAutoscale(ctx, cfg, p, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "listen on") {
			t.Fatalf("runAutoscale error = %v, want webhook bind failure", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("webhook failure did not cancel initial poll")
	}
	select {
	case <-p.called:
	default:
		t.Fatal("initial poll was not exercised")
	}
}

func TestBakeEmptyVNCWebDisablesDefaultVNC(t *testing.T) {
	cmd := bakeCmd()
	cmd.SetArgs([]string{"--vnc-web=", "--prepare-only"})
	_ = cmd.Execute()
	got, err := cmd.Flags().GetString("vnc")
	if err != nil || got != "" {
		t.Fatalf("--vnc after --vnc-web empty = %q, %v; want disabled", got, err)
	}
}

func TestQEMUHousekeepingRejectsUnexpectedISO(t *testing.T) {
	iso := filepath.Join(t.TempDir(), "windows.iso")
	if err := os.WriteFile(iso, []byte("media"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Pools: []config.Pool{{
		Name: "windows-vm", Backend: "qemu",
		QEMU: config.QEMU{
			Golden: "golden.qcow2", BakeISO: iso,
			BakeISOSHA256: strings.Repeat("0", 64),
			RunnerVersion: winvm.DefaultRunnerVersion,
		},
	}}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := runQEMUHousekeeping(t.Context(), cfg, logger); err == nil ||
		!strings.Contains(err.Error(), "windows ISO SHA256 mismatch") {
		t.Fatalf("housekeeping error = %v", err)
	}
}

func TestDoctorDoesNotCleanQEMUWorkDir(t *testing.T) {
	dir := t.TempDir()
	workDir := filepath.Join(dir, "work")
	if err := os.Mkdir(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	artifacts := []string{"runner.qcow2", "runner.iso", "runner.vars.fd", "runner.serial.log"}
	for _, name := range artifacts {
		if err := os.WriteFile(filepath.Join(workDir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	configPath := filepath.Join(dir, "config.yaml")
	configYAML := fmt.Sprintf(`github:
  scope: org
  owner: example
auth:
  pat: test
pools:
  - name: vm
    os: windows
    backend: qemu
    qemu:
      golden: %s
      work_dir: %s
`, filepath.ToSlash(filepath.Join(dir, "golden.qcow2")), filepath.ToSlash(workDir))
	if err := os.WriteFile(configPath, []byte(configYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	_ = doctor(configPath)
	for _, name := range artifacts {
		if _, err := os.Stat(filepath.Join(workDir, name)); err != nil {
			t.Errorf("doctor changed %s: %v", name, err)
		}
	}
}

func TestPreparePoolCleansQEMUOrphans(t *testing.T) {
	dir := t.TempDir()
	orphan := filepath.Join(dir, "runner.qcow2")
	if err := os.WriteFile(orphan, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	pc := config.Pool{
		Name: "vm", OS: "windows", Backend: "qemu",
		QEMU: config.QEMU{Golden: filepath.Join(dir, "missing-golden.qcow2"), WorkDir: dir},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	_, _ = preparePool(t.Context(), pc, false, false, logger)
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan still exists after service pool preparation: %v", err)
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	fn()

	if err := w.Close(); err != nil {
		t.Fatalf("close pipe: %v", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read pipe: %v", err)
	}
	return string(out)
}

func starvedConfig(provisioning config.Provisioning, size int) *config.Config {
	return &config.Config{
		GitHub: config.GitHub{
			Scope: config.ScopeRepos,
			Owner: "o",
			Repos: []string{"o/a", "o/b", "o/c"},
		},
		Provisioning: provisioning,
		Pools:        []config.Pool{{Name: "linux", OS: "linux", Size: size}},
	}
}

// TestWarnStarvedReposFlagsUndersizedPool covers the misconfiguration that made
// six of eleven repos unrunnable: in pool mode every slot pins to one repo for
// its whole life, so a pool smaller than the repo list strands the remainder.
func TestWarnStarvedReposFlagsUndersizedPool(t *testing.T) {
	var err error
	out := captureStdout(t, func() {
		err = warnStarvedRepos(starvedConfig(config.ProvisioningPool, 2))
	})
	if err == nil {
		t.Fatal("undersized pool must make doctor fail")
	}
	if !strings.Contains(out, "WARNING") {
		t.Fatalf("no warning for size=2 repos=3: %q", out)
	}
	for _, want := range []string{"size=2", "repos=3", "1 repo", "autoscale"} {
		if !strings.Contains(out, want) {
			t.Errorf("warning missing %q: %q", want, out)
		}
	}
}

func TestWarnStarvedReposSilentWhenPoolCoversEveryRepo(t *testing.T) {
	for _, size := range []int{3, 4} {
		out := captureStdout(t, func() {
			warnStarvedRepos(starvedConfig(config.ProvisioningPool, size))
		})
		if out != "" {
			t.Errorf("size=%d repos=3 warned: %q", size, out)
		}
	}
}

// TestWarnStarvedReposSilentUnderAutoscale pins the reason the warning is
// conditional: autoscale places each runner on the repo that queued the job, so
// a small pool is a capacity choice rather than a starvation bug.
func TestWarnStarvedReposSilentUnderAutoscale(t *testing.T) {
	for _, p := range []config.Provisioning{config.ProvisioningAutoscale, config.ProvisioningWebhook} {
		out := captureStdout(t, func() {
			warnStarvedRepos(starvedConfig(p, 1))
		})
		if out != "" {
			t.Errorf("provisioning=%s warned: %q", p, out)
		}
	}
}

// TestWarnStarvedReposSilentOutsideReposScope pins that single-repo, org, and
// enterprise scopes are unaffected: their runners are not pinned per repo.
func TestWarnStarvedReposSilentOutsideReposScope(t *testing.T) {
	for _, scope := range []config.Scope{config.ScopeRepo, config.ScopeOrg, config.ScopeEnterprise} {
		cfg := starvedConfig(config.ProvisioningPool, 1)
		cfg.GitHub.Scope = scope
		out := captureStdout(t, func() { warnStarvedRepos(cfg) })
		if out != "" {
			t.Errorf("scope=%s warned: %q", scope, out)
		}
	}
}

// TestCheckActionsEnabledFlagsDisabledRepos covers the misconfiguration found on
// this owner's config: six of eleven repos had Actions switched off, so they
// could never queue a job, yet the scaler polled them every interval and looked
// exactly like idle repos.
func TestCheckActionsEnabledFlagsDisabledRepos(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Only o/b has Actions on.
		on := strings.Contains(r.URL.Path, "/repos/o/b/")
		if _, err := fmt.Fprintf(w, `{"enabled":%v}`, on); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer srv.Close()

	cfg := starvedConfig(config.ProvisioningAutoscale, 3)
	cfg.GitHub.URL = srv.URL
	cfg.Auth = config.Auth{PAT: "x"}

	var err error
	out := captureStdout(t, func() { err = checkActionsEnabled(context.Background(), cfg) })
	if err == nil {
		t.Fatal("want error when repos have Actions disabled, got nil")
	}
	for _, want := range []string{"WARNING", "2 of 3", "o/a", "o/c", "Settings > Actions"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q: %q", want, out)
		}
	}
	if strings.Contains(out, "o/b,") || strings.Contains(out, ", o/b") {
		t.Errorf("enabled repo o/b listed as disabled: %q", out)
	}
}

func TestCheckActionsEnabledSilentWhenAllEnabled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, `{"enabled":true}`); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer srv.Close()

	cfg := starvedConfig(config.ProvisioningAutoscale, 3)
	cfg.GitHub.URL = srv.URL
	cfg.Auth = config.Auth{PAT: "x"}

	var err error
	out := captureStdout(t, func() { err = checkActionsEnabled(context.Background(), cfg) })
	if err != nil {
		t.Fatalf("want nil error when all repos enabled, got %v", err)
	}
	if out != "" {
		t.Errorf("warned when all repos enabled: %q", out)
	}
}

func TestCheckActionsEnabledFailsOnIncompleteRepoCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/repos/o/b/") {
			http.Error(w, `{"message":"rate limited"}`, http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{"enabled":true}`)
	}))
	defer srv.Close()

	cfg := starvedConfig(config.ProvisioningAutoscale, 3)
	cfg.GitHub.URL = srv.URL
	cfg.Auth = config.Auth{PAT: "x"}
	var err error
	out := captureStdout(t, func() { err = checkActionsEnabled(context.Background(), cfg) })
	if err == nil {
		t.Fatal("incomplete Actions check must make doctor fail")
	}
	if !strings.Contains(out, "o/b") || !strings.Contains(out, "could not check Actions") {
		t.Fatalf("incomplete output does not identify repo: %q", out)
	}
}

func TestCheckActionsEnabledChecksRepoScope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/repos/o/a/actions/permissions" {
			t.Errorf("request path = %q, want repo Actions permissions", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"enabled":false}`)
	}))
	defer srv.Close()

	cfg := starvedConfig(config.ProvisioningAutoscale, 1)
	cfg.GitHub = config.GitHub{URL: srv.URL, Scope: config.ScopeRepo, Owner: "o", Repo: "a"}
	cfg.Auth = config.Auth{PAT: "x"}
	var err error
	out := captureStdout(t, func() { err = checkActionsEnabled(context.Background(), cfg) })
	if err == nil || !strings.Contains(out, "o/a") {
		t.Fatalf("single-repo check error = %v, output = %q", err, out)
	}
}

// TestCheckActionsEnabledSkipsNonRepoScope pins that org and enterprise scopes
// make no API calls: they have no concrete per-repo target to validate.
func TestCheckActionsEnabledSkipsNonRepoScope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to %s", r.URL.Path)
	}))
	defer srv.Close()

	for _, scope := range []config.Scope{config.ScopeOrg, config.ScopeEnterprise} {
		cfg := starvedConfig(config.ProvisioningAutoscale, 3)
		cfg.GitHub.Scope = scope
		cfg.GitHub.URL = srv.URL
		cfg.Auth = config.Auth{PAT: "x"}

		var err error
		out := captureStdout(t, func() { err = checkActionsEnabled(context.Background(), cfg) })
		if err != nil {
			t.Errorf("scope=%s returned error: %v", scope, err)
		}
		if out != "" {
			t.Errorf("scope=%s produced output: %q", scope, out)
		}
	}
}

// workflowServer serves the three endpoints RepoFilePaths and RepoFile need,
// keyed by "owner/repo" then workflow filename.
func workflowServer(t *testing.T, workflows map[string]map[string]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/api/v3")
		parts := strings.Split(strings.Trim(p, "/"), "/")
		if len(parts) < 3 || parts[0] != "repos" {
			http.Error(w, "unexpected path "+p, http.StatusNotFound)
			return
		}
		name := parts[1] + "/" + parts[2]
		rest := strings.Join(parts[3:], "/")

		switch {
		case strings.HasPrefix(rest, "git/trees/"):
			var entries []string
			for f := range workflows[name] {
				entries = append(entries, fmt.Sprintf(`{"path":".github/workflows/%s","type":"blob"}`, f))
			}
			// A non-workflow blob pins that the scan filters by path, and a yml
			// one outside .github/workflows pins that it filters by directory
			// and not by extension alone.
			entries = append(entries,
				`{"path":"README.md","type":"blob"}`,
				`{"path":"deploy/runners.yml","type":"blob"}`)
			sort.Strings(entries)
			fmt.Fprintf(w, `{"tree":[%s]}`, strings.Join(entries, ","))
		case strings.HasPrefix(rest, "contents/"):
			if rest == "contents/deploy/runners.yml" {
				fmt.Fprintf(w, `{"type":"file","encoding":"base64","content":%q}`,
					base64.StdEncoding.EncodeToString([]byte("# notes on self-hosted runners\n")))
				return
			}
			file := strings.TrimPrefix(rest, "contents/.github/workflows/")
			body, ok := workflows[name][file]
			if !ok {
				http.Error(w, "no such file "+rest, http.StatusNotFound)
				return
			}
			fmt.Fprintf(w, `{"type":"file","encoding":"base64","content":%q}`,
				base64.StdEncoding.EncodeToString([]byte(body)))
		default:
			io.WriteString(w, `{"default_branch":"main"}`)
		}
	}))
}

func selfHostedConfig(t *testing.T, srv *httptest.Server) *config.Config {
	t.Helper()
	cfg := starvedConfig(config.ProvisioningAutoscale, 3)
	cfg.GitHub.URL = srv.URL
	cfg.Auth = config.Auth{PAT: "x"}
	return cfg
}

// TestWarnNoSelfHostedWorkflowsFlagsUnusedRepos covers the config that prompted
// this check: eleven repos listed, but only three had a workflow that could ever
// reach the pools. The rest ran entirely on GitHub-hosted runners, so the pools
// looked idle when they were simply never asked for anything.
func TestWarnNoSelfHostedWorkflowsFlagsUnusedRepos(t *testing.T) {
	srv := workflowServer(t, map[string]map[string]string{
		"o/a": {"ci.yml": "jobs:\n  b:\n    runs-on: ubuntu-latest\n"},
		"o/b": {"ci.yml": "jobs:\n  b:\n    runs-on: [self-hosted, Windows, X64]\n"},
		"o/c": {"ci.yml": "jobs:\n  b:\n    runs-on: macos-latest\n"},
	})
	defer srv.Close()

	out := captureStdout(t, func() {
		warnNoSelfHostedWorkflows(context.Background(), selfHostedConfig(t, srv))
	})
	for _, want := range []string{"NOTE", "2 of 3", "o/a", "o/c"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q: %q", want, out)
		}
	}
	if strings.Contains(out, "o/b,") || strings.Contains(out, ", o/b") {
		t.Errorf("self-hosted repo o/b listed as unused: %q", out)
	}
}

func TestWarnNoSelfHostedWorkflowsSilentWhenAllUsed(t *testing.T) {
	srv := workflowServer(t, map[string]map[string]string{
		"o/a": {"ci.yml": "jobs:\n  b:\n    runs-on: [self-hosted, Linux, X64]\n"},
		"o/b": {"ci.yml": "jobs:\n  b:\n    runs-on: [SELF-HOSTED, Windows, X64]\n"},
		"o/c": {"deploy.yaml": "jobs:\n  b:\n    runs-on: [Self-Hosted, Linux, ARM64]\n"},
	})
	defer srv.Close()

	out := captureStdout(t, func() {
		warnNoSelfHostedWorkflows(context.Background(), selfHostedConfig(t, srv))
	})
	if out != "" {
		t.Errorf("warned when every repo targets self-hosted: %q", out)
	}
}

func TestWarnNoSelfHostedWorkflowsFailsOnTruncatedTree(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/git/trees/") {
			_, _ = io.WriteString(w, `{"truncated":true,"tree":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"default_branch":"main"}`)
	}))
	defer srv.Close()

	var err error
	out := captureStdout(t, func() {
		err = warnNoSelfHostedWorkflows(context.Background(), selfHostedConfig(t, srv))
	})
	if err == nil {
		t.Fatal("truncated workflow scan must make doctor fail")
	}
	for _, repo := range []string{"o/a", "o/b", "o/c"} {
		if !strings.Contains(out, repo) {
			t.Errorf("truncated scan output missing %s: %q", repo, out)
		}
	}
}

// TestWarnNoSelfHostedWorkflowsIgnoresNonWorkflowFiles pins that a repo is not
// excused by the string appearing outside .github/workflows, and that a .yaml
// extension counts the same as .yml.
func TestWarnNoSelfHostedWorkflowsIgnoresNonWorkflowFiles(t *testing.T) {
	srv := workflowServer(t, map[string]map[string]string{
		"o/a": {"ci.yml": "runs-on: ubuntu-latest\n", "notes.md": "we use self-hosted runners"},
		"o/b": {"ci.yaml": "runs-on: [self-hosted]\n"},
		"o/c": {},
	})
	defer srv.Close()

	out := captureStdout(t, func() {
		warnNoSelfHostedWorkflows(context.Background(), selfHostedConfig(t, srv))
	})
	if !strings.Contains(out, "o/a") {
		t.Errorf("markdown mention excused o/a: %q", out)
	}
	if !strings.Contains(out, "o/c") {
		t.Errorf("repo with no workflows not flagged: %q", out)
	}
	if strings.Contains(out, "o/b") {
		t.Errorf(".yaml workflow not honoured for o/b: %q", out)
	}
}

func TestWarnNoSelfHostedWorkflowsChecksRepoScope(t *testing.T) {
	srv := workflowServer(t, map[string]map[string]string{
		"o/a": {"ci.yml": "runs-on: ubuntu-latest\n"},
	})
	defer srv.Close()

	cfg := selfHostedConfig(t, srv)
	cfg.GitHub.Scope = config.ScopeRepo
	cfg.GitHub.Repo = "a"
	cfg.GitHub.Repos = nil
	out := captureStdout(t, func() { warnNoSelfHostedWorkflows(context.Background(), cfg) })
	if !strings.Contains(out, "heuristic") || !strings.Contains(out, "o/a") {
		t.Fatalf("single-repo workflow output = %q", out)
	}
}

// forbiddenServer answers 403 on paths matching forbidPath (the answer GitHub
// gives an App for a permission it was never granted) and serves the repo
// otherwise.
func forbiddenServer(t *testing.T, forbidPath string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, forbidPath) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"Resource not accessible by integration"}`)
			return
		}
		_, _ = io.WriteString(w, `{"default_branch":"main"}`)
	}))
}

func forbiddenTreeServer(t *testing.T) *httptest.Server { return forbiddenServer(t, "/git/trees/") }

func deviceAuth(t *testing.T) config.Auth {
	t.Helper()
	tokenPath := filepath.Join(t.TempDir(), "token.json")
	if err := ghapp.SaveUserToken(tokenPath, &ghapp.UserToken{
		AccessToken:  "ghu_x",
		RefreshToken: "ghr_x",
		Expiry:       time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	return config.Auth{ClientID: ghapp.DefaultPersonalClientID, TokenPath: tokenPath}
}

// TestWarnNoSelfHostedWorkflowsSkipsScanForDeviceApp pins that the shared repo
// App's missing contents:read is reported as a note, not a preflight failure:
// every device-flow repo connect hits this 403, and the runners still register.
func TestWarnNoSelfHostedWorkflowsSkipsScanForDeviceApp(t *testing.T) {
	srv := forbiddenTreeServer(t)
	defer srv.Close()

	cfg := selfHostedConfig(t, srv)
	cfg.GitHub.Scope = config.ScopeRepo
	cfg.GitHub.Repo = "a"
	cfg.GitHub.Repos = nil
	cfg.Auth = deviceAuth(t)

	var err error
	out := captureStdout(t, func() { err = warnNoSelfHostedWorkflows(context.Background(), cfg) })
	if err != nil {
		t.Fatalf("device-app 403 must not fail doctor: %v (output %q)", err, out)
	}
	for _, want := range []string{"NOTE", "skipped", "o/a", "--own-app"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q: %q", want, out)
		}
	}
	if strings.Contains(out, "could not scan") {
		t.Errorf("403 under device auth still reported as a scan failure: %q", out)
	}
}

// The skip is only for the published repo App's known permission set. A PAT,
// a device flow against some other client_id, or a 403 on the repo itself
// (which the shared App's metadata:read always allows) stays a failure.
func TestWarnNoSelfHostedWorkflowsStillFailsOnOtherForbidden(t *testing.T) {
	cases := []struct {
		name   string
		forbid string
		auth   func(*testing.T) config.Auth
	}{
		{"pat", "/git/trees/", func(*testing.T) config.Auth { return config.Auth{PAT: "x"} }},
		{"custom client id", "/git/trees/", func(t *testing.T) config.Auth {
			a := deviceAuth(t)
			a.ClientID = "Iv23liSomeOtherApp"
			return a
		}},
		{"repo get forbidden", "/repos/o/a", deviceAuth},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := forbiddenServer(t, tc.forbid)
			defer srv.Close()

			cfg := selfHostedConfig(t, srv)
			cfg.GitHub.Scope = config.ScopeRepo
			cfg.GitHub.Repo = "a"
			cfg.GitHub.Repos = nil
			cfg.Auth = tc.auth(t)

			var err error
			out := captureStdout(t, func() { err = warnNoSelfHostedWorkflows(context.Background(), cfg) })
			if err == nil {
				t.Fatalf("403 must fail doctor; output %q", out)
			}
			if !strings.Contains(out, "could not scan workflows") {
				t.Errorf("output missing scan failure: %q", out)
			}
		})
	}
}

func TestWarnNoSelfHostedWorkflowsSkipsNonRepoScope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to %s", r.URL.Path)
	}))
	defer srv.Close()

	for _, scope := range []config.Scope{config.ScopeOrg, config.ScopeEnterprise} {
		cfg := selfHostedConfig(t, srv)
		cfg.GitHub.Scope = scope
		out := captureStdout(t, func() { warnNoSelfHostedWorkflows(context.Background(), cfg) })
		if out != "" {
			t.Errorf("scope=%s produced output: %q", scope, out)
		}
	}
}

func TestRemoteCheckBudgetScalesWithRepoWaves(t *testing.T) {
	cases := []struct {
		repos int
		want  time.Duration
	}{
		{0, remoteCheckTimeout},
		{1, remoteCheckTimeout},
		{repoCheckConcurrency * 4, remoteCheckTimeout},
		{repoCheckConcurrency*4 + 1, 5 * remoteRepoCheckTimeout},
		{repoCheckConcurrency * 10, 10 * remoteRepoCheckTimeout},
	}
	for _, tc := range cases {
		if got := remoteCheckBudget(tc.repos); got != tc.want {
			t.Errorf("remoteCheckBudget(%d) = %v, want %v", tc.repos, got, tc.want)
		}
	}
}

func TestTCGReasonNamesTheActualCause(t *testing.T) {
	cases := []struct {
		detected     bool
		goos, goarch string
		want         string
	}{
		{false, "linux", "amd64", "qemu.accel is set to tcg"},
		{true, "darwin", "arm64", "x86-64 hardware acceleration requires an x86-64 host"},
		{true, "linux", "amd64", "/dev/kvm is missing or not accessible to this user"},
		{true, "freebsd", "amd64", "no hardware accelerator is available on this host"},
	}
	for _, tc := range cases {
		if got := tcgReason(tc.detected, tc.goos, tc.goarch); got != tc.want {
			t.Errorf("tcgReason(%v, %s, %s) = %q, want %q", tc.detected, tc.goos, tc.goarch, got, tc.want)
		}
	}
}

// runnerAccessConfig points an org- or enterprise-scoped config at a stub server.
func runnerAccessConfig(scope config.Scope, srv *httptest.Server) *config.Config {
	return &config.Config{
		GitHub:       config.GitHub{Scope: scope, URL: srv.URL, Owner: "acme"},
		Auth:         config.Auth{PAT: "x"},
		Provisioning: config.ProvisioningPool,
		Pools:        []config.Pool{{Name: "linux", OS: "linux", Size: 1}},
	}
}

// TestCheckRunnerAccessProvesOrgAndEnterpriseCredentials covers the gap this
// check exists for: before it, org and enterprise scope made no GitHub call at
// all, so a bad token or a mistyped slug passed doctor and failed later on a
// runner host at registration time.
func TestCheckRunnerAccessProvesOrgAndEnterpriseCredentials(t *testing.T) {
	cases := []struct {
		name     string
		scope    config.Scope
		status   int
		wantErr  bool
		wantPath string
		wantOut  string
	}{
		{
			name: "org reachable", scope: config.ScopeOrg, status: http.StatusOK,
			wantPath: "/api/v3/orgs/acme/actions/runners", wantOut: "runner API reachable",
		},
		{
			name: "enterprise reachable", scope: config.ScopeEnterprise, status: http.StatusOK,
			wantPath: "/api/v3/enterprises/acme/actions/runners", wantOut: "runner API reachable",
		},
		{
			name: "org forbidden", scope: config.ScopeOrg, status: http.StatusForbidden,
			wantErr: true, wantOut: "cannot manage",
		},
		{
			name: "enterprise slug wrong", scope: config.ScopeEnterprise, status: http.StatusNotFound,
			wantErr: true, wantOut: "visible to these credentials",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath, gotQuery string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					fmt.Fprint(w, `{"total_count":0,"runners":[]}`)
				} else {
					fmt.Fprint(w, `{"message":"nope"}`)
				}
			}))
			defer srv.Close()

			var err error
			out := captureStdout(t, func() {
				err = checkRunnerAccess(context.Background(), runnerAccessConfig(tc.scope, srv))
			})
			if tc.wantErr && err == nil {
				t.Fatal("want doctor failure, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("want success, got %v", err)
			}
			if tc.wantPath != "" && gotPath != tc.wantPath {
				t.Errorf("path = %q, want %q", gotPath, tc.wantPath)
			}
			// A trailing slash would hit a different endpoint than the collection.
			if strings.HasSuffix(gotPath, "/") {
				t.Errorf("collection path must not end in a slash: %q", gotPath)
			}
			if tc.status == http.StatusOK && gotQuery != "per_page=1" {
				t.Errorf("query = %q, want per_page=1", gotQuery)
			}
			if !strings.Contains(out, tc.wantOut) {
				t.Errorf("output missing %q: %q", tc.wantOut, out)
			}
		})
	}
}

// TestCheckRunnerAccessSkipsRepoScopes keeps the check off the scopes the
// Actions and workflow phases already exercise.
func TestCheckRunnerAccessSkipsRepoScopes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected GitHub call to %s", r.URL.Path)
	}))
	defer srv.Close()

	for _, scope := range []config.Scope{config.ScopeRepo, config.ScopeRepos} {
		cfg := runnerAccessConfig(scope, srv)
		cfg.GitHub.Repo = "app"
		if err := checkRunnerAccess(context.Background(), cfg); err != nil {
			t.Errorf("scope %s: want skip, got %v", scope, err)
		}
	}
}

// TestIsTerminalRejectsNullDevice pins the property that made the previous
// os.ModeCharDevice check wrong: the null device is a character device on both
// Windows and Unix, so a CI or service job with stdin redirected there would
// have been treated as interactive and silently taken prompt defaults.
func TestIsTerminalRejectsNullDevice(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer f.Close()
	if isTerminal(f) {
		t.Errorf("%s must not count as a terminal", os.DevNull)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()
	if isTerminal(r) {
		t.Error("a pipe must not count as a terminal")
	}
}

func TestRunUntilHealthConfirmedSkipsConfirmationWhenProvisioningExitsEarly(t *testing.T) {
	failure := errors.New("provisioning failed")
	confirmed := false
	err := runUntilHealthConfirmed(t.Context(), func(context.Context) error {
		return failure
	}, func() error {
		confirmed = true
		return nil
	}, time.Hour)
	if !errors.Is(err, failure) || confirmed {
		t.Fatalf("err = %v, confirmed = %v", err, confirmed)
	}
}

func TestRunUntilHealthConfirmedConfirmsWhileProvisioningRuns(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	running := make(chan struct{})
	confirmed := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- runUntilHealthConfirmed(ctx, func(runCtx context.Context) error {
			close(running)
			<-runCtx.Done()
			return nil
		}, func() error {
			close(confirmed)
			return nil
		}, 10*time.Millisecond)
	}()
	<-running
	select {
	case <-confirmed:
	case <-time.After(5 * time.Second):
		t.Fatal("startup health was not confirmed")
	}
	cancel()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestRunUntilHealthConfirmedStopsProvisioningWhenConfirmationFails(t *testing.T) {
	failure := errors.New("commit failed")
	stopped := false
	err := runUntilHealthConfirmed(t.Context(), func(runCtx context.Context) error {
		<-runCtx.Done()
		stopped = true
		return nil
	}, func() error {
		return failure
	}, time.Millisecond)
	if !errors.Is(err, failure) || !stopped {
		t.Fatalf("err = %v, stopped = %v", err, stopped)
	}
}
