// Package cluster runs the replicated state machine for a bhatti cluster.
package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	boltdb "github.com/hashicorp/raft-boltdb/v2"
	"go.etcd.io/bbolt"
)

const (
	raftALPN = "bhatti-raft"
	rpcALPN  = "bhatti-rpc"

	memberRole  = "member"
	witnessRole = "witness"

	rpcTimeout = 10 * time.Second
	// leaderWait bounds how long a request waits for an election to settle before it is refused; a few election
	// timeouts, short enough that a partitioned member answers promptly.
	leaderWait         = 3 * time.Second
	leaderPollInterval = 25 * time.Millisecond
)

// ErrNoQuorum means the operation could not be confirmed by a leader with a
// quorum. For writes it does not say whether the command committed.
var ErrNoQuorum = errors.New("cluster: no confirmed leader quorum")

// ErrVoterLimit means the requested operation would exceed the voter limit.
var ErrVoterLimit = errors.New("cluster: voter limit reached")

type StateMachine interface {
	ApplyCommand(ctx context.Context, index uint64, data []byte) []byte
	AppliedIndex(ctx context.Context) (uint64, error)
	WriteSnapshot(ctx context.Context, w io.Writer) error
	RestoreSnapshot(ctx context.Context, r io.Reader) error
}

// Mux is the part of the cluster transport used by the Raft node. The owner
// of the mux remains responsible for the shared listener and other protocols.
type Mux interface {
	Listener(alpn string) net.Listener
	Dial(ctx context.Context, addr, alpn string) (net.Conn, error)
}

type NodeConfig struct {
	Name, DataDir, Advertise string
	Role                     string // "member" (default) or "witness"
	Mux                      Mux
	SM                       StateMachine
	Bootstrap                bool // on a fresh member, seed a one-voter cluster from SM
	MaxVoters                int  // 0 defaults to 3; otherwise 3 or 5
}

type Node struct {
	id        raft.ServerID
	role      string
	maxVoters int
	raft      *raft.Raft
	fsm       *replicaFSM
	logs      *boltdb.BoltStore
	transport *raftTransport
	mux       Mux
	rpc       net.Listener

	ctx    context.Context
	cancel context.CancelFunc
	loops  sync.WaitGroup

	// Raft futures don't all support cancellation. A request can stop waiting
	// at its deadline, but Shutdown must drain futures before stopping Raft.
	opsMu sync.Mutex
	ops   sync.WaitGroup

	membershipMu sync.Mutex
	health       nodeHealth
	shutdownOnce sync.Once
	shutdownErr  error
}

func Start(cfg NodeConfig) (*Node, error) {
	return start(cfg, defaultRaftConfig(cfg.Name))
}

func defaultRaftConfig(name string) *raft.Config {
	rc := raft.DefaultConfig()
	rc.LogLevel = "WARN"
	rc.LogOutput = raftLog(name)
	return rc
}

func openRaftStores(dir string, logOutput io.Writer) (*boltdb.BoltStore, *raft.FileSnapshotStore, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, nil, fmt.Errorf("create raft directory: %w", err)
	}
	logs, err := boltdb.New(boltdb.Options{
		Path:        filepath.Join(dir, "raft.db"),
		BoltOptions: &bbolt.Options{Timeout: time.Second},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("open raft database: %w", err)
	}
	snapshots, err := raft.NewFileSnapshotStore(dir, 2, logOutput)
	if err != nil {
		_ = logs.Close()
		return nil, nil, fmt.Errorf("open raft snapshot store: %w", err)
	}
	return logs, snapshots, nil
}

func start(cfg NodeConfig, rc *raft.Config) (*Node, error) {
	if cfg.Name == "" || cfg.DataDir == "" || cfg.Advertise == "" || cfg.Mux == nil || cfg.SM == nil {
		return nil, errors.New("cluster: name, data directory, advertise address, mux and state machine are required")
	}
	if cfg.Role == "" {
		cfg.Role = memberRole
	}
	if cfg.Role != memberRole && cfg.Role != witnessRole {
		return nil, fmt.Errorf("cluster: invalid role %q", cfg.Role)
	}
	if cfg.Bootstrap && cfg.Role != memberRole {
		return nil, errors.New("cluster: only a member can bootstrap")
	}
	if cfg.MaxVoters == 0 {
		cfg.MaxVoters = 3
	}
	if cfg.MaxVoters != 3 && cfg.MaxVoters != 5 {
		return nil, errors.New("cluster: max voters must be 3 or 5")
	}

	dir := filepath.Join(cfg.DataDir, "cluster", "raft")
	logs, snapshots, err := openRaftStores(dir, rc.LogOutput)
	if err != nil {
		return nil, err
	}
	owned := false
	defer func() {
		if !owned {
			_ = logs.Close()
		}
	}()
	fsm, err := openFSM(cfg.SM, dir, logs, snapshots)
	if err != nil {
		return nil, err
	}

	rc.LocalID = raft.ServerID(cfg.Name)
	rc.NoSnapshotRestoreOnStart = true
	// Removing ourselves leaves Raft running until the daemon closes the node.
	// Otherwise it could exit without completing concurrent API futures.
	rc.ShutdownOnRemove = false
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		if !owned {
			cancel()
		}
	}()
	ln := cfg.Mux.Listener(raftALPN)
	if ln == nil {
		return nil, errors.New("cluster: mux missing raft listener")
	}
	layer := &streamLayer{
		Listener: ln, mux: cfg.Mux, ctx: ctx, advertise: cfg.Advertise,
		conns: make(map[*raftConn]struct{}),
	}
	trans := &raftTransport{
		NetworkTransport: raft.NewNetworkTransport(layer, 3, 2*time.Second, rc.LogOutput),
		contacts:         make(map[raft.ServerID]peerContact),
	}
	defer func() {
		if !owned {
			_ = trans.Close()
		}
	}()
	rpc := cfg.Mux.Listener(rpcALPN)
	if rpc == nil {
		return nil, errors.New("cluster: mux missing rpc listener")
	}
	defer func() {
		if !owned {
			_ = rpc.Close()
		}
	}()
	seed, err := readStableUint(logs, seededKey)
	if err != nil {
		return nil, fmt.Errorf("read raft seed state: %w", err)
	}
	if seed == seedPending && cfg.Role != memberRole {
		return nil, errors.New("cluster: only a member can finish bootstrapping")
	}
	if cfg.Bootstrap || seed == seedPending {
		exists, err := raft.HasExistingState(logs, logs, snapshots)
		if err != nil {
			return nil, fmt.Errorf("inspect existing raft state: %w", err)
		}
		if !exists {
			if err := logs.SetUint64(seededKey, seedPending); err != nil {
				return nil, fmt.Errorf("record pending bootstrap: %w", err)
			}
			seed = seedPending
			initial := raft.Configuration{Servers: []raft.Server{{ID: rc.LocalID, Address: trans.LocalAddr(), Suffrage: raft.Voter}}}
			if err := raft.BootstrapCluster(rc, logs, logs, snapshots, trans, initial); err != nil {
				return nil, fmt.Errorf("bootstrap raft: %w", err)
			}
		}
	}
	r, err := raft.NewRaft(rc, fsm, logs, logs, snapshots, trans)
	if err != nil {
		return nil, fmt.Errorf("start raft: %w", err)
	}

	n := &Node{
		id: rc.LocalID, role: cfg.Role, maxVoters: cfg.MaxVoters,
		raft: r, fsm: fsm, logs: logs, transport: trans, mux: cfg.Mux, rpc: rpc,
		ctx: ctx, cancel: cancel,
	}
	owned = true
	if seed == seedPending {
		if err := n.seedBootstrap(); err != nil {
			return nil, errors.Join(err, n.Shutdown())
		}
	}
	n.loops.Go(n.serveRPC)
	if n.role == witnessRole {
		n.loops.Go(n.yieldLeadership)
	}
	// Shutdown must run outside the FSM goroutine (Raft joins that goroutine).
	go func() {
		select {
		case <-n.fsm.failed:
			_, _, _, err := n.fsm.progress()
			slog.Error("cluster.apply_failed", "node", n.id, "error", err)
			if err := n.Shutdown(); err != nil {
				slog.Error("cluster.shutdown_failed", "node", n.id, "error", err)
			}
		case <-n.ctx.Done():
		}
	}()
	return n, nil
}

func (n *Node) seedBootstrap() error {
	ctx, cancel := context.WithTimeout(n.ctx, rpcTimeout)
	defer cancel()
	for n.raft.State() != raft.Leader {
		select {
		case <-ctx.Done():
			return fmt.Errorf("elect bootstrap member: %w", ctx.Err())
		case <-n.raft.LeaderCh():
		}
	}
	if err := n.Barrier(ctx); err != nil {
		return fmt.Errorf("apply bootstrap configuration: %w", err)
	}
	// Imported rows aren't in the log. Force even the first joiner to
	// install this snapshot instead of catching up by replaying index 1.
	normal := n.raft.ReloadableConfig()
	seeding := normal
	seeding.TrailingLogs = 0
	if err := n.raft.ReloadConfig(seeding); err != nil {
		return err
	}
	snapshotErr := n.raft.Snapshot().Error()
	if err := errors.Join(snapshotErr, n.raft.ReloadConfig(normal)); err != nil {
		return fmt.Errorf("snapshot bootstrap state: %w", err)
	}
	if err := n.logs.SetUint64(seededKey, seedInstalled); err != nil {
		return fmt.Errorf("record completed bootstrap: %w", err)
	}
	return nil
}

func (n *Node) Propose(ctx context.Context, data []byte) ([]byte, error) {
	resp, err := n.route(ctx, rpcRequest{Op: opPropose, Data: data})
	if err != nil {
		return nil, err
	}
	if err := n.WaitApplied(ctx, resp.Index); err != nil {
		return nil, err
	}
	return resp.Result, nil
}

func (n *Node) LeaderCommitIndex(ctx context.Context) (uint64, error) {
	resp, err := n.route(ctx, rpcRequest{Op: opCommitIndex})
	return resp.Index, err
}

func (n *Node) Barrier(ctx context.Context) error {
	index, err := n.LeaderCommitIndex(ctx)
	if err != nil {
		return err
	}
	return n.WaitApplied(ctx, index)
}

func (n *Node) WaitApplied(ctx context.Context, index uint64) error {
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		through, _, changed, err := n.fsm.progress()
		if err != nil {
			return err
		}
		if err := n.checkContext(ctx); err != nil {
			return err
		}
		applied, pending, err := n.appliedThrough(through, min(index, n.raft.AppliedIndex()))
		if err != nil {
			return err
		}
		if applied >= index {
			return nil
		}
		var poll <-chan time.Time
		if !pending {
			// Raft does not dispatch no-ops or notify us when a barrier
			// advances its dispatch index without a state-machine command.
			if ticker == nil {
				ticker = time.NewTicker(10 * time.Millisecond)
			}
			poll = ticker.C
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-n.ctx.Done():
			return n.stopped()
		case <-changed:
		case <-poll:
		}
	}
}

// Raft's AppliedIndex is an enqueue watermark. Only skip entries that don't
// mutate state; commands and configurations must be acknowledged by our FSM.
func (n *Node) appliedThrough(through, dispatched uint64) (index uint64, pending bool, err error) {
	initial := through
	for through < dispatched {
		var entry raft.Log
		err := n.logs.GetLog(through+1, &entry)
		if errors.Is(err, raft.ErrLogNotFound) {
			// Raft only compacts a dispatched prefix after a snapshot of it
			// exists locally or an incoming snapshot has been restored.
			first, err := n.logs.FirstIndex()
			if err != nil {
				return through, false, n.logError(err)
			}
			if first == 0 {
				through = dispatched
				break
			}
			if first <= through+1 {
				return through, false, fmt.Errorf("cluster: missing dispatched raft log at index %d", through+1)
			}
			through = min(dispatched, first-1)
			continue
		}
		if err != nil {
			return through, false, n.logError(err)
		}
		if entry.Type == raft.LogCommand || entry.Type == raft.LogConfiguration {
			pending = true
			break
		}
		through++
	}
	if through > initial {
		n.fsm.advance(through, 0)
	}
	return through, pending, nil
}

func (n *Node) logError(err error) error {
	if n.ctx.Err() != nil {
		return n.stopped()
	}
	return fmt.Errorf("read raft log: %w", err)
}

func (n *Node) checkContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if n.ctx.Err() != nil {
		return n.stopped()
	}
	return nil
}

func (n *Node) stopped() error {
	if _, _, _, err := n.fsm.progress(); err != nil {
		return err
	}
	return raft.ErrRaftShutdown
}

func (n *Node) configuration() raft.Configuration {
	f := n.raft.GetConfiguration()
	// GetConfiguration returns an already resolved copy of Raft's latest view.
	_ = f.Error()
	return f.Configuration()
}

type NodeState struct {
	Name         string        `json:"name"`
	Role         string        `json:"role"`
	IsLeader     bool          `json:"is_leader"`
	Leader       string        `json:"leader"`
	Term         uint64        `json:"term"`
	CommitIndex  uint64        `json:"commit_index"`
	AppliedIndex uint64        `json:"applied_index"`
	Servers      []ServerState `json:"servers"`
}

type ServerState struct {
	Name      string `json:"name"`
	Advertise string `json:"advertise"`
	Suffrage  string `json:"suffrage"`
	// LastContact is what this node has observed, not a cluster-wide opinion.
	LastContact time.Time `json:"last_contact,omitzero"`
}

func (n *Node) State() NodeState {
	_, leader := n.raft.LeaderWithID()
	isLeader := n.raft.State() == raft.Leader
	commit := n.raft.CommitIndex()
	applied, _, _, err := n.fsm.progress()
	if err == nil && n.ctx.Err() == nil {
		applied, _, _ = n.appliedThrough(applied, n.raft.AppliedIndex())
	}
	cfg := n.configuration()
	state := NodeState{
		Name: string(n.id), Role: n.role, IsLeader: isLeader, Leader: string(leader),
		Term: n.raft.CurrentTerm(), CommitIndex: commit, AppliedIndex: applied,
		Servers: make([]ServerState, 0, len(cfg.Servers)),
	}
	for _, server := range cfg.Servers {
		last := n.transport.lastContact(server)
		if !isLeader && server.ID == leader {
			if received := n.raft.LastContact(); received.After(last) {
				last = received
			}
		}
		state.Servers = append(state.Servers, ServerState{
			Name: string(server.ID), Advertise: string(server.Address),
			Suffrage: strings.ToLower(server.Suffrage.String()), LastContact: last,
		})
	}
	return state
}

func (n *Node) Shutdown() error {
	n.shutdownOnce.Do(func() {
		n.opsMu.Lock()
		n.cancel()
		n.opsMu.Unlock()
		err := n.rpc.Close()
		if errors.Is(err, net.ErrClosed) {
			err = nil
		}
		// Closing streams stops replication and breaks any in-flight I/O. Keep
		// Raft alive until requests see their futures resolve on leadership loss.
		_ = n.transport.Close()
		n.ops.Wait()
		n.shutdownErr = errors.Join(err, n.raft.Shutdown().Error())
		n.loops.Wait()
		n.shutdownErr = errors.Join(n.shutdownErr, n.logs.Close())
	})
	return n.shutdownErr
}

type raftLog string

func (l raftLog) Write(p []byte) (int, error) {
	slog.Warn("cluster.raft", "node", string(l), "detail", strings.TrimSpace(string(p)))
	return len(p), nil
}
