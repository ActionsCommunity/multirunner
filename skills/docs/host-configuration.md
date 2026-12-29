# Host configuration reference

This is the current runtime contract for `config.yaml`. It focuses on settings
that select, size, and connect runner hosts. Use `multirunner doctor --config
config.yaml` and `multirunner run --config config.yaml --dry-run` before
starting a changed configuration.

## Configuration loading, defaults, and secrets

YAML fields are strict: an unknown field is rejected. Defaults are applied after
parsing, then required cross-field checks run.

| Setting | Required value / default |
|---|---|
| `github.url` | `https://github.com` when omitted; set the GHES base URL otherwise. |
| `github.scope` | Required: `repo`, `repos`, `org`, or `enterprise`. `repo` needs `owner` + `repo`; `repos` needs a nonempty `repos` list; `org`/`enterprise` need `owner`. |
| `auth` | Set `pat`, or all of `app_id`, `installation_id`, and `private_key_path`. A nonempty PAT takes precedence over App credentials. |
| `provisioning` | `pool` by default; also `autoscale`, compatibility alias `webhook`, or `scaleset`. |
| `webhook` | Autoscale listener, signature secret, path, and polling controls; see [Webhook](#webhook). |
| `metrics` | Optional Prometheus and liveness listener; see [Metrics and provisioning](#metrics-and-provisioning). |
| `cache`, `git_cache` | Optional Actions and source-cache services; see [Cache](#cache) and [Git cache](#git-cache). |
| `pools` | One or more backend/capacity definitions; see [Common pool fields](#common-pool-fields). |
| `log.level`, `log.format` | `info`, `text`. |

Use environment references for secrets rather than literal values:

```yaml
auth:
  pat: "${GITHUB_PAT}"
cache:
  access_token: "${MULTIRUNNER_CACHE_ACCESS_TOKEN}"
webhook:
  secret: "${GITHUB_WEBHOOK_SECRET}"
```

Only `auth.pat`, `auth.private_key_path`, `webhook.secret`, and
`cache.access_token` expand `$NAME` or `${NAME}`. A missing referenced variable
becomes empty. Expansion is whole-value only: a value that does not begin with
`$` is used literally, and a value such as `${NAME}-suffix` is treated as one
variable name rather than an interpolation, so it resolves to empty.

The loader reads `<config-dir>/.env`, then `./.env`; an already exported
environment variable wins over both, and the first file wins over the second.
Both files accept blank lines, `#` comments, an optional `export ` prefix, and
matching surrounding single or double quotes around the value. Restrict access
to both files and never put JIT configuration or tokens in logs.

## GitHub target and authentication

| Field | Effect / constraint |
|---|---|
| `github.url` | GitHub.com by default. For GHES, use the GHES web base URL, not a repository URL or its `/api/v3` endpoint. |
| `github.scope` | Required: `repo`, `repos`, `org`, or `enterprise`. |
| `github.owner` | Required for `repo`, `org`, and `enterprise`; for `repos`, it supplies the owner for short repository entries. |
| `github.repo` | Required only for `scope: repo`; it is ignored for `scope: repos`, where leaving it set raises a startup/`--dry-run` warning. |
| `github.repos` | Required nonempty list for `scope: repos`. Each entry is `repo` (uses `owner`) or `owner/repo`; duplicates are rejected case-insensitively. An entry may contain at most one `/`, must have nonempty owner and repo parts, and must contain no whitespace. Entries and `github.owner` are whitespace-trimmed before validation. |
| `auth.pat` | A nonempty PAT takes precedence over App credentials. Use it only when its scope is required. |
| `auth.app_id`, `auth.installation_id`, `auth.private_key_path` | All three are required when no PAT is set. The service identity must be able to read the PEM path without exposing its contents. |

With App authentication, every `github.repos` entry must belong to one
installation account. `multirunner connect` supports only repo or organization
targets; it updates the selected scope/owner and App auth, removes a PAT, writes
a private key, and is not a GHES-aware setup flow. It does not clear stale
`github.repo`/`github.repos` fields for an organization target, configure or
activate a webhook, or update YAML transactionally. See the
[CLI reference](cli-reference.md#connect) and
[authentication reference](../references/authentication.md) before using it.

## Common pool fields

Every `pools[]` entry needs a unique `name` and `os: linux` or `os: windows`.

| Field | Effect / default |
|---|---|
| `backend` | Omit or use `docker` for the Docker-compatible backend; `containerd` is Windows runhcs, `qemu` is a Windows VM, and `host` runs directly as the current Windows user. Unknown values are rejected. |
| `size` | Concurrent slots: warm capacity in `pool`, active-per-pool cap in `autoscale`, and maximum concurrent runners in `scaleset`. `0` becomes `1`; lower values are rejected. `backend: host` requires exactly `1`. Account for RAM, disk, and image/overlay capacity per slot. A fixed `repos` pool needs enough slots to cover its repositories. |
| `labels` | Runner routing labels; set labels that workflows actually request. Autoscale picks the first YAML-order pool with all requested labels and spare capacity, so put broad fallback pools last. |
| `runner_group_id` | Numeric GitHub runner group for `pool`/`autoscale`; `0` becomes `1`. It is not used by scale sets. |
| `work_folder` | Runner work directory; `_work` by default. |
| `name_prefix` | Prefix for `pool`/`autoscale` ephemeral runner names; `multirunner` by default. Scale sets use their own `mr-scaleset-*` names. |
| `max_consecutive_failures` | `pool`/`autoscale` failure-log threshold; `0` becomes `5`. It is not a circuit breaker: slots continue exponential retry. A negative value is accepted and makes the extra "hit max consecutive failures" message log from the first failure. Scale-set runners do not use it. |
| `scale_set`, `runner_group` | Scale-set-only fields. `scale_set` is required and unique per pool; empty `runner_group` selects GitHub's default group. Startup can create or update this remote GitHub state, including labels. |
| `image`, `image_tier` | Container image selection for Docker and containerd; see [Images and tiers](#images-and-tiers). QEMU ignores them. Host pools have no image and reject explicit image settings other than the default `minimal` tier. |
| `repository`, `workflows`, `workflow_event`, `workflow_actor`, `workflow_ref` | Optional autoscale authorization tuple. The launcher refuses to register that pool when repository or active workflow-run metadata differs. |
| `docker`, `containerd`, `qemu`, `host` | Backend blocks. Only the block matching `backend` is accepted. `docker.host` is required for Docker and containerd, but not QEMU or host. |
| `tool_cache` | See [Tool cache and Docker socket](#tool-cache-and-docker-socket). |

`docker.host` is required for Docker and containerd pools. It is the endpoint
used by Docker-compatible backends, with one containerd exception called out
below. QEMU and host pools do not use it.

## Images and tiers

`image` wins over `image_tier`. Without `image`, `minimal` (also the default)
uses the published `gerardsmit/multirunner-runner-<os>:latest` image. Known tiers
are pulled automatically:

| Pool OS | Published `image_tier` values |
|---|---|
| Linux | `minimal`, `native-build`, `node`, `dotnet`, `rust`, `go` |
| Windows containers | `minimal`, `node`, `dotnet`, `buildtools`, `buildtools:<manifest-line>` |
| QEMU Windows VM | None; bake tools into the golden with `qemu.tools`. |
| Windows host | None; jobs use tools installed for the current Windows user. |

The unqualified Windows `buildtools` tier follows the current manifest default;
the available `buildtools:<line>` values come from the release manifest
embedded in the binary; an unknown line is rejected.

An unknown but syntactically valid tier resolves to
`multirunner/runner-<os>-<tier>:dev`. The CLI does **not** build it. Build and
preload that exact image (or make it pullable) before use. Unknown tiers must be
lowercase letters/digits separated by `.`, `_`, or `-`, and at most 64
characters; otherwise configuration loading fails.

## Linux Docker or Podman

Use the Docker-compatible API endpoint. There is no separate `podman` backend
configuration; leave `backend` omitted or set it to `docker`.

```yaml
pools:
  - name: linux-node
    os: linux
    size: 2
    image_tier: node
    labels: [self-hosted, linux, x64, node]
    docker:
      host: "unix:///var/run/docker.sock"
```

For Podman, enable its API service and point the same field at its compatible
socket, for example `unix:///run/user/<uid>/podman/podman.sock`. Do not expose a
daemon TCP listener beyond a protected local network. `docker.isolation` is not
used by Linux containers.

The Docker backend maps a configured cache hostname to Docker's `host-gateway`,
which lets an embedded cache be reached from a Linux container. See
[Cache](#cache) for listener and advertisement rules.

### Chromium sandbox: seccomp profile and shared memory

Headless Chromium starts its namespace sandbox with `clone` and `unshare` calls.
In the reproduction that motivated this feature, Docker's default seccomp
profile refused them, so a job that ran Chromium, for example through
Playwright, failed with:

```text
Failed to move to new namespace: PID namespaces supported, Network namespace supported, but failed: errno = Operation not permitted
Zygote process exited prematurely with exit code 82
```

The process then exited with status 134. The same message can also come from
AppArmor, the kernel, or the runtime. Use [Diagnosing namespace failures](#diagnosing-namespace-failures)
before changing the profile. Multirunner never changes Docker's default profile.
Each pool can name its own profile:

```yaml
pools:
  - name: linux-chromium
    os: linux
    labels: [self-hosted, linux, x64, chromium]
    container:
      shm_size_mb: 1024
    docker:
      host: "unix:///var/run/docker.sock"
      seccomp_profile: "/etc/multirunner/seccomp/chromium.json"
```

| Key | Type and unit | Default / constraint |
|---|---|---|
| `container.shm_size_mb` | integer, MiB | Omitted: Docker's default (64 MiB). Must be `>= 0` and must fit in bytes. Sets `HostConfig.ShmSize` (`/dev/shm`). |
| `docker.seccomp_profile` | path string | Omitted: Docker's default profile. Read and validated when the configuration loads: a regular file of at most 1 MiB holding a JSON object whose `defaultAction` is a `SCMP_ACT_*` name. Sent to the daemon as `SecurityOpt: seccomp=<file contents>`. |

- **Units.** `shm_size_mb` uses mebibytes, like `memory_mb`. The value is
  multiplied by 1,048,576 to produce bytes.
- **Backends.** Both keys are for Linux pools on the Docker backend, which also
  covers Podman's Docker-compatible endpoint. Startup fails for `os: windows`
  (Windows containers), `backend: containerd`, `backend: qemu`, and
  `backend: host`.
- **Podman version.** Podman reads an inline seccomp profile from version
  6.2.0, after upstream commit `4ce2583`. The reported affected releases are
  5.8.3, 6.0.0 and 6.1.0; they treat the value as a file path, so a pool with
  `docker.seccomp_profile` cannot start on them. This requirement applies only
  to `docker.seccomp_profile`. A pool that sets only `container.shm_size_mb` is
  not checked against Podman's version, so it starts on any Podman release. That
  does not mean the pool works. A larger `/dev/shm` does not replace a seccomp
  profile, and it does not fix syscall refusals from Chromium's sandbox. The
  6.2.0 minimum covers only the inline profile. It does not show that Chromium
  renders: that also depends on the profile's content, the kernel, user
  namespaces and other host controls. Test a Chromium pool on each Podman release
  you run, with the optional test below.
- **Startup check.** Before any runner is launched, Multirunner asks a pool with
  `docker.seccomp_profile` for the daemon's version. The check runs for fixed
  pools, autoscale and scale sets alike. A daemon that reports a `Podman Engine`
  component older than 6.2.0 stops the pool with an error that names the pool,
  the key, the detected version and the minimum. Docker daemons and Podman 6.2.0
  or newer pass. A Podman daemon whose version cannot be read also fails, because
  Multirunner does not assume support. Multirunner never falls back to Docker's
  default profile or to a container without a filter. Pools without a custom
  profile do not query the version.
- **Per pool.** Each pool's values apply only to its own containers.
- **Compatibility.** Omitting both keys produces the same container as before.
- **Memory limits.** `/dev/shm` is memory (tmpfs) charged to the container's
  memory cgroup. When `container.memory_mb` is set, a large `shm_size_mb` uses
  part of that limit, so keep it well below `memory_mb`. Without `memory_mb`
  there is no cgroup limit to share.
- **Relative paths** in `seccomp_profile` resolve from the working directory of
  the Multirunner process. Use an absolute path.
- **Restart.** The profile is read at startup only. Restart Multirunner after
  changing the file.

Multirunner's shared-memory setting was not shown to be required by the
reproduction that motivated it. A heavy canvas workload rendered with 64 MiB and
with 1 GiB. Raise `shm_size_mb` only when a job shows `/dev/shm` exhaustion or a
Chromium bus error.

#### Security

- The profile is an administrator decision. The file path lives in the
  orchestrator's configuration, and workflows that run on runners cannot change
  it.
- Docker's default profile is itself an allowlist. A profile with
  `defaultAction: SCMP_ACT_ERRNO` is also an allowlist: only the syscalls named
  in its `SCMP_ACT_ALLOW` rules run. A profile with `defaultAction:
  SCMP_ACT_ALLOW` is not restrictive by default. It permits every syscall that
  no later rule restricts, and a rule can still deny a specific syscall. Review
  the rules, not only the default. Loosening the default is the dangerous change.
- Multirunner checks only the structure of the file: a regular file, at most 1
  MiB, a JSON object whose `defaultAction` is a `SCMP_ACT_*` name, and a `syscalls`
  value that is an array when the key is present. An explicit `"syscalls": null`
  is rejected; omit the key instead. It does not judge the rules. Action names are
  validated by the daemon when the container is created or started, so a name
  the daemon does not know fails that launch with the daemon's error.
- The official Playwright profile is
  [`utils/docker/seccomp_profile.json`](https://github.com/microsoft/playwright/blob/main/utils/docker/seccomp_profile.json).
  It uses `SCMP_ACT_ERRNO` as its default, allows a list of syscalls through
  `SCMP_ACT_ALLOW` rules, and adds user-namespace permissions to Docker's default
  profile. It is an example for your own copy, not a Multirunner default. Review
  it before use, and re-check it when you upgrade Docker or Chromium.
- **Adapted profile for Podman 6.2.1 (validated, not official).** The Playwright
  profile at commit `ae935a43d9e376e4759548f6b3c6905c7b282333` (SHA-256
  `cc3e61cabda6bbc1e53e54d27ba4d55a9d3be829b6dd1a596f4a7b31b1cc7849`) has no rule
  for `clone3`, and its default is `SCMP_ACT_ERRNO`. With that profile, a direct
  `clone3` syscall returns `ENOSYS` (38) under Docker 29.10.2 and `EPERM` (1)
  under Podman 6.2.1. The probe passed a zero-size argument so that no process
  was created. glibc's `posix_spawn` falls back to
  `clone` on `ENOSYS`, so the call succeeds on Docker. On Podman, the same call
  fails and Chromium's crashpad handler exits with status 133. This document does
  not establish why the two runtimes return different errors. Adding one rule,
  `{"names":["clone3"],"action":"SCMP_ACT_ERRNO","errnoRet":38}`, to the end of
  the `syscalls` array makes Chromium render on Podman 6.2.1 (SHA-256
  `54c8dd7351d457aa6fe130a8ebd0de0a6a23da9ffdd244f4c2793a1992ba5eeb`). The
  default action and every other rule are unchanged. This is an adaptation of the
  official profile and must be labelled as one. Multirunner does not create or
  apply it. In the same matrix, the negative control that denies user namespaces
  still fails on Docker and Podman with the adapted profile, so the rule does not
  restore the sandbox's refused syscalls.
- Risk scope, by level:
  - **Container.** A profile that allows more syscalls, or that is applied
    with `SCMP_ACT_ALLOW` as its default, widens what one job's processes may
    do inside their own container. Namespaces and capabilities still limit
    them.
  - **Pool.** Every job on the pool gets the same profile, so one loose profile
    affects all jobs that the pool's runners accept. Use a separate pool for
    jobs that need a different profile.
  - **Host.** A profile does not protect the host from a container that also
    has a privileged setting, a mounted Docker socket, or host namespaces. The
    profile is one layer among several, not a boundary by itself.
- Store the file where only administrators can write it.
- Do not work around a namespace failure with `--privileged`, `--no-sandbox`,
  `seccomp=unconfined`, `CAP_SYS_ADMIN`, a global daemon change, or a mounted
  Docker socket. Each of these weakens every job on the host.

#### Playwright and Chromium

Playwright disables the Chromium sandbox by default: unless `chromiumSandbox` is
`true`, it adds `--no-sandbox` to the launch arguments. Enable the sandbox
explicitly in the job's code:

```js
const browser = await chromium.launch({ chromiumSandbox: true });
```

Run the job as a non-root user. The Chromium sandbox is not available to root,
and the runner image uses `runner` (uid 1001).

#### Diagnosing namespace failures

Chromium's message, `Failed to move to new namespace ... errno = Operation not
permitted`, shows only that creating a namespace was refused. It does not say
which layer refused it. Check the layers in this order:

| Layer | How to check | Symptom when it is the cause |
|---|---|---|
| Container seccomp profile | `docker inspect` shows the pool's `SecurityOpt`. Run `grep ^Seccomp: /proc/self/status` in the container: `2` means a filter is active. Run the same command with and without the pool's profile. | The default profile, or a profile without the needed syscalls, refuses the namespace syscalls. Adding the pool's profile changes the outcome. |
| AppArmor | `docker info` lists the security options. On Ubuntu hosts, check whether `kernel.apparmor_restrict_unprivileged_userns` is set. | The same error persists after the profile is correct. The host AppArmor policy, not seccomp, refuses unprivileged user namespaces. |
| Kernel or host configuration | `sysctl user.max_user_namespaces` and, where present, `kernel.unprivileged_userns_clone`. | The value is `0`, or the setting disables unprivileged user namespaces. |
| Runtime and user | Confirm the job runs as the non-root `runner` user. Check whether the daemon is rootless or runs in a VM such as Docker Desktop. | The job runs as root, or the daemon's user-namespace setup differs from the host's. |

Use these checks in order. A change to one layer is confirmed only when the
Chromium job then exits 0. Container exit 82 and exit 134 both follow from a
crashed Chromium process, so they do not name a layer.

#### Verifying the settings

The Docker tests need a reachable Linux daemon, given by
`MULTIRUNNER_TEST_DOCKER_HOST`. With that variable set, the tests below fail
rather than skip when the daemon is missing or is not Linux. They use an inline
test-only profile that denies `link` and `linkat`. That profile is a fixture,
not a recommendation for production.

Required checks, run by the `docker-integration` job in
`.github/workflows/test.yml`:

```sh
MULTIRUNNER_TEST_DOCKER_HOST=unix:///var/run/docker.sock \
  go test ./internal/backend/ -v -count=1 \
  -run 'TestDockerLinuxSeccompProfileBlocksLinkSyscall|TestDockerDaemonRejectsUnknownSeccompAction|TestDockerLinuxShmSizeIsEnforcedInsideContainer'
```

- `TestDockerLinuxSeccompProfileBlocksLinkSyscall` runs one command under the
  default profile and under the denying profile. The hard link must succeed
  under the default and fail with `Operation not permitted` under the custom
  profile. `Seccomp: 2` is only supporting evidence.
- `TestDockerLinuxShmSizeIsEnforcedInsideContainer` sets 128 MiB, runs
  `df -Pk /dev/shm` inside the container, and checks the total capacity
  (131072 KiB, 134217728 bytes). It sets no seccomp profile.
- `TestDockerDaemonRejectsUnknownSeccompAction` checks that the daemon, not only
  Multirunner's structural check, rejects an unknown action.

Version-gate checks need no daemon. They cover the version parser, the Podman
identification, and the startup path:

```sh
go test ./internal/backend/ ./cmd/multirunner/ -count=1 \
  -run 'EngineVersion|CheckInlineSeccomp|CheckContainerSettings|PreparePoolSeccomp'
```

Optional Chromium rendering test. It needs an image that contains
`google-chrome` and the administrator's own profile, so it skips without them:

```sh
MULTIRUNNER_TEST_DOCKER_HOST=unix:///var/run/docker.sock \
MULTIRUNNER_TEST_CHROME_IMAGE=<image with google-chrome> \
MULTIRUNNER_TEST_SECCOMP_PROFILE=/etc/multirunner/seccomp/chromium.json \
  go test ./internal/backend/ -v -count=1 -run TestDockerLinuxChromiumSandboxRendersWithSeccompProfile
```

The Chromium test is not in CI. Its image is large and depends on the profile
an administrator chooses, so a pass there is evidence for that host only. It
also skips on a Podman daemon older than 6.2.0, which cannot read the inline
profile, and it runs with `NetworkMode: none` because it renders a local file.

#### Limitations

- Custom profiles can widen what a container may do, and Multirunner does not
  audit their rules.
- Windows containers do not support these keys.
- The profile is read at startup. A running runner keeps the profile it was
  launched with.

## Windows Docker / standalone Moby

The Docker-compatible Windows backend requires a Windows-container daemon. The
bundled installer enables the Containers feature (and Hyper-V on client
editions), then creates a standalone Moby service and the dedicated pipe:

```powershell
multirunner install-windows-daemon --dry-run
multirunner install-windows-daemon
```

Review the dry-run feature, service, data-root, and reboot plan before approving
the elevated install.

```yaml
pools:
  - name: windows-moby
    os: windows
    backend: docker                 # optional; Docker is the default
    size: 2
    image_tier: dotnet
    labels: [self-hosted, windows, x64, dotnet]
    docker:
      host: "npipe:////./pipe/docker_engine_windows"
      isolation: auto
```

`docker.isolation` accepts `process`, `hyperv`, or `auto`/empty. Automatic
selection works only with a verified-local Windows named pipe: it uses `process`
on Windows Server and `hyperv` on Windows client editions. For a remote/TCP
daemon or a non-Windows controller, choose `process` or `hyperv` explicitly.

`docker.windows_dind` is currently **unused**. Do not rely on its advertised
`off`, `host-pipe`, or `hyperv` values.

`install-windows-daemon` may create the `docker-users` group and add the
invoking user. Require a sign-out/in before assuming the new membership works.

## Windows containerd / runhcs / nerdctl

This is the Windows-native containerd path. Install the supported runtime on a
Windows host, then reboot if the command enables Windows features:

```powershell
multirunner install-containerd --dry-run
multirunner install-containerd
```

Review the dry-run feature, service, download, and reboot plan before approving
the elevated install.

```yaml
pools:
  - name: windows-containerd
    os: windows
    backend: containerd
    size: 2
    image_tier: node
    labels: [self-hosted, windows, x64, node]
    docker:
      host: "required-but-ignored" # current validation workaround
    containerd:
      address: '\\.\pipe\containerd-containerd'
      namespace: multirunner
      isolation: auto
      # nerdctl: 'C:\Program Files\containerd\bin\nerdctl.exe'
```

| `containerd` field | Effect / default |
|---|---|
| `address` | containerd pipe; `\\.\pipe\containerd-containerd` by default. |
| `nerdctl` | Path to `nerdctl.exe`; empty looks it up on `PATH`. |
| `namespace` | `multirunner` by default. |
| `isolation` | `process`, `hyperv`, or `auto`/empty; automatic mode is process on Server and Hyper-V on client. |

**Current implementation constraint:** validation still requires a nonempty
`docker.host` for `backend: containerd`, but the containerd backend ignores it.
Keep the clearly labelled placeholder until that validation is removed. Set
`os: windows`; runhcs reports a Windows container OS regardless of the field.

**Installer boundary:** `install-containerd` takes over the generic
`containerd` service: its apply operation overwrites its configuration, changes
machine PATH, and stops/re-registers that service. Do not use it as a probe or
apply it on a shared containerd host without an approved backup/migration plan.

For cache URLs using a hostname, nerdctl cannot add a host alias on Windows.
multirunner instead rewrites the URL to the Windows NAT gateway when it launches
the container.

## Windows host runner

`backend: host` runs the stock Actions runner directly on the Windows machine
as the user running multirunner. It provides no container or VM isolation: a
job can access that user's files, drives, credentials, network access, and
signed-in tools. Use it only for trusted workflows that specifically need the
host.

Host pools require `os: windows`, `size: 1`, and a safe single directory name
for `work_folder`; names belonging to the runner install such as `bin`,
`_diag`, and `run.cmd` are rejected because the work folder is deleted after
each job. Host pools reject image, Docker, container, and active `tool_cache`
settings. By default they also require the complete autoscale workflow
authorization tuple; `host.allow_unrestricted: true` is an explicit opt-out
that lets any job routed to the pool's labels run with the user's authority.

```yaml
github:
  scope: repo
  owner: my-org
  repo: my-repo

provisioning: autoscale

pools:
  - name: trusted-host
    os: windows
    backend: host
    size: 1
    labels: [self-hosted, windows, trusted-host]
    repository: my-org/my-repo
    workflows: [.github/workflows/trusted-host.yml]
    workflow_event: workflow_dispatch
    workflow_actor: octocat
    workflow_ref: main
    host:
      runner_dir: 'D:\multirunner\trusted-host\runner'
      state_dir: 'D:\multirunner\trusted-host\state'
```

| `host` field | Effect / default |
|---|---|
| `runner_dir` | Verified runner installs, one subdirectory per version. Empty uses `%LOCALAPPDATA%\multirunner\host\<pool>\runner` (or the OS temp directory when `LOCALAPPDATA` is unavailable). |
| `state_dir` | Ownership/PID records, per-job logs, and archived diagnostics. Empty uses the matching `...\host\<pool>\state` directory. Explicit host runner/state paths must be absolute, case-insensitively distinct after `.`/`..` normalization, and non-overlapping. Neither explicit nor default paths may use Windows device namespaces (`\\?\` or `\\.\`). |
| `runner_version`, `runner_sha256` | Empty uses the embedded release-manifest version and Windows x64 digest. A custom version requires its 64-hex SHA-256. |
| `keep_workspace` | `false`. Keeps the work folder after a job for debugging; runner credentials and diagnostics are still reset. |
| `allow_unrestricted` | `false`. When true, removes the workflow-allowlist requirement; it does not add isolation. |
| `allow_local_system` | `false`. When false, startup refuses `NT AUTHORITY\SYSTEM`, the default identity of `multirunner service install`. Prefer configuring the service to run as the intended user instead of opting in. |

The first real startup downloads the pinned `actions/runner` archive, verifies
its SHA-256, and installs it once per pool. Before and after every job,
multirunner clears the runner registration files and work directory and moves
`_diag` under `state_dir`; it keeps the newest 20 job logs and diagnostic
directories. Startup recovers interrupted non-scale-set runners only when the
recorded PID and start time still identify the same process. Jobs inherit the
user environment except `.env` keys, referenced secret variables, variables
holding resolved secret values, and inherited `MULTIRUNNER_*`. The git-mirror
integration deliberately injects `MULTIRUNNER_GIT_MIRROR` when enabled.

`multirunner doctor` checks the backend and configured paths without creating
directories, downloading the runner, or recovering old processes.
`multirunner run --dry-run` reports the direct-host authority and whether the
pool is allowlisted or unrestricted. A real run performs recovery and any
needed verified download.

## QEMU Windows VM

QEMU is a **Windows guest backend by design**. Configure `os: windows`; the
schema does not currently reject another OS value, but it is unsupported. It
needs `qemu-system-x86_64` and `qemu-img` on `PATH`, a pre-baked qcow2 golden,
and enough disk for one copy-on-write overlay per active slot. It needs no
`docker.host`.

```yaml
pools:
  - name: windows-vm
    os: windows
    backend: qemu
    size: 1
    labels: [self-hosted, windows, x64, vm]
    qemu:
      golden: /var/lib/multirunner/windows-server.qcow2
      work_dir: /var/lib/multirunner/qemu-work
      mem_mb: 4096
      cpus: 2
      accel: ""                    # automatic host-compatible acceleration
      bake_iso: /srv/isos/WindowsServer.iso
      bake_iso_sha256: <64-hex-sha256>
      tools: [dotnet, "node:24", "buildtools:17"]
```

| `qemu` field | Effect / default |
|---|---|
| `golden` | Required path to the baked qcow2 image. |
| `work_dir` | Per-job overlays, JIT ISOs, NVRAM copies, and serial logs; defaults to the OS temp directory plus `multirunner-vm`, which every QEMU pool that omits it shares. Set a dedicated directory per pool and never store a golden in it. `doctor` never cleans it, but a non-dry-run `run` or installed-service start/restart removes matching top-level `*.qcow2`, `*.iso`, `*.vars.fd`, and `*.serial.log` files after golden housekeeping and before the reachability preflight. |
| `mem_mb`, `cpus` | Per-VM resources; values at or below zero use 4096 MB and 2 vCPUs. |
| `accel` | Empty detects KVM (Linux amd64 with usable `/dev/kvm`), WHPX (Windows amd64), HVF (macOS amd64), otherwise TCG. Explicit values are passed to QEMU. |
| `bake_iso`, `bake_iso_sha256` | ISO for automatic rebuilds; the optional 64-hex digest rejects unexpected media. The ISO content is fingerprinted whenever configured. |
| `runner_version`, `runner_sha256` | Runner used for (re)bakes. Empty uses the embedded release-manifest version and digest. A custom version requires its SHA-256 for `bake`, or when configured `bake_iso` makes startup evaluate rebuild inputs; `doctor` does not enforce it for an existing golden alone. |
| `licensed` | Records that a real key/KMS is configured; it skips evaluation-license housekeeping, but does not activate Windows. |
| `tools` | Valid selectors: `dotnet[:major]`, `node[:major]`, `go`, `buildtools[:line]`. Bare `node` expands to every manifest major, bare `dotnet` to every bakeable channel the manifest targets at QEMU, and bare `buildtools` to the manifest default line. They are validated at config load and should match the bake command. |

`image` and `image_tier` are **ignored** for QEMU (a startup warning names the
pool). The backend also silently ignores all launch mounts: `tool_cache`,
Docker-socket/DinD, and `git_cache.mode: mirror` do not reach the VM and
nothing warns. Bake toolchains into the golden;
use `git_cache.mode: dotgit-cache` rather than mount-based mirroring when its
other requirements are met.

With `bake_iso` configured, startup computes the golden fingerprint and can
rebuild a stale golden. Housekeeping runs once at orchestrator startup, not
periodically; drain active VMs before starting a service that could rearm or
rebuild a golden. Never keep a manually launched VM, golden, or forensic
artifact in `work_dir`. See [QEMU Windows runner reference](qemu-windows.md)
for baking, VNC/noVNC viewing, serial logs, and licensing; on macOS also read
[macOS host notes](../references/macos-host.md).

## Tool cache and Docker socket

For container backends, add the named-volume configuration beneath the relevant
pool; it is mounted only when both `mode: shared-volume` and `volume` are set:

```yaml
pools:
  - name: linux-node
    # ... os, labels, and docker configuration ...
    tool_cache:
      mode: shared-volume
      volume: mr-toolcache-linux
      readonly: true
```

| `tool_cache` field | Effect |
|---|---|
| `mode` | Only `shared-volume` mounts the configured named volume; `off` or empty has no effect. |
| `volume` | Required named volume. Empty has no effect. |
| `readonly` | `false` by default; set `true` to prevent jobs from changing the shared cache. |

The target is `/opt/hostedtoolcache` for Linux and
`C:\hostedtoolcache\windows` for Windows containers. QEMU ignores this mount;
host pools reject an active tool-cache configuration because they already use
the host's installed tools.

`docker.enable_dind: true` mounts `/var/run/docker.sock` into the runner at the
same path. It is Docker socket passthrough, not an embedded daemon. Access is
root-equivalent authority over that Docker host because a job can start
privileged containers and mount daemon filesystems. Keep it disabled unless the
job trust boundary explicitly allows it. Use a dedicated daemon, custom-only
label, and `repository` binding for container publication jobs; see
[Container build runners](container-build-runners.md). It is
primarily a Linux socket setting and does not make Windows DinD work.

`docker.share_workspace: true` additionally bind-mounts
`/home/runner/<work_folder>` into a Linux Docker runner. Use it only with a
dedicated daemon whose `/home/runner` path is backed by the workspace directory
created by `scripts/install-container-build-daemon.ps1`. Pass every pool's
`work_folder` to the installer's `-WorkFolders` parameter. Docker actions need
this shared path because their child containers bind the parent workspace.

## Cache

The embedded cache runs on the multirunner host when `cache.enabled: true`,
`cache.mode` is not `off`, and `cache.external_url` is empty.

```yaml
cache:
  enabled: true
  mode: local-server
  storage: filesystem
  path: /var/lib/multirunner/cache
  listen: "0.0.0.0:3000"           # firewall to runner networks only
  advertise_url: "http://host.docker.internal:3000"
  access_token: "${MULTIRUNNER_CACHE_ACCESS_TOKEN}"
  skip_token_validation: false
  max_age_days: 7
  max_size_gb: 50
  gc_interval_sec: 3600
```

| Field | Effect / default when enabled |
|---|---|
| `enabled` | `false` by default. `true` is still not enough to start the embedded server when `mode: off` or `external_url` is set. |
| `mode` | Empty becomes `local-server`; `off` prevents cache startup. Other values are not validated; do not use them. |
| `storage` | Empty becomes `filesystem`. The embedded server accepts only `filesystem`; any other value, including `minio`, fails startup. |
| `path` | Filesystem root for `cache.db` and blobs. It has no default; set an absolute writable host path rather than using the service working directory. |
| `listen` | `0.0.0.0:3000`; bind/firewall it deliberately. |
| `advertise_url` | Required for runner redirection; must be reachable from inside every runner. For the embedded server, use its untokenized base URL: Multirunner appends `/_mr/<token>`. Empty leaves runners on the upstream cache. |
| `external_url` | Uses an existing reachable cache instead of starting the embedded server. It still requires `enabled: true` and a mode other than `off`. For `cacheserver`, use the runner-reachable URL including `/_mr/<token>`. Current startup logging records it verbatim, including that path token; restrict service logs and rotate it if exposed. |
| `access_token` | Optional URL-path-safe token (no `/`, `?`, `#`, or escaping); the embedded server generates one on each start if omitted. It is not applied to `external_url`; set the matching token on the external service and include it in that URL. |
| `skip_token_validation` | Retained for configuration compatibility. CacheService bearer authentication is always validated against the configured upstream before repository and scope claims are trusted. |
| `upstream` | Catch-all upstream and runtime-token authority; defaults to GitHub's results receiver. Non-loopback endpoints must use HTTPS. The proxy rewrites the upstream URL and Host so artifact operations remain on GitHub while cache operations stay local. |
| `max_age_days`, `max_size_gb`, `gc_interval_sec` | Defaults: 7 days, unlimited size (`0` or lower), and 3600 seconds. Negative age disables age expiry; negative interval disables GC. |

Container Docker backends map the advertised hostname to their host gateway;
containerd rewrites it to the Windows NAT gateway; QEMU rewrites it to
`10.0.2.2`. The host listener must accept the resulting traffic. Metrics has no
built-in authentication; cache API access is path-token gated and can
additionally validate Actions bearer tokens, but the embedded cache's /health
endpoint is unauthenticated. Prefer loopback, a private network, or a firewall.

The embedded cache exposes its own `/health`; it is separate from
Multirunner metrics health. An external cache has its own health and retention
model. Changing embedded cache retention, size, or GC settings can cause a
later scheduled GC/sweep to delete existing data; the embedded cache's first
GC tick is after gc_interval_sec. Treat that as a cleanup decision.

## Git cache

```yaml
git_cache:
  mode: mirror                    # mirror | dotgit-cache | off
  path: /var/lib/multirunner/gitmirror
  max_age_days: 30
```

It is active only with `mode: mirror` or `dotgit-cache` and a nonempty `path`.
The current implementation initializes and refreshes mirrors only for
`github.scope: repo`; other scopes log a warning. `0` defaults to 30 days and a
negative `max_age_days` disables pruning.

`mirror` bind-mounts the host bare repository into container runners, so it is
not usable by QEMU. `dotgit-cache` serves a bundle through the configured cache
server and can seed QEMU Windows jobs, but requires all of the following:

- `github.scope: repo`;
- an enabled, runner-reachable embedded cache; and
- a nonempty `cache.advertise_url` so the bundle URL can be injected; and
- no `cache.external_url`, because an external cache does not expose
  Multirunner's git-bundle endpoint.

For private repositories, mirror refresh currently uses `auth.pat`; App
credentials are not supplied to Git fetches. That PAT then takes precedence for
all GitHub API calls as well. Mirror expiry can remove stale data after startup,
so review retention changes as a cleanup action.

## Logging

| Field | Effect / default |
|---|---|
| `log.level` | `info` by default. `debug`, `warn`, and `error` select those levels; any other nonempty value falls back to info. |
| `log.format` | `text` by default. Only `json` selects JSON output; any other value produces text. |

Use debug only for a bounded investigation and redact exported logs.

## Webhook

The `webhook` block is used only with `provisioning: autoscale` or its
compatibility alias `webhook`. It receives GitHub App `workflow_job` queued
events and feeds the autoscaler.

Only a delivery whose `action` is `queued` can launch capacity. Other
`workflow_job` actions return success without launching a runner. Under
`scope: repo` or `repos`, queued events for an empty or unmanaged repository
are ignored. Under `scope: org` or `enterprise` there is no repository filter:
any queued delivery that passes the signature check can launch a runner, so a
nonempty `secret` is the only gate.

| Field | Effect / default |
|---|---|
| `listen` | Empty disables the receiver. A nonempty address starts a plain-HTTP listener when autoscale runs. |
| `path` | `/webhook` when omitted for autoscale; set the same path in the external GitHub App webhook URL. It must begin with `/` and is not config-validated: a value with no `/` panics the orchestrator when the receiver registers, and a value such as `hooks/webhook` registers as a host-scoped route that never matches. |
| `secret` | GitHub HMAC-SHA256 secret. Keep it in an environment reference. Empty only logs a startup warning and then accepts unsigned events; it must not be exposed publicly. |
| `poll_interval_sec` | `0` becomes 300 seconds. A negative value disables polling. Polling works only for `repo` and `repos`; `org` and `enterprise` need a reachable signed webhook or a fixed pool. |

Terminate TLS and apply network restrictions outside Multirunner; the receiver
does not provide TLS. `doctor` does not prove public ingress, webhook
activation, signature verification, or end-to-end runner readiness. `connect`
does not persist this block or activate the App webhook; configure both
separately.

## Metrics and provisioning

Metrics are independent of the cache:

```yaml
metrics:
  listen: "127.0.0.1:9090"
```

An empty `metrics.listen` disables them. A configured listener exposes unauthenticated
`/metrics` and `/health`; proxy or firewall it if monitoring is remote.
`/health` always returns `200 ok` once listening. The listener starts after
GitHub client, golden housekeeping, and cache setup but before pool
preparation, so under the service it does not prove cache, backend, guest,
target/authentication, runner readiness, or even a successful startup. The
series are
`multirunner_runners_active{pool}`, `multirunner_jobs_total{pool,result}`
(`result` is `success` or `error`), and
`multirunner_reprovision_errors_total{pool}`; a `success` count means the
backend wait did not error, so a non-zero container exit still counts as
success and it does not mean GitHub marked the workflow job successful.

`provisioning` changes how the configured host capacity is consumed:

| Mode | Host-facing consequence |
|---|---|
| `pool` | Default; keeps `size` JIT runners per pool registered and idle. |
| `autoscale` / `webhook` | Launches on queued demand; polling defaults to 300 seconds only for `repo`/`repos`. Webhook delivery, when enabled, must be reachable and signed. |
| `scaleset` | GitHub drives demand. It supports `repo`, `org`, and `enterprise`, not `repos`; each pool needs a distinct `scale_set`. `size` remains the maximum concurrent runners. Startup creates, reuses, or updates remote scale-set labels and `runner_group` state. |

For a scale set with empty `labels`, GitHub receives the scale-set name as
the label. Treat a scale-set start/restart as a GitHub mutation and retain the
prior remote labels and runner group for rollback.

## Configuration lifecycle tools

The [CLI reference](cli-reference.md) is the canonical flag catalog. These are
the host-configuration commands to use at each lifecycle boundary:

| Command | Configuration role |
|---|---|
| `multirunner doctor --config <path>` | Read-only preflight for configured backends and repository-scoped checks; it does not prove cache, webhook, or guest readiness. |
| `multirunner run --config <path> --dry-run` | Loads the config and prints startup effects without starting services or runners. Run without `--dry-run` only after approval. |
| `multirunner detect` | Recommends a container image tier and pool block without editing the configuration. |
| `multirunner connect --dry-run` / `connect` | Preview or create App authentication and target changes; the apply command writes a key and YAML. |
| `multirunner service <action> --dry-run` | Preview service installation or control; `install` records the resolved config path. |
| `multirunner bake --dry-run` | Validate QEMU bake inputs and planned writes. Use [QEMU Windows](qemu-windows.md) for actual bake, VNC, and golden lifecycle guidance. |
| `multirunner install-windows-daemon --dry-run` / `install-containerd --dry-run` | Preview Windows runtime feature, download, service, and reboot effects before elevation. |
| `cacheserver` | Run an external cache. Give it a persistent `--access-token`, then set `cache.external_url` to the matching tokenized URL. |

`help` and `completion` do not configure a runner host. Hidden QEMU helpers
are diagnostic interfaces, not normal host configuration.

## Current implementation constraints

| Constraint | Operator action |
|---|---|
| `backend: containerd` requires nonempty `docker.host` | Supply a labelled placeholder; it is ignored by containerd. |
| `cache.storage: minio` | Do not configure it; filesystem is the only supported storage. |
| `docker.windows_dind` | Treat as inert; no Windows DinD mode is implemented. |
| QEMU `image`, `image_tier`, and mounts | Bake tools; use `dotgit-cache` for VM checkout acceleration. |
| Host backend under the default Windows service identity | Configure the service to run as the intended user. Do not set `host.allow_local_system` unless SYSTEM-level workflow execution is explicitly accepted. |
| Unknown `image_tier` | Build/preload the generated local `:dev` image yourself. |
| QEMU pool OS | Use `os: windows`; QEMU is a Windows backend by intent. |

## Minimal complete configurations

Each block below is a whole `config.yaml` that passes current validation. Swap
`auth.pat` for the `app_id`/`installation_id`/`private_key_path` trio where App
authentication is required.

### `provisioning: pool` — Linux Docker

```yaml
github:
  scope: repo
  owner: my-org
  repo: my-repo

auth:
  pat: "${GITHUB_PAT}"

provisioning: pool

pools:
  - name: linux
    os: linux
    size: 2
    labels: [self-hosted, linux, x64]
    docker:
      host: "unix:///var/run/docker.sock"
```

### `provisioning: autoscale` — Windows Docker (standalone Moby)

Polling is outbound-only and works for `repo`/`repos`. `webhook.listen` is
optional in the schema but required in practice for `org`/`enterprise`, which
cannot poll queued jobs.

```yaml
github:
  scope: org
  owner: my-org

auth:
  pat: "${GITHUB_PAT}"

provisioning: autoscale

webhook:
  listen: "0.0.0.0:8080"
  path: /webhook
  secret: "${GITHUB_WEBHOOK_SECRET}"
  poll_interval_sec: 300

pools:
  - name: windows
    os: windows
    size: 2
    image_tier: dotnet
    labels: [self-hosted, windows, x64, dotnet]
    docker:
      host: "npipe:////./pipe/docker_engine_windows"
      isolation: auto
```

### `provisioning: scaleset` — Windows containerd

`scaleset` supports `repo`, `org`, and `enterprise` but not `repos`. Every pool
needs its own unique `scale_set`. `docker.host` is still required by validation
even though the containerd backend ignores it.

```yaml
github:
  scope: org
  owner: my-org

auth:
  pat: "${GITHUB_PAT}"

provisioning: scaleset

pools:
  - name: windows-containerd
    os: windows
    backend: containerd
    size: 3
    image_tier: node
    labels: [self-hosted, windows, x64, node]
    scale_set: multirunner-windows
    runner_group: "Default"
    docker:
      host: "required-but-ignored" # current validation workaround
    containerd:
      address: '\\.\pipe\containerd-containerd'
      namespace: multirunner
      isolation: auto
```

### `provisioning: autoscale` — Windows host runner

This backend has no isolation. The authorization tuple below binds it to one
trusted workflow, event, actor, branch, and repository.

```yaml
github:
  scope: repo
  owner: my-org
  repo: my-repo

auth:
  pat: "${GITHUB_PAT}"

provisioning: autoscale

pools:
  - name: trusted-host
    os: windows
    backend: host
    size: 1
    labels: [self-hosted, windows, trusted-host]
    repository: my-org/my-repo
    workflows: [.github/workflows/trusted-host.yml]
    workflow_event: workflow_dispatch
    workflow_actor: octocat
    workflow_ref: main
```

### QEMU Windows VM on a Linux host

`backend: qemu` requires `qemu.golden` and takes no `docker.host`.

```yaml
github:
  scope: repo
  owner: my-org
  repo: my-repo

auth:
  pat: "${GITHUB_PAT}"

provisioning: pool

pools:
  - name: windows-vm
    os: windows
    backend: qemu
    size: 1
    labels: [self-hosted, windows, x64, vm]
    qemu:
      golden: /var/lib/multirunner/golden-servercore.qcow2
      work_dir: /var/lib/multirunner/vm
      mem_mb: 4096
      cpus: 2
```

## Complete key index

Every key the loader accepts, with its YAML type, default, and constraint. Keys
not listed here are rejected: YAML parsing is strict. "when enabled" means the
default is applied only while the owning feature is switched on.

| Key | Type | Default / constraint |
|---|---|---|
| `github.url` | string | `https://github.com`. GHES web base URL, not `/api/v3`. |
| `github.scope` | string | Required, one of `repo`, `repos`, `org`, `enterprise`. |
| `github.owner` | string | Trimmed. Required for `repo`/`org`/`enterprise`; for `repos` required unless every entry is `owner/repo`. |
| `github.repo` | string | Required for `scope: repo`. Ignored, with a warning, for `scope: repos`. |
| `github.repos` | list of string | Required nonempty for `scope: repos`. Entry is `repo` or `owner/repo`; trimmed; no whitespace; at most one `/`; no case-insensitive duplicates; with App auth all entries must share one owner. |
| `auth.pat` | string | Empty. `${VAR}` expanded. Nonempty wins over App credentials. |
| `auth.app_id` | integer | `0`. Required together with `installation_id` and `private_key_path` when no PAT is set. |
| `auth.installation_id` | integer | `0`. Required with `app_id`. |
| `auth.private_key_path` | string | Empty. `${VAR}` expanded. Required with `app_id`. |
| `provisioning` | string | `pool`. Also `autoscale`, `webhook` (alias for autoscale), and `scaleset`. Any other value is rejected. |
| `pools[].container.shm_size_mb` | integer (MiB) | Omitted: Docker default, 64 MiB. `>= 0`, fits in bytes, Linux Docker pools only. |
| `pools[].docker.seccomp_profile` | string (path) | Omitted: Docker default profile. Read and validated at load; a JSON object with a non-empty `defaultAction`; Linux Docker pools only. On Podman, requires 6.2.0 or newer, checked at startup. |
| `cache.enabled` | bool | `false`. |
| `cache.mode` | string | `local-server` when enabled. `off` prevents startup; other values are not validated. |
| `cache.storage` | string | `filesystem` when enabled. Any other nonempty value fails cache startup. |
| `cache.path` | string | No default. Root for `cache.db` and `blobs/`; set an absolute writable path. |
| `cache.listen` | string | `0.0.0.0:3000` when enabled. |
| `cache.advertise_url` | string | Empty, which leaves runners on the upstream cache. Trailing `/` is trimmed and `/_mr/<token>` is appended. |
| `cache.external_url` | string | Empty. Nonempty uses an existing cache instead of starting the embedded server; it still needs `enabled: true` and a `mode` other than `off`. |
| `cache.access_token` | string | Empty generates one per start. `${VAR}` expanded. Must be URL-path-safe (no `/`, `?`, `#`, and no character needing percent-escaping) or cache startup fails. Not applied to `external_url`. |
| `cache.skip_token_validation` | bool | `false`. Retained for compatibility; CacheService bearer authentication is always validated against the configured upstream. |
| `cache.upstream` | string | `https://results-receiver.actions.githubusercontent.com` when enabled. Non-loopback endpoints must use HTTPS. Empty disables both the catch-all proxy and secure CacheService authentication. |
| `cache.max_age_days` | integer | `7` when enabled. `0` or lower after defaulting disables age expiry. |
| `cache.max_size_gb` | integer | `0` = unlimited. |
| `cache.gc_interval_sec` | integer | `3600` when enabled. `0` or lower after defaulting disables GC. |
| `git_cache.mode` | string | Empty (off). `mirror` or `dotgit-cache` enable it, and only together with a nonempty `path`. |
| `git_cache.path` | string | No default. Required nonempty for either enabled mode. |
| `git_cache.max_age_days` | integer | `30` when enabled. `0` or lower never prunes. |
| `webhook.listen` | string | Empty disables the receiver. Plain HTTP; autoscale modes only. |
| `webhook.path` | string | `/webhook` when provisioning is `autoscale`/`webhook`; not defaulted in other modes. Must begin with `/`; not config-validated. |
| `webhook.secret` | string | Empty accepts unsigned events after a startup warning. `${VAR}` expanded. |
| `webhook.poll_interval_sec` | integer | `300` when provisioning is `autoscale`/`webhook`. Negative disables polling. Polling only works for `repo`/`repos`. |
| `metrics.listen` | string | Empty disables `/metrics` and `/health`. No authentication. |
| `log.level` | string | `info`. `debug`, `warn`, `error` select those levels; any other value falls back to info. |
| `log.format` | string | `text`. Only `json` selects JSON output. |
| `pools` | list | At least one entry is required. |
| `pools[].name` | string | Required, unique across pools. |
| `pools[].os` | string | Required, `linux` or `windows`. |
| `pools[].backend` | string | Empty = `docker`. Also `containerd` (Windows), `qemu` (Windows VM), and `host` (direct Windows host execution). Any other value is rejected. |
| `pools[].size` | integer | `0` becomes `1`; negative is rejected. Host pools require exactly `1`. |
| `pools[].image` | string | Empty. Wins over `image_tier`. Ignored by QEMU and rejected by host pools. |
| `pools[].image_tier` | string | `minimal`. A published flavor pulls its tag; an unknown but syntactically valid tier resolves to a local `multirunner/runner-<os>-<tier>:dev` that is never built for you. An unknown tier must be `[a-z0-9]` groups separated by `.`, `_`, or `-`, and at most 64 characters, otherwise config load fails. Not validated when `image` is set or the backend is QEMU/host; host permits only the default `minimal` value. |
| `pools[].labels` | list of string | Empty. Routing labels. A scale set with empty labels receives its scale-set name as the label. |
| `pools[].runner_group_id` | integer | `0` becomes `1`. Used by `pool`/`autoscale`; scale sets resolve the group from `runner_group` instead. |
| `pools[].work_folder` | string | `_work`. Host pools require one portable relative directory name, not a nested path or a runner-install name such as `bin`, `_diag`, or `run.cmd`. |
| `pools[].name_prefix` | string | `multirunner`. Runner names become `<prefix>-<os>-<random>`. Not used by scale sets. |
| `pools[].max_consecutive_failures` | integer | `0` becomes `5`. Log threshold only; retries never stop. |
| `pools[].scale_set` | string | Empty. Required, and unique per pool, when `provisioning: scaleset`; ignored in other modes. |
| `pools[].runner_group` | string | Empty selects GitHub's default group. Scale-set mode only. |
| `pools[].repository` | string | Empty. Optional `owner/repo` binding accepted only with autoscale provisioning and a repository managed by the configured GitHub scope. |
| `pools[].workflows` | string array | Empty. Allowed workflow file paths for an authorized pool; requires `repository`, `workflow_event`, `workflow_actor`, and `workflow_ref`. |
| `pools[].workflow_event` | string | Empty. Exact workflow-run event required when `workflows` is configured. |
| `pools[].workflow_actor` | string | Empty. GitHub login that must be the workflow run's `triggering_actor`. Missing metadata is rejected. |
| `pools[].workflow_ref` | string | Empty. Exact `head_branch` required when `workflows` is configured, normally the protected default branch. |
| `pools[].docker.host` | string | Required nonempty for Docker and containerd pools. Containerd ignores the value. QEMU and host pools do not use it. |
| `pools[].docker.tls.ca`, `cert`, `key` | string | Empty. Docker-backend mutual-TLS client files; all three are required together and require a `tcp://` Docker host. |
| `pools[].docker.enable_dind` | bool | `false`. `true` mounts `/var/run/docker.sock` into the runner at the same path. Linux container backends. |
| `pools[].docker.share_workspace` | bool | `false`. Shares `/home/runner/<work_folder>` with Docker action containers. Requires `enable_dind`, the Linux Docker backend, and `size: 1`; pools on one daemon must use distinct work folders. |
| `pools[].docker.isolation` | string | Empty/`auto`, `process`, or `hyperv`. Windows Docker backend only. `auto` requires a verified-local `npipe://` host and otherwise fails backend construction. Unused on Linux. |
| `pools[].docker.windows_dind` | string | Parsed but never read. Inert. |
| `pools[].tool_cache.mode` | string | Empty or `off` = no mount. Only `shared-volume` mounts, and only with a nonempty `volume`. Host pools reject an active mode. |
| `pools[].tool_cache.volume` | string | Empty = no mount. Named volume. |
| `pools[].tool_cache.readonly` | bool | `false`. |
| `pools[].containerd.address` | string | `\\.\pipe\containerd-containerd`. |
| `pools[].containerd.nerdctl` | string | Empty looks up `nerdctl.exe` on `PATH`; backend construction fails when it is not found. |
| `pools[].containerd.namespace` | string | `multirunner`. |
| `pools[].containerd.isolation` | string | Empty/`auto` = process on Windows Server, Hyper-V on client. Also `process` or `hyperv`. |
| `pools[].host.runner_dir` | string | Empty = `%LOCALAPPDATA%\multirunner\host\<pool>\runner` (OS temp fallback). Explicit values must be absolute Windows paths and cannot alias, contain, or be contained by another host runner/state path. Explicit and default paths cannot use device namespaces (`\\?\` or `\\.\`). |
| `pools[].host.state_dir` | string | Empty = `%LOCALAPPDATA%\multirunner\host\<pool>\state` (OS temp fallback). Holds ownership/PID records, job logs, and archived diagnostics; it has the same non-overlap rule as `runner_dir`. |
| `pools[].host.runner_version` | string | Empty uses the embedded manifest runner version. A custom version requires `runner_sha256`. |
| `pools[].host.runner_sha256` | string | Empty uses the embedded Windows x64 digest for the default version. A custom version requires a 64-hex digest. |
| `pools[].host.keep_workspace` | bool | `false`. Keeps the job work folder for debugging; runner registration state and diagnostics are still reset. |
| `pools[].host.allow_unrestricted` | bool | `false`. When false, a host pool requires the complete autoscale workflow authorization tuple. When true, any job routed to its labels can run with the multirunner user's authority. |
| `pools[].host.allow_local_system` | bool | `false`. When false, backend construction rejects `NT AUTHORITY\SYSTEM`. |
| `pools[].qemu.golden` | string | Required for `backend: qemu`. Path to the baked qcow2. |
| `pools[].qemu.work_dir` | string | Empty = `<OS temp dir>/multirunner-vm`, shared by every QEMU pool that omits it. Use a dedicated directory per pool. |
| `pools[].qemu.mem_mb` | integer | `0` or lower becomes `4096`. |
| `pools[].qemu.cpus` | integer | `0` or lower becomes `2`. |
| `pools[].qemu.accel` | string | Empty autodetects (`kvm`/`whpx`/`hvf`, otherwise `tcg`). Any other value is passed to QEMU as written; a resolved `tcg` logs a startup warning. |
| `pools[].qemu.bake_iso` | string | Empty disables automatic rebuilds. Nonempty makes startup and `run --dry-run` hash the whole ISO. |
| `pools[].qemu.bake_iso_sha256` | string | Empty. 64 hexadecimal characters; enforced on the bake path, not at config load. |
| `pools[].qemu.runner_version` | string | Empty uses the embedded manifest version (`2.337.0` in the current release). |
| `pools[].qemu.runner_sha256` | string | Empty. Required when `runner_version` is non-default; enforced on the bake path, not at config load. |
| `pools[].qemu.licensed` | bool | `false`. `true` skips evaluation-license housekeeping; it does not activate Windows. |
| `pools[].qemu.tools` | list of string | Empty. Selectors `dotnet[:major]`, `node[:major]`, `go`, `buildtools[:line]`; validated at config load, so an unknown selector fails startup. |
