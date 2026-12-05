package krucible

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestInstanceNames(t *testing.T) {
	ns := cgroupsFor("B-2._b")
	vm, err := ns.vmPlacement(testOwner, testID)
	if err != nil {
		t.Fatal(err)
	}
	if want := "/bhatti_B:2._b.slice/bhatti_B:2._b-0123456789ab.slice/bhatti_B:2._b-0123456789ab-00000000000000a1.scope"; vm.path() != want {
		t.Errorf("VM cgroup = %q, want %q", vm.path(), want)
	}
	netd, err := ns.netdPlacement(testOwner)
	if err != nil {
		t.Fatal(err)
	}
	if want := "bhatti_B:2._b-0123456789ab-netd.scope"; netd.unit != want || netd.slice() != vm.slice() {
		t.Errorf("gateway scope = %q in %q, want %q in %q", netd.unit, netd.slice(), want, vm.slice())
	}
	long := strings.Repeat("a", 64)
	max, err := cgroupsFor(long[:63]).vmPlacement(long, long)
	if err != nil || len(max.unit) >= 256 {
		t.Errorf("longest scope %q exceeds systemd's limit: %v", max.unit, err)
	}
}

func TestInstanceSocketDirs(t *testing.T) {
	cfg := Config{DataDir: "/data/b"}
	get := func(cfg Config) string {
		t.Helper()
		got, err := instanceSocketDir(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := get(cfg); got != "/tmp/bhatti-kr" {
		t.Errorf("legacy socket dir = %s", got)
	}
	cfg.SocketDir = "/run/sockets"
	if got := get(cfg); got != cfg.SocketDir {
		t.Errorf("legacy explicit socket dir = %s", got)
	}
	cfg.Instance = "b"
	dirB := get(cfg)
	cfg.Instance = "B"
	if dirB == cfg.SocketDir || dirB == get(cfg) {
		t.Errorf("explicit socket dir isn't namespaced: %s", dirB)
	}
	cfg.SocketDir = ""
	if got := get(cfg); got != filepath.Join(cfg.DataDir, "kr-sock") {
		t.Errorf("named instance socket dir = %s", got)
	}
	for _, bad := range []string{"._leading", "a/b", "b:2", "a b", strings.Repeat("a", 64)} {
		cfg.Instance = bad
		if _, err := instanceSocketDir(cfg); err == nil {
			t.Errorf("accepted instance name %q", bad)
		}
	}
	cfg.Instance = "b"
	cfg.DataDir = "/" + strings.Repeat("a", maxUnixPath)
	if _, err := instanceSocketDir(cfg); err == nil {
		t.Error("accepted a socket directory too long to bind a gateway control socket")
	}
}

func TestInstanceCredentialClaimsResolveCollisions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "instances")
	// Arrange a real preferred-slot collision, then run both claimants of
	// the registry at once. Only one may receive the preferred block.
	var seen [instanceIDSlots]string
	var names [2]string
	for i := range instanceIDSlots + 1 {
		name := fmt.Sprintf("test-%d", i)
		hash := sha256.Sum256([]byte(name))
		slot := binary.LittleEndian.Uint32(hash[:4]) % instanceIDSlots
		if seen[slot] != "" {
			names = [2]string{seen[slot], name}
			break
		}
		seen[slot] = name
	}
	data := [2]string{t.TempDir(), t.TempDir()}
	var ids [2]instanceIDs
	var errs [2]error
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() { ids[i], errs[i] = claimInstanceIDs(dir, name, data[i]) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("instance %q: %v", names[i], err)
		}
		again, err := claimInstanceIDs(dir, names[i], data[i])
		if err != nil || again != ids[i] {
			t.Fatalf("instance %q changed credential block across restart: %d -> %d (%v)", names[i], ids[i], again, err)
		}
	}
	if ids[0] == ids[1] || ids[0] == 0 || ids[1] == 0 {
		t.Fatalf("overlapping blocks for legacy and named instances: %v", ids)
	}
	if _, err := claimInstanceIDs(dir, names[0], data[1]); err == nil {
		t.Fatal("allowed a second data directory to claim an existing instance")
	}

	owner, id := "same-owner", testID
	legacy := nodeGroupTestEngine(t)
	named := nodeGroupTestEngine(t)
	named.ids = ids[0]
	legacyUID, err := legacy.vmmUIDFor(&VM{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	namedUID, err := named.vmmUIDFor(&VM{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	key := ownerKeyFor(owner, id)
	legacyNode, err := legacy.nodeGIDFor(&VM{ID: id, UserID: owner})
	if err != nil {
		t.Fatal(err)
	}
	namedNode, err := named.nodeGIDFor(&VM{ID: id, UserID: owner})
	if err != nil {
		t.Fatal(err)
	}
	if namedUID-legacyUID != uint32(named.ids) ||
		named.netdGIDLocked(key)-legacy.netdGIDLocked(key) != uint32(named.ids) ||
		namedNode-legacyNode != uint32(named.ids) {
		t.Fatal("sandbox, gateway socket or node allocation escaped its instance's block")
	}
	if legacy.ids.netdUID() != 65534 || legacy.ids.netdGID() != 65534 ||
		named.ids.netdUID() == legacy.ids.netdUID() || named.ids.netdGID() == legacy.ids.netdGID() {
		t.Fatal("netd broker identity is not separated from the legacy daemon")
	}
}
