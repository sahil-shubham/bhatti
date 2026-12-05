package krucible

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/agent"
	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/gateway"
)

// Recovery makes krucible restart-safe. A daemon's shutdown lets go of its
// sandboxes without stopping them (Shutdown): helpers and netds are detached
// processes that outlive it. The next daemon reads each sandbox's state.json,
// adopts the helpers still running it — as they are, running or paused — and
// marks the rest stopped, to boot fresh from their root disk. Pure Go on macOS
// and Linux.

// vmRecord is the durable, JSON-serialized state of a VM — everything needed to
// reconnect to a live helper or to relaunch a dead one. The runtime-only fields
// (cmd, cancel, Agent, mu) are intentionally excluded.
type vmRecord struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	UserID     string `json:"user_id"`
	SandboxDir string `json:"sandbox_dir"`
	SockDir    string `json:"sock_dir"`
	ControlUDS string `json:"control_uds"`
	ForwardUDS string `json:"forward_uds"`
	CtlSockUDS string `json:"ctl_sock_uds"`
	MemMiB     uint32 `json:"mem_mib"`
	Thermal    string `json:"thermal"`
	Status     string `json:"status"`
	Pending    bool   `json:"pending,omitempty"`
	Token      string `json:"token"`
	LogPath    string `json:"log_path"`
	BaseSpec   VMSpec `json:"base_spec"`
	HelperPID  int    `json:"helper_pid"`
	NetdKey    string `json:"netd_key,omitempty"`    // owner key of the shared bhatti-netd (net backend)
	SubnetIdx  int    `json:"subnet_idx,omitempty"`  // owner's vnet subnet index
	NetIP      string `json:"net_ip,omitempty"`      // guest IP on the netd gateway subnet
	SandboxRef string `json:"sandbox_ref,omitempty"` // the server's sandbox ID, named to the credential broker
	VMMUID     uint32 `json:"vmm_uid,omitempty"`     // the helper's own uid (vmmuser.go), kept for the sandbox's life
	// The cgroup scope HelperPID runs in (cgroup.go), checked against the
	// helper's actual cgroup before recovery trusts it; partial when the helper
	// was placed after it had started.
	CgroupUnit    string `json:"cgroup_unit,omitempty"`
	CgroupPartial bool   `json:"cgroup_partial,omitempty"`
	// Missing legacy policy is deny at netd; never infer public from absence.
	NetPolicy *gateway.NetPolicyWire `json:"net_policy,omitempty"`
}

// netdRecord is the durable state of one owner's shared bhatti-netd, so recovery
// can re-adopt the running gateway (survives daemon restarts, spawned detached)
// rather than respawn onto a socket it still holds. Lives beside the socket.
type netdRecord struct {
	Owner     string `json:"owner"`
	Sock      string `json:"sock"`
	Dir       string `json:"dir"`
	SubnetIdx int    `json:"subnet_idx"`
	Pid       int    `json:"pid"`
	NextGuest int    `json:"next_guest"`
	VMMGID    uint32 `json:"vmm_gid,omitempty"` // the group of the owner's helpers, which its socket opens to
	Scope     string `json:"scope,omitempty"`   // the cgroup scope Pid runs in (cgroup.go)
	// ScopePartial: placed after it had started, so its earlier memory is accounted to the daemon.
	ScopePartial bool `json:"scope_partial,omitempty"`
}

func netdStatePath(dir string) string { return filepath.Join(dir, "netd.json") }

// writeNetdRecord persists the instance. Caller must hold inst.mu (it reads
// nextGuest, pid and scope). Best-effort + atomic (temp + rename).
func writeNetdRecord(inst *netdInstance) { writeNetdRecordFor(inst, inst.pid, inst.scope) }

// writeNetdRecordFor persists the instance as running pid in scope, which is
// how a gateway is recorded before it is let go (placement) and before the
// instance itself is updated.
func writeNetdRecordFor(inst *netdInstance, pid int, scope placedScope) {
	if inst.dir == "" {
		return
	}
	rec := netdRecord{Owner: inst.owner, Sock: inst.sock, Dir: inst.dir,
		SubnetIdx: inst.subnetIdx, Pid: pid, NextGuest: inst.nextGuest, VMMGID: inst.vmmGID,
		Scope: scope.unit, ScopePartial: scope.partial}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(inst.dir, 0700)
	tmp := netdStatePath(inst.dir) + ".tmp"
	if os.WriteFile(tmp, data, 0600) == nil {
		_ = os.Rename(tmp, netdStatePath(inst.dir))
	}
}

func stateFilePath(sandboxDir string) string { return filepath.Join(sandboxDir, "state.json") }

// toRecordLocked builds the durable record. Caller must hold vm.mu.
func (vm *VM) toRecordLocked() vmRecord {
	return vmRecord{
		ID: vm.ID, Name: vm.Name, UserID: vm.UserID, Pending: vm.createPending,
		SandboxDir: vm.SandboxDir, SockDir: vm.SockDir,
		ControlUDS: vm.ControlUDS, ForwardUDS: vm.ForwardUDS, CtlSockUDS: vm.CtlSockUDS,
		MemMiB: vm.MemMiB, Thermal: vm.Thermal, Status: vm.Status, Token: vm.Token,
		LogPath: vm.logPath, BaseSpec: vm.baseSpec,
		HelperPID: vm.HelperPID, NetdKey: vm.netdKey, SubnetIdx: vm.subnetIdx, NetIP: vm.netIP, SandboxRef: vm.sandboxRef,
		VMMUID: vm.vmmUID, NetPolicy: vm.netPolicy,
		CgroupUnit: vm.scope.unit, CgroupPartial: vm.scope.partial,
	}
}

// persist snapshots under vm.mu, then writes after releasing it. Lifecycle
// transitions own launchMu, so the snapshots cannot be reordered by a peer.
func (vm *VM) persist() {
	vm.mu.Lock()
	rec := vm.toRecordLocked()
	vm.mu.Unlock()
	writeRecord(rec)
}
func writeRecord(rec vmRecord) {
	if rec.SandboxDir == "" {
		return
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return
	}
	dst := stateFilePath(rec.SandboxDir)
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		slog.Warn("krucible: persist state", "id", rec.ID, "error", err)
		return
	}
	if err := os.Rename(tmp, dst); err != nil {
		slog.Warn("krucible: persist state rename", "id", rec.ID, "error", err)
	}
}

// RecoverOwner fills ownership omitted by historical engine records from the
// server's durable sandbox row before the VM is launched again.
func (e *Engine) RecoverOwner(id, userID string) error {
	vm, err := e.getVM(id)
	if err != nil {
		return err
	}
	// Every record write holds launchMu: an adopted helper exiting now has its
	// death watcher persist the same record, and two writers would share the
	// temp file.
	vm.launchMu.Lock()
	defer vm.launchMu.Unlock()
	vm.mu.Lock()
	if vm.UserID == userID {
		vm.mu.Unlock()
		return nil
	}
	if vm.UserID != "" {
		owner := vm.UserID
		vm.mu.Unlock()
		return fmt.Errorf("sandbox %q already belongs to %q, not %q", id, owner, userID)
	}
	vm.UserID = userID
	rec := vm.toRecordLocked()
	vm.mu.Unlock()
	writeRecord(rec)
	return nil
}

// vmFromRecord reconstructs the in-memory VM from a durable record (runtime
// fields left nil; the caller decides alive/dead and sets Agent/Status).
func vmFromRecord(rec vmRecord) *VM {
	// The guest's address says which subnet its gateway serves. A fork's or a
	// resume's record used to say 0 whatever it was, and recovery builds the
	// owner's gateway from the first record it reads: on the wrong subnet, the
	// gateway refuses every new sandbox of that owner.
	subnet := rec.SubnetIdx
	if idx, ok := netSubnetIndexFor(rec.NetIP); ok {
		subnet = idx
	}
	return &VM{
		ID: rec.ID, Name: rec.Name, UserID: rec.UserID, createPending: rec.Pending,
		SandboxDir: rec.SandboxDir, SockDir: rec.SockDir,
		ControlUDS: rec.ControlUDS, ForwardUDS: rec.ForwardUDS, CtlSockUDS: rec.CtlSockUDS,
		MemMiB: rec.MemMiB, Thermal: rec.Thermal, Status: rec.Status, Token: rec.Token,
		baseSpec: rec.BaseSpec, logPath: rec.LogPath,
		HelperPID: rec.HelperPID, netdKey: rec.NetdKey, subnetIdx: subnet, netIP: rec.NetIP, sandboxRef: rec.SandboxRef,
		vmmUID: rec.VMMUID, netPolicy: rec.NetPolicy,
		scope: placedScope{unit: rec.CgroupUnit, partial: rec.CgroupPartial},
	}
}

// readoptNetd re-registers a recovered VM with its owner's shared bhatti-netd:
// it rebuilds the per-owner instance from the persisted netd record, re-adopts
// the still-running gateway (so ensureNetd reuses it instead of respawning onto a
// socket it holds), reference-counts it so Destroy of the owner's last sandbox
// still tears it down, and marks the VM's address slot as taken.
func (e *Engine) readoptNetd(vm *VM) {
	if vm.netdKey == "" {
		return
	}
	e.netdMu.Lock()
	inst := e.netds[vm.netdKey]
	if inst != nil {
		inst.refs++
	} else {
		dir := e.netdDir(vm.netdKey)
		inst = &netdInstance{owner: vm.netdKey, sock: filepath.Join(dir, "n.sock"), ctlSock: filepath.Join(dir, "ctl.sock"), dir: dir, subnetIdx: vm.subnetIdx, refs: 1,
			guests: map[int]bool{}}
		if data, err := os.ReadFile(netdStatePath(dir)); err == nil {
			var rec netdRecord
			if json.Unmarshal(data, &rec) == nil {
				inst.nextGuest = rec.NextGuest
				if rec.Pid > 0 && pidAlive(rec.Pid) && isNetd(rec.Pid, inst.sock) {
					inst.pid = rec.Pid // adopt the live gateway
					inst.scope = placedScope{unit: rec.Scope, partial: rec.ScopePartial}
				} else if rec.Pid > 0 {
					inst.lostAtRecovery = true
				}
				if e.dropVMM {
					inst.vmmGID = rec.VMMGID
				}
			}
		}
		if e.dropVMM && inst.vmmGID == 0 {
			inst.vmmGID = e.netdGIDLocked(vm.netdKey)
		}
		e.netds[vm.netdKey] = inst
	}
	e.netdMu.Unlock()
	inst.holdGuest(vm.netIP) // it keeps its address: the slot must not be handed out again
}

// pidAlive reports whether a process exists. signal 0 probes without delivering:
// nil → alive; EPERM → alive but not ours; ESRCH → gone.
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// isHelper reports whether pid is a bhatti-vmm started on spec. A spec path
// alone also matches an administrator's editor, so argv[0] must name the
// configured helper too. Argv is the whole test, not the executable's path:
// an update renames the runtime away from under the helpers the previous
// daemon started, and the new daemon must still know them, or it records
// their sandboxes stopped while they run and later boots a second VM on the
// same disks.
func isHelper(pid int, spec, binary string) bool {
	args, err := procArgs(pid)
	return err == nil && len(args) == 2 && args[1] == spec && filepath.Base(args[0]) == filepath.Base(binary)
}

// isNetd reports whether pid is the bhatti-netd serving sock.
func isNetd(pid int, sock string) bool {
	args, err := procArgs(pid)
	if err != nil {
		return false
	}
	for i := 1; i+1 < len(args); i++ {
		if args[i] == "--net-uds" && args[i+1] == sock {
			return true
		}
	}
	return false
}

// killHelper SIGKILLs pid if it is still the helper running spec, and waits
// for it to go: whatever runs on the sandbox's disks next mustn't share them
// with it. An adopted helper isn't our child — init reaps it — except when a
// test runs both daemons in one process, so it's reaped here if it is.
func killHelper(pid int, spec, binary string) {
	if !isHelper(pid, spec, binary) {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	deadline := time.Now().Add(10 * time.Second)
	for pidAlive(pid) {
		var ws syscall.WaitStatus
		if wpid, _ := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil); wpid == pid {
			return
		}
		if time.Now().After(deadline) {
			slog.Warn("krucible: helper still running 10s after SIGKILL", "pid", pid, "spec", spec)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// errAgentInfoPaused stands in for the guest agent's report while a sandbox
// adopted paused hasn't run since: its guest can't answer until Resume.
var errAgentInfoPaused = errors.New("not asked yet: the guest was paused when this daemon started")

// An interrupted create has no committed identity or disk authority, even if
// its initial safety record exists. Rule out surviving foreign users before
// reclaiming its directory while creators are excluded by the bases lock.
func (e *Engine) reclaimUnrecordedSandboxes() error {
	unlock, err := lockBases(e.cfg.DataDir, true)
	if err != nil {
		return err
	}
	defer unlock()
	root := filepath.Join(e.cfg.DataDir, "sandboxes")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var abandoned []string
	specs := map[string]os.FileInfo{}
	pending := map[string]bool{}
	for _, de := range entries {
		if !de.IsDir() {
			continue
		}
		dir := filepath.Join(root, de.Name())
		if _, err := os.Lstat(stateFilePath(dir)); err == nil {
			data, err := os.ReadFile(stateFilePath(dir))
			if err != nil {
				return err
			}
			var rec vmRecord
			if json.Unmarshal(data, &rec) != nil || !rec.Pending {
				continue
			}
			pending[dir] = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		abandoned = append(abandoned, dir)
		spec := filepath.Join(dir, "vmspec.json")
		if fi, err := os.Stat(spec); err == nil {
			specs[spec] = fi
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if len(abandoned) == 0 {
		return nil
	}
	pids, err := listPIDs()
	if err != nil {
		return fmt.Errorf("enumerate helpers before reclaiming unrecorded sandboxes: %w", err)
	}
	binary := filepath.Base(e.cfg.VMMBinary)
	for _, pid := range pids {
		args, err := procArgs(pid)
		if err != nil {
			if !pidAlive(pid) {
				continue
			}
			// Some platforms hide unrelated processes' argv. A matching
			// executable name that cannot be inspected is not proof of death.
			name, nameErr := procName(pid)
			if nameErr != nil {
				if pidAlive(pid) {
					return fmt.Errorf("inspect process %d before sandbox reclamation: %w", pid, nameErr)
				}
				continue
			}
			if name == binary || (len(name) >= 15 && strings.HasPrefix(binary, name)) {
				return fmt.Errorf("inspect possible helper %d before sandbox reclamation: %w", pid, err)
			}
			continue
		}
		// Reclamation needs proof of disuse, not proof that a process is
		// adoptable: old helper names and symlinked data paths remain live.
		for argIndex, arg := range args {
			if !filepath.IsAbs(arg) {
				clean := filepath.Clean(arg)
				if filepath.Base(clean) == "vmspec.json" {
					for _, dir := range abandoned {
						if filepath.Base(filepath.Dir(clean)) == filepath.Base(dir) {
							// Another daemon may have launched from a different
							// working directory; an ambiguous live reference is
							// not permission to reclaim or kill its process.
							return fmt.Errorf("unrecorded sandbox %s still has helper %d; preserve its disks", dir, pid)
						}
					}
				}
			}
			fi, err := os.Stat(arg)
			if err != nil {
				continue
			}
			for spec, abandonedSpec := range specs {
				if os.SameFile(fi, abandonedSpec) {
					if pending[filepath.Dir(spec)] && argIndex == 1 && len(args) == 2 && filepath.Base(args[0]) == binary {
						// Only an uncommitted helper with strict identity may be
						// killed; use its actual alias for killHelper's argv check.
						killHelper(pid, arg, e.cfg.VMMBinary)
						if !pidAlive(pid) {
							continue
						}
					}
					return fmt.Errorf("unrecorded sandbox %s still has helper %d; preserve its disks", filepath.Dir(spec), pid)
				}
			}
		}
	}
	for _, dir := range abandoned {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		if e.cfg.SocketDir != "" {
			if err := os.RemoveAll(filepath.Join(e.cfg.SocketDir, filepath.Base(dir))); err != nil {
				return err
			}
		}
		slog.Info("krucible.recover.unrecorded_reclaimed", "sandbox_id", filepath.Base(dir))
	}
	syncDir(root)
	return nil
}

// recover rebuilds the engine's sandboxes from their state.json. Bad records
// are skipped.
func (e *Engine) recover() error {
	if err := e.reclaimUnrecordedSandboxes(); err != nil {
		return err
	}
	matches, _ := filepath.Glob(filepath.Join(e.cfg.DataDir, "sandboxes", "*", stateFile))
	var recovered []*VM
	for _, p := range matches {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var rec vmRecord
		if err := json.Unmarshal(data, &rec); err != nil || rec.ID == "" {
			slog.Warn("krucible recover: bad state file", "path", p, "error", err)
			continue
		}
		vm := vmFromRecord(rec)
		recovered = append(recovered, vm)
		e.mu.Lock()
		e.vms[rec.ID] = vm
		if e.dropVMM && vm.vmmUID != 0 {
			e.vmmIDs[vm.vmmUID] = vm.ID
		}
		e.mu.Unlock()
		e.readoptNetd(vm)
	}
	// Verify/replace the gateways before probing ANY recovered guest. Running
	// workloads can send packets without waiting for the daemon's API startup;
	// leaving an obsolete gateway alive during helper adoption is not safe.
	checked := make(map[string]bool)
	unverified := make(map[string]error)
	for _, vm := range recovered {
		if vm.netdKey == "" || checked[vm.netdKey] {
			continue
		}
		checked[vm.netdKey] = true
		e.netdMu.Lock()
		inst := e.netds[vm.netdKey]
		e.netdMu.Unlock()
		if inst.lostAtRecovery {
			inst.lostAtRecovery = false
			e.emitNetworkLost(vm.netdKey, "bhatti-netd exited before daemon recovery")
		}
		if err := e.ensureNetd(vm.netdKey); err != nil {
			slog.Error("krucible.netd_recovery_failed", "owner", vm.netdKey, "error", err)
			if e.netdRunning(vm.netdKey) {
				unverified[vm.netdKey] = err
			}
		}
	}
	for _, vm := range recovered {
		recStatus := vm.Status
		spec := vm.specPath()
		identity := e.cg.adoptionIdentity(vm.HelperPID, func(pid int) bool {
			return pidAlive(pid) && isHelper(pid, spec, e.cfg.VMMBinary)
		})
		helper := ""
		if reason := unverified[vm.netdKey]; reason != nil && recStatus == "running" {
			// If the gateway cannot be safely replaced, keeping a connected
			// VMM alive would leave its unverified egress policy in effect.
			slog.Error("krucible.netd_quarantine", "sandbox_id", vm.ID, "error", reason)
			killHelper(vm.HelperPID, vm.specPath(), e.cfg.VMMBinary)
			e.emitLifecycle(engine.LifecycleEvent{Kind: engine.NetworkLost, EngineID: vm.ID,
				SandboxID: vm.sandboxRef, UserID: vm.UserID,
				Reason: "gateway recovery failed: " + reason.Error() + "; existing guests cannot reattach their Unixstream NIC until restarted"})
		} else {
			helper = e.adoptHelper(vm, recStatus)
		}
		switch helper {
		case "running", "paused":
			vm.Status, vm.Thermal = "running", "hot"
			vm.Agent = agent.NewKrucibleClient(vm.ControlUDS, vm.ForwardUDS, vm.Token)
			if helper == "paused" {
				vm.Thermal, vm.AgentInfoErr = "warm", errAgentInfoPaused
			} else {
				if vm.AgentInfo, vm.AgentInfoErr = queryAgentInfo(context.Background(), vm.Agent); vm.AgentInfoErr != nil {
					slog.Warn("krucible.agent.info", "id", vm.ID, "error", vm.AgentInfoErr)
				}
			}
			e.adoptScope(vm, identity)
		default:
			vm.Status, vm.Thermal, vm.HelperPID, vm.scope = "stopped", "cold", 0, placedScope{}
		}
		vm.persist()
		slog.Info("krucible recovered sandbox", "id", vm.ID, "name", vm.Name,
			"helper", helper, "status", vm.Status, "thermal", vm.Thermal)
	}
	killStrays(recovered, e.cfg.VMMBinary)
	// Replay even absent policies: a registered old grant must be replaced by
	// deny. No helper is allowed to rely on a versionless control socket.
	for _, vm := range recovered {
		if vm.Status == "running" && e.netdRunning(vm.netdKey) {
			if err := e.pushSandboxPolicy(vm); err != nil {
				slog.Warn("krucible.netd_policy_replay_failed", "sandbox_id", vm.ID, "error", err)
			}
		}
	}
	for _, vm := range recovered {
		if vm.Status == "running" {
			e.watchAdoptedVM(vm)
		}
	}
	e.reportOrphanScopes()
	return nil
}

// killStrays kills every helper still running the spec of a sandbox recovered
// as stopped. Its record has lost track of it: a daemon that couldn't
// recognise it (one rolled back across a change in how helpers are started,
// say) recorded the sandbox stopped and let it run. It is no one's to adopt,
// and the sandbox's next boot would share its disks with it. Match the full
// spec path, not the sandbox ID: another daemon can run the same ID.
func killStrays(recovered []*VM, binary string) {
	stopped := map[string]*VM{}
	for _, vm := range recovered {
		if vm.Status == "stopped" {
			stopped[vm.specPath()] = vm
		}
	}
	if len(stopped) == 0 {
		return
	}
	pids, err := listPIDs()
	if err != nil {
		slog.Warn("krucible.recover.stray_scan_failed", "error", err)
		return
	}
	for _, pid := range pids {
		args, err := procArgs(pid)
		if err != nil || len(args) != 2 {
			continue
		}
		if vm := stopped[args[1]]; vm != nil && isHelper(pid, args[1], binary) {
			slog.Warn("krucible.recover.stray_helper_killed", "sandbox_id", vm.ID, "pid", pid)
			killHelper(pid, args[1], binary)
		}
	}
}

// adoptHelper says what the helper a record names is doing: "running" or
// "paused" for one to adopt, "" for none. It must still run this sandbox's
// spec and answer on its control socket. One that is this sandbox's but can't
// be adopted — wedged, or launched by a daemon that went away before the guest
// came up — is killed: the sandbox's next boot would share its disks.
func (e *Engine) adoptHelper(vm *VM, recStatus string) string {
	pid, spec := vm.HelperPID, vm.specPath()
	if pid <= 0 || !pidAlive(pid) || !isHelper(pid, spec, e.cfg.VMMBinary) {
		return ""
	}
	if recStatus != "running" {
		slog.Warn("krucible recover: killing a helper whose launch never finished", "id", vm.ID, "pid", pid)
		killHelper(pid, spec, e.cfg.VMMBinary)
		return ""
	}
	state, err := e.helperState(vm)
	if err != nil {
		slog.Warn("krucible recover: killing a helper that doesn't answer", "id", vm.ID, "pid", pid, "error", err)
		killHelper(pid, spec, e.cfg.VMMBinary)
		return ""
	}
	return state
}

// helperState asks a live helper whether its VM is running or paused. The VMM
// answers on its control socket while the guest's vCPUs are parked, when the
// guest's agent can't. A helper without one (a build that can't pause) is
// running if its agent answers.
func (e *Engine) helperState(vm *VM) (string, error) {
	if vm.baseSpec.ControlSocketUDS == "" {
		if e.agentResponds(vm) {
			return "running", nil
		}
		return "", errors.New("agent not answering")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	reply, err := controlCmd(ctx, vm.CtlSockUDS, "STATUS")
	if err != nil {
		return "", err
	}
	if reply != "running" && reply != "paused" {
		return "", fmt.Errorf("control STATUS: unexpected reply %q", reply)
	}
	return reply, nil
}

// netdRunning checks identity as well as the pid: a crashed owned netd can
// still be a zombie until its wait goroutine has updated the instance.
func (e *Engine) netdRunning(ownerKey string) bool {
	e.netdMu.Lock()
	inst := e.netds[ownerKey]
	e.netdMu.Unlock()
	if inst == nil {
		return false
	}
	inst.mu.Lock()
	pid, sock := inst.pid, inst.sock
	inst.mu.Unlock()
	return pid > 0 && pidAlive(pid) && isNetd(pid, sock)
}

const stateFile = "state.json"

// agentResponds probes a recovered helper's agent with a short timeout.
func (e *Engine) agentResponds(vm *VM) bool {
	if vm.ControlUDS == "" {
		return false
	}
	ag := agent.NewKrucibleClient(vm.ControlUDS, vm.ForwardUDS, vm.Token)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return ag.WaitReady(ctx, 3*time.Second) == nil
}
