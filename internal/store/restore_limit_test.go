package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lucaswren/s2l/internal/model"
	"github.com/lucaswren/s2l/internal/validation"
)

func TestRestoreLimitUsesNormalizedSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, e := New(path)
	if e != nil {
		t.Fatal(e)
	}
	n := model.SocksNode{ID: "n", Addr: "127.0.0.1:1080"}
	if e = s.UpsertNode(n); e != nil {
		t.Fatal(e)
	}
	good, e := s.CreateBackup()
	if e != nil {
		t.Fatal(e)
	}
	state := model.AppState{Nodes: []model.SocksNode{n}, Mappings: []model.TunnelMapping{{ID: "m", NodeID: "n", TunName: "tun101", TableID: 101, Subnet: "10.0.101.0/24", L2TPUser: "u", L2TPPass: "fixture", Status: "stopped"}}}
	raw, _ := json.MarshalIndent(state, "", "  ")
	state.Nodes[0].Name = strings.Repeat("n", (4<<20)-len(raw)-10)
	if e = validation.State(state); e != nil {
		t.Fatal(e)
	}
	raw, _ = json.MarshalIndent(state, "", "  ")
	target, _ := json.MarshalIndent(RestoreTarget(state), "", "  ")
	if e = os.WriteFile(path, raw, 0600); e != nil {
		t.Fatal(e)
	}
	s, e = New(path)
	if e != nil {
		t.Fatal(e)
	}
	if len(raw) >= 4<<20 || len(target) <= 4<<20 {
		t.Fatal("bad size fixture")
	}
	if _, e = s.CreateBackup(); e == nil {
		t.Fatal("accepted unusable manual backup")
	}
	// An archive that fails directory sync must not authorize replacement.
	s.syncDir = func(string) error { return errors.New("injected archive sync failure") }
	small := model.AppState{Nodes: []model.SocksNode{n}, Mappings: []model.TunnelMapping{}}
	if err := s.RestoreWithArchive(context.Background(), small, Revision(s.Snapshot()), true); err == nil {
		t.Fatal("ignored archive write failure")
	}
	if got, e := os.ReadFile(path); e != nil || string(got) != string(raw) || len(s.ListMappings()) != 1 {
		t.Fatal("failed archive changed primary")
	}
	if matches, _ := filepath.Glob(filepath.Join(s.DataDir(), "backups", "preserved-*.json")); len(matches) > 0 {
		t.Fatal("incomplete archive retained")
	}
	s.syncDir = nil
	// Check changes both before archiving and after the archive is durable.
	replacement := []byte(`{"nodes":[],"mappings":[]}`)
	for _, during := range []bool{false, true} {
		if during {
			s.syncDir = func(string) error { return os.WriteFile(path, replacement, 0600) }
		} else if e = os.WriteFile(path, replacement, 0600); e != nil {
			t.Fatal(e)
		}
		if err := s.RestoreWithArchive(context.Background(), small, Revision(s.Snapshot()), true); !errors.Is(err, ErrChanged) {
			t.Fatal("missed external replacement", during, err)
		}
		if got, e := os.ReadFile(path); e != nil || string(got) != string(replacement) || len(s.ListMappings()) != 1 {
			t.Fatal("overwrote external state")
		}
		if e = os.WriteFile(path, raw, 0600); e != nil {
			t.Fatal(e)
		}
		s.syncDir = nil
	}
	if matches, _ := filepath.Glob(filepath.Join(s.DataDir(), "backups", "preserved-*.json")); len(matches) != 1 {
		t.Fatal("wrong archive count")
	} else if got, e := os.ReadFile(matches[0]); e != nil || string(got) != string(raw) {
		t.Fatal("lost previewed original")
	}
	// Simulate a legacy snapshot, written before managed defaults applied.
	big, e := s.createBackupLocked(state, false)
	if e != nil {
		t.Fatal(e)
	}
	b, e := s.ReadBackup(big.ID)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = PrepareRestore(b.State); e == nil {
		t.Fatal("preview accepted oversized target")
	}
	if e = s.Restore(b.State, Revision(s.Snapshot())); e == nil {
		t.Fatal("restore accepted oversized target")
	}
	if e = os.WriteFile(path, []byte("{"), 0600); e != nil {
		t.Fatal(e)
	}
	s, e = New(path)
	if e != nil || len(s.ListNodes()) != 1 || s.ListNodes()[0].Name != "" {
		t.Fatal("did not fall back to smaller backup", e)
	}
	if e = os.Rename(path, path+".moved"); e != nil {
		t.Fatal(e)
	}
	s, e = New(path)
	if e != nil {
		t.Fatal(e)
	}
	// Fill the retention window almost to capacity while preserving both
	// candidates, then confirm the last usable one survives eviction.
	for range backupLimit {
		if _, e = s.CreateBackup(); e != nil {
			t.Fatal(e)
		}
	}
	if _, e = s.ReadBackup(good.ID); e != nil {
		t.Fatal("evicted usable backup", e)
	}
}

func TestMissingPrimaryClassifiesManagedFiles(t *testing.T) {
	for _, name := range []string{"backup-1-2.json", "backup-1-old-2x.json"} {
		d := t.TempDir()
		if e := os.Mkdir(filepath.Join(d, "backups"), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(filepath.Join(d, "backups", name), []byte("{"), 0600); e != nil {
			t.Fatal(e)
		}
		s, e := New(filepath.Join(d, "state.json"))
		if e != nil {
			t.Fatal(e)
		}
		list, e := s.ListBackups()
		if e != nil {
			t.Fatal(e)
		}
		want := name == "backup-1-2.json"
		if len(list) != 0 || s.RecoveryPending() != want || (s.RecoveryNotice() != "") != want {
			t.Fatal(name, "unexpected recovery status")
		}
	}
}

func TestMissingPrimaryLinkedBackupDirectory(t *testing.T) {
	d := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(d, "backups")); err != nil {
		t.Skip(err)
	}
	s, err := New(filepath.Join(d, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !s.RecoveryPending() || s.RecoveryNotice() == "" {
		t.Fatal("linked directory treated as empty")
	}
}

func TestDamagedBackupSurvivesRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, e := New(path)
	if e != nil {
		t.Fatal(e)
	}
	item, e := s.CreateBackup()
	if e != nil {
		t.Fatal(e)
	}
	p := filepath.Join(s.DataDir(), "backups", item.ID)
	raw, e := os.ReadFile(p)
	if e != nil {
		t.Fatal(e)
	}
	before, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	raw[0] = '!'
	if e = os.WriteFile(p, raw, 0600); e != nil {
		t.Fatal(e)
	}
	// Reproduce a same-tick, same-length overwrite deterministically.
	if err = os.Chtimes(p, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	for range backupLimit * 2 {
		if _, e = s.CreateBackup(); e != nil {
			t.Fatal(e)
		}
	}
	if got, e := os.ReadFile(p); e != nil || string(got) != string(raw) {
		t.Fatal("damaged original evicted")
	}
	s, e = New(path)
	if e != nil || !s.RecoveryPending() {
		t.Fatal("missing warning", e)
	}
	if items, e := s.ListBackups(); e != nil || len(items) != backupLimit {
		t.Fatal("wrong valid count", len(items), e)
	}
	if e = s.DeleteBackups([]string{item.ID}); e != nil || s.RecoveryPending() {
		t.Fatal("stale warning", e)
	}
}

func TestMissingPrimaryDamagedOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	dir := filepath.Join(filepath.Dir(path), "backups")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "backup-1-2.json")
	if err := os.WriteFile(p, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	s, e := New(path)
	if e != nil {
		t.Fatal(e)
	}
	for range 2 * backupLimit {
		if _, e = s.CreateBackup(); e != nil {
			t.Fatal(e)
		}
	}
	if !s.RecoveryPending() {
		t.Fatal("warning lost")
	}
	if b, e := os.ReadFile(p); e != nil || string(b) != "{" {
		t.Fatal("damaged file lost")
	}
	if s, e = New(path); e != nil || !s.RecoveryPending() {
		t.Fatal("warning lost at restart")
	}
}

func TestLargeSnapshotChecksBeforePublication(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.state.Nodes = []model.SocksNode{{ID: "n", Addr: "proxy.invalid:1080"}}
	for i := 1; i <= 252; i++ {
		id := fmt.Sprint(i)
		s.state.Mappings = append(s.state.Mappings, model.TunnelMapping{ID: id, NodeID: "n", TunName: "tun" + id, Subnet: "10.0." + id + ".0/24", TableID: i, L2TPUser: "u" + id, L2TPPass: "fixture", Status: "stopped"})
	}
	for range 2 {
		item, e := s.CreateBackup()
		if e != nil {
			t.Fatal(e)
		}
		b, e := s.ReadBackup(item.ID)
		if e != nil || b.Checksum != Revision(s.Snapshot()) {
			t.Fatal("round trip", e)
		}
		data, e := os.ReadFile(filepath.Join(s.DataDir(), "backups", item.ID))
		canonical, _ := json.Marshal(b)
		if e != nil || string(canonical) != string(data) {
			t.Fatal("changed backup schema")
		}
	}
	s.state.Mappings[251].TableID = 1
	if _, e := s.CreateBackup(); e == nil {
		t.Fatal("published invalid snapshot")
	}
	files, e := os.ReadDir(filepath.Join(s.DataDir(), "backups"))
	if e != nil || len(files) != 2 {
		t.Fatal("unexpected file after failed validation", e)
	}
}

func TestBackupEmptyMetadata(t *testing.T) {
	s, e := New(filepath.Join(t.TempDir(), "state.json"))
	if e != nil {
		t.Fatal(e)
	}
	item, e := s.CreateBackup()
	if e != nil {
		t.Fatal(e)
	}
	p := filepath.Join(s.DataDir(), "backups", item.ID)
	raw, _ := os.ReadFile(p)
	for _, c := range []struct {
		field string
		value any
		ok    bool
	}{
		{"created_at", "bad", false}, {"created_at", nil, true}, {"version", true, false}, {"version", 1.5, false}, {"checksum", "wrong", false}, {"state", map[string]any{"nodes": []any{}, "mappings": []any{}, "extra": false}, true},
	} {
		var obj map[string]any
		if e = json.Unmarshal(raw, &obj); e != nil {
			t.Fatal(e)
		}
		obj[c.field] = c.value
		data, _ := json.Marshal(obj)
		if e = os.WriteFile(p, data, 0600); e != nil {
			t.Fatal(e)
		}
		s, e = New(s.path)
		if e != nil {
			t.Fatal(e)
		}
		if s.RecoveryPending() == c.ok {
			t.Fatal("wrong classification", c.field)
		}
	}
}

func TestUsableWindowAndCleanup(t *testing.T) {
	for _, bad := range []int{0, 5, 9} {
		s, e := New(filepath.Join(t.TempDir(), "state.json"))
		if e != nil {
			t.Fatal(e)
		}
		s.state.Nodes = []model.SocksNode{{ID: "n", Addr: "test.invalid:1080"}}
		ids := []string{}
		for i := range backupLimit {
			s.state.Nodes[0].Name = fmt.Sprint(i)
			b, e := s.CreateBackup()
			if e != nil {
				t.Fatal(e)
			}
			ids = append(ids, b.ID)
		}
		p := filepath.Join(s.DataDir(), "backups", ids[bad])
		if e = os.WriteFile(p, []byte("{"), 0600); e != nil {
			t.Fatal(e)
		}
		if _, e = s.CreateBackup(); e != nil {
			t.Fatal(e)
		}
		if got, e := s.ListBackups(); e != nil || len(got) != backupLimit {
			t.Fatal(bad, len(got), e)
		}
		if data, e := os.ReadFile(p); e != nil || string(data) != "{" {
			t.Fatal("lost original")
		}
	}
	path := filepath.Join(t.TempDir(), "state.json")
	s, e := New(path)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.UpsertNode(model.SocksNode{ID: "n", Addr: "test.invalid:1080"}); e != nil {
		t.Fatal(e)
	}
	first, e := s.CreateBackup()
	if e != nil {
		t.Fatal(e)
	}
	keep, e := s.CreateBackup()
	if e != nil {
		t.Fatal(e)
	}
	if e = os.Rename(path, path+".moved"); e != nil {
		t.Fatal(e)
	}
	s, e = New(path)
	if e != nil {
		t.Fatal(e)
	}
	empty, e := s.CreateBackup()
	if e != nil {
		t.Fatal(e)
	}
	for _, ids := range [][]string{{keep.ID}, {empty.ID}, {first.ID, keep.ID}} {
		if s.CleanupBackups(ids) == nil {
			t.Fatal("cleared protected selection", ids)
		}
	}
	if e = s.CleanupBackups([]string{first.ID}); e != nil {
		t.Fatal(e)
	}
	if s.DeleteBackups([]string{keep.ID}) == nil || !s.RecoveryPending() {
		t.Fatal("unconfirmed last deletion")
	}
	if e = s.DeleteBackupConfirmed(keep.ID); e != nil || s.RecoveryPending() {
		t.Fatal(e)
	}
}

func TestStrictEmptyMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, e := New(path)
	if e != nil {
		t.Fatal(e)
	}
	b, e := s.CreateBackup()
	if e != nil {
		t.Fatal(e)
	}
	p := filepath.Join(s.DataDir(), "backups", b.ID)
	original, e := os.ReadFile(p)
	if e != nil {
		t.Fatal(e)
	}
	for _, prop := range []string{`"extra":NaN`, `"version":false`, `"VERSION":1`, `"created_at":"2026-01-02T00:00:00+24:00"`, `"created_at":"2026-01-02T1:00:00Z"`} {
		data := fmt.Sprintf(`{%s,"version":1,"state":{"nodes":[],"mappings":[]},"checksum":"%s"}`, prop, Revision(s.Snapshot()))
		if e = os.WriteFile(p, []byte(data), 0600); e != nil {
			t.Fatal(e)
		}
		s, e = New(path)
		if e != nil || !s.RecoveryPending() {
			t.Fatal(prop, e)
		}
	}
	if e = os.WriteFile(p, original, 0600); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(s.DataDir(), "backups", "preserved-123.json"), []byte("{}"), 0600); e != nil {
		t.Fatal(e)
	}
	s, e = New(path)
	if e != nil || !s.RecoveryPending() {
		t.Fatal("missing archive prompt")
	}
}
