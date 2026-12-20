package api

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucaswren/s2l/internal/model"
	"github.com/lucaswren/s2l/internal/service"
	"github.com/lucaswren/s2l/internal/store"
)

func TestConditionalDeletionAndLegacyImportID(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := NewServer(st, nil, nil).Handler()
	call := func(method, path, body, rev, status string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("If-Match", rev)
		r.Header.Set("X-Expected-Status", status)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s got %d, want %d", method, path, w.Code, want)
		}
		return w
	}
	call("POST", "/api/nodes", `{"id":"import","addr":"127.0.0.1:1080"}`, "", "", 400)
	n := model.SocksNode{ID: "import", Addr: "127.0.0.1:1080", Password: "fixture-only"}
	if err := st.UpsertNode(n); err != nil {
		t.Fatal(err)
	}
	path := "/api/nodes/import"
	w := call("GET", path+"?confirm-delete=1", "", "", "", 200)
	rev := w.Header().Get("ETag")
	if rev == "" || strings.Contains(w.Body.String(), n.Password) {
		t.Fatal("invalid confirmation")
	}
	n.Name = "changed"
	if err := st.UpsertNode(n); err != nil {
		t.Fatal(err)
	}
	call("DELETE", path, "", rev, "", 409)
	rev = call("GET", path, "", "", "", 200).Header().Get("ETag")
	call("DELETE", path, "", rev, "", 200)
	if _, ok := st.GetNode(n.ID); ok {
		t.Fatal("legacy delete failed")
	}
	m := model.TunnelMapping{ID: "import", Status: model.StatusRunning, L2TPPass: "fixture-only"}
	if err := st.UpsertMapping(m); err != nil {
		t.Fatal(err)
	}
	path = "/api/mappings/import"
	w = call("GET", path+"?confirm-delete=1", "", "", "", 200)
	if strings.Contains(w.Body.String(), m.L2TPPass) {
		t.Fatal("password in preview")
	}
	h = NewServer(st, service.NewMappingService(st, nil, nil, nil), nil).Handler()
	// A stale request must return before calling the (nil) runtime managers.
	call("DELETE", path, "", w.Header().Get("ETag"), "stopped", 409)
	call("DELETE", path, "", `"stale"`, "running", 409)
}

func TestImportIdentityUpdatesWithinBatch(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	a := model.SocksNode{ID: "a", Addr: "127.0.0.1:1080"}
	b := a
	b.Username = "other"
	c := a
	c.ID = ""
	d := b
	d.ID = ""
	err = st.ApplyImport(func(stage *store.Store) {
		r := importNodes(stage, importNodesReq{Nodes: []model.SocksNode{a, b, c, d}})
		if r.Created != 2 || r.Updated != 2 || r.Skipped != 0 {
			t.Fatal(r.Created, r.Updated, r.Skipped)
		}
	})
	if err != nil || len(st.ListNodes()) != 2 {
		t.Fatal(err)
	}
}

type slowBody struct {
	io.Reader
	started chan struct{}
}

func (b *slowBody) Read(p []byte) (int, error) {
	if b.started != nil {
		close(b.started)
		b.started = nil
	}
	return b.Reader.Read(p)
}
func TestSlowBodyDoesNotOwnMutationLock(t *testing.T) {
	s := NewServer(nil, nil, nil)
	h := s.withMutations(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	reader, writer := io.Pipe()
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/nodes", &slowBody{reader, started}))
	}()
	defer func() { writer.Close(); <-done }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("request body was not read")
	}
	if !s.mutationMu.TryLock() {
		t.Fatal("slow client blocked writes")
	}
	s.mutationMu.Unlock()
}

func BenchmarkImportNodes(b *testing.B) {
	for _, count := range []int{250, 500, 1000, 2000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			req := importNodesReq{}
			for i := range count {
				req.Nodes = append(req.Nodes, model.SocksNode{Addr: fmt.Sprintf("127.0.0.1:%d", i+1)})
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				st, err := store.New(filepath.Join(b.TempDir(), "state.json"))
				if err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if err := st.ApplyImport(func(stage *store.Store) {
					if importNodes(stage, req).Created != count {
						b.Fatal("missing rows")
					}
				}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
