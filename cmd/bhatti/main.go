package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/backup"
	"github.com/sahil-shubham/bhatti/pkg/cluster"
	"github.com/sahil-shubham/bhatti/pkg/collector"
	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/engine/krucible"
	"github.com/sahil-shubham/bhatti/pkg/server"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

// version is set at build time via -ldflags
var version = "dev"

func main() {
	// Propagate build-time version to server package for X-Bhatti-Version header.
	server.ServerVersion = version

	// Register the serve command here (not in cli.go) because it imports
	// the engine packages which have Linux build tags.
	serveCmd := &cobra.Command{
		Use:     "serve",
		Short:   "Start the bhatti daemon",
		GroupID: "admin",
		Run: func(cmd *cobra.Command, args []string) {
			runDaemon()
		},
	}
	rootCmd.AddCommand(serveCmd)

	runCLI()
}

func runDaemon() {
	// Structured JSON logging for production.
	// Log level configurable via BHATTI_LOG_LEVEL env var (debug, info, warn, error).
	logLevel := slog.LevelInfo
	switch os.Getenv("BHATTI_LOG_LEVEL") {
	case "debug", "DEBUG":
		logLevel = slog.LevelDebug
	case "warn", "WARN":
		logLevel = slog.LevelWarn
	case "error", "ERROR":
		logLevel = slog.LevelError
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: logLevel,
	}))
	slog.SetDefault(logger)

	cfg, err := pkg.LoadConfig()
	if err != nil {
		slog.Error("load config", "error", err)
		os.Exit(1)
	}
	if cfg.Cluster == nil || cfg.Cluster.Role != "witness" {
		if err := cfg.Cgroups.Validate(); err != nil {
			slog.Error("invalid cgroups", "error", err)
			os.Exit(1)
		}
		if err := cfg.NormalizeDomains(); err != nil {
			slog.Error("invalid domain config", "error", err)
			os.Exit(1)
		}
		if err := cfg.Admission.Validate(); err != nil {
			slog.Error("admission.config_invalid", "error", err)
			os.Exit(1)
		}
	}
	if cfg.ConfigPath != "" {
		slog.Info("config loaded", "path", cfg.ConfigPath)
	} else {
		slog.Info("no config file found, using defaults")
	}

	// Ensure data directory
	if err := os.MkdirAll(cfg.DataDir, 0700); err != nil {
		slog.Error("create data dir", "error", err)
		os.Exit(1)
	}

	lock, err := lockDataDir(cfg.DataDir, syscall.LOCK_EX)
	if err != nil {
		slog.Error("daemon.lock_failed", "data_dir", cfg.DataDir, "error", err)
		os.Exit(1)
	}
	defer lock.Close()

	nodeName, err := cfg.ResolveNodeName()
	if err != nil {
		slog.Error("daemon.node_name_failed", "error", err)
		os.Exit(1)
	}

	if cfg.Cluster != nil {
		if err := cfg.Cluster.Normalize(nodeName); err != nil {
			slog.Error("cluster.config_invalid", "error", err)
			os.Exit(1)
		}
	}
	witness := cfg.Cluster != nil && cfg.Cluster.Role == "witness"
	if !witness {
		keyPath, err := pkg.EnsureKeypair(cfg.DataDir)
		if err != nil {
			slog.Error("ensure keypair", "error", err)
			os.Exit(1)
		}
		slog.Info("SSH key ready", "path", keyPath)
	}

	ctx := context.Background()
	st, clusterStack, err := openDaemonStore(ctx, cfg, nodeName)
	if err != nil {
		slog.Error("open store", "error", err)
		os.Exit(1)
	}
	defer st.Close()
	if clusterStack != nil {
		defer clusterStack.Close()
	}
	admin := &localClusterAdmin{cfg: cfg, st: st, name: nodeName, stack: clusterStack}
	if witness {
		serveWitness(cfg, admin)
		return
	}
	node, err := store.NewNodeDB(context.Background(), cfg.DataDir)
	if err != nil {
		slog.Error("store.node.open_failed", "error", err)
		os.Exit(1)
	}
	defer node.Close()

	// Create engine
	var eng engine.Engine
	switch cfg.Engine {
	case "krucible", "":
		// Before krucible adopts helpers: older data dirs name tier images by
		// path, which the next image update would overwrite.
		migrateImages(cfg.DataDir)
		eng, err = newKrucibleEngine(cfg)
	case "firecracker":
		slog.Error("the firecracker engine was removed in v2 (krucible). For Firecracker, use the `firecracker` branch / a v1.x release; otherwise set engine: krucible")
		os.Exit(1)
	default:
		slog.Error("unknown engine", "engine", cfg.Engine)
		os.Exit(1)
	}
	if err != nil {
		// Include which config was actually loaded: the most common cause of
		// "set BaseImage or BaseRootfs" is the daemon silently reading a
		// CLI-only config (no krucible_* keys) instead of the server config.
		slog.Error("create engine", "error", err,
			"config", cfg.ConfigPath,
			"hint", "a server config needs the krucible_* keys; select an explicit file with BHATTI_CONFIG=/path/to/config.yaml")
		os.Exit(1)
	}

	// krucible recovers its own VMs internally: New() adopts the helpers the
	// previous daemon left running (its shutdown stops none) and marks the rest
	// stopped; srv.RecoverSandboxes below brings the store in line. There are no
	// host TAP devices to reclaim (netd is userspace).

	if clusterStack == nil {
		cleanupMemberFiles(cfg)
		registerTierImages(ctx, cfg, st)
	}

	// Start server
	srvOpts := []server.ServerOption{
		server.WithNodeName(nodeName), server.WithAdmission(cfg.Admission), server.WithLocalClusterAdmin(admin),
	}
	if clusterStack != nil {
		srvOpts = append(srvOpts, server.WithClusterBarrier(clusterStack.node.Barrier))
		srvOpts = append(srvOpts, server.WithClusterHealth(clusterStack.node.Healthy))
		forwarder := server.NewForwarder(nodeName, func(ctx context.Context, name string) (net.Conn, error) {
			return cluster.DialMemberHTTP(ctx, clusterStack.mux, st, name)
		})
		defer forwarder.CloseIdleConnections()
		srvOpts = append(srvOpts, server.WithForwarder(forwarder))
	}

	// Configure backup backend if S3 is configured
	if cfg.Backup != nil && cfg.Backup.S3Endpoint != "" {
		srvOpts = append(srvOpts, server.WithBackupBackend(backup.NewS3(backup.S3Config{
			Endpoint:  cfg.Backup.S3Endpoint,
			Region:    cfg.Backup.S3Region,
			Bucket:    cfg.Backup.S3Bucket,
			AccessKey: cfg.Backup.S3AccessKey,
			SecretKey: cfg.Backup.S3SecretKey,
		})))
		slog.Info("backup configured", "endpoint", cfg.Backup.S3Endpoint, "bucket", cfg.Backup.S3Bucket)
	}
	if cfg.PublicProxyListen != "" {
		srvOpts = append(srvOpts, server.WithPublicProxyAddr(cfg.PublicProxyListen))
	}
	if lp, ok := eng.(interface{ LoharPath() string }); ok {
		srvOpts = append(srvOpts, server.WithLoharPath(lp.LoharPath()))
	}
	switch cfg.DefaultEgress {
	case "", "none", "deny", "public":
		srvOpts = append(srvOpts, server.WithDefaultEgress(cfg.DefaultEgress))
	default:
		slog.Error("invalid default_egress (want none, deny or public)", "value", cfg.DefaultEgress)
		os.Exit(1)
	}
	if err := cfg.RateLimits.Validate(); err != nil {
		slog.Error("invalid rate_limits", "error", err)
		os.Exit(1)
	}
	srvOpts = append(srvOpts, server.WithRateLimits(cfg.RateLimits))
	srvOpts = append(srvOpts, server.WithMountRoots(cfg.MountRoots, cfg.ConfigPaths))
	if len(cfg.Domains) > 0 {
		domains := make([]server.Domain, len(cfg.Domains))
		for i, d := range cfg.Domains {
			domains[i] = server.Domain{APIHost: d.APIHost, ProxyZone: d.ProxyZone}
		}
		srvOpts = append(srvOpts, server.WithDomains(domains...))
	}
	srv := server.New(eng, st, cfg.DataDir, srvOpts...)

	var snapshotCopies *server.SnapshotCopies
	if clusterStack != nil {
		snapshotCopies = clusterStack.snapshotCopies(srv)
		snapshotCopies.Start()
	}

	srv.StartEventRecorder()
	reconcile := func(ctx context.Context) error {
		// The engine already adopted its VMs, so interrupted boots can be
		// destroyed before their reservations and attachments are released.
		if err := srv.RecoverSandboxReservations(ctx); err != nil {
			return fmt.Errorf("recover sandbox reservations: %w", err)
		}
		if clusterStack != nil {
			cleanupMemberFiles(cfg)
			registerTierImages(ctx, cfg, st)
		}
		if err := reconcileNodeStorage(ctx, cfg.DataDir, nodeName, st); err != nil {
			return err
		}
		srv.RecoverSandboxes(ctx)
		// Queued engine exits must not race the startup store sync.
		srv.StartLifecycleEvents()
		srv.StartRetention(node)
		if clusterStack == nil {
			srv.StartCredentialBroker()
		}
		if err := srv.StartThermalManager(server.ThermalConfig{}); err != nil {
			return fmt.Errorf("start thermal manager: %w", err)
		}
		if cfg.Backup != nil && len(cfg.Backup.Schedule) > 0 {
			srv.StartBackupScheduler(cfg.Backup.Schedule)
		}
		return nil
	}
	if clusterStack == nil {
		if err := reconcile(ctx); err != nil {
			slog.Error("daemon.recovery_failed", "error", err)
			os.Exit(1)
		}
	} else {
		// Adopted guests can use the broker even while the replica catches up.
		srv.StartCredentialBroker()
	}

	var fence *publicFence
	var stopFence func()
	if clusterStack != nil && (len(cfg.Domains) > 0 || cfg.Listen != "" || cfg.PublicProxyListen != "") {
		fence, stopFence = startPublicFence(clusterStack.node)
	}
	var servers []*http.Server
	if len(cfg.Domains) > 0 {
		servers = startDomainMode(cfg, eng, st, srv, fence)
	} else {
		servers = startPlainMode(cfg, eng, st, srv, fence)
	}
	if clusterStack != nil {
		servers = append(servers, clusterStack.serveMemberHTTP(snapshotCopies.MemberHandler(srv.MemberHandler())))
	}

	// Start metrics snapshots now that public proxy is wired up.
	srv.StartMetricsSnapshots(node)

	// What each sandbox, owner and the host use, read every 10 s and kept in
	// memory for the API to serve. An engine that can't list what to measure
	// gets the host alone.
	statsSource, _ := eng.(engine.StatsSource)
	sampler := collector.New(collector.Config{Source: statsSource, DataDir: cfg.DataDir})
	sampler.Start()

	finishRecovery := func(ctx context.Context) {
		recoveredCount := 0
		if allSandboxes, err := st.ListNodeSandboxes(ctx, nodeName); err == nil {
			for _, sb := range allSandboxes {
				if sb.Status == "running" || sb.Status == "stopped" {
					recoveredCount++
				}
			}
		}
		srv.RecordEvent(store.Event{
			Type: "daemon.started",
			Meta: map[string]any{
				"version": version, "recovered_vms": recoveredCount, "listen": cfg.Listen,
			},
		})
		srv.StartKeepHotRecovery()
	}
	if clusterStack == nil {
		finishRecovery(ctx)
	} else {
		srv.StartClusterRecovery(func(ctx context.Context) error {
			if err := reconcile(ctx); err != nil {
				return err
			}
			finishRecovery(ctx)
			return nil
		})
	}

	// Wait for SIGTERM/SIGINT
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	sig := <-sigCh
	slog.Info("shutting down", "signal", sig)
	if stopFence != nil {
		stopFence()
	}

	// Drain HTTP connections (30s timeout for safety). Event streams first: a
	// follow stream is an active request until it is ended, so each one would
	// hold the drain for the whole timeout.
	srv.EndEventStreams()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutCancel()
	for _, s := range servers {
		s.Shutdown(shutCtx)
	}

	// The sampler reads the engine's sandboxes, so it stops before the engine
	// lets go of them.
	sampler.Stop()

	// Sandboxes outlive the daemon: Shutdown stops none of them, and the next
	// daemon adopts them as they are.
	srv.Shutdown(sig.String())

	slog.Info("shutdown complete")
}

const daemonLockFile = "daemon.lock"

var errDataDirLocked = errors.New("another bhatti daemon or offline admin command is using the data directory")

func lockDataDir(dataDir string, how int) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dataDir, daemonLockFile), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	// Keep the file after closing: relocking a new inode would not exclude
	// another process that already has this one open.
	if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errDataDirLocked
		}
		return nil, &os.PathError{Op: "flock", Path: f.Name(), Err: err}
	}
	return f, nil
}

func daemonRunning(dataDir string) bool {
	f, err := os.Open(filepath.Join(dataDir, daemonLockFile))
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

// setControlSocketPermissions keeps the socket owner-only unless a group was
// explicitly configured. Socket access never replaces bearer-token auth.
func setControlSocketPermissions(sock string, gid int, chown func(string, int, int) error) error {
	mode := os.FileMode(0600)
	if gid > 0 {
		if err := chown(sock, 0, gid); err != nil {
			return fmt.Errorf("chown socket root:%d: %w", gid, err)
		}
		mode = 0660
	}
	if err := os.Chmod(sock, mode); err != nil {
		return fmt.Errorf("chmod socket %04o: %w", mode, err)
	}
	return nil
}

func listenControlSocket(sock string) (net.Listener, error) {
	dir := filepath.Dir(sock)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	// Serialize the check, stale unlink and bind even when two daemons
	// start on the same stale pathname at once, without leaving a lock file.
	parent, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	for {
		err = syscall.Flock(int(parent.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("lock control socket directory: %w", err)
	}

	info, err := os.Lstat(sock)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	case info.Mode()&os.ModeSocket == 0:
		return nil, fmt.Errorf("control socket path %s is not a socket", sock)
	default:
		conn, err := net.DialTimeout("unix", sock, time.Second)
		switch {
		case err == nil:
			_ = conn.Close()
			return nil, fmt.Errorf("another bhatti daemon is serving %s", sock)
		case errors.Is(err, syscall.ECONNREFUSED):
			if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		case !errors.Is(err, os.ErrNotExist):
			return nil, fmt.Errorf("could not check existing control socket %s: %w", sock, err)
		}
	}
	return net.Listen("unix", sock)
}

// serveControlSocket serves the full control mux on a unix socket — the local
// CLI channel, never reachable from a sandbox (unlike a loopback TCP port, which
// TSI proxies through). Returned so the caller can add it to the shutdown set.
func serveControlSocket(cfg *pkg.Config, srv http.Handler) *http.Server {
	sock := cfg.APISocketPath()
	ln, err := listenControlSocket(sock)
	if err != nil {
		slog.Error("control socket listen", "path", sock, "error", err)
		os.Exit(1)
	}
	if err := setControlSocketPermissions(sock, cfg.APISocketGID, os.Chown); err != nil {
		_ = ln.Close()
		slog.Error("control socket permissions", "path", sock, "gid", cfg.APISocketGID, "error", err)
		os.Exit(1)
	}
	s := &http.Server{Handler: srv, ConnContext: server.ControlConnContext}
	go func() {
		slog.Info("control API listening", "socket", sock)
		if err := s.Serve(ln); err != http.ErrServerClosed {
			slog.Error("control socket server failed", "error", err)
		}
	}()
	return s
}

// startPlainMode serves the control API on the unix socket (always) and,
// optionally, on cfg.Listen (TCP) for dev/remote; empty Listen = socket only.
func startPlainMode(cfg *pkg.Config, eng engine.Engine, st *store.Store, srv *server.Server, fence *publicFence) []*http.Server {
	servers := []*http.Server{serveControlSocket(cfg, srv)}

	if cfg.Listen != "" {
		httpServer := &http.Server{
			Addr:    cfg.Listen,
			Handler: srv,
		}
		servers = append(servers, httpServer)
		port := cfg.Listen
		go func() {
			slog.Info("bhatti listening", "addr", cfg.Listen)
			if lanIP := getLanIP(); lanIP != "" {
				slog.Info("endpoints",
					"local", "http://localhost"+port,
					"network", "http://"+lanIP+port,
				)
			}
			if err := servePublic(fence, httpServer, false); err != http.ErrServerClosed {
				slog.Error("server failed", "error", err)
				os.Exit(1)
			}
		}()
	}

	// Optional path-based public proxy (dev/testing)
	if cfg.PublicProxyListen != "" {
		pubHandler := server.NewPublicProxyHandler(eng, st, srv.ResumeSem(), func(engineID string) {
			srv.TouchActivity(engineID)
		}, func(ctx context.Context, engineID string) error {
			return srv.EnsureHot(ctx, engineID)
		})
		pubHandler.SetRecordEvent(func(e store.Event) { srv.RecordEvent(e) })
		srv.SetPublicProxy(pubHandler)
		pubServer := &http.Server{
			Addr:         cfg.PublicProxyListen,
			Handler:      http.HandlerFunc(pubHandler.ServeHTTPPathBased),
			ReadTimeout:  30 * time.Second,
			WriteTimeout: 60 * time.Second,
			IdleTimeout:  120 * time.Second,
		}
		servers = append(servers, pubServer)
		go func() {
			slog.Info("public proxy listening", "addr", cfg.PublicProxyListen)
			if err := servePublic(fence, pubServer, false); err != http.ErrServerClosed {
				slog.Error("public proxy failed", "error", err)
			}
		}()
	}

	return servers
}

// redirectHTTPS redirects HTTP to HTTPS.
func redirectHTTPS(w http.ResponseWriter, r *http.Request) {
	target := "https://" + r.Host + r.URL.RequestURI()
	http.Redirect(w, r, target, http.StatusMovedPermanently)
}

// startDomainMode starts :443 + :80 (redirect) + the local control socket.
func startDomainMode(cfg *pkg.Config, eng engine.Engine, st *store.Store, srv *server.Server, fence *publicFence) []*http.Server {
	var servers []*http.Server

	// Create public proxy handler and attach to server for host-based routing
	pubHandler := server.NewPublicProxyHandler(eng, st, srv.ResumeSem(), func(engineID string) {
		srv.TouchActivity(engineID)
	}, func(ctx context.Context, engineID string) error {
		return srv.EnsureHot(ctx, engineID)
	})
	pubHandler.SetRecordEvent(func(e store.Event) { srv.RecordEvent(e) })
	srv.SetPublicProxy(pubHandler)

	// Certificates by server name, re-read when renewed.
	tlsDomains, err := newDomainTLS(cfg.Domains, cfg.DataDir, srv.HostPolicy)
	if err != nil {
		slog.Error("domain mode TLS", "error", err)
		os.Exit(1)
	}

	// :443 — serves the API hosts (api.bhatti.sh) and their proxy zones (*.bhatti.sh)
	//
	// Disable HTTP/2 on the origin. Cloudflare's "HTTP/2 to Origin" (enabled
	// by default) negotiates h2 via ALPN when the origin advertises it.
	// gorilla/websocket (and Go's net/http) cannot perform the HTTP/1.1
	// 101 Switching Protocols upgrade over an HTTP/2 connection (RFC 8441
	// extended CONNECT is not yet supported), so WebSocket endpoints
	// (/_shell/*/ws, sandbox exec, proxy) silently fail with 400.
	//
	// Setting TLSNextProto to an empty map is the standard Go idiom to
	// disable HTTP/2.  Cloudflare still serves HTTP/2 to end-user clients;
	// only the Cloudflare↔origin hop drops to HTTP/1.1.
	//
	// See: gorilla/websocket#663, caddyserver/caddy#7292, golang/go#49918
	httpsServer := &http.Server{
		Addr:              ":443",
		Handler:           srv,
		TLSConfig:         tlsDomains.config(),
		TLSNextProto:      make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	servers = append(servers, httpsServer)
	go func() {
		for _, d := range cfg.Domains {
			slog.Info("bhatti listening (domain mode)", "api", "https://"+d.APIHost, "proxy", "https://*."+d.ProxyZone)
		}
		if err := servePublic(fence, httpsServer, true); err != http.ErrServerClosed {
			slog.Error("HTTPS server failed", "error", err)
			os.Exit(1)
		}
	}()

	// :80 — ACME challenges + HTTPS redirect
	httpServer := &http.Server{
		Addr:    ":80",
		Handler: tlsDomains.httpHandler(),
	}
	servers = append(servers, httpServer)
	go func() {
		if err := servePublic(fence, httpServer, false); err != http.ErrServerClosed {
			slog.Error("HTTP redirect server failed", "error", err)
		}
	}()

	// Internal API on a unix socket (was 127.0.0.1:8080, which TSI let sandboxes
	// reach — the vulnerability that triggered the v2 networking rewrite).
	servers = append(servers, serveControlSocket(cfg, srv))

	return servers
}

func cleanupMemberFiles(cfg *pkg.Config) {
	snapshotDir := filepath.Join(cfg.DataDir, "snapshots")
	if entries, err := os.ReadDir(snapshotDir); err == nil {
		for _, userDir := range entries {
			if !userDir.IsDir() {
				continue
			}
			userPath := filepath.Join(snapshotDir, userDir.Name())
			subEntries, _ := os.ReadDir(userPath)
			for _, entry := range subEntries {
				if entry.IsDir() && strings.HasSuffix(entry.Name(), ".tmp") {
					tmpPath := filepath.Join(userPath, entry.Name())
					slog.Info("removing stale snapshot temp dir", "path", tmpPath)
					os.RemoveAll(tmpPath)
				}
			}
		}
	}
	// Adopted helpers now pin the bases they still need.
	gcImages(cfg)
}

func reconcileNodeStorage(ctx context.Context, dataDir, nodeName string, st *store.Store) error {
	if n, err := st.DetachOrphanedPersistentVolumes(ctx, nodeName); err != nil {
		slog.Warn("volume.orphan_detach_failed", "error", err)
	} else if n > 0 {
		slog.Info("volume.orphans_detached", "count", n)
	}
	reconcileOrphanedVolumeFiles(ctx, dataDir, nodeName, st)
	if n, err := st.CleanupOrphanedPublishRules(ctx, nodeName); err != nil {
		slog.Warn("publish.orphan_cleanup_failed", "error", err)
	} else if n > 0 {
		slog.Info("publish.orphans_cleaned", "count", n)
	}
	return clearCompletedClusterRecovery(dataDir)
}

// reconcileOrphanedVolumeFiles walks the volumes directory and removes
// .ext4 files that have no matching store record. This handles the crash
// window between store.DeletePersistentVolume and os.Remove.
func reconcileOrphanedVolumeFiles(ctx context.Context, dataDir, nodeName string, st *store.Store) {
	// A recovered replica can be missing the creation of a local volume.
	// Treat an unreadable marker conservatively as well.
	_, markerErr := os.Lstat(clusterRecoveryPath(dataDir))
	keepOrphans := !errors.Is(markerErr, os.ErrNotExist)
	volRoot := filepath.Join(dataDir, "volumes")
	userDirs, err := os.ReadDir(volRoot)
	if err != nil {
		return // volumes dir may not exist yet
	}
	for _, userDir := range userDirs {
		if !userDir.IsDir() {
			continue
		}
		userID := userDir.Name()
		userPath := filepath.Join(volRoot, userID)
		files, err := os.ReadDir(userPath)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".ext4") {
				continue
			}
			volName := strings.TrimSuffix(f.Name(), ".ext4")
			path := filepath.Join(userPath, f.Name())
			exists, err := st.IsRecordedVolumeFile(ctx, nodeName, userID, volName, path)
			if err != nil {
				slog.Warn("skipping volume file cleanup: database lookup failed", "user_id", userID, "volume", volName, "error", err)
				continue
			}
			if !exists {
				if keepOrphans {
					slog.Warn("cluster.recover.orphan_kept", "path", path)
					continue
				}
				slog.Info("volume.orphan_file_removed", "path", path)
				if err := os.Remove(path); err != nil {
					slog.Warn("volume.orphan_file_remove_failed", "path", path, "error", err)
				}
			}
		}
	}
}

// registerTierImages discovers rootfs tier images on disk and registers them
// as admin images (user_id=”) so users can reference them with --image.
// Tiers are discovered by globbing for rootfs-*-{arch}.ext4 in the images
// directory — no hardcoded list. Adding a new tier only requires the file
// to exist on disk (placed there by install.sh).
func registerTierImages(ctx context.Context, cfg *pkg.Config, st *store.Store) {
	// Guest arch == host arch (HVF and KVM both run native-arch guests), so the
	// binary's own GOARCH is the truth. (Previously sniffed /proc/cpuinfo,
	// which doesn't exist on macOS — it only worked there by fallback accident.)
	arch := runtime.GOARCH

	pattern := filepath.Join(cfg.DataDir, "images", fmt.Sprintf("rootfs-*-%s.ext4", arch))
	matches, err := filepath.Glob(pattern)
	if err != nil {
		slog.Warn("failed to glob tier images", "pattern", pattern, "error", err)
		return
	}

	suffix := fmt.Sprintf("-%s.ext4", arch)
	for _, path := range matches {
		// Extract tier name: rootfs-browser-arm64.ext4 → browser
		base := filepath.Base(path)
		tier := strings.TrimPrefix(base, "rootfs-")
		tier = strings.TrimSuffix(tier, suffix)
		if tier == "" || tier == base {
			continue
		}

		info, err := os.Stat(path)
		if err != nil || info.Size() == 0 {
			continue
		}
		// Check if already registered
		if _, err := st.GetImage(ctx, "", tier); err == nil {
			continue // already exists
		}
		st.CreateImage(ctx, store.ImageRecord{
			ID:        fmt.Sprintf("tier_%s_%s", tier, arch),
			UserID:    "", // admin image, visible to all
			Name:      tier,
			Source:    "built-in",
			FilePath:  path,
			SizeMB:    int(info.Size() / 1024 / 1024),
			CreatedAt: info.ModTime(),
		})
		slog.Info("registered tier image", "name", tier, "path", path)
	}
}

// migrateImages brings the data dir to the immutable-base layout
// (pkg/engine/krucible/bases.go). Problems are logged, not fatal: what was
// left alone still works; the installer refuses to switch a tier while
// anything is left.
func migrateImages(dataDir string) {
	m, err := krucible.MigrateImages(dataDir)
	for _, s := range m.Moved {
		slog.Info("images.migrate.tier", "moved", s)
	}
	if len(m.Rewritten) > 0 {
		slog.Info("images.migrate.disks", "repointed", len(m.Rewritten))
	}
	for _, s := range m.Broken {
		slog.Warn("images.migrate.broken", "disk", s)
	}
	for _, s := range m.Problems {
		slog.Error("images.migrate.problem", "detail", s)
	}
	if err != nil {
		slog.Error("images.migrate", "error", err)
	}
}

// gcImages removes base images nothing uses any more.
func gcImages(cfg *pkg.Config) {
	removed, err := krucible.GCImages(cfg.DataDir, []string{cfg.KrucibleBaseImage}, false)
	for _, p := range removed {
		slog.Info("images.gc.removed", "base", p)
	}
	if err != nil {
		slog.Error("images.gc", "error", err)
	}
}

// getLanIP returns the first non-loopback IPv4 address, or "" if none found.
func getLanIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() {
				continue
			}
			if ip4 := ip.To4(); ip4 != nil {
				return fmt.Sprintf("%s", ip4)
			}
		}
	}
	return ""
}
