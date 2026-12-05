package krucible

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/gateway"
)

// portableEngine is an Engine with only what snapshot export and import use,
// on a data dir of its own: base is its base image, and check is the body of
// the shell script standing in for `bhatti-vmm check-checkpoint <dir>`. Each
// call logs the directory's listing to check.log next to the script.
func portableEngine(t *testing.T, base, check string) *Engine {
	t.Helper()
	root := t.TempDir()
	vmm := filepath.Join(root, "bhatti-vmm")
	script := "#!/bin/sh\nls \"$2\" >> " + filepath.Join(root, "check.log") + "\n" + check + "\n"
	if err := os.WriteFile(vmm, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(root, "data")
	if err := os.MkdirAll(filepath.Join(data, "snapshots"), 0o700); err != nil {
		t.Fatal(err)
	}
	return &Engine{
		cfg:  Config{DataDir: data, BaseImage: base, VMMBinary: vmm},
		caps: VMMCapabilities{Pause: true, Checkpoint: true},
	}
}

func checkLog(e *Engine) string {
	b, _ := os.ReadFile(filepath.Join(filepath.Dir(e.cfg.VMMBinary), "check.log"))
	return string(b)
}

// writeBase writes a raw base image whose contents depend on seed.
func writeBase(t *testing.T, path string, seed byte) []byte {
	t.Helper()
	data := make([]byte, 3<<20)
	for i := range data {
		data[i] = byte(i*7) ^ seed
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return data
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeSnapshot lays out a snapshot directory as Checkpoint leaves one: for a
// memory snapshot a checkpoint and a sparse RAM image, then a root overlay
// over base holding the sandbox's writes, and a data volume.
func fakeSnapshot(t *testing.T, e *Engine, base, typ string) (string, krucibleSnapManifest) {
	t.Helper()
	parent := filepath.Join(e.cfg.DataDir, "snapshots", "u1")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(parent, "dev-ready-")
	if err != nil {
		t.Fatal(err)
	}
	if typ == "memory" {
		writeFile(t, filepath.Join(dir, checkpointFile), append([]byte("KRUNCKPT"), bytes.Repeat([]byte{7, 1}, 2048)...))
		mem, err := os.Create(filepath.Join(dir, memoryFile))
		if err != nil {
			t.Fatal(err)
		}
		if err := mem.Truncate(64 << 20); err != nil {
			t.Fatal(err)
		}
		mem.WriteAt(bytes.Repeat([]byte("ram!"), 2048), 1<<20)
		mem.WriteAt(bytes.Repeat([]byte("tmpfs"), 800), 40<<20)
		mem.Close()
	}
	fi, err := os.Stat(base)
	if err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(dir, "rootfs.qcow2")
	if err := createQcow2Overlay(disk, base, uint64(fi.Size())); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(disk, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteAt([]byte("what the sandbox wrote"), 5*qcow2ClusterSize)
	f.Close()
	m := krucibleSnapManifest{
		Arch: hostSnapshotArch(), Type: typ, Vcpus: 2, MemMiB: 64,
		DiskFile: "rootfs.qcow2", DiskFormat: "qcow2", ConfigFile: "config.ext4",
		Token: "agent-token", KernelImage: "/opt/bhatti/vmlinux",
	}
	if typ == "memory" {
		writeFile(t, filepath.Join(dir, "vol0.img"), bytes.Repeat([]byte("volume"), 300_000))
		m.Volumes = []snapVolume{{File: "vol0.img", Format: "raw", ReadOnly: true}}
		m.NetPolicy = &gateway.NetPolicyWire{Default: "deny", AllowHosts: []string{"api.example.com"}}
	}
	return dir, m
}

func exportArchive(t *testing.T, e *Engine, dir string, m krucibleSnapManifest, includeBase bool) []byte {
	t.Helper()
	raw, _ := json.Marshal(m)
	var buf bytes.Buffer
	if err := e.ExportSnapshot(context.Background(), &buf, dir, raw, engine.SnapshotExport{Name: "dev-ready", IncludeBase: includeBase}); err != nil {
		t.Fatalf("export: %v", err)
	}
	return buf.Bytes()
}

func importArchive(e *Engine, archive []byte) (string, engine.SnapshotImport, error) {
	dest := filepath.Join(e.cfg.DataDir, "snapshots", "import-1.tmp")
	imp, err := e.ImportSnapshot(context.Background(), bytes.NewReader(archive), dest)
	return dest, imp, err
}

func tryBasesLock(dataDir string, how int) error {
	f, err := openBasesLock(dataDir)
	if err != nil {
		return err
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
}

func requireBasesLease(t *testing.T, dataDir string, held bool) {
	t.Helper()
	err := tryBasesLock(dataDir, syscall.LOCK_EX)
	if held && !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("exclusive bases probe = %v, want a held shared lease", err)
	}
	if held {
		if err := tryBasesLock(dataDir, syscall.LOCK_SH); err != nil {
			t.Fatalf("held bases lease is not shared: %v", err)
		}
	}
	if !held && err != nil {
		t.Fatalf("bases lease was not released: %v", err)
	}
}

type gatedExportWriter struct {
	bytes.Buffer
	entered  chan struct{}
	release  chan struct{}
	first    sync.Once
	released sync.Once
	err      error
}

func newGatedExportWriter(t *testing.T, err error) *gatedExportWriter {
	t.Helper()
	w := &gatedExportWriter{entered: make(chan struct{}), release: make(chan struct{}), err: err}
	t.Cleanup(w.unblock)
	return w
}

func (w *gatedExportWriter) Write(p []byte) (int, error) {
	w.first.Do(func() {
		close(w.entered)
		<-w.release
	})
	if w.err != nil {
		return 0, w.err
	}
	return w.Buffer.Write(p)
}

func (w *gatedExportWriter) unblock() {
	w.released.Do(func() { close(w.release) })
}

func waitForExportWrite(t *testing.T, ctx context.Context, w *gatedExportWriter, done <-chan error) {
	t.Helper()
	select {
	case <-w.entered:
	case err := <-done:
		t.Fatalf("export returned before reaching its writer: %v", err)
	case <-ctx.Done():
		t.Fatalf("export never reached its writer: %v", ctx.Err())
	}
}

func TestPublishSnapshotImportFailureReleasesLock(t *testing.T) {
	e := portableEngine(t, "", "exit 0")
	parent := filepath.Join(e.cfg.DataDir, "snapshots", "u1")
	staging, final := filepath.Join(parent, "import-failed.tmp"), filepath.Join(parent, "taken")
	writeFile(t, filepath.Join(staging, snapshotManifestFile), []byte("{}"))
	writeFile(t, final, []byte("existing snapshot"))
	if err := e.PublishSnapshotImport(t.Context(), staging, final); err == nil {
		t.Fatal("publication replaced a non-directory destination")
	}
	requireBasesLease(t, e.cfg.DataDir, false)
	if got, err := os.ReadFile(final); err != nil || string(got) != "existing snapshot" {
		t.Fatalf("failed publication changed the existing destination: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(staging, snapshotManifestFile)); err != nil {
		t.Fatalf("failed rename lost its completed staging root: %v", err)
	}
	if err := os.Remove(final); err != nil {
		t.Fatal(err)
	}
	if err := e.PublishSnapshotImport(t.Context(), staging, final); err != nil {
		t.Fatalf("publication could not proceed after the failed rename: %v", err)
	}
	requireBasesLease(t, e.cfg.DataDir, false)
	mustNotExist(t, staging)
}

func TestExportSnapshotLockWaitHonorsContextBeforePlanning(t *testing.T) {
	e := portableEngine(t, "", "exit 0")
	release, err := lockBases(e.cfg.DataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dir := filepath.Join(e.cfg.DataDir, "snapshots", "u1", "missing")
	var buf bytes.Buffer
	if err := e.ExportSnapshot(ctx, &buf, dir, []byte("{"), engine.SnapshotExport{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("export planned a snapshot before its canceled lock wait: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("export wrote %d bytes before acquiring its lease", buf.Len())
	}
	release()
	requireBasesLease(t, e.cfg.DataDir, false)
	if err := e.ExportSnapshot(t.Context(), &buf, dir, []byte("{"), engine.SnapshotExport{}); err == nil {
		t.Fatal("export accepted an invalid snapshot")
	}
	requireBasesLease(t, e.cfg.DataDir, false)
}

func TestExportSnapshotPinsThroughFinalFlush(t *testing.T) {
	e := portableEngine(t, "", "exit 0")
	dir := filepath.Join(e.cfg.DataDir, "snapshots", "u1", "small")
	writeFile(t, filepath.Join(dir, "rootfs.img"), []byte("standalone raw disk"))
	m := krucibleSnapManifest{
		Arch: hostSnapshotArch(), Type: "filesystem", Vcpus: 1, MemMiB: 64,
		DiskFile: "rootfs.img", DiskFormat: "raw",
	}
	if err := writeSnapshotManifest(dir, m); err != nil {
		t.Fatal(err)
	}
	am, paths, err := e.planExport(dir, nil, engine.SnapshotExport{Name: "small"})
	if err != nil {
		t.Fatal(err)
	}
	sources := make([]*os.File, 0, len(paths))
	for _, path := range paths {
		src, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		sources = append(sources, src)
	}
	// Establish that this fixture fits in the encoder's buffer: its first
	// downstream write can only come from the final zstd Close.
	var control bytes.Buffer
	zw, err := zstd.NewWriter(&control)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeArchive(t.Context(), zw, am, sources); err != nil {
		zw.Close()
		t.Fatal(err)
	}
	if control.Len() != 0 {
		zw.Close()
		t.Fatal("small export reached its writer before the final flush")
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	for _, outcome := range []string{"success", "writer-error"} {
		t.Run(outcome, func(t *testing.T) {
			var writeErr error
			if outcome == "writer-error" {
				writeErr = errors.New("final zstd flush failed")
			}
			w := newGatedExportWriter(t, writeErr)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- e.ExportSnapshot(ctx, w, dir, nil, engine.SnapshotExport{Name: "small"})
			}()
			waitForExportWrite(t, ctx, w, done)
			requireBasesLease(t, e.cfg.DataDir, false)
			w.unblock()
			select {
			case err := <-done:
				if !errors.Is(err, writeErr) {
					t.Fatalf("final zstd flush returned %v, want %v", err, writeErr)
				}
			case <-ctx.Done():
				t.Fatalf("final flush did not finish after its writer was released: %v", ctx.Err())
			}
			requireBasesLease(t, e.cfg.DataDir, false)
			if writeErr == nil {
				zr, err := zstd.NewReader(bytes.NewReader(w.Bytes()))
				if err != nil {
					t.Fatal(err)
				}
				defer zr.Close()
				if _, err := io.Copy(io.Discard, zr); err != nil {
					t.Fatalf("successful final flush left a truncated zstd frame: %v", err)
				}
			}
		})
	}
}

func fileSum(t *testing.T, path string) string {
	t.Helper()
	sum, _, err := hashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists after a refused import (%v)", path, err)
	}
}

func TestSnapshotBootArchiveRoundTrip(t *testing.T) {
	const boot = "{\n \"env\":{\"API_TOKEN\":\"sensitive\"},\"files\":{\"/etc/app.conf\":{\"content\":\"aGkK\"}},\"init\":\"serve\"\n}\n"
	src := portableEngine(t, "", "exit 0")
	dir := filepath.Join(src.cfg.DataDir, "snapshots", "u1", "boot")
	writeFile(t, filepath.Join(dir, "rootfs.img"), []byte("standalone raw disk"))
	writeFile(t, filepath.Join(dir, checkpointFile), []byte("checkpoint"))
	writeFile(t, filepath.Join(dir, memoryFile), []byte("memory"))
	m := krucibleSnapManifest{Type: "memory", Vcpus: 1, MemMiB: 1, DiskFile: "rootfs.img", DiskFormat: "raw"}
	if err := writeSnapshotManifest(dir, m); err != nil {
		t.Fatal(err)
	}

	t.Run("older archive without boot metadata", func(t *testing.T) {
		dest, imp, err := importArchive(portableEngine(t, "", "exit 0"), exportArchive(t, src, dir, m, false))
		if err != nil || imp.Type != "memory" {
			t.Fatalf("import without boot metadata: type %q, %v", imp.Type, err)
		}
		mustNotExist(t, filepath.Join(dest, snapshotBootFile))
	})

	t.Run("boot metadata stays private and unchanged", func(t *testing.T) {
		writeFile(t, filepath.Join(dir, snapshotBootFile), []byte(boot))
		archive := exportArchive(t, src, dir, m, false)
		dest, _, err := importArchive(portableEngine(t, "", "exit 0"), archive)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dest, snapshotBootFile)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != boot {
			t.Fatal("boot settings changed in transit")
		}
		for p, want := range map[string]os.FileMode{path: 0o600, dest: 0o700} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != want {
				t.Fatalf("%s mode = %o, want %o", p, got, want)
			}
		}

		// A v3 reader validates the original manifest shape and exact file
		// sequence, then drains everything after tar EOF for the checksum.
		zr, err := zstd.NewReader(bytes.NewReader(archive))
		if err != nil {
			t.Fatal(err)
		}
		defer zr.Close()
		tr := tar.NewReader(zr)
		if hdr, err := tr.Next(); err != nil || hdr.Name != archiveManifestFile {
			t.Fatalf("v3 manifest entry: %v, %v", hdr, err)
		}
		var legacy struct {
			Format int
			Files  []archiveFile
		}
		if err := json.NewDecoder(tr).Decode(&legacy); err != nil {
			t.Fatal(err)
		}
		want := []string{checkpointFile, memoryFile, m.DiskFile}
		if legacy.Format != 3 || len(legacy.Files) != len(want) {
			t.Fatalf("v3 reader expected format 3 and %v; got format %d and %v", want, legacy.Format, legacy.Files)
		}
		for i, name := range want {
			hdr, err := tr.Next()
			if err != nil || legacy.Files[i].Name != name || hdr.Name != name || hdr.Typeflag != tar.TypeReg || hdr.Size != legacy.Files[i].Size {
				t.Fatalf("v3 reader expected %s, found %v, %v", name, hdr, err)
			}
		}
		if hdr, err := tr.Next(); err != io.EOF {
			t.Fatalf("v3 reader expected tar EOF, got %v, %v", hdr, err)
		}
		if _, err := io.Copy(io.Discard, zr); err != nil {
			t.Fatalf("v3 reader could not drain the zstd stream: %v", err)
		}
	})
}

// TestSnapshotMovesToAnotherHost exports a memory snapshot and imports it on
// a host that keeps the same base image under another name: every file
// arrives intact (guest RAM still sparse), the root disk now backs onto that
// host's copy, the manifest keeps the network posture and drops host paths,
// and the CPU check ran before the RAM image arrived.
func TestSnapshotMovesToAnotherHost(t *testing.T) {
	baseA := filepath.Join(t.TempDir(), "images", "rootfs-minimal-amd64.ext4")
	data := writeBase(t, baseA, 1)
	a := portableEngine(t, baseA, "exit 0")
	dir, m := fakeSnapshot(t, a, baseA, "memory")
	archive := exportArchive(t, a, dir, m, false)

	b := portableEngine(t, "", "exit 0")
	baseB := filepath.Join(b.cfg.DataDir, "images", "rootfs-minimal-amd64-renamed.ext4")
	writeFile(t, baseB, data)
	dest, imp, err := importArchive(b, archive)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if imp.Name != "dev-ready" || imp.Type != "memory" {
		t.Fatalf("imported %+v", imp)
	}
	for _, name := range []string{checkpointFile, memoryFile, "vol0.img"} {
		if got, want := fileSum(t, filepath.Join(dest, name)), fileSum(t, filepath.Join(dir, name)); got != want {
			t.Fatalf("%s changed on the way", name)
		}
	}
	if got, err := qcow2Backing(filepath.Join(dest, "rootfs.qcow2")); err != nil || got != baseB {
		t.Fatalf("root disk backs onto %q (%v), want this host's %s", got, err, baseB)
	}
	src, _ := os.ReadFile(filepath.Join(dir, "rootfs.qcow2"))
	got, _ := os.ReadFile(filepath.Join(dest, "rootfs.qcow2"))
	if len(got) != len(src) || !bytes.Equal(got[qcow2ClusterSize:], src[qcow2ClusterSize:]) {
		t.Fatal("the root disk's clusters changed on the way")
	}
	fi, err := os.Stat(filepath.Join(dest, memoryFile))
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Blocks*512 > 8<<20 {
		t.Fatalf("memory.bin landed with %d bytes allocated for 2 pages of data", st.Blocks*512)
	}

	var got2 krucibleSnapManifest
	if err := json.Unmarshal(imp.ManifestJSON, &got2); err != nil {
		t.Fatal(err)
	}
	if got2.KernelImage != "" || got2.Token != "agent-token" || got2.Vcpus != 2 || got2.MemMiB != 64 ||
		got2.NetPolicy == nil || got2.NetPolicy.Default != "deny" || len(got2.NetPolicy.AllowHosts) != 1 ||
		len(got2.Volumes) != 1 || !got2.Volumes[0].ReadOnly {
		t.Fatalf("imported manifest %+v", got2)
	}
	if bytes.Contains(archiveManifestBytes(t, archive), []byte(baseA)) {
		t.Fatal("the archive names the exporting host's base image path")
	}
	if log := checkLog(b); log != checkpointFile+"\n" {
		t.Fatalf("checkpoint check saw %q; want it to run with only %s received", log, checkpointFile)
	}
}

func archiveManifestBytes(t *testing.T, archive []byte) []byte {
	t.Helper()
	zr, err := zstd.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(tr)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestSnapshotImportNeedsTheBaseImage: a host without the base is refused,
// naming the image; carried in the archive, the base is kept for later
// imports, which then find it by content.
func TestSnapshotImportNeedsTheBaseImage(t *testing.T) {
	baseA := filepath.Join(t.TempDir(), "rootfs.ext4")
	writeBase(t, baseA, 1)
	sum := fileSum(t, baseA)
	a := portableEngine(t, baseA, "exit 0")
	dir, m := fakeSnapshot(t, a, baseA, "filesystem")
	without := exportArchive(t, a, dir, m, false)

	other := filepath.Join(t.TempDir(), "rootfs.ext4")
	writeBase(t, other, 2) // same size, other contents
	b := portableEngine(t, other, "exit 0")
	dest, _, err := importArchive(b, without)
	if !errors.Is(err, engine.ErrSnapshotIncompatible) ||
		!strings.Contains(err.Error(), "missing base image sha256:"+sum+" (rootfs.ext4") ||
		!strings.Contains(err.Error(), "--include-base") {
		t.Fatalf("import without the base: %v", err)
	}
	mustNotExist(t, dest)

	if _, _, err := importArchive(b, exportArchive(t, a, dir, m, true)); err != nil {
		t.Fatalf("import with the base: %v", err)
	}
	// Named after the base on the exporting host, and by content.
	kept := filepath.Join(b.cfg.DataDir, "images", "bases", baseName("rootfs", sum))
	if got := fileSum(t, kept); got != sum {
		t.Fatalf("kept base has sha256 %s, want %s", got, sum)
	}
	if fi, err := os.Stat(kept); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o644 {
		t.Fatalf("kept base mode %v; sandboxes' VMMs read it, want 0644", fi.Mode())
	}
	if got, err := qcow2Backing(filepath.Join(dest, "rootfs.qcow2")); err != nil || got != kept {
		t.Fatalf("root disk backs onto %q (%v), want %s", got, err, kept)
	}
	os.RemoveAll(dest)
	if _, _, err := importArchive(b, without); err != nil {
		t.Fatalf("import without the base after one that carried it: %v", err)
	}
	if got, _ := qcow2Backing(filepath.Join(dest, "rootfs.qcow2")); got != kept {
		t.Fatalf("root disk backs onto %q, want the kept %s", got, kept)
	}
}

// TestSnapshotImportNamesTheBaseNotTheTier: on a host whose tier name is a
// symlink to its base, an imported root disk names the base itself, so the
// next image update (which re-points the tier) doesn't move it; and a kept
// base never replaces another image already under its name.
func TestSnapshotImportNamesTheBaseNotTheTier(t *testing.T) {
	baseA := filepath.Join(t.TempDir(), "rootfs-minimal-amd64.ext4")
	data := writeBase(t, baseA, 1)
	a := portableEngine(t, baseA, "exit 0")
	dir, m := fakeSnapshot(t, a, baseA, "filesystem")

	b := portableEngine(t, "", "exit 0")
	tier := filepath.Join(b.cfg.DataDir, "images", "rootfs-minimal-amd64.ext4")
	b.cfg.BaseImage = tier
	writeFile(t, tier, data)
	if _, err := MigrateImages(b.cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	base, err := resolveBasePath(tier)
	if err != nil || base == tier {
		t.Fatalf("tier resolves to %q (%v)", base, err)
	}
	dest, _, err := importArchive(b, exportArchive(t, a, dir, m, false))
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if got := backingOf(t, filepath.Join(dest, "rootfs.qcow2")); got != base {
		t.Fatalf("root disk backs onto %q, want the base %s (not the tier name)", got, base)
	}

	// The archive's base is kept under its content name; a different image
	// already there under that name (a 64-bit hash prefix collision) is left
	// alone and the import refused.
	c := portableEngine(t, "", "exit 0")
	sum := fileSum(t, baseA)
	squatter := filepath.Join(c.cfg.DataDir, "images", "bases", baseName("rootfs-minimal-amd64", sum))
	other := writeBase(t, squatter, 9)
	if _, _, err := importArchive(c, exportArchive(t, a, dir, m, true)); err == nil || !strings.Contains(err.Error(), "already holds another image") {
		t.Fatalf("import over a different image under the base's name: %v", err)
	}
	if got, _ := os.ReadFile(squatter); !bytes.Equal(got, other) {
		t.Fatal("an image under bases/ was overwritten")
	}
}

type archiveEntry struct {
	name string
	data []byte
}

// craftArchive packs entries after the manifest am, as an export would.
func craftArchive(t *testing.T, am archiveManifest, entries []archiveEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	manifest, _ := json.Marshal(am)
	for _, e := range append([]archiveEntry{{archiveManifestFile, manifest}}, entries...) {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o600, Size: int64(len(e.data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write(e.data)
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

// smallArchive is a minimal, valid memory snapshot archive over base, as its
// manifest and entries, to damage one way at a time.
func smallArchive(t *testing.T, base string) (archiveManifest, []archiveEntry) {
	t.Helper()
	ckpt := []byte("KRUNCKPT checkpoint")
	sum := sha256.Sum256(ckpt)
	fi, _ := os.Stat(base)
	disk := filepath.Join(t.TempDir(), "rootfs.qcow2")
	if err := createQcow2Overlay(disk, base, uint64(fi.Size())); err != nil {
		t.Fatal(err)
	}
	diskData, _ := os.ReadFile(disk)
	entries := []archiveEntry{{checkpointFile, ckpt}, {memoryFile, make([]byte, 8192)}, {"rootfs.qcow2", diskData}}
	am := archiveManifest{
		Format: archiveFormat, Name: "small", OS: runtime.GOOS, Arch: hostSnapshotArch(),
		Snapshot: krucibleSnapManifest{Arch: hostSnapshotArch(), Type: "memory", Vcpus: 1, MemMiB: 1, DiskFile: "rootfs.qcow2", DiskFormat: "qcow2", Token: "t"},
		Base:     &archiveBase{SHA256: fileSum(t, base), Size: fi.Size(), Name: "rootfs.ext4"},
	}
	for _, e := range entries {
		f := archiveFile{Name: e.name, Size: int64(len(e.data))}
		if e.name == checkpointFile {
			f.SHA256 = hex.EncodeToString(sum[:])
		}
		am.Files = append(am.Files, f)
	}
	return am, entries
}

// TestSnapshotImportRefusesDamagedArchives: whatever is wrong with an archive,
// the import fails as a bad archive and leaves nothing behind.
func TestSnapshotImportRefusesDamagedArchives(t *testing.T) {
	base := filepath.Join(t.TempDir(), "rootfs.ext4")
	writeBase(t, base, 1)
	e := portableEngine(t, base, "exit 0")
	am, entries := smallArchive(t, base)
	good := craftArchive(t, am, entries)
	if dest, _, err := importArchive(e, good); err != nil {
		t.Fatalf("the undamaged archive: %v", err)
	} else {
		os.RemoveAll(dest)
	}

	dir, m := fakeSnapshot(t, e, base, "memory")
	real := exportArchive(t, e, dir, m, false)
	flipped := corruptPayload(t, real)
	badChecksum := bytes.Clone(real) // the contents are intact; the frame checksum isn't
	badChecksum[len(badChecksum)-1] ^= 0x40
	var outOfPlace bytes.Buffer // a tar that doesn't start with the manifest
	zw, _ := zstd.NewWriter(&outOfPlace)
	tw := tar.NewWriter(zw)
	tw.WriteHeader(&tar.Header{Name: "rootfs.qcow2", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg})
	tw.Write([]byte{1})
	tw.Close()
	zw.Close()
	cases := map[string][]byte{
		"empty":                nil,
		"not zstd":             []byte("this is not a snapshot archive"),
		"truncated":            real[:len(real)/2],
		"bit flipped":          flipped,
		"frame checksum wrong": badChecksum,
		"manifest not first":   outOfPlace.Bytes(),
	}
	damage := map[string]func(am *archiveManifest, entries []archiveEntry) []archiveEntry{
		"a listed file is missing": func(_ *archiveManifest, en []archiveEntry) []archiveEntry { return en[:2] },
		"an unlisted entry follows": func(_ *archiveManifest, en []archiveEntry) []archiveEntry {
			return append(en, archiveEntry{"extra", []byte("x")})
		},
		"entries out of order": func(_ *archiveManifest, en []archiveEntry) []archiveEntry {
			return []archiveEntry{en[1], en[0], en[2]}
		},
		"checkpoint doesn't match its checksum": func(_ *archiveManifest, en []archiveEntry) []archiveEntry {
			en[0] = archiveEntry{checkpointFile, []byte("KRUNCKPT tampered!!")}
			return en
		},
		"a file isn't the size listed": func(am *archiveManifest, en []archiveEntry) []archiveEntry {
			am.Files[1].Size++
			return en
		},
		"path traversal": func(am *archiveManifest, en []archiveEntry) []archiveEntry {
			am.Snapshot.DiskFile = "../escape"
			am.Files[2].Name = "../escape"
			en[2].name = "../escape"
			return en
		},
		"unknown format": func(am *archiveManifest, en []archiveEntry) []archiveEntry {
			am.Format = archiveFormat + 1
			return en
		},
		"bad egress policy": func(am *archiveManifest, en []archiveEntry) []archiveEntry {
			am.Snapshot.NetPolicy = &gateway.NetPolicyWire{Default: "everything"}
			return en
		},
	}
	for name, mutate := range damage {
		am2, _ := smallArchive(t, base)
		en := mutate(&am2, slices.Clone(entries))
		cases[name] = craftArchive(t, am2, en)
	}
	for name, archive := range cases {
		t.Run(name, func(t *testing.T) {
			dest, _, err := importArchive(e, archive)
			// Every case imports to the same place: an unexpected success mustn't
			// leave its staging directory to fail the cases after it.
			t.Cleanup(func() { os.RemoveAll(dest) })
			if !errors.Is(err, engine.ErrBadSnapshotArchive) {
				t.Fatalf("want a bad-archive refusal, got %v", err)
			}
			t.Log(err)
			mustNotExist(t, dest)
			mustNotExist(t, filepath.Join(e.cfg.DataDir, "images", "bases"))
		})
	}
}

// decodedSum is the sha256 of everything a zstd stream decodes to, or the
// decoder's error: a broken block, or contents that don't match the frame's
// checksum.
func decodedSum(archive []byte) ([32]byte, error) {
	var sum [32]byte
	zr, err := zstd.NewReader(bytes.NewReader(archive), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return sum, err
	}
	defer zr.Close()
	h := sha256.New()
	if _, err := io.Copy(h, zr); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// corruptPayload flips one bit, from two thirds into archive, where the flip
// damages what the stream decodes to. In an archive this repetitive about one
// flip in six only changes how the same bytes are encoded (a match pointing at
// another copy of them), which leaves a valid archive the import rightly takes.
func corruptPayload(t *testing.T, archive []byte) []byte {
	t.Helper()
	want, err := decodedSum(archive)
	if err != nil {
		t.Fatal(err)
	}
	for p := len(archive) * 2 / 3; p < len(archive)-4; p++ { // short of the frame checksum
		f := bytes.Clone(archive)
		f[p] ^= 0x40
		if got, err := decodedSum(f); err != nil || got != want {
			return f
		}
	}
	t.Fatal("no bit flip damages the archive")
	return nil
}

// TestSnapshotImportRefusesHostsThatCantRunIt: another architecture or OS, no
// checkpoint support, or libkrun's CPU verdict refuse a memory snapshot,
// before any of its RAM arrives; a disk-only snapshot needs none of that.
func TestSnapshotImportRefusesHostsThatCantRunIt(t *testing.T) {
	base := filepath.Join(t.TempDir(), "rootfs.ext4")
	writeBase(t, base, 1)

	t.Run("architecture", func(t *testing.T) {
		e := portableEngine(t, base, "exit 0")
		am, entries := smallArchive(t, base)
		am.Arch, am.Snapshot.Arch = "riscv64", "riscv64"
		dest, _, err := importArchive(e, craftArchive(t, am, entries))
		if !errors.Is(err, engine.ErrSnapshotIncompatible) || !strings.Contains(err.Error(), "taken on riscv64; this host is "+hostSnapshotArch()) {
			t.Fatalf("got %v", err)
		}
		mustNotExist(t, dest)
	})
	t.Run("os", func(t *testing.T) {
		e := portableEngine(t, base, "exit 0")
		am, entries := smallArchive(t, base)
		am.OS = "plan9"
		if _, _, err := importArchive(e, craftArchive(t, am, entries)); !errors.Is(err, engine.ErrSnapshotIncompatible) || !strings.Contains(err.Error(), "saved on plan9") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("no checkpoint support", func(t *testing.T) {
		e := portableEngine(t, base, "exit 0")
		e.caps.Checkpoint = false
		am, entries := smallArchive(t, base)
		if _, _, err := importArchive(e, craftArchive(t, am, entries)); !errors.Is(err, engine.ErrNotSupported) {
			t.Fatalf("got %v", err)
		}
		// A disk-only snapshot cold-boots: no checkpoint support needed.
		dir, m := fakeSnapshot(t, e, base, "filesystem")
		if _, _, err := importArchive(e, exportArchive(t, e, dir, m, false)); err != nil {
			t.Fatalf("filesystem snapshot: %v", err)
		}
	})
	t.Run("cpu despite Landlock warning", func(t *testing.T) {
		const why = "CPU vendor differs: the checkpoint was taken on GenuineIntel family 6 model 158 stepping 13; this host is AuthenticAMD family 25 model 33 stepping 0"
		e := portableEngine(t, base, "echo 'vmm: confine: Landlock unavailable on this kernel (Function not implemented); running without filesystem confinement' >&2\necho 'vmm: check-checkpoint: checkpoint: "+why+"' >&2\nexit 1")
		am, entries := smallArchive(t, base)
		dest, _, err := importArchive(e, craftArchive(t, am, entries))
		if !errors.Is(err, engine.ErrSnapshotIncompatible) || !strings.HasSuffix(err.Error(), ": "+why) {
			t.Fatalf("got %v", err)
		}
		mustNotExist(t, dest)
		if log := checkLog(e); log != checkpointFile+"\n" {
			t.Fatalf("the check saw %q; the refusal must come before the RAM image arrives", log)
		}
	})
}

func TestCheckCheckpointHostFatalConfinement(t *testing.T) {
	e := portableEngine(t, "", "echo 'vmm: confine: fatal: open /bad/path: Too many levels of symbolic links' >&2\nexit 1")
	err := e.checkCheckpointHost(context.Background(), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "check-checkpoint confinement:") ||
		errors.Is(err, engine.ErrSnapshotIncompatible) {
		t.Fatalf("fatal confinement classified as checkpoint incompatibility: %v", err)
	}
}

func TestConfineLaunchMarksVirtioFSMounts(t *testing.T) {
	dir := t.TempDir()
	vm := &VM{SandboxDir: dir, SockDir: filepath.Join(dir, "sock")}
	mount := filepath.Join(dir, "host")
	if err := os.Mkdir(mount, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, readOnly := range []bool{false, true} {
		t.Run(strconv.FormatBool(readOnly), func(t *testing.T) {
			e := &Engine{}
			_, path, cleanup, err := e.confineLaunch(t.Context(), vm, VMSpec{
				RootDisk: filepath.Join(dir, "rootfs.raw"),
				Mounts:   []VMFsMount{{HostPath: mount, ReadOnly: readOnly}},
			}, filepath.Join(dir, "spec.json"))
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			access := vmmMountRW
			if readOnly {
				access = vmmReadTree
			}
			want := "mount " + strconv.FormatUint(access, 16) + " " + mount + "\x00"
			if !bytes.Contains(data, []byte(want)) {
				t.Fatalf("virtio-fs mount not marked as requiring Landlock: %q", data)
			}
		})
	}
}

func TestCheckCheckpointHostRejectsExternalPrivateDirectory(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("root-only Linux helper confinement")
	}
	e := portableEngine(t, "", "echo PROBE >&2; exit 0")
	e.confineVMM, e.dropVMM = true, true
	e.vmmIDs = make(map[uint32]string)
	external := t.TempDir() // 0700, owned by root, outside the engine's DataDir
	checkpoint := filepath.Join(external, checkpointFile)
	writeFile(t, checkpoint, []byte("checkpoint"))
	before, err := os.Stat(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	err = e.checkCheckpointHost(context.Background(), external)
	if err == nil || !strings.Contains(err.Error(), "check-checkpoint confinement:") ||
		!strings.Contains(err.Error(), "can't reach") || errors.Is(err, engine.ErrSnapshotIncompatible) {
		t.Fatalf("outside root-private directory was opened for a helper: %v", err)
	}
	after, err := os.Stat(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	if before.Mode() != after.Mode() || before.Sys().(*syscall.Stat_t).Gid != after.Sys().(*syscall.Stat_t).Gid ||
		len(e.vmmIDs) != 0 || checkLog(e) != "" {
		t.Fatal("rejected probe changed checkpoint permissions, reserved an ID, or launched the helper")
	}
}

// A checkpoint probe has no VM to supply a policy; it must still be confined
// to the one checkpoint, /dev/kvm, and no network.
func TestCheckCheckpointHostConfined(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux helper confinement")
	}
	e := portableEngine(t, "", "test -n \"$BHATTI_VMM_CONFINE\" || exit 19\ntr '\\000' '\\n' < \"$BHATTI_VMM_CONFINE\" > \"$2/policy-seen\"")
	e.confineVMM = true
	e.dropVMM = os.Geteuid() == 0
	e.vmmIDs = make(map[uint32]string)
	if e.dropVMM {
		// t.TempDir has two private ancestors outside DataDir. The daemon
		// cannot make directories it doesn't own searchable by its helpers.
		for _, parent := range []string{filepath.Dir(e.cfg.DataDir), filepath.Dir(filepath.Dir(e.cfg.DataDir))} {
			if err := os.Chmod(parent, 0o711); err != nil {
				t.Fatal(err)
			}
		}
	}
	dir := filepath.Join(e.cfg.DataDir, "snapshots", "import.tmp")
	writeFile(t, filepath.Join(dir, checkpointFile), []byte("checkpoint"))
	before, err := os.Stat(filepath.Join(dir, checkpointFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.checkCheckpointHost(context.Background(), dir); err != nil {
		t.Fatalf("check-checkpoint: %v", err)
	}
	records, err := os.ReadFile(filepath.Join(dir, "policy-seen"))
	if err != nil {
		t.Fatal(err)
	}
	policy := string(records)
	for _, record := range []string{"network deny\n", "path 4 " + filepath.Join(dir, checkpointFile) + "\n", "path 8006 /dev/kvm\n"} {
		if !strings.Contains(policy, record) {
			t.Errorf("missing %q in policy %q", record, policy)
		}
	}
	if strings.Contains(policy, "cap ") {
		t.Errorf("checkpoint checker kept capabilities: %q", policy)
	}
	if e.dropVMM {
		var uid string
		for _, record := range strings.Split(policy, "\n") {
			if strings.HasPrefix(record, "uid ") {
				uid = strings.TrimPrefix(record, "uid ")
				break
			}
		}
		if uid == "" || !strings.Contains(policy, "gid "+uid+"\n") ||
			!strings.Contains(policy, "group 1879048192\n") {
			t.Errorf("root daemon did not give checker a VM helper identity: %q", policy)
		}
		if len(e.vmmIDs) != 0 {
			t.Errorf("checkpoint checker UID is still reserved: %v", e.vmmIDs)
		}
	}
	if policies, err := filepath.Glob(filepath.Join(dir, ".vmm-check-*.policy")); err != nil || len(policies) != 0 {
		t.Errorf("temporary policy survived: %v (%v)", policies, err)
	}
	if e.dropVMM {
		fi, err := os.Stat(filepath.Join(dir, checkpointFile))
		if err != nil || fi.Mode().Perm() != before.Mode().Perm() ||
			fi.Sys().(*syscall.Stat_t).Gid != before.Sys().(*syscall.Stat_t).Gid {
			t.Errorf("checkpoint permissions not restored: %v (%v)", fi, err)
		}
	}
}

// TestSnapshotExportRefusesBeforeWriting: what makes a snapshot unexportable
// is found before the first byte goes out, so the caller can still answer
// with an error instead of a broken archive.
func TestSnapshotExportRefusesBeforeWriting(t *testing.T) {
	base := filepath.Join(t.TempDir(), "rootfs.ext4")
	writeBase(t, base, 1)
	e := portableEngine(t, base, "exit 0")
	cases := map[string]func(t *testing.T, dir string, m *krucibleSnapManifest){
		"host directory mount": func(_ *testing.T, _ string, m *krucibleSnapManifest) {
			m.Mounts = []snapMount{{HostPath: "/srv/data"}}
		},
		"base image gone": func(t *testing.T, dir string, _ *krucibleSnapManifest) {
			disk := filepath.Join(dir, "rootfs.qcow2")
			if err := setQcow2Backing(disk, filepath.Join(t.TempDir(), "gone.ext4")); err != nil {
				t.Fatal(err)
			}
		},
		"checkpoint missing": func(t *testing.T, dir string, _ *krucibleSnapManifest) {
			os.Remove(filepath.Join(dir, checkpointFile))
		},
		"volume over a backing file": func(t *testing.T, dir string, m *krucibleSnapManifest) {
			if err := createQcow2Overlay(filepath.Join(dir, "vol0.img"), base, 1<<20); err != nil {
				t.Fatal(err)
			}
			m.Volumes[0].Format = "qcow2"
		},
		"root path traversal": func(t *testing.T, dir string, m *krucibleSnapManifest) {
			outside := filepath.Join(filepath.Dir(dir), "escape.qcow2")
			if err := cloneFile(t.Context(), filepath.Join(dir, m.DiskFile), outside); err != nil {
				t.Fatal(err)
			}
			m.DiskFile = "../escape.qcow2"
		},
		"root shadows a layer": func(t *testing.T, dir string, m *krucibleSnapManifest) {
			if err := cloneFile(t.Context(), filepath.Join(dir, m.DiskFile), filepath.Join(dir, "layer-2.img")); err != nil {
				t.Fatal(err)
			}
			m.DiskFile = "layer-2.img"
		},
		"unknown volume format": func(_ *testing.T, _ string, m *krucibleSnapManifest) {
			m.Volumes[0].Format = "vmdk"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			dir, m := fakeSnapshot(t, e, base, "memory")
			mutate(t, dir, &m)
			raw, _ := json.Marshal(m)
			var buf bytes.Buffer
			err := e.ExportSnapshot(context.Background(), &buf, dir, raw, engine.SnapshotExport{Name: "x"})
			if err == nil || buf.Len() != 0 {
				t.Fatalf("export: err=%v after writing %d bytes; want an error before any", err, buf.Len())
			}
		})
	}
}

func TestConfineLaunchKeepsRawBackingOpaque(t *testing.T) {
	f := newNodeFixture(t)
	raw := filepath.Join(f.data, "snapshots", "u1", "volume", "vol0.img")
	secret := filepath.Join(f.data, "private", "secret.img")
	writeFile(t, secret, []byte("not a backing disk"))
	writeFile(t, raw, overlayArchiveBytes(t, secret, "raw"))
	node, err := f.e.nodeLink(raw)
	if err != nil {
		t.Fatal(err)
	}
	root := f.freshRoot("a")
	volume := filepath.Join(filepath.Dir(root), "volume.qcow2")
	if err := createQcow2Overlay(volume, node, 1<<20); err != nil {
		t.Fatal(err)
	}
	vm := &VM{ID: "a", UserID: "u1", SandboxDir: filepath.Dir(root), SockDir: filepath.Join(f.data, "sock")}
	spec := VMSpec{
		RootDisk: root, RootDiskFormat: "qcow2", Backing: []diskLayer{{Path: f.base, Format: "raw"}},
		Volumes: []VMVolume{{BlockID: "vol0", Path: volume, Format: "qcow2", Backing: []diskLayer{{Path: node, Format: "raw"}}}},
	}
	_, policy, cleanup, err := f.e.confineLaunch(t.Context(), vm, spec, filepath.Join(vm.SandboxDir, "vmspec.json"))
	if err != nil {
		t.Fatalf("raw guest data was treated as a qcow2 dependency: %v", err)
	}
	defer cleanup()
	data, err := os.ReadFile(policy)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("path 4 "+node+"\x00")) || bytes.Contains(data, []byte(secret)) {
		t.Fatalf("policy followed the raw node's data instead of its declared format: %q", data)
	}
}

func TestCapturedDisksKeepTheirSourcesBackingAuthority(t *testing.T) {
	for _, attack := range []string{"root", "volume"} {
		t.Run(attack, func(t *testing.T) {
			f, dir, _ := layeredSnapshot(t)
			spec := VMSpec{
				RootDisk: filepath.Join(dir, "rootfs.qcow2"), RootDiskFormat: "qcow2",
				Volumes: []VMVolume{{BlockID: "vol0", Path: filepath.Join(dir, "vol0.img"), Format: "qcow2"}},
			}
			var err error
			if err = f.e.recordDiskBacking(&spec); err != nil {
				t.Fatal(err)
			}
			vm := &VM{ID: "source", UserID: "u1", SandboxDir: dir}
			if err := f.e.validateDiskBacking(vm, spec); err != nil {
				t.Fatalf("unchanged source chain was refused: %v", err)
			}
			var foreign string
			if attack == "root" {
				foreign, err = f.e.nodeLink(filepath.Join(f.snapshot("u2", "private", f.freshRoot("foreign")), "rootfs.qcow2"))
			} else {
				raw := filepath.Join(f.data, "snapshots", "u2", "private", "vol0.img")
				writeFile(t, raw, bytes.Repeat([]byte("private volume"), 4096))
				foreign, err = f.e.nodeLink(raw)
			}
			if err != nil {
				t.Fatal(err)
			}
			path := spec.RootDisk
			if attack == "volume" {
				path = spec.Volumes[0].Path
			}
			if err := setQcow2Backing(path, foreign); err != nil {
				t.Fatal(err)
			}
			captured := spec
			captured.Volumes = slices.Clone(spec.Volumes)
			copies := t.TempDir()
			captured.RootDisk = filepath.Join(copies, "rootfs.qcow2")
			if err := cloneFile(t.Context(), spec.RootDisk, captured.RootDisk); err != nil {
				t.Fatal(err)
			}
			for i, volume := range spec.Volumes {
				captured.Volumes[i].Path = filepath.Join(copies, "vol"+strconv.Itoa(i)+".img")
				if err := cloneFile(t.Context(), volume.Path, captured.Volumes[i].Path); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.e.validateDiskBacking(vm, captured); err == nil || !strings.Contains(err.Error(), foreign) {
				t.Fatalf("capture laundered a different tenant's %s node into trusted backing: %v", attack, err)
			}
		})
	}
}
