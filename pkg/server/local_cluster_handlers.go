package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/cluster"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

const (
	codeClusterUpgradePending = "cluster_upgrade_pending"
	codeClusterUnavailable    = "cluster_unavailable"
)

var ErrInvalidClusterConfig = errors.New("invalid cluster configuration")

type LocalClusterAdmin interface {
	Init(context.Context, pkg.ClusterConfig) error
	CreateToken(context.Context, string, time.Duration) (string, error)
	List(context.Context) ([]cluster.MemberStatus, error)
	SetCordoned(context.Context, string, bool) error
	TransferLeadership(context.Context, string) error
	Remove(context.Context, string) (LocalClusterRemoval, error)
}

type LocalClusterTokenRequest struct {
	Role string        `json:"role"`
	TTL  time.Duration `json:"ttl"`
}

type LocalClusterToken struct {
	Token string `json:"token"`
}

type LocalClusterRemoval struct {
	Warning string `json:"warning,omitempty"`
}

func WithLocalClusterAdmin(admin LocalClusterAdmin) ServerOption {
	return func(s *Server) { s.clusterAdmin = admin }
}

func handleLocalCluster(w http.ResponseWriter, r *http.Request, admin LocalClusterAdmin) {
	if admin == nil {
		handleNotFound(w, r)
		return
	}
	ctx := r.Context()
	name := r.URL.Query().Get("name")
	switch op := r.URL.Query().Get("op"); op {
	case "":
		if r.Method == http.MethodGet {
			members, err := admin.List(ctx)
			writeLocalAdminResult(w, http.StatusOK, members, err)
			return
		}
	case "init":
		if r.Method == http.MethodPost {
			var cfg pkg.ClusterConfig
			if err := readJSON(r, &cfg); err != nil {
				errResp(w, http.StatusBadRequest, "cluster addresses and policy are required")
				return
			}
			writeLocalAdminResult(w, http.StatusNoContent, nil, admin.Init(ctx, cfg))
			return
		}
	case "token":
		if r.Method == http.MethodPost {
			var req LocalClusterTokenRequest
			if err := readJSON(r, &req); err != nil || req.TTL <= 0 || req.Role != "member" && req.Role != "witness" {
				errResp(w, http.StatusBadRequest, "a member or witness role and positive token lifetime are required")
				return
			}
			token, err := admin.CreateToken(ctx, req.Role, req.TTL)
			writeLocalAdminResult(w, http.StatusCreated, LocalClusterToken{Token: token}, err)
			return
		}
	case "cordon", "uncordon", "remove", "transfer-leader":
		if r.Method != http.MethodPost {
			break
		}
		if !(op == "transfer-leader" && name == "") && !pkg.IsEntityName(name) {
			errResp(w, http.StatusBadRequest, "valid node name is required")
			return
		}
		switch op {
		case "cordon", "uncordon":
			writeLocalAdminResult(w, http.StatusNoContent, nil, admin.SetCordoned(ctx, name, op == "cordon"))
		case "transfer-leader":
			writeLocalAdminResult(w, http.StatusNoContent, nil, admin.TransferLeadership(ctx, name))
		case "remove":
			result, err := admin.Remove(ctx, name)
			writeLocalAdminResult(w, http.StatusOK, result, err)
		}
		return
	}
	handleNotFound(w, r)
}

// WitnessControl never constructs the full API (or an engine), so a witness
// cannot accidentally service an API operation that reads or creates age.key.
func WitnessControl(admin LocalClusterAdmin) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/health" && viaUnixSocket(r) && (r.Method == http.MethodGet || r.Method == http.MethodHead):
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "role": "witness"})
		case r.URL.Path == "/_local/cluster" && isRootUnix(r) &&
			r.Method == http.MethodGet && r.URL.Query().Get("op") == "":
			w.Header().Set("Cache-Control", "no-store")
			handleLocalCluster(w, r, admin)
		default:
			handleNotFound(w, r)
		}
	})
}

func writeClusterError(w http.ResponseWriter, err error) bool {
	var pending *store.ClusterUpgradePending
	switch {
	case errors.As(err, &pending):
		errRespCode(w, http.StatusServiceUnavailable, codeClusterUpgradePending, pending.Error())
	case errors.Is(err, cluster.ErrNoQuorum):
		errRespCode(w, http.StatusServiceUnavailable, codeClusterUnavailable, "cluster has no confirmed leader quorum")
	default:
		return false
	}
	return true
}

func WithClusterBarrier(barrier func(context.Context) error) ServerOption {
	return func(s *Server) { s.clusterBarrier = barrier }
}

// WithClusterHealth supplies this member's current Raft readiness.
func WithClusterHealth(healthy func() bool) ServerOption {
	return func(s *Server) { s.clusterHealth = healthy }
}

// StartClusterRecovery runs once a leader has brought this replica up to its
// commit index. It uses the server's shutdown context even if no leader ever
// becomes reachable, while the API keeps serving reads and live guests.
func (s *Server) StartClusterRecovery(reconcile func(context.Context) error) {
	s.startBackground("cluster startup recovery", func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for s.ctx.Err() == nil {
			ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
			err := s.clusterBarrier(ctx)
			cancel()
			if err == nil && s.ctx.Err() == nil {
				if err := reconcile(s.ctx); err == nil {
					s.clusterReady.Store(true)
					s.startTombstoneReaper()
					s.startTaskCleanup()
					return
				} else if s.ctx.Err() == nil {
					slog.Warn("cluster.startup_recovery_failed", "error", err)
				}
			}
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

func (s *Server) blockClusterStartupWrite(r *http.Request) bool {
	if s.clusterBarrier == nil || s.clusterReady.Load() || r.Pattern == "" || s.public[r.Pattern] {
		return false
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	// Recovery releases abandoned reservations and removes orphan files. A
	// request provisioning a new sandbox or volume must not race that scan.
	switch r.Pattern {
	case "POST /sandboxes/{id}/exec", "PUT /sandboxes/{id}/files", "/sandboxes/{id}/proxy/{portPath...}":
		return false
	default:
		return true
	}
}
