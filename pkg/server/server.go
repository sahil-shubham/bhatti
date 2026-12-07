package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pkg "github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/agent/proto"
	"github.com/sahil-shubham/bhatti/pkg/backup"
	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

type contextKey string

const userContextKey contextKey = "user"
const requestIDKey contextKey = "request_id"

// ThermalEngine is optionally implemented by engines that support thermal management.
type ThermalEngine interface {
	EnsureHot(ctx context.Context, id string) error
	ThermalState(id string) string
	Pause(ctx context.Context, id string) error
	Activity(ctx context.Context, id string) (*proto.ActivityInfo, error)
}

// ForcePause is an optional thermal capability for an unresponsive guest.
// Unlike a normal pause, it must not wait for (or claim) a guest sync.
type ForcePause interface {
	ForcePause(ctx context.Context, id string) error
}

// A stopped VM can still return an error if its last guest sync failed.
// Callers must distinguish that durability warning from a failed power-off.
type uncleanStop interface {
	UncleanStopReason() string
}

func uncleanStopReason(err error) (string, bool) {
	var stopped uncleanStop
	if !errors.As(err, &stopped) {
		return "", false
	}
	return stopped.UncleanStopReason(), true
}

func (s *Server) recordUncleanStop(sb store.Sandbox, reason string) {
	s.RecordEvent(store.Event{
		Type: "sandbox.unclean_stop", UserID: sb.CreatedBy, SandboxID: sb.ID,
		Meta: map[string]any{"name": sb.Name, "reason": reason},
	})
}

// ThermalSupport is implemented by engines whose thermal support depends on
// runtime configuration (krucible: whether its VMM build can pause). An engine
// that implements ThermalEngine but reports false here is treated as having no
// thermal management at all.
type ThermalSupport interface {
	ThermalSupported() bool
}

// thermalOf returns e's thermal interface if it has one and it's usable.
func thermalOf(e engine.Engine) (ThermalEngine, bool) {
	te, ok := e.(ThermalEngine)
	if !ok || !thermalUsable(e) {
		return nil, false
	}
	return te, true
}

// thermalUsable is false only for an engine that explicitly reports no
// thermal support.
func thermalUsable(e engine.Engine) bool {
	ts, ok := e.(ThermalSupport)
	return !ok || ts.ThermalSupported()
}

// ThermalConfig controls automatic thermal transitions.
type ThermalConfig struct {
	WarmTimeout time.Duration // idle → warm (default 30s)
	ColdTimeout time.Duration // warm idle → cold (default 30min)
}

// Server is the HTTP API server.
type Server struct {
	engine      engine.Engine
	store       *store.Store
	dataDir     string // path to data directory (for age.key)
	nodeName    string
	admission   pkg.AdmissionConfig
	placing     inflightPlacements
	mountRoots  []string // configured roots for live host-directory binds; nil disables mounts
	configPath  string   // primary loaded server config, for diagnostics
	configPaths []string // all files read by the daemon, protected from live mounts
	mux         *http.ServeMux
	limiter     *rateLimiter
	// bgMu serializes worker registration with Close, so bg.Add never races Wait.
	bgMu             sync.Mutex
	ctx              context.Context
	cancel           context.CancelFunc
	bg               sync.WaitGroup
	closed           bool
	lifecycle        *serverLifecycle
	onWorkerExit     func(string) // optional shutdown test hook, under bgMu
	clusterAdmin     LocalClusterAdmin
	clusterBarrier   func(context.Context) error
	forwarder        Forwarder
	clusterHealth    func() bool
	clusterReady     atomic.Bool
	startTime        time.Time
	lastActivity     sync.Map // engineID → time.Time — host-side activity cache
	snapshotFailures sync.Map // engineID → *atomic.Int64 — consecutive snapshot failure count
	thermalFails     sync.Map // engineID → *atomic.Int64 — consecutive Activity query failures

	// Task cancellation for async operations (image pull)
	pullCancelMu sync.Mutex
	pullCancels  map[string]context.CancelFunc // taskID → cancel

	imageMu     sync.Mutex
	imageGates  map[imageName]*imageGate
	onImageLock func(string, string) // optional test hook, before acquiring the name gate

	volumeGateMu sync.Mutex
	volumeGates  map[volumeName]*volumeAttachmentGate

	// Live WebSocket tunnels, closed on Destroy even when the guest engine
	// leaves established streams open. No host listeners are created.
	tunnelMu         sync.Mutex
	tunnels          map[string]map[*tunnelSession]struct{}
	tunnelDestroying map[string]int

	// API routing: handler is the middleware chain over mux (apiHandler),
	// public marks by pattern the routes served without a key (its keys are
	// exactly the registered patterns), reqMetrics times requests per route.
	handler    http.Handler
	public     map[string]bool
	reqMetrics *requestMetrics

	// Request counters, read by the metrics snapshot goroutine and MetricsText.
	requestTotal  atomic.Int64
	requestErrors atomic.Int64
	authFailures  atomic.Int64
	rateLimited   atomic.Int64

	// Observability
	events *EventRecorder
	// eventStreamCtx is what GET /events follow streams run under: it ends with
	// ctx, and endEventStreams ends it sooner (see EndEventStreams).
	eventStreamCtx  context.Context
	endEventStreams context.CancelFunc

	// Public proxy (set via options)
	domains         []Domain            // domain mode's public names; empty outside domain mode
	defaultEgress   string              // posture for creates that don't name one; "" = none
	loharPath       string              // guest agent written into pulled/imported OCI images
	publicProxyAddr string              // e.g. "host:8443" (for URL generation)
	publicProxy     *PublicProxyHandler // nil until configured
	resumeSem       chan struct{}       // bounds concurrent cold resumes

	// Backup
	backupBackend backup.Backend // nil if backup not configured

	// Web shell
	shellSessions *shellSessionTracker
	shellLimiter  *shellRateLimiter

	// interactiveAttach counts live interactive clients (CLI/web shell, piped
	// exec WS) per engineID; a non-zero count pins the sandbox hot.
	interactiveMu     sync.Mutex
	interactiveAttach map[string]int

	// transitionGates serialize a sandbox's thermal transition with a new
	// interactive/backup pin. The global mutex only guards this small map:
	// one guest's slow sync must never block another tenant's attachment.
	transitionMu    sync.Mutex
	transitionGates map[string]*transitionGate
}

type transitionGate struct {
	mu   sync.Mutex
	refs int // holders and waiters; delete only when neither remains
}

func (s *Server) lockTransition(engineID string) *transitionGate {
	s.transitionMu.Lock()
	if s.transitionGates == nil {
		s.transitionGates = make(map[string]*transitionGate)
	}
	gate := s.transitionGates[engineID]
	if gate == nil {
		gate = &transitionGate{}
		s.transitionGates[engineID] = gate
	}
	gate.refs++
	s.transitionMu.Unlock()
	gate.mu.Lock()
	return gate
}

func (s *Server) unlockTransition(engineID string, gate *transitionGate) {
	gate.mu.Unlock()
	s.transitionMu.Lock()
	gate.refs--
	if gate.refs == 0 {
		delete(s.transitionGates, engineID)
	}
	s.transitionMu.Unlock()
}

// maxThermalFailures is the number of consecutive Activity query failures
// before a sandbox is force-paused. At 10-second thermal intervals this
// means ~100 seconds of agent silence. keep_hot sandboxes are exempt.
const maxThermalFailures = 10

// incrementThermalFails bumps and returns the consecutive failure count.
// The sync.Map value is *atomic.Int64; LoadOrStore returns the existing
// or newly-inserted pointer, and Add(1) on that pointer is atomic. If a
// concurrent resetThermalFails (Delete) wins the race, our Add operates
// on a detached pointer and the map state remains empty — the bug the
// previous LoadOrStore→Store shape allowed (resurrection of the counter
// after a Delete) is gone.
func (s *Server) incrementThermalFails(engineID string) int {
	v, _ := s.thermalFails.LoadOrStore(engineID, new(atomic.Int64))
	return int(v.(*atomic.Int64).Add(1))
}

// resetThermalFails clears the failure counter for an engine.
func (s *Server) resetThermalFails(engineID string) {
	s.thermalFails.Delete(engineID)
}

// thermalFailsCount returns the current count, or 0 if absent.
func (s *Server) thermalFailsCount(engineID string) int {
	v, ok := s.thermalFails.Load(engineID)
	if !ok {
		return 0
	}
	return int(v.(*atomic.Int64).Load())
}

// incrementSnapshotFailures bumps and returns the consecutive snapshot
// failure count. Same race-free shape as incrementThermalFails.
func (s *Server) incrementSnapshotFailures(engineID string) int {
	v, _ := s.snapshotFailures.LoadOrStore(engineID, new(atomic.Int64))
	return int(v.(*atomic.Int64).Add(1))
}

// resetSnapshotFailures clears the snapshot failure counter for an engine.
func (s *Server) resetSnapshotFailures(engineID string) {
	s.snapshotFailures.Delete(engineID)
}

// snapshotFailuresCount returns the current count, or 0 if absent.
func (s *Server) snapshotFailuresCount(engineID string) int {
	v, ok := s.snapshotFailures.Load(engineID)
	if !ok {
		return 0
	}
	return int(v.(*atomic.Int64).Load())
}

// touchActivity records that a sandbox was accessed via the API.
// The thermal manager checks this before querying the guest agent,
// avoiding a TCP connection per sandbox per thermal cycle.
func (s *Server) touchActivity(engineID string) {
	s.lastActivity.Store(engineID, time.Now())
	s.resetSnapshotFailures(engineID) // reset retry counter on user activity
	s.resetThermalFails(engineID)     // reset thermal failure counter on user activity
}

// attachInteractive marks a live interactive client (CLI/web shell, piped exec
// WS) attached to engineID. While attached the sandbox is pinned hot: the
// thermal manager never pauses or snapshots it, because on krucible a paused or
// restored vsock does not survive resume — cooling under an attached client
// strands the shell with no way back. Host-authoritative, so it does not depend
// on the guest agent's AttachedSessions report.
func (s *Server) attachInteractive(engineID string) {
	gate := s.lockTransition(engineID)
	s.interactiveMu.Lock()
	s.interactiveAttach[engineID]++
	s.interactiveMu.Unlock()
	s.touchActivity(engineID)
	s.unlockTransition(engineID, gate)
}

// detachInteractive releases one interactive client and restarts the idle clock
// from detach, so a just-closed shell isn't cold-stopped on stale activity.
func (s *Server) detachInteractive(engineID string) {
	gate := s.lockTransition(engineID)
	s.interactiveMu.Lock()
	if n := s.interactiveAttach[engineID] - 1; n <= 0 {
		delete(s.interactiveAttach, engineID)
	} else {
		s.interactiveAttach[engineID] = n
	}
	s.interactiveMu.Unlock()
	s.touchActivity(engineID)
	s.unlockTransition(engineID, gate)
}

// hasInteractiveAttach reports whether any interactive client is attached.
func (s *Server) hasInteractiveAttach(engineID string) bool {
	s.interactiveMu.Lock()
	defer s.interactiveMu.Unlock()
	return s.interactiveAttach[engineID] > 0
}

// TouchActivity is the exported version of touchActivity for use by
// PublicProxyHandler's WebSocket activity callback (wired in main.go).
func (s *Server) TouchActivity(engineID string) {
	s.touchActivity(engineID)
}

// ServerOption configures the server.
type ServerOption func(*Server)

// Domain is one public name the daemon answers to in domain mode: the API host
// and the zone its published aliases live under (<alias>.<zone>).
type Domain struct {
	APIHost   string
	ProxyZone string
}

// WithDomains turns on domain mode for these names. URLs the API returns use
// the domain the request arrived on, or the first for requests on none of
// them (the unix socket).
func WithDomains(domains ...Domain) ServerOption {
	return func(s *Server) { s.domains = domains }
}

// domainFor is the domain whose API host r arrived on, else the first; the
// zero Domain outside domain mode.
func (s *Server) domainFor(r *http.Request) Domain {
	host := stripPort(r.Host)
	for _, d := range s.domains {
		if d.APIHost == host {
			return d
		}
	}
	if len(s.domains) > 0 {
		return s.domains[0]
	}
	return Domain{}
}

func (s *Server) isAPIHost(host string) bool {
	for _, d := range s.domains {
		if d.APIHost == host {
			return true
		}
	}
	return false
}

// aliasFor returns the alias a host names under the longest zone it falls in.
func (s *Server) aliasFor(host string) (string, bool) {
	zone := ""
	for _, d := range s.domains {
		if len(d.ProxyZone) > len(zone) && strings.HasSuffix(host, "."+d.ProxyZone) {
			zone = d.ProxyZone
		}
	}
	if zone == "" {
		return "", false
	}
	alias := strings.TrimSuffix(host, "."+zone)
	return alias, alias != ""
}

// WithPublicProxyAddr sets the address used for generating public URLs.
func WithPublicProxyAddr(addr string) ServerOption {
	return func(s *Server) { s.publicProxyAddr = addr }
}

// WithLoharPath sets the guest agent binary that image pull and import write
// into converted OCI images (the runtime's bin/lohar).
func WithLoharPath(path string) ServerOption {
	return func(s *Server) { s.loharPath = path }
}

// WithDefaultEgress sets the egress posture ("none", "deny" or "public") for
// sandboxes created without one. Unset means "none".
func WithDefaultEgress(posture string) ServerOption {
	return func(s *Server) { s.defaultEgress = posture }
}

// WithMountRoots permits live host-directory mounts only below these roots.
// Empty roots disable mounts; configPaths lists every file read by LoadConfig.
func WithMountRoots(roots, configPaths []string) ServerOption {
	return func(s *Server) {
		s.mountRoots = append([]string(nil), roots...)
		s.configPaths = append([]string(nil), configPaths...)
		if len(configPaths) > 0 {
			s.configPath = configPaths[0]
		}
	}
}

// WithRateLimits sets the per-user request budgets; zero fields keep the
// defaults. The caller has validated them.
func WithRateLimits(limits pkg.RateLimits) ServerOption {
	return func(s *Server) { s.limiter = newRateLimiter(limits) }
}

func WithNodeName(name string) ServerOption {
	return func(s *Server) { s.nodeName = name }
}

func WithAdmission(limits pkg.AdmissionConfig) ServerOption {
	return func(s *Server) { s.admission = limits }
}

// WithBackupBackend sets the S3-compatible backup backend.
func WithBackupBackend(b backup.Backend) ServerOption {
	return func(s *Server) { s.backupBackend = b }
}

// New creates a new API server. dataDir is the path to the data directory
// containing age.key for secret encryption.
func New(eng engine.Engine, st *store.Store, dataDir string, opts ...ServerOption) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	streamCtx, endStreams := context.WithCancel(ctx)
	s := &Server{
		ctx:               ctx,
		cancel:            cancel,
		eventStreamCtx:    streamCtx,
		endEventStreams:   endStreams,
		engine:            eng,
		lifecycle:         newServerLifecycle(),
		store:             st,
		dataDir:           dataDir,
		mux:               http.NewServeMux(),
		limiter:           newRateLimiter(pkg.RateLimits{}),
		startTime:         time.Now(),
		pullCancels:       make(map[string]context.CancelFunc),
		tunnels:           make(map[string]map[*tunnelSession]struct{}),
		tunnelDestroying:  make(map[string]int),
		resumeSem:         make(chan struct{}, 10),
		shellSessions:     newShellSessionTracker(5),
		shellLimiter:      newShellRateLimiter(10),
		interactiveAttach: map[string]int{},
	}
	for _, opt := range opts {
		opt(s)
	}
	s.routes()
	s.handler = s.apiHandler()
	if s.clusterBarrier == nil {
		s.startTaskCleanup()
	}
	return s
}

// ResumeSem returns the resume semaphore for sharing with PublicProxyHandler.
func (s *Server) ResumeSem() chan struct{} { return s.resumeSem }

// SetPublicProxy sets the public proxy handler (called after server creation
// when the handler is created in main.go with shared resumeSem).
func (s *Server) SetPublicProxy(h *PublicProxyHandler) {
	h.server = s
	s.publicProxy = h
}

// HostPolicy returns nil for hosts that should be issued TLS certificates.
// Used by autocert.Manager during TLS handshake for uncached certs.
// Checks in-memory route cache first to avoid SQLite queries from
// unauthenticated TLS handshakes (DoS protection).
func (s *Server) HostPolicy(ctx context.Context, host string) error {
	if s.isAPIHost(host) {
		return nil
	}
	if alias, ok := s.aliasFor(host); ok {
		// Fast path: check in-memory route cache
		if s.publicProxy != nil {
			if _, ok := s.publicProxy.routeCache.Get(alias); ok {
				return nil
			}
		}
		// Slow path: SQLite lookup
		if _, err := s.store.GetPublishRuleByAlias(ctx, alias); err != nil {
			return fmt.Errorf("no publish rule for %q", alias)
		}
		return nil
	}
	return fmt.Errorf("unknown host: %s", host)
}

// stripPort removes the port from a host:port string.
func stripPort(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

// startTaskCleanup deletes completed/failed tasks older than 24 hours.
func (s *Server) startTaskCleanup() {
	s.startBackground("task cleanup", func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				if n, err := s.store.CleanupOldTasks(s.ctx, 24*time.Hour); err != nil {
					slog.Warn("task cleanup failed", "error", err)
				} else if n > 0 {
					slog.Info("cleaned up old tasks", "count", n)
				}
			}
		}
	})
}

// startBackground serializes registration with shutdown: Add cannot race Wait.
func (s *Server) startBackground(name string, fn func()) bool {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.closed {
		return false
	}
	s.bg.Add(1)
	goSafe(name, func() {
		defer s.bg.Done()
		defer func() {
			s.bgMu.Lock()
			hook := s.onWorkerExit
			s.bgMu.Unlock()
			if hook != nil {
				hook(name)
			}
		}()
		fn()
	})
	return true
}

// Close cancels and joins every server-owned loop before flushing events.
// Request-owned WebSockets and proxy relays may outlive the server; late
// RecordEvent calls are safe no-ops.
func (s *Server) Close() {
	s.bgMu.Lock()
	s.closed = true
	s.cancel()
	s.bgMu.Unlock()
	s.bg.Wait()
	if s.events != nil {
		s.events.Close()
	}
}

// Shutdown is the daemon's exit once its listeners have drained. It leaves
// every sandbox as it is — running, paused or stopped: the engine lets go of
// its VMs without stopping them and the next daemon adopts them, so a restart
// (an upgrade, `systemctl restart`, a cert-renewal hook) never reboots a guest.
//
// A planned host reboot is the one shutdown that should checkpoint running
// sandboxes first, since their VMs won't outlive it. That would go here,
// before the engine lets go.
func (s *Server) Shutdown(sig string) {
	s.RecordEvent(store.Event{Type: "daemon.shutdown", Meta: map[string]any{"signal": sig}})
	s.Close()
	if e, ok := s.engine.(interface{ Shutdown() }); ok {
		e.Shutdown()
	}
}

// RecoverSandboxes brings the store in line with the sandboxes the engine
// recovered at startup. One whose VM outlived the previous daemon is running,
// and its idle clock starts now: the thermal manager skips a warm sandbox it
// has no activity time for, which would leave it warm for good. One whose VM
// died while no daemon was watching is stopped, to boot fresh on next use.
//
// A keep_hot sandbox in that last group is marked restart_pending, which is
// what StartKeepHotRecovery boots. One already stored stopped was stopped on
// purpose (or before this restart) and stays that way.
func (s *Server) RecoverSandboxes(ctx context.Context) {
	initOf, _ := s.engine.(interface{ HasInit(id string) (bool, bool) })
	ownerOf, _ := s.engine.(interface{ RecoverOwner(id, userID string) error })
	sandboxes, err := s.store.ListNodeSandboxes(ctx, s.nodeName)
	if err != nil {
		slog.Warn("recover sandboxes: list", "error", err)
		return
	}
	s.reapSandboxTombstones(ctx, sandboxes, s.clusterBarrier != nil)
	for _, sb := range sandboxes {
		if sb.Status == "destroying" || sb.Status == "destroyed" {
			continue
		}
		// Historical owners are known even when the engine cannot report a VM.
		if ownerOf != nil && sb.CreatedBy != "" {
			if err := ownerOf.RecoverOwner(sb.EngineID, sb.CreatedBy); err != nil {
				slog.Warn("sandbox.owner_recovery_failed", "sandbox_id", sb.ID, "engine_id", sb.EngineID, "error", err)
			}
		}
		info, err := s.engine.Status(ctx, sb.EngineID)
		if err != nil {
			continue // the engine has no record of it
		}
		// has_init came after v2.3: rows from before it read 0. The engine's
		// boot config knows; without this, a published --init app on such a
		// sandbox 502s on its first request after an idle stop.
		if initOf != nil {
			if has, known := initOf.HasInit(sb.EngineID); known && has != sb.HasInit {
				s.store.UpdateSandboxHasInit(detached(ctx), sb.ID, has)
			}
		}
		// The boot config names the CA the broker signs with. Copies made
		// before copies' boot configs did, and any copy whose boot config
		// couldn't be updated when it was made, would drop that CA at their
		// next cold boot.
		if ca, err := s.store.GetSandboxCA(ctx, sb.ID); err == nil && ca.UserID == sb.CreatedBy {
			s.bootWithCA(ctx, sb, ca.CertPEM)
		}
		switch {
		case info.Status == "running":
			if err := s.checkStoredMounts(sb.EngineID); err != nil {
				slog.Warn("sandbox.mount_policy_violation", "sandbox_id", sb.ID, "name", sb.Name, "error", err)
				s.RecordEvent(store.Event{
					Type: "sandbox.mount_policy_violation", UserID: sb.CreatedBy, SandboxID: sb.ID,
					Meta: map[string]any{"name": sb.Name, "error": err.Error()},
				})
			}
			s.lastActivity.Store(sb.EngineID, time.Now())
			if sb.Status != "running" {
				slog.Info("sandbox running after restart", "sandbox", sb.Name, "id", sb.ID, "from_status", sb.Status)
				s.store.UpdateSandboxStatus(detached(ctx), sb.ID, "running")
			}
		case sb.Status == "running":
			slog.Info("sandbox stopped while the daemon was down", "sandbox", sb.Name, "id", sb.ID)
			s.store.StopSandboxUnexpected(detached(ctx), sb.ID) // marks keep_hot for the startup wake
			s.RecordEvent(store.Event{
				Type: "sandbox.stopped", UserID: sb.CreatedBy, SandboxID: sb.ID,
				Meta: map[string]any{"name": sb.Name, "reason": "lost"},
			})
		}
	}
}

// StartBackupScheduler runs scheduled volume backups based on config.
func (s *Server) StartBackupScheduler(schedules []pkg.BackupSchedule) {
	if s.backupBackend == nil || len(schedules) == 0 {
		return
	}

	s.startBackground("backup scheduler", func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case now := <-ticker.C:
				for _, sched := range schedules {
					if !cronMatch(sched.Cron, now) {
						continue
					}
					s.runScheduledBackup(s.ctx, sched)
				}
			}
		}
	})

	slog.Info("backup scheduler started", "schedules", len(schedules))
}

func (s *Server) runScheduledBackup(ctx context.Context, sched pkg.BackupSchedule) {
	volumes, err := s.store.ListNodeVolumesByName(ctx, s.nodeName, sched.Volume)
	if err != nil {
		slog.Error("volume.backup.list_failed", "volume", sched.Volume, "error", err)
		return
	}
	for i := range volumes {
		vol := &volumes[i]
		backupCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
		result, err := s.performVolumeBackup(backupCtx, vol)
		cancel()
		if err != nil {
			slog.Error("scheduled backup failed",
				"volume", sched.Volume, "user", vol.UserID, "error", err)
			s.RecordEvent(store.Event{
				Type: "volume.backup_failed", UserID: vol.UserID,
				Meta: map[string]any{"name": sched.Volume, "error": err.Error()},
			})
			continue
		}
		slog.Info("scheduled backup complete",
			"volume", sched.Volume, "backup_id", result.ID, "size", result.SizeBytes)

		// Apply retention
		if sched.Retention > 0 {
			old, err := s.store.OldestVolumeBackups(ctx, vol.UserID, sched.Volume, sched.Retention)
			if err != nil {
				slog.Warn("retention query failed", "error", err)
				continue
			}
			for _, b := range old {
				if err := s.backupBackend.Delete(ctx, b.S3Key); err != nil {
					slog.Warn("retention delete from s3 failed", "key", b.S3Key, "error", err)
				}
				s.store.DeleteVolumeBackup(ctx, vol.UserID, b.ID)
				slog.Info("retention: deleted old backup", "backup_id", b.ID, "volume", sched.Volume)
			}
		}
	}
}

// cronMatch checks if a cron expression matches the given time.
// Supports standard 5-field cron: minute hour day month weekday.
// Each field can be * (any) or a number. No ranges/steps for simplicity.
func cronMatch(expr string, t time.Time) bool {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return false
	}
	values := []int{t.Minute(), t.Hour(), t.Day(), int(t.Month()), int(t.Weekday())}
	for i, field := range fields {
		if field == "*" {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(field, "%d", &n); err != nil {
			return false
		}
		if values[i] != n {
			return false
		}
	}
	return true
}

// StartThermalManager starts the background goroutine that transitions idle
// sandboxes through thermal states: hot → warm → cold.
// A missing thermal implementation is a startup error, not a disabled manager.
func (s *Server) StartThermalManager(cfg ThermalConfig) error {
	te, ok := s.engine.(ThermalEngine)
	if !ok {
		return fmt.Errorf("engine %T does not implement thermal management", s.engine)
	}
	if !thermalUsable(s.engine) {
		slog.Warn("thermal management unavailable for this VMM build")
		return nil
	}
	if cfg.WarmTimeout == 0 {
		cfg.WarmTimeout = 30 * time.Second
	}
	if cfg.ColdTimeout == 0 {
		cfg.ColdTimeout = 30 * time.Minute
	}

	s.startBackground("thermal manager", func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				s.runThermalCycle(te, cfg)
			}
		}
	})
	return nil
}

func (s *Server) runThermalCycle(te ThermalEngine, cfg ThermalConfig) {
	sandboxes, err := s.store.ListNodeSandboxes(s.ctx, s.nodeName)
	if err != nil {
		return
	}
	// Process hot guests before scheduling the potentially slow guest-wide
	// sync of warm→cold stops, even if the warm guests appear first in the list.
	type coldCandidate struct {
		sandbox *store.Sandbox
		idle    time.Duration
	}
	var coldStops []coldCandidate
	for i := range sandboxes {
		sb := &sandboxes[i]
		if sb.Status != "running" {
			continue
		}

		// Sandboxes with keep_hot skip thermal management entirely.
		// Used for autonomous agents that maintain persistent external
		// connections (e.g. Slack WebSocket) that would die if paused.
		if sb.KeepHot {
			continue
		}

		// An attached interactive client (CLI/web shell, piped exec) pins the
		// sandbox hot. Never pause or snapshot it — on krucible a paused/restored
		// vsock does not survive resume, so cooling under an attached client
		// strands the session. Host-authoritative (not the agent's report).
		if s.hasInteractiveAttach(sb.EngineID) {
			s.touchActivity(sb.EngineID)
			continue
		}

		thermal := te.ThermalState(sb.EngineID)

		// --- Warm → Cold: Stop resumes the vCPUs and syncs the guest. ---
		if thermal == "warm" {
			ts, ok := s.lastActivity.Load(sb.EngineID)
			if !ok {
				continue
			}
			idle := time.Since(ts.(time.Time))
			if idle > cfg.ColdTimeout {
				coldStops = append(coldStops, coldCandidate{sandbox: sb, idle: idle})
			}
			continue
		}

		if thermal != "hot" {
			continue
		}

		// --- Hot → Warm: query agent (vCPUs running, agent can respond) ---

		// Fast path: host-side activity cache.
		if ts, ok := s.lastActivity.Load(sb.EngineID); ok {
			if time.Since(ts.(time.Time)) < cfg.WarmTimeout {
				continue
			}
		}

		// Slow path: ask the agent for authoritative activity info.
		actCtx, actCancel := context.WithTimeout(context.Background(), 5*time.Second)
		activity, err := te.Activity(actCtx, sb.EngineID)
		actCancel()
		if err != nil {
			count := s.incrementThermalFails(sb.EngineID)
			slog.Warn("thermal activity query failed",
				"sandbox", sb.Name, "error", err,
				"consecutive_failures", count)
			if count >= maxThermalFailures {
				slog.Error("thermal force-pause: agent unresponsive",
					"sandbox", sb.Name, "failures", count)
				gate := s.lockTransition(sb.EngineID)
				if s.hasInteractiveAttach(sb.EngineID) {
					s.unlockTransition(sb.EngineID, gate)
					s.resetThermalFails(sb.EngineID)
					continue
				}
				// Never call the normal Pause fallback here: it may wait
				// on an agent that has already failed ten probes.
				pauseCtx, pauseCancel := context.WithTimeout(context.Background(), 3*time.Second)
				var pauseErr error
				if force, ok := s.engine.(ForcePause); ok {
					pauseErr = force.ForcePause(pauseCtx, sb.EngineID)
				} else {
					pauseErr = fmt.Errorf("engine %T has no agentless force pause", s.engine)
				}
				pauseCancel()
				if pauseErr == nil {
					s.lastActivity.Store(sb.EngineID, time.Now())
				}
				s.unlockTransition(sb.EngineID, gate)
				if pauseErr != nil {
					slog.Warn("thermal force-pause failed", "sandbox", sb.Name, "error", pauseErr)
				} else {
					slog.Info("thermal transition", "sandbox", sb.Name,
						"from", "hot", "to", "warm", "reason", "force-pause")
					s.RecordEvent(store.Event{
						Type: "thermal.force_pause", UserID: sb.CreatedBy, SandboxID: sb.ID,
						Meta: map[string]any{"sandbox": sb.Name, "consecutive_failures": count},
					})
				}
				s.resetThermalFails(sb.EngineID)
			}
			continue
		}
		s.resetThermalFails(sb.EngineID) // success — reset counter

		idle := time.Since(time.Unix(activity.LastActivityUnix, 0))

		if idle > cfg.WarmTimeout && activity.AttachedSessions == 0 {
			gate := s.lockTransition(sb.EngineID)
			if s.hasInteractiveAttach(sb.EngineID) {
				s.unlockTransition(sb.EngineID, gate)
				continue
			}
			pauseCtx, pauseCancel := context.WithTimeout(context.Background(), 5*time.Second)
			pauseErr := te.Pause(pauseCtx, sb.EngineID)
			pauseCancel()
			if pauseErr == nil {
				// Cold timeout begins at the completed pause, not at the
				// last user operation or the earlier Activity query.
				s.lastActivity.Store(sb.EngineID, time.Now())
			}
			s.unlockTransition(sb.EngineID, gate)
			if pauseErr != nil {
				slog.Warn("thermal pause failed", "sandbox", sb.Name, "error", pauseErr)
				continue
			}
			slog.Info("thermal transition", "sandbox", sb.Name,
				"from", "hot", "to", "warm", "idle", idle.Round(time.Second))
			s.RecordEvent(store.Event{
				Type: "thermal.pause", UserID: sb.CreatedBy, SandboxID: sb.ID,
				Meta: map[string]any{"sandbox": sb.Name, "idle_s": int(idle.Seconds())},
			})
		} else if activity.AttachedSessions > 0 {
			slog.Debug("thermal skip: active sessions",
				"sandbox", sb.Name, "sessions", activity.AttachedSessions)
		} else if activity.BusyReason != "" {
			slog.Debug("thermal skip: guest busy",
				"sandbox", sb.Name, "reason", activity.BusyReason, "idle", idle.Round(time.Second))
		}
	}
	// Cold transitions can each spend a bounded interval on guest sync; do
	// several at once without serializing N guests or spawning N goroutines.
	// Wait here so Close and synchronous callers observe completed transitions.
	if len(coldStops) == 1 {
		s.stopColdSandbox(coldStops[0].sandbox, coldStops[0].idle)
		return
	}
	if len(coldStops) == 0 {
		return
	}
	jobs := make(chan coldCandidate)
	var workers sync.WaitGroup
	for range min(8, len(coldStops)) {
		workers.Add(1)
		goSafe("thermal cold stop", func() {
			defer workers.Done()
			for candidate := range jobs {
				s.stopColdSandbox(candidate.sandbox, candidate.idle)
			}
		})
	}
	for _, candidate := range coldStops {
		jobs <- candidate
	}
	close(jobs)
	workers.Wait()
}

func (s *Server) stopColdSandbox(sb *store.Sandbox, idle time.Duration) {
	// Pinning and this transition are serialized for this sandbox, without
	// blocking other tenants' attachments during Stop.
	gate := s.lockTransition(sb.EngineID)
	if s.hasInteractiveAttach(sb.EngineID) {
		s.unlockTransition(sb.EngineID, gate)
		return
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 60*time.Second)
	stopErr := s.engine.Stop(stopCtx, sb.EngineID)
	stopCancel()
	reason, poweredOffUnclean := uncleanStopReason(stopErr)
	if stopErr == nil || poweredOffUnclean {
		s.store.StopSandbox(detached(s.ctx), sb.ID)
	}

	if stopErr != nil && !poweredOffUnclean {
		// A genuine power-off failure leaves the VM warm; retry.
		count := s.incrementSnapshotFailures(sb.EngineID)
		if count >= 3 {
			slog.Error("thermal cold stop failed 3 times — marking unknown",
				"sandbox", sb.Name, "id", sb.ID, "error", stopErr,
				"attempts", count)
			s.store.UpdateSandboxStatus(detached(s.ctx), sb.ID, "unknown")
			s.resetSnapshotFailures(sb.EngineID)
		} else {
			slog.Warn("thermal cold stop failed — will retry",
				"sandbox", sb.Name, "id", sb.ID, "error", stopErr,
				"attempt", count, "max_attempts", 3)
		}
		s.unlockTransition(sb.EngineID, gate)
		s.RecordEvent(store.Event{
			Type: "thermal.snapshot_failed", UserID: sb.CreatedBy, SandboxID: sb.ID,
			Meta: map[string]any{"sandbox": sb.Name, "error": stopErr.Error(), "attempt": count, "max_attempts": 3},
		})
		return
	}

	s.resetSnapshotFailures(sb.EngineID)
	s.unlockTransition(sb.EngineID, gate)
	if poweredOffUnclean {
		s.recordUncleanStop(*sb, reason)
	}
	slog.Info("thermal transition", "sandbox", sb.Name,
		"from", "warm", "to", "cold", "idle", idle.Round(time.Second))
	s.RecordEvent(store.Event{
		Type: "sandbox.stopped", UserID: sb.CreatedBy, SandboxID: sb.ID,
		Meta: map[string]any{"name": sb.Name, "reason": "thermal"},
	})
	s.RecordEvent(store.Event{
		Type: "thermal.snapshot", UserID: sb.CreatedBy, SandboxID: sb.ID,
		Meta: map[string]any{"sandbox": sb.Name, "idle_s": int(idle.Seconds())},
	})
}

// EnsureHot is the exported version of ensureHot for use by main.go's
// auto-wake of keep_hot sandboxes after recovery.
func (s *Server) EnsureHot(ctx context.Context, engineID string) error {
	return s.ensureHot(ctx, engineID)
}

// ensureHot transparently wakes a sandbox from warm or cold state.
// Also touches the host-side activity cache so the thermal manager
// knows this sandbox was recently accessed without querying the agent.
// Returns nil if the engine doesn't support thermal management.
func (s *Server) ensureHot(ctx context.Context, engineID string) error {
	s.touchActivity(engineID)
	te, ok := thermalOf(s.engine)
	if !ok {
		return nil
	}

	fromState := te.ThermalState(engineID)
	if fromState == "hot" {
		return nil // already hot, no wake needed
	}
	if err := s.checkStoredMounts(engineID); err != nil {
		return err
	}

	start := time.Now()
	if err := te.EnsureHot(ctx, engineID); err != nil {
		return err
	}
	wakeMs := time.Since(start).Milliseconds()

	// After a successful wake, update store status if it was stale.
	// This handles: cold→hot (store said "stopped"),
	// and unknown→hot (store said "unknown" but VM was still alive).
	if sb, err := s.store.GetNodeSandboxByEngineID(ctx, s.nodeName, engineID); err == nil {
		if sb.Status != "running" {
			slog.Info("sandbox recovered",
				"sandbox", sb.Name, "from_status", sb.Status)
			s.store.UpdateSandboxStatus(detached(ctx), sb.ID, "running")
		}
		s.RecordEvent(store.Event{
			Type: "thermal.wake", UserID: sb.CreatedBy, SandboxID: sb.ID,
			Meta: map[string]any{"sandbox": sb.Name, "from_state": fromState, "wake_ms": wakeMs},
		})
	}

	return nil
}

// ServerVersion is set by the main package at startup from the build-time
// version string. Advertised to CLI clients via the X-Bhatti-Version header
// so they can detect when an update is available (push, not pull).
var ServerVersion = "dev"

// MinCLIVersion is the minimum CLI version the server requires. CLI clients
// older than this receive an X-Bhatti-Min-CLI header and should warn the user.
// Bump this when making breaking API changes that old CLIs can't handle.
var MinCLIVersion = ""

// ServeHTTP implements http.Handler: it routes by Host in domain mode, and
// sends everything for the API through apiHandler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	stripMemberHeaders(r.Header)
	s.serveHTTP(w, r)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// Domain mode: route by Host header before anything API-shaped happens.
	// Proxy zone subdomains are served unauthenticated, and what they answer is
	// an app's response, not the API's: it gets no request ID or version
	// header. The API host and localhost go through the API chain.
	// Requests on the local unix control socket are API calls by construction
	// (the CLI sends Host "unix"), so they skip Host routing entirely.
	if len(s.domains) > 0 && !viaUnixSocket(r) {
		host := stripPort(r.Host)

		// Check the API hosts BEFORE the proxy zones because api.bhatti.sh
		// also matches *.bhatti.sh when a proxy zone is bhatti.sh.
		if s.isAPIHost(host) || host == "localhost" || host == "127.0.0.1" {
			// an API request
		} else if alias, ok := s.aliasFor(host); ok {
			if s.publicProxy != nil {
				s.publicProxy.proxyToAlias(w, r, alias, r.URL.Path)
			} else {
				errResp(w, 503, "public proxy not configured")
			}
			return
		} else {
			errResp(w, 404, "unknown host")
			return
		}
	}
	s.handler.ServeHTTP(w, r)
}

// viaUnixSocket reports whether r arrived on a unix-domain listener (the local
// control socket) rather than TCP.
func viaUnixSocket(r *http.Request) bool {
	_, ok := r.Context().Value(http.LocalAddrContextKey).(*net.UnixAddr)
	return ok
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// UserFromContext extracts the authenticated user from the request context.
func UserFromContext(ctx context.Context) *store.User {
	u, _ := ctx.Value(userContextKey).(*store.User)
	return u
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("json encode failed", "error", err)
	}
}

func readJSON(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 1<<20) // 1MB limit
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

// errResp is a helper for error responses.
func errResp(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// Machine-readable error codes. A client branches on the code, never on the
// message.
const (
	// codeRateLimited: refused before any handler ran; retrying after
	// Retry-After is safe for every method.
	codeRateLimited = "rate_limited"
	// codeQuotaExceeded: the owner is at a limit; opt-in clients poll while
	// existing sandboxes finish or an operator raises the limit.
	codeQuotaExceeded       = "quota_exceeded"
	codeCapacityUnavailable = "capacity_unavailable"
)

// errRespCode is errResp with a machine-readable code.
func errRespCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}
