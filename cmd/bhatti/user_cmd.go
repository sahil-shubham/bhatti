package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"syscall"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/server"
	"github.com/sahil-shubham/bhatti/pkg/store"
	"github.com/spf13/cobra"
)

var userCmd = &cobra.Command{
	Use:   "user <create|list|update|delete|rotate-key>",
	Short: "Manage users on the server",
	Long:  "Run user management commands on the bhatti server with sudo, not remotely.",
	Example: `  sudo bhatti user create --name alice --max-sandboxes 10
  sudo bhatti user list
  sudo bhatti user update alice --max-sandboxes 20
  sudo bhatti user rotate-key alice
  sudo bhatti user delete alice`,
}

var userCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new user",
	RunE: func(cmd *cobra.Command, args []string) error {
		name, _ := cmd.Flags().GetString("name")
		maxSandboxes, _ := cmd.Flags().GetInt("max-sandboxes")
		maxCPUs, _ := cmd.Flags().GetInt("max-cpus")
		maxMemory, _ := cmd.Flags().GetInt("max-memory")

		if name == "" {
			return fmt.Errorf("--name is required")
		}

		req := server.LocalUserCreate{
			Name:                  name,
			MaxSandboxes:          &maxSandboxes,
			MaxCPUsPerSandbox:     &maxCPUs,
			MaxMemoryMBPerSandbox: &maxMemory,
		}
		var user server.LocalUserCredential
		if err := callLocalAdmin(cmd, http.MethodPost, "/_local/users", req, &user, func(a server.LocalAdmin) error {
			var err error
			user, err = a.CreateUser(cmd.Context(), req)
			return err
		}); err != nil {
			return err
		}
		if isJSON(cmd) {
			outputJSON(user)
			return nil
		}

		fmt.Printf("User created:\n")
		fmt.Printf("  ID:       %s\n", user.ID)
		fmt.Printf("  Name:     %s\n", user.Name)
		fmt.Printf("  Subnet:   %d\n", user.SubnetIndex)
		fmt.Printf("  API key:  %s\n", user.APIKey)
		fmt.Println()
		fmt.Println("This key will not be shown again. Save it now.")
		fmt.Printf("\nQuick start:\n")
		if unixSocketPath != "" {
			fmt.Printf("  # Local API via unix socket: %s\n", unixSocketPath)
		} else {
			fmt.Printf("  export BHATTI_URL=%s\n", apiURL)
		}
		fmt.Printf("  export BHATTI_TOKEN=%s\n", user.APIKey)
		fmt.Printf("  bhatti create --name my-sandbox\n")
		return nil
	},
}

var userListCmd = &cobra.Command{
	Use:   "list",
	Short: "List users",
	RunE: func(cmd *cobra.Command, args []string) error {
		wantJSON := isJSON(cmd)
		path := "/_local/users"
		if !wantJSON {
			path += "?counts=1"
		}
		var list server.LocalUserList
		if err := callLocalAdmin(cmd, http.MethodGet, path, nil, &list, func(a server.LocalAdmin) error {
			var err error
			list, err = a.ListUsers(cmd.Context(), !wantJSON)
			return err
		}); err != nil {
			return err
		}
		if wantJSON {
			outputJSON(list.Users)
		} else {
			fmt.Printf("%-12s %-20s %-12s %-6s %-8s %-8s %-10s %-7s %s\n",
				"ID", "NAME", "SANDBOXES", "CPUS", "MEM_MB", "SUBNET", "VOLUME_MB", "IMAGES", "SNAPSHOTS")
			for i, u := range list.Users {
				fmt.Printf("%-12s %-20s %-12s %-6d %-8d %-8d %-10d %-7d %d\n",
					u.ID, u.Name, fmt.Sprintf("%d/%d", list.SandboxCounts[i], u.MaxSandboxes),
					u.MaxCPUsPerSandbox, u.MaxMemoryMBPerSandbox, u.SubnetIndex,
					u.MaxVolumeStorageMB, u.MaxImages, u.MaxSnapshots)
			}
		}
		return nil
	},
}

var userUpdateCmd = &cobra.Command{
	Use:   "update <name>",
	Short: "Update a user's resource limits",
	Args:  exactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		limit := func(flag string) *int {
			if !cmd.Flags().Changed(flag) {
				return nil
			}
			value, _ := cmd.Flags().GetInt(flag)
			return &value
		}
		req := store.UserLimits{
			MaxSandboxes:          limit("max-sandboxes"),
			MaxCPUsPerSandbox:     limit("max-cpus"),
			MaxMemoryMBPerSandbox: limit("max-memory"),
			MaxVolumeStorageMB:    limit("max-volume-storage"),
			MaxImages:             limit("max-images"),
			MaxSnapshots:          limit("max-snapshots"),
		}
		name := args[0]
		path := "/_local/users?name=" + url.QueryEscape(name)
		var user store.User
		if err := callLocalAdmin(cmd, http.MethodPatch, path, req, &user, func(a server.LocalAdmin) error {
			var err error
			user, err = a.UpdateUserLimits(cmd.Context(), name, req)
			return err
		}); err != nil {
			return err
		}
		if isJSON(cmd) {
			outputJSON(user)
		} else {
			fmt.Printf("updated limits for user %q\n", user.Name)
		}
		return nil
	},
}

var userDeleteCmd = &cobra.Command{
	Use:   "delete <name>",
	Short: "Delete a user",
	Args:  exactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !confirmAction(cmd, fmt.Sprintf("Delete user %q?", args[0])) {
			return errAborted
		}

		name := args[0]
		path := "/_local/users?name=" + url.QueryEscape(name)
		if err := callLocalAdmin(cmd, http.MethodDelete, path, nil, nil, func(a server.LocalAdmin) error {
			return a.DeleteUser(cmd.Context(), name)
		}); err != nil {
			return err
		}
		if isJSON(cmd) {
			outputJSON(map[string]string{"status": "deleted"})
			return nil
		}
		fmt.Printf("deleted user %q\n", args[0])
		return nil
	},
}

var userRotateKeyCmd = &cobra.Command{
	Use:   "rotate-key <name>",
	Short: "Rotate a user's API key",
	Args:  exactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		path := "/_local/user-key?name=" + url.QueryEscape(name)
		var user server.LocalUserCredential
		if err := callLocalAdmin(cmd, http.MethodPost, path, nil, &user, func(a server.LocalAdmin) error {
			var err error
			user, err = a.RotateUserKey(cmd.Context(), name)
			return err
		}); err != nil {
			return err
		}
		if isJSON(cmd) {
			outputJSON(user)
			return nil
		}

		fmt.Printf("API key rotated for %q\n", args[0])
		fmt.Printf("  New key: %s\n", user.APIKey)
		fmt.Println()
		fmt.Println("The old key is immediately invalidated.")
		fmt.Println("This key will not be shown again. Save it now.")
		return nil
	},
}

func init() {
	userCreateCmd.Flags().String("name", "", "User name (required)")
	userCreateCmd.Flags().Int("max-sandboxes", server.DefaultUserMaxSandboxes, "Max sandboxes for this user")
	userCreateCmd.Flags().Int("max-cpus", server.DefaultUserMaxCPUs, "Max CPUs per sandbox")
	userCreateCmd.Flags().Int("max-memory", server.DefaultUserMaxMemoryMB, "Max memory MB per sandbox")

	userUpdateCmd.Flags().Int("max-sandboxes", 0, "Max sandboxes for this user")
	userUpdateCmd.Flags().Int("max-cpus", 0, "Max CPUs per sandbox")
	userUpdateCmd.Flags().Int("max-memory", 0, "Max memory MB per sandbox")
	userUpdateCmd.Flags().Int("max-volume-storage", 0, "Max total persistent volume storage in MB")
	userUpdateCmd.Flags().Int("max-images", 0, "Max custom images for this user")
	userUpdateCmd.Flags().Int("max-snapshots", 0, "Max snapshots for this user")

	userCmd.AddCommand(userCreateCmd)
	userCmd.AddCommand(userListCmd)
	userCmd.AddCommand(userUpdateCmd)
	userDeleteCmd.Flags().BoolP("yes", "y", false, "Skip confirmation")
	userCmd.AddCommand(userDeleteCmd)
	userCmd.AddCommand(userRotateKeyCmd)
}

type localAdminTarget struct {
	dataDir     string
	socket      string
	allowCreate bool
}

func newLocalAdminTarget(cfg *pkg.Config, override string) localAdminTarget {
	dir, socket := cfg.DataDir, cfg.APISocketPath()
	if override != "" {
		dir = override
		// A custom socket in the server config doesn't belong to a different
		// data directory just because both are on the same machine.
		if filepath.Clean(dir) != filepath.Clean(cfg.DataDir) {
			socket = filepath.Join(dir, "api.sock")
		}
	}
	// The installer creates its admin before starting the daemon. Only a
	// server config or an explicit data dir opts into bootstrapping a DB.
	serverConfig := cfg.ConfigPath != "" &&
		(os.Getenv("BHATTI_CONFIG") != "" || cfg.ConfigPath != filepath.Join(pkg.DefaultDataDir(), "config.yaml"))
	return localAdminTarget{dataDir: dir, socket: socket, allowCreate: override != "" || serverConfig}
}

func callLocalAdmin(cmd *cobra.Command, method, path string, body, result any, offline func(server.LocalAdmin) error) error {
	cfg, err := pkg.LoadConfig()
	if err != nil {
		return err
	}
	dir, _ := cmd.Flags().GetString("data-dir")
	return newLocalAdminTarget(cfg, dir).call(cmd.Context(), method, path, body, result, offline)
}

func (a localAdminTarget) call(ctx context.Context, method, path string, body, result any, offline func(server.LocalAdmin) error) error {
	if daemonRunning(a.dataDir) {
		return unixAdminJSON(ctx, a.socket, method, path, body, result)
	}

	// Hold the shared lock across the offline operation to close the race
	// between the daemon probe above and a concurrent startup.
	lock, err := lockDataDir(a.dataDir, syscall.LOCK_SH)
	if errors.Is(err, errDataDirLocked) {
		return unixAdminJSON(ctx, a.socket, method, path, body, result)
	}
	if err != nil {
		return fmt.Errorf("lock data directory %s (run this command on the bhatti server with sudo): %w", a.dataDir, err)
	}
	defer lock.Close()
	if exists, err := clusterStateExists(a.dataDir); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("cluster state in %s: offline admin is disabled; start the bhatti daemon and retry", a.dataDir)
	}
	dbPath := filepath.Join(a.dataDir, "state.db")
	if !a.allowCreate {
		if _, err := os.Stat(dbPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("no bhatti daemon or state database in %s; run this command on the bhatti server with sudo", a.dataDir)
			}
			return err
		}
	}
	st, err := store.New(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("open store %s: %w", dbPath, err)
	}
	defer st.Close()
	return offline(server.LocalAdmin{Store: st, RecordEvent: func(event store.Event) {
		st.InsertEvents(ctx, []store.Event{event})
	}})
}

func unixAdminJSON(ctx context.Context, socket, method, path string, body, result any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://unix"+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// The admin API always targets this machine, regardless of --url or the
	// configured bearer token used for ordinary API calls.
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialUnixSocket(ctx, socket)
		},
	}}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		var failure struct {
			Error string `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&failure); err != nil || failure.Error == "" {
			return fmt.Errorf("local admin API: %s", resp.Status)
		}
		return errors.New(failure.Error)
	}
	if result != nil {
		return json.NewDecoder(resp.Body).Decode(result)
	}
	return nil
}
