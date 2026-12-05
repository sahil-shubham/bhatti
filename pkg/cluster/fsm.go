package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/hashicorp/raft"
	boltdb "github.com/hashicorp/raft-boltdb/v2"
)

var seededKey = []byte("bhatti.seeded")

const (
	seedInstalled uint64 = 1
	seedPending   uint64 = 2
)

type replicaFSM struct {
	sm     StateMachine
	stable raft.StableStore
	dir    string

	// Only the Raft FSM goroutine touches these after openFSM returns.
	command uint64 // highest durable store command
	lastLog uint64 // latest command/configuration delivered by Raft

	mu          sync.Mutex
	through     uint64 // fully applied prefix, including Raft's metadata entries
	configIndex uint64
	changed     chan struct{}
	failed      chan struct{}
	err         error
}

func newReplicaFSM(sm StateMachine, dir string, stable raft.StableStore) (*replicaFSM, error) {
	applied, err := sm.AppliedIndex(context.Background())
	if err != nil {
		return nil, fmt.Errorf("read state machine applied index: %w", err)
	}
	return &replicaFSM{
		sm: sm, stable: stable, dir: dir, command: applied, through: applied,
		changed: make(chan struct{}), failed: make(chan struct{}),
	}, nil
}

func openFSM(sm StateMachine, dir string, stable raft.StableStore, snapshots raft.SnapshotStore) (*replicaFSM, error) {
	f, err := newReplicaFSM(sm, dir, stable)
	if err != nil {
		return nil, err
	}
	list, err := snapshots.List()
	if err != nil {
		return nil, fmt.Errorf("list raft snapshots: %w", err)
	}
	if len(list) == 0 {
		return f, nil
	}
	snap, source, err := snapshots.Open(list[0].ID)
	if err != nil {
		return nil, fmt.Errorf("open raft snapshot: %w", err)
	}
	defer source.Close()
	// Raft durably saves an incoming snapshot before installing it. Only
	// restore at startup when the durable replica is missing that state.
	if err := f.restore(source); err != nil {
		return nil, fmt.Errorf("recover raft snapshot: %w", err)
	}
	f.through = max(f.through, snap.Index)
	return f, nil
}

func (f *replicaFSM) Apply(log *raft.Log) any {
	if _, _, _, err := f.progress(); err != nil {
		return err
	}
	ctx := context.Background() // a committed command is independent of its caller
	result := f.sm.ApplyCommand(ctx, log.Index, log.Data)
	if log.Index > f.command {
		index, err := f.sm.AppliedIndex(ctx)
		if err != nil {
			return f.fail(fmt.Errorf("read applied index after command %d: %w", log.Index, err))
		}
		if index != log.Index {
			return f.fail(fmt.Errorf("cluster: command %d did not advance durable applied index (got %d)", log.Index, index))
		}
		f.command = index
	}
	f.lastLog = log.Index
	f.advance(log.Index, 0)
	return result
}

func (f *replicaFSM) StoreConfiguration(index uint64, _ raft.Configuration) {
	f.lastLog = index
	f.advance(index, index)
}

func (f *replicaFSM) Snapshot() (raft.FSMSnapshot, error) {
	_, configIndex, _, err := f.progress()
	if err != nil {
		return nil, err
	}
	// On restart, Raft may replay older entries into an already-ahead store.
	// A snapshot must not claim SQLite contents from beyond its log index.
	if f.command > f.lastLog {
		return nil, raft.ErrNothingNewToSnapshot
	}
	file, err := os.CreateTemp(f.dir, ".state-snapshot-*")
	if err != nil {
		return nil, err
	}
	// Stage the consistent state before returning to Raft so that Persist can
	// stream it off the apply goroutine. An unlinked file survives only while
	// this process owns its handle.
	if err := os.Remove(file.Name()); err != nil {
		_ = file.Close()
		return nil, err
	}
	var header [28]byte
	copy(header[:4], "BHF1")
	binary.BigEndian.PutUint64(header[4:12], f.lastLog)
	binary.BigEndian.PutUint64(header[12:20], f.command)
	binary.BigEndian.PutUint64(header[20:28], configIndex)
	if _, err := file.Write(header[:]); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := f.sm.WriteSnapshot(context.Background(), file); err != nil {
		_ = file.Close()
		return nil, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, err
	}
	return &fsmSnapshot{file: file}, nil
}

func (f *replicaFSM) Restore(source io.ReadCloser) error {
	defer source.Close()
	return f.restore(source)
}

func (f *replicaFSM) restore(source io.Reader) error {
	var header [28]byte
	if _, err := io.ReadFull(source, header[:]); err != nil {
		return fmt.Errorf("read state snapshot header: %w", err)
	}
	if string(header[:4]) != "BHF1" {
		return errors.New("cluster: unsupported state snapshot format")
	}
	through := binary.BigEndian.Uint64(header[4:12])
	command := binary.BigEndian.Uint64(header[12:20])
	configIndex := binary.BigEndian.Uint64(header[20:28])
	if command > through || configIndex > through {
		return errors.New("cluster: inconsistent state snapshot indexes")
	}
	missingSeed := false
	if command == 0 && f.command == 0 {
		seeded, err := readStableUint(f.stable, seededKey)
		if err != nil {
			return err
		}
		missingSeed = seeded == 0
	}
	if command > f.command || missingSeed {
		ctx := context.Background()
		if err := f.sm.RestoreSnapshot(ctx, source); err != nil {
			return err
		}
		applied, err := f.sm.AppliedIndex(ctx)
		if err != nil {
			return fmt.Errorf("read restored applied index: %w", err)
		}
		if applied != command {
			return fmt.Errorf("cluster: snapshot restored applied index %d, expected %d", applied, command)
		}
		f.command = command
		if missingSeed {
			// An imported base snapshot can contain data but no command index.
			if err := f.stable.SetUint64(seededKey, seedInstalled); err != nil {
				return fmt.Errorf("record installed state seed: %w", err)
			}
		}
	}
	f.lastLog = through
	f.advance(through, configIndex)
	return nil
}

func readStableUint(stable raft.StableStore, key []byte) (uint64, error) {
	v, err := stable.GetUint64(key)
	if errors.Is(err, boltdb.ErrKeyNotFound) {
		return 0, nil
	}
	return v, err
}

func (f *replicaFSM) progress() (through, configIndex uint64, changed <-chan struct{}, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.through, f.configIndex, f.changed, f.err
}

func (f *replicaFSM) advance(index, configIndex uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err == nil && (index > f.through || configIndex > f.configIndex) {
		f.through = max(f.through, index)
		f.configIndex = max(f.configIndex, configIndex)
		close(f.changed)
		f.changed = make(chan struct{})
	}
}

func (f *replicaFSM) fail(err error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
	close(f.failed)
	close(f.changed)
	return err
}

type fsmSnapshot struct{ file *os.File }

func (s *fsmSnapshot) Persist(sink raft.SnapshotSink) error {
	if _, err := io.Copy(sink, s.file); err != nil {
		_ = sink.Cancel()
		return err
	}
	return sink.Close()
}

func (s *fsmSnapshot) Release() { _ = s.file.Close() }
