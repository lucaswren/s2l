package operations

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAuditReplayIntegrity(t *testing.T) {
	for _, mode := range []string{"whitespace", "legacy", "orphan", "gap", "overlap", "tail", "wrong-generation", "rolling", "incomplete", "no-target", "bad-url", "bad-token"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.json")
			write := func(p string, b []byte) {
				t.Helper()
				if e := os.WriteFile(p, b, 0600); e != nil {
					t.Fatal(e)
				}
			}
			marshal := func(v any) []byte {
				t.Helper()
				b, e := json.Marshal(v)
				if e != nil {
					t.Fatal(e)
				}
				return b
			}
			id, e := newCheckpoint()
			if e != nil {
				t.Fatal(e)
			}
			events := make([]Event, 0, 1005)
			for i := 1; i <= 1005; i++ {
				events = append(events, Event{ID: int64(i), At: time.Unix(int64(i), 0).UTC(), Kind: "operation", Resource: "nodes"})
			}
			d := disk{Checkpoint: id, Events: events[:2], Settings: Settings{Enabled: true, Webhook: "https://example.invalid/"}}
			a := auditSnapshot{Checkpoint: id, Events: events[:4]}
			switch mode {
			case "legacy":
				d.Checkpoint = ""
				a.Checkpoint = checkpointID(marshal(d))
			case "gap":
				a.Events = events[3:4]
			case "overlap":
				a.Events = append([]Event{}, events[:4]...)
				a.Events[0].Resource = "changes"
			case "wrong-generation":
				a.Checkpoint = "v2-unknown"
			case "rolling":
				d.Events = events[:1000]
				a.Events = events[5:]
			case "no-target":
				d.Settings.Webhook = ""
			case "bad-url":
				d.Settings.Webhook = "http://example.invalid"
			case "bad-token":
				d.Settings.Token = "broken\n"
			}
			if mode != "legacy" {
				a.Checksum = a.checksum()
			}
			if mode == "tail" {
				a.Events = a.Events[:3]
			}
			primary := append(marshal(d), '\n')
			if mode == "incomplete" {
				primary = []byte(`{"settings":{"enabled":false}}`)
			}
			if mode != "orphan" {
				write(path, primary)
			}
			snapshot := marshal(a)
			write(path+".audit", snapshot)
			s := New(path)
			view := s.View()
			s.Audit("operation", "more", "test")
			err := s.Flush()
			if mode == "whitespace" || mode == "legacy" || mode == "rolling" {
				if err != nil || view.Warning != "" || len(view.Events) != len(a.Events) {
					t.Fatal("replay failed", view.Warning, err)
				}
				restored := New(path).View()
				if restored.Warning != "" || restored.Events[len(restored.Events)-1].ID != a.Events[len(a.Events)-1].ID+1 {
					t.Fatal("sequence lost")
				}
				return
			}
			if err == nil || view.Warning == "" || s.Configure(Settings{}) == nil {
				t.Fatal("did not preserve damaged input")
			}
			if mode == "overlap" || mode == "gap" || mode == "tail" || mode == "wrong-generation" {
				if len(view.Events) != 2 || view.Events[0].Resource != "nodes" {
					t.Fatal("bad snapshot replaced primary")
				}
			}
			if got, e := os.ReadFile(path + ".audit"); e != nil || !bytes.Equal(got, snapshot) {
				t.Fatal("changed audit")
			}
			got, e := os.ReadFile(path)
			if mode == "orphan" {
				if !os.IsNotExist(e) {
					t.Fatal("new primary hid orphan")
				}
			} else if e != nil || !bytes.Equal(got, primary) {
				t.Fatal("changed primary")
			}
		})
	}
}

func TestIncompleteHistoryProtectedBeforeMigration(t *testing.T) {
	for _, mode := range []string{"legacy-suffix", "v2-suffix", "empty-incident", "missing-resource"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.json")
			d := disk{Events: []Event{{ID: 1, At: time.Now(), Kind: "operation", Resource: "nodes"}}}
			switch mode {
			case "v2-suffix":
				d.Checkpoint, _ = newCheckpoint()
				fallthrough
			case "legacy-suffix":
				d.Events[0].ID = 4
			case "empty-incident":
				d.Incidents = []Incident{{}}
			case "missing-resource":
				d.Events[0].Resource = ""
			}
			raw, e := json.Marshal(d)
			if e != nil {
				t.Fatal(e)
			}
			raw = append(raw, bytes.Repeat([]byte(" "), largeCheckpoint)...)
			if e = os.WriteFile(path, raw, 0600); e != nil {
				t.Fatal(e)
			}
			for range 2 {
				s := New(path)
				s.Audit("operation", "test", "new")
				if s.View().Warning == "" || s.Flush() == nil {
					t.Fatal("unsafe migration")
				}
				if got, e := os.ReadFile(path); e != nil || !bytes.Equal(got, raw) {
					t.Fatal("original changed")
				}
				if _, e := os.Stat(path + ".audit"); !os.IsNotExist(e) {
					t.Fatal("unexpected sidecar")
				}
			}
		})
	}
}

func TestLostAuditFileDetected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.json")
	s := New(path)
	now := time.Now()
	s.data.Incidents = []Incident{{Key: "node:n", Scope: "node", State: "dns", Affected: []string{"m"}, Started: now, Updated: now, Summary: string(bytes.Repeat([]byte("a"), largeCheckpoint))}}
	if err := s.Configure(Settings{}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s = New(path)
		s.Audit("operation", "nodes", "test")
		if err := s.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(path+".audit", path+".lost"); err != nil {
		t.Fatal(err)
	}
	s = New(path)
	s.Audit("operation", "nodes", "test")
	if s.View().Warning == "" || s.Flush() == nil {
		t.Fatal("missing audit ignored")
	}
	if err := os.Rename(path+".lost", path+".audit"); err != nil {
		t.Fatal(err)
	}
	if v := New(path).View(); len(v.Events) != 2 || v.Warning != "" {
		t.Fatal("restored audit rejected")
	}
}

func TestAuditRewindAndCrash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ops.json")
	read := func(p string) []byte {
		b, e := os.ReadFile(p)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	write := func(p string, b []byte) {
		if e := os.WriteFile(p, b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	s := New(path)
	now := time.Now()
	s.data.Incidents = []Incident{{Key: "node:n", Scope: "node", State: "upstream", Affected: []string{"m"}, Started: now, Updated: now, Summary: string(bytes.Repeat([]byte("x"), largeCheckpoint))}}
	if e := s.Configure(Settings{}); e != nil {
		t.Fatal(e)
	}
	snap, mark := path+".audit", path+".audit.required"
	for i := 1; i <= 2; i++ {
		s.Audit("operation", "nodes", "test")
		if e := s.Flush(); e != nil {
			t.Fatal(e)
		}
		if i == 1 {
			write(snap+".old", read(snap))
			write(mark+".old", read(mark))
		}
	}
	newer, head := read(snap), read(mark)
	write(snap, read(snap+".old"))
	stalled := New(path)
	if stalled.View().Warning == "" || stalled.Configure(Settings{}) == nil {
		t.Fatal("accepted rewind")
	}
	write(snap, newer)
	// A crash after snapshot publication can leave a slightly older marker.
	write(mark, read(mark+".old"))
	if v := New(path).View(); v.Warning != "" || len(v.Events) != 2 {
		t.Fatal("newer snapshot rejected")
	}
	write(mark, head)
	next, _ := newCheckpoint()
	if e := s.writeMarks(auditMarks{s.checkpoint: 2, next: 0}); e != nil {
		t.Fatal(e)
	}
	if v := New(path).View(); v.Warning != "" || len(v.Events) != 2 {
		t.Fatal("interrupted compaction rejected")
	}
	if e := os.Rename(snap, snap+".lost"); e != nil {
		t.Fatal(e)
	}
	if e := os.Rename(mark, mark+".lost"); e != nil {
		t.Fatal(e)
	}
	if New(path).View().Warning == "" {
		t.Fatal("missing pair silently accepted")
	}
}

func TestIncidentSemantics(t *testing.T) {
	now := time.Now()
	good := Incident{Key: "node:n", Scope: "node", State: "upstream", Affected: []string{"m"}, Started: now, Updated: now}
	for _, mode := range []string{"scope", "state", "updated", "resolved"} {
		row := good
		switch mode {
		case "scope":
			row.Scope = "unknown"
		case "state":
			row.State = "invalid"
		case "updated":
			row.Updated = now.Add(-time.Hour)
		case "resolved":
			row.Resolved = now.Add(-time.Minute)
		}
		raw, _ := json.Marshal(disk{Incidents: []Incident{row}})
		path := filepath.Join(t.TempDir(), "events.json")
		if e := os.WriteFile(path, raw, 0600); e != nil {
			t.Fatal(e)
		}
		s := New(path)
		if s.View().Warning == "" || s.Configure(Settings{}) == nil {
			t.Fatal(mode)
		}
		if got, e := os.ReadFile(path); e != nil || !bytes.Equal(got, raw) {
			t.Fatal("original changed")
		}
	}
}
