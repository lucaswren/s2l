package api

import (
	"bytes"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/lucaswren/s2l/internal/model"
	"github.com/lucaswren/s2l/internal/service"
	"github.com/lucaswren/s2l/internal/store"
)

// Server HTTP API + 静态前端
type Server struct {
	applyManagement func(model.ManagementAccess) error
	store           *store.Store
	svc             *service.MappingService
	webFS           fs.FS // web/dist 内容；可为 nil（仅 API）
	settingsMu      sync.Mutex
	mutationMu      sync.Mutex
	authMu          sync.RWMutex
	configPath      string
	adminUser       string
	uiLanguage      string
	adminPass       string
	sessions        map[[32]byte]webSession
	loginAttempts   map[string]loginAttempt
	debugExports    chan struct{}
	networkTests    chan struct{}
	timeSettings    chan struct{}
	updateTasks     chan struct{}
	updateGate      sync.RWMutex
	updateStatePath string
}

func NewServer(st *store.Store, svc *service.MappingService, webFS fs.FS, credentials ...string) *Server {
	s := &Server{store: st, svc: svc, webFS: webFS, debugExports: make(chan struct{}, 2), networkTests: make(chan struct{}, 2), timeSettings: make(chan struct{}, 1), updateTasks: make(chan struct{}, 1), updateStatePath: "/var/lib/s2l/web-update/job.json"}
	if svc != nil {
		s.applyManagement = svc.SetManagementAccess
	}
	if len(credentials) >= 2 {
		s.adminUser, s.adminPass = credentials[0], credentials[1]
		if svc != nil {
			svc.AddEvidenceSecret(s.adminPass)
		}
	}
	return s
}

// Handler 返回根 http.Handler
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/status", s.handleAuthStatus)
	mux.HandleFunc("/api/auth/login", s.handleLogin)
	mux.HandleFunc("/api/auth/logout", s.handleLogout)
	mux.HandleFunc("/api/backups", s.handleBackups)
	mux.HandleFunc("/api/backups/preview", s.handleBackupRestore)
	mux.HandleFunc("/api/backups/restore", s.handleBackupRestore)
	mux.HandleFunc("/api/debug", s.handleDebug)
	mux.HandleFunc("/api/debug/analysis", s.handleDebugAnalysis)
	mux.HandleFunc("/api/debug/export", s.handleDebugExport)
	mux.HandleFunc("/api/evidence", s.handleEvidence)
	mux.HandleFunc("/api/evidence/export", s.handleEvidenceExport)

	mux.HandleFunc("/api/nodes", s.handleNodes)
	mux.HandleFunc("/api/nodes/import", s.handleImportNodes)
	mux.HandleFunc("/api/nodes/", s.handleNodeByID)
	mux.HandleFunc("/api/mappings", s.handleMappings)
	mux.HandleFunc("/api/mappings/import", s.handleImportMappings)
	mux.HandleFunc("/api/mappings/", s.handleMappingByID)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/history", s.handleHistory)
	mux.HandleFunc("/api/operations", s.handleOperations)
	mux.HandleFunc("/api/sessions/disconnect", s.handleSessions)
	mux.HandleFunc("/api/metrics", s.handleMetrics)
	mux.HandleFunc("/api/settings/ppp-management", s.handlePPPManagement)
	mux.HandleFunc("/api/settings", s.handleSettings)
	mux.HandleFunc("/api/settings/language", s.handleLanguage)
	mux.HandleFunc("/api/settings/time", s.handleTimeSettings)
	mux.HandleFunc("/api/settings/update", s.handleUpdate)
	mux.HandleFunc("/api/settings/account", s.handleAccount)
	mux.HandleFunc("/api/settings/ssh", s.handleSSH)
	mux.HandleFunc("/api/settings/web-port", s.handleWebPort)
	mux.HandleFunc("/api/settings/ssh-password", s.handleSSHPassword)
	mux.HandleFunc("/api/settings/ipsec", s.handleIPsec)
	mux.HandleFunc("/api/settings/vpn-address", s.handleVPNAddress)
	mux.HandleFunc("/api/dial-timeline", s.handleDialTimeline)

	if s.webFS != nil {
		fileServer := http.FileServer(http.FS(s.webFS))
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
				http.NotFound(w, r)
				return
			}
			// Revalidate the entry document after upgrades; missing bundles must
			// return 404 rather than HTML with a misleading successful response.
			w.Header().Set("Cache-Control", "no-cache")
			// SPA fallback：文件不存在时回退 index.html
			path := strings.TrimPrefix(r.URL.Path, "/")
			if path == "" {
				path = "index.html"
			}
			if f, err := s.webFS.Open(path); err == nil {
				_ = f.Close()
				fileServer.ServeHTTP(w, r)
				return
			}
			if strings.HasPrefix(r.URL.Path, "/assets/") || strings.Contains(path, ".") {
				http.NotFound(w, r)
				return
			}
			r2 := r.Clone(r.Context())
			r2.URL.Path = "/"
			fileServer.ServeHTTP(w, r2)
		})
	} else {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]string{
				"name":    "S2L",
				"message": "S2L management API; build and embed web/dist to enable the web interface",
			})
		})
	}

	return s.withAuth(s.withUpdateProtection(s.withAudit(s.withMutations(mux))))
}

// Buffer non-streaming JSON replies until configuration locks are released.
type mutationResponse struct {
	header http.Header
	code   int
	bytes.Buffer
}

func (w *mutationResponse) Header() http.Header { return w.header }
func (w *mutationResponse) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}

// Validation and writes share the lifecycle lock with configuration edits.
func (s *Server) withMutations(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimRight(r.URL.Path, "/")
		resource := r.URL.Path == "/api/nodes" || strings.HasPrefix(r.URL.Path, "/api/nodes/") ||
			r.URL.Path == "/api/mappings" || strings.HasPrefix(r.URL.Path, "/api/mappings/")
		isAction := strings.Count(path, "/") == 4
		if !resource || (r.Method != http.MethodPost && r.Method != http.MethodDelete) || isAction && (strings.HasSuffix(path, "/speedtest") || strings.HasSuffix(path, "/network-test") || strings.HasSuffix(path, "/connections")) {
			next.ServeHTTP(w, r)
			return
		}
		lifecycle := strings.HasPrefix(r.URL.Path, "/api/mappings/") &&
			(r.Method == http.MethodDelete || isAction && strings.HasSuffix(path, "/action"))
		if lifecycle {
			next.ServeHTTP(w, r)
			return
		}
		// Do not hold configuration or lifecycle locks across socket I/O.
		if r.Method == http.MethodPost && r.Body != nil {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			r.Body.Close()
			if err != nil {
				writeError(w, 400, "invalid request body")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		s.lockedMutation(w, r, func(out http.ResponseWriter) { next.ServeHTTP(out, r) })
	})
}

func (s *Server) lockedMutation(w http.ResponseWriter, r *http.Request, handle func(http.ResponseWriter)) {
	out := &mutationResponse{header: w.Header()}
	apply := func() {
		if r.Context().Err() != nil {
			writeError(out, 408, "request canceled")
			return
		}
		handle(out)
	}
	func() {
		s.mutationMu.Lock()
		defer s.mutationMu.Unlock()
		if s.svc != nil {
			s.svc.SynchronizeState(apply)
		} else {
			apply()
		}
	}()
	if out.code != 0 {
		w.WriteHeader(out.code)
	}
	_, _ = w.Write(out.Bytes())
}

func (s *Server) withAuth(next http.Handler) http.Handler {

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
			if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
				if origin := r.Header.Get("Origin"); origin != "" {
					u, err := url.Parse(origin)
					if err != nil || u.User != nil || u.Host != r.Host || (u.Scheme != "http" && u.Scheme != "https") {
						writeError(w, http.StatusForbidden, "cross-site API changes are not allowed")
						return
					}
				}
				if r.Method != http.MethodDelete {
					mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
					if err != nil || mediaType != "application/json" {
						writeError(w, http.StatusUnsupportedMediaType, "application/json is required")
						return
					}
				}
			}
		}
		s.authMu.RLock()
		adminUser, adminPass := s.adminUser, s.adminPass
		s.authMu.RUnlock()
		if adminUser == "" || adminPass == "" {
			next.ServeHTTP(w, r)
			return
		}
		// The login shell is public; every management API still authenticates here.
		if !strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api/auth/status" || r.URL.Path == "/api/auth/login" || r.URL.Path == "/api/auth/logout" {
			next.ServeHTTP(w, r)
			return
		}
		if !s.authenticated(r) {
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		next.ServeHTTP(w, r)
	})
}
