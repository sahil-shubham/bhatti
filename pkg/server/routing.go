package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/store"
)

const (
	codeNodeUnavailable = "node_unavailable"
	codeMisdirected     = "misdirected"
)

const (
	forwardSchemeKey      contextKey = "forward_scheme"
	pathProxyKey          contextKey = "path_proxy"
	routedResourceKey     contextKey = "routed_resource"
	publicProxyForwardKey contextKey = "public_proxy_forward"
)

// MemberHandler is served only on the mTLS mux listener. Don't infer trust
// from TLS alone: public HTTPS uses a separate listener and the same API.
func (s *Server) MemberHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		by := r.Header.Get(headerForwardedBy)
		if by == "" {
			stripMemberHeaders(r.Header)
		} else {
			if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 || r.TLS.PeerCertificates[0].Subject.CommonName != by {
				errResp(w, http.StatusForbidden, "forwarding member does not match peer identity")
				return
			}
			if r.URL.Path == memberThermalPath {
				s.handleMemberThermal(w, r)
				return
			}
			if addr := r.Header.Get(headerClientAddr); addr != "" {
				r.RemoteAddr = addr
			}
			r.Header.Del(headerClientAddr)
			// net/http has already installed its continue reader; remove the
			// hop's Expect so a guest proxy won't treat another 100 as final.
			r.Header.Del("Expect")
			if scheme := r.Header.Get("X-Forwarded-Proto"); scheme == "http" || scheme == "https" {
				r = r.WithContext(context.WithValue(r.Context(), forwardSchemeKey, scheme))
			}
			r.Header.Del("X-Forwarded-Proto")
			if r.Header.Get(headerProxyPath) == "1" && s.publicProxy != nil {
				r.Header.Del(headerProxyPath)
				s.publicProxy.serveHTTPPathBased(w, r)
				return
			}
			if r.Header.Get(headerForwardAPI) == "1" {
				r.Header.Del(headerForwardAPI)
				s.handler.ServeHTTP(w, r)
				return
			}
		}
		s.serveHTTP(w, r)
	})
}

func (s *Server) handleMemberThermal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		errResp(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var engineIDs []string
	if err := readJSON(r, &engineIDs); err != nil {
		errResp(w, http.StatusBadRequest, "invalid engine IDs")
		return
	}
	states := make(map[string]string)
	if te, ok := thermalOf(s.engine); ok {
		for _, id := range engineIDs {
			if state := te.ThermalState(id); state != "" {
				states[id] = state
			}
		}
	}
	writeJSON(w, http.StatusOK, states)
}

func catchUp(ctx context.Context, barrier func(context.Context) error) bool {
	if barrier == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return barrier(ctx) == nil
}

func lookupWithBarrier[T any](ctx context.Context, barrier func(context.Context) error, lookup func(context.Context) (T, error)) (T, error) {
	value, err := lookup(ctx)
	if barrier != nil && errors.Is(err, store.ErrNotFound) {
		catchUp(ctx, barrier)
		if ctx.Err() == nil {
			return lookup(ctx)
		}
	}
	return value, err
}

type ownerRoute uint8

const (
	localRoute ownerRoute = iota
	sandboxRoute
	webShellRoute
	volumeRoute
	imageRoute
)

// ServeMux populates PathValue only when it dispatches. Use its matched
// pattern here, so redirects, method mismatches and reserved paths stay local.
func routeResource(r *http.Request) (ownerRoute, string) {
	pattern := r.Pattern
	if _, path, ok := strings.Cut(pattern, " "); ok {
		pattern = path
	}
	var kind ownerRoute
	switch {
	case strings.HasPrefix(pattern, "/sandboxes/{id}"):
		kind = sandboxRoute
	case strings.HasPrefix(pattern, "/_shell/{id}"):
		kind = webShellRoute
	case strings.HasPrefix(pattern, "/volumes/{name}"):
		kind = volumeRoute
	case r.Pattern == "DELETE /images/{name}":
		kind = imageRoute
	default:
		return localRoute, ""
	}
	_, tail, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	segment, _, _ := strings.Cut(tail, "/")
	ref, _ := url.PathUnescape(segment)
	if kind == volumeRoute && !isValidName(ref) {
		return localRoute, ""
	}
	return kind, ref
}

const grantCreateRoute = "POST /secrets/{name}/grants"

func peekGrantSandbox(r *http.Request) (*http.Request, string) {
	var prefix bytes.Buffer
	var target struct {
		Sandbox string `json:"sandbox"`
	}
	cloned := r.WithContext(r.Context())
	// Borrow readJSON's size limit without closing the original stream.
	// Keep even the decoder's read-ahead so the owner sees the same body.
	cloned.Body = io.NopCloser(io.TeeReader(r.Body, &prefix))
	err := readJSON(cloned, &target)
	cloned.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(prefix.Bytes()), r.Body), r.Body}
	if err != nil {
		return cloned, ""
	}
	return cloned, target.Sandbox
}

type routedResource struct {
	kind ownerRoute
	ref  string
	node string
	err  error
	sb   *store.Sandbox
	vol  *store.PersistentVolume
	img  *store.ImageRecord
}

func (s *Server) resolveResource(r *http.Request, kind ownerRoute, ref string, barrier func(context.Context) error) routedResource {
	resource := routedResource{kind: kind, ref: ref}
	ctx := r.Context()
	user := UserFromContext(ctx)
	switch kind {
	case sandboxRoute:
		resource.sb, resource.err = lookupWithBarrier(ctx, barrier, func(ctx context.Context) (*store.Sandbox, error) {
			return s.store.GetSandbox(ctx, user.ID, ref)
		})
		if resource.sb != nil {
			resource.node = resource.sb.Node
		}
	case webShellRoute:
		resource.sb, resource.err = lookupWithBarrier(ctx, barrier, func(ctx context.Context) (*store.Sandbox, error) {
			return s.store.GetSandboxByID(ctx, ref)
		})
		if resource.sb != nil && resource.sb.Status != "destroyed" {
			resource.node = resource.sb.Node
		}
	case volumeRoute:
		read := s.store.GetPersistentVolume
		if r.Pattern == "GET /volumes/{name}" {
			read = s.store.InspectPersistentVolume
		}
		resource.vol, resource.err = lookupWithBarrier(ctx, barrier, func(ctx context.Context) (*store.PersistentVolume, error) {
			return read(ctx, user.ID, ref)
		})
		if resource.vol != nil {
			resource.node = resource.vol.Node
		}
	case imageRoute:
		resource.img, resource.err = lookupWithBarrier(ctx, barrier, func(ctx context.Context) (*store.ImageRecord, error) {
			return s.store.GetImage(ctx, user.ID, ref)
		})
		if img := resource.img; img != nil && img.UserID == user.ID {
			resource.node = img.Node
			if img.Node == "" {
				members, err := s.store.ListMembers(ctx)
				if err != nil {
					resource.img, resource.err = nil, err
				} else {
					resource.node = store.OriginalMember(members)
				}
			}
		}
	}
	return resource
}

func (s *Server) routeToOwner(next http.Handler) http.Handler {
	if s.forwarder == nil {
		return next
	}
	self := s.forwarder.Self()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded := r.Header.Get(headerForwardedBy) != ""
		kind, ref := routeResource(r)
		if r.Pattern == grantCreateRoute {
			if forwarded {
				// Resolving from the trusted hint allows an ownership refusal
				// before the owner asks for the non-rewindable body.
				ref, _ = url.PathUnescape(r.Header.Get(headerGrantSandbox))
				if ref == "" {
					writeMisdirected(w, r)
					return
				}
			} else if multi, err := s.store.HasOtherServingMember(r.Context(), self); multi || err != nil {
				r, ref = peekGrantSandbox(r)
			}
			if ref != "" {
				kind = sandboxRoute
			}
		}
		if kind == localRoute {
			next.ServeHTTP(w, r)
			return
		}
		barrier := s.clusterBarrier
		for attempt := 0; ; attempt++ {
			resource := s.resolveResource(r, kind, ref, barrier)
			node := resource.node
			remote := node != "" && node != self
			if forwarded && (remote || resource.err != nil) {
				writeMisdirected(w, r)
				return
			}
			if !remote {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), routedResourceKey, &resource)))
				return
			}

			_, down, err := s.store.MemberEndpoint(r.Context(), node)
			if err != nil && !errors.Is(err, store.ErrNotFound) && kind != webShellRoute {
				writeNodeUnavailable(w, node)
				return
			}
			if err != nil || down {
				// Membership changes must not be bypassed by an existing
				// keep-alive connection that was authenticated earlier.
				s.ownerUnavailable(w, r, next, resource, down || errors.Is(err, store.ErrNotFound))
				return
			}
			if r.Pattern == grantCreateRoute {
				r.Header.Set(headerGrantSandbox, url.PathEscape(ref))
			}
			rw := newMemberResponseWriter(w, attempt == 0 || kind == webShellRoute)
			if err := s.forwarder.ForwardTo(rw, r, node); err != nil {
				slog.Debug("cluster.forward_dial_failed", "node", node, "error", err)
				s.ownerUnavailable(w, r, next, resource, false)
				return
			}
			if !rw.misdirected {
				return
			}
			if attempt != 0 || !catchUp(r.Context(), barrier) {
				if kind == webShellRoute {
					next.ServeHTTP(w, r)
				} else {
					writeMisdirected(w, r)
				}
				return
			}
			barrier = nil // the second lookup already follows a barrier
		}
	})
}

func (s *Server) ownerUnavailable(w http.ResponseWriter, r *http.Request, next http.Handler, resource routedResource, down bool) {
	if resource.kind == webShellRoute {
		// Preserve the web shell's no-enumeration boundary. The local page
		// is static and the WS requires a token before reporting failure.
		next.ServeHTTP(w, r)
		return
	}
	if down && r.Pattern == "GET /sandboxes/{id}" {
		if s.allowRequest(w, r) {
			s.writeUnknownSandbox(w, resource.sb)
		}
		return
	}
	if r.Pattern == "DELETE /sandboxes/{id}" {
		if s.blockClusterStartupWrite(r) {
			w.Header().Set("Retry-After", "1")
			errRespCode(w, http.StatusServiceUnavailable, codeClusterUnavailable, "cluster startup recovery is not complete")
		} else if s.allowRequest(w, r) {
			s.tombstoneSandbox(w, r, resource.sb)
		}
		return
	}
	writeNodeUnavailable(w, resource.node)
}

func writeNodeUnavailable(w http.ResponseWriter, node string) {
	w.Header().Set("Retry-After", "1")
	errRespCode(w, http.StatusServiceUnavailable, codeNodeUnavailable, fmt.Sprintf("member %q is unavailable", node))
}

func writeMisdirected(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(headerForwardedBy) != "" {
		w.Header().Set(headerMisdirected, "1")
		if r.ContentLength != 0 {
			w.Header().Set("Connection", "close")
		}
	}
	errRespCode(w, http.StatusMisdirectedRequest, codeMisdirected, "member does not own this resource")
}

func (s *Server) lookupSandbox(r *http.Request, userID, ref string) (*store.Sandbox, error) {
	if resource, _ := r.Context().Value(routedResourceKey).(*routedResource); resource != nil && resource.kind == sandboxRoute && resource.ref == ref {
		return resource.sb, resource.err
	}
	return lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.Sandbox, error) {
		return s.store.GetSandbox(ctx, userID, ref)
	})
}

func (s *Server) lookupVolume(r *http.Request, userID, name string, inspect bool) (*store.PersistentVolume, error) {
	if resource, _ := r.Context().Value(routedResourceKey).(*routedResource); resource != nil && resource.kind == volumeRoute && resource.ref == name {
		return resource.vol, resource.err
	}
	read := s.store.GetPersistentVolume
	if inspect {
		read = s.store.InspectPersistentVolume
	}
	return lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.PersistentVolume, error) {
		return read(ctx, userID, name)
	})
}

func (s *Server) lookupImage(r *http.Request, userID, name string) (*store.ImageRecord, error) {
	if resource, _ := r.Context().Value(routedResourceKey).(*routedResource); resource != nil && resource.kind == imageRoute && resource.ref == name {
		return resource.img, resource.err
	}
	return lookupWithBarrier(r.Context(), s.clusterBarrier, func(ctx context.Context) (*store.ImageRecord, error) {
		return s.store.GetImage(ctx, userID, name)
	})
}
