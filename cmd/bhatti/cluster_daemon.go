package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/cluster"
	"github.com/sahil-shubham/bhatti/pkg/cluster/transport"
	"github.com/sahil-shubham/bhatti/pkg/httpstream"
	"github.com/sahil-shubham/bhatti/pkg/secrets"
	"github.com/sahil-shubham/bhatti/pkg/server"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

const clusterAdminTimeout = 25 * time.Second

type clusterStack struct {
	node    *cluster.Node
	mux     transport.Mux
	join    *cluster.JoinService
	cancel  context.CancelFunc
	workers sync.WaitGroup
}

func openDaemonStore(ctx context.Context, cfg *pkg.Config, name string) (*store.Store, *clusterStack, error) {
	path := filepath.Join(cfg.DataDir, "state.db")
	if cfg.Cluster == nil {
		if exists, err := clusterStateExists(cfg.DataDir); err != nil {
			return nil, nil, err
		} else if exists {
			return nil, nil, errors.New("cluster identity exists but the cluster config is missing; refusing to open the replica standalone")
		}
		st, err := store.New(ctx, path)
		return st, nil, err
	}

	id, keys, err := readClusterFiles(cfg, name)
	if err != nil {
		return nil, nil, err
	}
	if id.Bootstrap {
		if _, err := os.Stat(path); err != nil {
			return nil, nil, fmt.Errorf("cluster bootstrap needs its original state database: %w", err)
		}
	}
	st, err := store.OpenClustered(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	stack, err := startClusterStack(ctx, cfg, id, keys, st)
	if err != nil {
		_ = st.Close()
		return nil, nil, err
	}
	return st, stack, nil
}

func startClusterStack(parent context.Context, cfg *pkg.Config, id clusterIdentity, keys clusterKeys, st *store.Store) (*clusterStack, error) {
	recovery, err := readClusterRecovery(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	var ca *transport.CA
	if id.Role == "member" {
		ca, err = transport.LoadCA(keys.caCert, keys.caKey)
		if err != nil {
			return nil, err
		}
	}
	seeds := make(map[string]struct{}, len(id.Seeds))
	for _, name := range id.Seeds {
		seeds[name] = struct{}{}
	}
	var nodeRef atomic.Pointer[cluster.Node]
	var seeded atomic.Bool
	isMember := func(name string) bool {
		n := nodeRef.Load()
		if n != nil && n.HasRaftMember(name) {
			return true
		}
		if recovery == clusterRecoveryPending {
			return false
		}
		if id.SeedThrough == 0 {
			// The first member's imported store predates Raft's configuration.
			if n != nil {
				return false
			}
			members, err := st.ListMembers(parent)
			return err == nil && containsMember(members, name)
		}
		if _, ok := seeds[name]; !ok || seeded.Load() {
			return false
		}
		// A bootstrap snapshot can list fewer peers than the live quorum. Use
		// the join reply to authenticate it until the enrollment is applied.
		index, err := st.AppliedIndex(parent)
		if err == nil && index >= id.SeedThrough {
			seeded.Store(true)
			return false
		}
		return err == nil
	}
	st.SetProposer(id.Name)
	mux, err := transport.Listen(transport.Config{
		Listen: cfg.Cluster.Listen, Advertise: cfg.Cluster.Advertise,
		CAPEM: keys.caCert, CertPEM: keys.nodeCert, KeyPEM: keys.nodeKey, IsMember: isMember,
	})
	if err != nil {
		return nil, err
	}
	n, err := cluster.Start(cluster.NodeConfig{
		Name: id.Name, DataDir: cfg.DataDir, Advertise: cfg.Cluster.Advertise,
		Role: id.Role, Mux: mux, SM: st, Bootstrap: id.Bootstrap, MaxVoters: cfg.Cluster.MaxVoters,
	})
	if err != nil {
		_ = mux.Close()
		return nil, err
	}
	st.SetReplicator(n)
	if recovery == clusterRecoveryPending {
		if err := pruneRecoveredMembership(parent, cfg, id, n, st); err != nil {
			return nil, errors.Join(err, n.Shutdown(), mux.Close())
		}
	}
	nodeRef.Store(n)
	if id.Bootstrap {
		id.Bootstrap = false
		if err := writeClusterIdentity(clusterStatePath(cfg.DataDir), id); err != nil {
			_ = n.Shutdown()
			_ = mux.Close()
			return nil, err
		}
	}
	st.SetCommandGate(func(typ string, v int) error { return checkCommandGate(st, n, typ, v) })
	ctx, cancel := context.WithCancel(parent)
	stack := &clusterStack{node: n, mux: mux, cancel: cancel}
	if ca != nil {
		stack.join = &cluster.JoinService{
			Node: n, Store: st, ClusterID: id.ID, CA: ca,
			CACert: keys.caCert, CAKey: keys.caKey, AgeKey: keys.ageKey,
		}
		stack.workers.Go(func() {
			if err := stack.join.Serve(ctx, mux.Listener(transport.ALPNJoin)); err != nil {
				slog.Error("cluster.join_listener_failed", "error", err)
			}
		})
	} else {
		_ = mux.Listener(transport.ALPNJoin).Close()
		_ = mux.Listener(transport.ALPNHTTP).Close()
	}
	stack.workers.Go(func() { n.RunAutopromotion(ctx, st) })
	stack.workers.Go(func() { n.RunMemberDown(ctx, st) })
	if id.Role == "member" {
		stack.workers.Go(func() { n.RunHealth(ctx, st) })
	}
	stack.workers.Go(func() { stack.runStoreMaintenance(ctx, st, id, cfg) })
	return stack, nil
}

func (s *clusterStack) Close() {
	s.cancel()
	s.workers.Wait()
	if err := s.node.Shutdown(); err != nil {
		slog.Error("cluster.shutdown_failed", "error", err)
	}
	_ = s.mux.Close()
}

func (s *clusterStack) serveMemberHTTP(handler http.Handler) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	srv := &http.Server{
		Handler: httpstream.EarlyResponses(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A pooled connection may outlive the membership it negotiated.
			if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 || !s.node.HasRaftMember(r.TLS.PeerCertificates[0].Subject.CommonName) {
				w.Header().Set("Connection", "close")
				http.Error(w, "not a cluster member", http.StatusForbidden)
				return
			}
			handler.ServeHTTP(w, r)
		})),
		ConnContext:       httpstream.ConnContext,
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	go func() {
		if err := srv.Serve(s.mux.Listener(transport.ALPNHTTP)); err != http.ErrServerClosed {
			slog.Error("cluster.http_listener_failed", "error", err)
		}
	}()
	return srv
}

func (s *clusterStack) snapshotCopies(srv *server.Server) *server.SnapshotCopies {
	return server.NewSnapshotCopies(srv, s.mux)
}

func checkCommandGate(st *store.Store, n *cluster.Node, typ string, version int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	members, err := st.ListMembers(ctx)
	if err != nil {
		return &store.ClusterUpgradePending{Type: typ, Version: version, Cause: err}
	}
	for _, m := range members {
		if m.CommandVersions[typ] < version {
			return &store.ClusterUpgradePending{Type: typ, Version: version, Cause: fmt.Errorf("node %s does not support it", m.Name)}
		}
	}
	// A configuration change and its accompanying member record are separate
	// log entries. Don't infer support from a peer whose metadata is missing.
	for _, peer := range n.State().Servers {
		if !containsMember(members, peer.Name) {
			return &store.ClusterUpgradePending{Type: typ, Version: version, Cause: fmt.Errorf("node %s has not advertised its command versions", peer.Name)}
		}
	}
	if len(members) == 0 {
		return &store.ClusterUpgradePending{Type: typ, Version: version, Cause: errors.New("membership has not been loaded")}
	}
	return nil
}

func containsMember(members []store.Member, name string) bool {
	for _, m := range members {
		if m.Name == name {
			return true
		}
	}
	return false
}

func (s *clusterStack) runStoreMaintenance(ctx context.Context, st *store.Store, id clusterIdentity, cfg *pkg.Config) {
	self := store.Member{
		Name: id.Name, Address: cfg.Cluster.Advertise, Role: id.Role, Version: version,
		CommandVersions: st.MaxCommandVersions(), SchemaVersion: st.SchemaVersion(),
	}
	advertised := false
	var capacity capacityAdvertiser
	if id.Role == "member" {
		self.Features = server.MemberFeatures()
		capacity = newCapacityAdvertiser(cfg)
	}
	var nextExpiry time.Time
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 2*time.Second)
		if !advertised && s.node.Barrier(attempt) == nil && s.node.HasRaftMember(id.Name) {
			members, err := st.ListMembers(attempt)
			if err == nil && containsMember(members, id.Name) {
				if err := st.UpsertMember(attempt, self); err != nil {
					slog.Debug("cluster.advertise_failed", "node", id.Name, "error", err)
				} else {
					advertised = true
				}
			}
		}
		if s.node.State().IsLeader {
			if err := migrateClusterStore(attempt, st, s.node); err != nil {
				slog.Debug("cluster.migration_waiting", "error", err)
			}
			if at := time.Now(); !at.Before(nextExpiry) {
				nextExpiry = at.Add(5 * time.Second)
				expireReservationLeases(attempt, st, at)
			}
		}
		if advertised && id.Role == "member" && s.node.HasRaftMember(id.Name) {
			capacity.refresh(attempt, st, id.Name)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func migrateClusterStore(ctx context.Context, st *store.Store, n *cluster.Node) error {
	db, build, err := st.PendingMigrations(ctx)
	if err != nil || db >= build {
		return err
	}
	if err := n.Barrier(ctx); err != nil {
		return err
	}
	members, err := st.ListMembers(ctx)
	if err != nil {
		return err
	}
	for _, m := range members {
		if m.SchemaVersion < build {
			return fmt.Errorf("node %s supports schema %d; waiting for %d", m.Name, m.SchemaVersion, build)
		}
	}
	if !n.State().IsLeader {
		return nil
	}
	return st.ApplyMigration(ctx, build)
}

func serveWitness(cfg *pkg.Config, admin server.LocalClusterAdmin) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	srv := serveControlSocket(cfg, server.WitnessControl(admin))
	<-ctx.Done()
	shut, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = srv.Shutdown(shut)
}

type localClusterAdmin struct {
	cfg    *pkg.Config
	st     *store.Store
	name   string
	stack  *clusterStack
	initMu sync.Mutex
}

func (a *localClusterAdmin) Init(ctx context.Context, cfg pkg.ClusterConfig) error {
	a.initMu.Lock()
	defer a.initMu.Unlock()
	exists, err := clusterStateExists(a.cfg.DataDir)
	if err != nil {
		return err
	}
	if a.stack != nil || exists {
		return fmt.Errorf("%w: cluster is already initialized; restart the daemon if it is still standalone", store.ErrConflict)
	}
	cfg.Role = "member"
	if err := cfg.Normalize(a.name); err != nil {
		return fmt.Errorf("%w: %w", server.ErrInvalidClusterConfig, err)
	}
	path, staged, err := stageClusterConfig(a.cfg, cfg)
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	var idBytes [16]byte
	rand.Read(idBytes[:])
	id := clusterIdentity{ID: hex.EncodeToString(idBytes[:]), Name: a.name, Role: cfg.Role, Bootstrap: true}
	ca, err := transport.NewCA(id.ID)
	if err != nil {
		return err
	}
	var keys clusterKeys
	keys.caCert, keys.caKey, err = ca.PEM()
	if err != nil {
		return err
	}
	nodeKey, csr, err := transport.NewNodeKey(a.name)
	if err != nil {
		return err
	}
	keys.nodeKey = nodeKey
	keys.nodeCert, err = ca.Sign(csr, a.name, cfg.Role, cluster.NodeCertLifetime)
	if err != nil {
		return err
	}
	agePath := filepath.Join(a.cfg.DataDir, "age.key")
	if _, _, err := secrets.EnsureKey(agePath); err != nil {
		return err
	}
	if err := os.Chmod(agePath, 0600); err != nil {
		return err
	}
	keys.ageKey, err = os.ReadFile(agePath)
	if err != nil {
		return err
	}
	if err := a.st.StampNode(ctx, a.name); err != nil {
		return err
	}
	if err := a.st.UpsertMember(ctx, store.Member{
		Name: a.name, Address: cfg.Advertise, Role: cfg.Role, Version: version,
		CommandVersions: a.st.MaxCommandVersions(), SchemaVersion: a.st.SchemaVersion(), JoinedAt: time.Now().UTC(),
		Features: server.MemberFeatures(),
	}); err != nil {
		return err
	}
	return publishCluster(a.cfg.DataDir, path, staged, id, keys)
}

func (a *localClusterAdmin) active() (*cluster.Node, error) {
	if a.stack == nil {
		return nil, fmt.Errorf("%w: cluster is not running; initialize it with cluster init or restart after configuration", store.ErrConflict)
	}
	return a.stack.node, nil
}

func (a *localClusterAdmin) CreateToken(ctx context.Context, role string, ttl time.Duration) (string, error) {
	if _, err := a.active(); err != nil {
		return "", err
	}
	return a.stack.join.CreateToken(ctx, role, ttl)
}

func (a *localClusterAdmin) List(ctx context.Context) ([]cluster.MemberStatus, error) {
	n, err := a.active()
	if err != nil {
		return nil, err
	}
	return n.MemberStatuses(ctx, a.st)
}

func (a *localClusterAdmin) SetCordoned(ctx context.Context, name string, cordon bool) error {
	if _, err := a.active(); err != nil {
		return err
	}
	return a.st.SetMemberCordoned(ctx, name, cordon)
}

func (a *localClusterAdmin) TransferLeadership(ctx context.Context, name string) error {
	n, err := a.active()
	if err != nil {
		return err
	}
	return n.TransferLeadership(ctx, name)
}

func (a *localClusterAdmin) Remove(ctx context.Context, name string) (server.LocalClusterRemoval, error) {
	var result server.LocalClusterRemoval
	n, err := a.active()
	if err != nil {
		return result, err
	}
	if err := n.Barrier(ctx); err != nil {
		return result, err
	}
	state := n.State()
	var target cluster.ServerState
	var voters int
	for _, peer := range state.Servers {
		if peer.Name == name {
			target = peer
		}
		if peer.Suffrage == "voter" {
			voters++
		}
	}
	if target.Name == "" {
		// Also lets an operator clear an enrollment that was interrupted
		// between claiming its member row and adding the Raft server.
		return result, a.st.RemoveMember(ctx, name)
	}
	if target.Suffrage == "voter" {
		if voters == 1 {
			return result, fmt.Errorf("%w: cannot remove the last voter", store.ErrConflict)
		}
		if (voters-1)%2 == 0 {
			result.Warning = fmt.Sprintf("removing %s leaves an even number of voters (%d)", name, voters-1)
		}
	}
	self := state.Name == name
	if self {
		// Once this certificate has been removed from Raft it cannot forward
		// the metadata removal. For other peers, revoke the certificate first.
		members, err := a.st.ListMembers(ctx)
		if err != nil {
			return result, err
		}
		if containsMember(members, name) {
			if err := a.st.RemoveMember(ctx, name); err != nil {
				return result, err
			}
		}
	}
	if err := n.Remove(ctx, name); err != nil {
		return result, err
	}
	if self {
		return result, nil
	}
	if err := a.st.RemoveMember(ctx, name); err != nil && !errors.Is(err, store.ErrNotFound) {
		return result, fmt.Errorf("Raft removed %s but its member record remains; rerun cluster remove %s: %w", name, name, err)
	}
	return result, nil
}
