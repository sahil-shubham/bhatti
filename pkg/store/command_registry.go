package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

const commandV1 = 1
const commandV2 = 2
const commandV3 = 3

const (
	cmdCreateSandbox         = "sandbox.create"
	cmdUpdateSandboxStatus   = "sandbox.update_status"
	cmdUpdateSandboxEngine   = "sandbox.update_engine"
	cmdRenameSandbox         = "sandbox.rename"
	cmdUpdateSandboxHasInit  = "sandbox.update_has_init"
	cmdUpdateSandboxKeepHot  = "sandbox.update_keep_hot"
	cmdUpdateSandboxLabels   = "sandbox.update_labels"
	cmdStopSandbox           = "sandbox.stop"
	cmdStopSandboxUnexpected = "sandbox.stop_unexpected"
	cmdClearRestartPending   = "sandbox.clear_restart_pending"
	cmdDeleteSandbox         = "sandbox.delete"
	cmdDeleteSandboxByID     = "sandbox.delete_by_id"
	cmdSetShellToken         = "sandbox.set_shell_token"
	cmdClearShellToken       = "sandbox.clear_shell_token"
	cmdReserveSandbox        = "sandbox.reserve"
	cmdCommitSandbox         = "sandbox.commit"
	cmdReleaseSandbox        = "sandbox.release"

	cmdCreatePublishRule            = "publish.create"
	cmdDeletePublishRule            = "publish.delete"
	cmdDeletePublishRulesForSandbox = "publish.delete_for_sandbox"
	cmdCleanupOrphanedPublishRules  = "publish.cleanup_orphaned"

	cmdCreateVolume                         = "volume.legacy_create"
	cmdDeleteVolume                         = "volume.legacy_delete"
	cmdAttachVolume                         = "volume.legacy_attach"
	cmdDetachVolumes                        = "volume.legacy_detach_for_sandbox"
	cmdCreatePersistentVolume               = "volume.create"
	cmdDeletePersistentVolume               = "volume.delete"
	cmdAttachPersistentVolume               = "volume.attach"
	cmdDetachPersistentVolume               = "volume.detach"
	cmdDetachAllPersistentVolumesForSandbox = "volume.detach_for_sandbox"
	cmdDetachOrphanedPersistentVolumes      = "volume.detach_orphaned"
	cmdUpdatePersistentVolumeSize           = "volume.update_size"
	cmdUpdatePersistentVolumeStatus         = "volume.update_status"
	cmdCreateVolumeBackup                   = "volume.create_backup"
	cmdDeleteVolumeBackup                   = "volume.delete_backup"

	cmdCreateSnapshot = "snapshot.create"
	cmdDeleteSnapshot = "snapshot.delete"

	cmdCreateUser           = "user.create"
	cmdDeleteUser           = "user.delete"
	cmdCreateUserWithSubnet = "user.create_with_subnet"
	cmdRotateUserKey        = "user.rotate_key"
	cmdUpdateUserLimits     = "user.update_limits"

	cmdSetSecret    = "secret.set"
	cmdDeleteSecret = "secret.delete"

	cmdCreateSecretGrant           = "grant.create"
	cmdRevokeSecretGrant           = "grant.revoke"
	cmdDeleteSandboxSecretGrants   = "grant.delete_for_sandbox"
	cmdDeleteSecretGrantsForSecret = "grant.delete_for_secret"

	cmdPutSandboxCA    = "sandbox_ca.put"
	cmdDeleteSandboxCA = "sandbox_ca.delete"

	cmdCreateImage     = "image.create"
	cmdDeleteImage     = "image.delete"
	cmdDeleteImageByID = "image.delete_by_id"
	cmdShareImage      = "image.share"
	cmdUnshareImage    = "image.unshare"

	cmdCreateTemplate = "template.create"
	cmdDeleteTemplate = "template.delete"

	cmdCreateTask         = "task.create"
	cmdUpdateTaskProgress = "task.update_progress"
	cmdCompleteTask       = "task.complete"
	cmdFailTask           = "task.fail"
	cmdCleanupOldTasks    = "task.cleanup_old"

	cmdInsertEvents   = "event.insert"
	cmdPurgeOldEvents = "event.purge_old"

	cmdUpsertMember     = "member.upsert"
	cmdEnrollMember     = "member.enroll"
	cmdSetMemberCordon  = "member.cordon"
	cmdRemoveMember     = "member.remove"
	cmdCreateJoinToken  = "join_token.create"
	cmdConsumeJoinToken = "join_token.consume"
	cmdStampNode        = "node.stamp"

	cmdMigrate = "store.migrate"

	cmdTombstoneSandbox = "sandbox.tombstone"
)

type commandKey struct {
	typ     string
	version int
}

type commandHandler struct {
	run    func(context.Context, *sql.Tx, CommandHeader, any) (any, error)
	decode func(json.RawMessage) (any, error)
	assign func(dst, value any)
}

type noResult struct{}

// The apply signature fixes the argument and result types of a version. Local
// mode passes those types directly, without a JSON round trip.
func withResult[A, R any](apply func(context.Context, *sql.Tx, CommandHeader, A) (R, error)) commandHandler {
	return commandHandler{
		run: func(ctx context.Context, tx *sql.Tx, hdr CommandHeader, args any) (any, error) {
			return apply(WithTime(ctx, hdr.Time), tx, hdr, args.(A))
		},
		decode: func(raw json.RawMessage) (any, error) {
			if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
				return nil, errors.New("missing arguments")
			}
			var args A
			if err := json.Unmarshal(raw, &args); err != nil {
				return nil, err
			}
			return args, nil
		},
		assign: func(dst, value any) { *dst.(*R) = value.(R) },
	}
}

func mutation[A any](apply func(context.Context, *sql.Tx, CommandHeader, A) error) commandHandler {
	return withResult(func(ctx context.Context, tx *sql.Tx, hdr CommandHeader, a A) (noResult, error) {
		return noResult{}, apply(ctx, tx, hdr, a)
	})
}

// Append new versions rather than changing an existing command's wire shape.
var commandRegistry = map[commandKey]commandHandler{
	{cmdCreateSandbox, commandV1}:         mutation(applyCreateSandbox),
	{cmdUpdateSandboxStatus, commandV1}:   mutation(applyUpdateSandboxStatus),
	{cmdUpdateSandboxEngine, commandV1}:   mutation(applyUpdateSandboxEngine),
	{cmdRenameSandbox, commandV1}:         mutation(applyRenameSandbox),
	{cmdUpdateSandboxHasInit, commandV1}:  mutation(applyUpdateSandboxHasInit),
	{cmdUpdateSandboxKeepHot, commandV1}:  mutation(applyUpdateSandboxKeepHot),
	{cmdUpdateSandboxLabels, commandV1}:   mutation(applyUpdateSandboxLabels),
	{cmdStopSandbox, commandV1}:           mutation(applyStopSandbox),
	{cmdStopSandboxUnexpected, commandV1}: mutation(applyStopSandboxUnexpected),
	{cmdClearRestartPending, commandV1}:   mutation(applyClearRestartPending),
	{cmdDeleteSandbox, commandV1}:         mutation(applyDeleteSandbox),
	{cmdDeleteSandboxByID, commandV1}:     mutation(applyDeleteSandboxByID),
	{cmdSetShellToken, commandV1}:         mutation(applySetShellToken),
	{cmdClearShellToken, commandV1}:       mutation(applyClearShellToken),
	{cmdReserveSandbox, commandV1}:        mutation(applyReserveSandbox),
	{cmdCommitSandbox, commandV1}:         withResult(applyCommitSandbox),
	{cmdReleaseSandbox, commandV1}:        mutation(applyReleaseSandbox),

	{cmdCreatePublishRule, commandV1}:            mutation(applyCreatePublishRule),
	{cmdDeletePublishRule, commandV1}:            mutation(applyDeletePublishRule),
	{cmdDeletePublishRulesForSandbox, commandV1}: withResult(applyDeletePublishRulesForSandbox),
	{cmdCleanupOrphanedPublishRules, commandV1}:  withResult(applyCleanupOrphanedPublishRules),

	{cmdCreateVolume, commandV1}:                         mutation(applyCreateVolume),
	{cmdDeleteVolume, commandV1}:                         mutation(applyDeleteVolume),
	{cmdAttachVolume, commandV1}:                         mutation(applyAttachVolume),
	{cmdDetachVolumes, commandV1}:                        mutation(applyDetachVolumes),
	{cmdCreatePersistentVolume, commandV1}:               mutation(applyCreatePersistentVolume),
	{cmdDeletePersistentVolume, commandV1}:               mutation(applyDeletePersistentVolume),
	{cmdAttachPersistentVolume, commandV1}:               mutation(applyAttachPersistentVolume),
	{cmdDetachPersistentVolume, commandV1}:               mutation(applyDetachPersistentVolume),
	{cmdDetachAllPersistentVolumesForSandbox, commandV1}: mutation(applyDetachAllPersistentVolumesForSandbox),
	{cmdDetachOrphanedPersistentVolumes, commandV1}:      withResult(applyDetachOrphanedPersistentVolumes),
	{cmdUpdatePersistentVolumeSize, commandV1}:           mutation(applyUpdatePersistentVolumeSize),
	{cmdUpdatePersistentVolumeStatus, commandV1}:         mutation(applyUpdatePersistentVolumeStatus),
	{cmdCreateVolumeBackup, commandV1}:                   mutation(applyCreateVolumeBackup),
	{cmdDeleteVolumeBackup, commandV1}:                   mutation(applyDeleteVolumeBackup),

	{cmdCreateSnapshot, commandV1}: mutation(applyCreateSnapshot),
	{cmdDeleteSnapshot, commandV1}: mutation(applyDeleteSnapshot),

	{cmdCreateUser, commandV1}:           mutation(applyCreateUser),
	{cmdDeleteUser, commandV1}:           mutation(applyDeleteUser),
	{cmdCreateUserWithSubnet, commandV1}: withResult(applyCreateUserWithSubnet),
	{cmdRotateUserKey, commandV1}:        mutation(applyRotateUserKey),
	{cmdUpdateUserLimits, commandV1}:     withResult(applyUpdateUserLimits),

	{cmdSetSecret, commandV1}:    mutation(applySetSecret),
	{cmdDeleteSecret, commandV1}: mutation(applyDeleteSecret),

	{cmdCreateSecretGrant, commandV1}:           mutation(applyCreateSecretGrant),
	{cmdRevokeSecretGrant, commandV1}:           mutation(applyRevokeSecretGrant),
	{cmdDeleteSandboxSecretGrants, commandV1}:   mutation(applyDeleteSandboxSecretGrants),
	{cmdDeleteSecretGrantsForSecret, commandV1}: mutation(applyDeleteSecretGrantsForSecret),

	{cmdPutSandboxCA, commandV1}:    mutation(applyPutSandboxCA),
	{cmdDeleteSandboxCA, commandV1}: mutation(applyDeleteSandboxCA),

	{cmdCreateImage, commandV1}:     mutation(applyCreateImage),
	{cmdDeleteImage, commandV1}:     mutation(applyDeleteImage),
	{cmdDeleteImageByID, commandV1}: mutation(applyDeleteImageByID),
	{cmdShareImage, commandV1}:      mutation(applyShareImage),
	{cmdUnshareImage, commandV1}:    mutation(applyUnshareImage),

	{cmdCreateTemplate, commandV1}: mutation(applyCreateTemplate),
	{cmdDeleteTemplate, commandV1}: mutation(applyDeleteTemplate),

	{cmdCreateTask, commandV1}:         mutation(applyCreateTask),
	{cmdUpdateTaskProgress, commandV1}: mutation(applyUpdateTaskProgress),
	{cmdCompleteTask, commandV1}:       mutation(applyCompleteTask),
	{cmdFailTask, commandV1}:           mutation(applyFailTask),
	{cmdCleanupOldTasks, commandV1}:    withResult(applyCleanupOldTasks),

	{cmdInsertEvents, commandV1}:   mutation(applyInsertEvents),
	{cmdPurgeOldEvents, commandV1}: withResult(applyPurgeOldEvents),

	{cmdUpsertMember, commandV1}:     mutation(applyUpsertMember),
	{cmdEnrollMember, commandV1}:     mutation(applyEnrollMember),
	{cmdSetMemberCordon, commandV1}:  mutation(applySetMemberCordoned),
	{cmdRemoveMember, commandV1}:     mutation(applyRemoveMember),
	{cmdCreateJoinToken, commandV1}:  mutation(applyCreateJoinToken),
	{cmdConsumeJoinToken, commandV1}: withResult(applyConsumeJoinToken),
	{cmdStampNode, commandV1}:        mutation(applyStampNode),

	{cmdMigrate, commandV1}: mutation(applyMigration),

	{cmdCreateSnapshot, commandV2}:             mutation(applyCreateSnapshotWithCopy),
	{cmdRegisterSnapshotCopy, commandV1}:       mutation(applyRegisterSnapshotCopy),
	{cmdBeginSnapshotCopy, commandV1}:          withResult(applyBeginSnapshotCopy),
	{cmdFinishSnapshotCopy, commandV1}:         mutation(applyFinishSnapshotCopy),
	{cmdTombstoneSnapshot, commandV1}:          mutation(applyTombstoneSnapshot),
	{cmdFinishSnapshotCopyDeletion, commandV1}: mutation(applyFinishSnapshotCopyDeletion),

	{cmdSetMemberCapacity, commandV1}:      mutation(applySetMemberCapacity),
	{cmdSetMemberDown, commandV1}:          mutation(applySetMemberDown),
	{cmdReserveSandbox, commandV2}:         mutation(applyReservePlacedSandbox),
	{cmdReserveSandbox, commandV3}:         withResult(applyReserveWithPlacement),
	{cmdExpireReservations, commandV1}:     mutation(applyExpireReservations),
	{cmdCreateImage, commandV2}:            mutation(applyCreateOwnedImage),
	{cmdStampNode, commandV2}:              mutation(applyStampNodeWithAssets),
	{cmdAttachPersistentVolume, commandV2}: mutation(applyAttachPlacedVolume),

	{cmdTombstoneSandbox, commandV1}:           mutation(applyTombstoneSandbox),
	{cmdDeletePersistentVolume, commandV2}:     mutation(applyDeletePersistentVolumeByID),
	{cmdUpdatePersistentVolumeSize, commandV2}: mutation(applyUpdatePersistentVolumeSizeByID),
}

// MaxCommandVersions returns the highest supported version of each command.
func (s *Store) MaxCommandVersions() map[string]int {
	versions := make(map[string]int, len(commandRegistry))
	for c := range commandRegistry {
		versions[c.typ] = max(versions[c.typ], c.version)
	}
	return versions
}

func unknownCommand(typ string, version int) error {
	return fmt.Errorf("store: unsupported command %q version %d", typ, version)
}

type ownedNameArgs struct{ UserID, Name string }
type ownedIDArgs struct{ UserID, ID string }
