package cluster

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/hashicorp/raft"
)

// Recover rewrites an offline member's Raft state as a one-voter cluster.
// The caller must exclude daemon startup for the whole operation, including
// confirm, which receives the durable store index and latest local Raft view.
func Recover(cfg NodeConfig, confirm func(uint64, []ServerState) error) (err error) {
	if cfg.Role != memberRole {
		return errors.New("cluster: only a member can recover")
	}
	dir := filepath.Join(cfg.DataDir, "cluster", "raft")
	if _, err := os.Stat(filepath.Join(dir, "raft.db")); err != nil {
		return fmt.Errorf("recover requires an existing Raft database: %w", err)
	}
	rc := defaultRaftConfig(cfg.Name)
	rc.LocalID = raft.ServerID(cfg.Name)
	rc.NoSnapshotRestoreOnStart = true
	logs, snapshots, err := openRaftStores(dir, rc.LogOutput)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, logs.Close()) }()

	fsm, err := newReplicaFSM(cfg.SM, dir, logs)
	if err != nil {
		return err
	}
	addr, trans := raft.NewInmemTransport(raft.ServerAddress(cfg.Advertise))
	defer trans.Close()
	current, err := raft.GetConfiguration(rc, fsm, logs, logs, snapshots, trans)
	if err != nil {
		return fmt.Errorf("inspect current Raft configuration: %w", err)
	}
	var self bool
	servers := make([]ServerState, 0, len(current.Servers))
	for _, peer := range current.Servers {
		self = self || peer.ID == rc.LocalID
		servers = append(servers, ServerState{
			Name: string(peer.ID), Advertise: string(peer.Address), Suffrage: strings.ToLower(peer.Suffrage.String()),
		})
	}
	if !self {
		return errors.New("cluster: this node is not in the local Raft configuration")
	}
	lastIndex, err := logs.LastIndex()
	if err != nil {
		return fmt.Errorf("read last Raft log index: %w", err)
	}
	if err := confirm(fsm.command, servers); err != nil {
		return err
	}

	// RecoverCluster places the supplied configuration at index 1. The new
	// snapshot must carry that index in its FSM header for later joins.
	fsm.advance(0, 1)
	fsm.lastLog = lastIndex
	recovery := &recoveryFSM{replicaFSM: fsm, SnapshotStore: snapshots}
	defer recovery.release()
	configuration := raft.Configuration{Servers: []raft.Server{{ID: rc.LocalID, Address: addr, Suffrage: raft.Voter}}}
	if err := raft.RecoverCluster(rc, recovery, logs, logs, recovery, trans, configuration); err != nil {
		return fmt.Errorf("recover Raft configuration: %w", err)
	}
	return nil
}

// RecoverCluster normally restores a snapshot and implicitly commits every
// received log entry. The durable replica is already the state we want; let
// Raft read its files to choose the new snapshot's index and term, but don't
// roll the replica back or guess which entries beyond applied_index committed.
type recoveryFSM struct {
	*replicaFSM
	raft.SnapshotStore
	snapshot raft.FSMSnapshot
}

func (*recoveryFSM) Apply(*raft.Log) any         { return nil }
func (*recoveryFSM) Restore(io.ReadCloser) error { return nil }

func (r *recoveryFSM) Open(id string) (*raft.SnapshotMeta, io.ReadCloser, error) {
	meta, source, err := r.SnapshotStore.Open(id)
	if err == nil {
		r.lastLog = max(r.lastLog, meta.Index)
	}
	return meta, source, err
}

func (r *recoveryFSM) Snapshot() (raft.FSMSnapshot, error) {
	snapshot, err := r.replicaFSM.Snapshot()
	r.snapshot = snapshot
	return snapshot, err
}

func (r *recoveryFSM) release() {
	// Unlike the online snapshot loop, RecoverCluster never calls Release.
	if r.snapshot != nil {
		r.snapshot.Release()
	}
}
