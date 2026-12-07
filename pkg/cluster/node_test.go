package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
)

func TestRecoverDiscardsEntriesNotDurablyApplied(t *testing.T) {
	c := newTestCluster(t)
	a := c.bootstrap(newTestSM())
	b := c.addNonvoter(a, "b", memberRole)
	c.propose(a, "durable")
	c.catchUp(b)
	term := b.State().Term
	must(t, b.Shutdown())
	b.mux.Close()
	must(t, a.Shutdown())

	// A follower can acknowledge a log entry but lose contact before it
	// learns the commit index. RecoverCluster would normally apply it.
	dir := filepath.Join(b.cfg.DataDir, "cluster", "raft")
	logs, _, err := openRaftStores(dir, io.Discard)
	must(t, err)
	last, err := logs.LastIndex()
	must(t, err)
	must(t, logs.StoreLog(&raft.Log{Index: last + 1, Term: term, Type: raft.LogCommand, Data: []byte("not-applied")}))
	must(t, logs.Close())

	before, err := b.sm.AppliedIndex(c.ctx)
	must(t, err)
	must(t, Recover(b.cfg, func(uint64, []ServerState) error { return nil }))
	after, err := b.sm.AppliedIndex(c.ctx)
	must(t, err)
	if after != before || b.sm.value("durable") != 1 || b.sm.value("not-applied") != 0 {
		t.Fatalf("recover changed the durable state: index was %d, now %d", before, after)
	}
	recovered := c.start(b.cfg, b.sm)
	c.leader(recovered)
	c.propose(recovered, "after")
	if b.sm.value("not-applied") != 0 {
		t.Fatal("restarting the recovered node replayed an unapplied entry")
	}
}

func TestProposeFromLeaderAndFollower(t *testing.T) {
	c := newTestCluster(t)
	a, b, _ := c.voters()
	c.propose(a, "leader")
	c.propose(b, "follower")
	if got := b.sm.value("follower"); got != 1 {
		t.Fatalf("follower returned before local apply: value = %d", got)
	}
	c.eventually("leader observes a follower", func() bool {
		for _, peer := range a.State().Servers {
			if peer.Name == b.cfg.Name {
				return peer.Suffrage == "voter" && peer.Advertise == b.cfg.Advertise && !peer.LastContact.IsZero()
			}
		}
		return false
	})

	// The follower has accepted the command from Raft but cannot persist it.
	// Cancel only once the forwarding RPC has completed, so this exercises
	// the separate local apply wait, not the connection to the leader.
	gate := b.sm.block(t, "forwarded-but-not-applied")
	forwarded := c.net.onClientClose(b.cfg.Advertise, a.cfg.Advertise, rpcALPN)
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := b.Propose(ctx, []byte("forwarded-but-not-applied")); result <- err }()
	await(t, c.ctx, gate.entered)
	await(t, c.ctx, forwarded)
	cancel()
	if err := await(t, c.ctx, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("propose with blocked local apply = %v, want canceled", err)
	}
	gate.release()
	must(t, b.Barrier(c.ctx))
	if got := b.sm.value("forwarded-but-not-applied"); got != 1 {
		t.Fatalf("committed proposal missing after local catch-up: %d", got)
	}
}

func TestLeaderShutdownDuringProposal(t *testing.T) {
	c := newTestCluster(t)
	a, b, d := c.voters()
	c.propose(a, "before")
	gate := a.sm.block(t, "in-flight")
	result := make(chan error, 1)
	go func() { _, err := a.Propose(c.ctx, []byte("in-flight")); result <- err }()
	await(t, c.ctx, gate.entered) // committed, but the leader has not replied
	stopped := make(chan error, 1)
	go func() { stopped <- a.Shutdown() }()
	await(t, c.ctx, a.ctx.Done())
	if err := await(t, c.ctx, result); !errors.Is(err, raft.ErrRaftShutdown) && !errors.Is(err, ErrNoQuorum) {
		t.Fatalf("interrupted proposal = %v, want shutdown or lost quorum", err)
	}
	gate.release()
	must(t, await(t, c.ctx, stopped))

	newLeader := c.leader(b, d)
	for _, cmd := range []string{"after-1", "after-2", "after-3"} {
		c.propose(newLeader, cmd)
	}
	for _, replica := range []*testReplica{b, d} {
		c.catchUp(replica)
		for _, key := range []string{"before", "in-flight", "after-1", "after-2", "after-3"} {
			if got := replica.sm.value(key); got != 1 {
				t.Fatalf("%s: %q applied %d times, want once", replica.cfg.Name, key, got)
			}
		}
	}
	for _, replica := range []*testReplica{a, b, d} {
		replica.sm.assertApplyCounts(t, false)
	}
}

func TestProposeDuringElectionWaitsForNewLeader(t *testing.T) {
	c := newTestCluster(t)
	a, b, d := c.voters()
	old := c.leader(a, b, d)
	c.propose(old, "before")
	var others []*testReplica
	for _, r := range []*testReplica{a, b, d} {
		if r != old {
			others = append(others, r)
		}
	}
	must(t, old.Shutdown())
	// The followers still name the dead leader until a heartbeat times out, then hold an election. A write that
	// arrives in that gap waits for the new leader instead of failing with ErrNoQuorum.
	if _, err := others[0].Propose(c.ctx, []byte("during-election")); err != nil {
		t.Fatalf("propose right after the leader stopped = %v, want it to wait for the new leader", err)
	}
	for _, r := range others {
		c.catchUp(r)
		if got := r.sm.value("during-election"); got != 1 {
			t.Fatalf("%s applied the write %d times, want once", r.cfg.Name, got)
		}
	}
}

func TestPartitionRequiresVoterQuorum(t *testing.T) {
	c := newTestCluster(t)
	a, b, d := c.voters()
	// Leave one non-voter reachable from the old leader. Its heartbeat
	// response must not be mistaken for the vote needed to verify a read.
	x := c.addNonvoter(b, "extra", memberRole)
	if err := x.Promote(c.ctx, x.cfg.Name); !errors.Is(err, ErrVoterLimit) {
		t.Fatalf("fourth voter promotion = %v, want ErrVoterLimit", err)
	}
	for _, peer := range []*testReplica{b, d} {
		for _, protocol := range []string{raftALPN, rpcALPN} {
			c.net.block(a.cfg.Advertise, peer.cfg.Advertise, protocol, true)
			c.net.block(peer.cfg.Advertise, a.cfg.Advertise, protocol, true)
		}
	}
	ctx, cancel := context.WithTimeout(c.ctx, time.Second)
	defer cancel()
	rejected := make(chan error, 2)
	go func() { _, err := a.Propose(ctx, []byte("minority")); rejected <- err }()
	go func() { _, err := a.LeaderCommitIndex(ctx); rejected <- err }()
	newLeader := c.leader(b, d)
	c.propose(newLeader, "majority")
	for range 2 {
		if err := await(t, c.ctx, rejected); !errors.Is(err, ErrNoQuorum) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("minority request = %v, want ErrNoQuorum or deadline", err)
		}
	}
	if got := a.sm.value("minority"); got != 0 {
		t.Fatalf("minority applied an uncommitted proposal: %d", got)
	}
}

func TestWitnessTransfersToMostCaughtUpMember(t *testing.T) {
	c := newTestCluster(t)
	a := c.bootstrap(newTestSM())
	b := c.addNonvoter(a, "b", memberRole)
	must(t, a.Promote(c.ctx, b.cfg.Name))
	w := c.addNonvoter(a, "w", witnessRole)
	must(t, a.Promote(c.ctx, w.cfg.Name))
	c.catchUp(w)
	for _, member := range []*testReplica{a, b} {
		c.net.block(w.cfg.Advertise, member.cfg.Advertise, rpcALPN, true)
	}
	// A forwarded transfer can elect a witness, but it must give leadership
	// back when a member can be contacted again.
	must(t, b.TransferLeadership(c.ctx, w.cfg.Name))
	c.leader(w)
	gate := a.sm.block(t, "lagged-on-a")
	c.propose(w, "lagged-on-a")
	await(t, c.ctx, gate.entered)
	c.catchUp(b)
	for _, member := range []*testReplica{a, b} {
		c.net.block(w.cfg.Advertise, member.cfg.Advertise, rpcALPN, false)
	}
	c.eventually("witness transfers to member b with the newer applied prefix", func() bool {
		return b.raft.State() == raft.Leader
	})
	gate.release()
	c.propose(b, "after-witness")
}

func TestBootstrapSeedAndSnapshotCatchUp(t *testing.T) {
	c := newTestCluster(t)
	sm := newTestSM()
	sm.state.Values["imported"] = 7 // not a command in the log
	a := c.bootstrap(sm)
	b := c.addNonvoter(a, "b", memberRole)
	if got := b.sm.value("imported"); got != 7 {
		t.Fatalf("joining node didn't install the bootstrap SQLite-equivalent state: got %d", got)
	}
	c.propose(a, "snapshot-entry")
	for i := range 12 {
		c.propose(a, "fill-"+strconv.Itoa(i))
	}
	compactSnapshot(t, a.Node)
	d := c.addNonvoter(b, "d", memberRole)
	if got := d.sm.value("snapshot-entry"); got != 1 || d.sm.value("imported") != 7 {
		t.Fatalf("new non-voter did not install compacted state: snapshot value = %d", got)
	}
	if d.sm.restoreCount() != 1 || d.sm.mutationsAt("snapshot-entry") != 0 {
		t.Fatal("compacted state was not installed from a single snapshot")
	}
	must(t, b.Promote(c.ctx, d.cfg.Name))
	if got := suffrage(a, d.cfg.Name); got != "voter" {
		t.Fatalf("promoted node suffrage = %q, want voter", got)
	}
	must(t, b.Remove(c.ctx, b.cfg.Name))
	if got := suffrage(a, b.cfg.Name); got != "" {
		t.Fatalf("removed server still has suffrage %q", got)
	}
}

func TestRestartReplaysWithoutRestoringOlderSnapshot(t *testing.T) {
	c := newTestCluster(t)
	a := c.bootstrap(newTestSM())
	c.propose(a, "snapshot-entry")
	compactSnapshot(t, a.Node)
	c.propose(a, "after-snapshot")
	must(t, a.Shutdown())
	a.mux.Close()
	r := c.start(a.cfg, a.sm)
	c.leader(r)
	must(t, r.Barrier(c.ctx))
	if r.sm.restoreCount() != 0 {
		t.Fatal("restarting an existing replica restored the older snapshot")
	}
	if got := r.sm.value("after-snapshot"); got != 1 {
		t.Fatalf("restart mutated the persisted command twice or lost it: got %d", got)
	}
	r.sm.assertApplyCounts(t, true)
	c.propose(r, "after-restart")
}

func TestRestartInstallsSnapshotMissingFromReplica(t *testing.T) {
	c := newTestCluster(t)
	a := c.bootstrap(newTestSM())
	c.propose(a, "snapshotted")
	compactSnapshot(t, a.Node)
	must(t, a.Shutdown())
	a.mux.Close()

	// Model a crash after Raft durably received a snapshot but before the
	// state machine installed it: the snapshot file survives, the store lags.
	r := c.start(a.cfg, newTestSM())
	c.leader(r)
	must(t, r.Barrier(c.ctx))
	if r.sm.restoreCount() != 1 || r.sm.value("snapshotted") != 1 {
		t.Fatal("restart skipped durable raft snapshot absent from the replica")
	}
}

func TestBarrierWaitsForFollowerApply(t *testing.T) {
	c := newTestCluster(t)
	a, b, _ := c.voters()
	gate := b.sm.block(t, "slow-apply")
	c.propose(a, "slow-apply")
	await(t, c.ctx, gate.entered)
	if state := b.State(); state.AppliedIndex >= state.CommitIndex {
		t.Fatalf("blocked state machine reported applied index %d at commit %d", state.AppliedIndex, state.CommitIndex)
	}
	forwarded := c.net.onClientClose(b.cfg.Advertise, a.cfg.Advertise, rpcALPN)
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- b.Barrier(ctx) }()
	await(t, c.ctx, forwarded)
	cancel()
	if err := await(t, c.ctx, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("barrier with blocked local apply = %v, want canceled", err)
	}
	gate.release()
	must(t, b.Barrier(c.ctx))
	if got := b.sm.value("slow-apply"); got != 1 {
		t.Fatalf("barrier completed without local apply: value = %d", got)
	}
}

func TestUndurableApplyStopsReplica(t *testing.T) {
	c := newTestCluster(t)
	a := c.bootstrap(newTestSM())
	if _, err := a.Propose(c.ctx, []byte("reject-without-persisting")); err == nil {
		t.Fatal("unpersisted command acknowledged")
	}
	await(t, c.ctx, a.ctx.Done())
	if _, err := a.Propose(c.ctx, []byte("after-undurable-apply")); err == nil {
		t.Fatal("leader accepted later commands after a durable apply failure")
	}
}

func compactSnapshot(t *testing.T, n *Node) {
	t.Helper()
	normal := n.raft.ReloadableConfig()
	compact := normal
	compact.TrailingLogs = 0
	must(t, n.raft.ReloadConfig(compact))
	must(t, n.raft.Snapshot().Error())
	must(t, n.raft.ReloadConfig(normal))
}

func suffrage(n *testReplica, name string) string {
	for _, server := range n.State().Servers {
		if server.Name == name {
			return server.Suffrage
		}
	}
	return ""
}

type testCluster struct {
	t   *testing.T
	ctx context.Context
	net *testNetwork
}

type testReplica struct {
	*Node
	cfg NodeConfig
	sm  *testSM
	mux *testMux
}

func newTestCluster(t *testing.T) *testCluster {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	return &testCluster{t: t, ctx: ctx, net: newTestNetwork()}
}

func (c *testCluster) bootstrap(sm *testSM) *testReplica {
	c.t.Helper()
	return c.start(NodeConfig{Name: "a", Advertise: "a-addr", DataDir: c.t.TempDir(), Bootstrap: true}, sm)
}

func (c *testCluster) addNonvoter(from *testReplica, name, role string) *testReplica {
	c.t.Helper()
	cfg := NodeConfig{Name: name, Advertise: name + "-addr", DataDir: c.t.TempDir(), Role: role}
	n := c.start(cfg, newTestSM())
	must(c.t, from.AddMember(c.ctx, cfg.Name, cfg.Advertise, false))
	c.catchUp(n)
	return n
}

func testRaftConfig() *raft.Config {
	rc := raft.DefaultConfig()
	// Under -race a busy runner can miss several short heartbeats even when
	// the test network hasn't partitioned. Keep elections well above that jitter.
	rc.HeartbeatTimeout = 500 * time.Millisecond
	rc.ElectionTimeout = rc.HeartbeatTimeout
	rc.CommitTimeout = 5 * time.Millisecond
	rc.LogOutput = io.Discard
	return rc
}

func (c *testCluster) start(cfg NodeConfig, sm *testSM) *testReplica {
	c.t.Helper()
	mux := c.net.register(cfg.Advertise)
	c.t.Cleanup(mux.Close)
	cfg.Mux, cfg.SM = mux, sm
	rc := testRaftConfig()
	rc.SnapshotThreshold = 4
	rc.SnapshotInterval = time.Hour // take snapshots at a controlled point
	n, err := start(cfg, rc)
	must(c.t, err)
	c.t.Cleanup(func() {
		if err := n.Shutdown(); err != nil {
			c.t.Error(err)
		}
	})
	return &testReplica{Node: n, cfg: cfg, sm: sm, mux: mux}
}

func (c *testCluster) voters() (a, b, d *testReplica) {
	c.t.Helper()
	a = c.bootstrap(newTestSM())
	b = c.addNonvoter(a, "b", memberRole)
	must(c.t, a.Promote(c.ctx, b.cfg.Name))
	d = c.addNonvoter(a, "d", memberRole)
	must(c.t, a.Promote(c.ctx, d.cfg.Name))
	c.catchUp(b)
	c.catchUp(d)
	return a, b, d
}

func (c *testCluster) leader(nodes ...*testReplica) *testReplica {
	c.t.Helper()
	var leader *testReplica
	c.eventually("new Raft leader", func() bool {
		for _, n := range nodes {
			if n.raft.State() == raft.Leader {
				leader = n
				return true
			}
		}
		return false
	})
	return leader
}

func (c *testCluster) catchUp(n *testReplica) {
	c.t.Helper()
	c.eventually("ready leader route for "+n.cfg.Name, func() bool {
		_, leader := n.raft.LeaderWithID()
		return leader != "" && suffrage(n, string(leader)) == "voter"
	})
	must(c.t, n.Barrier(c.ctx))
}

func (c *testCluster) propose(n *testReplica, key string) {
	c.t.Helper()
	result, err := n.Propose(c.ctx, []byte(key))
	must(c.t, err)
	if got := string(result); got != key+":1" {
		c.t.Fatalf("%s: propose %q result = %q", n.cfg.Name, key, got)
	}
}

func (c *testCluster) eventually(what string, ready func() bool) {
	c.t.Helper()
	waitUntil(c.t, c.ctx, what, ready)
}

func waitUntil(t *testing.T, ctx context.Context, what string, ready func() bool) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", what, ctx.Err())
		case <-ticker.C:
		}
	}
}

func await[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatalf("waiting for test event: %v", ctx.Err())
		panic("unreachable")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type memoryState struct {
	Index  uint64
	Values map[string]int
}

type testSM struct {
	mu        sync.Mutex
	state     memoryState
	mutated   map[uint64]string
	duplicate bool
	replays   int
	restores  int
	gates     map[string]*applyGate
}

func newTestSM() *testSM {
	return &testSM{
		state: memoryState{Values: make(map[string]int)}, mutated: make(map[uint64]string),
		gates: make(map[string]*applyGate),
	}
}

func (s *testSM) ApplyCommand(_ context.Context, index uint64, data []byte) []byte {
	key := string(data)
	s.mu.Lock()
	gate := s.gates[key]
	s.mu.Unlock()
	if gate != nil {
		gate.onceIn.Do(func() { close(gate.entered) })
		<-gate.opened
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if index <= s.state.Index {
		s.replays++
		return nil
	}
	if key == "reject-without-persisting" {
		return []byte("internal error")
	}
	if _, ok := s.mutated[index]; ok {
		s.duplicate = true
	}
	s.mutated[index] = key
	s.state.Index = index
	s.state.Values[key]++
	return []byte(key + ":" + strconv.Itoa(s.state.Values[key]))
}

func (s *testSM) AppliedIndex(context.Context) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Index, nil
}

func (s *testSM) WriteSnapshot(_ context.Context, w io.Writer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return json.NewEncoder(w).Encode(s.state)
}

func (s *testSM) RestoreSnapshot(_ context.Context, r io.Reader) error {
	var state memoryState
	if err := json.NewDecoder(r).Decode(&state); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = state
	s.restores++
	return nil
}

func (s *testSM) value(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state.Values[key]
}

func (s *testSM) restoreCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.restores
}

func (s *testSM) mutationsAt(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, value := range s.mutated {
		if value == key {
			count++
		}
	}
	return count
}

func (s *testSM) assertApplyCounts(t *testing.T, replay bool) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.duplicate || (s.replays > 0) != replay {
		t.Fatalf("apply index guard: duplicate = %t, attempted replays = %d, want replay = %t", s.duplicate, s.replays, replay)
	}
}

type applyGate struct {
	entered, opened chan struct{}
	onceIn, onceOut sync.Once
}

func (s *testSM) block(t *testing.T, key string) *applyGate {
	gate := &applyGate{entered: make(chan struct{}), opened: make(chan struct{})}
	s.mu.Lock()
	s.gates[key] = gate
	s.mu.Unlock()
	t.Cleanup(gate.release)
	return gate
}

func (g *applyGate) release() { g.onceOut.Do(func() { close(g.opened) }) }
