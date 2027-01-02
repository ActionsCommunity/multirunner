// Package config defines the multirunner configuration schema and loader.
package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	imageversions "github.com/GerardSmit/multirunner/images"
	"github.com/GerardSmit/multirunner/internal/hostrunner"
	"github.com/GerardSmit/multirunner/internal/winvm"
	"gopkg.in/yaml.v3"
)

// Scope is the GitHub level a runner registers against.
type Scope string

const (
	ScopeRepo       Scope = "repo"
	ScopeRepos      Scope = "repos"
	ScopeOrg        Scope = "org"
	ScopeEnterprise Scope = "enterprise"
)

// Provisioning selects how runner slots are triggered.
type Provisioning string

const (
	ProvisioningPool      Provisioning = "pool"
	ProvisioningAutoscale Provisioning = "autoscale"
	ProvisioningWebhook   Provisioning = "webhook" // alias for autoscale (kept for compatibility)
	// ProvisioningScaleset lets GitHub drive capacity through a runner scale
	// set. Unlike pool and autoscale, the decision is not made here: a
	// long-poll session reports the desired runner count, which is the same
	// mechanism actions-runner-controller uses.
	ProvisioningScaleset Provisioning = "scaleset"
)

// IsAutoscale reports whether the provisioning mode scales on demand.
func (p Provisioning) IsAutoscale() bool {
	return p == ProvisioningAutoscale || p == ProvisioningWebhook
}

// IsScaleset reports whether GitHub drives capacity through a scale set.
func (p Provisioning) IsScaleset() bool {
	return p == ProvisioningScaleset
}

// Config is the root configuration.
type Config struct {
	GitHub       GitHub       `yaml:"github"`
	Auth         Auth         `yaml:"auth"`
	Provisioning Provisioning `yaml:"provisioning"`
	Cache        Cache        `yaml:"cache"`
	GitCache     GitCache     `yaml:"git_cache"`
	Webhook      Webhook      `yaml:"webhook"`
	Metrics      Metrics      `yaml:"metrics"`
	History      History      `yaml:"history"`
	Updates      Updates      `yaml:"updates"`
	Pools        []Pool       `yaml:"pools"`
	Log          Log          `yaml:"log"`

	// secretEnvNames are variables multirunner itself consumes (loaded from
	// .env or referenced as ${VAR}); see RunnerEnvSecrets.
	secretEnvNames []string
}

// Webhook configures the workflow_job webhook receiver (provisioning: webhook).
type Webhook struct {
	Listen          string `yaml:"listen"`
	Path            string `yaml:"path"`
	Secret          string `yaml:"secret"`
	PollIntervalSec int    `yaml:"poll_interval_sec"` // 0 = default 300s; <0 disables polling
}

// Metrics configures the Prometheus metrics + health endpoint.
type Metrics struct {
	Listen string `yaml:"listen"` // empty disables it
}

const MinHistorySyncIntervalSec = 30

// History configures the optional local workflow and runner history store.
type History struct {
	Enabled           bool              `yaml:"enabled"`
	DatabasePath      string            `yaml:"database"`
	Listen            string            `yaml:"listen"`
	SyncIntervalSec   int               `yaml:"sync_interval_sec"`
	Backfill          string            `yaml:"backfill"` // all_available | none
	RetentionDays     int               `yaml:"retention_days"`
	LegacyPrefixes    []string          `yaml:"legacy_runner_prefixes"`
	Notifications     Notifications     `yaml:"notifications"`
	OperationsConsole OperationsConsole `yaml:"operations_console"`
}

// OperationsConsole configures privileged local operator capabilities. Every
// capability defaults to disabled and must be deliberately enabled.
type OperationsConsole struct {
	Capabilities OperationsConsoleCapabilities `yaml:"capabilities"`
}

// OperationsConsoleCapabilities gates each privileged command family.
type OperationsConsoleCapabilities struct {
	PoolPauseResume bool `yaml:"pool_pause_resume"`
	PoolDrain       bool `yaml:"pool_drain"`
	RunnerTerminate bool `yaml:"runner_terminate"`
	RunnerRecycle   bool `yaml:"runner_recycle"`
	HistorySync     bool `yaml:"history_sync"`
	SupportBundles  bool `yaml:"support_bundles"`
	BackupCreate    bool `yaml:"backup_create"`
	RestoreStage    bool `yaml:"restore_stage"`
	UpdateStage     bool `yaml:"update_stage"`
	UpdateApply     bool `yaml:"update_apply"`
}

// Updates configures signed release inspection and staging. Application is
// always operator-triggered and remains disabled without TrustedRootPath.
type Updates struct {
	MetadataURL       string   `yaml:"metadata_url"`
	TrustedRootPath   string   `yaml:"trusted_root"`
	AllowedTargetKeys []string `yaml:"allowed_target_key_ids"`
	RevokedKeys       []string `yaml:"revoked_key_ids"`
	Repository        string   `yaml:"repository"`
	Workflow          string   `yaml:"workflow"`
	BuilderID         string   `yaml:"builder_id"`
	CheckEnabled      bool     `yaml:"check_enabled"`
}

// Notifications configures the fixed local AiText bridge and signed HTTPS alert receivers.
type Notifications struct {
	AiTextURL string                `yaml:"aitext_url"`
	Webhooks  []NotificationWebhook `yaml:"webhooks"`
}

// NotificationWebhook is one signed HTTPS alert receiver.
type NotificationWebhook struct {
	Name   string `yaml:"name"`
	URL    string `yaml:"url"`
	Secret string `yaml:"secret"`
}

// GitCache configures the host-resident bare-mirror git cache.
//   - mirror:       bind-mount the bare mirror into the runner (Docker/containers).
//   - dotgit-cache: serve the mirror as a git bundle over the cache server; a
//     runner job-started hook seeds the workspace from it so
//     checkout fetches only the delta. Works where mounts can't
//     (the QEMU VM), riding the cache server.
type GitCache struct {
	Mode string `yaml:"mode"` // mirror | dotgit-cache | off
	Path string `yaml:"path"`
	// MaxAgeDays removes bare mirrors not used (cloned/fetched/bundled) within
	// this many days. 0 => use the default; negative => never prune.
	MaxAgeDays int `yaml:"max_age_days"`
}

// Enabled reports whether any git mirror cache is active (both modes maintain a
// host bare mirror).
func (g GitCache) Enabled() bool {
	return (g.Mode == "mirror" || g.Mode == "dotgit-cache") && g.Path != ""
}

// DotGit reports whether the bundle-over-cache-server mode is selected.
func (g GitCache) DotGit() bool { return g.Mode == "dotgit-cache" && g.Path != "" }

// GitHub identifies the target and scope.
type GitHub struct {
	URL   string   `yaml:"url"`
	Scope Scope    `yaml:"scope"`
	Owner string   `yaml:"owner"`
	Repo  string   `yaml:"repo"`
	Repos []string `yaml:"repos"` // only for scope=repos: "repo" or "owner/repo"
}

// RepoRef is a resolved owner/repo pair from the repos list.
type RepoRef struct {
	Owner string
	Repo  string
}

// ParseRepoRef splits a repos entry into owner and repo. If the entry contains
// a slash, it is treated as "owner/repo". Otherwise the default owner is used.
func ParseRepoRef(entry, defaultOwner string) RepoRef {
	if i := strings.IndexByte(entry, '/'); i > 0 && i < len(entry)-1 {
		return RepoRef{Owner: entry[:i], Repo: entry[i+1:]}
	}
	return RepoRef{Owner: defaultOwner, Repo: entry}
}

// ResolvedRepos returns each repos entry parsed into owner/repo pairs.
func (gh GitHub) ResolvedRepos() []RepoRef {
	refs := make([]RepoRef, len(gh.Repos))
	for i, entry := range gh.Repos {
		refs[i] = ParseRepoRef(entry, gh.Owner)
	}
	return refs
}

// RepoTargets returns the concrete repositories available to repository-level
// diagnostics for both singular and plural repository scopes.
func (gh GitHub) RepoTargets() []RepoRef {
	switch gh.Scope {
	case ScopeRepo:
		return []RepoRef{{Owner: gh.Owner, Repo: gh.Repo}}
	case ScopeRepos:
		return gh.ResolvedRepos()
	default:
		return nil
	}
}

// Auth holds a PAT, GitHub App installation credentials, or a GitHub App
// device-flow user token. PAT takes precedence when set.
type Auth struct {
	PAT            string `yaml:"pat"`
	AppID          int64  `yaml:"app_id"`
	InstallationID int64  `yaml:"installation_id"`
	PrivateKeyPath string `yaml:"private_key_path"`
	// ClientID is the GitHub App client id for the device-flow user token; empty
	// means the shared App's default (ghapp.DefaultClientID). Not a secret.
	ClientID string `yaml:"client_id"`
	// TokenPath points at the JSON sidecar holding the device-flow user access
	// and refresh tokens. Tokens rotate on refresh, so they live here, never in
	// the YAML.
	TokenPath string `yaml:"token_path"`
}

// IsApp reports whether GitHub App installation auth is configured.
func (a Auth) IsApp() bool { return a.PAT == "" && a.AppID != 0 }

// IsDeviceApp reports whether GitHub App device-flow (user token) auth is
// configured: no PAT, no installation App id, and a token store path.
func (a Auth) IsDeviceApp() bool { return a.PAT == "" && a.AppID == 0 && a.TokenPath != "" }

// Cache configures the self-hosted cache server.
type Cache struct {
	Enabled      bool   `yaml:"enabled"`
	Mode         string `yaml:"mode"` // local-server | off
	Storage      string `yaml:"storage"`
	Path         string `yaml:"path"`
	Listen       string `yaml:"listen"`
	AdvertiseURL string `yaml:"advertise_url"` // URL of this cache as seen from inside runner containers
	ExternalURL  string `yaml:"external_url"`  // if set, use an already-running cache here instead of starting the embedded server
	AccessToken  string `yaml:"access_token"`  // optional shared path token for cache API URLs; generated when omitted
	// SkipTokenValidation is a deprecated compatibility field and is ignored.
	SkipTokenValidation bool   `yaml:"skip_token_validation"`
	Upstream            string `yaml:"upstream"`
	// Housekeeping (garbage collection of stored entries):
	MaxAgeDays    int `yaml:"max_age_days"`    // evict entries unused this many days (0 => default; <0 => never)
	MaxSizeGB     int `yaml:"max_size_gb"`     // LRU-evict to keep total blob size under this cap (0 => unlimited)
	GCIntervalSec int `yaml:"gc_interval_sec"` // sweep cadence (0 => default 3600; <0 => disabled)
}

// Pool is one per-OS pool of ephemeral runner slots.
type Pool struct {
	Name                   string          `yaml:"name"`
	OS                     string          `yaml:"os"`      // linux | windows
	Backend                string          `yaml:"backend"` // docker (default) | containerd | qemu | host
	Size                   int             `yaml:"size"`
	ImageTier              string          `yaml:"image_tier"`
	Image                  string          `yaml:"image"`
	Container              ContainerConfig `yaml:"container"`
	QEMU                   QEMU            `yaml:"qemu"`
	Host                   Host            `yaml:"host"`
	Containerd             Containerd      `yaml:"containerd"`
	RunnerGroupID          int64           `yaml:"runner_group_id"`
	Labels                 []string        `yaml:"labels"`
	Repository             string          `yaml:"repository"`
	Workflows              []string        `yaml:"workflows"`
	WorkflowEvent          string          `yaml:"workflow_event"`
	WorkflowActor          string          `yaml:"workflow_actor"`
	WorkflowRef            string          `yaml:"workflow_ref"`
	WorkFolder             string          `yaml:"work_folder"`
	NamePrefix             string          `yaml:"name_prefix"`
	Docker                 Docker          `yaml:"docker"`
	ToolCache              ToolCache       `yaml:"tool_cache"`
	MaxConsecutiveFailures int             `yaml:"max_consecutive_failures"`
	// ScaleSet names the runner scale set that feeds this pool when
	// provisioning is "scaleset". Each pool needs its own, because a scale set
	// carries one set of labels and therefore one runner OS.
	ScaleSet string `yaml:"scale_set"`
	// RunnerGroup is the runner group the scale set is created in. Empty means
	// the default group.
	RunnerGroup string `yaml:"runner_group"`
}

// CanServeRepository reports whether this pool may register a runner to target.
// An empty binding preserves the existing all-configured-repositories behavior.
func (p Pool) CanServeRepository(target string) bool {
	return p.Repository == "" || strings.EqualFold(p.Repository, target)
}

// CanServeJob applies the optional repository and workflow authorization tuple.
func (p Pool) CanServeJob(target, workflow, event, actor, ref string) bool {
	if !p.CanServeRepository(target) {
		return false
	}
	if len(p.Workflows) == 0 {
		return true
	}
	if !strings.EqualFold(p.WorkflowEvent, event) ||
		!strings.EqualFold(p.WorkflowActor, actor) ||
		!strings.EqualFold(p.WorkflowRef, ref) {
		return false
	}
	for _, allowed := range p.Workflows {
		if allowed == workflow {
			return true
		}
	}
	return false
}

const (
	bytesPerMiB  int64 = 1024 * 1024
	nanosPerCPU  int64 = 1_000_000_000
	maxMemoryMiB       = math.MaxInt64 / bytesPerMiB
	maxCPUCount        = math.MaxInt64 / nanosPerCPU
)

// ContainerConfig limits each container runner. MemorySwapMB is the total
// memory plus swap limit used by Docker, so setting it equal to MemoryMB
// disables swap. Zero values leave the backend defaults unchanged.
type ContainerConfig struct {
	CPUs         CPUCount  `yaml:"cpus"`
	MemoryMB     Mebibytes `yaml:"memory_mb"`
	MemorySwapMB Mebibytes `yaml:"memory_swap_mb"`
	DNS          []string  `yaml:"dns"`
}

// CPUCount is an integer number of virtual CPUs.
type CPUCount int64

// UnmarshalYAML rejects fractional and string CPU values.
func (c *CPUCount) UnmarshalYAML(node *yaml.Node) error {
	if node.Tag != "!!int" {
		return fmt.Errorf("CPU count must be an integer")
	}
	var value int64
	if err := node.Decode(&value); err != nil {
		return fmt.Errorf("decode CPU count: %w", err)
	}
	*c = CPUCount(value)
	return nil
}

// Mebibytes is an integer memory quantity in 1,048,576-byte units.
type Mebibytes int64

// UnmarshalYAML rejects fractional and string memory values.
func (m *Mebibytes) UnmarshalYAML(node *yaml.Node) error {
	if node.Tag != "!!int" {
		return fmt.Errorf("memory must be an integer number of MiB")
	}
	var value int64
	if err := node.Decode(&value); err != nil {
		return fmt.Errorf("decode memory: %w", err)
	}
	*m = Mebibytes(value)
	return nil
}

// NanoCPUs returns the Linux Docker CPU quota representation.
func (c ContainerConfig) NanoCPUs() int64 { return int64(c.CPUs) * nanosPerCPU }

// MemoryBytes returns the normalized container memory limit.
func (c ContainerConfig) MemoryBytes() int64 { return int64(c.MemoryMB) * bytesPerMiB }

// MemorySwapBytes returns the normalized total memory plus swap limit.
func (c ContainerConfig) MemorySwapBytes() int64 { return int64(c.MemorySwapMB) * bytesPerMiB }

func (c ContainerConfig) configured() bool {
	return c.CPUs != 0 || c.MemoryMB != 0 || c.MemorySwapMB != 0 || len(c.DNS) != 0
}

// publishedFlavors lists the per-OS image flavors CI builds and pushes as tags
// on gerardsmit/multirunner-runner-<os>. A pool's image_tier naming one of these
// resolves to the published tag; unknown tiers fall back to a local :dev build.
var publishedFlavors = newPublishedFlavors()

// newPublishedFlavors builds the flavor table, deriving the per-line Build Tools
// entries from the embedded image manifest so adding a release line there is the
// only edit needed.
func newPublishedFlavors() map[string]map[string]string {
	windows := map[string]string{
		"node":       "node",
		"dotnet":     "dotnet",
		"buildtools": "buildtools",
	}
	// Docker tags cannot contain a second colon, so image_tier buildtools:<line>
	// maps to the :buildtools-<line> tag CI pushes for that manifest line.
	for _, line := range imageversions.MustEmbedded().BuildTools.ReleaseLines() {
		windows["buildtools:"+line] = "buildtools-" + line
	}
	return map[string]map[string]string{
		"linux": {
			"native-build": "native-build",
			"node":         "node",
			"dotnet":       "dotnet",
			"rust":         "rust",
			"go":           "go",
		},
		"windows": windows,
	}
}

// validImageTiers lists the tiers accepted for an OS: minimal, then the
// published flavors sorted.
func validImageTiers(goos string) []string {
	tiers := make([]string, 0, len(publishedFlavors[goos])+1)
	for tier := range publishedFlavors[goos] {
		tiers = append(tiers, tier)
	}
	sort.Strings(tiers)
	return append([]string{"minimal"}, tiers...)
}

// ImageRef resolves the container image for a pool, in priority order:
//   - an explicit image: wins outright;
//   - tier "" / "minimal" -> the published :latest base image;
//   - a known published flavor -> the published :<flavor> tag;
//   - any other tier -> a local multirunner/runner-<os>-<tier>:dev build.
func (p Pool) ImageRef() string {
	if p.Image != "" {
		return p.Image
	}
	tier := p.ImageTier
	if tier == "" || tier == "minimal" {
		// Published image (built + pushed by CI), auto-pulled on first run — no
		// local build needed for the common case.
		return "gerardsmit/multirunner-runner-" + p.OS + ":latest"
	}
	if tag := publishedFlavors[p.OS][tier]; tag != "" {
		return "gerardsmit/multirunner-runner-" + p.OS + ":" + tag
	}
	return "multirunner/runner-" + p.OS + "-" + tier + ":dev"
}

// localImageTierPattern is Docker's grammar for one repository path component,
// which is where an unpublished tier ends up in the local :dev reference.
var localImageTierPattern = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
var updateKeyIDPattern = regexp.MustCompile(`\A[0-9a-fA-F]{64}\z`)

// maxLocalImageTierLength keeps the generated local reference well inside
// Docker's 255-character limit for the full repository name.
const maxLocalImageTierLength = 64

// validateImageTier rejects a tier that has no published flavor for the pool's
// OS and cannot be expressed as a local :dev build either, because it does not
// form a valid Docker repository component. Left unchecked those tiers only
// fail at launch time, as an "invalid reference format" from the daemon that
// names no pool and wastes a JIT runner registration. An unknown tier that is
// valid keeps falling back to a local build — a supported dev workflow.
func (p Pool) validateImageTier() error {
	if p.Image != "" || p.Backend == "qemu" || p.Backend == "host" {
		return nil
	}
	tier := p.ImageTier
	if tier == "" || tier == "minimal" || publishedFlavors[p.OS][tier] != "" {
		return nil
	}
	if len(tier) <= maxLocalImageTierLength && localImageTierPattern.MatchString(tier) {
		return nil
	}
	return fmt.Errorf("pools[%q].image_tier %q is not published for os=%s and cannot be built locally "+
		"(a local tier must be lowercase letters and digits separated by '.', '_' or '-', at most %d characters); valid tiers: %s",
		p.Name, tier, p.OS, maxLocalImageTierLength, strings.Join(validImageTiers(p.OS), ", "))
}

// ToolCachePath is the hostedtoolcache directory for the pool's OS.
func (p Pool) ToolCachePath() string {
	if p.OS == "windows" {
		return `C:\hostedtoolcache\windows`
	}
	return "/opt/hostedtoolcache"
}

// DockerSocketPath is the in-container docker socket path for DinD.
func (p Pool) DockerSocketPath() string {
	return "/var/run/docker.sock"
}

// SharedWorkspacePath is the runner work directory as seen by both the runner
// container and its Docker daemon.
func (p Pool) SharedWorkspacePath() string {
	return "/home/runner/" + p.WorkFolder
}

// QEMU configures the x86-64 Windows VM backend.
type QEMU struct {
	Golden  string `yaml:"golden"`   // path to the golden qcow2 (built by `multirunner bake`)
	WorkDir string `yaml:"work_dir"` // where per-job overlays/ISOs are written
	MemMB   int    `yaml:"mem_mb"`
	CPUs    int    `yaml:"cpus"`
	Accel   string `yaml:"accel"` // "" = auto (hardware acceleration on x86-64; TCG on ARM)
	// Housekeeping (golden eval license + rebuilds):
	BakeISO       string   `yaml:"bake_iso"`        // Windows ISO for rebuilds (enables auto-rebuild)
	BakeISOSHA256 string   `yaml:"bake_iso_sha256"` // optional expected SHA256 of bake_iso
	RunnerVersion string   `yaml:"runner_version"`  // runner version to bake
	RunnerSHA256  string   `yaml:"runner_sha256"`   // required with a non-default runner_version
	Licensed      bool     `yaml:"licensed"`        // real key/KMS -> skip eval housekeeping
	Tools         []string `yaml:"tools"`           // golden selectors: dotnet[:major] | node[:major] | go | buildtools[:line]
}

// Host configures the host backend, which runs the runner directly on this
// machine as the user multirunner runs as. Jobs get that user's full access,
// so a host pool must be bound to an allowlisted workflow tuple unless
// AllowUnrestricted says otherwise.
type Host struct {
	WorkspaceDir      string `yaml:"workspace_dir"`      // optional dedicated parent of work_folder
	RunnerDir         string `yaml:"runner_dir"`         // extracted runner (default %LOCALAPPDATA%\multirunner\host\<pool>\runner)
	StateDir          string `yaml:"state_dir"`          // records + per-job logs (default %LOCALAPPDATA%\multirunner\host\<pool>\state)
	RunnerVersion     string `yaml:"runner_version"`     // "" = image manifest version
	RunnerSHA256      string `yaml:"runner_sha256"`      // required with a non-default runner_version
	KeepWorkspace     bool   `yaml:"keep_workspace"`     // keep the job work folder (debugging only)
	AllowUnrestricted bool   `yaml:"allow_unrestricted"` // run any job routed to this pool, not just allowlisted workflows
	AllowLocalSystem  bool   `yaml:"allow_local_system"` // permit jobs to run as NT AUTHORITY\SYSTEM
}

// knownBackends are the accepted pool backend names; "" means docker.
var knownBackends = map[string]bool{"": true, "docker": true, "containerd": true, "qemu": true, "host": true}

// Containerd configures the containerd/runhcs Windows-container backend. The
// runner is launched via nerdctl; isolation auto-detects (process on Server,
// hyperv on client) when left empty.
type Containerd struct {
	Address   string `yaml:"address"`   // containerd pipe (default \\.\pipe\containerd-containerd)
	Nerdctl   string `yaml:"nerdctl"`   // path to nerdctl.exe ("" => from PATH)
	Namespace string `yaml:"namespace"` // containerd namespace (default "multirunner")
	Isolation string `yaml:"isolation"` // process | hyperv | auto (default)
}

// Docker configures a pool's backend daemon.
type Docker struct {
	Host           string    `yaml:"host"`
	TLS            DockerTLS `yaml:"tls"`
	EnableDinD     bool      `yaml:"enable_dind"`
	ShareWorkspace bool      `yaml:"share_workspace"`
	Isolation      string    `yaml:"isolation"`    // process | hyperv | auto (default, windows)
	WindowsDinD    string    `yaml:"windows_dind"` // off | host-pipe | hyperv
}

// DockerTLS configures mutual-TLS client authentication for a Docker endpoint.
type DockerTLS struct {
	CAFile   string `yaml:"ca"`
	CertFile string `yaml:"cert"`
	KeyFile  string `yaml:"key"`
}

func (t DockerTLS) configured() bool {
	return t.CAFile != "" || t.CertFile != "" || t.KeyFile != ""
}

// ToolCache configures hostedtoolcache sharing.
type ToolCache struct {
	Mode     string `yaml:"mode"` // shared-volume | off
	Volume   string `yaml:"volume"`
	ReadOnly bool   `yaml:"readonly"`
}

// Log configures logging output.
type Log struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

// Load reads and validates a YAML config file, applying defaults.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	// Load .env (config dir, then CWD) so ${VAR} refs resolve without an explicit
	// export. Real environment variables always take precedence.
	dotEnvKeys := loadDotEnv(filepath.Dir(path))
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	c.secretEnvNames = append(c.secretEnvNames, dotEnvKeys...)
	c.resolveSecrets()
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// resolveSecrets expands ${VAR} / $VAR references in sensitive fields so secrets
// can be supplied via environment variables instead of being written to disk.
func (c *Config) resolveSecrets() {
	fields := []*string{
		&c.Auth.PAT, &c.Auth.PrivateKeyPath, &c.Auth.TokenPath,
		&c.Webhook.Secret, &c.Cache.AccessToken,
	}
	for index := range c.History.Notifications.Webhooks {
		fields = append(fields, &c.History.Notifications.Webhooks[index].Secret)
	}
	for _, field := range fields {
		if name := envRefName(*field); name != "" {
			c.secretEnvNames = append(c.secretEnvNames, name)
		}
		*field = expandEnvRef(*field)
	}
}

// SecretValues returns configured secret material that must be masked from
// logs, diagnostics, and transient operator output.
func (c *Config) SecretValues() []string {
	values := []string{c.Auth.PAT, c.Webhook.Secret, c.Cache.AccessToken}
	for _, webhook := range c.History.Notifications.Webhooks {
		values = append(values, webhook.Secret)
	}
	secrets := values[:0]
	for _, value := range values {
		if value != "" {
			secrets = append(secrets, value)
		}
	}
	return secrets
}

// RunnerEnvSecrets lists what must never reach a runner that inherits
// multirunner's own environment (the host backend): every variable loaded from
// .env or referenced as ${VAR} by the config, and the resolved secret values,
// whatever variable they arrive in.
func (c *Config) RunnerEnvSecrets() (names, values []string) {
	return append(names, c.secretEnvNames...), c.SecretValues()
}

// envRefName returns NAME for a "${NAME}" or "$NAME" value, else "".
func envRefName(v string) string {
	if !strings.HasPrefix(v, "$") {
		return ""
	}
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(v, "$"), "{"), "}")
}

// expandEnvRef resolves a value of the form "${NAME}" or "$NAME" to the named
// environment variable. Values without a leading '$' are returned unchanged so
// literal secrets still work.
func expandEnvRef(v string) string {
	if !strings.HasPrefix(v, "$") {
		return v
	}
	name := strings.TrimPrefix(v, "$")
	name = strings.TrimPrefix(name, "{")
	name = strings.TrimSuffix(name, "}")
	if resolved, ok := os.LookupEnv(name); ok {
		return resolved
	}
	return ""
}

func (c *Config) applyDefaults() {
	c.GitHub.Owner = strings.TrimSpace(c.GitHub.Owner)
	for i := range c.GitHub.Repos {
		c.GitHub.Repos[i] = strings.TrimSpace(c.GitHub.Repos[i])
	}
	if c.GitHub.URL == "" {
		c.GitHub.URL = "https://github.com"
	}
	// Scale sets let GitHub decide capacity over an outbound long-poll, so they
	// need no public webhook, no actions:read, and no repository filter to guard
	// - the whole ingress boundary that webhook autoscaling requires disappears.
	// They cannot serve scope=repos, which fans out across repositories a single
	// scale set cannot cover, so that scope keeps the fixed-pool default.
	if c.Provisioning == "" {
		if c.GitHub.Scope == ScopeRepos {
			c.Provisioning = ProvisioningPool
		} else {
			c.Provisioning = ProvisioningScaleset
		}
	}
	// A scale set name only has to be unique per pool, and pool names already are,
	// so an unset scale_set derives from the pool rather than failing the config.
	if c.Provisioning.IsScaleset() {
		for i := range c.Pools {
			if c.Pools[i].ScaleSet == "" {
				c.Pools[i].ScaleSet = c.Pools[i].Name
			}
		}
	}
	if c.Provisioning.IsAutoscale() {
		if c.Webhook.Path == "" {
			c.Webhook.Path = "/webhook"
		}
		if c.Webhook.PollIntervalSec == 0 {
			c.Webhook.PollIntervalSec = 300
		}
	}
	if c.Log.Level == "" {
		c.Log.Level = "info"
	}
	if c.Log.Format == "" {
		c.Log.Format = "text"
	}
	if c.History.SyncIntervalSec == 0 {
		c.History.SyncIntervalSec = 300
	}
	if c.History.Backfill == "" {
		c.History.Backfill = "all_available"
	}
	if c.History.RetentionDays == 0 {
		c.History.RetentionDays = -1
	}
	if c.Cache.Enabled {
		if c.Cache.Mode == "" {
			c.Cache.Mode = "local-server"
		}
		if c.Cache.Storage == "" {
			c.Cache.Storage = "filesystem"
		}
		if c.Cache.Listen == "" {
			c.Cache.Listen = "0.0.0.0:3000"
		}
		if c.Cache.Upstream == "" {
			c.Cache.Upstream = "https://results-receiver.actions.githubusercontent.com"
		}
		if c.Cache.MaxAgeDays == 0 {
			c.Cache.MaxAgeDays = 7
		}
		if c.Cache.GCIntervalSec == 0 {
			c.Cache.GCIntervalSec = 3600
		}
	}
	if c.GitCache.Enabled() && c.GitCache.MaxAgeDays == 0 {
		c.GitCache.MaxAgeDays = 30
	}
	for i := range c.Pools {
		p := &c.Pools[i]
		if p.Size == 0 {
			p.Size = 1
		}
		if p.WorkFolder == "" {
			p.WorkFolder = "_work"
		}
		if p.NamePrefix == "" {
			p.NamePrefix = "multirunner"
		}
		if p.RunnerGroupID == 0 {
			p.RunnerGroupID = 1
		}
		if p.ImageTier == "" {
			p.ImageTier = "minimal"
		}
		if p.MaxConsecutiveFailures == 0 {
			p.MaxConsecutiveFailures = 5
		}
		for j, server := range p.Container.DNS {
			if ip := net.ParseIP(server); ip != nil {
				p.Container.DNS[j] = ip.String()
			}
		}
		// Windows isolation is intentionally left empty here. The backend
		// resolves "" / "auto" via autoIsolation() (process on Server, hyperv
		// on client), matching the containerd backend. Defaulting to "process"
		// here broke client editions, where process isolation needs an exact
		// host/image build match.
	}
}

// Warnings returns non-fatal configuration smells worth surfacing at startup.
// Unlike Validate (which rejects broken configs), these are settings that are
// silently ineffective — e.g. an image flavor on a QEMU pool, which boots a
// baked golden image and ignores image/image_tier entirely.
func (c *Config) Warnings() []string {
	var w []string
	if c.GitHub.Scope == ScopeRepos && c.GitHub.Repo != "" {
		w = append(w, "github.repo is ignored when scope=repos; use github.repos instead")
	}
	for i := range c.Pools {
		p := &c.Pools[i]
		if strings.HasPrefix(p.WorkflowRef, "refs/") {
			w = append(w, fmt.Sprintf(
				"pool %q: workflow_ref %q will never match; it is compared with the run's head_branch (e.g. %q)",
				p.Name, p.WorkflowRef, strings.TrimPrefix(strings.TrimPrefix(p.WorkflowRef, "refs/heads/"), "refs/")))
		}
		if p.Backend == "qemu" && (p.Image != "" || (p.ImageTier != "" && p.ImageTier != "minimal")) {
			w = append(w, fmt.Sprintf(
				"pool %q: backend=qemu ignores image/image_tier (it boots the baked golden image); "+
					"bake toolchains into the golden instead (multirunner bake --tools ...)", p.Name))
		}
	}
	return w
}

// Validate checks required fields and cross-field consistency.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.Webhook.Listen) != "" &&
		strings.TrimSpace(c.Webhook.Secret) == "" {
		return errors.New("webhook.secret is required when webhook.listen is configured")
	}
	if c.History.Enabled {
		if strings.TrimSpace(c.History.DatabasePath) == "" {
			return fmt.Errorf("history.database is required when history is enabled")
		}
		if err := validateLoopbackListen(c.History.Listen); err != nil {
			return fmt.Errorf("history.listen: %w", err)
		}
		if c.History.SyncIntervalSec < MinHistorySyncIntervalSec {
			return fmt.Errorf("history.sync_interval_sec must be >= %d", MinHistorySyncIntervalSec)
		}
		if c.History.Backfill != "all_available" && c.History.Backfill != "none" {
			return fmt.Errorf("history.backfill must be all_available|none, got %q", c.History.Backfill)
		}
		if c.History.RetentionDays != -1 && c.History.RetentionDays < 1 {
			return fmt.Errorf("history.retention_days must be -1 or a positive number")
		}
		seenPrefixes := make(map[string]struct{}, len(c.History.LegacyPrefixes))
		for i, prefix := range c.History.LegacyPrefixes {
			if prefix == "" || strings.TrimSpace(prefix) != prefix {
				return fmt.Errorf("history.legacy_runner_prefixes[%d] must be non-empty and have no surrounding whitespace", i)
			}
			key := strings.ToLower(prefix)
			if _, exists := seenPrefixes[key]; exists {
				return fmt.Errorf("history.legacy_runner_prefixes contains duplicate prefix %q", prefix)
			}
			seenPrefixes[key] = struct{}{}
		}
		if c.History.Notifications.AiTextURL != "" {
			endpoint, err := url.Parse(c.History.Notifications.AiTextURL)
			if err != nil || endpoint.Host == "" || endpoint.User != nil ||
				(endpoint.Scheme != "http" && endpoint.Scheme != "https") {
				return errors.New("history.notifications.aitext_url must be an absolute HTTP(S) URL without user info")
			}
			host := endpoint.Hostname()
			ip := net.ParseIP(host)
			if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
				return errors.New("history.notifications.aitext_url must use a fixed loopback host")
			}
		}
		seenEndpoints := make(map[string]struct{}, len(c.History.Notifications.Webhooks))
		for index, webhook := range c.History.Notifications.Webhooks {
			name := strings.TrimSpace(webhook.Name)
			if name == "" || name != webhook.Name {
				return fmt.Errorf("history.notifications.webhooks[%d].name must be non-empty and trimmed", index)
			}
			key := strings.ToLower(name)
			if _, exists := seenEndpoints[key]; exists {
				return fmt.Errorf("history.notifications.webhooks contains duplicate name %q", name)
			}
			seenEndpoints[key] = struct{}{}
			endpoint, err := url.Parse(webhook.URL)
			if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" ||
				endpoint.User != nil {
				return fmt.Errorf("history.notifications.webhooks[%d].url must be an absolute HTTPS URL without user info", index)
			}
			if strings.TrimSpace(webhook.Secret) == "" {
				return fmt.Errorf("history.notifications.webhooks[%d].secret is required", index)
			}
		}
	}
	if c.Updates.MetadataURL != "" {
		endpoint, err := url.Parse(c.Updates.MetadataURL)
		if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" ||
			endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
			return errors.New("updates.metadata_url must be an HTTPS directory without credentials, query, or fragment")
		}
	}
	if c.Updates.TrustedRootPath != "" {
		if c.Updates.MetadataURL == "" {
			return errors.New("updates.metadata_url is required when updates.trusted_root is configured")
		}
		if len(c.Updates.AllowedTargetKeys) == 0 ||
			strings.TrimSpace(c.Updates.Repository) == "" ||
			strings.TrimSpace(c.Updates.Workflow) == "" ||
			strings.TrimSpace(c.Updates.BuilderID) == "" {
			return errors.New("updates signing identity and provenance policy are required with a trusted root")
		}
	}
	seenUpdateKeys := map[string]string{}
	for field, values := range map[string][]string{
		"allowed_target_key_ids": c.Updates.AllowedTargetKeys,
		"revoked_key_ids":        c.Updates.RevokedKeys,
	} {
		for index, keyID := range values {
			if !updateKeyIDPattern.MatchString(keyID) {
				return fmt.Errorf("updates.%s[%d] must be a SHA-256 key ID", field, index)
			}
			normalized := strings.ToLower(keyID)
			if prior, exists := seenUpdateKeys[normalized]; exists {
				return fmt.Errorf("updates key %q appears in both %s and %s", keyID, prior, field)
			}
			seenUpdateKeys[normalized] = field
		}
	}

	switch c.GitHub.Scope {
	case ScopeRepo:
		if c.GitHub.Owner == "" || c.GitHub.Repo == "" {
			return fmt.Errorf("github.owner and github.repo are required for scope=repo")
		}
	case ScopeRepos:
		if len(c.GitHub.Repos) == 0 {
			return fmt.Errorf("github.repos must list at least one repo for scope=repos")
		}
		// owner is optional when every entry uses explicit "owner/repo" format.
		seenRepos := make(map[string]struct{}, len(c.GitHub.Repos))
		var appOwner string
		for _, entry := range c.GitHub.Repos {
			parts := strings.Split(entry, "/")
			if len(parts) > 2 || entry == "" {
				return fmt.Errorf("invalid github.repos entry %q: expected repo or owner/repo", entry)
			}
			for _, part := range parts {
				if part == "" || strings.TrimSpace(part) != part || strings.ContainsAny(part, " \t\r\n") {
					return fmt.Errorf("invalid github.repos entry %q: owner and repo must be non-empty and contain no whitespace", entry)
				}
			}
			ref := ParseRepoRef(entry, c.GitHub.Owner)
			if ref.Owner == "" || ref.Repo == "" {
				return fmt.Errorf("github.owner is required (or use owner/repo format) for repos entry %q", entry)
			}
			key := strings.ToLower(ref.Owner + "/" + ref.Repo)
			if _, ok := seenRepos[key]; ok {
				return fmt.Errorf("duplicate github.repos entry %q", entry)
			}
			seenRepos[key] = struct{}{}
			if c.Auth.IsApp() {
				if appOwner == "" {
					appOwner = ref.Owner
				} else if !strings.EqualFold(appOwner, ref.Owner) {
					return fmt.Errorf("scope=repos with GitHub App auth requires every repo to belong to one installation account; %q and %q differ", appOwner, ref.Owner)
				}
			}
		}
	case ScopeOrg, ScopeEnterprise:
		if c.GitHub.Owner == "" {
			return fmt.Errorf("github.owner is required for scope=%s", c.GitHub.Scope)
		}
	default:
		return fmt.Errorf("github.scope must be one of repo|repos|org|enterprise, got %q", c.GitHub.Scope)
	}

	if c.Auth.PAT == "" && !c.Auth.IsDeviceApp() {
		if c.Auth.AppID == 0 || c.Auth.InstallationID == 0 || c.Auth.PrivateKeyPath == "" {
			return fmt.Errorf("auth requires one of: pat, (app_id + installation_id + private_key_path), or token_path (device-flow user token)")
		}
	}

	// GitHub grants no enterprise self-hosted-runner permission to Apps, so an
	// installation token is rejected by every /enterprises/*/actions/runners
	// endpoint. Without this the config validates and then 403s on each call at
	// run time, which reads as a credential mistake rather than an impossibility.
	// A scale set belongs to exactly one target, so it cannot fan out across the
	// repository list. Without this the config loads and the failure surfaces only
	// when the first pool opens its session.
	if c.Provisioning.IsScaleset() && c.GitHub.Scope == ScopeRepos {
		return fmt.Errorf("provisioning: scaleset cannot serve scope=repos; use scope=repo, org or enterprise, or provisioning: pool")
	}

	// GitHub's enterprise runner endpoints reject GitHub App user access tokens,
	// installation access tokens, and fine-grained PATs alike, so both App auth
	// shapes are impossible here. Without this the config validates and then 403s
	// on each call at run time, which reads as a credential mistake.
	if c.GitHub.Scope == ScopeEnterprise && (c.Auth.IsApp() || c.Auth.IsDeviceApp()) {
		return fmt.Errorf("scope=enterprise cannot use GitHub App authentication; " +
			"GitHub does not accept App installation or device-flow user tokens for enterprise runner endpoints. " +
			"Use auth.pat with a classic PAT carrying the manage_runners:enterprise scope")
	}
	if c.GitHub.Scope == ScopeRepos && c.Auth.IsDeviceApp() {
		return fmt.Errorf("device authentication supports a single repo or org target; scope=repos requires a PAT or installation App credentials")
	}

	if c.Provisioning != ProvisioningPool && !c.Provisioning.IsAutoscale() && !c.Provisioning.IsScaleset() {
		return fmt.Errorf("provisioning must be pool|autoscale|webhook|scaleset, got %q", c.Provisioning)
	}

	if len(c.Pools) == 0 {
		// connect writes only the github + auth sections, so this is the state a
		// fresh connect leaves behind. Showing a working pool beats naming the
		// missing key.
		return fmt.Errorf("at least one pool is required; `connect` writes credentials only. Add one, for example:\n\n%s", ExamplePoolYAML)
	}
	seen := map[string]bool{}
	for i := range c.Pools {
		p := &c.Pools[i]
		if p.Name == "" {
			return fmt.Errorf("pools[%d].name is required", i)
		}
		if seen[p.Name] {
			return fmt.Errorf("duplicate pool name %q", p.Name)
		}
		seen[p.Name] = true
		if p.OS != "linux" && p.OS != "windows" {
			return fmt.Errorf("pools[%q].os must be linux|windows, got %q", p.Name, p.OS)
		}
		if !knownBackends[p.Backend] {
			return fmt.Errorf("pools[%q].backend must be docker|containerd|qemu|host, got %q", p.Name, p.Backend)
		}
		if p.Backend == "host" {
			if err := c.validateHostPool(p); err != nil {
				return err
			}
		} else if p.Host != (Host{}) {
			return fmt.Errorf("pools[%q].host settings require backend: host", p.Name)
		}
		if p.Backend == "host" {
			// No daemon, image or container: validated above.
		} else if p.Backend == "qemu" {
			if p.QEMU.Golden == "" {
				return fmt.Errorf("pools[%q].qemu.golden is required for backend: qemu", p.Name)
			}
			// Without this a typo'd selector is only caught when an auto-rebuild
			// runs, and never at all when bake_iso is unset.
			if err := winvm.ValidateToolSelectors(p.QEMU.Tools); err != nil {
				return fmt.Errorf("pools[%q].qemu.tools: %w", p.Name, err)
			}
		} else if p.Docker.Host == "" {
			return fmt.Errorf("pools[%q].docker.host is required", p.Name)
		}
		if p.Docker.TLS.configured() {
			if p.Backend != "" && p.Backend != "docker" {
				return fmt.Errorf("pools[%q].docker.tls requires the Docker backend", p.Name)
			}
			if p.Docker.TLS.CAFile == "" || p.Docker.TLS.CertFile == "" || p.Docker.TLS.KeyFile == "" {
				return fmt.Errorf("pools[%q].docker.tls requires ca, cert, and key", p.Name)
			}
			if !strings.HasPrefix(strings.ToLower(p.Docker.Host), "tcp://") {
				return fmt.Errorf("pools[%q].docker.tls requires a tcp:// docker.host", p.Name)
			}
		}
		if p.Docker.ShareWorkspace {
			if !p.Docker.EnableDinD {
				return fmt.Errorf("pools[%q].docker.share_workspace requires enable_dind", p.Name)
			}
			if p.OS != "linux" || (p.Backend != "" && p.Backend != "docker") {
				return fmt.Errorf("pools[%q].docker.share_workspace requires the Linux Docker backend", p.Name)
			}
			if p.WorkFolder == "." || p.WorkFolder == ".." ||
				strings.TrimSpace(p.WorkFolder) != p.WorkFolder ||
				strings.ContainsAny(p.WorkFolder, `/\`) {
				return fmt.Errorf("pools[%q].work_folder must be one relative directory name when docker.share_workspace is enabled", p.Name)
			}
			if p.Size != 1 {
				return fmt.Errorf("pools[%q].docker.share_workspace requires size: 1", p.Name)
			}
		}
		if p.Size < 1 {
			return fmt.Errorf("pools[%q].size must be >= 1", p.Name)
		}
		if p.Repository != "" {
			parts := strings.Split(p.Repository, "/")
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" ||
				strings.TrimSpace(p.Repository) != p.Repository ||
				strings.ContainsAny(p.Repository, " \t\r\n") {
				return fmt.Errorf("pools[%q].repository must be owner/repo without whitespace", p.Name)
			}
			if !c.Provisioning.IsAutoscale() {
				return fmt.Errorf("pools[%q].repository requires provisioning: autoscale", p.Name)
			}
			targets := c.GitHub.RepoTargets()
			if len(targets) > 0 {
				managed := false
				for _, ref := range targets {
					if strings.EqualFold(p.Repository, ref.Owner+"/"+ref.Repo) {
						managed = true
						break
					}
				}
				if !managed {
					return fmt.Errorf("pools[%q].repository %q is not managed by github scope", p.Name, p.Repository)
				}
			} else if c.GitHub.Scope == ScopeOrg && !strings.EqualFold(parts[0], c.GitHub.Owner) {
				return fmt.Errorf("pools[%q].repository %q is outside github organization %q", p.Name, p.Repository, c.GitHub.Owner)
			}
		}
		if len(p.Workflows) != 0 || p.WorkflowEvent != "" || p.WorkflowActor != "" || p.WorkflowRef != "" {
			if p.Repository == "" {
				return fmt.Errorf("pools[%q].workflows requires repository", p.Name)
			}
			if len(p.Workflows) == 0 || p.WorkflowEvent == "" || p.WorkflowActor == "" || p.WorkflowRef == "" {
				return fmt.Errorf("pools[%q] workflow authorization requires workflows, workflow_event, workflow_actor, and workflow_ref", p.Name)
			}
			seenWorkflows := make(map[string]struct{}, len(p.Workflows))
			for _, workflow := range p.Workflows {
				if !strings.HasPrefix(workflow, ".github/workflows/") ||
					(!strings.HasSuffix(workflow, ".yml") && !strings.HasSuffix(workflow, ".yaml")) ||
					strings.Contains(workflow, "..") || strings.ContainsAny(workflow, " \t\r\n@") {
					return fmt.Errorf("pools[%q].workflows contains invalid workflow path %q", p.Name, workflow)
				}
				if _, duplicate := seenWorkflows[workflow]; duplicate {
					return fmt.Errorf("pools[%q].workflows repeats %q", p.Name, workflow)
				}
				seenWorkflows[workflow] = struct{}{}
			}
			if strings.ContainsAny(p.WorkflowEvent, " \t\r\n") {
				return fmt.Errorf("pools[%q].workflow_event must not contain whitespace", p.Name)
			}
			if strings.ContainsAny(p.WorkflowActor, " \t\r\n/") {
				return fmt.Errorf("pools[%q].workflow_actor must be one GitHub login", p.Name)
			}
			if strings.ContainsAny(p.WorkflowRef, " \t\r\n") {
				return fmt.Errorf("pools[%q].workflow_ref must not contain whitespace", p.Name)
			}
		}
		if err := validateContainerConfig(p); err != nil {
			return err
		}
		if c.Provisioning.IsScaleset() && p.ScaleSet == "" {
			// Without this the pool would start, hold a session against nothing,
			// and never receive an assignment. Fail at startup instead.
			return fmt.Errorf("pools[%q].scale_set is required for provisioning: scaleset", p.Name)
		}
		if err := p.validateImageTier(); err != nil {
			return err
		}
	}

	// Host pools run one job at a time per install. Equal, aliased or nested
	// runner/state paths can let one pool run over or delete another pool's
	// state. Compare the directories each pool really uses (defaults resolved
	// from the pool name) the way NTFS does, case-insensitively.
	type hostDirUse struct {
		key  string
		path string
		pool string
	}
	var hostDirs []hostDirUse
	for _, p := range c.Pools {
		if p.Backend != "host" {
			continue
		}
		defaultRunner, defaultState := hostrunner.DefaultDirs(p.Name)
		runnerDir, stateDir := p.Host.RunnerDir, p.Host.StateDir
		if runnerDir == "" {
			runnerDir = defaultRunner
		}
		if stateDir == "" {
			stateDir = defaultState
		}
		for _, dir := range []string{runnerDir, stateDir, p.Host.WorkspaceDir} {
			if dir == "" {
				continue
			}
			normalized := strings.ReplaceAll(dir, "/", `\`)
			if strings.HasPrefix(normalized, `\\?\`) || strings.HasPrefix(normalized, `\\.\`) {
				return fmt.Errorf("pools[%q].host directories must not use Windows device-namespace paths, got %q", p.Name, dir)
			}
			key := windowsPathKey(dir)
			for _, previous := range hostDirs {
				if windowsPathsOverlap(previous.key, key) {
					return fmt.Errorf("pools[%q] and pools[%q] share host directory space %q and %q; "+
						"give each host pool non-overlapping runner_dir/state_dir/workspace_dir paths",
						previous.pool, p.Name, previous.path, dir)
				}
			}
			hostDirs = append(hostDirs, hostDirUse{key: key, path: dir, pool: p.Name})
		}
	}

	sharedWorkspaces := make(map[string]string)
	for _, p := range c.Pools {
		if !p.Docker.ShareWorkspace {
			continue
		}
		key := strings.ToLower(p.Docker.Host) + "\x00" + strings.ToLower(p.WorkFolder)
		if previous, duplicate := sharedWorkspaces[key]; duplicate {
			return fmt.Errorf("pools[%q] and pools[%q] share docker.host %q and work_folder %q with docker.share_workspace enabled",
				previous, p.Name, p.Docker.Host, p.WorkFolder)
		}
		sharedWorkspaces[key] = p.Name
	}

	if c.Provisioning.IsScaleset() {
		seen := make(map[string]string, len(c.Pools))
		for _, p := range c.Pools {
			if prev, dup := seen[p.ScaleSet]; dup {
				return fmt.Errorf("pools[%q] and pools[%q] share scale_set %q; each pool needs its own", prev, p.Name, p.ScaleSet)
			}
			seen[p.ScaleSet] = p.Name
		}
	}
	return nil
}

func validateLoopbackListen(listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("must be a loopback host:port: %w", err)
	}
	if !strings.EqualFold(host, "localhost") {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return fmt.Errorf("must use a loopback address")
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("port must be between 1 and 65535")
	}
	return nil
}

// validateHostPool keeps the host backend to what it can do safely: one job at a
// time on a Windows host, with nothing container-shaped configured, and only
// for allowlisted workflows unless the operator explicitly opts out.
func (c *Config) validateHostPool(p *Pool) error {
	switch {
	case p.OS != "windows":
		return fmt.Errorf("pools[%q]: backend: host supports os: windows only", p.Name)
	case p.Size != 1:
		return fmt.Errorf("pools[%q]: backend: host requires size: 1 (jobs share one runner install)", p.Name)
	case p.Image != "" || (p.ImageTier != "" && p.ImageTier != "minimal"):
		return fmt.Errorf("pools[%q]: backend: host has no image; remove image/image_tier", p.Name)
	case p.Docker != (Docker{}):
		return fmt.Errorf("pools[%q]: backend: host does not use docker settings", p.Name)
	case p.Container.configured():
		return fmt.Errorf("pools[%q]: backend: host does not support container settings", p.Name)
	case p.ToolCache.Mode != "" && p.ToolCache.Mode != "off":
		return fmt.Errorf("pools[%q]: backend: host uses the host's tool cache; remove tool_cache", p.Name)
	case !hostrunner.ValidWorkFolder(p.WorkFolder):
		return fmt.Errorf("pools[%q].work_folder must be one safe relative directory name that does not collide with the host runner install", p.Name)
	case p.Host.RunnerVersion != "" && p.Host.RunnerSHA256 == "":
		return fmt.Errorf("pools[%q].host.runner_sha256 is required with host.runner_version", p.Name)
	case len(p.Workflows) == 0 && !p.Host.AllowUnrestricted:
		return fmt.Errorf("pools[%q]: backend: host runs jobs with this user's full access; "+
			"bind it to repository + workflows (provisioning: autoscale) or set host.allow_unrestricted: true", p.Name)
	}
	for _, dir := range []string{p.Host.RunnerDir, p.Host.StateDir, p.Host.WorkspaceDir} {
		if dir != "" && !windowsAbsPath(dir) {
			return fmt.Errorf("pools[%q].host directories must be absolute paths, got %q", p.Name, dir)
		}
	}
	return nil
}

// windowsAbsPath reports whether p is an absolute Windows path (drive or UNC).
// Host pools are Windows-only, but config is also validated on other OSes,
// where filepath.IsAbs would reject C:\ paths.
func windowsAbsPath(p string) bool {
	if len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
		((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) {
		return true
	}
	if !strings.HasPrefix(p, `\\`) {
		return false
	}
	return len(strings.FieldsFunc(p, func(r rune) bool { return r == '\\' || r == '/' })) >= 2
}

// windowsPathKey normalizes a rooted Windows path on any OS, including dot
// segments that filepath.Clean would not recognize on Unix.
func windowsPathKey(p string) string {
	p = strings.ReplaceAll(p, "/", `\`)
	var prefix string
	var parts []string
	switch {
	case len(p) >= 2 && p[1] == ':':
		prefix = strings.ToLower(p[:2])
		parts = strings.Split(strings.TrimLeft(p[2:], `\`), `\`)
	case strings.HasPrefix(p, `\\`):
		all := strings.FieldsFunc(p, func(r rune) bool { return r == '\\' })
		if len(all) >= 2 {
			prefix = `\\` + strings.ToLower(all[0]) + `\` + strings.ToLower(all[1])
			parts = all[2:]
		}
	default:
		parts = strings.Split(p, `\`)
	}
	clean := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(clean) != 0 {
				clean = clean[:len(clean)-1]
			}
		default:
			part = strings.ToLower(strings.TrimRight(part, " ."))
			if part != "" {
				clean = append(clean, part)
			}
		}
	}
	if len(clean) == 0 {
		return prefix
	}
	if prefix == "" {
		return strings.Join(clean, `\`)
	}
	return prefix + `\` + strings.Join(clean, `\`)
}

func windowsPathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+`\`) || strings.HasPrefix(b, a+`\`)
}

func validateContainerConfig(p *Pool) error {
	cfg := p.Container
	switch {
	case cfg.CPUs < 0:
		return fmt.Errorf("pools[%q].container.cpus must be >= 0", p.Name)
	case int64(cfg.CPUs) > maxCPUCount:
		return fmt.Errorf("pools[%q].container.cpus overflows the backend CPU representation", p.Name)
	case cfg.MemoryMB < 0:
		return fmt.Errorf("pools[%q].container.memory_mb must be >= 0", p.Name)
	case int64(cfg.MemoryMB) > maxMemoryMiB:
		return fmt.Errorf("pools[%q].container.memory_mb overflows bytes", p.Name)
	case cfg.MemorySwapMB < 0:
		return fmt.Errorf("pools[%q].container.memory_swap_mb must be >= 0", p.Name)
	case int64(cfg.MemorySwapMB) > maxMemoryMiB:
		return fmt.Errorf("pools[%q].container.memory_swap_mb overflows bytes", p.Name)
	case cfg.MemorySwapMB != 0 && cfg.MemoryMB == 0:
		return fmt.Errorf("pools[%q].container.memory_swap_mb requires memory_mb", p.Name)
	case cfg.MemorySwapMB != 0 && cfg.MemorySwapMB < cfg.MemoryMB:
		return fmt.Errorf("pools[%q].container.memory_swap_mb must be >= memory_mb", p.Name)
	case p.Backend == "qemu" && cfg.configured():
		return fmt.Errorf("pools[%q].container settings are unsupported for backend=qemu; use qemu.cpus and qemu.mem_mb", p.Name)
	case p.OS == "windows" && cfg.MemorySwapMB != 0:
		return fmt.Errorf("pools[%q].container.memory_swap_mb is unsupported for Windows containers", p.Name)
	case p.Backend == "containerd" && len(cfg.DNS) != 0:
		return fmt.Errorf("pools[%q].container.dns is unsupported by nerdctl on Windows", p.Name)
	}
	for _, server := range cfg.DNS {
		if net.ParseIP(server) == nil {
			return fmt.Errorf("pools[%q].container.dns entry %q must be an IP address", p.Name, server)
		}
	}
	return nil
}
