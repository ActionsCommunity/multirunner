// Command multirunner orchestrates a pool of ephemeral GitHub Actions
// self-hosted runners across one or more container backends on a single host.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/kardianos/service"
	"github.com/spf13/cobra"

	"github.com/GerardSmit/multirunner/internal/autoscale"
	"github.com/GerardSmit/multirunner/internal/backend"
	"github.com/GerardSmit/multirunner/internal/buildinfo"
	"github.com/GerardSmit/multirunner/internal/cache"
	"github.com/GerardSmit/multirunner/internal/config"
	"github.com/GerardSmit/multirunner/internal/consoleauth"
	"github.com/GerardSmit/multirunner/internal/consoleipc"
	"github.com/GerardSmit/multirunner/internal/ghapp"
	"github.com/GerardSmit/multirunner/internal/gitcache"
	"github.com/GerardSmit/multirunner/internal/github"
	"github.com/GerardSmit/multirunner/internal/hostrunner"
	"github.com/GerardSmit/multirunner/internal/metrics"
	"github.com/GerardSmit/multirunner/internal/operations"
	"github.com/GerardSmit/multirunner/internal/pool"
	"github.com/GerardSmit/multirunner/internal/restore"
	"github.com/GerardSmit/multirunner/internal/runner"
	"github.com/GerardSmit/multirunner/internal/servicehost"
	"github.com/GerardSmit/multirunner/internal/update"
	"github.com/GerardSmit/multirunner/internal/vmview"
	"github.com/GerardSmit/multirunner/internal/webhook"
	"github.com/GerardSmit/multirunner/internal/winsetup"
	"github.com/GerardSmit/multirunner/internal/winvm"
)

func main() {
	err := rootCmd().Execute()
	if err == nil {
		return
	}
	code := servicehost.FailureExitCode
	var managedErr *managedServiceError
	if errors.As(err, &managedErr) {
		var accountingErr error
		code, accountingErr = managedServiceExitCode(managedErr.configPath, managedErr.interactive, time.Now(), managedErr.Error())
		if accountingErr != nil {
			fmt.Fprintln(os.Stderr, "multirunner: recovery accounting: "+sanitizeLogText(accountingErr.Error()))
		}
	}
	os.Exit(code)
}

// remoteCheckTimeout bounds doctor's GitHub API phase. Sized for the workflow
// scan, which is the only check that scales with repo count times workflow count
// rather than repo count alone.
const remoteCheckTimeout = 90 * time.Second
const remoteRepoCheckTimeout = 20 * time.Second

func rootCmd() *cobra.Command {
	var cfgPath string
	var installDeps bool
	var runDryRun bool

	root := &cobra.Command{
		Use:     "multirunner",
		Short:   "Parallel ephemeral GitHub Actions self-hosted runner pools",
		Version: buildinfo.Current().String(),
		Long: `multirunner runs many ephemeral GitHub Actions self-hosted runners in
parallel on one host. Each runner takes a single job, then is torn down and
re-provisioned with a fresh just-in-time registration. It also bundles a
self-hosted Actions cache (v2) so actions/cache stays on your host.

Run with no command to start the orchestrator (same as "run"). If the config
file does not exist, multirunner offers guided setup on a terminal.`,
		Example: `  multirunner connect --org my-org      # one-time: create + install a GitHub App
  multirunner doctor                    # verify daemons are reachable
  multirunner run                       # start the runner pools`,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runWithSetup(cmd.OutOrStdout(), cfgPath, installDeps, runDryRun)
		},
	}
	root.PersistentFlags().StringVar(&cfgPath, "config", "config.yaml", "path to the YAML config file")
	root.Flags().BoolVar(&installDeps, "install-deps", false, "auto-install missing container daemons (elevates)")
	root.Flags().BoolVar(&runDryRun, "dry-run", false, "validate config and print startup effects without starting services or runners")

	run := &cobra.Command{
		Use:   "run",
		Short: "Run the orchestrator (default)",
		Long: `Run the orchestrator: validate each pool's container daemon, start the
self-hosted cache (if enabled), and keep every pool's ephemeral runner slots
filled, re-provisioning each runner after it finishes its one job.

Runs identically in the foreground or under a service manager (see "service").`,
		Example: `  multirunner run --config config.yaml
  multirunner run --install-deps        # install a missing Windows daemon, then run`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runWithSetup(cmd.OutOrStdout(), cfgPath, installDeps, runDryRun)
		},
	}
	run.Flags().BoolVar(&installDeps, "install-deps", false, "auto-install missing container daemons (elevates)")
	run.Flags().BoolVar(&runDryRun, "dry-run", false, "validate config and print startup effects without starting services or runners")

	doctorC := &cobra.Command{
		Use:   "doctor",
		Short: "Check daemons, repository access, and scheduling without starting runners",
		Long: `Run preflight checks against the config: for every pool, confirm its Docker/
Podman daemon is reachable and running in the expected container mode (a Linux
daemon assigned to a Windows pool, or vice versa, is reported as a problem).
For repo/repositories scope, also verify that Actions is enabled and perform a
heuristic workflow scan for the self-hosted label. The heuristic can miss custom
label and matrix expressions, but incomplete API checks still fail preflight.
Exits non-zero if any required check is incomplete or misconfigured.`,
		Example: "  multirunner doctor --config config.yaml",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			abs, err := filepath.Abs(cfgPath)
			if err != nil {
				return err
			}
			return doctor(abs)
		},
	}

	var connOrg, connRepo, connName, connKeyOut, connWebhookURL string
	var connPort int
	var connDryRun, connDetect, connNonInteractive, connOwnApp, connDevice bool
	connectC := &cobra.Command{
		Use:   "connect",
		Short: "Authorize multirunner against GitHub and write auth to the config",
		Long: `Connect multirunner to GitHub. By default this uses the shared "Multirunner
Connect" GitHub App via the device flow: connect prints a code, you enter it at
https://github.com/login/device and authorize the App, and multirunner saves the
resulting user access token (which rotates on refresh) in a sidecar next to the
config and writes auth.client_id + auth.token_path (any existing pat and
installation-App keys are removed). No App is created, no browser redirect, and
no local port is opened. The token is tied to the authorizing user and stops
working when their access to the org does.

Pass --own-app to instead create a dedicated GitHub App in your org/account via
the manifest flow: a browser opens GitHub's "create App" page pre-filled with a
manifest derived from what the host will do (self-hosted runner admin, plus
actions:read and contents:read as needed); after you create and install the App,
multirunner captures the App id, private key, installation id, and webhook
secret, writes the private key next to your config, and updates the config to use
the App. This yields an org-owned installation credential that survives an
individual leaving the org. When GitHub returns a webhook secret it is written
next to the private key as multirunner-app.webhook-secret (mode 0600); wire
webhook.secret to an env var holding that file's contents rather than inlining it.

Specify exactly one target: --org for an org-scoped connection, or --repo
owner/name for a repo-scoped one. On a terminal, connect prompts for a missing
target. --webhook-url, --detect, --name, --key-out and --port apply only to
--own-app; --non-interactive skips every prompt.`,
		Example: `  multirunner connect --org my-org
  multirunner connect --repo my-org/my-repo --config config.yaml
  multirunner connect --org my-org --own-app`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			abs, err := filepath.Abs(cfgPath)
			if err != nil {
				return err
			}
			f := connectFlags{
				org: connOrg, repo: connRepo, name: connName, keyOut: connKeyOut,
				port: connPort, webhookURL: connWebhookURL,
				detect: connDetect,
			}
			out := cmd.OutOrStdout()
			interactive := isTerminal(os.Stdin) && !connNonInteractive

			// Dry-run previews a plan and never prompts; --own-app selects the
			// manifest preview, otherwise the device flow is described.
			if connDryRun {
				if connOwnApp {
					return connectPlan(out, abs, f)
				}
				return connectDevicePlan(out, abs, f, changedManifestFlags(cmd))
			}

			// The credential-ownership question is step 1 of the interactive flow.
			// It is skipped when the user already chose with --own-app or when there
			// is no terminal, and both branches then continue the same numbering.
			// Off a terminal, the device flow prints a user code nobody is
			// watching: it lands in CI or service logs, and whoever reads it can
			// authorize their own account into this host before the poll gives up.
			// Choosing that has to be deliberate.
			if !interactive && !connOwnApp && !connDevice {
				return fmt.Errorf("connect needs a terminal to choose an authentication model.\n" +
					"Pass --own-app to create a dedicated GitHub App, or --device to print a device code\n" +
					"(only safe where the output is not logged: anyone who reads the code can authorize instead of you)")
			}

			// One reader for the whole flow. Wrapping os.Stdin separately per
			// prompt drops whatever the first wrapper buffered past its newline,
			// which loses every line but the first of a pasted answer.
			stdin := bufio.NewReader(os.Stdin)

			ownApp := connOwnApp
			var st *steps
			if !connOwnApp && interactive {
				st = newSteps(out, 3)
				ownApp = wantOwnApp(stdin, st, interactive)
			}
			if ownApp {
				return connectCmd(abs, f, stdin, out, interactive, st)
			}
			return connectDeviceCmd(abs, f, changedManifestFlags(cmd), stdin, out, interactive, st)
		},
	}
	connectC.Flags().BoolVar(&connDryRun, "dry-run", false, "print the GitHub and local changes without contacting GitHub or writing files")
	connectC.Flags().BoolVar(&connOwnApp, "own-app", false, "create a dedicated GitHub App via the manifest flow instead of the shared-App device flow")
	connectC.Flags().StringVar(&connOrg, "org", "", "GitHub org login (org-scoped connection)")
	connectC.Flags().StringVar(&connRepo, "repo", "", "owner/repo (repo-scoped connection)")
	connectC.Flags().StringVar(&connName, "name", "multirunner", "GitHub App name (--own-app only)")
	connectC.Flags().IntVar(&connPort, "port", 0, "local callback port, 0 = auto (--own-app only)")
	connectC.Flags().StringVar(&connKeyOut, "key-out", "", "path to write the App private key (--own-app only)")
	connectC.Flags().StringVar(&connWebhookURL, "webhook-url", "", "public https URL for workflow_job delivery, enables an active webhook (--own-app only)")
	connectC.Flags().BoolVar(&connDetect, "detect", false, "also request contents:read so `multirunner detect --repo` works (--own-app only)")
	connectC.Flags().BoolVar(&connDevice, "device", false, "off a terminal, authorize with a printed device code instead of failing (the code must not reach a log)")
	connectC.Flags().BoolVar(&connNonInteractive, "non-interactive", false, "never prompt; fail instead of asking")

	var winDataRoot string
	var winDaemonDryRun bool
	winDaemon := &cobra.Command{
		Use:   "install-windows-daemon",
		Short: "Install the standalone Windows-container dockerd (elevates)",
		Long: `Install a standalone Moby dockerd in Windows-container mode as a service, so
multirunner can run Windows runners without Docker Desktop. Triggers a UAC
prompt, enables the Windows Containers feature (may require a reboot), and
registers the daemon on its own named pipe (npipe:////./pipe/docker_engine_windows)
so it coexists with Podman/Docker Desktop and the WSL Linux daemon. Windows only.
Use --dry-run first to inspect host state and print the plan without elevation.`,
		Example: `  multirunner install-windows-daemon --dry-run
  multirunner install-windows-daemon --data-root D:\containers`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if winDaemonDryRun {
				return winsetup.PlanWindowsDaemon(winsetup.InstallOptions{DataRoot: winDataRoot})
			}
			return winsetup.Install(winsetup.InstallOptions{DataRoot: winDataRoot})
		},
	}
	winDaemon.Flags().BoolVar(&winDaemonDryRun, "dry-run", false, "inspect the host and print planned changes without elevation or mutation")
	winDaemon.Flags().StringVar(&winDataRoot, "data-root", "",
		"where the daemon stores images and containers "+
			"(default %ProgramData%\\multirunner\\docker\\data); "+
			"point at an existing store to keep its images")

	var containerdDryRun bool
	installContainerd := &cobra.Command{
		Use:   "install-containerd",
		Short: "Install containerd + runhcs + nerdctl for Windows containers (elevates)",
		Long: `Install containerd, the runhcs shim, nerdctl, and the Windows CNI plugins as
a service so multirunner can run Windows-container runners (pool backend:
containerd). Triggers a UAC prompt, enables the Containers + Hyper-V features
(may require a reboot), and registers containerd on \\.\pipe\containerd-containerd.
Process isolation is used on Windows Server, Hyper-V isolation on client. Windows only.
Use --dry-run first to inspect host state and print the plan without elevation.`,
		Example: `  multirunner install-containerd --dry-run
  multirunner install-containerd`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if containerdDryRun {
				return winsetup.PlanContainerd()
			}
			return winsetup.InstallContainerd()
		},
	}
	installContainerd.Flags().BoolVar(&containerdDryRun, "dry-run", false, "inspect the host and print planned changes without elevation or mutation")

	root.AddCommand(run, doctorC, connectC, consoleCmd(&cfgPath), winDaemon, installContainerd, bakeCmd(), detectCmd(&cfgPath), screenshotCmd(), bootKeysCmd(), vmViewCmd(), jitISOCmd(), serviceCmd(&cfgPath))
	return root
}

// changedManifestFlags reports which manifest-only connect flags the user
// explicitly set, so the device path can reject them by name.
func changedManifestFlags(cmd *cobra.Command) []string {
	var set []string
	for _, name := range manifestOnlyFlags {
		if cmd.Flags().Changed(name) {
			set = append(set, "--"+name)
		}
	}
	return set
}

// bootKeysCmd is a hidden debug helper: reset a VM and spam Enter to get past
// the "Press any key to boot from CD" prompt.
func bootKeysCmd() *cobra.Command {
	var qmp string
	var presses int
	c := &cobra.Command{
		Use: "_bootkeys", Hidden: true, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return winvm.QMPBootKeys(qmp, presses, time.Second)
		},
	}
	c.Flags().StringVar(&qmp, "qmp", "127.0.0.1:4445", "QMP address")
	c.Flags().IntVar(&presses, "presses", 15, "number of Enter presses")
	return c
}

// vmViewCmd is a hidden debug helper: serve the noVNC viewer for a VM whose
// QEMU exposes websocket VNC at --ws-port.
func vmViewCmd() *cobra.Command {
	var httpAddr string
	var wsPort int
	c := &cobra.Command{
		Use: "_vmview", Hidden: true, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			defer stop()
			logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
			return vmview.Serve(ctx, httpAddr, wsPort, logger)
		},
	}
	c.Flags().StringVar(&httpAddr, "http", "127.0.0.1:8090", "viewer HTTP address")
	c.Flags().IntVar(&wsPort, "ws-port", 5701, "QEMU VNC websocket port")
	return c
}

// jitISOCmd is a hidden debug helper: build a JIT config ISO from a blob.
func jitISOCmd() *cobra.Command {
	var jit, out string
	c := &cobra.Command{
		Use: "_jitiso", Hidden: true, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := winvm.BuildJITISO(out, jit, nil); err != nil {
				return err
			}
			fmt.Println("wrote " + out)
			return nil
		},
	}
	c.Flags().StringVar(&jit, "jit", "", "encoded JIT config blob")
	c.Flags().StringVar(&out, "out", "jit.iso", "output ISO path")
	return c
}

// screenshotCmd is a hidden debug helper: capture a QMP PNG screenshot of a VM.
func screenshotCmd() *cobra.Command {
	var qmp, out string
	c := &cobra.Command{
		Use: "_screenshot", Hidden: true, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := winvm.QMPScreenshot(qmp, out); err != nil {
				return err
			}
			fmt.Println("wrote " + out)
			return nil
		},
	}
	c.Flags().StringVar(&qmp, "qmp", "127.0.0.1:4445", "QMP address")
	c.Flags().StringVar(&out, "out", "shot.png", "output PNG path")
	return c
}

// bakeCmd builds a golden Windows Server Core image for the QEMU backend.
func bakeCmd() *cobra.Command {
	var iso, isoSHA256, golden, accel, runnerVer, runnerSHA256, vnc, vncWeb string
	var diskGB, memMB, cpus int
	var licensed, prepareOnly, dryRun bool
	var tools []string
	c := &cobra.Command{
		Use:   "bake",
		Short: "Build a golden Windows Server Core image for the QEMU (vm) backend",
		Long: `Build (or rebuild) the golden Windows Server Core qcow2 used by qemu pools:
creates a base disk, boots the Windows installer unattended, installs the runner
+ boot task + cache patch, then powers off. Needs QEMU and a Windows Server ISO.
Uses hardware acceleration on x86-64 hosts and TCG software emulation on ARM.

--prepare-only creates the base disk + autounattend ISO and prints the QEMU
command without running it (for manual/observed installs).`,
		Example: "  multirunner bake --iso ./WinServer2022.iso --golden /var/lib/multirunner/golden.qcow2",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("vnc-web") && vncWeb == "" && !cmd.Flags().Changed("vnc") {
				vnc = ""
			}
			opts := winvm.BakeOptions{
				WindowsISO: iso, Golden: golden, DiskGB: diskGB, MemMB: memMB,
				CPUs: cpus, Accel: accel, RunnerVersion: runnerVer, Licensed: licensed,
				VNC: vnc, VNCWeb: vncWeb, Tools: tools, WindowsISOSHA256: isoSHA256, RunnerSHA256: runnerSHA256,
			}
			if dryRun {
				plan, err := winvm.PlanBake(&opts)
				if err != nil {
					return err
				}
				fmt.Print(plan)
				return nil
			}
			if prepareOnly {
				autoISO, args, err := winvm.Prepare(cmd.Context(), &opts)
				if err != nil {
					return err
				}
				fmt.Printf("disk:        %s\nautounattend: %s\nqemu:        %s %s\n",
					opts.Golden, autoISO, opts.QEMUBin, strings.Join(args, " "))
				if opts.VNC != "" {
					fmt.Printf("VNC:         %s\n", opts.VNC)
				}
				if opts.VNCWebSocket != "" {
					fmt.Printf("WebSocket:   %s (noVNC transport)\n", opts.VNCWebSocket)
				}
				if opts.VNCWeb != "" {
					fmt.Printf("Web viewer:  http://%s\n", opts.VNCWeb)
				}
				return nil
			}
			return winvm.Bake(cmd.Context(), opts, time.Now())
		},
	}
	c.Flags().BoolVar(&dryRun, "dry-run", false, "validate inputs and print planned writes without creating or starting anything")
	c.Flags().BoolVar(&prepareOnly, "prepare-only", false, "create disk + autounattend ISO and print the QEMU command, don't run")
	c.Flags().StringVar(&iso, "iso", "", "path to a Windows Server ISO (required)")
	c.Flags().StringVar(&isoSHA256, "iso-sha256", "", "expected SHA256 of the Windows Server ISO")
	c.Flags().StringVar(&golden, "golden", "", "output golden qcow2 path (required)")
	c.Flags().IntVar(&diskGB, "disk-gb", 40, "golden disk size (GB)")
	c.Flags().IntVar(&memMB, "mem-mb", 4096, "install VM memory (MB)")
	c.Flags().IntVar(&cpus, "cpus", 2, "install VM vCPUs")
	c.Flags().StringVar(&accel, "accel", "", "QEMU accel: kvm|whpx|hvf|tcg ('' = auto)")
	c.Flags().StringVar(&runnerVer, "runner-version", winvm.DefaultRunnerVersion, "actions/runner version to bake in")
	c.Flags().StringVar(&runnerSHA256, "runner-sha256", "", "runner archive SHA256 (required for a non-default version)")
	c.Flags().StringSliceVar(&tools, "tools", nil, "toolchains to bake: dotnet[:major],node[:major],go,buildtools[:line]")
	c.Flags().BoolVar(&licensed, "licensed", false, "a real Windows key/KMS is configured (skip eval housekeeping)")
	c.Flags().StringVar(&vnc, "vnc", "127.0.0.1:0", "raw VNC host:port (port 0 selects a free port; empty disables when --vnc-web is also empty)")
	c.Flags().StringVar(&vncWeb, "vnc-web", "127.0.0.1:8090", "serve a browser VNC viewer at host:port to watch the install (empty to disable)")
	return c
}

// serviceCmd builds `multirunner service {install,uninstall,start,stop,restart}`.
func serviceCmd(cfgPath *string) *cobra.Command {
	var dryRun bool
	c := &cobra.Command{
		Use:   "service",
		Short: "Install/manage multirunner as an OS service",
		Long: `Manage multirunner as a native OS service: a Windows SCM service, a Linux
systemd unit (Debian/Ubuntu), or a macOS launchd job. "install" bakes the
resolved --config path into the service definition so the daemon finds it.
install/uninstall/start/stop require administrator/root.`,
		Example: `  sudo multirunner service install --config /etc/multirunner/config.yaml
  sudo multirunner service start`,
		Args: cobra.NoArgs,
	}
	c.PersistentFlags().BoolVar(&dryRun, "dry-run", false, "inspect service state and print the action without changing it")
	shortFor := map[string]string{
		"install":   "Install multirunner as an OS service (admin/root)",
		"uninstall": "Remove the multirunner service (admin/root)",
		"start":     "Start the multirunner service (admin/root)",
		"stop":      "Stop the multirunner service (admin/root)",
		"restart":   "Restart the multirunner service (admin/root)",
	}
	for _, action := range []string{"install", "uninstall", "start", "stop", "restart"} {
		action := action
		c.AddCommand(&cobra.Command{
			Use:   action,
			Short: shortFor[action],
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				abs, err := filepath.Abs(*cfgPath)
				if err != nil {
					return err
				}
				svc, _, err := newService(abs, false)
				if err != nil {
					return err
				}
				if dryRun {
					return servicePlan(cmd.OutOrStdout(), svc, action, abs)
				}
				if action == "install" || action == "start" || action == "restart" {
					cfg, err := config.Load(abs)
					if err != nil {
						return err
					}
					if err := prepareServiceConsoleSecret(cfg, action); err != nil {
						return err
					}
				}
				if action == "start" || action == "restart" {
					if err := servicehost.ResetRecovery("multirunner", svc.Platform()); err != nil {
						return fmt.Errorf("reset native service recovery: %w", err)
					}
					if err := servicehost.ClearFailures(abs); err != nil {
						return fmt.Errorf("clear service failure state: %w", err)
					}
				}
				if err := service.Control(svc, action); err != nil {
					return err
				}
				if action == "install" {
					if err := servicehost.ConfigureRecovery("multirunner"); err != nil {
						if rollbackErr := svc.Uninstall(); rollbackErr != nil {
							return fmt.Errorf("configure service recovery: %w; rollback install: %v", err, rollbackErr)
						}
						return fmt.Errorf("configure service recovery: %w; installation rolled back", err)
					}
				}
				if action == "install" || action == "uninstall" {
					if err := servicehost.ClearFailures(abs); err != nil {
						return fmt.Errorf("clear service failure state: %w", err)
					}
				}
				fmt.Printf("service 'multirunner': %s ok\n", action)
				return nil
			},
		})
	}
	return c
}

func prepareServiceConsoleSecret(cfg *config.Config, action string) error {
	return prepareServiceConsoleSecretWithIdentity(cfg, action, consoleipc.BootstrapServiceIdentity, consoleipc.PrepareServiceIdentity)
}

func prepareServiceConsoleSecretWithIdentity(cfg *config.Config, action string,
	bootstrap func(string, ...string) error, prepare func(string, bool, ...string) error,
) error {
	if cfg == nil || !cfg.History.Enabled {
		return nil
	}
	if err := bootstrap(cfg.History.DatabasePath, configuredServiceTokenPaths(cfg)...); err != nil {
		return fmt.Errorf("bootstrap trusted console installation identity: %w", err)
	}
	secretPath := consoleauth.SecretPath(cfg.History.DatabasePath)
	if action == "install" {
		if _, err := consoleauth.EnsureSecret(secretPath); err != nil {
			return fmt.Errorf("provision console secret before service installation: %w", err)
		}
		if err := prepare(cfg.History.DatabasePath, true, configuredServiceTokenPaths(cfg)...); err != nil {
			return fmt.Errorf("provision console operator identity before service installation: %w", err)
		}
		return nil
	}
	if _, err := consoleauth.LoadSecret(secretPath); err != nil {
		return fmt.Errorf("validate console secret before service start: %w", err)
	}
	if err := prepare(cfg.History.DatabasePath, false, configuredServiceTokenPaths(cfg)...); err != nil {
		return fmt.Errorf("validate console operator identity before service start: %w", err)
	}
	return nil
}

func servicePlan(w io.Writer, svc service.Service, action, configPath string) error {
	state := "unknown/not installed"
	if status, err := svc.Status(); err == nil {
		switch status {
		case service.StatusRunning:
			state = "running"
		case service.StatusStopped:
			state = "stopped"
		}
	}
	effect := map[string]string{
		"install":   "create or replace the service definition using the resolved config path",
		"uninstall": "remove the service definition",
		"start":     "start the installed service and runner orchestration",
		"stop":      "stop the service and its runner orchestration",
		"restart":   "stop and start the service and its runner orchestration",
	}[action]
	_, err := fmt.Fprintf(w, "Dry run: no changes will be made.\nPlatform: %s\nService: multirunner (%s)\nAction: %s — %s\nConfig: %s\nApply with: multirunner service %s --config \"%s\"\n",
		service.Platform(), state, action, effect, configPath, action, configPath)
	return err
}

// newService builds the kardianos service wrapper around the orchestrator.
func newService(absCfg string, installDeps bool) (service.Service, *program, error) {
	cfg := &service.Config{
		Name:             "multirunner",
		DisplayName:      "multirunner",
		Description:      "Parallel ephemeral GitHub Actions self-hosted runner pool",
		Arguments:        []string{"run", "--config", absCfg},
		WorkingDirectory: filepath.Dir(absCfg),
		Option:           servicehost.Options(),
	}
	prg := &program{
		cfgPath:     absCfg,
		installDeps: installDeps,
		stopTimeout: servicehost.StopTimeout,
	}
	svc, err := service.New(prg, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("service: %w", err)
	}
	return svc, prg, nil
}

// runService runs the orchestrator under the service lifecycle (works the same
// interactively and under systemd / launchd / Windows SCM).
func runService(cfgPath string, installDeps bool) error {
	abs, err := filepath.Abs(cfgPath)
	if err != nil {
		return err
	}
	svc, prg, err := newService(abs, installDeps)
	if err != nil {
		return &managedServiceError{configPath: abs, interactive: service.Interactive(), err: err}
	}
	prg.interactive = service.Interactive()
	prg.terminate = func(_ int, summary string) {
		code, accountingErr := managedServiceExitCode(abs, prg.interactive, time.Now(), summary)
		if accountingErr != nil && prg.logger != nil {
			_ = prg.logger.Error("record service failure: " + sanitizeLogText(accountingErr.Error()))
		}
		os.Exit(code)
	}
	logger, err := svc.Logger(nil)
	if err != nil {
		return &managedServiceError{configPath: abs, interactive: prg.interactive, err: fmt.Errorf("service logger: %w", err)}
	}
	prg.logger = logger
	restoreOutput, err := captureServiceOutput(prg.interactive, logger)
	if err != nil {
		return &managedServiceError{configPath: abs, interactive: prg.interactive, err: err}
	}
	defer restoreOutput()
	if err := svc.Run(); err != nil {
		return &managedServiceError{configPath: abs, interactive: prg.interactive, err: err}
	}
	return nil
}

func planRun(w io.Writer, configPath string, installDeps bool) error {
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return err
	}
	cfg, err := config.Load(abs)
	if err != nil {
		return err
	}
	target := cfg.GitHub.Owner
	if cfg.GitHub.Scope == config.ScopeRepo {
		target += "/" + cfg.GitHub.Repo
	} else if cfg.GitHub.Scope == config.ScopeRepos {
		target = fmt.Sprintf("%d repositories", len(cfg.GitHub.Repos))
	}
	fmt.Fprintf(w, "Dry run: no changes will be made.\nConfig: %s\nTarget: %s (%s)\nProvisioning: %s\n",
		abs, target, cfg.GitHub.Scope, cfg.Provisioning)
	for _, warning := range cfg.Warnings() {
		fmt.Fprintf(w, "Warning: %s\n", warning)
	}
	if cfg.Cache.Enabled && cfg.Cache.ExternalURL == "" {
		fmt.Fprintf(w, "Cache: create/use %s and listen on %s\n", cfg.Cache.Path, cfg.Cache.Listen)
	} else if cfg.Cache.ExternalURL != "" {
		fmt.Fprintln(w, "Cache: use the configured external endpoint")
	} else {
		fmt.Fprintln(w, "Cache: disabled")
	}
	if cfg.GitCache.Enabled() {
		fmt.Fprintf(w, "Git cache: create/update mirrors under %s; sweep entries older than %d days\n", cfg.GitCache.Path, cfg.GitCache.MaxAgeDays)
	}
	if cfg.Metrics.Listen != "" {
		fmt.Fprintf(w, "Metrics/health: listen on %s\n", cfg.Metrics.Listen)
	}
	if cfg.Webhook.Listen != "" {
		fmt.Fprintf(w, "Webhook: listen on %s%s\n", cfg.Webhook.Listen, cfg.Webhook.Path)
	}
	if cfg.History.Enabled {
		fmt.Fprintf(w, "History: store metadata in %s; dashboard on http://%s; sync every %d seconds; backfill=%s; retention_days=%d\n",
			cfg.History.DatabasePath, cfg.History.Listen, cfg.History.SyncIntervalSec,
			cfg.History.Backfill, cfg.History.RetentionDays)
	}

	now := time.Now()
	for _, pool := range cfg.Pools {
		if pool.Backend == "host" {
			access := "allowlisted workflows only"
			if len(pool.Workflows) == 0 {
				access = "ANY job routed to its labels (allow_unrestricted)"
			}
			fmt.Fprintf(w, "Pool %s: backend=host; capacity=1; runs the runner directly on this machine as the current user, for %s; downloads actions/runner when absent; runner registrations will be created\n",
				pool.Name, access)
			continue
		}
		if pool.Backend != "qemu" {
			backendName := pool.Backend
			if backendName == "" {
				backendName = "docker"
			}
			fmt.Fprintf(w, "Pool %s: backend=%s; capacity=%d; image=%s (pull/ensure when absent); runner registrations will be created\n",
				pool.Name, backendName, pool.Size, pool.ImageRef())
			continue
		}
		workDir := pool.QEMU.WorkDir
		if workDir == "" {
			workDir = filepath.Join(os.TempDir(), "multirunner-vm")
		}
		bake := winvm.BakeOptions{
			WindowsISO: pool.QEMU.BakeISO, WindowsISOSHA256: pool.QEMU.BakeISOSHA256,
			Golden: pool.QEMU.Golden, MemMB: pool.QEMU.MemMB, CPUs: pool.QEMU.CPUs,
			Accel: pool.QEMU.Accel, RunnerVersion: pool.QEMU.RunnerVersion,
			RunnerSHA256: pool.QEMU.RunnerSHA256, Licensed: pool.QEMU.Licensed, Tools: pool.QEMU.Tools,
		}
		wantHash := ""
		if bake.WindowsISO != "" {
			wantHash, err = winvm.ToolsHash(bake)
			if err != nil {
				return fmt.Errorf("qemu pool %q bake inputs: %w", pool.Name, err)
			}
		}
		meta, err := winvm.LoadMeta(pool.QEMU.Golden)
		if err != nil {
			return fmt.Errorf("qemu pool %q metadata: %w", pool.Name, err)
		}
		action := winvm.ActionNone
		if meta.EvalDays != 0 {
			action = winvm.DefaultPolicy().Decide(meta, wantHash, now)
		}
		housekeeping := action.String()
		if action == winvm.ActionRebuild && bake.WindowsISO == "" {
			housekeeping = "rebuild required but unavailable (qemu.bake_iso is empty)"
		}
		fmt.Fprintf(w, "Pool %s: backend=qemu; capacity=%d; golden=%s; remove orphan VM artifacts from %s; housekeeping=%s; runner registrations will be created\n",
			pool.Name, pool.Size, pool.QEMU.Golden, workDir, housekeeping)
	}
	if installDeps {
		fmt.Fprintln(w, "Dependency installation: an unreachable default Windows Docker pool may invoke install-windows-daemon; preview it separately with install-windows-daemon --dry-run")
	}
	if cfg.Provisioning.IsScaleset() {
		fmt.Fprintln(w, "GitHub: create or update each configured runner scale set and open its long-poll session")
	} else {
		fmt.Fprintln(w, "GitHub: create ephemeral JIT runner registrations as capacity starts or demand arrives")
	}
	fmt.Fprintln(w, "Apply: rerun this command without --dry-run")
	return nil
}

// runOrchestrator loads config, runs preflight, starts the cache + pools, and
// blocks until ctx is cancelled.
func runOrchestrator(ctx context.Context, configPath string, interactive, installDeps bool, output io.Writer) (err error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if cfg.History.Enabled {
		if err := consoleipc.BootstrapServiceIdentity(cfg.History.DatabasePath, configuredServiceTokenPaths(cfg)...); err != nil {
			return fmt.Errorf("bootstrap trusted installation identity before GitHub authentication: %w", err)
		}
	}
	secrets := cfg.SecretValues()
	logger := newLogger(cfg.Log, output, secrets...)
	defer func() {
		if err != nil && ctx.Err() == nil {
			message := sanitizeLogTextWithSecrets(err.Error(), secrets...)
			logger.Error("orchestrator failed", "err", message)
			err = errors.New(message)
		}
	}()
	for _, warn := range cfg.Warnings() {
		logger.Warn(warn)
	}
	for _, pc := range cfg.Pools {
		if pc.Backend != "qemu" {
			continue
		}
		accel := pc.QEMU.Accel
		detected := accel == ""
		if detected {
			accel = winvm.DetectAccel(runtime.GOOS, runtime.GOARCH)
		}
		if accel == "tcg" {
			logger.Warn("QEMU Windows guest is using software CPU emulation; "+tcgReason(detected, runtime.GOOS, runtime.GOARCH),
				"pool", pc.Name, "host_os", runtime.GOOS, "host_arch", runtime.GOARCH)
		}
	}

	// Build the GitHub client provider. For scope=repos, create a per-repo
	// client for each listed repo and wrap them in a RepoSet.
	var ghProvider github.ClientProvider
	if cfg.GitHub.Scope == config.ScopeRepos {
		refs := cfg.GitHub.ResolvedRepos()
		clients := make([]*github.Client, len(refs))
		repoLabels := make([]string, len(refs))
		for i, ref := range refs {
			repoGH := cfg.GitHub
			repoGH.Scope = config.ScopeRepo
			repoGH.Owner = ref.Owner
			repoGH.Repo = ref.Repo
			c, err := github.New(ctx, repoGH, cfg.Auth)
			if err != nil {
				return fmt.Errorf("github client for %s/%s: %w", ref.Owner, ref.Repo, err)
			}
			clients[i] = c
			repoLabels[i] = ref.Owner + "/" + ref.Repo
		}
		ghProvider = github.NewRepoSet(clients, repoLabels)
		logger.Info("starting",
			"scope", cfg.GitHub.Scope,
			"repos", repoLabels,
			"provisioning", cfg.Provisioning, "pools", len(cfg.Pools))
	} else {
		ghClient, err := github.New(ctx, cfg.GitHub, cfg.Auth)
		if err != nil {
			return fmt.Errorf("github client: %w", err)
		}
		ghProvider = ghClient
		logger.Info("starting",
			"scope", cfg.GitHub.Scope, "owner", cfg.GitHub.Owner,
			"provisioning", cfg.Provisioning, "pools", len(cfg.Pools))
	}

	if err := runQEMUHousekeeping(ctx, cfg, logger); err != nil {
		return err
	}

	gitMgr, err := setupGitCache(ctx, cfg, logger)
	if err != nil {
		return err
	}

	sharedEnv := map[string]string{}
	if cfg.Cache.Enabled && cfg.Cache.Mode != "off" {
		advertise, err := startCache(ctx, cfg, gitMgr, logger)
		if err != nil {
			return err
		}
		if advertise != "" {
			for k, v := range cache.RunnerEnv(advertise) {
				sharedEnv[k] = v
			}
		}
	}

	// Metrics + lifecycle hooks (served only when a listen addr is set).
	m := metrics.New()
	var reportScaleSetState scaleSetStateReporter
	if cfg.Provisioning.IsScaleset() {
		reportScaleSetState = newScaleSetHealthReporter(m, cfg.Pools)
	}
	if cfg.Metrics.Listen != "" {
		go func() {
			if err := m.Serve(ctx, cfg.Metrics.Listen, logger); err != nil {
				logger.Error("metrics server error", "err", err)
			}
		}()
	}
	hooks := m.Hooks()
	historyRuntime, err := setupHistory(ctx, configPath, cfg, ghProvider, m, logger)
	if err != nil {
		return fmt.Errorf("history: %w", err)
	}
	if historyRuntime != nil {
		defer historyRuntime.Close()
		metricsObserver := hooks.Observer
		hooks.Observer = runner.LifecycleObserverFunc(func(
			ctx context.Context, event runner.LifecycleEvent,
		) {
			metricsObserver.ObserveRunnerLifecycle(ctx, event)
			historyRuntime.lifecycle.ObserveRunnerLifecycle(ctx, event)
		})
	}

	var launchers []*pool.Launcher
	var backends []backend.Backend
	var scaleSetPools []scaleSetPool
	for _, pc := range cfg.Pools {
		be, err := preparePool(ctx, pc, interactive, installDeps, logger)
		if err != nil {
			return err
		}
		if be == nil {
			continue
		}
		backends = append(backends, be)
		if host, ok := be.(*hostrunner.Backend); ok {
			// Host jobs inherit multirunner's environment: keep its secrets out,
			// and recover from a previous run that stopped mid-job.
			names, values := cfg.RunnerEnvSecrets()
			host.Configure(names, values, logger.With("pool", pc.Name))
			if err := host.CleanupOrphans(); err != nil {
				return fmt.Errorf("pool %s: recover host runner state: %w", pc.Name, err)
			}
		}

		env, mounts := poolEnvAndMounts(cfg, pc, sharedEnv, gitMgr, logger)
		image := pc.ImageRef()
		launchers = append(launchers, pool.NewLauncher(pc, image, be, ghProvider, env, mounts, logger, hooks))
		scaleSetPools = append(scaleSetPools, scaleSetPool{
			cfg:       pc,
			be:        be,
			image:     image,
			env:       env,
			mounts:    mounts,
			container: normalizedContainerSettings(pc.Container),
		})
		logger.Info("pool ready", "name", pc.Name, "os", pc.OS, "size", pc.Size, "image", image,
			"dind", pc.Docker.EnableDinD, "tool_cache", pc.ToolCache.Mode, "mounts", len(mounts))
	}
	defer func() {
		for _, be := range backends {
			_ = be.Close()
		}
	}()

	if len(launchers) == 0 {
		return fmt.Errorf("no runnable pools")
	}
	var recordStartupHealth func() error
	if historyRuntime != nil {
		consoleDegradedReason := ""
		if err := historyRuntime.StartDiagnostics(cfg, launchers, backends); err != nil {
			return fmt.Errorf("diagnostics: %w", err)
		}
		if err := historyRuntime.StartControls(
			ctx, launchers, !cfg.Provisioning.IsScaleset(),
			cfg.History.OperationsConsole.Capabilities,
			logger.With("component", "commands"),
		); err != nil {
			consoleDegradedReason = "command_initialization_failed"
			logger.Error(
				"operations console controls unavailable; runner runtime will continue",
				"mode", "read_only", "err", err,
			)
		}
		fallback, executableErr := os.Executable()
		if executableErr != nil {
			return fmt.Errorf("locate service executable: %w", executableErr)
		}
		updateOptions, optionsErr := updateActivationOptions(
			cfg, fallback, historyRuntime.restoreKey,
		)
		if optionsErr != nil {
			return optionsErr
		}
		historyRuntime.StartConsole(
			ctx, consoleDegradedReason, logger.With("component", "console"),
		)
		recordStartupHealth = func() error {
			return recordStartupHealthOutcomes(ctx, cfg, historyRuntime, updateOptions, logger)
		}
	}

	logger.Info("orchestrator running", "mode", cfg.Provisioning)
	if historyRuntime != nil && historyRuntime.webhook != nil &&
		!cfg.Provisioning.IsAutoscale() && cfg.Webhook.Listen != "" {
		wh := webhook.New(cfg.Webhook.Listen, cfg.Webhook.Path, cfg.Webhook.Secret, nil, logger)
		wh.AddObserver(historyRuntime.webhook)
		go func() {
			if err := wh.Start(ctx); err != nil {
				logger.Error("history webhook server error", "err", err)
			}
		}()
	}
	runProvisioning := func(ctx context.Context) error {
		switch {
		case cfg.Provisioning.IsScaleset():
			return runScaleset(ctx, cfg, scaleSetPools, hooks, reportScaleSetState, logger)
		case cfg.Provisioning.IsAutoscale():
			var historyObserver webhook.Observer
			if historyRuntime != nil {
				historyObserver = historyRuntime.webhook
			}
			return runAutoscale(ctx, cfg, ghProvider, launchers, historyObserver, logger)
		default:
			pools := make([]*pool.Pool, len(launchers))
			for i, l := range launchers {
				pools[i] = pool.NewPool(l, logger)
			}
			return pool.NewManager(pools, logger).Run(ctx)
		}
	}
	if recordStartupHealth == nil {
		err = runProvisioning(ctx)
	} else {
		err = runUntilHealthConfirmed(
			ctx, runProvisioning, recordStartupHealth, startupHealthConfirmationDelay,
		)
	}
	if err != nil {
		return err
	}
	logger.Info("shutdown complete")
	return nil
}

// startupHealthConfirmationDelay is how long provisioning must keep running
// before a staged update or restore is recorded as healthy.
var startupHealthConfirmationDelay = 30 * time.Second

// runUntilHealthConfirmed runs provisioning and records startup health only
// after it has stayed up for delay. When provisioning exits first, nothing is
// recorded, so the supervisor rolls back the unconfirmed update or restore.
func runUntilHealthConfirmed(
	ctx context.Context,
	run func(context.Context) error,
	confirm func() error,
	delay time.Duration,
) error {
	runtimeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(runtimeCtx) }()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
	}
	if err := confirm(); err != nil {
		cancel()
		return errors.Join(err, <-done)
	}
	return <-done
}

func recordStartupHealthOutcomes(
	ctx context.Context,
	cfg *config.Config,
	historyRuntime *historyRuntime,
	updateOptions update.ActivationOptions,
	logger *slog.Logger,
) error {
	if handoff, committed, err := restore.CommitHealthy(
		ctx, cfg.History.DatabasePath, historyRuntime.restoreKey,
		historyRuntime.store, time.Now(),
	); err != nil {
		return fmt.Errorf("commit restored database health: %w", err)
	} else if committed {
		logger.Info("restore startup outcome recorded", "state", handoff.State, "restore_id", handoff.ID)
		payload, marshalErr := json.Marshal(map[string]any{
			"backup_id": handoff.BackupID, "state": handoff.State,
			"rollback_reason": handoff.RollbackReason,
		})
		if marshalErr != nil {
			logger.Error("encode restore startup event", "err", marshalErr)
		} else if _, appendErr := historyRuntime.journal.Append(ctx, operations.EventInput{
			Type: "restore." + string(handoff.State), EntityType: "restore",
			EntityID: handoff.ID, Timestamp: time.Now(),
			ActorKind: operations.ActorSystem, ActorID: "service-supervisor",
			Payload: payload, CommandID: handoff.CommandID,
		}); appendErr != nil {
			logger.Error("append restore startup event", "err", appendErr)
		}
	}
	if handoff, committed, err := update.CommitHealthy(
		ctx, updateOptions, historyRuntime.store, time.Now(),
	); err != nil {
		return fmt.Errorf("commit updated application health: %w", err)
	} else if committed {
		logger.Info("update startup outcome recorded", "state", handoff.State, "update_id", handoff.ID)
		payload, marshalErr := json.Marshal(map[string]any{
			"version": handoff.VersionName, "commit": handoff.Commit,
			"state": handoff.State, "rollback_reason": handoff.RollbackReason,
		})
		if marshalErr != nil {
			logger.Error("encode update startup event", "err", marshalErr)
		} else if _, appendErr := historyRuntime.journal.Append(ctx, operations.EventInput{
			Type: "update." + string(handoff.State), EntityType: "update",
			EntityID: handoff.ID, Timestamp: time.Now(),
			ActorKind: operations.ActorSystem, ActorID: "service-supervisor",
			Payload: payload, CommandID: handoff.CommandID,
		}); appendErr != nil {
			logger.Error("append update startup event", "err", appendErr)
		}
	}
	return nil
}

func runQEMUHousekeeping(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	var refs []winvm.GoldenRef
	for _, pc := range cfg.Pools {
		if pc.Backend != "qemu" {
			continue
		}
		bake := winvm.BakeOptions{
			WindowsISO:       pc.QEMU.BakeISO,
			WindowsISOSHA256: pc.QEMU.BakeISOSHA256,
			Golden:           pc.QEMU.Golden,
			MemMB:            pc.QEMU.MemMB,
			CPUs:             pc.QEMU.CPUs,
			Accel:            pc.QEMU.Accel,
			RunnerVersion:    pc.QEMU.RunnerVersion,
			RunnerSHA256:     pc.QEMU.RunnerSHA256,
			Licensed:         pc.QEMU.Licensed,
			Tools:            pc.QEMU.Tools,
		}
		if bake.WindowsISO != "" {
			hash, err := winvm.ToolsHash(bake)
			if err != nil {
				return fmt.Errorf("qemu pool %q bake inputs: %w", pc.Name, err)
			}
			bake.WorkflowsHash = hash
		}
		refs = append(refs, winvm.GoldenRef{Bake: bake})
	}
	if len(refs) == 0 {
		return nil
	}
	winvm.NewHousekeeper(refs, winvm.DefaultPolicy(), 0, logger).CheckOnce(ctx)
	return nil
}

// runAutoscale runs the on-demand scaler (polling) plus an optional webhook
// receiver (when webhook.listen is set and reachable from GitHub).
func runAutoscale(ctx context.Context, cfg *config.Config, ghProvider github.ClientProvider, launchers []*pool.Launcher, historyObserver webhook.Observer, logger *slog.Logger) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	scaler := autoscale.New(runCtx, launchers, ghProvider, cfg.GitHub.Scope, cfg.Webhook.PollIntervalSec, logger)
	if err := scaler.EnsureImages(runCtx); err != nil {
		return err
	}
	if cfg.Webhook.Listen != "" {
		if cfg.Webhook.Secret == "" {
			return errors.New("webhook secret is required when the listener is configured")
		}
		wh := webhook.New(cfg.Webhook.Listen, cfg.Webhook.Path, cfg.Webhook.Secret, scaler, logger)
		wh.AddObserver(scaler)
		wh.AddObserver(historyObserver)
		errCh := make(chan error, 2)
		go func() {
			errCh <- wh.Start(runCtx)
		}()
		go func() {
			errCh <- scaler.RunPrepared(runCtx)
		}()
		first := <-errCh
		cancel()
		second := <-errCh
		return errors.Join(first, second)
	} else if cfg.GitHub.Scope != config.ScopeRepo && cfg.GitHub.Scope != config.ScopeRepos {
		logger.Warn("autoscale without a webhook on non-repo scope cannot poll queued jobs; set webhook.listen (behind NAT use a tunnel) or use provisioning: pool")
	}
	return scaler.RunPrepared(runCtx)
}

// preparePool builds and validates a pool's backend, offering to install a
// missing Windows-container daemon when running interactively.
func preparePool(ctx context.Context, pc config.Pool, interactive, installDeps bool, logger *slog.Logger) (backend.Backend, error) {
	be, err := newBackend(pc)
	if err != nil {
		return nil, err
	}
	if be == nil {
		logger.Warn("skipping pool with unknown os", "pool", pc.Name, "os", pc.OS)
		return nil, nil
	}
	if qemu, ok := be.(*winvm.Backend); ok {
		qemu.CleanupOrphans()
	}

	if err := be.Ping(ctx); err != nil {
		switch {
		case pc.OS == "windows" && (pc.Backend == "" || pc.Backend == "docker"):
			if ierr := maybeInstallWindowsDaemon(pc, interactive, installDeps, logger); ierr != nil {
				return nil, ierr
			}
			if err = be.Ping(ctx); err != nil {
				return nil, fmt.Errorf("pool %s: windows daemon still unreachable at %s: %w", pc.Name, pc.Docker.Host, err)
			}
		case pc.Backend == "containerd":
			return nil, fmt.Errorf("pool %s: containerd unreachable at %s: %w (install with `multirunner install-containerd`)", pc.Name, pc.Containerd.Address, err)
		case pc.Backend == "host":
			return nil, fmt.Errorf("pool %s: host runner unavailable: %w", pc.Name, err)
		default:
			return nil, fmt.Errorf("pool %s: cannot reach docker daemon at %s: %w", pc.Name, pc.Docker.Host, err)
		}
	}

	if osType, err := be.OSType(ctx); err == nil && osType != "" && osType != pc.OS {
		return nil, fmt.Errorf("pool %s: daemon at %s is in %q mode, but pool os is %q (wrong container mode)",
			pc.Name, pc.Docker.Host, osType, pc.OS)
	}
	return be, nil
}

func newBackend(pc config.Pool) (backend.Backend, error) {
	if pc.Backend == "host" {
		return hostrunner.NewBackend(hostrunner.Options{
			WorkFolder: pc.WorkFolder, WorkspaceDir: pc.Host.WorkspaceDir,
			Pool: pc.Name, RunnerDir: pc.Host.RunnerDir, StateDir: pc.Host.StateDir,
			RunnerVersion: pc.Host.RunnerVersion, RunnerSHA256: pc.Host.RunnerSHA256,
			KeepWorkspace: pc.Host.KeepWorkspace, AllowLocalSystem: pc.Host.AllowLocalSystem,
		})
	}
	if pc.Backend == "qemu" {
		return winvm.NewBackend(winvm.Options{
			Golden: pc.QEMU.Golden, WorkDir: pc.QEMU.WorkDir,
			MemMB: pc.QEMU.MemMB, CPUs: pc.QEMU.CPUs, Accel: pc.QEMU.Accel,
		})
	}
	if pc.Backend == "containerd" {
		return backend.NewContainerdWindows(pc.Containerd.Nerdctl, pc.Containerd.Address, pc.Containerd.Namespace, pc.Containerd.Isolation)
	}
	switch pc.OS {
	case "linux":
		if tls := dockerTLSConfig(pc); tls != (backend.DockerTLSConfig{}) {
			return backend.NewDockerLinuxTLS(pc.Docker.Host, tls)
		}
		return backend.NewDockerLinux(pc.Docker.Host)
	case "windows":
		if tls := dockerTLSConfig(pc); tls != (backend.DockerTLSConfig{}) {
			return backend.NewDockerWindowsTLS(pc.Docker.Host, pc.Docker.Isolation, tls)
		}
		return backend.NewDockerWindows(pc.Docker.Host, pc.Docker.Isolation)
	default:
		return nil, nil
	}
}

func dockerTLSConfig(pc config.Pool) backend.DockerTLSConfig {
	return backend.DockerTLSConfig{
		CAFile:   pc.Docker.TLS.CAFile,
		CertFile: pc.Docker.TLS.CertFile,
		KeyFile:  pc.Docker.TLS.KeyFile,
	}
}

func maybeInstallWindowsDaemon(pc config.Pool, interactive, installDeps bool, logger *slog.Logger) error {
	guidance := fmt.Errorf("pool %s: %s", pc.Name, winsetup.DaemonHint())
	if !installDeps && !interactive {
		return guidance
	}
	if !installDeps {
		fmt.Printf("Pool %q requires a Windows-container daemon at %s, which is not reachable.\n", pc.Name, pc.Docker.Host)
		fmt.Print("Install it now (requires elevation)? [y/N]: ")
		if !readYes() {
			return guidance
		}
	}
	logger.Info("installing windows container daemon (elevation prompt may appear)")
	if err := winsetup.Install(winsetup.InstallOptions{}); err != nil {
		return fmt.Errorf("install windows daemon: %w", err)
	}
	return nil
}

func readYes() bool {
	var s string
	_, _ = fmt.Scanln(&s)
	s = strings.ToLower(strings.TrimSpace(s))
	return s == "y" || s == "yes"
}

// doctor checks each pool's daemon reachability and container mode.
func doctor(configPath string) error {
	allOK := true
	serviceInstalled := false
	if svc, _, err := newService(configPath, false); err == nil {
		status, statusErr := servicehost.Status("multirunner", svc)
		message, unhealthy, report := classifyServiceHealth(status, statusErr)
		serviceInstalled = report
		if report {
			fmt.Println("[service] " + message)
		}
		if unhealthy {
			allOK = false
		}
	}
	if recovery, err := servicehost.ReadFailureStatus(configPath, time.Now()); serviceInstalled && err != nil {
		fmt.Println("[service] DEGRADED: " + sanitizeLogText(err.Error()))
		allOK = false
	} else if serviceInstalled && recovery.Count >= servicehost.CrashLoopFailureCount {
		fmt.Printf("[service] CRASH LOOP: %d fatal exits within %s; last error: %s\n",
			recovery.Count, servicehost.FailureWindow, recovery.LastError)
		allOK = false
	} else if serviceInstalled && recovery.Count > 0 {
		fmt.Printf("[service] DEGRADED: recovery attempt %d of %d; last error: %s\n",
			recovery.Count, servicehost.CrashLoopFailureCount, recovery.LastError)
		allOK = false
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	fmt.Printf("config: %s\nscope=%s owner=%s pools=%d cache=%v\n\n",
		configPath, cfg.GitHub.Scope, cfg.GitHub.Owner, len(cfg.Pools), cfg.Cache.Enabled)
	if cfg.History.Enabled {
		if err := checkHistoryDatabase(ctx, cfg); err != nil {
			fmt.Printf("[history] UNAVAILABLE: %v\n", err)
			allOK = false
		} else {
			fmt.Printf("[history] database=%s dashboard=http://%s -> ok\n",
				cfg.History.DatabasePath, cfg.History.Listen)
		}
	}

	for _, pc := range cfg.Pools {
		be, err := newBackend(pc)
		if err != nil {
			fmt.Printf("[%s] backend error: %v\n", pc.Name, err)
			allOK = false
			continue
		}
		if be == nil {
			fmt.Printf("[%s] os=%s UNKNOWN\n", pc.Name, pc.OS)
			allOK = false
			continue
		}
		status := "ok"
		if err := be.Ping(ctx); err != nil {
			status = "UNREACHABLE: " + err.Error()
			// Naming the endpoints that do answer turns "it is not there" into
			// the line to paste into the config, which is the whole question the
			// reader has at this point.
			status += discoveryHint(ctx, pc)
			if pc.OS == "windows" && (pc.Backend == "" || pc.Backend == "docker") {
				status += "\n        hint: " + winsetup.DaemonHint()
			} else if pc.Backend == "containerd" {
				status += "\n        hint: install containerd+nerdctl (`multirunner install-containerd`)"
			}
			allOK = false
		} else if osType, err := be.OSType(ctx); err != nil {
			status = "UNKNOWN MODE: " + err.Error()
			allOK = false
		} else if osType != pc.OS {
			status = fmt.Sprintf("WRONG MODE: daemon=%s pool=%s", osType, pc.OS)
			allOK = false
		}
		be.Close()
		fmt.Printf("[%s] os=%s host=%s image=%s -> %s\n", pc.Name, pc.OS, pc.Docker.Host, pc.ImageRef(), status)
	}
	if err := warnStarvedRepos(cfg); err != nil {
		allOK = false
	}
	// The git audit is local and quick; it must not inherit whatever the pool
	// pings left of the shared budget.
	auditCtx, cancelAudit := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	warnGitFileConfig(auditCtx, cfg)
	cancelAudit()
	// Each remote phase gets a budget of its own. They share nothing with the
	// pool pings above, and a single hung daemon eating the 20s would otherwise
	// starve them into reporting "could not check" for every repo, which reads
	// as a GitHub problem when it is a local one. The budget also scales with
	// the repo list, since the checks visit repos in bounded waves and a fixed
	// clock would fail a healthy config that merely lists many repos.
	budget := remoteCheckBudget(len(cfg.GitHub.RepoTargets()))
	for _, phase := range []func(context.Context, *config.Config) error{checkRunnerAccess, checkActionsEnabled, warnNoSelfHostedWorkflows} {
		phaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
		err := phase(phaseCtx, cfg)
		cancel()
		if err != nil {
			allOK = false
		}
	}
	if !allOK {
		return fmt.Errorf("preflight found problems")
	}
	fmt.Println("\nall pools ready")
	return nil
}

// checkRunnerAccess proves the configured credential can reach the runner-admin
// API under org and enterprise scope. Every other remote check is repo-only, so
// without this doctor makes no GitHub call at all for those scopes and a wrong
// token, a token missing admin:org or manage_runners:enterprise, or a mistyped
// org login passes clean. The failure then surfaces on a runner host at
// registration time, which is the worst place to discover it. Repo and repos
// scope are already covered by the Actions and workflow checks.
func checkRunnerAccess(ctx context.Context, cfg *config.Config) error {
	if cfg.GitHub.Scope != config.ScopeOrg && cfg.GitHub.Scope != config.ScopeEnterprise {
		return nil
	}
	target := cfg.GitHub.Owner
	client, err := github.New(ctx, cfg.GitHub, cfg.Auth)
	if err == nil {
		err = client.CheckRunnerAccess(ctx)
	}
	if err != nil {
		fmt.Printf("\n[%s] cannot reach the %s runner API: %v\n", target, cfg.GitHub.Scope, err)
		return fmt.Errorf("%s runner access check failed", cfg.GitHub.Scope)
	}
	fmt.Printf("[%s] %s runner API reachable\n", target, cfg.GitHub.Scope)
	return nil
}

// checkActionsEnabled flags configured repos that have GitHub Actions switched
// off. Such a repo never queues a job, so multirunner polls it every interval
// forever and the operator sees nothing: no error, no runner, no work. It looks
// identical to a repo that is merely idle, which is what makes it worth calling
// out here. Returns an error if any repo is off, so doctor exits non-zero.
func checkActionsEnabled(ctx context.Context, cfg *config.Config) error {
	if cfg.GitHub.Scope != config.ScopeRepo && cfg.GitHub.Scope != config.ScopeRepos {
		return nil
	}
	var disabled []string
	var incomplete []repoCheckResult
	results := runRepoChecks(ctx, cfg, func(ctx context.Context, c *github.Client) (bool, error) {
		return c.ActionsEnabled(ctx)
	})
	for _, result := range results {
		if result.err != nil {
			fmt.Printf("\n[%s] could not check Actions: %v\n", result.name, result.err)
			incomplete = append(incomplete, result)
		} else if !result.ok {
			disabled = append(disabled, result.name)
		}
	}
	if len(disabled) > 0 {
		fmt.Printf("\nWARNING: Actions is disabled on %d of %d configured repo(s): %s\n"+
			"        These repos can never queue a job, so multirunner polls them for nothing.\n"+
			"        fix: enable Actions under Settings > Actions > General, or remove them from multirunner's GitHub scope.\n",
			len(disabled), len(results), strings.Join(disabled, ", "))
	}
	if len(disabled) > 0 || len(incomplete) > 0 {
		return fmt.Errorf("actions checks failed: %d disabled, %d incomplete", len(disabled), len(incomplete))
	}
	return nil
}

// warnNoSelfHostedWorkflows flags configured repos where no workflow targets a
// self-hosted runner. Listing a repo here tells multirunner to poll it every
// interval forever, but a repo whose workflows all run on GitHub-hosted runners
// can never hand it a job. The pools just look idle, which is indistinguishable
// from a quiet day.
//
// Detection is a literal search for "self-hosted" under .github/workflows.
// runs-on can legally name custom labels only (runs-on: [Windows, X64]) and
// matrix or expression forms cannot be resolved without evaluating the workflow,
// so a miss here is possible. That is why a repo without a hit only earns a
// note; doctor fails only when the scan itself could not complete.
func warnNoSelfHostedWorkflows(ctx context.Context, cfg *config.Config) error {
	if cfg.GitHub.Scope != config.ScopeRepo && cfg.GitHub.Scope != config.ScopeRepos {
		return nil
	}
	var unused []string
	var incomplete []repoCheckResult
	results := runRepoChecks(ctx, cfg, repoTargetsSelfHosted)
	var skipped []string
	for _, result := range results {
		switch {
		case result.err != nil && usesSharedRepoApp(cfg.Auth) && errors.Is(result.err, github.ErrContentsForbidden):
			// The shared repo App registers runners only; it has no contents:read
			// on purpose, so this is the documented limit rather than a
			// misconfiguration. Failing on it would fail every repo connect that
			// went through the device flow.
			skipped = append(skipped, result.name)
		case result.err != nil:
			fmt.Printf("\n[%s] could not scan workflows: %v\n", result.name, result.err)
			incomplete = append(incomplete, result)
		case !result.ok:
			unused = append(unused, result.name)
		}
	}
	if len(skipped) > 0 {
		fmt.Printf("\nNOTE: workflow scan skipped for %d of %d configured repo(s): %s\n"+
			"        the shared device-flow App has no contents:read, so doctor cannot see .github/workflows.\n"+
			"        Runners still register; use `multirunner connect --own-app` if you want this check.\n",
			len(skipped), len(results), strings.Join(skipped, ", "))
	}
	if len(unused) > 0 {
		fmt.Printf("\nNOTE: heuristic scan found no workflow targeting a self-hosted runner in %d of %d configured repo(s): %s\n"+
			"        multirunner polls these every interval but they can never send it a job.\n"+
			"        fix: point a workflow at `runs-on: [self-hosted, ...]`, or remove them from multirunner's GitHub scope.\n"+
			"        (custom-label and matrix runs-on forms are not detected, so verify before removing)\n",
			len(unused), len(results), strings.Join(unused, ", "))
	}
	if len(incomplete) > 0 {
		return fmt.Errorf("workflow scans incomplete for %d repo(s)", len(incomplete))
	}
	return nil
}

// usesSharedRepoApp reports whether auth is the device flow against the
// published repo App. A hand-set client_id names some other App whose
// permissions are unknown, so its 403s keep failing doctor.
func usesSharedRepoApp(auth config.Auth) bool {
	return auth.IsDeviceApp() && (auth.ClientID == "" || auth.ClientID == ghapp.DefaultPersonalClientID)
}

// repoTargetsSelfHosted reports whether any workflow file mentions the
// self-hosted label. Stops at the first hit so a repo that uses multirunner
// costs one extra call rather than one per workflow.
func repoTargetsSelfHosted(ctx context.Context, c *github.Client) (bool, error) {
	paths, err := c.RepoFilePaths(ctx)
	if err != nil {
		return false, err
	}
	for _, p := range paths {
		if !strings.HasPrefix(p, ".github/workflows/") {
			continue
		}
		if ext := strings.ToLower(filepath.Ext(p)); ext != ".yml" && ext != ".yaml" {
			continue
		}
		body, err := c.RepoFile(ctx, p)
		if err != nil {
			return false, err
		}
		if strings.Contains(strings.ToLower(string(body)), "self-hosted") {
			return true, nil
		}
	}
	return false, nil
}

// warnGitFileConfig surfaces file-based git configuration that would affect the
// mirror cache's authenticated fetches. Environment-based config is filtered
// out of mirror subprocesses, but the operator's own global or system config
// still applies, and a rewrite of the GitHub URL or a stored Authorization
// header there is almost always unintended for this host. Advisory only: the
// operator owns those files and may have set them on purpose.
func warnGitFileConfig(ctx context.Context, cfg *config.Config) {
	if !cfg.GitCache.Enabled() {
		return
	}
	warnings, err := gitcache.AuditFileConfig(ctx, cfg.GitHub.URL)
	if err != nil {
		fmt.Printf("\ncould not inspect git config: %v\n", err)
		return
	}
	for _, warning := range warnings {
		fmt.Printf("\nWARNING: git config %s\n        mirror fetches inherit file-based git config; review or remove it if unintended\n", warning)
	}
}

// warnStarvedRepos flags the one config shape that silently strands work: pool
// provisioning across more repos than a pool has slots. A repo-scoped runner
// binds to exactly one repo, and a pool slot only re-registers after its runner
// finishes a job, so idle slots never rotate. Repos that never win a slot get no
// runner at all and their jobs queue forever. Autoscale does not have this
// problem because it places runners on the repo that queued the work.
func warnStarvedRepos(cfg *config.Config) error {
	if cfg.GitHub.Scope != config.ScopeRepos || cfg.Provisioning.IsAutoscale() {
		return nil
	}
	repos := len(cfg.GitHub.Repos)
	var starved int
	for _, pc := range cfg.Pools {
		if pc.Size >= repos {
			continue
		}
		fmt.Printf("\n[%s] WARNING: size=%d but repos=%d. At least %d repo(s) will have no %s runner and their jobs will stay queued.\n"+
			"        fix: raise size to %d, or set provisioning: autoscale so runners are placed on the repo that queued the job.\n",
			pc.Name, pc.Size, repos, repos-pc.Size, pc.OS, repos)
		starved++
	}
	if starved > 0 {
		return fmt.Errorf("%d pool(s) cannot cover every configured repo", starved)
	}
	return nil
}

type repoCheckResult struct {
	name string
	ok   bool
	err  error
}

// repoCheckConcurrency caps how many repos a doctor phase inspects at once.
const repoCheckConcurrency = 8

// remoteCheckBudget sizes a doctor phase for the number of repos it visits:
// at least remoteCheckTimeout, and never less than every wave of repos being
// allowed its full per-repo cap.
func remoteCheckBudget(repos int) time.Duration {
	waves := (repos + repoCheckConcurrency - 1) / repoCheckConcurrency
	if budget := time.Duration(waves) * remoteRepoCheckTimeout; budget > remoteCheckTimeout {
		return budget
	}
	return remoteCheckTimeout
}

// tcgReason explains why the QEMU guest fell back to software emulation, so
// the operator can tell a fixable host problem from an inherent one.
func tcgReason(detected bool, goos, goarch string) string {
	switch {
	case !detected:
		return "qemu.accel is set to tcg"
	case goarch != "amd64":
		return "x86-64 hardware acceleration requires an x86-64 host"
	case goos == "linux":
		return "/dev/kvm is missing or not accessible to this user"
	default:
		return "no hardware accelerator is available on this host"
	}
}

func runRepoChecks(
	ctx context.Context,
	cfg *config.Config,
	check func(context.Context, *github.Client) (bool, error),
) []repoCheckResult {
	refs := cfg.GitHub.RepoTargets()
	results := make([]repoCheckResult, len(refs))
	limit := make(chan struct{}, repoCheckConcurrency)
	var wg sync.WaitGroup
	for i, ref := range refs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := ref.Owner + "/" + ref.Repo
			results[i].name = name
			select {
			case limit <- struct{}{}:
				defer func() { <-limit }()
			case <-ctx.Done():
				results[i].err = ctx.Err()
				return
			}
			repoCtx, cancel := context.WithTimeout(ctx, remoteRepoCheckTimeout)
			defer cancel()
			repoGH := cfg.GitHub
			repoGH.Scope = config.ScopeRepo
			repoGH.Owner = ref.Owner
			repoGH.Repo = ref.Repo
			client, err := github.New(repoCtx, repoGH, cfg.Auth)
			if err == nil {
				results[i].ok, err = check(repoCtx, client)
			}
			results[i].err = err
		}()
	}
	wg.Wait()
	return results
}

// discoveryHint lists the container daemons actually reachable on this host, so
// an unreachable docker.host is reported with the values that would work rather
// than leaving the reader to guess between Docker Desktop, Podman, WSL2, Colima
// and rootless. Endpoints running the wrong container OS are still shown, marked
// as such: seeing a Windows daemon is what explains a linux pool failing here.
func discoveryHint(ctx context.Context, pc config.Pool) string {
	if pc.Backend == "qemu" || pc.Backend == "containerd" || pc.Backend == "host" {
		return ""
	}
	found := backend.DiscoverDockerHosts(ctx)
	if len(found) == 0 {
		return "\n        hint: no container daemon answered on this host; start Docker or Podman"
	}

	var b strings.Builder
	b.WriteString("\n        reachable daemons on this host:")
	for _, ep := range found {
		note := ""
		if ep.OSType != pc.OS {
			note = "  (runs " + ep.OSType + " containers; this pool is " + pc.OS + ")"
		}
		fmt.Fprintf(&b, "\n          %s%s", ep.Host, note)
	}
	for _, ep := range found {
		if ep.OSType == pc.OS {
			fmt.Fprintf(&b, "\n        hint: set pools[%q].docker.host to %s", pc.Name, ep.Host)
			break
		}
	}
	return b.String()
}
