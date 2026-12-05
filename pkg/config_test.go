package pkg

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestLoadConfigDefaults(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("engine: krucible\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BHATTI_CONFIG", cfgPath)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Engine != "krucible" {
		t.Fatalf("expected krucible, got %s", cfg.Engine)
	}
	if cfg.Listen != "" {
		t.Fatalf("default listen = %q, want empty (socket-only)", cfg.Listen)
	}
	if cfg.APISocketGID != 0 {
		t.Fatalf("default api_socket_gid = %d, want 0 (owner-only)", cfg.APISocketGID)
	}
}

func TestConfigYAMLParsing(t *testing.T) {
	content := []byte("engine: krucible\nlisten: :9090\napi_socket_gid: 123\nauth_token: secret123\n")
	cfg := &Config{}
	if err := yaml.Unmarshal(content, cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Engine != "krucible" || cfg.Listen != ":9090" || cfg.APISocketGID != 123 || cfg.AuthToken != "secret123" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestConfigYAMLOmitsUnsetSocketGID(t *testing.T) {
	data, err := yaml.Marshal(&Config{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "api_socket_gid:") {
		t.Fatalf("unset api_socket_gid should be omitted: %s", data)
	}
}

func TestEnsureKeypair(t *testing.T) {
	dir := t.TempDir()

	// First call generates
	path, err := EnsureKeypair(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("private key not created")
	}
	if _, err := os.Stat(path + ".pub"); err != nil {
		t.Fatal("public key not created")
	}

	// Read private key to verify it's valid PEM
	data, _ := os.ReadFile(path)
	if len(data) == 0 {
		t.Fatal("private key is empty")
	}

	// Second call is idempotent
	path2, err := EnsureKeypair(dir)
	if err != nil {
		t.Fatal(err)
	}
	if path != path2 {
		t.Fatal("paths should match")
	}

	// Verify key content didn't change
	data2, _ := os.ReadFile(path2)
	if string(data) != string(data2) {
		t.Fatal("key should not be regenerated")
	}
}

func TestEnsureKeypairCreatesDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "dir")
	path, err := EnsureKeypair(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("private key not created in nested dir")
	}
}

// TestLoadConfigExplicitPath verifies $BHATTI_CONFIG takes priority.
func TestLoadConfigExplicitPath(t *testing.T) {
	origEnv := os.Getenv("BHATTI_CONFIG")
	t.Cleanup(func() { os.Setenv("BHATTI_CONFIG", origEnv) })

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "custom.yaml")
	os.WriteFile(cfgPath, []byte(
		"listen: :9999\ndata_dir: /tmp/test-bhatti\n"), 0644)

	os.Setenv("BHATTI_CONFIG", cfgPath)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":9999" {
		t.Errorf("listen=%q, want :9999", cfg.Listen)
	}
	if cfg.DataDir != "/tmp/test-bhatti" {
		t.Errorf("data_dir=%q, want /tmp/test-bhatti", cfg.DataDir)
	}
	if cfg.ConfigPath != cfgPath {
		t.Errorf("config_path=%q, want %q", cfg.ConfigPath, cfgPath)
	}
}

// TestLoadConfigDataDirDefault verifies that when a config file has no
// data_dir field, it defaults to ~/.bhatti.
func TestLoadConfigDataDirDefault(t *testing.T) {
	origEnv := os.Getenv("BHATTI_CONFIG")
	t.Cleanup(func() { os.Setenv("BHATTI_CONFIG", origEnv) })

	// Config with no data_dir
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfgPath, []byte(
		"api_url: https://example.com\nauth_token: tok\n"), 0644)

	os.Setenv("BHATTI_CONFIG", cfgPath)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DataDir != DefaultDataDir() {
		t.Errorf("data_dir=%q, want default %q", cfg.DataDir, DefaultDataDir())
	}

	// Config WITH explicit data_dir
	os.WriteFile(cfgPath, []byte(
		"data_dir: /var/lib/bhatti\napi_url: https://example.com\n"), 0644)

	cfg, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DataDir != "/var/lib/bhatti" {
		t.Errorf("data_dir=%q, want /var/lib/bhatti", cfg.DataDir)
	}
}

// TestLoadConfigPathIsSet verifies ConfigPath is populated.
func TestLoadConfigPathIsSet(t *testing.T) {
	origEnv := os.Getenv("BHATTI_CONFIG")
	t.Cleanup(func() { os.Setenv("BHATTI_CONFIG", origEnv) })

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfgPath, []byte("listen: :7777\n"), 0644)

	os.Setenv("BHATTI_CONFIG", cfgPath)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConfigPath != cfgPath {
		t.Errorf("config_path=%q, want %q", cfg.ConfigPath, cfgPath)
	}
}

func TestLoadConfigTracksEveryReadFile(t *testing.T) {
	base := t.TempDir()
	systemPath := filepath.Join(base, "system", "config.yaml")
	userPath := filepath.Join(base, "user", "config.yaml")
	for _, path := range []string{systemPath, userPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(systemPath, []byte("listen: :9090\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userPath, []byte("auth_token: secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{DataDir: filepath.Join(base, "data")}
	if err := loadLayeredConfig(cfg, systemPath, filepath.Join(base, "missing.yaml"), userPath); err != nil {
		t.Fatal(err)
	}
	if cfg.ConfigPath != systemPath || len(cfg.ConfigPaths) != 2 ||
		cfg.ConfigPaths[0] != systemPath || cfg.ConfigPaths[1] != userPath ||
		cfg.AuthToken != "secret" {
		t.Fatalf("loaded paths and credentials = %+v", cfg)
	}
}

func TestLoadConfigRejectsMalformedUserConfig(t *testing.T) {
	base := t.TempDir()
	systemPath := filepath.Join(base, "server.yaml")
	userPath := filepath.Join(base, "user.yaml")
	if err := os.WriteFile(systemPath, []byte("listen: :9090\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userPath, []byte("api_url: [invalid\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{}
	err := loadLayeredConfig(cfg, systemPath, filepath.Join(base, "missing.yaml"), userPath)
	if err == nil || !strings.Contains(err.Error(), userPath) {
		t.Fatalf("malformed user config error = %v, want path-specific parse error", err)
	}
}

func TestLoadConfigExplicitPathTracksOnlyThatFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "daemon.yaml")
	if err := os.WriteFile(file, []byte("listen: :9090\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BHATTI_CONFIG", file)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ConfigPaths) != 1 || cfg.ConfigPaths[0] != file {
		t.Fatalf("explicit config paths = %v, want only %s", cfg.ConfigPaths, file)
	}
}

func TestDefaultDataDirHonorsSudoUser(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SUDO_USER", "")
	if got, want := DefaultDataDir(), filepath.Join(home, ".bhatti"); got != want {
		t.Errorf("no SUDO_USER: DefaultDataDir()=%q, want %q", got, want)
	}
	if _, _, ok := InvokingUserIDs(); ok {
		t.Error("InvokingUserIDs() reported sudo without SUDO_USER")
	}

	check := func(t *testing.T, account *user.User) {
		t.Helper()
		t.Setenv("SUDO_USER", account.Username)
		// sudo can set HOME independently of the invoking account, even
		// when the caller is root. Both helpers should honor that account.
		if got, want := DefaultDataDir(), filepath.Join(account.HomeDir, ".bhatti"); got != want {
			t.Errorf("SUDO_USER=%s: DefaultDataDir()=%q, want %q", account.Username, got, want)
		}
		uid, gid, ok := InvokingUserIDs()
		if !ok || strconv.Itoa(uid) != account.Uid || strconv.Itoa(gid) != account.Gid {
			t.Errorf("SUDO_USER=%s: InvokingUserIDs()=(%d,%d,%v), want (%s,%s,true)",
				account.Username, uid, gid, ok, account.Uid, account.Gid)
		}
	}
	t.Run("root", func(t *testing.T) {
		root, err := user.Lookup("root")
		if err != nil {
			t.Fatal(err)
		}
		check(t, root)
	})
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current.Username != "root" {
		t.Run("current user", func(t *testing.T) { check(t, current) })
	}
}

// TestLoadConfigNoFile verifies defaults when no config exists.
func TestLoadConfigNoFile(t *testing.T) {
	origEnv := os.Getenv("BHATTI_CONFIG")
	t.Cleanup(func() { os.Setenv("BHATTI_CONFIG", origEnv) })

	os.Setenv("BHATTI_CONFIG", "/nonexistent/config.yaml")

	// This will fail the BHATTI_CONFIG candidate, then try /etc/bhatti/
	// and ~/.bhatti/. On a test machine without those, we get defaults.
	// To be deterministic, point to a dir with no config.yaml.
	os.Setenv("BHATTI_CONFIG", "")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConfigPath != "" {
		// May pick up ~/.bhatti/config.yaml if it exists on the dev machine.
		// That's OK — this test just verifies no crash on missing config.
		t.Logf("found config at %s (dev machine has config)", cfg.ConfigPath)
	}
	if cfg.Engine != "krucible" {
		t.Errorf("engine=%q, want krucible", cfg.Engine)
	}
}

func TestConfigCgroupsYAML(t *testing.T) {
	cfg := &Config{}
	if err := yaml.Unmarshal([]byte("cgroups: systemd\n"), cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Cgroups != CgroupsSystemd {
		t.Fatalf("Cgroups = %q, want systemd", cfg.Cgroups)
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	back := &Config{}
	if err := yaml.Unmarshal(out, back); err != nil {
		t.Fatal(err)
	}
	if back.Cgroups != CgroupsSystemd {
		t.Fatalf("round-trip Cgroups = %q, want systemd", back.Cgroups)
	}

	def := &Config{}
	if err := yaml.Unmarshal([]byte("engine: krucible\n"), def); err != nil {
		t.Fatal(err)
	}
	if def.Cgroups != "" {
		t.Fatalf("default Cgroups = %q, want empty", def.Cgroups)
	}
	data, _ := yaml.Marshal(&Config{})
	if strings.Contains(string(data), "cgroups") {
		t.Fatalf("unset cgroups should be omitted:\n%s", data)
	}
}

func TestCgroupsModeValidate(t *testing.T) {
	for _, tc := range []struct {
		mode CgroupsMode
		ok   bool
	}{
		{"", true}, {"auto", true}, {"systemd", true}, {"none", true},
		{"Systemd", false}, {"cgroup", false}, {"yes", false},
	} {
		err := tc.mode.Validate()
		if (err == nil) != tc.ok {
			t.Errorf("Validate(%q) = %v, want ok=%v", tc.mode, err, tc.ok)
		}
		if err != nil && !strings.Contains(err.Error(), "cgroups must be auto, systemd or none") {
			t.Errorf("Validate(%q) error %q doesn't name the key and allowed values", tc.mode, err)
		}
	}
}

// TestRateLimitsValidate: the daemon refuses budgets that could never admit a
// request instead of starting with an API that answers 429 to everything.
func TestRateLimitsValidate(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		ok   bool
	}{
		{"", true},
		{"create: {per_minute: 120}", true},
		{"exec: {per_minute: 0.5, burst: 1}", true},
		{"read: {burst: 0.5}", false},
		{"create: {per_minute: -1}", false},
		{"exec: {per_minute: .inf}", false},
	} {
		var l RateLimits
		if err := yaml.Unmarshal([]byte(tc.yaml), &l); err != nil {
			t.Fatal(err)
		}
		if err := l.Validate(); (err == nil) != tc.ok {
			t.Errorf("%q: Validate() = %v, want ok=%v", tc.yaml, err, tc.ok)
		}
	}
}

// The single-name domain form keeps working and folds into domains; the two
// forms together, or an entry that can't be served, refuse to start.
func TestNormalizeDomains(t *testing.T) {
	for _, tc := range []struct {
		yaml  string
		hosts []string
	}{
		{"", nil},
		{"domain: {api_host: api.a.sh, proxy_zone: a.sh, tls_cert: c, tls_key: k}", []string{"api.a.sh"}},
		{"domains: [{api_host: api.a.sh, proxy_zone: a.sh, tls_cert: c, tls_key: k}, {api_host: api.b.dev, proxy_zone: b.dev, acme_email: x@b.dev}]", []string{"api.a.sh", "api.b.dev"}},
		{"domain: {api_host: api.a.sh, proxy_zone: a.sh, acme_email: x@a.sh}\ndomains: [{api_host: api.b.dev, proxy_zone: b.dev, acme_email: x@b.dev}]", nil},
		{"domains: [{api_host: api.a.sh, tls_cert: c, tls_key: k}]", nil},
		{"domains: [{api_host: api.a.sh, proxy_zone: a.sh, tls_cert: c}]", nil},
		{"domains: [{api_host: api.a.sh, proxy_zone: a.sh}]", nil},
		{"domains: [{api_host: api.a.sh, proxy_zone: a.sh, acme_email: x}, {api_host: api.a.sh, proxy_zone: b.sh, acme_email: x}]", nil},
		{"domains: [{api_host: api.a.sh, proxy_zone: a.sh, acme_email: x}, {api_host: api.b.sh, proxy_zone: a.sh, acme_email: x}]", nil},
	} {
		var c Config
		if err := yaml.Unmarshal([]byte(tc.yaml), &c); err != nil {
			t.Fatal(err)
		}
		err := c.NormalizeDomains()
		ok := tc.yaml == "" || tc.hosts != nil
		if (err == nil) != ok {
			t.Errorf("%q: NormalizeDomains() = %v, want ok=%v", tc.yaml, err, ok)
			continue
		}
		if !ok {
			continue
		}
		var hosts []string
		for _, d := range c.Domains {
			hosts = append(hosts, d.APIHost)
		}
		if c.Domain != nil || strings.Join(hosts, ",") != strings.Join(tc.hosts, ",") {
			t.Errorf("%q: Domain=%v Domains=%v, want domains %v", tc.yaml, c.Domain, hosts, tc.hosts)
		}
	}
}
