package api

import (
	"net/http"
	"time"

	"github.com/lucaswren/s2l/internal/buildinfo"
	"github.com/lucaswren/s2l/internal/model"
)

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if s.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "mapping service unavailable")
		return
	}
	st := s.svc.CachedStatus()
	if r.Header.Get("X-S2L-Status") == "readiness" {
		ready := readinessStatus(st, s.svc.StartupComplete())
		ready["recovery_pending"] = s.store.RecoveryPending()
		writeJSON(w, http.StatusOK, ready)
		return
	}
	mappings := redactMappings(st.Mappings)
	if mappings == nil {
		mappings = []model.TunnelMapping{}
	}
	traffic := st.TunTraffic
	if traffic == nil {
		traffic = []model.TunTraffic{}
	}
	pids := st.SingboxPIDs
	if pids == nil {
		pids = map[string]int{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"build":                  buildinfo.Current(),
		"host_stats":             st.HostStats,
		"collected_at":           st.CollectedAt,
		"sessions":               st.Sessions,
		"sessions_error":         st.SessionsError,
		"sessions_checked_at":    st.SessionsCheckedAt,
		"startup_complete":       s.svc.StartupComplete(),
		"configuration_recovery": s.store.RecoveryNotice(),
		"upstream_health":        st.UpstreamHealth,
		"uptime_sec":             int64(st.Uptime / time.Second),
		"mappings":               mappings,
		"tun_traffic":            traffic,
		"singbox_pids":           pids,
	})
}

// Limit upgrade checks to the local evidence consumed by verify_update.py.
func readinessStatus(st model.SystemStatus, complete bool) map[string]any {
	mappings := make([]map[string]string, 0, len(st.Mappings))
	health := make(map[string]map[string]string, len(st.Mappings))
	pids := make(map[string]int, len(st.Mappings))
	for _, m := range st.Mappings {
		mappings = append(mappings, map[string]string{"id": m.ID, "tun_name": m.TunName, "status": m.Status})
		if h, ok := st.UpstreamHealth[m.ID]; ok {
			health[m.ID] = map[string]string{"local_state": h.LocalState}
		}
		if pid, ok := st.SingboxPIDs[m.TunName]; ok {
			pids[m.TunName] = pid
		}
	}
	return map[string]any{"startup_complete": complete, "mappings": mappings, "upstream_health": health, "singbox_pids": pids}
}
