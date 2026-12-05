package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/raft"
)

const (
	opPropose     = "propose"
	opCommitIndex = "commit_index"
	opStatus      = "status"
	opAdd         = "add_member"
	opPromote     = "promote"
	opRemove      = "remove"
	opTransfer    = "transfer_leadership"

	maxRPCFrame = 64 << 20
)

type rpcRequest struct {
	Op    string `json:"op"`
	Data  []byte `json:"data,omitempty"`
	Name  string `json:"name,omitempty"`
	Addr  string `json:"addr,omitempty"`
	Voter bool   `json:"voter,omitempty"`
}

type rpcResponse struct {
	Index        uint64    `json:"index,omitempty"`
	Result       []byte    `json:"result,omitempty"`
	Role         string    `json:"role,omitempty"`
	Error        *rpcError `json:"error,omitempty"`
	CommitIndex  uint64    `json:"commit_index,omitempty"`
	Term         uint64    `json:"term,omitempty"`
	Leader       bool      `json:"leader,omitempty"`
	PublicFenced *bool     `json:"public_fenced,omitempty"`
}

type rpcError struct {
	Kind string `json:"kind,omitempty"`
	Msg  string `json:"message"`
}

func (e *rpcError) Error() string { return e.Msg }

func (e *rpcError) Unwrap() error {
	switch e.Kind {
	case "no_quorum":
		return ErrNoQuorum
	case "voter_limit":
		return ErrVoterLimit
	case "canceled":
		return context.Canceled
	case "deadline":
		return context.DeadlineExceeded
	case "shutdown":
		return raft.ErrRaftShutdown
	default:
		return nil
	}
}

func encodeRPCError(err error) *rpcError {
	e := &rpcError{Msg: err.Error()}
	switch {
	case errors.Is(err, ErrNoQuorum):
		e.Kind = "no_quorum"
	case errors.Is(err, ErrVoterLimit):
		e.Kind = "voter_limit"
	case errors.Is(err, context.Canceled):
		e.Kind = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		e.Kind = "deadline"
	case errors.Is(err, raft.ErrRaftShutdown):
		e.Kind = "shutdown"
	}
	return e
}

func (n *Node) route(ctx context.Context, req rpcRequest) (rpcResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	if err := n.checkContext(ctx); err != nil {
		return rpcResponse{}, err
	}
	term, local := ctx.Value(localProposalTerm{}).(uint64)
	// Right after a restart or during an election there is briefly no known leader. Nothing has been sent yet, so
	// waiting for one is safe and turns a gap of a heartbeat or two into latency instead of a 503. A partitioned
	// node still gives up after leaderWait.
	waitUntil := time.Now().Add(leaderWait)
	for {
		if n.raft.State() == raft.Leader {
			if local && n.raft.CurrentTerm() != term {
				return rpcResponse{}, ErrNoQuorum
			}
			// Raft can retain the log data past the request's return, including
			// after a canceled caller stops waiting for a pending proposal.
			if req.Op == opPropose {
				req.Data = bytes.Clone(req.Data)
			}
			return n.runLeader(ctx, req)
		}
		if local {
			return rpcResponse{}, ErrNoQuorum
		}
		_, leader := n.raft.LeaderWithID()
		if leader != "" && leader != n.id {
			// The protocol's leader ID is stable across changes to advertised
			// addresses. Only dial the address in the current configuration.
			for _, server := range n.configuration().Servers {
				if server.ID != leader {
					continue
				}
				resp, err := n.exchange(ctx, server.Address, req)
				// A leader that just died still looks current until a heartbeat times out. The request never
				// reached it, so trying again once the election settles can't apply it twice.
				if errors.Is(err, errNotDelivered) && time.Now().Before(waitUntil) {
					break
				}
				return resp, err
			}
		}
		if time.Now().After(waitUntil) {
			return rpcResponse{}, fmt.Errorf("%w: leader address is unknown", ErrNoQuorum)
		}
		select {
		case <-ctx.Done():
			return rpcResponse{}, fmt.Errorf("%w: leader address is unknown: %w", ErrNoQuorum, ctx.Err())
		case <-time.After(leaderPollInterval):
		}
	}
}

func (n *Node) exchange(ctx context.Context, addr raft.ServerAddress, req rpcRequest) (rpcResponse, error) {
	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopNode := context.AfterFunc(n.ctx, cancel)
	defer stopNode()
	conn, err := n.mux.Dial(dialCtx, string(addr), rpcALPN)
	if err != nil {
		return rpcResponse{}, n.rpcIOError(ctx, addr, fmt.Errorf("%w: %w", errNotDelivered, err))
	}
	defer conn.Close()
	stop := context.AfterFunc(dialCtx, func() { _ = conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return rpcResponse{}, n.rpcIOError(ctx, addr, err)
		}
	}
	if err := writeFrame(conn, req); err != nil {
		return rpcResponse{}, n.rpcIOError(ctx, addr, err)
	}
	var resp rpcResponse
	if err := readFrame(conn, &resp); err != nil {
		return rpcResponse{}, n.rpcIOError(ctx, addr, err)
	}
	if resp.Error != nil {
		return rpcResponse{}, resp.Error
	}
	return resp, nil
}

func (n *Node) rpcIOError(ctx context.Context, addr raft.ServerAddress, err error) error {
	if ctxErr := n.checkContext(ctx); ctxErr != nil {
		return ctxErr
	}
	return fmt.Errorf("%w: RPC to %s: %w", ErrNoQuorum, addr, err)
}

// errNotDelivered marks a forward that failed before any byte reached the leader, so retrying it is safe.
var errNotDelivered = errors.New("not delivered")

func (n *Node) serveRPC() {
	var handlers sync.WaitGroup
	defer handlers.Wait()
	for {
		conn, err := n.rpc.Accept()
		if err != nil {
			if n.ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				slog.Warn("cluster.rpc_accept_failed", "node", n.id, "error", err)
			}
			return
		}
		handlers.Go(func() { n.handleRPC(conn) })
	}
}

func (n *Node) handleRPC(conn net.Conn) {
	defer conn.Close()
	ctx, cancel := context.WithTimeout(n.ctx, rpcTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return
	}
	var req rpcRequest
	if err := readFrame(conn, &req); err != nil {
		return
	}
	var resp rpcResponse
	var err error
	if req.Op == opStatus {
		through, _, _, fsmErr := n.fsm.progress()
		if fsmErr != nil {
			err = fsmErr
		} else {
			resp.Index, _, err = n.appliedThrough(through, n.raft.AppliedIndex())
			resp.Role = n.role
			resp.CommitIndex = n.raft.CommitIndex()
			resp.Term = n.raft.CurrentTerm()
			resp.Leader = n.raft.State() == raft.Leader
			if n.role == memberRole {
				fenced := n.health.publicFenced.Load()
				resp.PublicFenced = &fenced
			}
		}
	} else {
		// Serve locally or reject a stale leader hint; avoid forwarding loops
		// and never retry a write that may already have been committed.
		resp, err = n.runLeader(ctx, req)
	}
	if err != nil {
		resp.Error = encodeRPCError(err)
	}
	_ = writeFrame(conn, resp)
}

func (n *Node) runLeader(ctx context.Context, req rpcRequest) (rpcResponse, error) {
	type outcome struct {
		resp rpcResponse
		err  error
	}
	n.opsMu.Lock()
	if err := n.checkContext(ctx); err != nil {
		n.opsMu.Unlock()
		return rpcResponse{}, err
	}
	if n.raft.State() != raft.Leader {
		n.opsMu.Unlock()
		return rpcResponse{}, fmt.Errorf("%w: %w", ErrNoQuorum, raft.ErrNotLeader)
	}
	done := make(chan outcome, 1)
	n.ops.Go(func() {
		resp, err := n.execute(ctx, req)
		done <- outcome{resp, raftError(err)}
	})
	n.opsMu.Unlock()
	select {
	case result := <-done:
		return result.resp, result.err
	case <-ctx.Done():
		return rpcResponse{}, ctx.Err()
	case <-n.ctx.Done():
		return rpcResponse{}, n.stopped()
	}
}

func (n *Node) execute(ctx context.Context, req rpcRequest) (rpcResponse, error) {
	if err := n.checkContext(ctx); err != nil {
		return rpcResponse{}, err
	}
	timeout := enqueueTimeout(ctx)
	switch req.Op {
	case opPropose:
		future := n.raft.Apply(req.Data, timeout)
		if err := future.Error(); err != nil {
			return rpcResponse{}, err
		}
		switch result := future.Response().(type) {
		case []byte:
			return rpcResponse{Index: future.Index(), Result: result}, nil
		case error:
			return rpcResponse{}, result
		default:
			return rpcResponse{}, errors.New("cluster: missing state machine response")
		}
	case opCommitIndex:
		// This must commit in the current term using voters. VerifyLeader
		// alone can count non-voters and need not wait for the term's no-op.
		if err := n.raft.Barrier(timeout).Error(); err != nil {
			return rpcResponse{}, err
		}
		_, _, _, err := n.fsm.progress()
		return rpcResponse{Index: n.raft.CommitIndex()}, err
	case opAdd, opPromote, opRemove, opTransfer:
		return rpcResponse{}, n.changeMembership(ctx, req)
	default:
		return rpcResponse{}, fmt.Errorf("cluster: unknown RPC operation %q", req.Op)
	}
}

func enqueueTimeout(ctx context.Context) time.Duration {
	if until, ok := ctx.Deadline(); ok {
		return max(time.Nanosecond, time.Until(until))
	}
	return rpcTimeout
}

func raftError(err error) error {
	if errors.Is(err, raft.ErrNotLeader) || errors.Is(err, raft.ErrLeadershipLost) ||
		errors.Is(err, raft.ErrLeadershipTransferInProgress) || errors.Is(err, raft.ErrEnqueueTimeout) {
		return fmt.Errorf("%w: %w", ErrNoQuorum, err)
	}
	return err
}

func readFrame(r io.Reader, msg any) error {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size > maxRPCFrame {
		return fmt.Errorf("cluster: RPC frame exceeds %d bytes", maxRPCFrame)
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	return json.Unmarshal(data, msg)
}

func writeFrame(w io.Writer, msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(data) > maxRPCFrame {
		return fmt.Errorf("cluster: RPC frame exceeds %d bytes", maxRPCFrame)
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(data)))
	buffers := net.Buffers{header[:], data}
	_, err = buffers.WriteTo(w)
	return err
}
