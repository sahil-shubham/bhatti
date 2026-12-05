package cluster

import (
	"context"
	"io"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

type pausableReplica struct {
	*store.Store
	pause atomic.Pointer[replicaApplyPause]
}

type replicaApplyPause struct {
	once    sync.Once
	entered chan struct{}
	resume  chan struct{}
}

func (s *pausableReplica) ApplyCommand(ctx context.Context, index uint64, data []byte) []byte {
	if p := s.pause.Load(); p != nil {
		p.once.Do(func() { close(p.entered) })
		<-p.resume
	}
	return s.Store.ApplyCommand(ctx, index, data)
}

func newAvailabilityReplica(t *testing.T, network *testNetwork, name string, bootstrap bool) (*Node, *pausableReplica) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.New(t.Context(), filepath.Join(dir, "state.db"))
	must(t, err)
	t.Cleanup(func() { must(t, st.Close()) })
	st.SetProposer(name)
	address := name + ":test"
	mux := network.register(address)
	t.Cleanup(mux.Close)
	replica := &pausableReplica{Store: st}
	rc := raft.DefaultConfig()
	rc.HeartbeatTimeout = 160 * time.Millisecond
	rc.ElectionTimeout = 160 * time.Millisecond
	rc.LeaderLeaseTimeout = 90 * time.Millisecond
	rc.CommitTimeout = 5 * time.Millisecond
	rc.LogOutput = io.Discard
	n, err := start(NodeConfig{Name: name, DataDir: dir, Advertise: address, Mux: mux, SM: replica, Bootstrap: bootstrap}, rc)
	must(t, err)
	t.Cleanup(func() { must(t, n.Shutdown()) })
	st.SetReplicator(n)
	return n, replica
}

func TestMemberDownAndHealthAcrossReplicaLagAndPartition(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	net := newTestNetwork()
	a, aStore := newAvailabilityReplica(t, net, "a", true)
	b, bStore := newAvailabilityReplica(t, net, "b", false)
	for _, name := range []string{"a", "b"} {
		must(t, aStore.UpsertMember(ctx, store.Member{Name: name, Address: name + ":test", Role: memberRole}))
	}
	must(t, a.AddMember(ctx, "b", "b:test", false))
	must(t, b.Barrier(ctx))
	var workers sync.WaitGroup
	workers.Go(func() { b.RunHealth(ctx, bStore.Store) })
	workers.Go(func() { a.runMemberDown(ctx, aStore.Store, 30*time.Millisecond, 350*time.Millisecond) })
	defer func() { cancel(); workers.Wait() }()
	waitUntil(t, ctx, "healthy follower", b.Healthy)

	pause := &replicaApplyPause{entered: make(chan struct{}), resume: make(chan struct{})}
	var resume sync.Once
	unpause := func() { resume.Do(func() { bStore.pause.Store(nil); close(pause.resume) }) }
	defer unpause()
	bStore.pause.Store(pause)
	for i := range readyLag + 2 {
		must(t, aStore.InsertEvents(ctx, []store.Event{{Type: "test.availability"}}))
		if i == 0 {
			await(t, ctx, pause.entered)
		}
	}
	waitUntil(t, ctx, "unready follower while apply is blocked", func() bool { return !b.Healthy() })
	if b.ShouldFence() {
		t.Fatal("replication lag does not fence a member in contact with the leader")
	}
	unpause()
	must(t, b.Barrier(ctx))
	waitUntil(t, ctx, "healthy follower after apply", b.Healthy)

	memberB := func() store.Member {
		members, err := aStore.ListMembers(ctx)
		must(t, err)
		i := slices.IndexFunc(members, func(m store.Member) bool { return m.Name == "b" })
		if i == -1 {
			t.Fatal("member b disappeared")
		}
		return members[i]
	}
	net.block("a:test", "b:test", raftALPN, true)
	net.block("b:test", "a:test", rpcALPN, true)
	waitUntil(t, ctx, "leader marking disconnected member down", func() bool {
		m := memberB()
		return m.Down && !m.DownSince.IsZero()
	})
	waitUntil(t, ctx, "loss of follower readiness", func() bool { return !b.Healthy() })
	last := b.healthObservation().lastLeader
	if b.shouldFenceAt(last.Add(fenceContactWindow-time.Nanosecond)) || !b.shouldFenceAt(last.Add(fenceContactWindow)) {
		t.Fatal("fence must start at the contact deadline, not at the readiness threshold")
	}
	net.block("a:test", "b:test", raftALPN, false)
	net.block("b:test", "a:test", rpcALPN, false)
	waitUntil(t, ctx, "leader marking restored member up", func() bool { return !memberB().Down })
	waitUntil(t, ctx, "healthy follower after reconnect", b.Healthy)
	if b.ShouldFence() {
		t.Fatal("member remained fenced after contact returned")
	}

	must(t, aStore.SetMemberCordoned(ctx, "a", true))
	must(t, b.Barrier(ctx))
	waitUntil(t, ctx, "follower observing no alternative serving member", func() bool { return !b.healthObservation().canFailOver })
	if b.shouldFenceAt(b.healthObservation().lastLeader.Add(fenceContactWindow)) {
		t.Fatal("fencing would strand clients when the other member is cordoned")
	}
}
