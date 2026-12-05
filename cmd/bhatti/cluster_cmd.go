package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/cluster"
	"github.com/sahil-shubham/bhatti/pkg/cluster/transport"
	"github.com/sahil-shubham/bhatti/pkg/server"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

const localClusterPath = "/_local/cluster"

func init() {
	parent := &cobra.Command{Use: "cluster", Short: "Manage a bhatti cluster", GroupID: "admin"}
	initCmd := &cobra.Command{
		Use: "init", Short: "Convert the local standalone daemon into the first cluster member",
		Args: cobra.NoArgs, RunE: initClusterCmd,
	}
	initCmd.Flags().String("listen", "", "Raft TLS listen address (default :7443, or the advertised port)")
	initCmd.Flags().String("advertise", "", "Reachable host:port (default local node name and listen port)")
	initCmd.Flags().Int("max-voters", 3, "Maximum Raft voters (3 or 5)")
	joinCmd := &cobra.Command{
		Use: "join <addr>", Short: "Enroll an empty node in an existing cluster", Args: exactArgs(1),
		RunE: joinClusterCmd,
	}
	joinCmd.Flags().String("token", "", "One-time join token")
	_ = joinCmd.MarkFlagRequired("token")
	joinCmd.Flags().String("listen", "", "Raft TLS listen address (default :7443, or the advertised port)")
	joinCmd.Flags().String("advertise", "", "Reachable host:port (default local node name and listen port)")
	joinCmd.Flags().Bool("witness", false, "Join as a witness without an engine or cluster private keys")

	tokenCmd := &cobra.Command{Use: "token", Short: "Manage one-time enrollment tokens"}
	createTokenCmd := &cobra.Command{
		Use: "create", Short: "Print a one-time join token", Args: cobra.NoArgs, RunE: createClusterTokenCmd,
	}
	createTokenCmd.Flags().Bool("witness", false, "Create a token for a witness")
	createTokenCmd.Flags().Duration("ttl", time.Hour, "Token lifetime")
	tokenCmd.AddCommand(createTokenCmd)
	listCmd := &cobra.Command{
		Use: "ls", Short: "List cluster members and their replication status", Args: cobra.NoArgs, RunE: listClusterCmd,
	}
	cordon := clusterOperation("cordon", "Stop new placements on a member", exactArgs(1))
	uncordon := clusterOperation("uncordon", "Allow new placements on a member", exactArgs(1))
	transfer := clusterOperation("transfer-leader", "Transfer Raft leadership to another voter", cobra.MaximumNArgs(1))
	transfer.Use = "transfer-leader [<name>]"
	remove := clusterOperation("remove", "Remove a node from cluster membership", exactArgs(1))
	remove.Flags().BoolP("yes", "y", false, "Skip confirmation")
	parent.AddCommand(initCmd, joinCmd, tokenCmd, listCmd, cordon, uncordon, transfer, remove, newClusterRecoverCmd())
	rootCmd.AddCommand(parent)
}

func clusterAdminCall(cmd *cobra.Command, method, op, name string, body, result any) error {
	if os.Geteuid() != 0 {
		return errors.New("run cluster commands on the server with sudo")
	}
	cfg, err := pkg.LoadConfig()
	if err != nil {
		return err
	}
	override, _ := cmd.Flags().GetString("data-dir")
	target := newLocalAdminTarget(cfg, override)
	q := make(url.Values)
	if op != "" {
		q.Set("op", op)
	}
	if name != "" {
		q.Set("name", name)
	}
	path := localClusterPath
	if len(q) != 0 {
		path += "?" + q.Encode()
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), clusterAdminTimeout)
	defer cancel()
	return unixAdminJSON(ctx, target.socket, method, path, body, result)
}

func initClusterCmd(cmd *cobra.Command, _ []string) error {
	listen, _ := cmd.Flags().GetString("listen")
	advertise, _ := cmd.Flags().GetString("advertise")
	maxVoters, _ := cmd.Flags().GetInt("max-voters")
	cfg := pkg.ClusterConfig{Listen: listen, Advertise: advertise, Role: "member", MaxVoters: maxVoters}
	if err := clusterAdminCall(cmd, http.MethodPost, "init", "", cfg, nil); err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), "Cluster initialized. Restart the bhatti daemon once to bootstrap Raft.")
	return nil
}

func clusterRole(cmd *cobra.Command) string {
	if witness, _ := cmd.Flags().GetBool("witness"); witness {
		return "witness"
	}
	return "member"
}

func createClusterTokenCmd(cmd *cobra.Command, _ []string) error {
	ttl, _ := cmd.Flags().GetDuration("ttl")
	var res server.LocalClusterToken
	if err := clusterAdminCall(cmd, http.MethodPost, "token", "", server.LocalClusterTokenRequest{Role: clusterRole(cmd), TTL: ttl}, &res); err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), res.Token)
	return nil
}

func joinClusterCmd(cmd *cobra.Command, args []string) error {
	if os.Geteuid() != 0 {
		return errors.New("run cluster join on the joining server with sudo")
	}
	cfg, err := pkg.LoadConfig()
	if err != nil {
		return err
	}
	if override, _ := cmd.Flags().GetString("data-dir"); override != "" && filepath.Clean(override) != filepath.Clean(cfg.DataDir) {
		return errors.New("cluster join writes the daemon configuration; select it with BHATTI_CONFIG instead of --data-dir")
	}
	var settings pkg.ClusterConfig
	if cfg.Cluster != nil {
		settings = *cfg.Cluster
	}
	if listen, _ := cmd.Flags().GetString("listen"); listen != "" {
		settings.Listen = listen
	}
	if advertise, _ := cmd.Flags().GetString("advertise"); advertise != "" {
		settings.Advertise = advertise
	}
	settings.Role = clusterRole(cmd)
	token, _ := cmd.Flags().GetString("token")
	if err := enrollClusterNode(cmd.Context(), cfg, settings, args[0], token); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Joined as a %s. Start or restart the bhatti daemon to install the cluster snapshot.\n", settings.Role)
	return nil
}

func enrollClusterNode(ctx context.Context, cfg *pkg.Config, cc pkg.ClusterConfig, addr, token string) error {
	if err := os.MkdirAll(cfg.DataDir, 0700); err != nil {
		return err
	}
	lock, err := lockDataDir(cfg.DataDir, syscall.LOCK_EX)
	if err != nil {
		if errors.Is(err, errDataDirLocked) {
			return fmt.Errorf("stop the bhatti daemon on the joining node first: %w", err)
		}
		return err
	}
	defer lock.Close()
	clusterDir := filepath.Join(cfg.DataDir, "cluster")
	if _, err := os.Lstat(clusterDir); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		return fmt.Errorf("%s already has cluster state; use a fresh data directory for a new join", cfg.DataDir)
	}
	if err := checkJoinData(ctx, cfg.DataDir); err != nil {
		return err
	}
	if cc.Role == "witness" {
		if err := requireWitnessWithoutKeys(filepath.Join(cfg.DataDir, "age.key")); err != nil {
			return err
		}
	}
	name, err := cfg.ResolveNodeName()
	if err != nil {
		return err
	}
	if err := cc.Normalize(name); err != nil {
		return err
	}
	configPath, staged, err := stageClusterConfig(cfg, cc)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(staged) }()
	key, csr, err := transport.NewNodeKey(name)
	if err != nil {
		return err
	}
	var build store.Store
	res, err := cluster.RequestJoin(ctx, addr, token, cluster.JoinRequest{
		CSR: csr, Name: name, Advertise: cc.Advertise, Role: cc.Role, Version: version,
		CommandVersions: build.MaxCommandVersions(), SchemaVersion: build.SchemaVersion(),
	})
	if err != nil {
		return err
	}
	if cc.MaxVoters != res.MaxVoters {
		_ = os.Remove(staged)
		cc.MaxVoters = res.MaxVoters
		if err := cc.Normalize(name); err != nil {
			return err
		}
		configPath, staged, err = stageClusterConfig(cfg, cc)
		if err != nil {
			return err
		}
	}
	id := clusterIdentity{ID: res.ClusterID, Name: name, Role: cc.Role, SeedThrough: res.AppliedIndex}
	for _, m := range res.Members {
		if m.Name != name {
			id.Seeds = append(id.Seeds, m.Name)
		}
	}
	keys := clusterKeys{caCert: res.CACert, caKey: res.CAKey, nodeCert: res.NodeCert, nodeKey: key, ageKey: res.AgeKey}
	if err := publishCluster(cfg.DataDir, configPath, staged, id, keys); err != nil {
		return fmt.Errorf("write local enrollment: %w; if retrying from a fresh data directory, remove %s from the cluster first", err, name)
	}
	return nil
}

func checkJoinData(ctx context.Context, dataDir string) error {
	path := filepath.Join(dataDir, "state.db")
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	st, err := store.New(ctx, path)
	if err != nil {
		return err
	}
	defer st.Close()
	occupied, err := st.HasJoinResources(ctx)
	if err != nil {
		return err
	}
	if occupied {
		return fmt.Errorf("%s contains local sandboxes, volumes, snapshots or images; join requires an empty node. Stop the daemon, back up and move the existing data directory aside (do not delete live guest files), or configure a fresh data_dir", dataDir)
	}
	return nil
}

func listClusterCmd(cmd *cobra.Command, _ []string) error {
	var members []cluster.MemberStatus
	if err := clusterAdminCall(cmd, http.MethodGet, "", "", nil, &members); err != nil {
		return err
	}
	if isJSON(cmd) {
		outputJSON(members)
		return nil
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tROLE\tADDRESS\tRAFT\tLEADER\tAPPLIED\tLAG\tLAST CONTACT\tVERSION\tCORDONED\tDOWN\tPUBLIC FENCED")
	for _, m := range members {
		lastContact := "-"
		if !m.LastContact.IsZero() {
			lastContact = m.LastContact.UTC().Format(time.RFC3339)
		}
		suffrage := m.Suffrage
		if suffrage == "nonvoter" {
			suffrage = "non-voter"
		}
		fenced := "-"
		if m.PublicFenced != nil {
			fenced = strconv.FormatBool(*m.PublicFenced)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%t\t%s\t%s\t%s\t%s\t%t\t%t\t%s\n", m.Name, m.Role, m.Address, suffrage,
			m.Leader, clusterIndexText(m.AppliedIndex), clusterIndexText(m.Lag), lastContact, m.Version, m.Cordoned, m.Down, fenced)
	}
	return w.Flush()
}

func clusterIndexText(index *uint64) string {
	if index == nil {
		return "-"
	}
	return strconv.FormatUint(*index, 10)
}

func clusterOperation(op, short string, args cobra.PositionalArgs) *cobra.Command {
	return &cobra.Command{
		Use: op + " <name>", Short: short, Args: args,
		RunE: func(cmd *cobra.Command, args []string) error {
			var name string
			if len(args) != 0 {
				name = args[0]
			}
			if op == "remove" {
				if !confirmAction(cmd, fmt.Sprintf("Remove cluster node %q?", name)) {
					return errAborted
				}
				var res server.LocalClusterRemoval
				if err := clusterAdminCall(cmd, http.MethodPost, op, name, nil, &res); err != nil {
					return err
				}
				if res.Warning != "" {
					fmt.Fprintln(cmd.ErrOrStderr(), "Warning:", res.Warning)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "Removed %s from the cluster. Stop its daemon before reusing the host.\n", name)
				return nil
			}
			return clusterAdminCall(cmd, http.MethodPost, op, name, nil, nil)
		},
	}
}
