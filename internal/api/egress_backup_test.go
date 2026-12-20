package api

import (
	"encoding/json"
	"fmt"
	"github.com/lucaswren/s2l/internal/model"
	"github.com/lucaswren/s2l/internal/service"
	"github.com/lucaswren/s2l/internal/store"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSwitchEgressPersistsRestorePolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, e := store.New(path)
	if e != nil {
		t.Fatal(e)
	}
	h := NewServer(st, nil, nil).Handler()
	post := func(route, data string) string {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", route, strings.NewReader(data))
		r.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	post("/api/nodes", `{"id":"n","egress":"wan","wan_interface":"eth0"}`)
	post("/api/mappings", `{"id":"m","node_id":"n","tun_name":"tun101","table_id":101,"subnet":"10.0.101.0/24","l2tp_user":"u","l2tp_pass":"fixture","dns_mode":"tcp","dns_tcp_address":"192.0.2.1:53"}`)
	proxy := `{"id":"n","egress":"socks5","addr":"127.0.0.1:1080"}`
	if preview := post("/api/nodes?preview=1", proxy); !strings.Contains(preview, "DNS") || !strings.Contains(preview, "UDP") {
		t.Fatal("no egress policy warning")
	}
	post("/api/nodes", proxy)
	fresh, e := store.New(path)
	if e != nil {
		t.Fatal(e)
	}
	m, _ := fresh.GetMapping("m")
	restored := store.RestoreTarget(fresh.Snapshot()).Mappings[0]
	if m.DNSMode != "auto" || m.DNSTCPAddress != "" || m.UDPPolicy != "reject" || m != restored {
		t.Fatal("switch did not persist restore policy")
	}
	post("/api/nodes", `{"id":"n","egress":"wan","wan_interface":"eth0"}`)
	m, _ = st.GetMapping("m")
	if m.UDPPolicy != "reject" {
		t.Fatal("UDP opened on WAN transition")
	}
}

type pausedWriter struct {
	*httptest.ResponseRecorder
	started, release chan struct{}
}

func (w *pausedWriter) Write(p []byte) (int, error) {
	close(w.started)
	<-w.release
	return w.ResponseRecorder.Write(p)
}
func TestBackupPreviewDoesNotBlockMutations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, e := store.New(path)
	if e != nil {
		t.Fatal(e)
	}
	if err := st.UpsertNode(model.SocksNode{ID: "n", Addr: "127.0.0.1:1080"}); err != nil {
		t.Fatal(err)
	}
	b, e := st.CreateBackup()
	if e != nil {
		t.Fatal(e)
	}
	svc := service.NewMappingService(st, nil, nil, nil)
	s := NewServer(st, svc, nil)
	w := &pausedWriter{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	r := httptest.NewRequest("POST", "/api/backups/preview", strings.NewReader(fmt.Sprintf(`{"id":%q}`, b.ID)))
	r.Header.Set("Content-Type", "application/json")
	finished := make(chan struct{})
	go func() { defer close(finished); s.Handler().ServeHTTP(w, r) }()
	select {
	case <-w.started:
	case <-time.After(time.Second):
		t.Fatal("preview stalled")
	}
	lock := s.mutationMu.TryLock()
	if lock {
		s.mutationMu.Unlock()
	}
	done := make(chan struct{})
	go func() { svc.SynchronizeState(func() { close(done) }) }()
	select {
	case <-done:
		if !lock {
			t.Error("mutation lock held during preview write")
		}
	case <-time.After(time.Second):
		t.Error("state gate held during preview write")
	}
	close(w.release)
	<-finished
	<-done
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	if e := os.Rename(path, path+".moved"); e != nil {
		t.Fatal(e)
	}
	fresh, e := store.New(path)
	if e != nil {
		t.Fatal(e)
	}
	backups, e := fresh.ListBackups()
	if e != nil {
		t.Fatal(e)
	}
	if len(backups) == 0 || len(fresh.ListNodes()) != 0 || fresh.RecoveryNotice() == "" {
		t.Fatal("missing primary needs explicit recovery")
	}
	backup, e := fresh.ReadBackup(b.ID)
	if e != nil {
		t.Fatal(e)
	}
	if e = fresh.Restore(backup.State, store.Revision(fresh.Snapshot())); e != nil || fresh.RecoveryNotice() != "" || len(fresh.ListNodes()) != 1 {
		t.Fatal("manual restore", e)
	}
}

func TestReadinessKeepsOnlyLocalEvidence(t *testing.T) {
	st := model.SystemStatus{SingboxPIDs: map[string]int{}, UpstreamHealth: map[string]model.UpstreamHealth{}}
	for i := range 252 {
		id := fmt.Sprintf("%0128d", i)
		tun := fmt.Sprintf("tun%d", i)
		st.Mappings = append(st.Mappings, model.TunnelMapping{ID: id, TunName: tun, Status: "running", L2TPPass: "fixture", DNSDoHURL: strings.Repeat("x", 2048)})
		st.SingboxPIDs[tun] = i + 1
		st.UpstreamHealth[id] = model.UpstreamHealth{LocalState: "healthy", State: "unavailable"}
	}
	b, err := json.Marshal(readinessStatus(st, true))
	if err != nil || len(b) > 256<<10 || strings.Contains(string(b), "fixture") || strings.Contains(string(b), "dns_doh") {
		t.Fatal("unexpected readiness payload", err, len(b))
	}
	var result model.SystemStatus
	if err = json.Unmarshal(b, &result); err != nil || len(result.Mappings) != 252 {
		t.Fatal("missing mappings", err)
	}
	for _, m := range result.Mappings {
		if m.Status != "running" || result.UpstreamHealth[m.ID].LocalState != "healthy" || result.SingboxPIDs[m.TunName] <= 0 {
			t.Fatal("local evidence missing")
		}
	}
}

func TestNodeRevisionTracksLinkedMappings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, e := store.New(path)
	if e != nil {
		t.Fatal(e)
	}
	h := NewServer(st, nil, nil).Handler()
	call := func(method, url, data, tag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, url, strings.NewReader(data))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("If-Match", tag)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 && w.Code != 409 {
			t.Fatal(url, w.Code)
		}
		return w
	}
	call("POST", "/api/nodes", `{"id":"n","egress":"wan","wan_interface":"eth0"}`, "")
	tag := call("GET", "/api/nodes/n", "", "").Header().Get("ETag")
	if tag == "" {
		t.Fatal("etag")
	}
	proxy := `{"id":"n","egress":"socks5","addr":"127.0.0.1:1080"}`
	p := call("POST", "/api/nodes?preview=1", proxy, tag)
	if p.Header().Get("ETag") != tag || !strings.Contains(p.Body.String(), `"affected":[]`) {
		t.Fatal("initial preview")
	}
	call("POST", "/api/mappings", `{"id":"m","node_id":"n","tun_name":"tun101","table_id":101,"subnet":"10.0.101.0/24","l2tp_user":"u","l2tp_pass":"fixture","dns_mode":"tcp","dns_tcp_address":"192.0.2.1:53"}`, "")
	before, _ := st.GetMapping("m")
	w := call("POST", "/api/nodes", proxy, tag)
	after, _ := st.GetMapping("m")
	if w.Code != 409 || before != after || before.DNSMode != "tcp" {
		t.Fatal("stale preview rewrote new mapping")
	}
	tag = call("GET", "/api/nodes/n", "", "").Header().Get("ETag")
	before.DNSTCPAddress = "192.0.2.2:53"
	if e := st.UpsertMapping(before); e != nil {
		t.Fatal(e)
	}
	if call("POST", "/api/nodes", proxy, tag).Code != 409 {
		t.Fatal("linked edit not detected")
	}
	tag = call("GET", "/api/nodes/n", "", "").Header().Get("ETag")
	if e := st.DeleteMapping("m"); e != nil {
		t.Fatal(e)
	}
	if call("POST", "/api/nodes", proxy, tag).Code != 409 {
		t.Fatal("linked removal not detected")
	}
	tag = call("GET", "/api/nodes/n", "", "").Header().Get("ETag")
	if e := st.UpsertNode(model.SocksNode{ID: "other", Addr: "127.0.0.1:1080"}); e != nil {
		t.Fatal(e)
	}
	if call("POST", "/api/nodes", proxy, tag).Code != 200 {
		t.Fatal("unrelated edit caused conflict")
	}
}

func TestBackupDeleteRespondsOutsideMutationLock(t *testing.T) {
	st, e := store.New(filepath.Join(t.TempDir(), "state.json"))
	if e != nil {
		t.Fatal(e)
	}
	b, e := st.CreateBackup()
	if e != nil {
		t.Fatal(e)
	}
	s := NewServer(st, nil, nil)
	for _, want := range []int{200, 409} {
		w := &pausedWriter{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
		r := httptest.NewRequest("DELETE", "/api/backups", strings.NewReader(fmt.Sprintf(`{"ids":[%q]}`, b.ID)))
		r.Header.Set("Content-Type", "application/json")
		done := make(chan struct{})
		go func() { defer close(done); s.Handler().ServeHTTP(w, r) }()
		select {
		case <-w.started:
		case <-time.After(time.Second):
			close(w.release)
			t.Fatal("timeout")
		}
		free := s.mutationMu.TryLock()
		if free {
			s.mutationMu.Unlock()
		}
		close(w.release)
		<-done
		if w.Code != want || !free {
			t.Fatal("delete response held lock or failed", w.Code)
		}
	}
}

func TestMappingPlanBindsTargetAndEffectivePolicy(t *testing.T) {
	st, e := store.New(filepath.Join(t.TempDir(), "state.json"))
	if e != nil {
		t.Fatal(e)
	}
	h := NewServer(st, nil, nil).Handler()
	call := func(method, url, data, tag string, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, url, strings.NewReader(data))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("If-Match", tag)
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatal(url, w.Code, want)
		}
		return w.Header().Get("ETag")
	}
	const save = "/api/mappings"
	const preview = save + "?preview=1"
	wan := `{"id":"n","egress":"wan","wan_interface":"eth0"}`
	proxy := `{"id":"n","addr":"127.0.0.1:1080"}`
	call("POST", "/api/nodes", wan, "", 200)
	m := `{"id":"m","node_id":"n","tun_name":"tun101","table_id":101,"subnet":"10.0.101.0/24","l2tp_user":"u","l2tp_pass":"fixture","udp_policy":"reject","dns_mode":"auto"}`
	create := strings.Replace(m, `"id":"m",`, "", 1)
	plan := call("POST", preview, create, "", 200)
	if plan == "" {
		t.Fatal("missing plan")
	}
	call("POST", "/api/nodes", proxy, "", 200)
	call("POST", save, create, plan, 409)
	call("POST", "/api/nodes", wan, "", 200)
	call("POST", save, m, "", 200)
	rev := call("GET", save+"/m", "", "", 200)
	edit := strings.Replace(m, `"dns_mode":"auto"`, `"dns_mode":"tcp","dns_tcp_address":"192.0.2.1:53"`, 1)
	plan = call("POST", preview, edit, rev, 200)
	call("POST", "/api/nodes", proxy, "", 200)
	call("POST", save, edit, rev, 409)
	call("POST", save, edit, plan, 409)
	call("POST", "/api/nodes", strings.Replace(wan, `"n"`, `"b"`, 1), "", 200)
	rev = call("GET", save+"/m", "", "", 200)
	switchNode := strings.Replace(edit, `"node_id":"n"`, `"node_id":"b"`, 1)
	plan = call("POST", preview, switchNode, rev, 200)
	call("POST", "/api/nodes", `{"id":"b","egress":"wan","wan_interface":"eth1"}`, "", 200)
	call("POST", save, switchNode, plan, 409)
	plan = call("POST", preview, switchNode, rev, 200)
	call("POST", save, strings.Replace(switchNode, "192.0.2.1", "192.0.2.2", 1), plan, 409)
	call("POST", save, switchNode, plan, 200)
	if got, _ := st.GetMapping("m"); got.NodeID != "b" || got.DNSMode != "tcp" {
		t.Fatal("valid plan not committed")
	}
	create = strings.NewReplacer("tun101", "tun102", "10.0.101.", "10.0.102.", ":101,", ":102,", `"u"`, `"u2"`).Replace(create)
	plan = call("POST", preview, create, "", 200)
	call("POST", save, create, plan, 200)
}
