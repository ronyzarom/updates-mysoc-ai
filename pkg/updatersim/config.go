package updatersim

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	defaultServerURL        = "https://updates.mysoc.ai"
	defaultTimeout          = 30 * time.Second
	defaultHeartbeat        = 60 * time.Second
	defaultJitter           = 5 * time.Second
	defaultDrainTimeout     = 30 * time.Second
	defaultMaxResponseBytes = int64(1 << 20)
	defaultCommandTimeout   = 60 * time.Second
	// defaultFirstInstallTimeout bounds the first_install phase (fresh host,
	// from version 0.0.0). Unlike a routine apply it provisions the whole host
	// (apt deps, DB baseline, TLS, nginx, health gate), so it needs a far
	// larger budget than CommandTimeout.
	defaultFirstInstallTimeout = 30 * time.Minute

	// Survivability deadlines (1.18.0). Each phase of a cycle is bounded so a
	// stall is killed rather than waited on forever.
	//
	// defaultSelfUpdateTimeout bounds the whole self-update phase (check,
	// verify, download, preflight, activate). It runs first and in isolation,
	// so a wedged product can never starve it.
	defaultSelfUpdateTimeout = 10 * time.Minute
	// defaultProductTimeout bounds one product's work within a cycle. It must
	// accommodate a fresh-host first_install, so it defaults above
	// first_install_timeout.
	defaultProductTimeout = 40 * time.Minute
	// defaultCycleTimeout bounds a whole RunCycle; a stuck cycle self-cancels
	// at this deadline and the loop proceeds. It must exceed the per-product
	// and first_install budgets.
	defaultCycleTimeout = 60 * time.Minute
	// A download has no end-to-end deadline by default: artifacts have no size
	// cap, so any fixed duration would cut a large one. It is bounded instead by
	// the stall timeout and the minimum speed, and the time it spends moving
	// bytes fast enough is not charged to the cycle, product, or self-update
	// budget (see budget.go).
	//
	// defaultDownloadStallTimeout aborts a download that makes no progress for
	// this long, which is the failure a slow link actually exhibits.
	defaultDownloadStallTimeout = 2 * time.Minute
	// defaultDownloadMinBytesPerSecond (1 Mbit/s) aborts a download whose
	// average over the last stall window falls below it: a link that slow is
	// better retried next cycle than held open for hours.
	defaultDownloadMinBytesPerSecond = int64(125_000)
	// downloadDiskReserve is left free when no fixed size cap is set and the
	// download is bounded by the destination's free disk instead.
	downloadDiskReserve = int64(256 << 20)
	// defaultMaxUnavailableSeconds is the restart-window budget an apply may
	// not exceed (invariant 7). Exceeding it never aborts an in-flight apply;
	// it flags the report so alpha catches it.
	defaultMaxUnavailableSeconds = 120
	// defaultRelayDrainTimeout bounds the relay's graceful child-facing drain
	// on shutdown (self-update activation or SIGTERM): in-flight downloads
	// finish while new requests get 503 + Retry-After, then the listener is
	// forced closed so the relay's own self-update exit never deadlocks.
	defaultRelayDrainTimeout = 2 * time.Minute
)

// Executor kinds selectable via simulation.executor.
const (
	// ExecutorNoop simulates lifecycle latency without changing the machine.
	ExecutorNoop = "noop"
	// ExecutorFilesystem performs a real versioned install with an atomic
	// current-symlink swap and rollback.
	ExecutorFilesystem = "filesystem"
)

var productNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Canonical product tiers (mysoc > {siemcore > swf, widecore}). A customer owns
// one license that spans the whole tree; every node presents its credential and
// self-reports its tier plus its parent node's instance id.
const (
	TierMySoc    = "mysoc"
	TierSiemCore = "siemcore"
	TierWideCore = "widecore"
	TierSWF      = "swf"
)

// tierRequiresParent maps each canonical tier to whether it must declare a
// parent (the root, mysoc, must not).
var tierRequiresParent = map[string]bool{
	TierMySoc:    false,
	TierSiemCore: true,
	TierWideCore: true,
	TierSWF:      true,
}

func validTier(t string) bool {
	_, ok := tierRequiresParent[t]
	return ok
}

// Mode controls how far the simulator proceeds after an update is offered.
type Mode string

const (
	// ModeObserve only sends heartbeats and checks update policy.
	ModeObserve Mode = "observe"
	// ModeDownload downloads and verifies an artifact without reporting success.
	ModeDownload Mode = "download"
	// ModeReal downloads, verifies, runs the configured Executor, and reports.
	// A real (non-noop) executor is required: with none configured the
	// attempt is failed loudly instead of reporting a success that never
	// happened.
	ModeReal Mode = "real"
	// ModeSimulate is the retired name for the full pipeline. Configs using
	// it are normalized to ModeReal at load with a deprecation warning: the
	// name suggested "no side effects" while the pipeline ran the executor
	// and reported success, which silently lied on hosts with no executor.
	ModeSimulate Mode = "simulate"
)

// Duration is a YAML duration such as "30s" or "5m".
type Duration struct {
	time.Duration
}

// UnmarshalYAML parses a duration string.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var value string
	if err := node.Decode(&value); err != nil {
		return err
	}

	parsed, err := time.ParseDuration(value)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", value, err)
	}
	d.Duration = parsed
	return nil
}

// MarshalYAML formats the duration as a string.
func (d Duration) MarshalYAML() (interface{}, error) {
	return d.String(), nil
}

// Config configures one simulator process.
type Config struct {
	Server     ServerConfig     `yaml:"server"`
	Instance   InstanceConfig   `yaml:"instance"`
	Heartbeat  HeartbeatConfig  `yaml:"heartbeat"`
	Simulation SimulationConfig `yaml:"simulation"`
	Signing    SigningConfig    `yaml:"signing,omitempty"`
	Relay      RelayConfig      `yaml:"relay,omitempty"`
	SelfUpdate SelfUpdateConfig `yaml:"self_update,omitempty"`
	Products   []ProductConfig  `yaml:"products"`

	// source is the file this config was loaded from (LoadConfig sets it). It
	// lets the self-update preflight run the candidate binary against the real
	// host config. Empty for configs built in-process (e.g. tests).
	source string `yaml:"-"`
}

// SourcePath returns the file LoadConfig read this config from, or "" if it was
// built in-process.
func (c *Config) SourcePath() string { return c.source }

// SelfUpdateConfig controls how the updater updates its own binary. It is on
// by default: every cycle the updater also checks its parent for the platform
// product "updater-<os>-<arch>" using the running binary's stamped version,
// and applies offers via a staged, validated, atomic symlink swap followed by
// a service-manager restart. It only takes effect when the binary is launched
// through the managed <dir>/current symlink (the kit installs this layout).
type SelfUpdateConfig struct {
	// Disabled turns self-update checks off entirely.
	Disabled bool `yaml:"disabled,omitempty"`
	// Channel is a legacy wire field sent as "stable" (the default); leave it
	// unset. The node's update group alone decides which release is offered.
	Channel string `yaml:"channel,omitempty"`
	// Dir is the managed layout root. Default: <state_file dir>/self-update.
	Dir string `yaml:"dir,omitempty"`
	// Timeout bounds the entire self-update phase (check, verify, download,
	// preflight, activate). The phase runs first and in isolation so no product
	// hook can starve it. Default 10m.
	Timeout Duration `yaml:"timeout,omitempty"`
}

// SigningConfig pins the release-signing public key. When Require is true the
// updater refuses any artifact whose release signature is missing or invalid.
type SigningConfig struct {
	// PublicKey is the hex-encoded ed25519 public key published by the updates
	// server (GET /api/v1/signing-key). Pin it at provisioning time.
	PublicKey string `yaml:"public_key,omitempty"`
	// PublicKeys is an optional list of additional trusted hex ed25519 keys. A
	// release signature valid under PublicKey OR any entry here is accepted.
	// This is the key-rollover path: publish the next key here before the
	// server starts signing with it, so a signing-key rotation never strands a
	// node that cannot verify its own next self-update. Order does not matter.
	PublicKeys []string `yaml:"public_keys,omitempty"`
	Require    bool     `yaml:"require,omitempty"`
}

// RelayConfig turns the updater into a cascade relay: it keeps being a normal
// updater toward its parent, and additionally serves the updater API subset
// (heartbeat, update check, artifact download) to its own children.
type RelayConfig struct {
	Enabled bool `yaml:"enabled,omitempty"`
	// Listen is the address the relay listener binds, e.g. ":8443" or
	// "127.0.0.1:8090".
	Listen string `yaml:"listen,omitempty"`
	// CacheDir holds verified pull-through artifact copies.
	CacheDir string `yaml:"cache_dir,omitempty"`
	// MaxArtifactBytes caps one cached artifact. Unset means no fixed cap: the
	// cache disk's free space is the limit.
	MaxArtifactBytes int64 `yaml:"max_artifact_bytes,omitempty"`
	// ChildOfflineAfter marks a child offline in rollups when it has not
	// heartbeated for this long (default 5m).
	ChildOfflineAfter Duration `yaml:"child_offline_after,omitempty"`
	// DrainTimeout bounds the graceful child-facing drain when the relay is
	// shutting down (self-update activation or SIGTERM): new child requests are
	// refused with 503 + Retry-After while in-flight artifact downloads are
	// allowed to finish, up to this long, before the listener is forced closed
	// (default 2m). A relay must never cut a child mid-download when it can
	// help it, but it must also never deadlock its own self-update exit.
	DrainTimeout Duration `yaml:"drain_timeout,omitempty"`
	// ChildHeartbeatInterval, when set, is advertised to children in the
	// heartbeat response as an interval hint (Fleet Scalability 1.12): at
	// scale a mysoc relay pushes its 20k customer relays to a longer interval
	// to flatten the request rate. Advisory — children may honor or ignore
	// it. Zero means "send no hint" (children keep their configured cadence).
	ChildHeartbeatInterval Duration `yaml:"child_heartbeat_interval,omitempty"`
	// DeltaReporting switches this relay's upward reporting from the full
	// O(fleet) rollup to change-only summary+inventory deltas (Fleet
	// Scalability 1.12). Off by default so a relay keeps the legacy full
	// rollup that every server understands; a relay sends one path or the
	// other, never both, so the server never double-counts.
	DeltaReporting bool `yaml:"delta_reporting,omitempty"`
	// MaxChildren bounds the enrolled-child registry — an internet-reachable
	// listener must not let arbitrary instance_ids balloon relay memory. A
	// mysoc relay fronting 20k customer relays sets this well above the
	// default (default 10000). The guard's own per-IP bounds are separate.
	MaxChildren int `yaml:"max_children,omitempty"`
	// TLS configures the child-facing listener's certificate. The listener is
	// always TLS; there is no plaintext mode.
	TLS RelayTLSConfig `yaml:"tls,omitempty"`
}

// RelayTLSConfig selects the relay listener's certificate. When cert_file and
// key_file are both set the operator-provided material is used as-is.
// Otherwise the relay self-provisions a long-lived self-signed certificate
// under dir; its cert.pem doubles as the CA file child updaters pin via
// server.ca_file.
type RelayTLSConfig struct {
	// CertFile and KeyFile point at operator-provided PEM material. Set both
	// or neither.
	CertFile string `yaml:"cert_file,omitempty"`
	KeyFile  string `yaml:"key_file,omitempty"`
	// Dir holds self-provisioned material (cert.pem, key.pem). Default:
	// "relay-tls" beside the configuration file.
	Dir string `yaml:"dir,omitempty"`
	// Hosts lists extra DNS names or IP addresses children use to reach this
	// relay (the OS hostname, localhost, 127.0.0.1, and ::1 are always
	// included). Changing this list regenerates self-provisioned material.
	Hosts []string `yaml:"hosts,omitempty"`
}

// ServerConfig configures the Updates Server client.
type ServerConfig struct {
	URL                    string   `yaml:"url"`
	LicenseKey             string   `yaml:"license_key,omitempty"`
	APIKey                 string   `yaml:"api_key,omitempty"`
	Timeout                Duration `yaml:"timeout"`
	MaxResponseBytes       int64    `yaml:"max_response_bytes"`
	AllowExternalDownloads bool     `yaml:"allow_external_downloads"`
	// CAFile is a PEM bundle to trust for the server URL instead of the
	// system roots. Required when the parent is a cascade relay with a
	// self-provisioned certificate: pin the relay's cert.pem here.
	CAFile string `yaml:"ca_file,omitempty"`
	// FallbackURL is an origin (e.g. https://updates.mysoc.ai) used ONLY for
	// the updater's own self-update check and download, and ONLY after the
	// parent fails. Product offers always stay on the parent so relay cascade
	// semantics are unchanged. This helps tier-1 (mysoc) nodes that hold an
	// origin credential; a child that reaches its parent only with a relay
	// token cannot authenticate to the origin, so Validate warns if this is set
	// on a node whose server.url is itself a relay.
	FallbackURL string `yaml:"fallback_url,omitempty"`
	// DownloadTimeout, when set, caps one artifact download end-to-end. Unset
	// means no cap: the stall timeout and the minimum speed bound a download
	// instead. It is applied as a context deadline, never as the HTTP client's
	// overall Timeout, so server.timeout keeps bounding only metadata calls.
	DownloadTimeout Duration `yaml:"download_timeout,omitempty"`
	// DownloadStallTimeout aborts a download that transfers no bytes for this
	// long (default 2m) — the real failure mode of a slow or dead link.
	DownloadStallTimeout Duration `yaml:"download_stall_timeout,omitempty"`
	// DownloadMinBytesPerSecond aborts a download whose average speed over the
	// last stall window falls below it (default 125000, 1 Mbit/s). Lower it for
	// a site whose link is slower than that.
	DownloadMinBytesPerSecond int64 `yaml:"download_min_bytes_per_second,omitempty"`
}

// InstanceConfig identifies the simulated machine and its place in the product
// hierarchy (mysoc > siemcore > swf).
type InstanceConfig struct {
	ID             string `yaml:"id"`
	Type           string `yaml:"type"`
	Hostname       string `yaml:"hostname"`
	MachineID      string `yaml:"machine_id"`
	UpdaterVersion string `yaml:"updater_version"`
	OS             string `yaml:"os,omitempty"`
	Arch           string `yaml:"arch,omitempty"`
	// ProductTier is the canonical tier this node reports: mysoc, siemcore,
	// widecore, or swf. Optional; when set it is validated and sent on every heartbeat.
	ProductTier string `yaml:"product_tier,omitempty"`
	// ParentID is the instance id of this node's parent (a siemcore for an swf,
	// a mysoc for a siemcore or widecore). Required for non-root tiers, forbidden for mysoc.
	ParentID string `yaml:"parent_id,omitempty"`
	// CustomerID identifies the end customer this node serves; it travels up
	// the cascade so the updates server can group the fleet per customer.
	CustomerID string `yaml:"customer_id,omitempty"`
	// CustomerName is the human-friendly customer label.
	CustomerName string `yaml:"customer_name,omitempty"`
	// UpdateGroup is the ring this node asks to enrol into (alpha/beta/stable/
	// production). It is sent on every heartbeat but the server honors it ONLY
	// when it first creates this node's instance row; thereafter the ring is
	// server-owned (an admin or a scoped update-group key moves it). Empty or
	// invalid -> the server defaults a new node to stable. Lets an operator run
	// the one-line install straight into a ring (e.g. alpha) with no manual
	// server-side move afterward.
	UpdateGroup string `yaml:"update_group,omitempty"`
}

// HeartbeatConfig controls the simulator loop.
type HeartbeatConfig struct {
	Interval Duration `yaml:"interval"`
	Jitter   Duration `yaml:"jitter"`
}

// SimulationConfig controls safe simulator behavior.
type SimulationConfig struct {
	Mode         Mode   `yaml:"mode"`
	Executor     string `yaml:"executor,omitempty"`
	ArtifactDir  string `yaml:"artifact_dir"`
	StateFile    string `yaml:"state_file"`
	ManifestFile string `yaml:"manifest_file,omitempty"`
	// MaxDownloadBytes caps one artifact download. Unset means no fixed cap:
	// the artifact directory's free disk is the limit.
	MaxDownloadBytes int64    `yaml:"max_download_bytes"`
	LegacyFallback   bool     `yaml:"legacy_fallback"`
	DrainTimeout     Duration `yaml:"drain_timeout"`
	// CycleTimeout bounds a whole RunCycle; a stuck cycle self-cancels at this
	// deadline so later ticks are never starved (default 60m, must exceed the
	// per-product and first_install budgets).
	CycleTimeout Duration `yaml:"cycle_timeout,omitempty"`
	// ProductTimeout bounds one product's work within a cycle (default 40m,
	// above first_install_timeout so a fresh host can provision).
	ProductTimeout Duration         `yaml:"product_timeout,omitempty"`
	Filesystem     FilesystemConfig `yaml:"filesystem,omitempty"`

	// LegacySimulateMode records that the config said "simulate" and was
	// normalized to ModeReal, so the simulator can warn about the retired
	// name at startup.
	LegacySimulateMode bool `yaml:"-"`
}

// FilesystemConfig configures the real filesystem installer used when
// simulation.executor is "filesystem".
type FilesystemConfig struct {
	// InstallRoot is the base directory that holds per-product install trees.
	InstallRoot string `yaml:"install_root"`
	// RestartCommand runs after the atomic symlink swap (and after rollback).
	RestartCommand []string `yaml:"restart_command,omitempty"`
	// HealthCommand runs during validation; a non-zero exit triggers rollback.
	HealthCommand []string `yaml:"health_command,omitempty"`
	// KeepReleases bounds retained version directories (0 = keep all): the
	// current and previous targets plus KeepReleases-1 other recent ones.
	KeepReleases int `yaml:"keep_releases,omitempty"`
	// CommandTimeout bounds restart/health command execution.
	CommandTimeout Duration `yaml:"command_timeout,omitempty"`
	// FirstInstallTimeout bounds the first_install phase on a fresh host (from
	// version 0.0.0), which does far more than a routine apply. 0 uses the
	// built-in default (30m).
	FirstInstallTimeout Duration `yaml:"first_install_timeout,omitempty"`
	// MaxUnavailableSeconds is the restart-window budget (invariant 7). During
	// apply/rollback the executor measures how long the product's liveness probe
	// is unavailable; exceeding this never aborts the in-flight apply (that would
	// only lengthen the outage) but flags the update report so alpha catches a
	// release that takes the server down for too long. 0 uses the default
	// (120s). Requires either availability_probe_url or health_command to measure.
	MaxUnavailableSeconds int `yaml:"max_unavailable_seconds,omitempty"`
	// AvailabilityProbeURL, when set, is polled via HTTP GET (2s timeout, HTTP
	// 200 on any version = up) during restartAndMeasure instead of invoking
	// health_command. This separates fast version-agnostic liveness probing from
	// health_command, which remains the final target-version validation gate.
	AvailabilityProbeURL string `yaml:"availability_probe_url,omitempty"`
}

// ProductConfig identifies one simulated managed product.
type ProductConfig struct {
	PrerequisiteVerifier []string `yaml:"prerequisite_verifier,omitempty"`
	Name                 string   `yaml:"name"`
	CurrentVersion       string   `yaml:"current_version"`
	Channel              string   `yaml:"channel"`
}

// LoadConfig reads, defaults, validates, and resolves a YAML configuration.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read simulator config: %w", err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse simulator config: %w", err)
	}

	cfg.setDefaults()
	cfg.applyEnvironment()
	if err := cfg.normalizeCredentials(); err != nil {
		return nil, err
	}
	cfg.resolvePaths(filepath.Dir(path))
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if abs, err := filepath.Abs(path); err == nil {
		cfg.source = abs
	} else {
		cfg.source = path
	}
	return &cfg, nil
}

func (c *Config) setDefaults() {
	if c.Server.URL == "" {
		c.Server.URL = defaultServerURL
	}
	if c.Server.Timeout.Duration == 0 {
		c.Server.Timeout.Duration = defaultTimeout
	}
	if c.Server.MaxResponseBytes == 0 {
		c.Server.MaxResponseBytes = defaultMaxResponseBytes
	}
	if c.Heartbeat.Interval.Duration == 0 {
		c.Heartbeat.Interval.Duration = defaultHeartbeat
	}
	if c.Heartbeat.Jitter.Duration == 0 {
		c.Heartbeat.Jitter.Duration = defaultJitter
	}
	if c.Simulation.Mode == "" {
		c.Simulation.Mode = ModeObserve
	}
	if c.Simulation.Mode == ModeSimulate {
		c.Simulation.Mode = ModeReal
		c.Simulation.LegacySimulateMode = true
	}
	if c.Simulation.Executor == "" {
		c.Simulation.Executor = ExecutorNoop
	}
	if c.Simulation.Filesystem.CommandTimeout.Duration == 0 {
		c.Simulation.Filesystem.CommandTimeout.Duration = defaultCommandTimeout
	}
	if c.Simulation.Filesystem.FirstInstallTimeout.Duration == 0 {
		c.Simulation.Filesystem.FirstInstallTimeout.Duration = defaultFirstInstallTimeout
	}
	if c.Simulation.ArtifactDir == "" {
		c.Simulation.ArtifactDir = "simulator-artifacts"
	}
	if c.Simulation.StateFile == "" {
		c.Simulation.StateFile = ".updater-simulator-state.json"
	}
	if c.Simulation.DrainTimeout.Duration == 0 {
		c.Simulation.DrainTimeout.Duration = defaultDrainTimeout
	}
	if c.Simulation.CycleTimeout.Duration == 0 {
		c.Simulation.CycleTimeout.Duration = defaultCycleTimeout
	}
	if c.Simulation.ProductTimeout.Duration == 0 {
		c.Simulation.ProductTimeout.Duration = defaultProductTimeout
	}
	if c.Server.DownloadStallTimeout.Duration == 0 {
		c.Server.DownloadStallTimeout.Duration = defaultDownloadStallTimeout
	}
	if c.Server.DownloadMinBytesPerSecond == 0 {
		c.Server.DownloadMinBytesPerSecond = defaultDownloadMinBytesPerSecond
	}
	if c.Simulation.Filesystem.MaxUnavailableSeconds == 0 {
		c.Simulation.Filesystem.MaxUnavailableSeconds = defaultMaxUnavailableSeconds
	}
	if c.SelfUpdate.Timeout.Duration == 0 {
		c.SelfUpdate.Timeout.Duration = defaultSelfUpdateTimeout
	}
	if c.Instance.Hostname == "" {
		c.Instance.Hostname, _ = os.Hostname()
	}
	if c.Instance.UpdaterVersion == "" {
		c.Instance.UpdaterVersion = "updater-simulator/dev"
	}
	if c.Instance.Type == "" {
		c.Instance.Type = "simulator"
	}
	if c.Relay.Enabled {
		if c.Relay.CacheDir == "" {
			c.Relay.CacheDir = "relay-cache"
		}
		if c.Relay.ChildOfflineAfter.Duration == 0 {
			c.Relay.ChildOfflineAfter.Duration = 5 * time.Minute
		}
		if c.Relay.DrainTimeout.Duration == 0 {
			c.Relay.DrainTimeout.Duration = defaultRelayDrainTimeout
		}
		if c.Relay.MaxChildren == 0 {
			c.Relay.MaxChildren = defaultRelayMaxChildren
		}
		if c.Relay.TLS.Dir == "" {
			c.Relay.TLS.Dir = "relay-tls"
		}
	}
	for i := range c.Products {
		if c.Products[i].CurrentVersion == "" {
			c.Products[i].CurrentVersion = "0.0.0"
		}
		if c.Products[i].Channel == "" {
			c.Products[i].Channel = "stable"
		}
	}
}

func (c *Config) applyEnvironment() {
	if value := os.Getenv("UPDATER_SIM_LICENSE_KEY"); value != "" {
		c.Server.LicenseKey = value
	}
	if value := os.Getenv("UPDATER_SIM_API_KEY"); value != "" {
		c.Server.APIKey = value
	}
}

// normalizeCredentials cleans the credential fields sent to the server. The
// server matches credentials exactly (by design — see the license and admin-key
// contracts), so a quoted or padded value silently fails to authenticate. We
// normalize on the client instead of the server:
//   - surrounding whitespace (including a trailing newline from `$(cat key)`)
//     is trimmed;
//   - a value wrapped in literal quotes is rejected with a clear error rather
//     than silently stripped, so the operator fixes the source of truth.
func (c *Config) normalizeCredentials() error {
	licenseKey, err := normalizeCredential("license_key", c.Server.LicenseKey)
	if err != nil {
		return err
	}
	c.Server.LicenseKey = licenseKey

	apiKey, err := normalizeCredential("api_key", c.Server.APIKey)
	if err != nil {
		return err
	}
	c.Server.APIKey = apiKey
	return nil
}

// normalizeCredential trims surrounding whitespace and rejects a value that is
// wrapped in literal quote characters. Our credentials (license keys, msk_/admin
// API keys) never contain quotes, so a leading or trailing quote is always a
// copy/paste mistake.
func normalizeCredential(field, value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", nil
	}
	if isQuoteByte(trimmed[0]) || isQuoteByte(trimmed[len(trimmed)-1]) {
		return "", fmt.Errorf(
			"%s must not be wrapped in quotes: remove the surrounding quote characters and provide the raw value",
			field)
	}
	return trimmed, nil
}

func isQuoteByte(b byte) bool {
	return b == '"' || b == '\'' || b == '`'
}

func (c *Config) resolvePaths(configDir string) {
	if configDir == "" {
		configDir = "."
	}
	if !filepath.IsAbs(c.Simulation.ArtifactDir) {
		c.Simulation.ArtifactDir = filepath.Join(configDir, c.Simulation.ArtifactDir)
	}
	if !filepath.IsAbs(c.Simulation.StateFile) {
		c.Simulation.StateFile = filepath.Join(configDir, c.Simulation.StateFile)
	}
	if c.Simulation.ManifestFile != "" && !filepath.IsAbs(c.Simulation.ManifestFile) {
		c.Simulation.ManifestFile = filepath.Join(configDir, c.Simulation.ManifestFile)
	}
	if c.Simulation.Filesystem.InstallRoot != "" && !filepath.IsAbs(c.Simulation.Filesystem.InstallRoot) {
		c.Simulation.Filesystem.InstallRoot = filepath.Join(configDir, c.Simulation.Filesystem.InstallRoot)
	}
	if c.Relay.CacheDir != "" && !filepath.IsAbs(c.Relay.CacheDir) {
		c.Relay.CacheDir = filepath.Join(configDir, c.Relay.CacheDir)
	}
	if c.Relay.TLS.Dir != "" && !filepath.IsAbs(c.Relay.TLS.Dir) {
		c.Relay.TLS.Dir = filepath.Join(configDir, c.Relay.TLS.Dir)
	}
	if c.Relay.TLS.CertFile != "" && !filepath.IsAbs(c.Relay.TLS.CertFile) {
		c.Relay.TLS.CertFile = filepath.Join(configDir, c.Relay.TLS.CertFile)
	}
	if c.Relay.TLS.KeyFile != "" && !filepath.IsAbs(c.Relay.TLS.KeyFile) {
		c.Relay.TLS.KeyFile = filepath.Join(configDir, c.Relay.TLS.KeyFile)
	}
	if c.Server.CAFile != "" && !filepath.IsAbs(c.Server.CAFile) {
		c.Server.CAFile = filepath.Join(configDir, c.Server.CAFile)
	}
	if c.SelfUpdate.Dir == "" {
		// Default beside the state file so the layout lives in the service's
		// writable data directory (e.g. /var/lib/<name>/self-update).
		c.SelfUpdate.Dir = filepath.Join(filepath.Dir(c.Simulation.StateFile), "self-update")
	} else if !filepath.IsAbs(c.SelfUpdate.Dir) {
		c.SelfUpdate.Dir = filepath.Join(configDir, c.SelfUpdate.Dir)
	}
	if c.SelfUpdate.Channel == "" {
		c.SelfUpdate.Channel = "stable"
	}
}

// Validate checks configuration that is common to all commands.
func (c *Config) Validate() error {
	baseURL, err := url.Parse(c.Server.URL)
	if err != nil {
		return fmt.Errorf("invalid server URL: %w", err)
	}
	if baseURL.Scheme != "http" && baseURL.Scheme != "https" {
		return fmt.Errorf("server URL must use http or https")
	}
	if baseURL.Host == "" || baseURL.User != nil {
		return fmt.Errorf("server URL must contain a host and no embedded credentials")
	}
	c.Server.URL = strings.TrimRight(c.Server.URL, "/")

	if c.Server.Timeout.Duration <= 0 {
		return fmt.Errorf("server timeout must be positive")
	}
	if c.Server.MaxResponseBytes <= 0 {
		return fmt.Errorf("max_response_bytes must be positive")
	}
	if c.Heartbeat.Interval.Duration <= 0 {
		return fmt.Errorf("heartbeat interval must be positive")
	}
	if c.Heartbeat.Jitter.Duration < 0 {
		return fmt.Errorf("heartbeat jitter cannot be negative")
	}
	if c.Heartbeat.Jitter.Duration >= c.Heartbeat.Interval.Duration {
		return fmt.Errorf("heartbeat jitter must be shorter than the interval")
	}
	if c.Simulation.MaxDownloadBytes < 0 {
		return fmt.Errorf("max_download_bytes cannot be negative (leave it unset for no fixed cap)")
	}
	if c.Server.DownloadTimeout.Duration < 0 {
		return fmt.Errorf("server.download_timeout cannot be negative (leave it unset for no cap)")
	}
	if c.Server.DownloadMinBytesPerSecond < 0 {
		return fmt.Errorf("server.download_min_bytes_per_second cannot be negative")
	}
	if c.Simulation.DrainTimeout.Duration <= 0 {
		return fmt.Errorf("drain_timeout must be positive")
	}
	switch c.Simulation.Mode {
	case ModeObserve, ModeDownload, ModeReal:
	default:
		return fmt.Errorf("invalid simulation mode %q", c.Simulation.Mode)
	}

	switch c.Simulation.Executor {
	case ExecutorNoop:
	case ExecutorFilesystem:
		if c.Simulation.Filesystem.InstallRoot == "" {
			return fmt.Errorf("simulation.filesystem.install_root is required for the filesystem executor")
		}
		if c.Simulation.Filesystem.KeepReleases < 0 {
			return fmt.Errorf("simulation.filesystem.keep_releases cannot be negative")
		}
		if c.Simulation.Filesystem.CommandTimeout.Duration <= 0 {
			return fmt.Errorf("simulation.filesystem.command_timeout must be positive")
		}
		if c.Simulation.Filesystem.FirstInstallTimeout.Duration <= 0 {
			return fmt.Errorf("simulation.filesystem.first_install_timeout must be positive")
		}
		if rawProbe := strings.TrimSpace(c.Simulation.Filesystem.AvailabilityProbeURL); rawProbe != "" {
			pu, err := url.Parse(rawProbe)
			if err != nil {
				return fmt.Errorf("invalid simulation.filesystem.availability_probe_url: %w", err)
			}
			if pu.Scheme != "http" && pu.Scheme != "https" {
				return fmt.Errorf("simulation.filesystem.availability_probe_url must use http or https")
			}
			if pu.Host == "" || pu.User != nil {
				return fmt.Errorf("simulation.filesystem.availability_probe_url must contain a host and no embedded credentials")
			}
			c.Simulation.Filesystem.AvailabilityProbeURL = rawProbe
		}
	default:
		return fmt.Errorf("invalid simulation executor %q (must be noop or filesystem)", c.Simulation.Executor)
	}

	if c.Instance.ProductTier != "" {
		tier := strings.ToLower(strings.TrimSpace(c.Instance.ProductTier))
		if !validTier(tier) {
			return fmt.Errorf("invalid instance.product_tier %q (must be mysoc, siemcore, widecore, or swf)", c.Instance.ProductTier)
		}
		parent := strings.TrimSpace(c.Instance.ParentID)
		if tierRequiresParent[tier] && parent == "" {
			return fmt.Errorf("instance.product_tier %q requires instance.parent_id (the parent node's instance id)", tier)
		}
		if !tierRequiresParent[tier] && parent != "" {
			return fmt.Errorf("instance.product_tier %q is a root and must not set instance.parent_id", tier)
		}
		c.Instance.ProductTier = tier
		c.Instance.ParentID = parent
	}

	if c.Relay.Enabled {
		if strings.TrimSpace(c.Relay.Listen) == "" {
			return fmt.Errorf("relay.listen is required when relay.enabled is true")
		}
		if c.Relay.MaxArtifactBytes < 0 {
			return fmt.Errorf("relay.max_artifact_bytes cannot be negative (leave it unset for no fixed cap)")
		}
		if (c.Relay.TLS.CertFile == "") != (c.Relay.TLS.KeyFile == "") {
			return fmt.Errorf("relay.tls.cert_file and relay.tls.key_file must be set together")
		}
	}
	if c.Signing.Require && len(c.TrustedSigningKeys()) == 0 {
		return fmt.Errorf("signing.require is true but no signing.public_key or signing.public_keys is set")
	}

	if strings.TrimSpace(c.Server.FallbackURL) != "" {
		fb, err := url.Parse(c.Server.FallbackURL)
		if err != nil {
			return fmt.Errorf("invalid server.fallback_url: %w", err)
		}
		if fb.Scheme != "http" && fb.Scheme != "https" {
			return fmt.Errorf("server.fallback_url must use http or https")
		}
		if fb.Host == "" || fb.User != nil {
			return fmt.Errorf("server.fallback_url must contain a host and no embedded credentials")
		}
		c.Server.FallbackURL = strings.TrimRight(c.Server.FallbackURL, "/")
		if strings.EqualFold(c.Server.FallbackURL, c.Server.URL) {
			return fmt.Errorf("server.fallback_url must differ from server.url")
		}
	}

	seen := make(map[string]struct{}, len(c.Products))
	for _, product := range c.Products {
		if !productNamePattern.MatchString(product.Name) {
			return fmt.Errorf("invalid product name %q", product.Name)
		}
		if _, ok := seen[product.Name]; ok {
			return fmt.Errorf("duplicate product %q", product.Name)
		}
		seen[product.Name] = struct{}{}
	}
	return nil
}

// Product returns the named product configuration.
func (c *Config) Product(name string) (*ProductConfig, bool) {
	for i := range c.Products {
		if c.Products[i].Name == name {
			return &c.Products[i], true
		}
	}
	return nil, false
}

// The following accessors return the configured deadline or a built-in default
// when unset. They let code built directly (e.g. tests) that skips setDefaults
// still get bounded, survivable behaviour.

func (c *Config) selfUpdateTimeout() time.Duration {
	if c.SelfUpdate.Timeout.Duration > 0 {
		return c.SelfUpdate.Timeout.Duration
	}
	return defaultSelfUpdateTimeout
}

func (c *Config) cycleTimeout() time.Duration {
	if c.Simulation.CycleTimeout.Duration > 0 {
		return c.Simulation.CycleTimeout.Duration
	}
	return defaultCycleTimeout
}

func (c *Config) productTimeout() time.Duration {
	if c.Simulation.ProductTimeout.Duration > 0 {
		return c.Simulation.ProductTimeout.Duration
	}
	return defaultProductTimeout
}

// downloadTimeout is the optional end-to-end download cap; 0 means none.
func (c *Config) downloadTimeout() time.Duration {
	if c.Server.DownloadTimeout.Duration > 0 {
		return c.Server.DownloadTimeout.Duration
	}
	return 0
}

// commandTimeout bounds a single rollback/report performed on a detached
// context after the cycle deadline has already fired. It mirrors the executor's
// per-command budget so a post-deadline rollback and its report can still run.
func (c *Config) commandTimeout() time.Duration {
	if c.Simulation.Filesystem.CommandTimeout.Duration > 0 {
		return c.Simulation.Filesystem.CommandTimeout.Duration
	}
	return defaultCommandTimeout
}

func (c *Config) downloadStallTimeout() time.Duration {
	if c.Server.DownloadStallTimeout.Duration > 0 {
		return c.Server.DownloadStallTimeout.Duration
	}
	return defaultDownloadStallTimeout
}

func (c *Config) maxUnavailableSeconds() int {
	if c.Simulation.Filesystem.MaxUnavailableSeconds > 0 {
		return c.Simulation.Filesystem.MaxUnavailableSeconds
	}
	return defaultMaxUnavailableSeconds
}

// TrustedSigningKeys returns the de-duplicated set of trusted hex public keys
// (signing.public_key plus signing.public_keys), preserving order with
// public_key first.
func (c *Config) TrustedSigningKeys() []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" {
			return
		}
		if _, ok := seen[strings.ToLower(k)]; ok {
			return
		}
		seen[strings.ToLower(k)] = struct{}{}
		out = append(out, k)
	}
	add(c.Signing.PublicKey)
	for _, k := range c.Signing.PublicKeys {
		add(k)
	}
	return out
}
