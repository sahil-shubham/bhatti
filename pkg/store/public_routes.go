package store

import (
	"context"
	"strings"
)

// PublicRouteChange identifies the affected alias or sandbox. With both empty,
// cached rules for any sandbox could have changed (for example on restore).
type PublicRouteChange struct {
	Alias, SandboxID string
}

// OnPublicRoutesChanged installs the route cache invalidator. It runs after
// commit on this replica and must not call back into the store.
func (s *Store) OnPublicRoutesChanged(fn func(PublicRouteChange)) {
	s.publicRoutesChanged.Store(&fn)
}

func (s *Store) notifyPublicRoutesChanged(typ string, args any) {
	fn := s.publicRoutesChanged.Load()
	if fn == nil {
		return
	}
	var change PublicRouteChange
	switch typ {
	case cmdCreatePublishRule:
		change.Alias = args.(publishRuleArgs).Alias
	case cmdDeletePublishRule:
		change.SandboxID = args.(deletePublishArgs).SandboxID
	case cmdDeletePublishRulesForSandbox, cmdDeleteSandboxByID:
		change.SandboxID = args.(string)
	case cmdDeleteSandbox:
		change.SandboxID = args.(ownedIDArgs).ID
	case cmdTombstoneSandbox:
		change.SandboxID = args.(sandboxTombstoneArgs).ID
	case cmdUpdateSandboxStatus:
		a := args.(sandboxStatusArgs)
		if a.Status != "destroyed" && a.Status != "destroying" {
			return
		}
		change.SandboxID = a.ID
	case cmdUpdateSandboxEngine:
		change.SandboxID = args.(sandboxEngineArgs).ID
	case cmdUpdateSandboxHasInit:
		change.SandboxID = args.(sandboxHasInitArgs).ID
	case cmdCreateSandbox, cmdReserveSandbox, cmdCommitSandbox, cmdReleaseSandbox,
		cmdStopSandbox, cmdStopSandboxUnexpected, cmdRenameSandbox, cmdUpdateSandboxKeepHot,
		cmdUpdateSandboxLabels, cmdSetShellToken, cmdClearShellToken, cmdClearRestartPending:
		// These never make a previously published route stale.
		return
	case cmdCleanupOrphanedPublishRules, cmdStampNode, cmdDeleteUser, cmdMigrate:
	default:
		if !strings.HasPrefix(typ, "sandbox.") && !strings.HasPrefix(typ, "publish.") {
			return
		}
	}
	(*fn)(change)
}

// MemberEndpoint returns the current address and down flag of an API-serving
// member. Older replicas can route existing resources before migrating.
func (s *Store) MemberEndpoint(ctx context.Context, node string) (address string, down bool, err error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	version, err := schemaVersion(ctx, s.db, len(migrations))
	if err != nil {
		return "", false, err
	}
	column := "0"
	if version >= placementSchemaVersion {
		column = "down"
	}
	err = s.db.QueryRowContext(ctx, `SELECT address, `+column+` FROM members WHERE name = ? AND role = 'member'`, node).Scan(&address, &down)
	return address, down, noRows(err, "member %q not found", node)
}

// HasOtherServingMember is the cheap check for routing requests whose target
// is in the body, so a single-member daemon doesn't inspect those twice.
func (s *Store) HasOtherServingMember(ctx context.Context, self string) (bool, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM members WHERE role = 'member' AND name != ?)`, self).Scan(&exists)
	return exists, err
}
