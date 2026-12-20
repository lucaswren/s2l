package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lucaswren/s2l/internal/model"
	"github.com/lucaswren/s2l/internal/validation"
)

const backupLimit = 10
const maxBackupBytes = 8 << 20

var preservedName = regexp.MustCompile(`^preserved-[0-9]+\.json$`)
var backupName = regexp.MustCompile(`^backup-[0-9]+-[0-9]+\.json$`)
var ErrCapacity = errors.New("configuration exceeds the supported 4 MiB size limit")
var ErrUndoRequired = errors.New("当前配置超出恢复容量，需确认保留原件后再恢复")
var ErrChanged = errors.New("configuration changed; preview again")
var ErrInvalidRestore = errors.New("invalid restore state")
var ErrActive = errors.New("stop all mappings before restoring")

// Rename committed the new state. Keep memory consistent even if the subsequent
// directory fsync fails, and surface the durability failure to the operator.
type committedError struct{ error }

func (e *committedError) Error() string {
	return "configuration saved but directory sync failed: " + e.error.Error()
}
func (e *committedError) Unwrap() error { return e.error }

// WasCommitted reports that the state file was replaced before durability confirmation failed.
func WasCommitted(err error) bool {
	var committed *committedError
	return errors.As(err, &committed)
}

type Backup struct {
	Version   int            `json:"version"`
	CreatedAt time.Time      `json:"created_at"`
	State     model.AppState `json:"state"`
	Checksum  string         `json:"checksum"`
}
type BackupInfo struct {
	ID          string    `json:"id"`
	CreatedAt   time.Time `json:"created_at"`
	Nodes       int       `json:"nodes"`
	Mappings    int       `json:"mappings"`
	Unavailable bool      `json:"unavailable,omitempty"`
}

// Backups contain credentials. Keep them outside log bundles in a private directory.
func (s *Store) backupDir() (string, error) {
	dir := filepath.Join(filepath.Dir(s.path), "backups")
	i, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		if err = os.MkdirAll(dir, 0700); err != nil {
			return "", err
		}
		i, err = os.Lstat(dir)
	}
	if err != nil {
		return "", err
	}
	if !i.IsDir() || i.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("backup directory must be a real directory")
	}
	if i.Mode().Perm() != 0700 {
		if err := os.Chmod(dir, 0700); err != nil {
			return "", err
		}
	}
	return dir, nil
}

func stoppedState(state model.AppState) model.AppState {
	out := cloneState(state)
	for i := range out.Mappings {
		out.Mappings[i].Status = model.StatusStopped
		out.Mappings[i].ErrorMsg = ""
	}
	return out
}

func Revision(state model.AppState) string {
	b, _ := json.Marshal(state)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// The state is flat. Each field adds at most 10 bytes of indentation
// and separators. Normalization can also insert six fixed policy fields.
// Generous bounds for 8 node and 22 mapping fields avoid formatting a
// second copy for ordinary backups. Check the exact encoding near 4 MiB.
func checkSnapshot(state model.AppState, compact int) error {
	if err := validation.State(state); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRestore, err)
	}
	if compact+128+256*len(state.Nodes)+1024*len(state.Mappings) <= 4<<20 {
		return nil
	}
	_, err := encodeState(RestoreTarget(state))
	return err
}

// Cache only metadata. Even on a hit, verify the complete file contents
// before using an old backup to decide what may be deleted.
type verifiedBackup struct {
	digest [sha256.Size]byte
	info   BackupInfo
}

func (s *Store) rememberBackup(v verifiedBackup) {
	if s.backupIndex == nil || len(s.backupIndex) >= backupLimit*3 {
		s.backupIndex = make(map[string]verifiedBackup)
	}
	s.backupIndex[v.info.ID] = v
}

// Carry the pre-publication inventory to cleanup under the same store
// lock. Never rescan and delete a file that appeared after publication.
type publishedBackup struct {
	BackupInfo
	prior    []os.DirEntry
	verified map[string]verifiedBackup
}

// Equal sizes and timestamps do not imply equal contents, especially
// on coarse clocks. Check cached digests while the new backup is syncing.
// The caller holds mu until all readers finish.
func (s *Store) verifyWindow(files []os.DirEntry) map[string]verifiedBackup {
	var cached []verifiedBackup
	for _, entry := range files {
		if v, ok := s.backupIndex[entry.Name()]; ok && entry.Type().IsRegular() {
			cached = append(cached, v)
		}
	}
	workers := min(3, len(cached))
	var wg sync.WaitGroup
	for start := 0; start < workers; start++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := start; i < len(cached); i += workers {
				v := cached[i]
				data, err := s.backupBytes(v.info.ID)
				if err != nil || sha256.Sum256(data) != v.digest {
					cached[i] = verifiedBackup{}
				}
			}
		}()
	}
	wg.Wait()
	verified := make(map[string]verifiedBackup, len(cached))
	for _, v := range cached {
		if v.info.ID != "" {
			verified[v.info.ID] = v
		}
	}
	return verified
}

func (s *Store) createBackupLocked(state model.AppState, requireValid bool) (publishedBackup, error) {
	dir, err := s.backupDir()
	if err != nil {
		return publishedBackup{}, err
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	// Order publications monotonically even when the system clock goes back.
	// Retention must never discard the just-created pre-rollback undo snapshot.
	stamp := uint64(0)
	if now.UnixNano() > 0 {
		stamp = uint64(now.UnixNano())
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return publishedBackup{}, err
	}
	for _, f := range files {
		if n, valid := backupOrdinal(f.Name()); valid && n >= stamp {
			if n == ^uint64(0) {
				return publishedBackup{}, fmt.Errorf("backup sequence exhausted")
			}
			stamp = n + 1
		}
	}
	b := Backup{Version: 1, CreatedAt: now.UTC(), State: stoppedState(state)}
	raw, err := json.Marshal(b.State)
	if err != nil {
		return publishedBackup{}, err
	}
	hash := sha256.Sum256(raw)
	b.Checksum = hex.EncodeToString(hash[:])
	check := requireValid && b.Checksum != s.validatedBackup
	// Reject near-limit snapshots before writing a potentially large temp file.
	if check && len(raw) > 1<<20 {
		if err := checkSnapshot(b.State, len(raw)); err != nil {
			return publishedBackup{}, err
		}
		check = false
	}
	// Compact JSON keeps the v1 schema and checksum unchanged.
	stampJSON, err := b.CreatedAt.MarshalJSON()
	if err != nil {
		return publishedBackup{}, err
	}
	// Embed the exact bytes hashed above, without marshaling every field twice.
	data := make([]byte, 0, len(raw)+180)
	data = append(data, `{"version":1,"created_at":`...)
	data = append(data, stampJSON...)
	data = append(data, `,"state":`...)
	data = append(data, raw...)
	data = append(data, `,"checksum":"`...)
	data = append(data, b.Checksum...)
	data = append(data, `"}`...)
	if len(data) > maxBackupBytes {
		return publishedBackup{}, fmt.Errorf("configuration exceeds backup size limit")
	}
	f, err := os.CreateTemp(dir, ".backup-"+fmt.Sprintf("%020d", stamp)+"-*.json")
	if err != nil {
		return publishedBackup{}, err
	}
	ok, published := false, false
	finalPath := filepath.Join(dir, strings.TrimPrefix(filepath.Base(f.Name()), "."))
	defer func() {
		f.Close()
		if !ok {
			os.Remove(f.Name())
			if published {
				os.Remove(finalPath)
			}
		}
	}()
	// Sync stays on the calling goroutine. Only immutable data is shared.
	// Join the worker even on a failed sync and never publish on either error.
	var verified map[string]verifiedBackup
	var digest [sha256.Size]byte
	verify := func() error {
		digest = sha256.Sum256(data)
		if len(files) >= backupLimit {
			verified = s.verifyWindow(files)
		}
		if check {
			return checkSnapshot(b.State, len(raw))
		}
		return nil
	}
	// CreateTemp already creates a private file (0600 before umask).
	_, err = f.Write(data)
	if err == nil && (len(data) >= 16<<10 || len(files) >= backupLimit) {
		done := make(chan error, 1)
		go func() { done <- verify() }()
		err = f.Sync()
		if validationErr := <-done; err == nil {
			err = validationErr
		}
	} else if err == nil {
		if err = verify(); err == nil {
			err = f.Sync()
		}
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return publishedBackup{}, err
	}
	if err = os.Rename(f.Name(), finalPath); err != nil {
		return publishedBackup{}, err
	}
	published = true
	if err = s.syncDirectory(dir); err != nil {
		return publishedBackup{}, err
	}
	ok = true
	info := BackupInfo{filepath.Base(finalPath), b.CreatedAt, len(b.State.Nodes), len(b.State.Mappings), !requireValid}
	if requireValid {
		s.validatedBackup = b.Checksum
	}
	s.rememberBackup(verifiedBackup{digest, info})
	return publishedBackup{info, files, verified}, nil
}

// Automatic undo snapshots must not evict history until the primary commits.
func (s *Store) pruneLocked(fresh publishedBackup) error {
	dir := filepath.Join(s.DataDir(), "backups")
	names := []string{fresh.ID}
	for _, f := range fresh.prior {
		if strings.HasPrefix(f.Name(), ".backup-") && backupName.MatchString(strings.TrimPrefix(f.Name(), ".")) && f.Type().IsRegular() {
			if err := os.Remove(filepath.Join(dir, f.Name())); err != nil {
				return err
			}
		}
		if backupName.MatchString(f.Name()) && f.Type().IsRegular() {
			names = append(names, f.Name())
		}
	}
	// Never count an unreadable or unusable file as an eviction candidate.
	// Preserve the newest nonempty backup even after reinitialization.
	if len(names) <= backupLimit {
		return nil
	}
	sort.Slice(names, func(i, j int) bool { return backupOlder(names[i], names[j]) })
	// Count only usable backups. Recheck the actual contents of the
	// nonempty anchor and all deletion candidates, before eviction.
	usable := make([]verifiedBackup, 0, len(names))
	pinned := ""
	for i := len(names) - 1; i >= 0; i-- {
		name := names[i]
		v := s.backupIndex[fresh.ID]
		if name != fresh.ID {
			cached, ok := fresh.verified[name]
			v = cached
			if !ok || (pinned == "" && cached.info.Nodes != 0) {
				var e error
				v, e = s.inspectBackup(name, s.backupIndex[name])
				if e != nil {
					var ioErr *os.PathError
					if errors.As(e, &ioErr) && !os.IsNotExist(e) {
						return e
					}
					continue
				}
				s.rememberBackup(v)
			}
		}
		info := v.info
		if info.Unavailable {
			continue
		}
		if pinned == "" && info.Nodes != 0 {
			pinned = name
		}
		usable = append(usable, v)
	}
	excess := len(usable) - backupLimit
	for i := len(usable) - 1; i >= 0 && excess > 0; i-- {
		name := usable[i].info.ID
		if name == pinned || name == fresh.ID {
			continue
		}
		prev := usable[i]
		v, e := s.inspectBackup(name, prev)
		if e != nil || v.info.Unavailable || v.digest != prev.digest {
			continue
		}
		if e = os.Remove(filepath.Join(dir, name)); e != nil {
			return e
		}
		delete(s.backupIndex, name)
		excess--
	}
	return nil
}

func (s *Store) saveWithBackupLocked(ctx context.Context, previous model.AppState) error {
	return s.saveWithUndoLocked(ctx, previous, true)
}

func (s *Store) saveWithUndoLocked(ctx context.Context, previous model.AppState, allowArchive bool) error {
	data, err := s.encodeLocked()
	if err != nil {
		return err
	}
	// Sync the private staging file concurrently with the undo backup.
	// Only this goroutine may rename it, after both writes have succeeded.
	dir := s.DataDir()
	var temp string
	ready := make(chan error, 1)
	go func() {
		path, e := stagePrimary(dir, data)
		temp = path
		ready <- e
	}()
	undo, err := s.createBackupLocked(previous, true)
	stageErr := <-ready
	if stageErr == nil {
		defer os.Remove(temp)
	} else {
		if err == nil {
			return errors.Join(stageErr, os.Remove(filepath.Join(dir, "backups", undo.ID)))
		}
		return errors.Join(stageErr, err)
	}
	if errors.Is(err, ErrInvalidRestore) {
		// Permit repairs to incomplete legacy data, without treating its
		// pre-edit copy as a usable recovery candidate.
		undo, err = s.createBackupLocked(previous, false)
	}
	if errors.Is(err, ErrCapacity) {
		if !allowArchive {
			return ErrUndoRequired
		}
		// Keep the exact old primary, including legacy defaults, outside rotation.
		original, readErr := readPrimary(s.path)
		if readErr != nil {
			return ErrChanged
		}
		var onDisk model.AppState
		if json.Unmarshal(original, &onDisk) != nil || !reflect.DeepEqual(onDisk, previous) {
			return ErrChanged
		}
		dir, dirErr := s.backupDir()
		if dirErr != nil {
			return dirErr
		}
		path, archiveErr := s.preservePrimary(dir, "preserved-*.json", original)
		if archiveErr != nil {
			return archiveErr
		}
		if err = ctx.Err(); err == nil {
			err = s.publishPrimaryLocked(temp, original)
		}
		if err != nil && !WasCommitted(err) {
			// Keep the only verified copy if another writer replaced the primary.
			if errors.Is(err, ErrChanged) {
				return err
			}
			return errors.Join(err, os.Remove(path))
		}
		return err
	}
	if err != nil {
		return fmt.Errorf("backup configuration: %w", err)
	}
	if err = ctx.Err(); err == nil {
		err = s.publishPrimaryLocked(temp, nil)
	}
	if err != nil && !WasCommitted(err) {
		return errors.Join(err, os.Remove(filepath.Join(s.DataDir(), "backups", undo.ID)))
	}
	if pruneErr := s.pruneLocked(undo); pruneErr != nil {
		log.Printf("backup retention failed: %v", pruneErr)
	}
	return err
}

func (s *Store) CreateBackup() (BackupInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, err := s.createBackupLocked(s.state, true)
	if err == nil {
		err = s.pruneLocked(item)
		if s.missingPrimary && len(s.state.Nodes) == 0 {
			s.refreshMissingNoticeLocked()
		}
	}
	return item.BackupInfo, err
}

// DeleteBackups removes only explicitly selected managed files. Validate the
// complete request before unlinking anything; newly created backups are untouched.
func (s *Store) DeleteBackups(ids []string) error {
	return s.deleteBackups(ids, false, len(ids) > 1)
}

func (s *Store) CleanupBackups(ids []string) error {
	return s.deleteBackups(ids, false, true)
}

// DeleteBackupConfirmed is exclusively for an individually acknowledged deletion.
func (s *Store) DeleteBackupConfirmed(id string) error {
	return s.deleteBackups([]string{id}, true, false)
}

func (s *Store) deleteBackups(ids []string, explicit, bulk bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(ids) == 0 || len(ids) > backupLimit {
		return fmt.Errorf("invalid backup selection")
	}
	dir, err := s.backupDir()
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !backupName.MatchString(id) || seen[id] {
			return fmt.Errorf("invalid backup selection")
		}
		seen[id] = true
		info, err := os.Lstat(filepath.Join(dir, id))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("invalid backup file")
		}
	}
	if !explicit {
		files, e := os.ReadDir(dir)
		if e != nil {
			return e
		}
		hasSelected, hasRemaining := false, false
		newest, anchor := "", ""
		for _, file := range files {
			id := file.Name()
			if !backupName.MatchString(id) {
				continue
			}
			b, e := s.verifiedInfoLocked(id)
			if e != nil || b.Unavailable {
				continue
			}
			if newest == "" || backupOlder(newest, id) {
				newest = id
			}
			if b.Nodes > 0 {
				if anchor == "" || backupOlder(anchor, id) {
					anchor = id
				}
				if seen[id] {
					hasSelected = true
				} else {
					hasRemaining = true
				}
			}
		}
		if hasSelected && !hasRemaining || bulk && (seen[newest] || seen[anchor]) {
			return ErrChanged
		}
	}
	defer s.refreshMissingNoticeLocked()
	for _, id := range ids {
		if err := os.Remove(filepath.Join(dir, id)); err != nil {
			return err
		}
	}
	return syncDirectory(dir)
}

func (s *Store) ReadBackup(id string) (Backup, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.readBackupLocked(id)
}
func (s *Store) readBackupLocked(id string) (Backup, error) {
	data, err := s.backupBytes(id)
	if err != nil {
		return Backup{}, err
	}
	b, _, err := decodeBackup(data)
	return b, err
}

func sameBackup(a, b os.FileInfo) bool {
	return a != nil && b != nil && a.Mode().IsRegular() && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime() == b.ModTime()
}

func (s *Store) verifiedInfoLocked(id string) (BackupInfo, error) {
	v, err := s.inspectBackup(id, s.backupIndex[id])
	if err != nil {
		return BackupInfo{}, err
	}
	s.rememberBackup(v)
	return v.info, nil
}

// No mutable store state is consulted while decoding and validating.
func (s *Store) inspectBackup(id string, cached verifiedBackup) (verifiedBackup, error) {
	data, err := s.backupBytes(id)
	if err != nil {
		return verifiedBackup{}, err
	}
	hash := sha256.Sum256(data)
	if cached.info.ID == id && hash == cached.digest {
		return cached, nil
	}
	b, compact, err := decodeBackup(data)
	if err != nil {
		return verifiedBackup{}, err
	}
	validationErr := checkSnapshot(b.State, compact)
	info := BackupInfo{id, b.CreatedAt, len(b.State.Nodes), len(b.State.Mappings), validationErr != nil}
	return verifiedBackup{digest: hash, info: info}, nil
}

func (s *Store) backupBytes(id string) ([]byte, error) {
	if !backupName.MatchString(id) {
		return nil, fmt.Errorf("invalid backup id")
	}
	dir, err := s.backupDir()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, id)
	i, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !i.Mode().IsRegular() || i.Size() > maxBackupBytes {
		return nil, fmt.Errorf("invalid backup file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(i, opened) {
		return nil, fmt.Errorf("backup changed during read")
	}
	if opened.Size() != i.Size() {
		return nil, fmt.Errorf("backup changed during open")
	}
	// One allocation, with an extra byte to detect concurrent growth.
	data := make([]byte, opened.Size()+1)
	n, e := io.ReadFull(f, data)
	if e != nil && e != io.ErrUnexpectedEOF && e != io.EOF {
		return nil, e
	}
	if int64(n) != opened.Size() {
		return nil, fmt.Errorf("backup changed during read")
	}
	return data[:n], nil
}

// Empty snapshots are the only ones allowed through unattended upgrade
// without a primary. Check every key before Go can merge duplicate fields.
func uniqueJSON(d *json.Decoder) bool {
	t, e := d.Token()
	if e != nil {
		return false
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return true
	}
	fields := map[string]bool{}
	for d.More() {
		if delim == '{' {
			k, e := d.Token()
			name, ok := k.(string)
			if e != nil || !ok {
				return false
			}
			name = strings.ToLower(name)
			if fields[name] {
				return false
			}
			fields[name] = true
		}
		if !uniqueJSON(d) {
			return false
		}
	}
	_, e = d.Token()
	return e == nil
}

type backupTime struct{ time.Time }

func (t *backupTime) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte("null")) {
		return nil
	}
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	stamp, e := time.Parse(time.RFC3339Nano, raw)
	if e != nil || stamp.Year() == 0 || len(raw) < 20 || raw[13] != ':' {
		return fmt.Errorf("invalid backup time")
	}
	if !strings.HasSuffix(raw, "Z") {
		zone := raw[len(raw)-6:]
		if zone[1:3] > "23" || zone[4:] > "59" {
			return fmt.Errorf("invalid backup timezone")
		}
	}
	t.Time = stamp
	return nil
}

func decodeBackup(data []byte) (Backup, int, error) {
	var b Backup
	envelope := struct {
		*Backup
		Stamp backupTime `json:"created_at"`
	}{Backup: &b}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return b, 0, err
	}
	b.CreatedAt = envelope.Stamp.Time
	if len(b.State.Nodes) == 0 && len(b.State.Mappings) == 0 {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if !uniqueJSON(dec) {
			return b, 0, fmt.Errorf("ambiguous backup fields")
		}
	}
	if b.Version != 1 || b.State.Nodes == nil || b.State.Mappings == nil {
		return b, 0, fmt.Errorf("unsupported or incomplete backup")
	}
	raw, err := json.Marshal(b.State)
	if err != nil {
		return b, 0, err
	}
	digest := sha256.Sum256(raw)
	if b.Checksum != hex.EncodeToString(digest[:]) {
		return b, 0, fmt.Errorf("backup checksum mismatch")
	}
	// The decoded slices are private and can be normalized in place.
	for i := range b.State.Mappings {
		b.State.Mappings[i].Status = model.StatusStopped
		b.State.Mappings[i].ErrorMsg = ""
	}
	return b, len(raw), nil
}

// Called during initialization or under the store lock. Never create
// a backup directory on a clean first boot.
func (s *Store) refreshMissingNoticeLocked() {
	if !s.missingPrimary {
		return
	}
	s.recoveryNotice = ""
	dir := filepath.Join(s.DataDir(), "backups")
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return
	}
	if err != nil || !info.IsDir() {
		s.recoveryNotice = "状态文件缺失，无法检查备份目录，请检查目录权限。"
		return
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		s.recoveryNotice = "状态文件缺失，无法检查备份目录，请检查目录权限。"
		return
	}
	for _, file := range files {
		if preservedName.MatchString(file.Name()) {
			s.recoveryNotice = "状态文件缺失，发现独立原件，请人工核对后再升级。"
			return
		}
	}
	for _, file := range files {
		if !backupName.MatchString(file.Name()) {
			continue
		}
		b, e := s.verifiedInfoLocked(file.Name())
		if e == nil && b.Nodes == 0 && b.Mappings == 0 {
			continue
		}
		if e != nil || b.Unavailable {
			s.recoveryNotice = "状态文件缺失，备份无法恢复。请保留原件并人工检查备份目录。"
			continue
		}
		s.recoveryNotice = "状态文件缺失，发现已有备份。请先预览并选择恢复，未自动启动任何映射。"
		return
	}
}

func (s *Store) RecoveryPending() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.missingPrimary && s.recoveryNotice != ""
}

func (s *Store) ListBackups() ([]BackupInfo, error) {
	// Serialize list scans with each other, never with configuration reads.
	s.listMu.Lock()
	defer s.listMu.Unlock()
	dir, e := s.backupDir()
	if e != nil {
		return nil, e
	}
	files, e := os.ReadDir(dir)
	if e != nil {
		return nil, e
	}
	type job struct {
		id             string
		file           os.FileInfo
		cached, result verifiedBackup
	}
	jobs := make([]job, 0, len(files))
	for _, f := range files {
		if !backupName.MatchString(f.Name()) {
			continue
		}
		if file, e := f.Info(); e == nil && file.Mode().IsRegular() {
			jobs = append(jobs, job{id: f.Name(), file: file})
		}
	}
	s.mu.RLock()
	for i := range jobs {
		jobs[i].cached = s.backupIndex[jobs[i].id]
	}
	s.mu.RUnlock()
	var wg sync.WaitGroup
	// Bound memory use even for directories full of large legacy files.
	workers := min(3, len(jobs))
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(start int) {
			defer wg.Done()
			for i := start; i < len(jobs); i += workers {
				j := &jobs[i]
				v, err := s.inspectBackup(j.id, j.cached)
				if err != nil {
					continue
				}
				file, err := os.Lstat(filepath.Join(dir, j.id))
				if err == nil && sameBackup(file, j.file) {
					j.result = v
				}
			}
		}(w)
	}
	wg.Wait()
	out := make([]BackupInfo, 0, len(jobs))
	s.mu.Lock()
	for _, j := range jobs {
		v := j.result
		if v.info.ID == "" || s.missingPrimary && v.info.Unavailable {
			continue
		}
		s.rememberBackup(v)
		out = append(out, v.info)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return backupOlder(out[j].ID, out[i].ID) })
	return out, nil
}

// Restore only accepts a validated preview and a matching current revision.
// The caller excludes lifecycle work; the store also checks the persisted active set.
func (s *Store) Restore(state model.AppState, expected string) error {
	return s.RestoreContext(context.Background(), state, expected)
}
func (s *Store) RestoreContext(ctx context.Context, state model.AppState, expected string) error {
	return s.RestoreWithArchive(ctx, state, expected, false)
}

// RestoreWithArchive requires explicit acknowledgement when the current
// configuration can only be preserved as a private, non-rotating original.
func (s *Store) RestoreWithArchive(ctx context.Context, state model.AppState, expected string, allowArchive bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if expected == "" || Revision(s.state) != expected {
		return ErrChanged
	}
	for _, m := range s.state.Mappings {
		if m.Status != model.StatusStopped {
			return ErrActive
		}
	}
	target, err := PrepareRestore(state)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRestore, err)
	}
	previous := s.state
	s.state = target
	err = s.saveWithUndoLocked(ctx, previous, allowArchive)
	if err != nil && !WasCommitted(err) {
		s.state = previous
	} else {
		s.recoveryNotice = ""
	}
	return err
}

// PrepareRestore checks both the original options and the actual persisted
// representation. Managed defaults may grow an otherwise valid legacy file.
func PrepareRestore(state model.AppState) (model.AppState, error) {
	if err := validation.State(state); err != nil {
		return model.AppState{}, fmt.Errorf("invalid restore state: %w", err)
	}
	target := RestoreTarget(state)
	if _, err := encodeState(target); err != nil {
		return model.AppState{}, err
	}
	return target, nil
}

// RestoreTarget is shared by preview and commit so retired settings cannot
// appear to be restored when the installed policy will actually replace them.
func RestoreTarget(state model.AppState) model.AppState {
	state = stoppedState(state)
	nodes := make(map[string]model.SocksNode, len(state.Nodes))
	for _, n := range state.Nodes {
		nodes[n.ID] = n
	}
	for i, m := range state.Mappings {
		// An omitted policy in an old backup meant reject, even for WAN.
		// Restoring it must not silently open UDP on an existing account.
		m.UDPPolicy = m.EffectiveUDPPolicy()
		state.Mappings[i] = m.ManagedLineSettings(nodes[m.NodeID])
	}
	return state
}

func backupOrdinal(name string) (uint64, bool) {
	if !backupName.MatchString(name) {
		return 0, false
	}
	part, _, _ := strings.Cut(strings.TrimPrefix(name, "backup-"), "-")
	n, err := strconv.ParseUint(part, 10, 64)
	return n, err == nil
}
func backupOlder(a, b string) bool {
	x, _ := backupOrdinal(a)
	y, _ := backupOrdinal(b)
	if x == y {
		return a < b
	}
	return x < y
}

func configurationChanged(a, b model.AppState) bool {
	if !slices.Equal(a.Nodes, b.Nodes) || len(a.Mappings) != len(b.Mappings) {
		return true
	}
	for i, x := range a.Mappings {
		y := b.Mappings[i]
		x.Status, x.ErrorMsg = y.Status, y.ErrorMsg
		if x != y {
			return true
		}
	}
	return false
}
