package api

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lucaswren/s2l/internal/model"
	"github.com/lucaswren/s2l/internal/store"
)

func TestBackupCleanupRequiresSessionAndSameOrigin(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.CreateBackup()
	if err != nil {
		t.Fatal(err)
	}
	h := NewServer(st, nil, nil, "admin", "cleanup-password-123").Handler()
	cookie := testLogin(t, h, "admin", "cleanup-password-123")
	for _, tc := range []struct {
		auth   bool
		origin string
		code   int
	}{{false, "", 401}, {true, "https://foreign.example", 403}, {true, "", 200}} {
		r := httptest.NewRequest("DELETE", "https://admin.example/api/backups", strings.NewReader(`{"ids":["`+b.ID+`"]}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", tc.origin)
		if tc.auth {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Fatal(w.Code, w.Body.String())
		}
		if tc.code != 200 {
			if _, err := st.ReadBackup(b.ID); err != nil {
				t.Fatal("unauthorized deletion", err)
			}
		}
	}
}

func TestCleanupRequiresExplicitLastConfirmation(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = st.UpsertNode(model.SocksNode{ID: "n", Addr: "test.invalid:1080"}); err != nil {
		t.Fatal(err)
	}
	item, err := st.CreateBackup()
	if err != nil {
		t.Fatal(err)
	}
	h := NewServer(st, nil, nil).Handler()
	for _, tc := range []struct {
		flags string
		code  int
	}{{"", 409}, {`,"bulk":true`, 409}, {`,"bulk":true,"confirm_last":true`, 409}, {`,"confirm_last":true`, 200}} {
		r := httptest.NewRequest("DELETE", "/api/backups", strings.NewReader(`{"ids":["`+item.ID+`"]`+tc.flags+`}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Fatal(tc.flags, w.Code)
		}
	}
}
