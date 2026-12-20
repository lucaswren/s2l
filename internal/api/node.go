package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/lucaswren/s2l/internal/model"
	"github.com/lucaswren/s2l/internal/store"
	"github.com/lucaswren/s2l/internal/validation"
)

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, redactNodes(s.store.ListNodes()))
	case http.MethodPost:
		s.createOrUpdateNode(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleNodeByID(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/nodes/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	id := parts[0]

	if len(parts) == 2 && parts[1] == "network-test" {
		s.handleNodeNetworkTest(w, r, id)
		return
	}
	// POST /api/nodes/{id}/speedtest
	if len(parts) == 2 && parts[1] == "speedtest" {
		s.handleNodeSpeedTest(w, r, id)
		return
	}
	if len(parts) != 1 {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	switch r.Method {
	case http.MethodGet:
		n, revision, ok := s.store.NodeForEdit(id)
		if !ok {
			writeError(w, http.StatusNotFound, "node not found")
			return
		}
		w.Header().Set("ETag", strconv.Quote(revision))
		if r.URL.Query().Get("confirm-delete") == "1" {
			writeJSON(w, 200, redactNode(n))
		} else {
			writeJSON(w, 200, n)
		}
	case http.MethodDelete:
		if _, revision, ok := s.store.NodeForEdit(id); ok && !matchesNodeRevision(w, r, revision) {
			return
		}
		if err := committedResult(w, s.store.DeleteNode(id)); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"ok": "deleted"})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func matchesNodeRevision(w http.ResponseWriter, r *http.Request, revision string) bool {
	if expected := r.Header.Get("If-Match"); expected != "" && expected != strconv.Quote(revision) {
		writeError(w, 409, "配置已被其他页面修改，请重新打开编辑后再保存")
		return false
	}
	return true
}

func (s *Server) createOrUpdateNode(w http.ResponseWriter, r *http.Request) {
	var n model.SocksNode
	if err := decodeJSON(r, &n); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	n.Name = strings.TrimSpace(n.Name)
	n.Addr = strings.TrimSpace(n.Addr)
	if err := validation.WANBindings([]model.SocksNode{n}, s.store.ListMappings()); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	if err := validateSocksNode(n); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if n.Name == "" {
		n.Name = n.Addr
		if n.IsWAN() {
			n.Name = "WAN " + n.WANInterface
		}
	}
	if n.ID == "" {
		n.ID = newID("node_")
	}
	old, revision, exists := s.store.NodeForEdit(n.ID)
	if !exists && n.ID == "import" {
		writeError(w, 400, "reserved id")
		return
	}
	if !exists && r.Header.Get("If-Match") != "" {
		writeError(w, 409, "配置已删除，请重新加载列表")
		return
	}
	if exists && !matchesNodeRevision(w, r, revision) {
		return
	}
	if !validGroup(n.Group) {
		writeError(w, 400, "分组名称无效")
		return
	}
	if exists && r.URL.Query().Get("preview") == "1" {
		w.Header().Set("ETag", strconv.Quote(revision))
	}
	if s.previewChange(w, r, old, n, n.ID) {
		return
	}
	if err := committedResult(w, s.store.UpsertNodeIf(n, revision)); err != nil {
		if errors.Is(err, store.ErrChanged) {
			writeError(w, 409, "配置已被其他页面修改，请重新打开编辑后再保存")
			return
		}
		if errors.Is(err, store.ErrNodeInUse) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, redactNode(n))
}
