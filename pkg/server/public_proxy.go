package server

import (
	"container/list"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sahil-shubham/bhatti/pkg/engine"
	"github.com/sahil-shubham/bhatti/pkg/store"
	"golang.org/x/sync/singleflight"
)

var errServerBusy = fmt.Errorf("server busy")

// PublicProxyHandler serves unauthenticated public traffic to published
// sandbox ports. It resolves aliases to sandbox routes, wakes cold
// sandboxes, and proxies HTTP/WebSocket traffic through engine tunnels.
type PublicProxyHandler struct {
	engine      engine.Engine
	store       *store.Store
	server      *Server
	limiter     *publicRateLimiter
	resumeSem   chan struct{}
	resumeGroup singleflight.Group                               // coalesces concurrent resumes per sandbox
	routeCache  *routeCache                                      // in-memory alias → route mapping
	onActivity  func(engineID string)                            // called on every request to signal thermal manager
	onEnsureHot func(ctx context.Context, engineID string) error // canonical wake logic (delegates to Server.ensureHot)

	// Observability
	onRecordEvent   func(store.Event) // optional callback to record events
	requestsTotal   atomic.Int64
	requestsError   atomic.Int64
	coldWakes       atomic.Int64
	rateLimited     atomic.Int64
	busy            atomic.Int64
	webSocketActive atomic.Int64
}

// NewPublicProxyHandler creates a new public proxy handler.
// onActivity is called on every proxied request to keep the thermal manager informed.
// onEnsureHot is the canonical wake function (typically Server.EnsureHot) — it handles
// touchActivity, store status updates, and VM state persistence. PublicProxyHandler
// wraps it with singleflight coalescing and bounded concurrency.
func NewPublicProxyHandler(eng engine.Engine, st *store.Store, resumeSem chan struct{}, onActivity func(engineID string), onEnsureHot func(ctx context.Context, engineID string) error) *PublicProxyHandler {
	h := &PublicProxyHandler{
		engine:      eng,
		store:       st,
		limiter:     newPublicRateLimiter(),
		resumeSem:   resumeSem,
		routeCache:  newRouteCache(),
		onActivity:  onActivity,
		onEnsureHot: onEnsureHot,
	}
	st.OnPublicRoutesChanged(h.routeCache.invalidateChanged)
	return h
}

// SetRecordEvent sets the event recording callback.
func (h *PublicProxyHandler) SetRecordEvent(fn func(store.Event)) {
	h.onRecordEvent = fn
}

// --- Route Cache ---

// resolvedRoute is the cached result of an alias lookup.
type resolvedRoute struct {
	engineID  string
	sandboxID string
	node      string
	port      int
	hasInit   bool // an --init app restarts at boot, so it's worth waiting for after a cold wake
}

// routeCache maps alias → resolvedRoute. Bounded to 10K entries with
// true LRU eviction backed by a container/list doubly-linked list.
// Front = most-recently-used, back = least-recently-used. Eviction is
// O(1) (pop the back).
//
// Pre-fix used a plain map and scanned every entry on each Set to find
// the oldest — O(N) per eviction with N=10,000 while holding the write
// lock, which is exactly the wrong shape for a hot path. Tranche 0a #4
// of PLAN-bhatti-v2.md.
type routeCache struct {
	mu      sync.Mutex
	entries map[string]*list.Element // alias → element in order
	order   *list.List               // front = MRU, back = LRU; values are *routeCacheNode
	epoch   atomic.Uint64
}

type routeCacheNode struct {
	alias string
	route resolvedRoute
}

const routeCacheMaxSize = 10_000

func newRouteCache() *routeCache {
	return &routeCache{
		entries: make(map[string]*list.Element),
		order:   list.New(),
	}
}

func (rc *routeCache) Get(alias string) (resolvedRoute, bool) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	e, ok := rc.entries[alias]
	if !ok {
		return resolvedRoute{}, false
	}
	rc.order.MoveToFront(e)
	return e.Value.(*routeCacheNode).route, true
}

func (rc *routeCache) Set(alias string, route resolvedRoute, epoch uint64) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	// A lookup can overlap an apply. Don't reinsert its old route after
	// the apply's invalidation, even when that alias was not cached yet.
	if rc.epoch.Load() != epoch {
		return
	}
	if rc.entries == nil {
		rc.entries = make(map[string]*list.Element)
	}
	if e, ok := rc.entries[alias]; ok {
		e.Value.(*routeCacheNode).route = route
		rc.order.MoveToFront(e)
		return
	}
	if rc.order.Len() >= routeCacheMaxSize {
		if oldest := rc.order.Back(); oldest != nil {
			node := oldest.Value.(*routeCacheNode)
			delete(rc.entries, node.alias)
			rc.order.Remove(oldest)
		}
	}
	node := &routeCacheNode{alias: alias, route: route}
	rc.entries[alias] = rc.order.PushFront(node)
}

func (rc *routeCache) Invalidate(alias string) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.epoch.Add(1)
	if e, ok := rc.entries[alias]; ok {
		delete(rc.entries, alias)
		rc.order.Remove(e)
	}
}

// InvalidateSandbox removes all cached routes for a sandbox. This is
// O(N) in the cache size: the changed row can have several aliases.
func (rc *routeCache) InvalidateSandbox(sandboxID string) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.epoch.Add(1)
	for k, e := range rc.entries {
		node := e.Value.(*routeCacheNode)
		if node.route.sandboxID == sandboxID {
			delete(rc.entries, k)
			rc.order.Remove(e)
		}
	}
}

func (rc *routeCache) invalidateChanged(change store.PublicRouteChange) {
	switch {
	case change.Alias != "":
		rc.Invalidate(change.Alias)
	case change.SandboxID != "":
		rc.InvalidateSandbox(change.SandboxID)
	default:
		rc.mu.Lock()
		defer rc.mu.Unlock()
		rc.epoch.Add(1)
		rc.entries = nil
		rc.order.Init()
	}
}

// --- Rate Limiter ---

// publicRateLimiter uses a three-tier token bucket scheme:
//   - Per-IP (primary): prevents one source from overwhelming the proxy.
//     Generous burst to accommodate Vite/webpack dev servers that serve
//     each source file as a separate ESM module request (100-300+ per page load).
//   - Per-alias (secondary): aggregate safety net against distributed attacks
//     where many IPs target a single published alias.
//   - Global: protects the proxy process from total overload.
//
// Both per-IP and per-alias maps are bounded with true LRU eviction
// backed by a container/list doubly-linked list (O(1) eviction).
//
// Pre-fix scanned the entire bounded map on every cache miss past
// capacity to find the oldest entry. With max-size 10,000 and the
// limiter mutex held throughout, every excess Allow() spent O(N) on a
// hot HTTP path. Tranche 0a #4 of PLAN-bhatti-v2.md.
type publicRateLimiter struct {
	mu            sync.Mutex
	perIP         map[string]*list.Element // ip → element in perIPOrder
	perIPOrder    *list.List               // front = MRU, back = LRU
	perAlias      map[string]*list.Element
	perAliasOrder *list.List
	global        *tokenBucket
}

type publicBucketNode struct {
	key    string
	bucket *tokenBucket
}

const publicRateLimiterMaxSize = 10_000

func newPublicRateLimiter() *publicRateLimiter {
	return &publicRateLimiter{
		perIP:         make(map[string]*list.Element),
		perIPOrder:    list.New(),
		perAlias:      make(map[string]*list.Element),
		perAliasOrder: list.New(),
		global:        newTokenBucket(10000, 10000),
	}
}

// Allow checks rate limits: global → per-IP → per-alias.
// Only called for aliases known to exist.
func (l *publicRateLimiter) Allow(alias, ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.global.allow() {
		return false
	}

	// Primary: per source IP
	ipb := l.getOrCreate(l.perIP, l.perIPOrder, ip, 500, 1500)
	if !ipb.allow() {
		return false
	}

	// Secondary: per-alias aggregate
	ab := l.getOrCreate(l.perAlias, l.perAliasOrder, alias, 2000, 5000)
	if !ab.allow() {
		return false
	}

	return true
}

// getOrCreate returns the token bucket for key, creating one if needed.
// Evicts the back (least-recently-used) of `order` if at capacity.
// MRU bookkeeping: on every call, move the entry to the front.
func (l *publicRateLimiter) getOrCreate(
	m map[string]*list.Element, order *list.List,
	key string, burst, perMin float64,
) *tokenBucket {
	if e, ok := m[key]; ok {
		order.MoveToFront(e)
		return e.Value.(*publicBucketNode).bucket
	}
	if order.Len() >= publicRateLimiterMaxSize {
		if oldest := order.Back(); oldest != nil {
			node := oldest.Value.(*publicBucketNode)
			delete(m, node.key)
			order.Remove(oldest)
		}
	}
	node := &publicBucketNode{
		key:    key,
		bucket: newTokenBucket(burst, perMin),
	}
	m[key] = order.PushFront(node)
	return node.bucket
}

// extractIP strips the port from a RemoteAddr "host:port" string.
func extractIP(remoteAddr string) string {
	ip, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr // bare IP, no port
	}
	return ip
}

// --- Path-Based Routing ---

// ServeHTTPPathBased handles requests with path-based alias routing:
// /<alias>/rest/of/path
func (h *PublicProxyHandler) ServeHTTPPathBased(w http.ResponseWriter, r *http.Request) {
	stripMemberHeaders(r.Header)
	h.serveHTTPPathBased(w, r)
}

func (h *PublicProxyHandler) serveHTTPPathBased(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		errResp(w, 404, "not found")
		return
	}
	alias := path
	rest := "/"
	if idx := strings.IndexByte(path, '/'); idx >= 0 {
		alias = path[:idx]
		rest = path[idx:]
	}
	if h.server != nil && h.server.forwarder != nil {
		r = r.WithContext(context.WithValue(r.Context(), pathProxyKey, true))
	}
	h.proxyToAlias(w, r, alias, rest)
}

// --- Core Proxy Logic ---

func (h *PublicProxyHandler) lookupAlias(ctx context.Context, alias string, barrier func(context.Context) error) (resolvedRoute, bool, error) {
	epoch := h.routeCache.epoch.Load()
	if route, ok := h.routeCache.Get(alias); ok {
		return route, true, nil
	}
	route, err := lookupWithBarrier(ctx, barrier, func(ctx context.Context) (resolvedRoute, error) {
		rule, err := h.store.GetPublishRuleByAlias(ctx, alias)
		if err != nil {
			return resolvedRoute{}, err
		}
		sb, err := h.store.GetSandboxByID(ctx, rule.SandboxID)
		if err != nil {
			return resolvedRoute{}, err
		}
		if sb.Status == "destroyed" || sb.Status == "destroying" {
			return resolvedRoute{}, store.ErrNotFound
		}
		return resolvedRoute{engineID: sb.EngineID, sandboxID: sb.ID, node: sb.Node, port: rule.Port, hasInit: sb.HasInit}, nil
	})
	if err == nil {
		h.routeCache.Set(alias, route, epoch)
	}
	return route, false, err
}

func (h *PublicProxyHandler) routeAlias(w http.ResponseWriter, r *http.Request, alias string) (resolvedRoute, bool, bool) {
	var barrier func(context.Context) error
	var forwarder Forwarder
	if h.server != nil {
		barrier, forwarder = h.server.clusterBarrier, h.server.forwarder
	}
	forwarded := r.Header.Get(headerForwardedBy) != ""
	for attempt := 0; ; attempt++ {
		route, cached, err := h.lookupAlias(r.Context(), alias, barrier)
		if err != nil {
			if forwarded {
				writeMisdirected(w, r)
			} else {
				errResp(w, http.StatusNotFound, "not found")
			}
			return resolvedRoute{}, false, false
		}
		node := route.node
		if forwarder == nil || node == "" || node == forwarder.Self() {
			return route, cached, true
		}
		if forwarded {
			writeMisdirected(w, r)
			return resolvedRoute{}, false, false
		}
		_, down, err := h.store.MemberEndpoint(r.Context(), node)
		if err != nil || down {
			writeNodeUnavailable(w, node)
			return resolvedRoute{}, false, false
		}
		rw := newMemberResponseWriter(w, attempt == 0)
		// Alias traffic is routed by Host at the owner as well; only API forwards skip that.
		if err := forwarder.ForwardTo(rw, r.WithContext(context.WithValue(r.Context(), publicProxyForwardKey, true)), node); err != nil {
			slog.Debug("cluster.forward_dial_failed", "node", node, "error", err)
			writeNodeUnavailable(w, node)
			return resolvedRoute{}, false, false
		}
		if !rw.misdirected {
			return resolvedRoute{}, false, false
		}
		if !catchUp(r.Context(), barrier) {
			writeMisdirected(w, r)
			return resolvedRoute{}, false, false
		}
		h.routeCache.Invalidate(alias)
		barrier = nil
	}
}

func (h *PublicProxyHandler) proxyToAlias(w http.ResponseWriter, r *http.Request, alias, path string) {
	start := time.Now()
	h.requestsTotal.Add(1)

	// Hard per-request deadline: 5 minutes.
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	r = r.WithContext(ctx)

	route, cached, local := h.routeAlias(w, r, alias)
	if !local {
		return
	}

	// Rate limit AFTER alias validation.
	clientIP := extractIP(r.RemoteAddr)
	if !h.limiter.Allow(alias, clientIP) {
		h.rateLimited.Add(1)
		w.Header().Set("Retry-After", "1")
		errRespCode(w, http.StatusTooManyRequests, codeRateLimited, "rate limit exceeded")
		return
	}

	// Limit request body for non-GET/HEAD (public internet).
	if r.Method != "GET" && r.Method != "HEAD" {
		r.Body = http.MaxBytesReader(w, r.Body, 50<<20) // 50MB
	}

	// Wake sandbox with bounded concurrency + singleflight coalescing.
	wasCold := false
	if te, ok := thermalOf(h.engine); ok {
		// A sandbox coming back from cold boots fresh: an --init app restarts
		// and may not be listening yet. Without --init nothing will listen, so
		// there's nothing to wait for.
		wasCold = route.hasInit && te.ThermalState(route.engineID) == "cold"
		if err := h.ensureHotBounded(ctx, te, route.engineID); err != nil {
			if err == errServerBusy {
				h.busy.Add(1)
				w.Header().Set("Retry-After", "2")
				errResp(w, 503, "server busy, retry shortly")
			} else {
				h.requestsError.Add(1)
				h.routeCache.Invalidate(alias)
				errResp(w, 502, "sandbox unavailable")
			}
			return
		}
	}

	// Signal activity on every request (HTTP and WebSocket) so the
	// thermal manager knows this sandbox has public traffic.
	if h.onActivity != nil {
		h.onActivity(route.engineID)
	}

	// WebSocket
	if websocket.IsWebSocketUpgrade(r) {
		h.webSocketActive.Add(1)
		var activityFn func()
		if h.onActivity != nil {
			eid := route.engineID
			activityFn = func() { h.onActivity(eid) }
		}
		proxyWebSocket(w, r, h.engine, route.engineID, route.port, path, activityFn)
		h.webSocketActive.Add(-1)
		h.logRequest(alias, r.Method, path, 101, time.Since(start), wasCold, cached)
		return
	}

	// HTTP — wrap response to capture status
	sw := &statusWriter{ResponseWriter: w, status: 200}
	proxy := &httputil.ReverseProxy{
		Transport: &tunnelTransport{
			engine:   h.engine,
			engineID: route.engineID,
			port:     route.port,
			waitUp:   coldStartGrace(wasCold),
		},
		Director: func(req *http.Request) {
			req.URL.Scheme = "http"
			req.URL.Host = fmt.Sprintf("localhost:%d", route.port)
			req.URL.Path = path
			req.URL.RawQuery = r.URL.RawQuery
			req.Host = fmt.Sprintf("localhost:%d", route.port)
			if clientIP, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
				req.Header.Set("X-Forwarded-For", clientIP)
			}
			req.Header.Set("X-Forwarded-Proto", schemeOf(r))
			req.Header.Set("X-Forwarded-Host", r.Host)
			stripMemberHeaders(req.Header)
		},
		ModifyResponse: stripMemberResponse,
		FlushInterval:  -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			h.requestsError.Add(1)
			slog.Warn("public proxy error", "alias", alias, "error", err)
			if h.onRecordEvent != nil {
				h.onRecordEvent(store.Event{
					Type: "proxy.error",
					Meta: map[string]any{"alias": alias, "status": 502, "error": err.Error(), "duration_ms": time.Since(start).Milliseconds()},
				})
			}
			errResp(w, 502, "bad gateway")
		},
	}
	proxy.ServeHTTP(sw, r)

	if sw.status >= 400 {
		h.requestsError.Add(1)
	}
	h.logRequest(alias, r.Method, path, sw.status, time.Since(start), wasCold, cached)
}

// ensureHotBounded wraps the canonical ensureHot callback with singleflight
// coalescing and semaphore-based concurrency limiting. Wake bookkeeping
// remains in Server.ensureHot.
func (h *PublicProxyHandler) ensureHotBounded(ctx context.Context, te ThermalEngine, engineID string) error {
	thermal := te.ThermalState(engineID)
	if thermal == "hot" {
		return nil
	}

	h.coldWakes.Add(1)
	_, err, _ := h.resumeGroup.Do(engineID, func() (interface{}, error) {
		select {
		case h.resumeSem <- struct{}{}:
			defer func() { <-h.resumeSem }()
		default:
			return nil, errServerBusy
		}
		return nil, h.onEnsureHot(ctx, engineID)
	})
	return err
}

func (h *PublicProxyHandler) logRequest(alias, method, path string, status int, elapsed time.Duration, coldWake, cached bool) {
	slog.Info("public_proxy",
		"alias", alias,
		"method", method,
		"path", path,
		"status", status,
		"duration_ms", elapsed.Milliseconds(),
		"cold_wake", coldWake,
		"cached_route", cached,
	)
}

// Metrics returns a snapshot of public proxy metrics.
func (h *PublicProxyHandler) Metrics() map[string]interface{} {
	return map[string]interface{}{
		"requests_total":   h.requestsTotal.Load(),
		"requests_error":   h.requestsError.Load(),
		"cold_wakes":       h.coldWakes.Load(),
		"rate_limited":     h.rateLimited.Load(),
		"busy":             h.busy.Load(),
		"websocket_active": h.webSocketActive.Load(),
	}
}

// --- helpers (reused from server.go, avoid import cycle) ---

// publishedURL generates the public URL for an alias.
func publishedURL(alias, proxyZone, publicProxyAddr string) string {
	if proxyZone != "" {
		return "https://" + alias + "." + proxyZone
	}
	if publicProxyAddr != "" {
		return "http://" + publicProxyAddr + "/" + alias + "/"
	}
	return "(no public proxy configured) alias: " + alias
}
