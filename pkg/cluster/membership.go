package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/hashicorp/raft"
)

func (n *Node) AddMember(ctx context.Context, name, addr string, voter bool) error {
	_, err := n.route(ctx, rpcRequest{Op: opAdd, Name: name, Addr: addr, Voter: voter})
	return err
}

func (n *Node) Promote(ctx context.Context, name string) error {
	_, err := n.route(ctx, rpcRequest{Op: opPromote, Name: name})
	return err
}

func (n *Node) Remove(ctx context.Context, name string) error {
	_, err := n.route(ctx, rpcRequest{Op: opRemove, Name: name})
	return err
}

// TransferLeadership hands leadership to the named voter. An empty name
// selects the best caught-up reachable member voter.
func (n *Node) TransferLeadership(ctx context.Context, to string) error {
	_, err := n.route(ctx, rpcRequest{Op: opTransfer, Name: to})
	return err
}

func (n *Node) changeMembership(ctx context.Context, req rpcRequest) error {
	n.membershipMu.Lock()
	defer n.membershipMu.Unlock()
	if err := n.checkContext(ctx); err != nil {
		return err
	}
	if n.raft.State() != raft.Leader {
		return raft.ErrNotLeader
	}
	if req.Op != opTransfer && req.Name == "" {
		return errors.New("cluster: member name is required")
	}
	if req.Op == opAdd && req.Addr == "" {
		return errors.New("cluster: member advertise address is required")
	}

	// Pair the voter count with a configuration index so a leadership or
	// membership change between reading it and proposing can't overfill it.
	var previous uint64
	if req.Op != opTransfer {
		var err error
		previous, err = n.waitConfiguration(ctx)
		if err != nil {
			return err
		}
	}
	cfg := n.configuration()
	id := raft.ServerID(req.Name)
	var target raft.Server
	voters := 0
	for _, server := range cfg.Servers {
		if server.ID == id {
			target = server
		}
		if server.Suffrage == raft.Voter {
			voters++
		}
	}
	if (req.Op == opAdd && req.Voter || req.Op == opPromote) &&
		(target.ID == "" || target.Suffrage != raft.Voter) && voters >= n.maxVoters {
		return fmt.Errorf("%w (%d)", ErrVoterLimit, n.maxVoters)
	}

	timeout := enqueueTimeout(ctx)
	switch req.Op {
	case opAdd:
		addr := raft.ServerAddress(req.Addr)
		if req.Voter {
			return n.raft.AddVoter(id, addr, previous, timeout).Error()
		}
		return n.raft.AddNonvoter(id, addr, previous, timeout).Error()
	case opPromote:
		if target.ID == "" {
			return fmt.Errorf("cluster: member %q not found", req.Name)
		}
		if target.Suffrage == raft.Voter {
			return nil
		}
		return n.raft.AddVoter(id, target.Address, previous, timeout).Error()
	case opRemove:
		if target.ID == "" {
			return nil
		}
		return n.raft.RemoveServer(id, previous, timeout).Error()
	case opTransfer:
		if req.Name == "" {
			var err error
			target, err = n.bestVoter(ctx, cfg)
			if err != nil {
				return err
			}
		}
		if target.ID == "" || target.Suffrage != raft.Voter {
			return fmt.Errorf("cluster: %q is not a voter", req.Name)
		}
		if err := n.checkContext(ctx); err != nil {
			return err
		}
		return n.raft.LeadershipTransferToServer(target.ID, target.Address).Error()
	default:
		panic("not a membership operation")
	}
}

func (n *Node) waitConfiguration(ctx context.Context) (uint64, error) {
	for {
		_, index, changed, err := n.fsm.progress()
		if err != nil || index != 0 {
			return index, err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-n.ctx.Done():
			return 0, n.stopped()
		}
	}
}

func (n *Node) bestVoter(ctx context.Context, cfg raft.Configuration) (raft.Server, error) {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	type candidate struct {
		server raft.Server
		index  uint64
		member bool
	}
	results := make(chan candidate, len(cfg.Servers))
	pending := 0
	for _, server := range cfg.Servers {
		if server.ID == n.id || server.Suffrage != raft.Voter {
			continue
		}
		pending++
		go func() {
			resp, err := n.exchange(ctx, server.Address, rpcRequest{Op: opStatus})
			results <- candidate{server: server, index: resp.Index, member: err == nil && resp.Role == memberRole}
		}()
	}
	var best candidate
	for range pending {
		r := <-results
		if r.member && (!best.member || r.index > best.index || (r.index == best.index && r.server.ID < best.server.ID)) {
			best = r
		}
	}
	if !best.member {
		return raft.Server{}, fmt.Errorf("%w: no reachable member voter", ErrNoQuorum)
	}
	return best.server, nil
}

func (n *Node) yieldLeadership() {
	const initialBackoff = 50 * time.Millisecond
	backoff := initialBackoff
	for n.ctx.Err() == nil {
		if n.raft.State() != raft.Leader {
			select {
			case <-n.ctx.Done():
				return
			case <-n.raft.LeaderCh():
			}
			backoff = initialBackoff
			continue
		}
		ctx, cancel := context.WithTimeout(n.ctx, rpcTimeout)
		_, err := n.runLeader(ctx, rpcRequest{Op: opTransfer})
		cancel()
		if n.raft.State() != raft.Leader || n.ctx.Err() != nil {
			if err == nil {
				_, to := n.raft.LeaderWithID()
				slog.Info("cluster.witness_handoff", "node", n.id, "to", string(to))
			}
			continue
		}
		if err != nil {
			slog.Debug("cluster.witness_transfer_retry", "node", n.id, "error", err)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-n.ctx.Done():
		case <-n.raft.LeaderCh():
		case <-timer.C:
		}
		timer.Stop()
		backoff = min(2*backoff, time.Second)
	}
}
