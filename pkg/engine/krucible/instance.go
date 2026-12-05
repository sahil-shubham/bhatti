package krucible

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/sahil-shubham/bhatti/pkg"
)

func instanceSocketDir(cfg Config) (string, error) {
	if cfg.Instance == "" {
		if cfg.SocketDir != "" {
			return cfg.SocketDir, nil
		}
		return "/tmp/bhatti-kr", nil
	}
	if !pkg.IsEntityName(cfg.Instance) {
		return "", fmt.Errorf("invalid instance name %q: must match ^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$", cfg.Instance)
	}
	dir := filepath.Join(cfg.DataDir, "kr-sock")
	if cfg.SocketDir != "" {
		// A sibling rather than a child of the configured path: it may be
		// the legacy daemon's socket directory, which we must not change.
		key := sha256.Sum256([]byte(cfg.Instance))
		dir = filepath.Clean(cfg.SocketDir) + "-i-" + hex.EncodeToString(key[:8])
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if len(filepath.Join(dir, "netd-0123456789ab", "ctl.sock")) >= maxUnixPath {
		return "", fmt.Errorf("instance socket dir %s is too long; set a shorter krucible_socket_dir", dir)
	}
	return dir, nil
}

const (
	instanceStateFile = ".krucible-instance.json"
	instanceClaimsDir = "/var/lib/bhatti-instances"
	// One shared group, three full pools, and one gateway uid. Slot zero
	// is the legacy daemon and does not consult the host's claim registry.
	instanceIDStride = 3*vmmIDSlots + 2
	instanceIDLimit  = 0x80000000
	instanceIDSlots  = (instanceIDLimit-vmmGroup)/instanceIDStride - 1
)

type instanceIDs uint32 // offset of a claimed block from the legacy block

func (ids instanceIDs) sharedGroup() uint32 { return vmmGroup + uint32(ids) }
func (ids instanceIDs) vmmUIDBase() uint32  { return vmmUIDBase + uint32(ids) }
func (ids instanceIDs) netdGIDBase() uint32 { return vmmNetGIDBase + uint32(ids) }
func (ids instanceIDs) nodeGIDBase() uint32 { return vmmNodeGIDBase + uint32(ids) }

func (ids instanceIDs) ownsNodeGID(gid uint32) bool {
	return gid-ids.nodeGIDBase() < vmmIDSlots
}

func (ids instanceIDs) netdUID() uint32 {
	if ids == 0 {
		return netdUID
	}
	return ids.nodeGIDBase() + vmmIDSlots
}

func (ids instanceIDs) netdGID() uint32 {
	if ids == 0 {
		return netdGID
	}
	// Search the data dir on the way to the broker without opening that
	// directory to everyone. The broker socket itself is netd-uid-only.
	return ids.sharedGroup()
}

type instanceState struct {
	Name      string      `json:"name"`
	SocketDir string      `json:"socket_dir"`
	IDs       instanceIDs `json:"id_offset"`
}

// A different namespace must never recover the previous daemon's records or
// reinterpret the privileges of helpers that outlive that daemon.
func prepareInstance(cfg Config) (instanceIDs, error) {
	path := filepath.Join(cfg.DataDir, instanceStateFile)
	var stored instanceState
	found, err := readDaemonMetadata(path, &stored)
	if err != nil {
		return 0, err
	}
	if found && (stored.Name != cfg.Instance || stored.SocketDir != cfg.SocketDir) {
		return 0, fmt.Errorf("data directory %s belongs to instance %q with socket directory %s", cfg.DataDir, stored.Name, stored.SocketDir)
	}
	if cfg.Instance == "" {
		return 0, nil
	}
	if !found {
		entries, err := os.ReadDir(filepath.Join(cfg.DataDir, "sandboxes"))
		if err != nil {
			return 0, err
		}
		if len(entries) != 0 {
			return 0, fmt.Errorf("instance %q requires a separate data directory; %s already contains sandbox state", cfg.Instance, cfg.DataDir)
		}
	}
	var ids instanceIDs
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		dataDir, err := filepath.EvalSymlinks(cfg.DataDir)
		if err != nil {
			return 0, err
		}
		ids, err = claimInstanceIDs(instanceClaimsDir, cfg.Instance, dataDir)
		if err != nil {
			return 0, err
		}
	}
	if found {
		if stored.IDs != ids {
			return 0, fmt.Errorf("instance %q: host credential block differs from %s", cfg.Instance, path)
		}
	} else if err := writeDaemonMetadata(path, instanceState{Name: cfg.Instance, SocketDir: cfg.SocketDir, IDs: ids}); err != nil {
		return 0, err
	}
	return ids, nil
}

type instanceClaim struct {
	DataDir string `json:"data_dir"`
	Slot    uint32 `json:"slot"`
}

// Claims survive daemon exit and host reboot: a stopped instance can still
// have helpers or private files using these IDs, so a slot is never recycled.
func claimInstanceIDs(dir, name, dataDir string) (instanceIDs, error) {
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return 0, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return 0, fmt.Errorf("%s is not a private daemon directory", dir)
	}
	lock, err := lockDaemonFile(filepath.Join(dir, ".lock"))
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	var taken [instanceIDSlots + 1]bool
	var claimed uint32
	for _, entry := range entries {
		other, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		var claim instanceClaim
		path := filepath.Join(dir, entry.Name())
		if _, err := readDaemonMetadata(path, &claim); err != nil {
			return 0, err
		}
		if claim.Slot == 0 || claim.Slot > instanceIDSlots || taken[claim.Slot] || !filepath.IsAbs(claim.DataDir) {
			return 0, fmt.Errorf("invalid or overlapping instance claim %s", path)
		}
		taken[claim.Slot] = true
		if other == name {
			if claim.DataDir != dataDir {
				return 0, fmt.Errorf("instance %q is already bound to data directory %s", name, claim.DataDir)
			}
			claimed = claim.Slot
		} else if claim.DataDir == dataDir {
			return 0, fmt.Errorf("data directory %s is already bound to instance %q", dataDir, other)
		}
	}
	if claimed != 0 {
		return instanceIDs(claimed * instanceIDStride), nil
	}
	// Prefer a deterministic slot, but resolve a real collision under the
	// lock rather than silently letting two instances use the same IDs.
	hash := sha256.Sum256([]byte(name))
	start := binary.LittleEndian.Uint32(hash[:4]) % instanceIDSlots
	for i := range uint32(instanceIDSlots) {
		slot := 1 + (start+i)%instanceIDSlots
		if taken[slot] {
			continue
		}
		// Sync the registry's parent before issuing IDs, even when the
		// daemon that created the registry is not the first to get the lock.
		if err := syncNodeDirectory(filepath.Dir(dir)); err != nil {
			return 0, err
		}
		if err := writeDaemonMetadata(filepath.Join(dir, name+".json"), instanceClaim{DataDir: dataDir, Slot: slot}); err != nil {
			return 0, err
		}
		return instanceIDs(slot * instanceIDStride), nil
	}
	return 0, fmt.Errorf("no bhatti instance credential block left in %s", dir)
}
