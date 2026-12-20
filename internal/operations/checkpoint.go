package operations

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
)

const largeCheckpoint = 1 << 20
const maxAuditBytes = 2 << 20
const eventLimit = 1000

type auditSnapshot struct {
	Checkpoint string  `json:"checkpoint"`
	Events     []Event `json:"events"`
	Checksum   string  `json:"checksum,omitempty"`
}

func newCheckpoint() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return "v2-" + hex.EncodeToString(id[:]), nil
}

func checkpointID(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (a auditSnapshot) checksum() string {
	a.Checksum = ""
	b, _ := json.Marshal(a)
	return checkpointID(b)
}

func encodeAudit(id string, events []Event) ([]byte, error) {
	a := auditSnapshot{Checkpoint: id, Events: events}
	a.Checksum = a.checksum()
	return json.Marshal(a)
}

// Empty arrays historically serialized as null. Missing fields, unlike null,
// signal that this is not a complete disk image.
func decodeDisk(b []byte, data *disk) bool {
	var raw struct {
		Events       json.RawMessage `json:"events"`
		Incidents    json.RawMessage `json:"incidents"`
		Settings     json.RawMessage `json:"settings"`
		Checkpoint   string          `json:"checkpoint"`
		AuditTracked bool            `json:"audit_tracked"`
	}
	var settings struct {
		Enabled *bool `json:"enabled"`
	}
	var d disk
	if json.Unmarshal(b, &raw) != nil || json.Unmarshal(raw.Settings, &settings) != nil || settings.Enabled == nil ||
		json.Unmarshal(raw.Settings, &d.Settings) != nil || validateSettings(d.Settings) != nil ||
		json.Unmarshal(raw.Events, &d.Events) != nil || json.Unmarshal(raw.Incidents, &d.Incidents) != nil ||
		!validEvents(d.Events) || !validIncidents(d.Incidents) {
		return false
	}
	if raw.Checkpoint != "" {
		id, err := hex.DecodeString(strings.TrimPrefix(raw.Checkpoint, "v2-"))
		if !strings.HasPrefix(raw.Checkpoint, "v2-") || err != nil || len(id) != 16 {
			return false
		}
		d.Checkpoint = raw.Checkpoint
	}
	if raw.AuditTracked && d.Checkpoint == "" {
		return false
	}
	d.AuditTracked = raw.AuditTracked
	*data = d
	return true
}

func validIncidents(rows []Incident) bool {
	for _, r := range rows {
		if r.Key == "" || r.Scope == "" || r.State == "" || r.Started.IsZero() || r.Updated.IsZero() || len(r.Affected) == 0 {
			return false
		}
		if r.Updated.Before(r.Started) || (!r.Resolved.IsZero() && (r.Resolved.Before(r.Started) || r.Resolved.Before(r.Updated))) {
			return false
		}
		switch r.Scope {
		case "node":
			if r.State != "upstream" && r.State != "dns" {
				return false
			}
		case "server-suspected":
			if r.State != "shared-upstream" {
				return false
			}
		case "mapping":
			switch r.State {
			case "duplicate-session", "dns", "unknown", "local-unavailable", "local-unstable", "local-circuit-open", "local-recovering", "local-checking":
			default:
				return false
			}
		default:
			return false
		}
		for _, id := range r.Affected {
			if id == "" {
				return false
			}
		}
	}
	return true
}

func validEvents(events []Event) bool {
	// Only a full rolling window can have lost its initial entries.
	if len(events) > eventLimit || (len(events) > 0 && len(events) < eventLimit && events[0].ID != 1) {
		return false
	}
	for i, e := range events {
		if e.ID <= 0 || e.At.IsZero() || e.Kind == "" || e.Resource == "" || (i > 0 && e.ID != events[i-1].ID+1) {
			return false
		}
	}
	return true
}

var errAudit = errors.New("invalid or conflicting audit snapshot")

// A full commit prepares the next generation alongside the current
// generation. A crash either side of the rename leaves a matching entry.
type auditMarks map[string]int64

func readMarks(path string) (auditMarks, error) {
	i, e := os.Lstat(path)
	if os.IsNotExist(e) {
		return auditMarks{}, nil
	}
	if e != nil || !i.Mode().IsRegular() || i.Size() > 512 {
		return nil, errAudit
	}
	b, e := os.ReadFile(path)
	if e != nil {
		return nil, e
	}
	var marks auditMarks
	if strings.HasPrefix(string(b), "v2-") {
		// Older generation-only markers attest to at least one saved event.
		marks = auditMarks{string(b): 1}
	} else if json.Unmarshal(b, &marks) != nil || len(marks) == 0 || len(marks) > 2 {
		return nil, errAudit
	}
	for id, last := range marks {
		if len(id) != 35 || !strings.HasPrefix(id, "v2-") || last < 0 {
			return nil, errAudit
		}
		if _, e := hex.DecodeString(id[3:]); e != nil {
			return nil, errAudit
		}
	}
	return marks, nil
}

func (s *Store) writeMarks(marks auditMarks) error {
	data, e := json.Marshal(marks)
	if e != nil {
		return e
	}
	return writeAtomic(s.path+".audit.required", data)
}

func (s *Store) loadAudit(primary []byte) error {
	path := s.path + ".audit"
	marks, e := readMarks(path + ".required")
	if e != nil || len(marks) > 0 && len(primary) == 0 {
		return errAudit
	}
	lastSaved, tracked := marks[s.data.Checkpoint]
	if s.data.AuditTracked && !tracked {
		return errAudit
	}
	s.auditRequired = lastSaved > 0
	s.auditLast = lastSaved
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if s.auditRequired {
			return errAudit
		}
		return nil
	}
	if err != nil {
		return err
	}
	if len(primary) == 0 || !info.Mode().IsRegular() || info.Size() > maxAuditBytes {
		return errAudit
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxAuditBytes+1))
	if err != nil {
		return err
	}
	var a auditSnapshot
	if len(b) > maxAuditBytes || json.Unmarshal(b, &a) != nil || a.Checkpoint == "" ||
		len(a.Events) == 0 || len(a.Events) > eventLimit || !validEvents(a.Events) {
		return errAudit
	}
	if strings.HasPrefix(a.Checkpoint, "v2-") || a.Checksum != "" {
		if a.Checksum != a.checksum() {
			return errAudit
		}
	}
	if s.auditRequired && a.Checkpoint != s.data.Checkpoint {
		return errAudit
	}
	s.hasAudit = true
	base := s.data.Events
	var last int64
	if len(base) > 0 {
		last = base[len(base)-1].ID
	}
	end := a.Events[len(a.Events)-1].ID
	if end < lastSaved {
		return errAudit
	}
	for _, e := range a.Events {
		if e.ID > last {
			break
		}
		if e.ID < base[0].ID {
			if len(base) < eventLimit {
				return errAudit
			}
			continue
		}
		other := base[e.ID-base[0].ID]
		if !e.At.Equal(other.At) || e.Kind != other.Kind || e.Resource != other.Resource || e.Detail != other.Detail {
			return errAudit
		}
	}
	if end <= last {
		return nil
	}
	if a.Checkpoint != s.data.Checkpoint {
		// Legacy files used the digest of compact JSON. Try both the original
		// bytes and the old encoder, so whitespace changes do not lose history.
		if s.data.Checkpoint != "" {
			return errAudit
		}
		if a.Checkpoint != checkpointID(primary) {
			canonical, err := json.Marshal(s.data)
			if err != nil || a.Checkpoint != checkpointID(canonical) {
				return errAudit
			}
		}
	}
	s.auditLast = end
	s.data.Events = a.Events
	return nil
}
