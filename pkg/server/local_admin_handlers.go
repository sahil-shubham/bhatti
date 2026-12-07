package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"

	"github.com/sahil-shubham/bhatti/pkg/store"
)

// LocalAdmin shares the admin operations with the offline CLI used by the installer.
// Authorization belongs to the caller: the HTTP route checks the Unix peer,
// while the offline CLI needs exclusive access relative to the daemon.
type LocalAdmin struct {
	Store       *store.Store
	RecordEvent func(store.Event)
}

const (
	DefaultUserMaxSandboxes = 5
	DefaultUserMaxCPUs      = 4
	DefaultUserMaxMemoryMB  = 4096
)

type LocalUserCreate struct {
	Name                  string `json:"name"`
	MaxSandboxes          *int   `json:"max_sandboxes,omitempty"`
	MaxCPUsPerSandbox     *int   `json:"max_cpus_per_sandbox,omitempty"`
	MaxMemoryMBPerSandbox *int   `json:"max_memory_mb_per_sandbox,omitempty"`
}

type LocalUserCredential struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	SubnetIndex int    `json:"subnet_index"`
	APIKey      string `json:"api_key"`
}

type LocalUserList struct {
	Users         []store.User `json:"users"`
	SandboxCounts []int        `json:"sandbox_counts,omitempty"`
}

type LocalImageShare struct {
	Name  string   `json:"name"`
	Users []string `json:"users"`
}

func newLocalAPIKey() string {
	var b [32]byte
	rand.Read(b[:])
	return "bht_" + hex.EncodeToString(b[:])
}

func localUserLimit(limit *int, fallback int) int {
	if limit == nil {
		return fallback
	}
	return *limit
}

func (a LocalAdmin) CreateUser(ctx context.Context, req LocalUserCreate) (LocalUserCredential, error) {
	limits := store.UserLimits{
		MaxSandboxes:          req.MaxSandboxes,
		MaxCPUsPerSandbox:     req.MaxCPUsPerSandbox,
		MaxMemoryMBPerSandbox: req.MaxMemoryMBPerSandbox,
	}
	if err := limits.Validate(); err != nil {
		return LocalUserCredential{}, err
	}
	key := newLocalAPIKey()
	var id [4]byte
	rand.Read(id[:])
	u := store.User{
		ID:                    "usr_" + hex.EncodeToString(id[:]),
		Name:                  req.Name,
		APIKeyHash:            sha256Hex(key),
		MaxSandboxes:          localUserLimit(req.MaxSandboxes, DefaultUserMaxSandboxes),
		MaxCPUsPerSandbox:     localUserLimit(req.MaxCPUsPerSandbox, DefaultUserMaxCPUs),
		MaxMemoryMBPerSandbox: localUserLimit(req.MaxMemoryMBPerSandbox, DefaultUserMaxMemoryMB),
	}
	subnet, err := a.Store.CreateUserWithSubnet(ctx, u)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			return LocalUserCredential{}, fmt.Errorf("user %q %w", req.Name, store.ErrConflict)
		}
		return LocalUserCredential{}, fmt.Errorf("create user: %w", err)
	}
	a.RecordEvent(store.Event{
		Type: "user.created", UserID: u.ID,
		Meta: map[string]any{"name": u.Name, "max_sandboxes": u.MaxSandboxes, "subnet_index": subnet},
	})
	return LocalUserCredential{ID: u.ID, Name: u.Name, SubnetIndex: subnet, APIKey: key}, nil
}

func (a LocalAdmin) UpdateUserLimits(ctx context.Context, name string, limits store.UserLimits) (store.User, error) {
	u, err := a.Store.UpdateUserLimits(ctx, name, limits)
	if err != nil {
		return store.User{}, err
	}
	a.RecordEvent(store.Event{
		Type: "user.limits_updated", UserID: u.ID,
		Meta: map[string]any{
			"name": u.Name, "max_sandboxes": u.MaxSandboxes, "max_cpus_per_sandbox": u.MaxCPUsPerSandbox,
			"max_memory_mb_per_sandbox": u.MaxMemoryMBPerSandbox, "max_volume_storage_mb": u.MaxVolumeStorageMB,
			"max_images": u.MaxImages, "max_snapshots": u.MaxSnapshots,
		},
	})
	return u, nil
}

func (a LocalAdmin) ListUsers(ctx context.Context, includeCounts bool) (LocalUserList, error) {
	users, err := a.Store.ListUsers(ctx)
	if err != nil {
		return LocalUserList{}, fmt.Errorf("list users: %w", err)
	}
	list := LocalUserList{Users: users}
	if includeCounts && len(users) > 0 {
		list.SandboxCounts = make([]int, len(users))
		for i, u := range users {
			count, err := a.Store.CountUserCommittedSandboxes(ctx, u.ID)
			if err != nil {
				return LocalUserList{}, err
			}
			list.SandboxCounts[i] = count
		}
	}
	return list, nil
}

func (a LocalAdmin) DeleteUser(ctx context.Context, name string) error {
	u, err := a.Store.GetUserByName(ctx, name)
	if err != nil {
		return err
	}
	if err := a.Store.DeleteUser(ctx, u.ID); err != nil {
		return err
	}
	a.RecordEvent(store.Event{Type: "user.deleted", UserID: u.ID, Meta: map[string]any{"name": name}})
	return nil
}

func (a LocalAdmin) RotateUserKey(ctx context.Context, name string) (LocalUserCredential, error) {
	u, err := a.Store.GetUserByName(ctx, name)
	if err != nil {
		return LocalUserCredential{}, err
	}
	key := newLocalAPIKey()
	if err := a.Store.RotateUserKey(ctx, u.ID, sha256Hex(key)); err != nil {
		return LocalUserCredential{}, err
	}
	a.RecordEvent(store.Event{Type: "user.key_rotated", UserID: u.ID, Meta: map[string]any{"name": name}})
	return LocalUserCredential{ID: u.ID, Name: u.Name, SubnetIndex: u.SubnetIndex, APIKey: key}, nil
}

func (a LocalAdmin) ListImageShares(ctx context.Context, name string) ([]string, error) {
	img, err := a.Store.GetImageByName(ctx, name)
	if err != nil {
		return nil, err
	}
	return a.Store.ListImageShares(ctx, img.ID)
}

func (a LocalAdmin) UpdateImageShares(ctx context.Context, req LocalImageShare, share bool) error {
	img, err := a.Store.GetImageByName(ctx, req.Name)
	if err != nil {
		return err
	}
	for _, name := range req.Users {
		u, err := a.Store.GetUserByName(ctx, name)
		if err != nil {
			return err
		}
		if share {
			if err := a.Store.ShareImage(ctx, img.ID, u.ID); err != nil {
				return fmt.Errorf("share with %q: %w", name, err)
			}
		} else if err := a.Store.UnshareImage(ctx, img.ID, u.ID); err != nil {
			return fmt.Errorf("unshare from %q: %w", name, err)
		}
	}
	return nil
}

func (s *Server) handleLocalAdmin(w http.ResponseWriter, r *http.Request) {
	if !isRootUnix(r) {
		handleNotFound(w, r)
		return
	}
	ctx := r.Context()

	w.Header().Set("Cache-Control", "no-store")
	a := LocalAdmin{Store: s.store, RecordEvent: s.RecordEvent}
	switch r.PathValue("resource") {
	case "cluster":
		handleLocalCluster(w, r, s.clusterAdmin)
		return
	case "users":
		switch r.Method {
		case http.MethodGet:
			list, err := a.ListUsers(ctx, r.URL.Query().Get("counts") == "1")
			writeLocalAdminResult(w, http.StatusOK, list, err)
			return
		case http.MethodPost:
			var req LocalUserCreate
			if err := readJSON(r, &req); err != nil || req.Name == "" {
				errResp(w, http.StatusBadRequest, "user name is required")
				return
			}
			user, err := a.CreateUser(ctx, req)
			writeLocalAdminResult(w, http.StatusCreated, user, err)
			return
		case http.MethodPatch:
			name := r.URL.Query().Get("name")
			if name == "" {
				errResp(w, http.StatusBadRequest, "user name is required")
				return
			}
			var limits store.UserLimits
			if err := readJSON(r, &limits); err != nil {
				errResp(w, http.StatusBadRequest, "invalid json: "+err.Error())
				return
			}
			user, err := a.UpdateUserLimits(ctx, name, limits)
			writeLocalAdminResult(w, http.StatusOK, user, err)
			return
		case http.MethodDelete:
			writeLocalAdminResult(w, http.StatusNoContent, nil, a.DeleteUser(ctx, r.URL.Query().Get("name")))
			return
		}
	case "user-key":
		if r.Method == http.MethodPost {
			user, err := a.RotateUserKey(ctx, r.URL.Query().Get("name"))
			writeLocalAdminResult(w, http.StatusOK, user, err)
			return
		}
	case "image-shares":
		switch r.Method {
		case http.MethodGet:
			users, err := a.ListImageShares(ctx, r.URL.Query().Get("name"))
			writeLocalAdminResult(w, http.StatusOK, users, err)
			return
		case http.MethodPost, http.MethodDelete:
			var req LocalImageShare
			if err := readJSON(r, &req); err != nil || req.Name == "" || len(req.Users) == 0 {
				errResp(w, http.StatusBadRequest, "image name and users are required")
				return
			}
			writeLocalAdminResult(w, http.StatusNoContent, nil, a.UpdateImageShares(ctx, req, r.Method == http.MethodPost))
			return
		}
	}
	handleNotFound(w, r)
}

func isRootUnix(r *http.Request) bool {
	uid, ok := r.Context().Value(unixPeerUIDKey{}).(uint32)
	return viaUnixSocket(r) && ok && uid == 0
}

func writeLocalAdminResult(w http.ResponseWriter, status int, result any, err error) {
	if writeClusterError(w, err) {
		return
	}
	switch {
	case errors.Is(err, store.ErrNotFound):
		errResp(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrInUse):
		errResp(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrInvalidClusterConfig), errors.Is(err, store.ErrInvalidUserLimits):
		errResp(w, http.StatusBadRequest, err.Error())
	case err != nil:
		errResp(w, http.StatusInternalServerError, err.Error())
	case status == http.StatusNoContent:
		w.WriteHeader(status)
	default:
		writeJSON(w, status, result)
	}
}
