package cluster

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

const (
	availabilityInterval = 500 * time.Millisecond
	readyContactWindow   = 5 * time.Second
	fenceContactWindow   = 10 * time.Second
	memberDownAfter      = 10 * time.Second
	readyLag             = 4
)

type healthObservation struct {
	initialized  bool
	canFailOver  bool
	lastLeader   time.Time
	leader       raft.ServerID
	term         uint64
	commitSample time.Time
	leaderCommit uint64
}

type nodeHealth struct {
	mu           sync.Mutex
	observation  healthObservation
	publicFenced atomic.Bool
}

func (n *Node) healthObservation() healthObservation {
	n.health.mu.Lock()
	defer n.health.mu.Unlock()
	return n.health.observation
}

// RunHealth keeps readiness probes local and cheap. Raft heartbeats prove
// contact, but do not advertise the leader's commit index; a bounded status
// RPC samples that index without adding a barrier entry to the log.
func (n *Node) RunHealth(ctx context.Context, st *store.Store) {
	ticker := time.NewTicker(availabilityInterval)
	defer ticker.Stop()
	view := healthObservation{}
	for ctx.Err() == nil && n.ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, peerStatusTimeout)
		n.observeHealth(attempt, st, &view)
		cancel()
		n.health.mu.Lock()
		n.health.observation = view
		n.health.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-n.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (n *Node) observeHealth(ctx context.Context, st *store.Store, view *healthObservation) {
	config := n.configuration()
	switch {
	case len(config.Servers) == 0:
		// A joiner without any configuration cannot safely serve stale data.
		view.canFailOver = true
	case len(config.Servers) == 1 && config.Servers[0].ID == n.id:
		view.canFailOver = false
	default:
		if members, err := st.ListMembers(ctx); err == nil {
			view.canFailOver = slices.ContainsFunc(members, func(m store.Member) bool {
				return m.Name != string(n.id) && m.Role == memberRole && !m.Cordoned && !m.Down &&
					slices.ContainsFunc(config.Servers, func(peer raft.Server) bool { return peer.ID == raft.ServerID(m.Name) })
			})
		} else if !view.initialized {
			view.canFailOver = true
		}
	}
	view.initialized = true
	now := time.Now()
	state, term := n.raft.State(), n.raft.CurrentTerm()
	_, leader := n.raft.LeaderWithID()
	if state == raft.Leader && leader == n.id && n.recentVotingQuorum(config, term, now) {
		view.lastLeader, view.commitSample = now, now
		view.leader, view.term, view.leaderCommit = leader, term, n.raft.CommitIndex()
		return
	}
	if state != raft.Follower || leader == "" || leader == n.id {
		return
	}
	// LastContact is also advanced on votes and stepdown. Neither is leader
	// contact, so keep the previous observation if Raft has no leader ID.
	contact := n.raft.LastContact()
	if contact.After(view.lastLeader) {
		view.lastLeader = contact
	}
	if now.Sub(contact) >= readyContactWindow {
		return
	}
	for _, peer := range config.Servers {
		if peer.ID == leader {
			res, err := n.exchange(ctx, peer.Address, rpcRequest{Op: opStatus})
			if err == nil && res.Leader && res.Term == term {
				view.leader, view.term, view.leaderCommit = leader, term, res.CommitIndex
				view.commitSample = now
			}
			return
		}
	}
}

func (n *Node) recentVotingQuorum(config raft.Configuration, term uint64, now time.Time) bool {
	var voters, contacted int
	for _, peer := range config.Servers {
		if peer.Suffrage != raft.Voter {
			continue
		}
		voters++
		if peer.ID == n.id || now.Sub(n.transport.contactInTerm(peer, term)) < readyContactWindow {
			contacted++
		}
	}
	return contacted > voters/2
}

func (n *Node) Healthy() bool {
	view := n.healthObservation()
	now := time.Now()
	if n.ctx.Err() != nil || now.Sub(view.lastLeader) >= readyContactWindow || now.Sub(view.commitSample) >= readyContactWindow {
		return false
	}
	_, leader := n.raft.LeaderWithID()
	if leader != view.leader || view.term != n.raft.CurrentTerm() {
		return false
	}
	through, _, _, err := n.fsm.progress()
	if err != nil {
		return false
	}
	applied, _, err := n.appliedThrough(through, n.raft.AppliedIndex())
	commit := max(view.leaderCommit, n.raft.CommitIndex())
	return err == nil && commit-min(commit, applied) <= readyLag
}

// ShouldFence is deliberately independent of readiness: lag is not lost
// contact, and closing the only serving member would prevent failover.
func (n *Node) ShouldFence() bool {
	return n.shouldFenceAt(time.Now())
}

func (n *Node) shouldFenceAt(now time.Time) bool {
	view := n.healthObservation()
	if !view.initialized {
		return len(n.configuration().Servers) == 0
	}
	return view.canFailOver && now.Sub(view.lastLeader) >= fenceContactWindow
}

// SetPublicFenced reports the TCP gate's state, not just Raft's recommendation.
func (n *Node) SetPublicFenced(fenced bool) {
	if n.health.publicFenced.Swap(fenced) != fenced {
		slog.Info("cluster.public_fence_changed", "node", n.id, "fenced", fenced)
	}
}

// RunMemberDown runs on all replicas; only the current leader publishes down
// transitions. Treat an unseen peer as new in each term, not instantly dead.
func (n *Node) RunMemberDown(ctx context.Context, st *store.Store) {
	n.runMemberDown(ctx, st, availabilityInterval, memberDownAfter)
}

// The new leader must use its own contact observations, never a mutation
// transparently forwarded by a leader that just stepped down.
type localProposalTerm struct{}

func (n *Node) runMemberDown(ctx context.Context, st *store.Store, interval, downAfter time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	unseen := make(map[raft.ServerID]time.Time)
	var term uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-n.ctx.Done():
			return
		case <-ticker.C:
		}
		if n.raft.State() != raft.Leader {
			continue
		}
		if current := n.raft.CurrentTerm(); term != current {
			clear(unseen)
			term = current
		}
		attempt, cancel := context.WithTimeout(ctx, peerStatusTimeout)
		n.markDownMembers(attempt, st, term, unseen, downAfter)
		cancel()
	}
}

func (n *Node) markDownMembers(ctx context.Context, st *store.Store, term uint64, unseen map[raft.ServerID]time.Time, downAfter time.Duration) {
	members, err := st.ListMembers(ctx)
	if err != nil {
		return
	}
	ctx = context.WithValue(ctx, localProposalTerm{}, term)
	for _, peer := range n.configuration().Servers {
		i := slices.IndexFunc(members, func(m store.Member) bool { return m.Name == string(peer.ID) })
		if i == -1 {
			continue
		}
		down := false
		if peer.ID != n.id {
			now := time.Now()
			contact := n.transport.contactInTerm(peer, term)
			if contact.IsZero() {
				if first, ok := unseen[peer.ID]; ok {
					contact = first
				} else {
					unseen[peer.ID] = now
					contact = now
				}
				// An already-down peer stays down until an actual heartbeat.
				down = members[i].Down
			} else {
				delete(unseen, peer.ID)
			}
			down = down || now.Sub(contact) >= downAfter
		}
		if down == members[i].Down {
			continue
		}
		if n.raft.State() != raft.Leader || n.raft.CurrentTerm() != term {
			return
		}
		if err := st.SetMemberDown(ctx, string(peer.ID), down); err != nil {
			slog.Debug("cluster.member_contact_update_failed", "node", peer.ID, "down", down, "error", err)
			continue
		}
		slog.Info("cluster.member_contact_changed", "node", peer.ID, "down", down)
	}
}
