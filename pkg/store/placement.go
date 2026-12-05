package store

import (
	"cmp"
	"context"
	"errors"
	"slices"
)

// Unknown may still hold an allocation (for example, after a failed power-off).
const (
	nodeActiveSQL     = `status NOT IN ('stopped', 'destroying', 'destroyed')`
	nodeAllocationSQL = `COALESCE(SUM(MAX(COALESCE(cpus, 1), 1)), 0),
		COALESCE(SUM(CASE WHEN memory_mb > 0 THEN memory_mb ELSE 1024 END), 0)`
	siblingSandboxSQL = `status NOT IN ('destroying', 'destroyed') AND
		CASE WHEN json_valid(net_policy) THEN json_extract(net_policy, '$.siblings') = 'allow' ELSE 0 END`
	originalMemberSQL = `(SELECT name FROM members WHERE role = 'member' ORDER BY joined_at, name LIMIT 1)`
)

// NodeLoad counts allocations held by both committed VMs and boots in progress.
type NodeLoad struct {
	VCPUs    float64
	MemoryMB int
}

func (l NodeLoad) fits(cpus float64, memory, vcpuBudget, memoryBudget int) bool {
	if memory <= 0 {
		memory = 1024
	}
	return max(cpus, 1) <= float64(vcpuBudget)-l.VCPUs && memory <= memoryBudget-l.MemoryMB
}

func (s *Store) NodeLoad(ctx context.Context) (map[string]NodeLoad, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT node, `+nodeAllocationSQL+` FROM sandboxes
		WHERE `+nodeActiveSQL+` GROUP BY node`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	loads := make(map[string]NodeLoad)
	for rows.Next() {
		var node string
		var load NodeLoad
		if err := rows.Scan(&node, &load.VCPUs, &load.MemoryMB); err != nil {
			return nil, err
		}
		loads[node] = load
	}
	return loads, rows.Err()
}

// OriginalMember is the owner of unstamped rows left by a pre-P3 installation.
func OriginalMember(members []Member) string {
	var original *Member
	for i := range members {
		m := &members[i]
		if m.Role == "member" && (original == nil || m.JoinedAt.Before(original.JoinedAt) ||
			(m.JoinedAt.Equal(original.JoinedAt) && m.Name < original.Name)) {
			original = m
		}
	}
	if original == nil {
		return ""
	}
	return original.Name
}

// SiblingSandboxNodes includes stopped and creating rows: both will join the
// same local network once running.
func (s *Store) SiblingSandboxNodes(ctx context.Context, userID string) ([]string, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT node FROM sandboxes
		WHERE created_by = ? AND `+siblingSandboxSQL, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var nodes []string
	for rows.Next() {
		var node string
		if err := rows.Scan(&node); err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	return nodes, rows.Err()
}

func (s *Store) PersistentVolumeNode(ctx context.Context, userID, name string) (string, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var node string
	err := s.db.QueryRowContext(ctx, `SELECT node FROM volumes_v2 WHERE user_id = ? AND name = ?`, userID, name).Scan(&node)
	return node, noRows(err, "volume %q not found", name)
}

// PlacementConstraints combines requirements by intersection. A nil set of
// ready copies or images is unrestricted; an empty non-nil set cannot run.
type PlacementConstraints struct {
	CPUs           float64
	MemoryMB       int
	SourceNode     string
	ReadyCopyNodes []string
	VolumeNodes    []string
	ImageNodes     []string
	SiblingNodes   []string
}

var ErrVolumesOnDifferentNodes = errors.New("requested volumes are on different nodes")

func Place(members []Member, load map[string]NodeLoad, c PlacementConstraints) ([]string, error) {
	var volumeNode string
	if len(c.VolumeNodes) > 0 {
		volumeNode = c.VolumeNodes[0]
		for _, node := range c.VolumeNodes[1:] {
			if node != volumeNode {
				return nil, ErrVolumesOnDifferentNodes
			}
		}
	}
	var siblingNode string
	if len(c.SiblingNodes) > 0 {
		siblingNode = c.SiblingNodes[0]
		for _, node := range c.SiblingNodes[1:] {
			if node != siblingNode {
				return nil, nil
			}
		}
	}
	type candidate struct {
		name        string
		cpuFraction float64
		freeMemory  int
	}
	var legacyOwner string
	if _, ok := load[""]; ok {
		legacyOwner = OriginalMember(members)
	}
	var eligible []candidate
	for _, m := range members {
		if m.Role != "member" || m.Cordoned || m.Down || m.Threads <= 0 ||
			(c.SourceNode != "" && m.Name != c.SourceNode) || (volumeNode != "" && m.Name != volumeNode) ||
			(siblingNode != "" && m.Name != siblingNode) ||
			(c.ReadyCopyNodes != nil && !slices.Contains(c.ReadyCopyNodes, m.Name)) ||
			(c.ImageNodes != nil && !slices.Contains(c.ImageNodes, m.Name)) {
			continue
		}
		used := load[m.Name]
		if m.Name == legacyOwner {
			used.VCPUs += load[""].VCPUs
			used.MemoryMB += load[""].MemoryMB
		}
		if used.fits(c.CPUs, c.MemoryMB, m.VCPUBudget, m.MemoryBudgetMB) {
			eligible = append(eligible, candidate{m.Name, used.VCPUs / float64(m.Threads), m.MemoryBudgetMB - used.MemoryMB})
		}
	}
	slices.SortFunc(eligible, func(a, b candidate) int {
		if n := cmp.Compare(a.cpuFraction, b.cpuFraction); n != 0 {
			return n
		}
		if n := cmp.Compare(b.freeMemory, a.freeMemory); n != 0 {
			return n
		}
		return cmp.Compare(a.name, b.name)
	})
	nodes := make([]string, len(eligible))
	for i, m := range eligible {
		nodes[i] = m.name
	}
	return nodes, nil
}
