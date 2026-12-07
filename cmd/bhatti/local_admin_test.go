package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/server"
	"github.com/sahil-shubham/bhatti/pkg/store"
	"github.com/spf13/cobra"
)

func TestLocalAdminCLIRefusesMissingFallbackDB(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SUDO_USER", "")
	t.Setenv("BHATTI_CONFIG", "")
	dir := pkg.DefaultDataDir()
	// On a configured laptop this directory already exists for the CLI token.
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	target := newLocalAdminTarget(&pkg.Config{DataDir: dir, ConfigPath: filepath.Join(dir, "config.yaml")}, "")
	err := target.call(t.Context(), http.MethodGet, "/_local/users", nil, nil, func(a server.LocalAdmin) error {
		_, err := a.ListUsers(t.Context(), false)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "run this command on the bhatti server with sudo") {
		t.Fatalf("missing local DB: got %v, want a sudo-on-server diagnostic", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed list must not create a DB: stat returned %v", err)
	}
}

func TestLocalAdminCLIFreshServerBootstrap(t *testing.T) {
	for _, explicitDir := range []bool{false, true} {
		name := "server config"
		if explicitDir {
			name = "data-dir flag"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(t.TempDir(), "config.yaml")
			configDir := dir
			if explicitDir {
				configDir = t.TempDir()
			}
			if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("data_dir: %q\n", configDir)), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BHATTI_CONFIG", cfgPath)
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			cmd.Flags().String("name", "admin", "")
			cmd.Flags().Int("max-sandboxes", 50, "")
			cmd.Flags().Int("max-cpus", 4, "")
			cmd.Flags().Int("max-memory", 4096, "")
			if explicitDir {
				cmd.Flags().String("data-dir", dir, "")
			}
			var err error
			out := captureStdout(t, func() { err = userCreateCmd.RunE(cmd, nil) })
			if err != nil {
				t.Fatal(err)
			}
			// The installer extracts the last field on the API key line.
			keyLine := regexp.MustCompile(`(?m)^  API key:  (bht_[0-9a-f]{64})$`).FindStringSubmatch(out)
			if keyLine == nil {
				t.Fatal("user create did not print the installer-compatible API key line")
			}
			dbPath := filepath.Join(dir, "state.db")
			if _, err := os.Stat(dbPath); err != nil {
				t.Fatal(err)
			}
			st, err := store.New(t.Context(), dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			hash := sha256.Sum256([]byte(keyLine[1]))
			u, err := st.GetUserByKeyHash(t.Context(), hex.EncodeToString(hash[:]))
			if err != nil || u.Name != "admin" || u.MaxSandboxes != 50 || u.SubnetIndex != 1 {
				t.Fatalf("installer key did not authenticate the bootstrapped admin: %v, %v", u, err)
			}
		})
	}
}

func TestUserCLIJSONLifecycle(t *testing.T) {
	dir := t.TempDir()
	cliEndpointFixture(t, fmt.Sprintf("data_dir: %q\n", dir))
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.Flags().Bool("json", true, "")
	cmd.Flags().Bool("yes", true, "")
	cmd.Flags().String("name", "alice", "")
	cmd.Flags().Int("max-sandboxes", 5, "")
	cmd.Flags().Int("max-cpus", 4, "")
	cmd.Flags().Int("max-memory", 4096, "")

	run := func(command *cobra.Command, result any, args ...string) string {
		t.Helper()
		var err error
		out := captureStdout(t, func() { err = command.RunE(cmd, args) })
		if err != nil {
			t.Fatalf("user %s: %v", command.Name(), err)
		}
		if err := json.Unmarshal([]byte(out), result); err != nil {
			t.Fatalf("user %s --json did not return valid JSON: %v", command.Name(), err)
		}
		return out
	}
	type credential struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		SubnetIndex int    `json:"subnet_index"`
		APIKey      string `json:"api_key"`
	}
	keyPattern := regexp.MustCompile(`^bht_[0-9a-f]{64}$`)
	var created credential
	out := run(userCreateCmd, &created)
	if created.ID == "" || created.Name != "alice" || created.SubnetIndex < 1 ||
		!keyPattern.MatchString(created.APIKey) || strings.Count(out, created.APIKey) != 1 {
		t.Fatal("user create --json must identify the new user and disclose one API key")
	}

	update, _, err := userCmd.Find([]string{"update"})
	if err != nil || update == userCmd {
		t.Fatalf("user update is not available: %v", err)
	}
	patch := &cobra.Command{}
	patch.SetContext(t.Context())
	patch.Flags().AddFlagSet(update.Flags())
	// Cobra merges the root's persistent flags into update's set once any test executes it.
	if patch.Flags().Lookup("json") == nil {
		patch.Flags().Bool("json", true, "")
	} else {
		setCLIFlagForTest(t, patch, "json", "true")
	}
	for flag, value := range map[string]string{
		"max-sandboxes": "24", "max-volume-storage": "32768", "max-images": "32", "max-snapshots": "12",
	} {
		setCLIFlagForTest(t, patch, flag, value)
	}
	var updated store.User
	out = captureStdout(t, func() { err = update.RunE(patch, []string{"alice"}) })
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &updated); err != nil || updated.ID != created.ID ||
		updated.MaxSandboxes != 24 || updated.MaxCPUsPerSandbox != 4 || updated.MaxMemoryMBPerSandbox != 4096 ||
		updated.MaxVolumeStorageMB != 32768 || updated.MaxImages != 32 || updated.MaxSnapshots != 12 ||
		strings.Contains(out, `"api_key"`) || strings.Contains(out, created.APIKey) {
		t.Fatalf("user update --json returned the wrong limits or exposed the key: %s (%v)", out, err)
	}

	var users []store.User
	out = run(userListCmd, &users)
	if len(users) != 1 || users[0] != updated ||
		strings.Contains(out, `"api_key"`) || strings.Contains(out, created.APIKey) {
		t.Fatal("user list --json must include the new user without its API key")
	}
	if err := cmd.Flags().Set("json", "false"); err != nil {
		t.Fatal(err)
	}
	out = captureStdout(t, func() { err = userListCmd.RunE(cmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	wantRow := fmt.Sprintf("%s alice 0/24 4 4096 %d 32768 32 12", created.ID, created.SubnetIndex)
	if len(lines) != 2 || strings.Join(strings.Fields(lines[1]), " ") != wantRow {
		t.Fatalf("user list omitted the new limits:\n%s", out)
	}
	if err := cmd.Flags().Set("json", "true"); err != nil {
		t.Fatal(err)
	}

	// The stopped-daemon path must refuse the same DB once it belongs
	// to a cluster.
	marker := clusterStatePath(dir)
	if err := os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := update.RunE(patch, []string{"alice"}); err == nil || !strings.Contains(err.Error(), "offline admin is disabled") {
		t.Fatalf("update with daemon stopped and cluster state present = %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	var rotated credential
	out = run(userRotateKeyCmd, &rotated, "alice")
	if rotated.ID != created.ID || rotated.Name != created.Name || rotated.SubnetIndex != created.SubnetIndex ||
		!keyPattern.MatchString(rotated.APIKey) || rotated.APIKey == created.APIKey ||
		strings.Count(out, rotated.APIKey) != 1 || strings.Contains(out, created.APIKey) {
		t.Fatal("user rotate-key --json must disclose only the replacement API key")
	}

	var deleted struct {
		Status string `json:"status"`
	}
	run(userDeleteCmd, &deleted, "alice")
	if deleted.Status != "deleted" {
		t.Fatalf("user delete --json status = %q, want deleted", deleted.Status)
	}
	run(userListCmd, &users)
	if len(users) != 0 {
		t.Fatal("deleted user was still listed")
	}
}

func TestLocalAdminCLIUsesLockedDaemon(t *testing.T) {
	dir := shortSocketDir(t)
	lock, err := lockDataDir(dir, syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if extra, err := lockDataDir(dir, syscall.LOCK_EX); !errors.Is(err, errDataDirLocked) {
		if extra != nil {
			extra.Close()
		}
		t.Fatalf("second daemon lock: %v, want data directory already locked", err)
	}
	socket := filepath.Join(dir, "custom.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/_local/users" || r.Header.Get("Authorization") != "" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"users":[{"id":"usr_daemon","name":"daemon"}]}`)
	})}
	go s.Serve(ln)
	defer s.Close()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("data_dir: %q\napi_socket: %q\n", dir, socket)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BHATTI_CONFIG", cfgPath)
	t.Setenv("BHATTI_URL", "https://example.invalid")
	t.Setenv("BHATTI_TOKEN", "must-not-send")
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.Flags().Bool("json", true, "")
	prevURL, prevToken, prevSocket := apiURL, apiToken, unixSocketPath
	defer func() { apiURL, apiToken, unixSocketPath = prevURL, prevToken, prevSocket }()
	if err := loadConfig(cmd); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() { err = userListCmd.RunE(cmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	var users []store.User
	if err := json.Unmarshal([]byte(out), &users); err != nil || len(users) != 1 || users[0].ID != "usr_daemon" {
		t.Fatalf("user list --json should print the daemon's users as an array: %q (%v)", out, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("live-daemon command opened a local DB: stat returned %v", err)
	}
}
