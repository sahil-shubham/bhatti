package cluster

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/sahil-shubham/bhatti/pkg/store"
)

const (
	promotionInterval = time.Second
	promotionSoak     = 3 * time.Second
	promotionLag      = 4
	peerStatusTimeout = 500 * time.Millisecond
	voterSuffrage     = "voter"
	nonvoterSuffrage  = "nonvoter"
)

// HasRaftMember reports whether the node is in Raft's current configuration.
func (n *Node) HasRaftMember(name string) bool {
	return slices.ContainsFunc(n.configuration().Servers, func(peer raft.Server) bool { return string(peer.ID) == name })
}

func voterCount(state NodeState) int {
	voters := 0
	for _, peer := range state.Servers {
		if peer.Suffrage == voterSuffrage {
			voters++
		}
	}
	return voters
}

func pendingWitnesses(state NodeState, members []store.Member) int {
	pending := 0
	for _, m := range members {
		if m.Role == witnessRole && !slices.ContainsFunc(state.Servers, func(peer ServerState) bool {
			return peer.Name == m.Name && peer.Suffrage == voterSuffrage
		}) {
			pending++
		}
	}
	return pending
}

type peerProgress struct {
	index        uint64
	contact      time.Time
	ok           bool
	publicFenced *bool
}

func (n *Node) probePeer(ctx context.Context, peer ServerState) peerProgress {
	ctx, cancel := context.WithTimeout(ctx, peerStatusTimeout)
	defer cancel()
	res, err := n.exchange(ctx, raft.ServerAddress(peer.Advertise), rpcRequest{Op: opStatus})
	if err != nil {
		return peerProgress{contact: peer.LastContact}
	}
	return peerProgress{index: res.Index, contact: time.Now(), ok: true, publicFenced: res.PublicFenced}
}

// RunAutopromotion runs on every replica so a newly elected leader can pick
// up membership management without inheriting another term's observations.
func (n *Node) RunAutopromotion(ctx context.Context, st *store.Store) {
	ticker := time.NewTicker(promotionInterval)
	defer ticker.Stop()
	caughtUp := make(map[string]time.Time)
	var term uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-n.ctx.Done():
			return
		case <-ticker.C:
		}
		state := n.State()
		if !state.IsLeader || state.Term != term {
			clear(caughtUp)
			term = state.Term
		}
		if !state.IsLeader {
			continue
		}
		voters := voterCount(state)
		if voters >= n.maxVoters {
			clear(caughtUp)
			continue
		}
		members, err := st.ListMembers(ctx)
		if err != nil {
			continue
		}
		reserve := pendingWitnesses(state, members)
		// Witnesses first: they exist to complete a voter majority.
		var witnesses, ready []string
		for _, peer := range state.Servers {
			if peer.Suffrage != nonvoterSuffrage {
				delete(caughtUp, peer.Name)
				continue
			}
			i := slices.IndexFunc(members, func(m store.Member) bool { return m.Name == peer.Name })
			if i == -1 || members[i].Role == memberRole && voters+reserve >= n.maxVoters {
				delete(caughtUp, peer.Name)
				continue
			}
			progress := n.probePeer(ctx, peer)
			if !progress.ok || state.AppliedIndex-min(progress.index, state.AppliedIndex) > promotionLag {
				delete(caughtUp, peer.Name)
				continue
			}
			if members[i].Role == witnessRole {
				if progress.index >= state.AppliedIndex {
					witnesses = append(witnesses, peer.Name)
				}
				continue
			}
			now := time.Now()
			if since, ok := caughtUp[peer.Name]; !ok {
				caughtUp[peer.Name] = now
			} else if now.Sub(since) >= promotionSoak {
				ready = append(ready, peer.Name)
			}
		}
		ready = append(witnesses, ready...)
		// An even number of voters tolerates no more failures than one fewer and needs one more machine for every
		// write: two voters stop writing when either is down, where one voter only needs itself. So promote toward
		// the largest odd count the ready replicas can reach; a lone ready member stays a non-voting replica until a
		// witness or another member arrives. Promotions run one per tick, so 1→3 passes through 2 for one interval.
		target := min(voters+len(ready), n.maxVoters)
		if target%2 == 0 {
			target--
		}
		if voters >= target || n.raft.State() != raft.Leader || n.raft.CurrentTerm() != state.Term {
			continue
		}
		candidate := ready[0]
		attempt, cancel := context.WithTimeout(ctx, rpcTimeout)
		_, err = n.runLeader(attempt, rpcRequest{Op: opPromote, Name: candidate})
		cancel()
		if err != nil {
			slog.Debug("cluster.promotion_failed", "node", candidate, "error", err)
			continue
		}
		delete(caughtUp, candidate)
		slog.Info("cluster.member_promoted", "node", candidate)
	}
}

type MemberStatus struct {
	store.Member
	Suffrage     string    `json:"suffrage"`
	Leader       bool      `json:"leader"`
	AppliedIndex *uint64   `json:"applied_index"`
	Lag          *uint64   `json:"lag"`
	LastContact  time.Time `json:"last_contact,omitzero"`
	PublicFenced *bool     `json:"public_fenced,omitempty"`
}

// MemberStatuses combines the local Raft view with authenticated, bounded
// peer probes. A node we cannot contact has unknown progress, not index zero.
func (n *Node) MemberStatuses(ctx context.Context, st *store.Store) ([]MemberStatus, error) {
	members, err := st.ListMembers(ctx)
	if err != nil {
		return nil, err
	}
	state := n.State()
	statuses := make([]MemberStatus, 0, max(len(members), len(state.Servers)))
	progress := make([]peerProgress, len(state.Servers))
	var probes sync.WaitGroup
	for i, peer := range state.Servers {
		if peer.Name == state.Name {
			progress[i] = peerProgress{index: state.AppliedIndex, contact: time.Now(), ok: true}
			if n.role == memberRole {
				fenced := n.health.publicFenced.Load()
				progress[i].publicFenced = &fenced
			}
		} else {
			probes.Go(func() { progress[i] = n.probePeer(ctx, peer) })
		}
	}
	probes.Wait()
	var leader peerProgress
	for i, peer := range state.Servers {
		if peer.Name == state.Leader {
			leader = progress[i]
			break
		}
	}
	for i, peer := range state.Servers {
		m := store.Member{Name: peer.Name, Address: peer.Advertise}
		if j := slices.IndexFunc(members, func(m store.Member) bool { return m.Name == peer.Name }); j != -1 {
			m = members[j]
			m.Address = peer.Advertise
			members[j] = members[len(members)-1]
			members = members[:len(members)-1]
		}
		status := MemberStatus{
			Member: m, Suffrage: peer.Suffrage, Leader: peer.Name == state.Leader, LastContact: progress[i].contact,
		}
		status.PublicFenced = progress[i].publicFenced
		if progress[i].ok {
			status.AppliedIndex = &progress[i].index
			if leader.ok {
				lag := leader.index - min(leader.index, progress[i].index)
				status.Lag = &lag
			}
		}
		statuses = append(statuses, status)
	}
	for _, m := range members {
		statuses = append(statuses, MemberStatus{Member: m, Suffrage: "pending"})
	}
	slices.SortFunc(statuses, func(a, b MemberStatus) int { return strings.Compare(a.Name, b.Name) })
	return statuses, nil
}
