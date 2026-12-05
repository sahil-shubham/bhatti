package cluster

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sahil-shubham/bhatti/pkg"
	"github.com/sahil-shubham/bhatti/pkg/cluster/transport"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

const (
	joinTimeout      = 35 * time.Second
	maxJoinMessage   = 1 << 20
	NodeCertLifetime = 365 * 24 * time.Hour
)

var ErrJoinRefused = errors.New("cluster: join refused")

type JoinRequest struct {
	Secret          string         `json:"secret"`
	CSR             []byte         `json:"csr"`
	Name            string         `json:"name"`
	Advertise       string         `json:"advertise"`
	Role            string         `json:"role"`
	Version         string         `json:"version"`
	CommandVersions map[string]int `json:"command_versions"`
	SchemaVersion   int            `json:"schema_version"`
}

type JoinResponse struct {
	CACert       []byte         `json:"ca_cert"`
	NodeCert     []byte         `json:"node_cert"`
	CAKey        []byte         `json:"ca_key,omitempty"`
	AgeKey       []byte         `json:"age_key,omitempty"`
	ClusterID    string         `json:"cluster_id"`
	Members      []store.Member `json:"members"`
	AppliedIndex uint64         `json:"applied_index"`
	MaxVoters    int            `json:"max_voters"`
}

type joinReply struct {
	*JoinResponse
	Error string `json:"error,omitempty"`
}

// JoinService may run on a follower: its store and Raft membership operations
// forward to the leader without requiring the leader to hold signing keys.
// The caller owns the node and the listener for the bhatti-join ALPN.
type JoinService struct {
	Node                  *Node
	Store                 *store.Store
	ClusterID             string
	CA                    *transport.CA
	CACert, CAKey, AgeKey []byte
}

func (s JoinService) Serve(ctx context.Context, listener net.Listener) error {
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	var workers sync.WaitGroup
	defer workers.Wait()
	// Unlike the other protocols, join connections need no client certificate.
	pending := make(chan struct{}, 16)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		select {
		case pending <- struct{}{}:
			workers.Go(func() {
				defer func() { <-pending }()
				s.serveOne(ctx, conn)
			})
		default:
			_ = conn.Close()
		}
	}
}

func (s JoinService) serveOne(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, joinTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return
	}

	var req JoinRequest
	if err := readJoinMessage(conn, &req); err != nil {
		return
	}
	res, err := s.admit(ctx, req)
	if err != nil {
		_ = json.NewEncoder(conn).Encode(joinReply{Error: err.Error()})
		return
	}
	_ = json.NewEncoder(conn).Encode(joinReply{JoinResponse: &res})
}

func (s JoinService) admit(ctx context.Context, req JoinRequest) (JoinResponse, error) {
	if !pkg.IsEntityName(req.Name) || req.Version == "" || req.Role != memberRole && req.Role != witnessRole {
		return JoinResponse{}, fmt.Errorf("%w: a valid node name, role and build version are required", ErrJoinRefused)
	}
	if err := pkg.ValidateClusterAddress(req.Advertise); err != nil {
		return JoinResponse{}, err
	}
	hash, err := transport.HashJoinSecret(req.Secret)
	if err != nil {
		return JoinResponse{}, err
	}
	role, err := s.Store.ConsumeJoinToken(ctx, hash)
	if errors.Is(err, store.ErrNotFound) {
		return JoinResponse{}, fmt.Errorf("%w: join token is unknown, expired or already used", ErrJoinRefused)
	}
	if err != nil {
		return JoinResponse{}, err
	}
	if role != req.Role {
		return JoinResponse{}, fmt.Errorf("%w: this token is for a %s, not a %s", ErrJoinRefused, role, req.Role)
	}
	// A joiner has to replay the tail of an existing log, not just support
	// the commands a new cluster would let it propose on its first boot.
	db, _, err := s.Store.PendingMigrations(ctx)
	if err != nil {
		return JoinResponse{}, err
	}
	if req.SchemaVersion < db {
		return JoinResponse{}, fmt.Errorf("%w: node supports schema %d but the cluster is at %d", ErrJoinRefused, req.SchemaVersion, db)
	}
	members, err := s.Store.ListMembers(ctx)
	if err != nil {
		return JoinResponse{}, err
	}
	for _, m := range members {
		if m.Name == req.Name || m.Address == req.Advertise {
			return JoinResponse{}, fmt.Errorf("%w: node name or address already in use by %q", ErrJoinRefused, m.Name)
		}
		for typ, v := range m.CommandVersions {
			if req.CommandVersions[typ] < v {
				return JoinResponse{}, fmt.Errorf("%w: node does not support %s version %d; use the current cluster build", ErrJoinRefused, typ, v)
			}
		}
	}
	state := s.Node.State()
	for _, peer := range state.Servers {
		if peer.Name == req.Name || peer.Advertise == req.Advertise {
			return JoinResponse{}, fmt.Errorf("%w: node name or address already in use by %q", ErrJoinRefused, peer.Name)
		}
	}
	if role == witnessRole && voterCount(state)+pendingWitnesses(state, members) >= s.Node.maxVoters {
		return JoinResponse{}, ErrVoterLimit
	}
	cert, err := s.CA.Sign(req.CSR, req.Name, role, NodeCertLifetime)
	if err != nil {
		return JoinResponse{}, fmt.Errorf("%w: %v", ErrJoinRefused, err)
	}
	m := store.Member{
		Name: req.Name, Address: req.Advertise, Role: role, Version: req.Version,
		CommandVersions: req.CommandVersions, SchemaVersion: req.SchemaVersion, JoinedAt: time.Now().UTC(),
	}
	// Claim the name before changing Raft's configuration. Otherwise two
	// token holders joining through different members could both get a cert.
	if err := s.Store.EnrollMember(ctx, m); err != nil {
		return JoinResponse{}, err
	}
	// The new daemon cannot acknowledge a vote until it has its identity.
	// Adding it as a voter now could leave the old quorum unable to commit.
	if err := s.Node.AddMember(ctx, req.Name, req.Advertise, false); err != nil {
		return JoinResponse{}, fmt.Errorf("register %q with Raft: %w; use cluster remove %s before retrying", req.Name, err, req.Name)
	}
	if err := s.Node.Barrier(ctx); err != nil {
		return JoinResponse{}, fmt.Errorf("confirm Raft configuration: %w", err)
	}
	members, err = s.Store.ListMembers(ctx)
	if err != nil {
		return JoinResponse{}, err
	}
	index, err := s.Store.AppliedIndex(ctx)
	if err != nil {
		return JoinResponse{}, err
	}
	resp := JoinResponse{
		CACert: s.CACert, NodeCert: cert, ClusterID: s.ClusterID, Members: members,
		AppliedIndex: index, MaxVoters: s.Node.maxVoters,
	}
	if role == memberRole {
		resp.CAKey = s.CAKey
		resp.AgeKey = s.AgeKey
	}
	return resp, nil
}

func (s JoinService) CreateToken(ctx context.Context, role string, ttl time.Duration) (string, error) {
	if err := s.Node.Barrier(ctx); err != nil {
		return "", err
	}
	members, err := s.Store.ListMembers(ctx)
	if err != nil {
		return "", err
	}
	var addrs []string
	for _, m := range members {
		if m.Role == memberRole && s.Node.HasRaftMember(m.Name) {
			addrs = append(addrs, m.Address)
		}
	}
	token, hash, err := transport.NewJoinToken(s.CA.Fingerprint(), addrs, role, ttl)
	if err != nil {
		return "", err
	}
	parsed, err := transport.ParseJoinToken(token)
	if err != nil {
		return "", err
	}
	if err := s.Store.CreateJoinToken(ctx, hash, role, parsed.ExpiresAt); err != nil {
		return "", err
	}
	return token, nil
}

// RequestJoin tries token addresses only when it could not authenticate the
// initial endpoint. Once a request is sent the token may have been consumed.
func RequestJoin(ctx context.Context, addr, token string, req JoinRequest) (JoinResponse, error) {
	t, err := transport.ParseJoinToken(token)
	if err != nil {
		return JoinResponse{}, err
	}
	if t.Role != req.Role {
		return JoinResponse{}, fmt.Errorf("token is for a %s, not a %s", t.Role, req.Role)
	}
	req.Secret = t.Secret
	ctx, cancel := context.WithTimeout(ctx, joinTimeout)
	defer cancel()
	conn, err := dialJoinEndpoint(ctx, addr, t)
	if err != nil {
		return JoinResponse{}, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return JoinResponse{}, err
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return JoinResponse{}, err
	}
	var reply joinReply
	if err := readJoinMessage(conn, &reply); err != nil {
		return JoinResponse{}, fmt.Errorf("read cluster join reply: %w", err)
	}
	if reply.Error != "" {
		return JoinResponse{}, fmt.Errorf("%w: %s", ErrJoinRefused, reply.Error)
	}
	res := reply.JoinResponse
	if res == nil || res.ClusterID == "" || len(res.NodeCert) == 0 || res.AppliedIndex == 0 || len(res.Members) == 0 {
		return JoinResponse{}, errors.New("cluster: incomplete join reply")
	}
	ca, _ := pem.Decode(res.CACert)
	if ca == nil || ca.Type != "CERTIFICATE" {
		return JoinResponse{}, errors.New("cluster: missing CA certificate in join reply")
	}
	fp := sha256.Sum256(ca.Bytes)
	if !strings.EqualFold(hex.EncodeToString(fp[:]), t.CAFP) {
		return JoinResponse{}, errors.New("cluster: join reply CA does not match the token")
	}
	if req.Role == memberRole && (len(res.CAKey) == 0 || len(res.AgeKey) == 0) ||
		req.Role == witnessRole && (len(res.CAKey) > 0 || len(res.AgeKey) > 0) {
		return JoinResponse{}, errors.New("cluster: join response carried the wrong keys for this role")
	}
	return *res, nil
}

func dialJoinEndpoint(ctx context.Context, addr string, token transport.JoinToken) (net.Conn, error) {
	var firstErr error
	for _, endpoint := range append([]string{addr}, token.Addrs...) {
		if firstErr != nil && endpoint == addr {
			continue
		}
		try, cancel := context.WithTimeout(ctx, 3*time.Second)
		conn, err := transport.DialJoin(try, endpoint, token.CAFP)
		cancel()
		if err == nil {
			peer := conn.(*tls.Conn).ConnectionState().PeerCertificates[0]
			if slices.Contains(peer.Subject.OrganizationalUnit, memberRole) {
				return conn, nil
			}
			_ = conn.Close()
			err = errors.New("only a cluster member can enroll nodes")
		}
		if firstErr == nil {
			firstErr = fmt.Errorf("dial cluster join endpoint %s: %w", endpoint, err)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, firstErr
}

func readJoinMessage(r io.Reader, dest any) error {
	return json.NewDecoder(io.LimitReader(r, maxJoinMessage)).Decode(dest)
}
