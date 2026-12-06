package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Command is one versioned mutation in the replicated log.
type Command struct {
	Type    string          `json:"t"`
	Version int             `json:"v"`
	Header  CommandHeader   `json:"h"`
	Args    json.RawMessage `json:"a"`
}

type CommandHeader struct {
	Index    uint64    `json:"i"`
	Time     time.Time `json:"ts"`
	Proposer string    `json:"p"`
}

type CommandResult struct {
	Value json.RawMessage `json:"r,omitempty"`
	Err   *WireError      `json:"e,omitempty"`
}

type WireError struct {
	Kind   string          `json:"k"`
	Msg    string          `json:"m"`
	Detail json.RawMessage `json:"d,omitempty"` // typed admission errors carry more than their text
}

// Replicator proposes a command and waits for the proposing replica to apply
// it before returning the encoded result.
type Replicator interface {
	Propose(ctx context.Context, data []byte) ([]byte, error)
}

// SetReplicator switches subsequent mutations to r. A nil r uses local apply.
func (s *Store) SetReplicator(r Replicator) {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	s.replicator = r
}

// SetProposer sets the configured node name recorded on subsequent commands.
func (s *Store) SetProposer(name string) {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	s.proposer = name
}

// SetCommandGate controls which versions may be proposed. A nil gate allows all
// commands. The gate may read the store and must support concurrent calls.
func (s *Store) SetCommandGate(gate func(typ string, version int) error) {
	if gate == nil {
		s.commandGate.Store(nil)
		return
	}
	s.commandGate.Store(&gate)
}

func (s *Store) commandForProposal(key commandKey) (commandHandler, error) {
	handler, ok := commandRegistry[key]
	if !ok {
		return commandHandler{}, unknownCommand(key.typ, key.version)
	}
	// The gate may consult membership on this replica; don't hold dbMu while
	// calling it. Once a command is committed, apply must never recheck it.
	if gate := s.commandGate.Load(); gate != nil {
		if err := (*gate)(key.typ, key.version); err != nil {
			return commandHandler{}, &ClusterUpgradePending{Type: key.typ, Version: key.version, Cause: err}
		}
	}
	return handler, nil
}

func (s *Store) propose(ctx context.Context, typ string, version int, args, ret any) error {
	key := commandKey{typ, version}
	handler, err := s.commandForProposal(key)
	if err != nil {
		return err
	}
	return s.proposeAllowed(ctx, key, handler, args, ret)
}

func (s *Store) proposeAllowed(ctx context.Context, key commandKey, handler commandHandler, args, ret any) error {
	typ, version := key.typ, key.version
	s.dbMu.RLock()
	if s.closed {
		s.dbMu.RUnlock()
		return errors.New("store: database is closed")
	}
	hdr := CommandHeader{Time: now(ctx), Proposer: s.proposer}
	r := s.replicator
	if r == nil {
		defer s.dbMu.RUnlock()
		value, err := applyLocal(ctx, s.db, hdr, handler, args)
		if err == nil {
			s.notifyPublicRoutesChanged(typ, args)
			if ret != nil {
				handler.assign(ret, value)
			}
		}
		return err
	}
	// Propose can call back into ApplyCommand. In particular, a queued
	// restore may be waiting for the write side of dbMu.
	s.dbMu.RUnlock()

	payload, err := json.Marshal(args)
	if err != nil {
		return fmt.Errorf("store: encode %s arguments: %w", typ, err)
	}
	data, err := json.Marshal(Command{Type: typ, Version: version, Header: hdr, Args: payload})
	if err != nil {
		return fmt.Errorf("store: encode %s command: %w", typ, err)
	}
	response, err := r.Propose(ctx, data)
	if err != nil {
		return err
	}
	var result CommandResult
	if err := json.Unmarshal(response, &result); err != nil {
		return fmt.Errorf("store: decode %s result: %w", typ, err)
	}
	if result.Err != nil {
		return result.Err.toError()
	}
	if ret != nil && len(result.Value) != 0 {
		if err := json.Unmarshal(result.Value, ret); err != nil {
			return fmt.Errorf("store: decode %s result value: %w", typ, err)
		}
	}
	return nil
}

func applyLocal(ctx context.Context, db *sql.DB, hdr CommandHeader, handler commandHandler, args any) (any, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	value, err := handler.run(ctx, tx, hdr, args)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return value, nil
}

// Explicit timestamps historically used the SQLite driver's time.Time.String
// encoding. Capture that text before JSON can change its zone abbreviation.
func commandSQLiteTime(t time.Time) string { return t.String() }

var wireSentinels = [...]struct {
	kind string
	err  error
}{
	{"not_found", ErrNotFound},
	{"conflict", ErrConflict},
	{"in_use", ErrInUse},
	{"volume_attached", ErrVolumeAttached},
	{"volume_wrong_node", ErrVolumeWrongNode},
	{"schema_newer", errSchemaNewer},
}

func toWireError(err error) *WireError {
	if err == nil {
		return nil
	}
	w := &WireError{Kind: "internal", Msg: err.Error()}
	var name *SandboxNameConflict
	var quota *SandboxQuotaExceeded
	var capacity *SandboxCapacityUnavailable
	switch {
	case errors.As(err, &name):
		w.Kind = "sandbox_name_conflict"
		w.Detail, _ = json.Marshal(name)
	case errors.As(err, &quota):
		w.Kind = "sandbox_quota_exceeded"
		w.Detail, _ = json.Marshal(quota)
	case errors.As(err, &capacity):
		w.Kind = "sandbox_capacity_unavailable"
	default:
		for _, s := range wireSentinels {
			if errors.Is(err, s.err) {
				w.Kind = s.kind
				break
			}
		}
	}
	return w
}

func (w *WireError) toError() error {
	var kind error
	switch w.Kind {
	case "sandbox_name_conflict":
		var conflict SandboxNameConflict
		if json.Unmarshal(w.Detail, &conflict) == nil {
			kind = &conflict
		} else {
			kind = ErrConflict
		}
	case "sandbox_quota_exceeded":
		var quota SandboxQuotaExceeded
		if json.Unmarshal(w.Detail, &quota) == nil {
			kind = &quota
		}
	case "sandbox_capacity_unavailable":
		kind = &SandboxCapacityUnavailable{}
	default:
		for _, s := range wireSentinels {
			if s.kind == w.Kind {
				kind = s.err
				break
			}
		}
	}
	if kind == nil {
		return errors.New(w.Msg)
	}
	if w.Msg == kind.Error() {
		return kind
	}
	return &kindError{kind: kind, msg: w.Msg}
}
