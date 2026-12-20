package store

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lucaswren/s2l/internal/model"
)

func TestFailedSavesPreserveEntireBackupWindow(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	n := model.SocksNode{ID: "n", Addr: "127.0.0.1:1080"}
	for i := range backupLimit {
		n.Name = fmt.Sprint(i)
		if err := s.UpsertNode(n); err != nil {
			t.Fatal(err)
		}
	}
	before, err := s.ListBackups()
	if err != nil || len(before) != backupLimit {
		t.Fatal(err, len(before))
	}
	original := s.path
	n.Name = strings.Repeat("x", 4<<20)
	if err := s.UpsertNode(n); err == nil {
		t.Fatal("accepted oversized state")
	}
	s.path = filepath.Join(s.DataDir(), "directory")
	if err := os.Mkdir(s.path, 0700); err != nil {
		t.Fatal(err)
	}
	for range backupLimit {
		n.Name = "not saved"
		if err := s.UpsertNode(n); err == nil || WasCommitted(err) {
			t.Fatal(err)
		}
	}
	s.path = original
	after, err := s.ListBackups()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("failed write changed backup history", err)
	}
	disk, err := New(original)
	if err != nil || !reflect.DeepEqual(disk.Snapshot(), s.Snapshot()) {
		t.Fatal("state not rolled back", err)
	}
}

func TestImportAllowsReadsAndRejectsConcurrentChange(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	ready, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.ApplyImport(func(stage *Store) {
			close(ready)
			<-release
			if err := stage.UpsertNode(model.SocksNode{ID: "batch", Addr: "127.0.0.1:1080"}); err != nil {
				t.Error(err)
			}
		})
	}()
	<-ready
	if !s.mu.TryRLock() {
		close(release)
		<-done
		t.Fatal("batch blocked readers")
	}
	s.mu.RUnlock()
	err = s.UpsertNode(model.SocksNode{ID: "other", Addr: "127.0.0.1:1081"})
	close(release)
	if got := <-done; err != nil || got != ErrChanged {
		t.Fatal(got, err)
	}
	nodes := s.ListNodes()
	if len(nodes) != 1 || nodes[0].ID != "other" {
		t.Fatal("batch overwrote concurrent change")
	}
}

func TestEgressTransitionIsAtomicInImportsAndOnFailure(t *testing.T) {
	s, err := New(filepath.Join(t.TempDir(), "state.json"))
	if err != nil || s.RecoveryNotice() != "" {
		t.Fatal("first run", err)
	}
	wan := model.SocksNode{ID: "n", Egress: "wan", WANInterface: "eth0"}
	proxy := model.SocksNode{ID: "n", Addr: "127.0.0.1:1080"}
	if err = s.UpsertNode(wan); err != nil {
		t.Fatal(err)
	}
	m := model.TunnelMapping{ID: "m", NodeID: "n", TunName: "tun101", TableID: 101, Subnet: "10.0.101.0/24", Status: "stopped", L2TPUser: "u", L2TPPass: "fixture", UploadKbps: 100, DNSMode: "tcp", DNSTCPAddress: "192.0.2.1:53", UDPPolicy: "allow"}
	if err = s.UpsertMapping(m); err != nil {
		t.Fatal(err)
	}
	before := s.Snapshot()
	original := s.path
	s.path = s.DataDir()
	if err = s.UpsertNode(proxy); err == nil || !reflect.DeepEqual(s.Snapshot(), before) {
		t.Fatal("failed save changed state")
	}
	s.path = original
	if err = s.ApplyImport(func(stage *Store) {
		if e := stage.UpsertNode(proxy); e != nil {
			t.Fatal(e)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetMapping("m"); got != m.ManagedLineSettings(proxy) {
		t.Fatal("import policy mismatch")
	}
	if err = s.UpdateMappingStatus("m", "running", ""); err != nil {
		t.Fatal(err)
	}
	if err = s.UpsertNode(wan); err != ErrNodeInUse {
		t.Fatal("running change", err)
	}
}

func TestLastNonemptyBackupSurvivesEmptySnapshots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, e := New(path)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.UpsertNode(model.SocksNode{ID: "n", Addr: "127.0.0.1:1080"}); e != nil {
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
	if e != nil || !s.RecoveryPending() {
		t.Fatal("no alert", e)
	}
	for range 2 * backupLimit {
		if _, e = s.CreateBackup(); e != nil {
			t.Fatal(e)
		}
	}
	items, e := s.ListBackups()
	if e != nil || len(items) != backupLimit {
		t.Fatal("retention", e)
	}
	b, e := s.ReadBackup(keep.ID)
	if e != nil || len(b.State.Nodes) != 1 {
		t.Fatal("last recoverable backup lost", e)
	}
	if e = s.DeleteBackupConfirmed(keep.ID); e != nil {
		t.Fatal(e)
	}
	if s.RecoveryNotice() != "" || s.RecoveryPending() {
		t.Fatal("stale recovery notice")
	}
}
