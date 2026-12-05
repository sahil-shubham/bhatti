package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/cluster"
	"github.com/sahil-shubham/bhatti/pkg/cluster/transport"
	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

const copyTestPayload = "checkpoint and boot settings"
const copyTestSize = 1 << 20
const copyTestOwner = "usr_copy"

type snapshotArchiveEngine struct {
	*mockEngine
	dataDir      string
	holdExport   atomic.Bool
	rejectImport atomic.Bool
	probe        chan struct{}
}

func (e *snapshotArchiveEngine) Checkpoint(_ context.Context, _, _ string, _ int, name, root string) (any, error) {
	dir := filepath.Join(root, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.Create(filepath.Join(dir, "mem.snap"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := io.WriteString(f, copyTestPayload); err != nil {
		return nil, err
	}
	if err := f.Truncate(copyTestSize); err != nil {
		return nil, err
	}
	return json.RawMessage(`{"type":"memory","vcpus":1,"mem_mib":128}`), nil
}

func (e *snapshotArchiveEngine) ExportSnapshot(ctx context.Context, w io.Writer, dir string, _ []byte, _ engine.SnapshotExport) error {
	f, err := os.Open(filepath.Join(dir, "mem.snap"))
	if err != nil {
		return err
	}
	defer f.Close()
	if e.holdExport.Load() {
		if _, err := io.CopyN(w, f, int64(len(copyTestPayload))); err != nil {
			return err
		}
		// An early refusal or a dead recipient must unblock the sender
		// without needing a complete request body.
		<-ctx.Done()
		return ctx.Err()
	}
	_, err = io.Copy(w, f)
	return err
}

func (e *snapshotArchiveEngine) ImportSnapshot(_ context.Context, r io.Reader, staging string) (engine.SnapshotImport, error) {
	var hdr [len(copyTestPayload)]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return engine.SnapshotImport{}, err
	}
	select {
	case e.probe <- struct{}{}:
	default:
	}
	if e.rejectImport.Load() {
		return engine.SnapshotImport{}, engine.ErrSnapshotIncompatible
	}
	if string(hdr[:]) != copyTestPayload {
		return engine.SnapshotImport{}, engine.ErrBadSnapshotArchive
	}
	if err := os.Mkdir(staging, 0o700); err != nil {
		return engine.SnapshotImport{}, err
	}
	f, err := os.Create(filepath.Join(staging, "mem.snap"))
	if err != nil {
		return engine.SnapshotImport{}, err
	}
	_, writeErr := f.Write(hdr[:])
	n, copyErr := io.Copy(f, r)
	if err := errors.Join(writeErr, copyErr, f.Close()); err != nil {
		return engine.SnapshotImport{}, err
	}
	if n+int64(len(hdr)) != copyTestSize {
		return engine.SnapshotImport{}, engine.ErrBadSnapshotArchive
	}
	return engine.SnapshotImport{Type: "memory"}, nil
}

func (*snapshotArchiveEngine) PublishSnapshotImport(_ context.Context, staging, final string) error {
	return os.Rename(staging, final)
}

func (e *snapshotArchiveEngine) ResumeFromManifestJSON(ctx context.Context, dir string, _ []byte, name, _ string) (engine.SandboxInfo, error) {
	// Both nodes live in one process, so reading the source's directory
	// could otherwise accidentally pass despite being wrong on two hosts.
	if filepath.Dir(filepath.Dir(dir)) != filepath.Join(e.dataDir, "snapshots") {
		return engine.SandboxInfo{}, fmt.Errorf("resumed a different member's directory: %s", dir)
	}
	payload, err := os.ReadFile(filepath.Join(dir, "mem.snap"))
	if err != nil {
		return engine.SandboxInfo{}, err
	}
	if len(payload) != copyTestSize || !strings.HasPrefix(string(payload[:len(copyTestPayload)]), copyTestPayload) {
		return engine.SandboxInfo{}, errors.New("resumed an incomplete snapshot copy")
	}
	return e.Create(ctx, engine.SandboxSpec{Name: name, CPUs: 1, MemoryMB: 128})
}

type snapshotCopyTestNode struct {
	name, dir, addr string
	mux             transport.Mux
	raft            *cluster.Node
	st              *store.Store
	srv             *Server
	copies          *SnapshotCopies
	eng             *snapshotArchiveEngine
	listener        *http.Server
	done            chan error
	attemptTime     atomic.Pointer[time.Time]
}

func (n *snapshotCopyTestNode) start(t *testing.T, ca *transport.CA, bootstrap bool) {
	t.Helper()
	ctx := t.Context()
	caCert, _, err := ca.PEM()
	requireCopyOK(t, err)
	key, csr, err := transport.NewNodeKey(n.name)
	requireCopyOK(t, err)
	cert, err := ca.Sign(csr, n.name, "member", time.Hour)
	requireCopyOK(t, err)
	listen := n.addr
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	n.mux, err = transport.Listen(transport.Config{
		Listen: listen, CAPEM: caCert, CertPEM: cert, KeyPEM: key,
		IsMember: func(name string) bool { return name == "copy-a" || name == "copy-b" },
	})
	requireCopyOK(t, err)
	httpListener := n.mux.Listener(transport.ALPNHTTP)
	n.addr = httpListener.Addr().String()
	db := filepath.Join(n.dir, "state.db")
	if bootstrap {
		n.st, err = store.New(ctx, db)
		requireCopyOK(t, err)
		requireCopyOK(t, n.st.UpsertMember(ctx, n.member()))
		requireCopyOK(t, n.st.CreateUser(ctx, store.User{
			ID: copyTestOwner, Name: "copy-user", APIKeyHash: sha256Hex(testAPIKey),
			MaxSandboxes: 10, MaxCPUsPerSandbox: 2, MaxMemoryMBPerSandbox: 1024,
		}))
		requireCopyOK(t, n.st.CreateSandbox(ctx, store.Sandbox{
			ID: "copy-source", Name: "source", CreatedBy: copyTestOwner, Node: n.name,
			EngineID: "source-vm", Status: "running",
		}))
	} else {
		n.st, err = store.OpenClustered(ctx, db)
		requireCopyOK(t, err)
	}
	n.raft, err = cluster.Start(cluster.NodeConfig{
		Name: n.name, DataDir: n.dir, Advertise: n.addr, Mux: n.mux, SM: n.st, Bootstrap: bootstrap,
	})
	requireCopyOK(t, err)
	n.st.SetReplicator(n.raft)
	n.st.SetProposer(n.name)
	n.eng = &snapshotArchiveEngine{mockEngine: newMockEngine(), dataDir: n.dir, probe: make(chan struct{}, 1)}
	n.srv = New(n.eng, n.st, n.dir, WithNodeName(n.name), WithClusterBarrier(n.raft.Barrier))
	n.copies = NewSnapshotCopies(n.srv, n.mux)
	h := n.copies.MemberHandler(n.srv)
	listener := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if at := n.attemptTime.Load(); at != nil {
			r = r.WithContext(store.WithTime(r.Context(), *at))
		}
		h.ServeHTTP(w, r)
	})}
	n.listener = listener
	done := make(chan error, 1)
	n.done = done
	go func() { done <- listener.Serve(httpListener) }()
}

func (n *snapshotCopyTestNode) stop(t *testing.T) {
	t.Helper()
	if n.listener != nil {
		requireCopyOK(t, n.listener.Close())
		if err := <-n.done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("member HTTP listener: %v", err)
		}
		n.listener = nil
	}
	if n.srv != nil {
		n.srv.Close()
		n.srv = nil
	}
	if n.raft != nil {
		requireCopyOK(t, n.raft.Shutdown())
		n.raft = nil
	}
	if n.mux != nil {
		requireCopyOK(t, n.mux.Close())
		n.mux = nil
	}
	if n.st != nil {
		requireCopyOK(t, n.st.Close())
		n.st = nil
	}
}

func (n *snapshotCopyTestNode) member() store.Member {
	return store.Member{Name: n.name, Role: "member", Address: n.addr}
}

func (n *snapshotCopyTestNode) ready(t *testing.T, ctx context.Context) {
	t.Helper()
	requireCopyOK(t, n.raft.Barrier(ctx))
	n.srv.clusterReady.Store(true)
}

func (n *snapshotCopyTestNode) request(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	rec := httptest.NewRecorder()
	n.srv.ServeHTTP(rec, req)
	return rec
}

func (n *snapshotCopyTestNode) checkpoint(t *testing.T, ctx context.Context, name string) store.SnapshotRecord {
	t.Helper()
	res := n.request(ctx, http.MethodPost, "/sandboxes/copy-source/checkpoint", fmt.Sprintf(`{"name":%q}`, name))
	if res.Code != http.StatusCreated {
		t.Fatalf("checkpoint %s: %d %s", name, res.Code, res.Body)
	}
	var snap store.SnapshotRecord
	requireCopyOK(t, json.NewDecoder(res.Body).Decode(&snap))
	return snap
}

func requireCopyOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func assertReadyCopies(t *testing.T, ctx context.Context, st *store.Store, id string, want ...string) {
	t.Helper()
	got, err := st.ReadyCopyNodes(ctx, id)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("ready copies of %s = %v, %v; want %v", id, got, err, want)
	}
}

func TestSnapshotCopiesAcrossMembers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	ca, err := transport.NewCA("snapshot-test")
	requireCopyOK(t, err)
	a := &snapshotCopyTestNode{name: "copy-a", dir: t.TempDir()}
	b := &snapshotCopyTestNode{name: "copy-b", dir: t.TempDir()}
	t.Cleanup(func() { a.stop(t) })
	t.Cleanup(func() { b.stop(t) })
	a.start(t, ca, true)
	b.start(t, ca, false)
	requireCopyOK(t, a.raft.AddMember(ctx, b.name, b.addr, false))
	requireCopyOK(t, a.st.UpsertMember(ctx, b.member()))
	a.ready(t, ctx)
	b.ready(t, ctx)

	t.Run("ready, local resume, and down holder deletion", func(t *testing.T) {
		golden := a.checkpoint(t, ctx, "golden")
		assertReadyCopies(t, ctx, a.st, golden.ID, a.name)
		// The public API must not share the cluster's upload route.
		if res := b.request(ctx, http.MethodPost, cluster.SnapshotCopyPath+"?id="+golden.ID, copyTestPayload); res.Code != http.StatusNotFound {
			t.Fatalf("public copy endpoint: %d %s", res.Code, res.Body)
		}
		requireCopyOK(t, a.copies.replicate(ctx))
		assertReadyCopies(t, ctx, b.st, golden.ID, a.name, b.name)
		if snaps, err := b.st.ListSnapshots(ctx, copyTestOwner); err != nil || len(snaps) != 1 || snaps[0].SizeMB != golden.SizeMB || golden.SizeMB != 1 {
			t.Fatalf("copy changed the logical snapshot list or size: %+v, %v", snaps, err)
		}
		res := b.request(ctx, http.MethodPost, "/snapshots/golden/resume", `{"name":"restored"}`)
		if res.Code != http.StatusCreated {
			t.Fatalf("resume from copy: %d %s", res.Code, res.Body)
		}
		copyFile := filepath.Join(b.srv.snapshotReplicaDir(copyTestOwner, golden.ID), "mem.snap")
		b.stop(t)
		requireCopyOK(t, a.st.SetMemberDown(ctx, b.name, true))
		res = a.request(ctx, http.MethodDelete, "/snapshots/golden", "")
		if res.Code != http.StatusOK {
			t.Fatalf("delete with a down copy holder: %d %s", res.Code, res.Body)
		}
		requireCopyOK(t, a.copies.reap(ctx))
		if _, err := os.Stat(filepath.Join(a.dir, "snapshots", copyTestOwner, "golden", "mem.snap")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("original survived reaping: %v", err)
		}
		assertReadyCopies(t, ctx, a.st, golden.ID)
		if _, err := os.Stat(copyFile); err != nil {
			t.Fatalf("another node removed the down member's files: %v", err)
		}
		b.start(t, ca, false)
		b.ready(t, ctx)
		requireCopyOK(t, a.st.SetMemberDown(ctx, b.name, false))
		requireCopyOK(t, b.copies.reap(ctx))
		if _, err := os.Stat(copyFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("returned member did not reap its local copy: %v", err)
		}
		if _, err := a.st.ReadyCopyNodes(ctx, golden.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("snapshot was not cleared after the last acknowledgement: %v", err)
		}
	})

	t.Run("incompatible probe stops the upload", func(t *testing.T) {
		snap := a.checkpoint(t, ctx, "incompatible")
		a.eng.holdExport.Store(true)
		defer a.eng.holdExport.Store(false)
		b.eng.rejectImport.Store(true)
		defer b.eng.rejectImport.Store(false)
		requireCopyOK(t, a.copies.replicate(ctx))
		assertReadyCopies(t, ctx, b.st, snap.ID, a.name)
		jobs, err := a.st.SnapshotCopiesToSend(ctx, a.name, b.name, time.Now().Add(store.SnapshotCopyLease))
		requireCopyOK(t, err)
		if len(jobs) != 0 {
			t.Fatalf("incompatibility was not persisted (the upload became eligible again): %+v", jobs)
		}
	})

	t.Run("interrupted upload retries after target restart", func(t *testing.T) {
		snap := a.checkpoint(t, ctx, "interrupted")
		jobs, err := a.st.SnapshotCopiesToSend(ctx, a.name, b.name, time.Now())
		requireCopyOK(t, err)
		if len(jobs) != 1 || jobs[0].ID != snap.ID {
			t.Fatalf("pending copy jobs: %+v", jobs)
		}
		// Let the first attempt reach an expired lease without sleeping for
		// the production timeout, then cut its real TLS connection mid-body.
		at := time.Now().Add(-store.SnapshotCopyLease - time.Second)
		b.attemptTime.Store(&at)
		defer b.attemptTime.Store(nil)
		a.eng.holdExport.Store(true)
		defer a.eng.holdExport.Store(false)
		select {
		case <-b.eng.probe: // From the incompatible upload above.
		default:
		}
		done := make(chan error, 1)
		go func() { done <- a.copies.send(ctx, b.member(), jobs[0]) }()
		select {
		case <-b.eng.probe:
		case <-ctx.Done():
			t.Fatal("target never received the checkpoint header")
		}
		assertReadyCopies(t, ctx, a.st, snap.ID, a.name)
		b.stop(t)
		if err := <-done; err == nil {
			t.Fatal("an incomplete stream was acknowledged")
		}
		b.attemptTime.Store(nil)
		a.eng.holdExport.Store(false)
		b.start(t, ca, false)
		b.ready(t, ctx)
		requireCopyOK(t, a.copies.replicate(ctx))
		assertReadyCopies(t, ctx, b.st, snap.ID, a.name, b.name)
	})

	t.Run("a legacy snapshot copies from its original node", func(t *testing.T) {
		root := filepath.Join(a.dir, "snapshots", copyTestOwner)
		requireCopyOK(t, os.MkdirAll(root, 0o700))
		manifest, err := a.eng.Checkpoint(ctx, "source-vm", copyTestOwner, 0, "legacy", root)
		requireCopyOK(t, err)
		data, err := json.Marshal(manifest)
		requireCopyOK(t, err)
		snap, _ := newSnapshotRecord(copyTestOwner, "legacy", "", filepath.Join(root, "legacy"), data)
		// A write by the old standalone daemon can land between init and restart.
		requireCopyOK(t, a.st.StampNode(ctx, a.name))
		requireCopyOK(t, a.st.CreateSnapshot(ctx, snap))
		assertReadyCopies(t, ctx, a.st, snap.ID, "")
		requireCopyOK(t, a.st.SetMemberDown(ctx, b.name, true))
		requireCopyOK(t, a.copies.replicate(ctx))
		assertReadyCopies(t, ctx, a.st, snap.ID, "")
		requireCopyOK(t, a.st.SetMemberDown(ctx, b.name, false))
		requireCopyOK(t, a.copies.replicate(ctx))
		assertReadyCopies(t, ctx, b.st, snap.ID, a.name, b.name)
		record, err := b.st.GetSnapshot(ctx, copyTestOwner, "legacy")
		requireCopyOK(t, err)
		if record.Node != a.name {
			t.Fatalf("registering the copy did not pin the original owner: %q", record.Node)
		}
	})
}
