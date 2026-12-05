package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/cluster"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

func newClusterRecoverCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use: "recover", Short: "Recover a stopped member as the sole voter after permanent quorum loss",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Geteuid() != 0 {
				return errors.New("run cluster recover on the surviving server with sudo")
			}
			cfg, err := pkg.LoadConfig()
			if err != nil {
				return err
			}
			if override, _ := cmd.Flags().GetString("data-dir"); override != "" {
				cfg.DataDir = override
			}
			return recoverCluster(cmd, cfg)
		},
	}
	cmd.Flags().BoolP("yes", "y", false, "Skip confirmation")
	return cmd
}

func recoverCluster(cmd *cobra.Command, cfg *pkg.Config) error {
	if cfg.Cluster == nil {
		return errors.New("cluster recover requires a clustered data directory")
	}
	if cfg.Cluster.Role == "witness" {
		return errors.New("cannot recover a witness: it has no engine or age key")
	}
	lock, err := lockDataDir(cfg.DataDir, syscall.LOCK_EX)
	if err != nil {
		if errors.Is(err, errDataDirLocked) {
			return fmt.Errorf("stop the bhatti daemon on the recovering node first: %w", err)
		}
		return err
	}
	defer lock.Close()

	if exists, err := clusterStateExists(cfg.DataDir); err != nil {
		return err
	} else if !exists {
		return errors.New("cluster recover requires a clustered data directory")
	}
	name, err := cfg.ResolveNodeName()
	if err != nil {
		return err
	}
	if err := cfg.Cluster.Normalize(name); err != nil {
		return err
	}
	id, _, err := readClusterFiles(cfg, name)
	if err != nil {
		return err
	}
	if id.Bootstrap {
		return errors.New("cluster recover requires a member that has already started Raft")
	}
	path := filepath.Join(cfg.DataDir, "state.db")
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("recover requires the member's replica database: %w", err)
	}
	st, err := store.OpenClustered(cmd.Context(), path)
	if err != nil {
		return err
	}
	defer st.Close()
	members, err := st.ListMembers(cmd.Context())
	if err != nil {
		return err
	}
	if !containsMember(members, name) {
		return errors.New("cluster recover requires a replica that has applied its local member record")
	}

	addr := cfg.Cluster.Advertise
	err = cluster.Recover(cluster.NodeConfig{
		Name: name, DataDir: cfg.DataDir, Advertise: addr, Role: id.Role, SM: st,
	}, func(applied uint64, peers []cluster.ServerState) error {
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "Recover %s (%s) as the sole voter. Local applied index: %d.\n", name, addr, applied)
		fmt.Fprintln(out, "Current Raft configuration to discard:")
		for _, peer := range peers {
			fmt.Fprintf(out, "  %s\t%s\t%s\n", peer.Name, peer.Suffrage, peer.Advertise)
		}
		fmt.Fprintln(out, "Warning: committed entries this replica never received are lost, as are any entries not applied locally. Keep all discarded daemons fenced off; never restart them with their old cluster state.")
		if !confirmAction(cmd, "Rewrite the local Raft configuration?") {
			return errAborted
		}
		// Persist the guard first: a crash after the Raft rewrite must not
		// allow the next startup to delete volumes from the missing tail.
		return writeClusterRecovery(cfg.DataDir, clusterRecoveryPending)
	})
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), "Recovery written. Start the bhatti daemon, then check cluster ls and review cluster.recover.orphan_kept logs before another restart.")
	return nil
}

type clusterRecoveryPhase string

const (
	clusterRecoveryPending clusterRecoveryPhase = "pending\n"
	clusterRecoveryPruned  clusterRecoveryPhase = "members-pruned\n"
)

func clusterRecoveryPath(dataDir string) string {
	return filepath.Join(dataDir, "cluster", "recover")
}

func readClusterRecovery(dataDir string) (clusterRecoveryPhase, error) {
	data, err := os.ReadFile(clusterRecoveryPath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read cluster recovery marker: %w", err)
	}
	phase := clusterRecoveryPhase(data)
	if phase != clusterRecoveryPending && phase != clusterRecoveryPruned {
		return "", errors.New("invalid cluster recovery marker")
	}
	return phase, nil
}

func writeClusterRecovery(dataDir string, phase clusterRecoveryPhase) error {
	if err := writeClusterPrivate(clusterRecoveryPath(dataDir), []byte(phase)); err != nil {
		return fmt.Errorf("write cluster recovery marker: %w", err)
	}
	return nil
}

func pruneRecoveredMembership(parent context.Context, cfg *pkg.Config, id clusterIdentity, n *cluster.Node, st *store.Store) error {
	peers := n.State().Servers
	if len(peers) != 1 || peers[0].Name != id.Name || peers[0].Advertise != cfg.Cluster.Advertise || peers[0].Suffrage != "voter" {
		return errors.New("cluster recovery did not install the local member as sole voter; rerun cluster recover with the daemon stopped")
	}
	ctx, cancel := context.WithTimeout(parent, clusterAdminTimeout)
	defer cancel()
	if err := n.Barrier(ctx); err != nil {
		return fmt.Errorf("wait for recovered Raft quorum: %w", err)
	}
	members, err := st.ListMembers(ctx)
	if err != nil {
		return err
	}
	for _, m := range members {
		// A down row still reserves the name and address. Removing it lets a
		// clean replacement join; absent owners still get unknown/tombstones.
		if m.Name != id.Name {
			if err := st.RemoveMember(ctx, m.Name); err != nil {
				return fmt.Errorf("remove lost member %q: %w", m.Name, err)
			}
		}
	}
	if id.SeedThrough != 0 {
		// Never fall back to trusting the former quorum's join seed list.
		id.Seeds, id.SeedThrough = nil, 0
		if err := writeClusterIdentity(clusterStatePath(cfg.DataDir), id); err != nil {
			return err
		}
	}
	// A crash during storage reconciliation must keep the volume guard but
	// must not prune peers that joined after this recovery was committed.
	return writeClusterRecovery(cfg.DataDir, clusterRecoveryPruned)
}

func clearCompletedClusterRecovery(dataDir string) error {
	phase, err := readClusterRecovery(dataDir)
	if err != nil || phase != clusterRecoveryPruned {
		return err
	}
	path := clusterRecoveryPath(dataDir)
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("clear cluster recovery marker: %w", err)
	}
	return syncClusterDir(filepath.Dir(path))
}
