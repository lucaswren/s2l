package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/lucaswren/s2l/internal/model"
	"github.com/lucaswren/s2l/internal/validation"
)

// Store 线程安全的 JSON 持久化存储
type Store struct {
	listMu          sync.Mutex
	backupIndex     map[string]verifiedBackup
	validatedBackup string // last successfully checked stopped-state checksum, protected by mu
	path            string
	mu              sync.RWMutex
	state           model.AppState
	staging         bool
	nodeIndex       map[string]int // private import copy only
	recoveryNotice  string
	missingPrimary  bool
	now             func() time.Time   // optional deterministic clock for persistence tests
	syncDir         func(string) error // optional I/O fault injection; nil uses OS fsync
}

func (s *Store) DataDir() string        { return filepath.Dir(s.path) }
func (s *Store) RecoveryNotice() string { s.mu.RLock(); defer s.mu.RUnlock(); return s.recoveryNotice }

func New(path string) (*Store, error) {
	s := &Store{path: path}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) load() error {
	data, err := readPrimary(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			s.missingPrimary = true
			s.refreshMissingNoticeLocked()
			s.state = model.AppState{
				Nodes:    []model.SocksNode{},
				Mappings: []model.TunnelMapping{},
			}
			return nil
		}
		return err
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return s.recoverCorruptState(data)
	}
	if err := json.Unmarshal(data, &s.state); err != nil {
		if recoveryErr := s.recoverCorruptState(data); recoveryErr != nil {
			return fmt.Errorf("parse state: %w; backup recovery: %v", err, recoveryErr)
		}
		return nil
	}
	if s.state.Nodes == nil || s.state.Mappings == nil {
		return s.recoverCorruptState(data)
	}
	if err := validation.State(s.state); err != nil {
		if recoveryErr := s.recoverCorruptState(data); recoveryErr != nil {
			return fmt.Errorf("invalid state: %w; backup recovery: %v", err, recoveryErr)
		}
	}

	return nil
}

func (s *Store) saveLocked() error {
	data, err := s.encodeLocked()
	if err != nil {
		return err
	}
	return s.writeLocked(data)
}
func (s *Store) encodeLocked() ([]byte, error) {
	return encodeState(s.state)
}

func encodeState(state model.AppState) ([]byte, error) {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return nil, err
	}
	// Keep every committed configuration small enough for its versioned backup
	// envelope, including indentation. Reject growth before it can block all
	// subsequent edits (including attempts to shrink an oversized state).
	if len(data) > 4<<20 {
		return nil, ErrCapacity
	}
	return data, nil
}

// Staging never changes the live path. The caller owns the returned
// temporary file until it is either published or discarded.
func stagePrimary(dir string, data []byte) (string, error) {
	f, err := os.CreateTemp(dir, ".s2l-state-*")
	if err != nil {
		return "", err
	}
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (s *Store) writeLocked(data []byte) error {
	temp, err := stagePrimary(s.DataDir(), data)
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	return s.publishPrimaryLocked(temp, nil)
}

func (s *Store) publishPrimaryLocked(temp string, original []byte) error {
	if original != nil {
		latest, e := readPrimary(s.path)
		if e != nil || !bytes.Equal(latest, original) {
			return ErrChanged
		}
	}
	if err := os.Rename(temp, s.path); err != nil {
		return err
	}
	if s.missingPrimary {
		s.missingPrimary = false
		s.recoveryNotice = ""
	}
	if err := s.syncDirectory(filepath.Dir(s.path)); err != nil {
		return &committedError{err}
	}
	return nil
}

func (s *Store) syncDirectory(path string) error {
	if s.syncDir != nil {
		return s.syncDir(path)
	}
	return syncDirectory(path)
}
func readPrimary(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	i, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !i.Mode().IsRegular() || i.Size() > maxBackupBytes {
		return nil, fmt.Errorf("state file must be regular and at most 8 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBackupBytes+1))
	if err == nil && len(data) > maxBackupBytes {
		err = fmt.Errorf("state file grew beyond 8 MiB")
	}
	return data, err
}

func cloneState(in model.AppState) model.AppState {
	out := model.AppState{
		Nodes:    make([]model.SocksNode, len(in.Nodes)),
		Mappings: make([]model.TunnelMapping, len(in.Mappings)),
	}
	copy(out.Nodes, in.Nodes)
	copy(out.Mappings, in.Mappings)
	return out
}

// ApplyImport stages node and mapping upserts on a private copy. It publishes
// accepted rows together after one backup and write. The callback may read the
// staged state and upsert rows, and must not retain the staged store.
func (s *Store) ApplyImport(apply func(*Store)) error {
	// Parsing and per-row checks can be expensive. Let readers keep using
	// the committed state and compare the whole base before publishing.
	base := s.Snapshot()
	staged := &Store{state: cloneState(base), staging: true, nodeIndex: make(map[string]int, len(base.Nodes))}
	for i, n := range staged.state.Nodes {
		staged.nodeIndex[n.ID] = i
	}
	apply(staged)
	if err := validation.WANBindings(staged.state.Nodes, staged.state.Mappings); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Equal(s.state.Nodes, base.Nodes) || !slices.Equal(s.state.Mappings, base.Mappings) {
		return ErrChanged
	}
	if slices.Equal(s.state.Nodes, staged.state.Nodes) && slices.Equal(s.state.Mappings, staged.state.Mappings) {
		return nil
	}
	previous := s.state
	s.state = staged.state
	return s.saveOrRestoreLocked(previous)
}

func (s *Store) saveEgressOrRestoreLocked(previous model.AppState) error {
	if s.staging {
		return nil
	}
	if err := validation.WANBindings(s.state.Nodes, s.state.Mappings); err != nil {
		s.state = previous
		return err
	}
	return s.saveOrRestoreLocked(previous)
}

func (s *Store) saveOrRestoreLocked(previous model.AppState) error {
	var err error
	if configurationChanged(previous, s.state) {
		err = s.saveWithBackupLocked(context.Background(), previous)
	} else {
		err = s.saveLocked()
	}
	if err != nil {
		if !WasCommitted(err) {
			s.state = previous
		}
		return err
	}
	return nil
}

func (s *Store) Snapshot() model.AppState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// 必须返回非 nil 空切片，避免 JSON 编码成 null 导致前端崩溃
	nodes := make([]model.SocksNode, 0, len(s.state.Nodes))
	nodes = append(nodes, s.state.Nodes...)
	mappings := make([]model.TunnelMapping, 0, len(s.state.Mappings))
	mappings = append(mappings, s.state.Mappings...)
	return model.AppState{Nodes: nodes, Mappings: mappings}
}

// --- Nodes ---

var ErrNodeInUse = errors.New("节点连接参数正在被映射使用；请先停止关联映射，再修改地址、账号或密码。名称和分组可直接修改。")

func (s *Store) ListNodes() []model.SocksNode {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append(make([]model.SocksNode, 0, len(s.state.Nodes)), s.state.Nodes...)
}

func (s *Store) GetNode(id string) (model.SocksNode, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if i, ok := s.nodePosition(id); ok {
		return s.state.Nodes[i], true
	}
	return model.SocksNode{}, false
}

func (s *Store) nodePosition(id string) (int, bool) {
	if s.nodeIndex != nil {
		i, ok := s.nodeIndex[id]
		return i, ok
	}
	for i, n := range s.state.Nodes {
		if n.ID == id {
			return i, true
		}
	}
	return 0, false
}

// A node edit can rewrite linked mappings. Include their settings, but
// exclude volatile runtime state so online metadata edits remain possible.
func (s *Store) nodeEditStateLocked(n model.SocksNode) model.AppState {
	state := model.AppState{Nodes: []model.SocksNode{n}}
	for _, m := range s.state.Mappings {
		if m.NodeID == n.ID {
			m.Status, m.ErrorMsg = "", ""
			state.Mappings = append(state.Mappings, m)
		}
	}
	return state
}

func (s *Store) NodeForEdit(id string) (model.SocksNode, string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	i, ok := s.nodePosition(id)
	if !ok {
		return model.SocksNode{}, "", false
	}
	n := s.state.Nodes[i]
	return n, Revision(s.nodeEditStateLocked(n)), true
}

func (s *Store) UpsertNode(n model.SocksNode) error {
	return s.UpsertNodeIf(n, "")
}

func (s *Store) UpsertNodeIf(n model.SocksNode, expected string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, found := s.nodePosition(n.ID)
	if expected != "" && (!found || Revision(s.nodeEditStateLocked(s.state.Nodes[i])) != expected) {
		return ErrChanged
	}
	if found {
		existing := s.state.Nodes[i]
		if existing.Addr != n.Addr || existing.Username != n.Username || existing.Password != n.Password || existing.IsWAN() != n.IsWAN() || existing.WANInterface != n.WANInterface {
			for _, m := range s.state.Mappings {
				if m.NodeID == n.ID && m.Status != model.StatusStopped {
					return ErrNodeInUse
				}
			}
		}
	}
	// Only this node can introduce a new WAN/TUN collision.
	if n.IsWAN() {
		if err := validation.WANBindings([]model.SocksNode{n}, s.state.Mappings); err != nil {
			return err
		}
	}
	var previous model.AppState
	if !s.staging {
		previous = cloneState(s.state)
	}
	if found {
		if s.state.Nodes[i].IsWAN() != n.IsWAN() {
			for j, m := range s.state.Mappings {
				if m.NodeID == n.ID {
					// An implicit legacy reject must stay closed on transition to WAN.
					m.UDPPolicy = m.EffectiveUDPPolicy()
					s.state.Mappings[j] = m.ManagedLineSettings(n)
				}
			}
		}
		s.state.Nodes[i] = n
	} else {
		if s.nodeIndex != nil {
			s.nodeIndex[n.ID] = len(s.state.Nodes)
		}
		s.state.Nodes = append(s.state.Nodes, n)
	}
	if s.staging {
		return nil
	}
	return s.saveEgressOrRestoreLocked(previous)
}

func (s *Store) DeleteNode(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := cloneState(s.state)
	for _, m := range s.state.Mappings {
		if m.NodeID == id {
			return fmt.Errorf("node %s is used by mapping %s", id, m.ID)
		}
	}
	out := s.state.Nodes[:0]
	found := false
	for _, n := range s.state.Nodes {
		if n.ID == id {
			found = true
			continue
		}
		out = append(out, n)
	}
	if !found {
		return fmt.Errorf("node %s not found", id)
	}
	s.state.Nodes = out
	return s.saveOrRestoreLocked(previous)
}

// --- Mappings ---

func (s *Store) ListMappings() []model.TunnelMapping {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append(make([]model.TunnelMapping, 0, len(s.state.Mappings)), s.state.Mappings...)
}

func (s *Store) GetMapping(id string) (model.TunnelMapping, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, m := range s.state.Mappings {
		if m.ID == id {
			return m, true
		}
	}
	return model.TunnelMapping{}, false
}

func (s *Store) UpsertMapping(m model.TunnelMapping) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var previous model.AppState
	if s.staging {
		if err := validation.WANBindings(s.state.Nodes, []model.TunnelMapping{m}); err != nil {
			return err
		}
	} else {
		previous = cloneState(s.state)
	}
	for i, existing := range s.state.Mappings {
		if existing.ID == m.ID {
			if existing.Status != model.StatusStopped && (!validation.SameMappingSettings(existing, m) || m.Status != existing.Status) {
				return fmt.Errorf("mapping is not stopped; cleanly stop it before changing settings")
			}
			s.state.Mappings[i] = m
			return s.saveEgressOrRestoreLocked(previous)
		}
	}
	s.state.Mappings = append(s.state.Mappings, m)
	return s.saveEgressOrRestoreLocked(previous)
}

func (s *Store) DeleteMapping(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := cloneState(s.state)
	out := s.state.Mappings[:0]
	found := false
	for _, m := range s.state.Mappings {
		if m.ID == id {
			found = true
			continue
		}
		out = append(out, m)
	}
	if !found {
		return fmt.Errorf("mapping %s not found", id)
	}
	s.state.Mappings = out
	return s.saveOrRestoreLocked(previous)
}

func (s *Store) UpdateMappingStatus(id, status, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := cloneState(s.state)
	for i, m := range s.state.Mappings {
		if m.ID == id {
			s.state.Mappings[i].Status = status
			s.state.Mappings[i].ErrorMsg = errMsg
			return s.saveOrRestoreLocked(previous)
		}
	}
	return fmt.Errorf("mapping %s not found", id)
}
