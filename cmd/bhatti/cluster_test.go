package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/cluster"
	"github.com/sahil-shubham/bhatti/pkg/cluster/transport"
	"github.com/sahil-shubham/bhatti/pkg/server"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

type testClusterDaemon struct {
	cfg         *pkg.Config
	reservation net.Listener
	address     string
	store       *store.Store
	stack       *clusterStack
	admin       *localClusterAdmin
}

func makeClusterDaemon(t *testing.T, name string) *testClusterDaemon {
	t.Helper()
	dir := t.TempDir()
	cfg := &pkg.Config{DataDir: dir, NodeName: name, ConfigPath: filepath.Join(dir, "config.yaml")}
	config := fmt.Sprintf("data_dir: %q\nnode_name: %s\n# Keep unrelated settings.\nfuture_setting: keep-me\n", dir, name)
	if err := os.WriteFile(cfg.ConfigPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := &testClusterDaemon{cfg: cfg, reservation: ln, address: ln.Addr().String()}
	t.Cleanup(func() {
		d.stop()
		_ = ln.Close()
	})
	return d
}

func (d *testClusterDaemon) settings(role string) pkg.ClusterConfig {
	return pkg.ClusterConfig{Listen: d.address, Advertise: d.address, Role: role}
}

func (d *testClusterDaemon) start(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(d.cfg.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "future_setting: keep-me") {
		t.Fatalf("cluster configuration dropped existing settings: %s", data)
	}
	cfg := &pkg.Config{ConfigPath: d.cfg.ConfigPath}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Cluster == nil {
		t.Fatal("restart did not load cluster config")
	}
	if err := cfg.Cluster.Normalize(cfg.NodeName); err != nil {
		t.Fatal(err)
	}
	d.cfg = cfg
	_ = d.reservation.Close()
	d.store, d.stack, err = openDaemonStore(t.Context(), cfg, cfg.NodeName)
	if err != nil {
		t.Fatal(err)
	}
	d.admin = &localClusterAdmin{cfg: cfg, st: d.store, name: cfg.NodeName, stack: d.stack}
}

func (d *testClusterDaemon) stop() {
	if d.stack != nil {
		d.stack.Close()
		d.stack = nil
	}
	if d.store != nil {
		_ = d.store.Close()
		d.store = nil
	}
}

func waitCluster(t *testing.T, what string, predicate func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for !predicate() {
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", what, ctx.Err())
		case <-tick.C:
		}
	}
}

func TestClusterLifecycle(t *testing.T) {
	ctx := t.Context()
	a := makeClusterDaemon(t, "alpha")
	b := makeClusterDaemon(t, "bravo")
	w := makeClusterDaemon(t, "witness")
	st, _, err := openDaemonStore(ctx, a.cfg, a.cfg.NodeName)
	if err != nil {
		t.Fatal(err)
	}
	a.store = st
	if err := st.CreateSandbox(ctx, store.Sandbox{ID: "imported", Name: "imported", Status: "running", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	initAdmin := &localClusterAdmin{cfg: a.cfg, st: st, name: "alpha"}
	if err := initAdmin.Init(ctx, a.settings("member")); err != nil {
		t.Fatal(err)
	}
	if sb, err := st.GetSandboxByID(ctx, "imported"); err != nil || sb.Node != "alpha" {
		t.Fatalf("init did not stamp the imported sandbox: %+v, %v", sb, err)
	}
	a.stop()
	a.start(t)
	if _, err := a.admin.Remove(ctx, "alpha"); err == nil || !strings.Contains(err.Error(), "last voter") {
		t.Fatalf("remove only voter: %v", err)
	}

	memberToken, err := a.admin.CreateToken(ctx, "member", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := enrollClusterNode(ctx, b.cfg, b.settings("member"), a.address, memberToken); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(a.stack.node.State().Servers, func(s cluster.ServerState) bool {
		return s.Name == "bravo" && s.Suffrage == "nonvoter"
	}) {
		t.Fatal("offline member was not enrolled as a non-voter")
	}
	keyA, err := os.ReadFile(filepath.Join(a.cfg.DataDir, "age.key"))
	if err != nil {
		t.Fatal(err)
	}
	if keyB, err := os.ReadFile(filepath.Join(b.cfg.DataDir, "age.key")); err != nil || string(keyA) != string(keyB) {
		t.Fatal("member did not receive the originating cluster's age key")
	}
	b.start(t)
	waitCluster(t, "member leader barrier", func() bool {
		attempt, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		return b.stack.node.Barrier(attempt) == nil
	})
	waitCluster(t, "member snapshot installation", func() bool {
		sb, err := b.store.GetSandboxByID(ctx, "imported")
		return err == nil && sb.Node == "alpha"
	})
	// With one voter and no witness, promoting bravo would make every write need both machines. It must stay a
	// non-voting replica past the soak until a third voter can follow it.
	time.Sleep(5 * time.Second)
	if !slices.ContainsFunc(a.stack.node.State().Servers, func(s cluster.ServerState) bool {
		return s.Name == "bravo" && s.Suffrage == "nonvoter"
	}) {
		t.Fatal("a lone member was promoted to a two-voter cluster")
	}

	_, csr, err := transport.NewNodeKey("imposter")
	if err != nil {
		t.Fatal(err)
	}
	_, err = cluster.RequestJoin(ctx, b.address, memberToken, cluster.JoinRequest{
		CSR: csr, Name: "imposter", Advertise: "127.0.0.1:23456", Role: "member", Version: version,
		CommandVersions: a.store.MaxCommandVersions(), SchemaVersion: a.store.SchemaVersion(),
	})
	if !errors.Is(err, cluster.ErrJoinRefused) || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("token was not single-use across member listeners: %v", err)
	}
	witnessToken, err := b.admin.CreateToken(ctx, "witness", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	w.store, _, err = openDaemonStore(ctx, w.cfg, w.cfg.NodeName)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.store.CreateSandbox(ctx, store.Sandbox{ID: "local", Name: "local", Status: "running", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	w.stop()
	if err := enrollClusterNode(ctx, w.cfg, w.settings("witness"), b.address, witnessToken); err == nil || !strings.Contains(err.Error(), "requires an empty node") {
		t.Fatalf("join should protect a local sandbox: %v", err)
	}
	w.store, _, err = openDaemonStore(ctx, w.cfg, w.cfg.NodeName)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.store.UpdateSandboxStatus(ctx, "local", "destroyed"); err != nil {
		t.Fatal(err)
	}
	w.stop()
	// Local refusal must not consume the token; enrollment via a follower
	// still updates the leader's store and configuration.
	if err := enrollClusterNode(ctx, w.cfg, w.settings("witness"), b.address, witnessToken); err != nil {
		t.Fatal(err)
	}
	w.start(t)
	for _, name := range []string{"age.key", "cluster/tls/ca.key"} {
		if _, err := os.Stat(filepath.Join(w.cfg.DataDir, name)); !os.IsNotExist(err) {
			t.Fatalf("witness received secret key %s: %v", name, err)
		}
	}
	waitCluster(t, "member and witness promotion", func() bool {
		peers := a.stack.node.State().Servers
		return len(peers) == 3 && !slices.ContainsFunc(peers, func(s cluster.ServerState) bool { return s.Suffrage != "voter" })
	})
	waitCluster(t, "follower reports witness progress", func() bool {
		status, err := b.admin.List(ctx)
		return err == nil && slices.ContainsFunc(status, func(s cluster.MemberStatus) bool {
			return s.Name == "witness" && s.Role == "witness" && s.Suffrage == "voter" && s.Lag != nil && !s.LastContact.IsZero()
		})
	})
	if err := b.store.CreateUser(ctx, store.User{ID: "replicated", Name: "replicated", APIKeyHash: "hash", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.store.GetUserByName(ctx, "replicated"); err != nil {
		t.Fatalf("leader cannot see a write from another member: %v", err)
	}
	if err := b.admin.SetCordoned(ctx, "bravo", true); err != nil {
		t.Fatal(err)
	}
	waitCluster(t, "cordon replicated to the witness", func() bool {
		members, err := w.store.ListMembers(ctx)
		return err == nil && slices.ContainsFunc(members, func(m store.Member) bool { return m.Name == "bravo" && m.Cordoned })
	})

	// An older build's advertised capability must prevent the proposal even
	// when the leader itself recognizes the command.
	members, err := b.store.ListMembers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	idx := slices.IndexFunc(members, func(m store.Member) bool { return m.Name == "bravo" })
	if idx == -1 {
		t.Fatal("member missing from its own replicated roster")
	}
	low := members[idx]
	delete(low.CommandVersions, "user.create")
	if err := b.store.UpsertMember(ctx, low); err != nil {
		t.Fatal(err)
	}
	var pending *store.ClusterUpgradePending
	err = a.store.CreateUser(ctx, store.User{ID: "blocked", Name: "blocked", APIKeyHash: "hash-two", CreatedAt: time.Now()})
	if !errors.As(err, &pending) || pending.Type != "user.create" {
		t.Fatalf("command gate did not reject unsupported write: %v", err)
	}
	if _, err := a.store.GetUserByName(ctx, "blocked"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("refused user creation reached the replica: %v", err)
	}
	low.CommandVersions = b.store.MaxCommandVersions()
	if err := b.store.UpsertMember(ctx, low); err != nil {
		t.Fatal(err)
	}
	if err := b.admin.SetCordoned(ctx, "bravo", false); err != nil {
		t.Fatal(err)
	}

	removed, err := a.admin.Remove(ctx, "witness")
	if err != nil || !strings.Contains(removed.Warning, "even number of voters") {
		t.Fatalf("remove witness: %+v, %v", removed, err)
	}
	waitCluster(t, "witness removed from configuration and store", func() bool {
		members, err := b.store.ListMembers(ctx)
		return err == nil && len(members) == 2 && !b.stack.node.HasRaftMember("witness")
	})

	w.stop()
	b.stop()
	a.stop()
	if err := newLocalAdminTarget(b.cfg, "").call(ctx, http.MethodPost, "/_local/users", nil, nil, func(server.LocalAdmin) error {
		t.Error("clustered offline CLI touched the database")
		return nil
	}); err == nil || !strings.Contains(err.Error(), "offline admin is disabled") {
		t.Fatalf("offline admin guard: %v", err)
	}
	b.start(t)
	volumeDir := filepath.Join(b.cfg.DataDir, "volumes", "owner")
	if err := os.MkdirAll(volumeDir, 0700); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(volumeDir, "orphan.ext4")
	if err := os.WriteFile(orphan, []byte("test volume"), 0600); err != nil {
		t.Fatal(err)
	}
	blocked := make(chan struct{}, 1)
	reconciled := make(chan struct{}, 1)
	srv := server.New(nil, b.store, b.cfg.DataDir, server.WithClusterBarrier(func(ctx context.Context) error {
		err := b.stack.node.Barrier(ctx)
		if err != nil {
			select {
			case blocked <- struct{}{}:
			default:
			}
		}
		return err
	}))
	defer srv.Close()
	srv.StartClusterRecovery(func(ctx context.Context) error {
		reconcileOrphanedVolumeFiles(ctx, b.cfg.DataDir, b.cfg.NodeName, b.store)
		reconciled <- struct{}{}
		return nil
	})
	select {
	case <-blocked:
	case <-reconciled:
		t.Fatal("recovery ran without a leader")
	case <-time.After(3 * time.Second):
		t.Fatal("recovery did not attempt the quorum barrier")
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatalf("orphan file was removed before the barrier: %v", err)
	}
	a.start(t)
	select {
	case <-reconciled:
	case <-time.After(7 * time.Second):
		t.Fatal("recovery did not resume when quorum returned")
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan file was not reconciled after the barrier: %v", err)
	}
}
