package pkg

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"
)

// Config holds all bhatti configuration.
type Config struct {
	Engine    string `yaml:"engine"`     // "krucible" (default; v2). Firecracker is v1 (firecracker branch).
	Listen    string `yaml:"listen"`     // TCP control API, e.g. ":8080". Empty disables TCP (unix socket only).
	APISocket string `yaml:"api_socket"` // unix socket for the local control API (default: <DataDir>/api.sock). Never reachable from a sandbox.
	// APISocketGID grants this group access to the socket when positive.
	// A bearer token is still required for every API request over the socket.
	APISocketGID int    `yaml:"api_socket_gid,omitempty"`
	APIURL       string `yaml:"api_url"`    // CLI: remote API endpoint (e.g. https://api.bhatti.sh)
	AuthToken    string `yaml:"auth_token"` // CLI: API key for remote requests
	DataDir      string `yaml:"data_dir"`   // defaults to ~/.bhatti

	NodeName  string          `yaml:"node_name,omitempty"`
	Admission AdmissionConfig `yaml:"admission,omitempty"`
	Cluster   *ClusterConfig  `yaml:"cluster,omitempty"`

	// MountRoots permits live --mount sources only beneath these host directories.
	// Empty disables live mounts. Roots must not expose bhatti's data or config directory.
	MountRoots []string `yaml:"mount_roots,omitempty"`

	// ConfigPath is the primary config file for diagnostics. ConfigPaths tracks
	// every file read, including layered user credentials, for mount protection.
	ConfigPath  string   `yaml:"-"`
	ConfigPaths []string `yaml:"-"`

	// Public proxy (Phase 1: path-based, for dev/testing)
	PublicProxyListen string `yaml:"public_proxy_listen,omitempty"` // e.g. ":8443"

	// Domain mode: host-based routing and TLS on :443. Domains lists every
	// public name the daemon answers to; Domain is the single-name form, still
	// accepted on its own. NormalizeDomains folds it into Domains.
	Domain  *DomainConfig  `yaml:"domain,omitempty"`
	Domains []DomainConfig `yaml:"domains,omitempty"`

	// DefaultEgress is the network posture for sandboxes created without one:
	// "none" (no network device; the default), "deny" (allow-lists only) or "public".
	DefaultEgress string `yaml:"default_egress,omitempty"`

	// RateLimits overrides the per-user API request budgets.
	RateLimits RateLimits `yaml:"rate_limits,omitempty"`

	// Cgroups selects per-sandbox cgroup placement: "auto" (default) uses
	// systemd transient units when PID 1 is systemd, cgroup v2 is mounted and
	// the system bus lets bhatti start units, else "none" with the reason
	// logged and reported on /health; "systemd" is required: the daemon
	// refuses to start without it and a failed placement fails the create;
	// "none" disables placement.
	Cgroups CgroupsMode `yaml:"cgroups,omitempty"`

	// Instance separates this daemon's host resources from another daemon's.
	// Leave it unset to adopt a legacy daemon's helpers unchanged.
	Instance string `yaml:"instance,omitempty"`

	// Krucible-specific (libkrun engine; macOS + Linux)
	KrucibleVMM         string `yaml:"krucible_vmm"`          // path to the bhatti-vmm helper (default: next to binary / PATH)
	KrucibleRootfs      string `yaml:"krucible_rootfs"`       // base rootfs dir (with /init.krun=lohar) the block-root base image is built from when krucible_base_image is unset
	KrucibleBaseImage   string `yaml:"krucible_base_image"`   // prebuilt ext4 root image (oci.PullAndConvert output); enables the production block-root path
	KrucibleBlockRoot   bool   `yaml:"krucible_block_root"`   // boot from a CoW ext4 block image (required for the cold tier); implied when KrucibleBaseImage is set
	KrucibleLibDir      string `yaml:"krucible_libdir"`       // dir with libkrun, put on bhatti-vmm's library path (release bundles find it via rpath)
	KrucibleKernelImage string `yaml:"krucible_kernel_image"` // lean external kernel (required). Empty = autodetect dist/kernel/*-lean-*
	KrucibleSocketDir   string `yaml:"krucible_socket_dir"`   // short dir for vsock UDS; named instances suffix an explicit path
	KrucibleNetBackend  *bool  `yaml:"krucible_net_backend"`  // obsolete: the bhatti-netd gateway is the only guest network; `false` is rejected at startup
	KrucibleNetd        string `yaml:"krucible_netd"`         // path to the bhatti-netd gateway helper (default: next to binary / PATH)

	// Backup to S3-compatible storage
	Backup *BackupConfig `yaml:"backup,omitempty"`
}

const ClusterPort = "7443"

type ClusterConfig struct {
	Listen    string `json:"listen" yaml:"listen"`
	Advertise string `json:"advertise" yaml:"advertise"`
	Role      string `json:"role" yaml:"role"`
	MaxVoters int    `json:"max_voters" yaml:"max_voters"`
}

func (c *ClusterConfig) Normalize(nodeName string) error {
	if c.Role == "" {
		c.Role = "member"
	}
	if c.Role != "member" && c.Role != "witness" {
		return fmt.Errorf("cluster role must be member or witness, got %q", c.Role)
	}
	if c.MaxVoters == 0 {
		c.MaxVoters = 3
	}
	if c.MaxVoters != 3 && c.MaxVoters != 5 {
		return fmt.Errorf("cluster max_voters must be 3 or 5")
	}
	if c.Listen == "" {
		port := ClusterPort
		if c.Advertise != "" {
			_, p, err := net.SplitHostPort(c.Advertise)
			if err != nil {
				return fmt.Errorf("cluster advertise: %w", err)
			}
			port = p
		}
		c.Listen = ":" + port
	}
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("cluster listen: %w", err)
	}
	if c.Advertise == "" {
		if host == "" || net.ParseIP(host).IsUnspecified() {
			host = nodeName
		}
		c.Advertise = net.JoinHostPort(host, port)
	}
	return ValidateClusterAddress(c.Advertise)
}

func ValidateClusterAddress(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("cluster advertise: %w", err)
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if host == "" || net.ParseIP(host).IsUnspecified() || err != nil || n == 0 {
		return fmt.Errorf("cluster advertise %q must specify a reachable host and nonzero port", addr)
	}
	return nil
}

// AdmissionConfig limits new sandbox boots; zero disables that dimension.
type AdmissionConfig struct {
	VCPUs    float64 `yaml:"vcpus,omitempty"`
	MemoryMB int     `yaml:"memory_mb,omitempty"`
}

func (a AdmissionConfig) Validate() error {
	if a.VCPUs < 0 || math.IsNaN(a.VCPUs) || math.IsInf(a.VCPUs, 0) || a.MemoryMB < 0 {
		return fmt.Errorf("admission vcpus and memory_mb must be finite and non-negative")
	}
	return nil
}

var entityName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)

func IsEntityName(name string) bool {
	return entityName.MatchString(name)
}

// ResolveNodeName runs at daemon startup with the data directory already in
// place. Config loading alone must not assign an identity on CLI machines.
func (c *Config) ResolveNodeName() (string, error) {
	validate := func(name string) (string, error) {
		if !IsEntityName(name) {
			return "", fmt.Errorf("invalid node_name %q: must match %s", name, entityName)
		}
		return name, nil
	}
	if c.NodeName != "" {
		return validate(c.NodeName)
	}
	path := filepath.Join(c.DataDir, "node_name")
	if data, err := os.ReadFile(path); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return "", err
		}
		return validate(strings.TrimSuffix(string(data), "\n"))
	}
	name, err := os.Hostname()
	if err != nil {
		return "", err
	}
	if _, err := validate(name); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(c.DataDir, ".node_name-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err := tmp.WriteString(name + "\n"); err != nil {
		return "", err
	}
	if err := tmp.Chmod(0644); err != nil {
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	// Publish complete contents without replacing an established identity.
	if err := os.Link(tmp.Name(), path); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		return validate(strings.TrimSuffix(string(data), "\n"))
	}
	dir, err := os.Open(c.DataDir)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return "", err
	}
	return name, nil
}

// RateLimits are per-user token buckets for API requests. They stop runaway
// loops; how much a sandbox may consume is the quotas' business. A zero field
// keeps the server default (create 30/min burst 10, exec 600/min burst 30,
// read 1200/min burst 60).
type RateLimits struct {
	Create RateBucket `yaml:"create,omitempty"` // POST /sandboxes: create and fork
	Exec   RateBucket `yaml:"exec,omitempty"`   // exec, file writes, exec and shell websockets
	Read   RateBucket `yaml:"read,omitempty"`   // everything else, including destroy and snapshot resume
}

// RateBucket refills at PerMinute and holds up to Burst requests.
type RateBucket struct {
	PerMinute float64 `yaml:"per_minute,omitempty"`
	Burst     float64 `yaml:"burst,omitempty"`
}

// Validate rejects budgets that can't admit a request: a bucket holding less
// than one token never lets one through, and a negative rate never refills.
func (l RateLimits) Validate() error {
	for _, b := range []struct {
		name string
		RateBucket
	}{{"create", l.Create}, {"exec", l.Exec}, {"read", l.Read}} {
		if b.PerMinute < 0 || math.IsNaN(b.PerMinute) || math.IsInf(b.PerMinute, 0) {
			return fmt.Errorf("rate_limits.%s.per_minute must be a positive number", b.name)
		}
		if b.Burst != 0 && (b.Burst < 1 || math.IsNaN(b.Burst) || math.IsInf(b.Burst, 0)) {
			return fmt.Errorf("rate_limits.%s.burst must be at least 1", b.name)
		}
	}
	return nil
}

// CgroupsMode selects how sandbox helper processes are placed into cgroups.
type CgroupsMode string

const (
	CgroupsAuto    CgroupsMode = "auto"
	CgroupsSystemd CgroupsMode = "systemd"
	CgroupsNone    CgroupsMode = "none"
)

// Validate accepts "" (auto) and the three named modes. Matching is
// case-sensitive so a typo can't silently fall back to a weaker mode.
func (m CgroupsMode) Validate() error {
	switch m {
	case "", CgroupsAuto, CgroupsSystemd, CgroupsNone:
		return nil
	}
	return fmt.Errorf("cgroups must be auto, systemd or none (got %q)", string(m))
}

// BackupConfig configures volume backup to S3-compatible object storage.
type BackupConfig struct {
	S3Endpoint  string           `yaml:"s3_endpoint"` // e.g. "https://s3.eu-central-003.backblazeb2.com"
	S3Region    string           `yaml:"s3_region"`   // e.g. "eu-central-003"
	S3Bucket    string           `yaml:"s3_bucket"`
	S3AccessKey string           `yaml:"s3_access_key"`
	S3SecretKey string           `yaml:"s3_secret_key"`
	Schedule    []BackupSchedule `yaml:"schedule,omitempty"`
}

// BackupSchedule defines an automatic backup schedule for a volume.
type BackupSchedule struct {
	Volume    string `yaml:"volume"`    // volume name
	Cron      string `yaml:"cron"`      // cron expression (minute hour day month weekday)
	Retention int    `yaml:"retention"` // keep last N backups
}

// DomainConfig is one public name in domain mode: the API host, the zone its
// published aliases live under, and the certificate for both.
type DomainConfig struct {
	APIHost   string `yaml:"api_host"`   // e.g. "api.bhatti.sh"
	ProxyZone string `yaml:"proxy_zone"` // e.g. "bhatti.sh" — published apps get <alias>.bhatti.sh
	ACMEEmail string `yaml:"acme_email"` // for per-alias autocert (fallback)
	TLSCert   string `yaml:"tls_cert"`   // wildcard cert path (recommended); re-read when it changes
	TLSKey    string `yaml:"tls_key"`    // wildcard key path
}

// NormalizeDomains folds the single-name Domain form into Domains and checks
// the list: each entry needs api_host, proxy_zone and either tls_cert with
// tls_key or acme_email, and no API host or zone may appear twice.
func (c *Config) NormalizeDomains() error {
	if c.Domain != nil {
		if len(c.Domains) > 0 {
			return fmt.Errorf("set domain or domains, not both")
		}
		c.Domains = []DomainConfig{*c.Domain}
		c.Domain = nil
	}
	hosts := make(map[string]bool, len(c.Domains))
	zones := make(map[string]bool, len(c.Domains))
	for i, d := range c.Domains {
		switch {
		case d.APIHost == "" || d.ProxyZone == "":
			return fmt.Errorf("domains[%d]: api_host and proxy_zone are both required", i)
		case (d.TLSCert == "") != (d.TLSKey == ""):
			return fmt.Errorf("domains[%d] (%s): tls_cert and tls_key go together", i, d.APIHost)
		case d.TLSCert == "" && d.ACMEEmail == "":
			return fmt.Errorf("domains[%d] (%s): needs tls_cert and tls_key, or acme_email", i, d.APIHost)
		case hosts[d.APIHost]:
			return fmt.Errorf("domains[%d]: api_host %s is listed twice", i, d.APIHost)
		case zones[d.ProxyZone]:
			return fmt.Errorf("domains[%d]: proxy_zone %s is listed twice", i, d.ProxyZone)
		}
		hosts[d.APIHost] = true
		zones[d.ProxyZone] = true
	}
	return nil
}

// APISocketPath is the unix socket for the local control API. Defaults to
// <DataDir>/api.sock. The CLI and daemon both derive it here so they agree on
// the path without extra config.
func (c *Config) APISocketPath() string {
	if c.APISocket != "" {
		return c.APISocket
	}
	return filepath.Join(c.DataDir, "api.sock")
}

// DefaultDataDir returns ~/.bhatti for the *invoking* user.
//
// When the process is running under sudo, os.UserHomeDir() returns
// /var/root (macOS) or /root (Linux), which is almost never what the
// user wants — their CLI config lives in their real home directory.
// We honor SUDO_USER so that `sudo bhatti setup` writes the same file
// `bhatti list` later reads, and we don't leave token configs scattered
// across /root/.bhatti and ~/.bhatti.
//
// Daemon callers (`bhatti serve` under systemd) are unaffected: SUDO_USER
// is unset there, and the server reads /etc/bhatti/config.yaml which
// supplies an explicit data_dir anyway.
func DefaultDataDir() string {
	return filepath.Join(invokingUserHome(), ".bhatti")
}

// invokingUserHome returns the home directory of the user who started
// this process, looking through sudo if applicable.
func invokingUserHome() string {
	if u := invokingUser(); u != nil {
		return u.HomeDir
	}
	home, _ := os.UserHomeDir()
	return home
}

// invokingUser returns the SUDO_USER's *user.User when running under
// sudo, or nil otherwise. Handy when callers need uid/gid for chown.
func invokingUser() *user.User {
	name := os.Getenv("SUDO_USER")
	if name == "" {
		return nil
	}
	u, err := user.Lookup(name)
	if err != nil {
		return nil
	}
	return u
}

// InvokingUserIDs returns (uid, gid, ok) for the SUDO_USER, parsed as
// integers suitable for os.Chown. Returns ok=false if not under sudo or
// the lookup failed.
func InvokingUserIDs() (int, int, bool) {
	u := invokingUser()
	if u == nil {
		return 0, 0, false
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return uid, gid, true
}

// EnsureUserOwnedPath makes sure `path` (which we just created or wrote
// while running under sudo) ends up owned by the invoking user, not
// root. No-op when not running under sudo.
//
// The classic trap this prevents:
//
//	$ sudo bhatti version    # creates /home/alice/.bhatti/ owned by root
//	$ bhatti setup           # EACCES — alice can't write into root's dir
//
// Use after every os.MkdirAll / os.WriteFile that touches a user-home
// path. Errors are intentionally swallowed: we can't recover from a
// failed chown, and the next interactive command will surface the
// permission issue with a clearer message anyway.
func EnsureUserOwnedPath(paths ...string) {
	uid, gid, ok := InvokingUserIDs()
	if !ok {
		return
	}
	for _, p := range paths {
		if p == "" {
			continue
		}
		_ = os.Chown(p, uid, gid)
	}
}

// InvokingUID returns the uid of the user who launched the process.
// Under sudo, this is SUDO_USER's uid; otherwise the current uid.
// Used for per-user cache paths that must be stable across sudo and
// non-sudo invocations of the same command.
func InvokingUID() int {
	if uid, _, ok := InvokingUserIDs(); ok {
		return uid
	}
	return os.Getuid()
}

// LoadConfig reads config from multiple locations and layers them:
//
//  1. $BHATTI_CONFIG (explicit path — used alone if set)
//  2. /etc/bhatti/config.yaml (server config — engine, listen, data_dir)
//  3. ~/.bhatti/config.yaml (client config — api_url, auth_token)
//
// On a server machine, both /etc/bhatti/config.yaml and ~/.bhatti/config.yaml
// may exist. The server config provides engine settings, the user config
// provides client credentials. Fields from the user config only fill in
// values that are empty after loading the server config — they never
// override server settings.
//
// For migration: if /var/lib/bhatti/config.yaml exists and nothing above
// matched, it is loaded as a deprecated fallback with a stderr warning.
//
// Returns sensible defaults if no config file is found.
func LoadConfig() (*Config, error) {
	dir := DefaultDataDir()
	cfg := &Config{
		Engine:  "krucible",
		DataDir: dir,
	}

	// If an explicit config is set, use it alone (no layering).
	if envPath := os.Getenv("BHATTI_CONFIG"); envPath != "" {
		data, err := os.ReadFile(envPath)
		if err != nil {
			return nil, fmt.Errorf("read config %s: %w", envPath, err)
		}
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", envPath, err)
		}
		cfg.ConfigPath = envPath
		cfg.ConfigPaths = []string{envPath}
	} else if err := loadLayeredConfig(cfg, "/etc/bhatti/config.yaml", "/var/lib/bhatti/config.yaml", filepath.Join(dir, "config.yaml")); err != nil {
		return nil, err
	}
	if cfg.DataDir == "" {
		cfg.DataDir = dir
	}
	if cfg.Instance != "" && !IsEntityName(cfg.Instance) {
		return nil, fmt.Errorf("invalid instance name %q in %s", cfg.Instance, cfg.ConfigPath)
	}
	return cfg, nil
}

func loadLayeredConfig(cfg *Config, systemPath, deprecatedPath, userPath string) error {
	// The first server config wins; user config only provides CLI credentials.
	if data, err := os.ReadFile(systemPath); err == nil {
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return fmt.Errorf("parse config %s: %w", systemPath, err)
		}
		cfg.ConfigPath = systemPath
		cfg.ConfigPaths = append(cfg.ConfigPaths, systemPath)
	} else if data, err := os.ReadFile(deprecatedPath); err == nil {
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return fmt.Errorf("parse config %s: %w", deprecatedPath, err)
		}
		cfg.ConfigPath = deprecatedPath
		cfg.ConfigPaths = append(cfg.ConfigPaths, deprecatedPath)
		fmt.Fprintf(os.Stderr, "⚠ config loaded from deprecated location %s\n  move to %s\n\n", deprecatedPath, systemPath)
	}

	if data, err := os.ReadFile(userPath); err == nil {
		// Protect even a malformed credentials file: the daemon opened it.
		cfg.ConfigPaths = append(cfg.ConfigPaths, userPath)
		var userCfg Config
		if err := yaml.Unmarshal(data, &userCfg); err != nil {
			return fmt.Errorf("parse config %s: %w", userPath, err)
		}
		if cfg.APIURL == "" {
			cfg.APIURL = userCfg.APIURL
		}
		if cfg.AuthToken == "" {
			cfg.AuthToken = userCfg.AuthToken
		}
		if cfg.ConfigPath == "" {
			cfg.ConfigPath = userPath
			cfg.Cluster = userCfg.Cluster
		}
	}
	return nil
}

// EnsureKeypair generates an ed25519 SSH keypair in DataDir if missing.
// Returns the path to the private key.
func EnsureKeypair(dataDir string) (string, error) {
	privPath := filepath.Join(dataDir, "id_ed25519")
	pubPath := privPath + ".pub"

	if _, err := os.Stat(privPath); err == nil {
		return privPath, nil
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", fmt.Errorf("generate keypair: %w", err)
	}

	// Write private key in PEM format
	privBytes, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return "", fmt.Errorf("marshal private key: %w", err)
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return "", err
	}
	if err := os.WriteFile(privPath, pem.EncodeToMemory(privBytes), 0600); err != nil {
		return "", err
	}

	// Write public key in authorized_keys format
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(pubPath, ssh.MarshalAuthorizedKey(sshPub), 0644); err != nil {
		return "", err
	}

	return privPath, nil
}
