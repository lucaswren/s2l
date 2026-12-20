// Package operations stores bounded incidents and credential-free audit events.
package operations

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lucaswren/s2l/internal/model"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type Event struct {
	ID       int64     `json:"id"`
	At       time.Time `json:"at"`
	Kind     string    `json:"kind"`
	Resource string    `json:"resource"`
	Detail   string    `json:"detail"`
}
type Incident struct {
	Summary  string    `json:"summary,omitempty"`
	Key      string    `json:"key"`
	Scope    string    `json:"scope"`
	State    string    `json:"state"`
	Affected []string  `json:"affected"`
	Started  time.Time `json:"started"`
	Updated  time.Time `json:"updated"`
	Resolved time.Time `json:"resolved,omitempty"`
}
type Settings struct {
	Revision         string    `json:"revision,omitempty"`
	Enabled          bool      `json:"enabled"`
	Webhook          string    `json:"webhook,omitempty"`
	Token            string    `json:"token,omitempty"`
	MaintenanceUntil time.Time `json:"maintenance_until"`
}
type disk struct {
	AuditTracked bool       `json:"audit_tracked,omitempty"`
	Checkpoint   string     `json:"checkpoint,omitempty"`
	Events       []Event    `json:"events"`
	Incidents    []Incident `json:"incidents"`
	Settings     Settings   `json:"settings"`
}
type View struct {
	Revision         string     `json:"revision"`
	Events           []Event    `json:"events"`
	Incidents        []Incident `json:"incidents"`
	Enabled          bool       `json:"enabled"`
	Configured       bool       `json:"configured"`
	MaintenanceUntil time.Time  `json:"maintenance_until"`
	Warning          string     `json:"warning,omitempty"`
	Delivery         string     `json:"delivery"`
}

// 500 incidents can each reference 252 IDs of up to 128 bytes.
const maxOperationsBytes = 32 << 20

type Store struct {
	auditDirty       bool
	hasAudit         bool
	auditRequired    bool
	auditLast        int64
	checkpoint       string
	preserveFile     bool
	generation       uint64
	sendCancel       context.CancelFunc
	retryBatch       []Event
	client           *http.Client
	deliveryAttempts int
	mu               sync.Mutex
	path             string
	data             disk
	loadNotice       string
	warning          string
	delivery         string
	dirty            bool
	next             int64
	pending          []Event
	lastFlush        time.Time
	lastDelivery     time.Time
}

func New(path string) *Store {
	s := &Store{path: path}
	f, err := os.Open(path)
	var b []byte
	if err == nil {
		b, err = io.ReadAll(io.LimitReader(f, maxOperationsBytes+1))
		f.Close()
	}
	if err == nil {
		if len(b) > maxOperationsBytes {
			s.preserveFile = true
			s.warning = "运行事件文件超限，已暂停写入以保留原文件"
		} else if !decodeDisk(b, &s.data) {
			s.preserveFile = true
			s.data = disk{}
			s.warning = "运行事件文件损坏，已暂停写入。请保留原文件，修复后重启服务。"
		}
	} else if !os.IsNotExist(err) {
		s.preserveFile = true
		s.warning = "运行事件读取失败"
	}
	if !s.preserveFile {
		if err := s.loadAudit(b); err != nil {
			s.preserveFile = true
			s.warning = "审计文件读取失败，已暂停写入。请检查文件后重启服务。"
		} else if len(b) >= largeCheckpoint {
			s.checkpoint = s.data.Checkpoint
		}
	}
	s.trimIncidents()
	for _, e := range s.data.Events {
		if e.ID > s.next {
			s.next = e.ID
		}
	}
	s.loadNotice = s.warning
	s.warning = ""
	return s
}
func (s *Store) add(now time.Time, kind, resource, detail string) {
	s.dirty = true
	s.appendEvent(now, kind, resource, detail)
}

func (s *Store) appendEvent(now time.Time, kind, resource, detail string) {
	s.next++
	e := Event{s.next, now, kind, resource, detail}
	s.data.Events = append(s.data.Events, e)
	if len(s.data.Events) > eventLimit {
		s.data.Events = s.data.Events[len(s.data.Events)-eventLimit:]
	}
	s.auditDirty = true
	if kind == "incident-open" || kind == "incident-recovered" {
		if s.data.Settings.Enabled && now.After(s.data.Settings.MaintenanceUntil) {
			s.pending = append(s.pending, e)
			if len(s.pending) > 64 {
				s.pending = s.pending[len(s.pending)-64:]
			}
		}
	}
}

// Audit accepts only caller-generated category names, never request bodies.
func (s *Store) Audit(kind, resource, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendEvent(time.Now(), kind, resource, detail)
}
func (s *Store) Observe(status model.SystemStatus, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	desired := map[string]Incident{}
	mappingByID := map[string]model.TunnelMapping{}
	for _, m := range status.Mappings {
		mappingByID[m.ID] = m
	}
	sessions := make(map[string]int, len(status.Sessions))
	if status.SessionsError == "" {
		for _, peer := range status.Sessions {
			sessions[peer.MappingID]++
		}
	}
	groups := map[string][]string{}
	for _, m := range status.Mappings {
		if m.Status != model.StatusRunning {
			continue
		}
		h, ok := status.UpstreamHealth[m.ID]
		if !ok {
			h = model.UpstreamHealth{}
		}
		state := ""
		scope := "mapping"
		if sessions[m.ID] > 1 {
			key := m.ID + ":duplicate-session"
			desired[key] = Incident{Key: key, Scope: "mapping", State: "duplicate-session", Affected: []string{m.ID}}
		}
		if h.LocalState != "" && h.LocalState != "healthy" {
			state = "local-" + h.LocalState
		} else if h.TCP.CheckedAt.IsZero() || now.Sub(h.TCP.CheckedAt) > 3*time.Minute {
			if h.TCP.CheckedAt.IsZero() && status.Uptime < time.Minute {
				continue
			}
			state = "unknown"
		} else if h.TCP.State == "unavailable" || h.TCP.State == "unstable" {
			state = "upstream"
			scope = "node"
		} else if h.DNS.State == "unavailable" || h.DNS.State == "unstable" {
			state = "dns"
		}
		if state == "" {
			continue
		}
		key := m.ID + ":" + state
		if scope == "node" {
			key = "node:" + m.NodeID
			groups[key] = append(groups[key], m.ID)
		}
		desired[key] = Incident{Key: key, Scope: scope, State: state, Affected: []string{m.ID}}
	}
	for k, ids := range groups {
		sort.Strings(ids)
		v := desired[k]
		v.Affected = ids
		desired[k] = v
	}
	if len(groups) >= 2 {
		ids := []string{}
		for k, rows := range groups {
			ids = append(ids, rows...)
			delete(desired, k)
		}
		sort.Strings(ids)
		desired["shared:upstream"] = Incident{Key: "shared:upstream", Scope: "server-suspected", State: "shared-upstream", Affected: ids}
	}
	for key, incident := range desired {
		parts := []string{}
		for _, id := range incident.Affected {
			h := status.UpstreamHealth[id]
			for _, leg := range []struct {
				name   string
				health model.ProtocolHealth
			}{{"TCP", h.TCP}, {"DNS", h.DNS}} {
				p := leg.health
				if p.State != "unavailable" && p.State != "unstable" {
					continue
				}
				stage, auth, reply := p.Stage, p.AuthReply, p.SOCKSReply
				if stage == "" && len(p.Attempts) > 0 {
					last := p.Attempts[len(p.Attempts)-1]
					stage, auth, reply = last.Stage, last.AuthReply, last.SOCKSReply
				}
				label := failureStageLabel(stage)
				if label == "" {
					continue
				}
				part := fmt.Sprintf("%s %s %s", id, leg.name, label)
				if auth != 0 {
					part += fmt.Sprintf(" auth=0x%02x", auth)
				}
				if reply != 0 {
					part += fmt.Sprintf(" socks=0x%02x", reply)
				}
				if len(parts) < 8 {
					parts = append(parts, part)
				}
			}
		}
		incident.Summary = strings.Join(parts, "; ")
		desired[key] = incident
	}
	for i := range s.data.Incidents {
		v := &s.data.Incidents[i]
		if !v.Resolved.IsZero() {
			continue
		}
		unknown := []string{}
		active := false
		changed := false
		for _, id := range v.Affected {
			m, exists := mappingByID[id]
			if !exists || m.Status != model.StatusRunning {
				continue
			}
			active = true
			h, has := status.UpstreamHealth[id]
			stale := !has
			switch v.State {
			case "duplicate-session":
				stale = status.SessionsError != ""
			case "dns":
				stale = stale || !fresh(h.DNS.CheckedAt, now) || !decided(h.DNS.State)
			case "unknown":
				stale = stale || !fresh(h.TCP.CheckedAt, now) || !decided(h.TCP.State)
			default:
				if strings.HasPrefix(v.State, "local-") {
					stale = stale || !fresh(h.LocalCheckedAt, now)
				} else {
					stale = stale || !fresh(h.TCP.CheckedAt, now) || !decided(h.TCP.State)
				}
			}
			if stale {
				unknown = append(unknown, id)
			}
			if h.LocalState != "" && h.LocalState != "healthy" || h.TCP.State == "unavailable" || h.TCP.State == "unstable" || h.DNS.State == "unavailable" || h.DNS.State == "unstable" {
				changed = true
			}
		}
		if len(unknown) > 0 {
			if d, exists := desired[v.Key]; exists {
				for _, id := range unknown {
					found := false
					for _, known := range d.Affected {
						if known == id {
							found = true
						}
					}
					if !found {
						d.Affected = append(d.Affected, id)
					}
				}
				sort.Strings(d.Affected)
				desired[v.Key] = d
			} else {
				if !same(v.Affected, unknown) {
					v.Affected = unknown
					s.dirty = true
				}
				continue
			}
		}
		// A backward system-clock correction must not create a negative
		// duration in a file that will be validated on restart.
		updated := now
		if updated.Before(v.Updated) {
			updated = v.Updated
		}
		if d, ok := desired[v.Key]; ok {
			if d.Summary != "" && d.Summary != v.Summary {
				v.Summary = d.Summary
				s.dirty = true
				s.add(now, "incident-detail", v.Key, d.Summary)
			}
			if !same(v.Affected, d.Affected) {
				v.Affected = d.Affected
				s.dirty = true
			}
			v.Updated = updated
			delete(desired, v.Key)
		} else {
			v.Resolved = updated
			v.Updated = updated
			kind, detail := "incident-recovered", "故障已恢复"
			if !active {
				kind, detail = "incident-ended", "映射已停止或删除"
			} else if changed {
				kind, detail = "incident-changed", "故障分类发生变化，仍需检查"
			}
			s.add(now, kind, v.Key, detail)
		}
	}
	keys := make([]string, 0, len(desired))
	for k := range desired {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := desired[k]
		v.Started = now
		v.Updated = now
		s.data.Incidents = append(s.data.Incidents, v)
		s.add(now, "incident-open", v.Key, strings.TrimSpace(v.State+" "+v.Summary))
	}
	s.trimIncidents()
	if now.Sub(s.lastFlush) >= time.Minute {
		s.dirty = true
	}
}
func same(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
func (s *Store) View() View {
	s.mu.Lock()
	defer s.mu.Unlock()
	warning := s.warning
	if warning == "" {
		warning = s.loadNotice
	}
	v := View{Revision: settingsRevision(s.data.Settings), Events: append([]Event{}, s.data.Events...), Incidents: []Incident{}, Enabled: s.data.Settings.Enabled, Configured: s.data.Settings.Webhook != "", MaintenanceUntil: s.data.Settings.MaintenanceUntil, Warning: warning, Delivery: s.delivery}
	for _, i := range s.data.Incidents {
		i.Affected = append([]string{}, i.Affected...)
		v.Incidents = append(v.Incidents, i)
	}
	return v
}

var ErrConflict = errors.New("通知配置已被其他页面修改，请重新加载后编辑")

func settingsRevision(c Settings) string {
	c.Revision = ""
	b, _ := json.Marshal(c)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
func validateSettings(c Settings) error {
	if c.Webhook != "" {
		u, e := url.Parse(c.Webhook)
		if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || len(c.Webhook) > 2048 {
			return fmt.Errorf("通知地址必须为 HTTPS URL，不能带账号或片段")
		}
	}
	if len(c.Token) > 1024 || strings.ContainsAny(c.Token, "\r\n") {
		return fmt.Errorf("通知参数超出限制")
	}
	if c.Enabled && c.Webhook == "" {
		return fmt.Errorf("请先配置通知地址")
	}
	return nil
}

func (s *Store) Configure(c Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Revision != "" && c.Revision != settingsRevision(s.data.Settings) {
		return ErrConflict
	}
	c.Revision = ""
	if c.Webhook == "" {
		c.Webhook = s.data.Settings.Webhook
	}
	if c.Token == "" && c.Webhook == s.data.Settings.Webhook {
		c.Token = s.data.Settings.Token
	}
	if err := validateSettings(c); err != nil {
		return err
	}
	if c.MaintenanceUntil.After(time.Now().Add(7 * 24 * time.Hour)) {
		return fmt.Errorf("通知参数超出限制")
	}
	old := s.data.Settings
	s.data.Settings = c
	s.dirty = true
	if err := s.flushLocked(); err != nil {
		s.data.Settings = old
		return err
	}
	s.generation++
	if s.sendCancel != nil {
		s.sendCancel()
		s.sendCancel = nil
	}
	s.deliveryAttempts = 0
	s.retryBatch = nil
	s.lastDelivery = time.Time{}
	// Pending events were approved for the previous destination/settings only.
	s.pending = nil
	return nil
}
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty && !s.auditDirty {
		return nil
	}
	return s.flushLocked()
}
func (s *Store) flushLocked() (err error) {
	if s.preserveFile {
		return errors.New(s.loadNotice)
	}
	defer func() {
		if err != nil {
			s.warning = "运行事件保存失败"
		} else {
			s.warning = ""
		}
	}()
	if !validEvents(s.data.Events) {
		return errAudit
	}
	if s.auditDirty && !s.dirty && s.checkpoint != "" {
		// A bounded event snapshot replaces only the previous audit snapshot.
		// Settings and incidents always commit via the primary file.
		b, e := encodeAudit(s.checkpoint, s.data.Events)
		if e != nil {
			return e
		}
		if len(b) <= maxAuditBytes {
			if e = writeAtomic(s.path+".audit", b); e != nil {
				return e
			}
			s.hasAudit = true
			s.auditLast = s.data.Events[len(s.data.Events)-1].ID
			if e = s.writeMarks(auditMarks{s.checkpoint: s.auditLast}); e != nil {
				return e
			}
			s.auditRequired = true
			s.auditDirty = false
			return nil
		}
	}
	if !validIncidents(s.data.Incidents) {
		return errors.New("invalid incident history")
	}
	next := s.data
	id, e := newCheckpoint()
	if e != nil {
		return e
	}
	next.Checkpoint = id
	b, e := json.Marshal(next)
	if e != nil {
		return e
	}
	if large := len(b) >= largeCheckpoint; large != next.AuditTracked {
		next.AuditTracked = large
		b, e = json.Marshal(next)
		if e != nil {
			return e
		}
	}
	if len(b) > maxOperationsBytes {
		return errors.New("运行事件文件超限")
	}
	if next.AuditTracked {
		marks := auditMarks{id: 0}
		if s.data.Checkpoint != "" && (s.data.AuditTracked || s.auditLast > 0) {
			marks[s.data.Checkpoint] = s.auditLast
		}
		if e = s.writeMarks(marks); e != nil {
			return e
		}
	}
	if e = writeAtomic(s.path, b); e != nil {
		return e
	}
	if !next.AuditTracked && (s.data.AuditTracked || s.auditRequired) {
		_ = os.Remove(s.path + ".audit.required")
	}
	s.data.Checkpoint = id
	s.data.AuditTracked = next.AuditTracked
	s.auditLast = 0
	s.auditRequired = false
	if s.hasAudit {
		if err := os.Remove(s.path + ".audit"); err == nil || os.IsNotExist(err) {
			s.hasAudit = false
		}
	}
	s.checkpoint = ""
	if len(b) >= largeCheckpoint {
		s.checkpoint = id
	}
	s.auditDirty = false
	s.dirty = false
	s.lastFlush = time.Now()
	return nil
}

func writeAtomic(path string, b []byte) error {
	var e error
	if e = os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".operations-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_ = f.Chmod(0600)
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e == nil {
		e = os.Rename(f.Name(), path)
	}
	return e
}

// Deliver runs outside Store locks, with a short timeout and no redirect or
// environment proxy. Failure is visible and retried with a bounded cooldown.
func (s *Store) Deliver(ctx context.Context) {
	s.mu.Lock()
	now := time.Now()
	c := s.data.Settings
	if !c.Enabled || now.Before(c.MaintenanceUntil) {
		s.pending = nil
		s.retryBatch = nil
		s.mu.Unlock()
		return
	}
	if s.sendCancel != nil || (len(s.pending) == 0 && len(s.retryBatch) == 0) || now.Sub(s.lastDelivery) < time.Minute {
		s.mu.Unlock()
		return
	}
	if len(s.retryBatch) == 0 {
		s.retryBatch = append([]Event{}, s.pending...)
		s.pending = nil
		s.deliveryAttempts = 0
	}
	batch := append([]Event{}, s.retryBatch...)
	generation := s.generation
	s.lastDelivery = now
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	s.sendCancel = cancel
	s.mu.Unlock()
	defer cancel()
	payload, _ := json.Marshal(map[string]any{"source": "s2l", "events": batch})
	req, e := http.NewRequestWithContext(ctx, "POST", c.Webhook, bytes.NewReader(payload))
	if e == nil {
		req.Header.Set("Content-Type", "application/json")
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
	}
	tr := &http.Transport{Proxy: nil, MaxResponseHeaderBytes: 8192}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if s.client != nil {
		client = s.client
	}
	ok := false
	if e == nil {
		res, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
			res.Body.Close()
			ok = res.StatusCode >= 200 && res.StatusCode < 300
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if generation != s.generation {
		return
	}
	s.sendCancel = nil
	if ctx.Err() != nil && ctx.Err() == context.Canceled {
		return
	}
	if ok {
		s.retryBatch = nil
		s.delivery = "已发送"
		s.deliveryAttempts = 0
	} else {
		s.deliveryAttempts++
		s.delivery = "发送失败，将在冷却后重试"
		if s.deliveryAttempts >= 5 {
			s.retryBatch = nil
			s.deliveryAttempts = 0
			s.delivery = "连续发送失败，本批已停止重试；事件仍保留在本地"
		}
	}
}

func fresh(at, now time.Time) bool {
	return !at.IsZero() && now.Sub(at) <= 3*time.Minute && at.Sub(now) < time.Minute
}
func (s *Store) trimIncidents() {
	if len(s.data.Incidents) <= 500 {
		return
	}
	sort.SliceStable(s.data.Incidents, func(i, j int) bool {
		a, b := s.data.Incidents[i], s.data.Incidents[j]
		if a.Resolved.IsZero() != b.Resolved.IsZero() {
			return a.Resolved.IsZero()
		}
		return a.Updated.After(b.Updated)
	})
	s.data.Incidents = s.data.Incidents[:500]
}

func decided(state string) bool {
	switch state {
	case "healthy", "degraded", "restricted", "unavailable", "unstable", "unsupported":
		return true
	}
	return false
}

// Use fixed labels only. Probe errors and endpoints can contain private input.
func failureStageLabel(stage string) string {
	switch stage {
	case "socks-auth-rejected":
		return "上游拒绝 SOCKS5 账号密码"
	case "socks-auth":
		return "SOCKS5 协商或认证失败或超时"
	case "proxy-connect":
		return "节点连接失败或超时"
	case "target-connect":
		return "目标连接失败或超时"
	case "tls":
		return "TLS 握手失败"
	case "http":
		return "HTTP 响应失败"
	case "cancelled", "timeout", "timeout-or-cancelled":
		return "检测超时或取消"
	case "dns-response", "exchange", "exchange-or-response":
		return "DNS 交换或响应异常"
	default:
		return ""
	}
}
