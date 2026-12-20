package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lucaswren/s2l/internal/debuglog"
	"github.com/lucaswren/s2l/internal/evidence"
	"github.com/lucaswren/s2l/internal/history"
	"github.com/lucaswren/s2l/internal/l2tp"
	"github.com/lucaswren/s2l/internal/lockutil"
	"github.com/lucaswren/s2l/internal/model"
	"github.com/lucaswren/s2l/internal/network"
	"github.com/lucaswren/s2l/internal/operations"
	"github.com/lucaswren/s2l/internal/singbox"
	"github.com/lucaswren/s2l/internal/store"
	"github.com/lucaswren/s2l/internal/validation"
)

const concurrentStarts = 3

// MappingService 编排「sing-box + 网络规则 + L2TP」整条链路
type MappingService struct {
	store           *store.Store
	singbox         *singbox.Manager
	net             *network.Controller
	l2tp            *l2tp.Manager
	startedAt       time.Time
	shuttingDown    bool
	startupComplete bool
	probes          nodeProbeCache
	history         *history.Store
	operations      *operations.Store
	sessions        sessionTracker
	sessionRefresh  chan struct{}
	snapshotDirty   atomic.Bool
	snapshotMu      sync.Mutex
	snapshot        model.SystemStatus
	snapshotAt      time.Time
	peerMu          sync.Mutex
	peers           []model.PPPSession
	peersAt         time.Time
	peersError      string

	mu              sync.Mutex
	stateGate       sync.RWMutex // state edits exclude lifecycle work; independent mappings share read access
	operationMu     sync.Mutex
	operationLocks  map[string]*mappingLock
	startSlots      chan struct{}
	lifecycleMu     sync.Mutex // xl2tpd configuration and persisted active set form one transaction
	inflight        map[string]bool
	health          map[string]*healthRecord
	evidence        *evidence.Recorder
	evidenceMu      sync.Mutex
	evidenceSecrets []string
}

func NewMappingService(
	st *store.Store,
	sb *singbox.Manager,
	netCtrl *network.Controller,
	l2tpMgr *l2tp.Manager,
) *MappingService {
	s := &MappingService{
		store:          st,
		startSlots:     make(chan struct{}, concurrentStarts),
		operations:     operations.New(filepath.Join(st.DataDir(), "operations.json")),
		history:        history.New(filepath.Join(st.DataDir(), "health-history.json")),
		singbox:        sb,
		net:            netCtrl,
		sessionRefresh: make(chan struct{}, 1),
		l2tp:           l2tpMgr,
		startedAt:      time.Now(),
		health:         make(map[string]*healthRecord),
		inflight:       make(map[string]bool),
	}
	s.evidence = s.newEvidence()
	return s
}

// EnsureL2TP 启动时修复 xl2tpd.conf（清除历史 # 注释损坏配置）并尝试拉起服务
func (s *MappingService) EnsureL2TP() {
	var active []model.TunnelMapping
	for _, m := range s.store.ListMappings() {
		if m.Status == model.StatusRunning {
			active = append(active, m)
		}
	}
	if err := s.l2tp.SyncConfOnly(active); err != nil {
		debuglog.Default.Printf("l2tp ensure warning: %v", err)
		return
	}
	debuglog.Default.Printf("l2tp: xl2tpd.conf synced")
}

// RestoreRunning 开机/进程重启后，按 state.json 中 status=running 的映射自动拉起
func (s *MappingService) RestoreRunning() { s.RestoreRunningContext(context.Background()) }

func (s *MappingService) RestoreRunningContext(ctx context.Context) {
	var ids []string
	for _, m := range s.store.ListMappings() {
		if m.Status == model.StatusRunning {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		debuglog.Default.Printf("restore: no running mappings to restore")
		return
	}
	debuglog.Default.Printf("restore: bringing up %d mapping(s)...", len(ids))
	jobs := make(chan string)
	var workers sync.WaitGroup
	for range min(concurrentStarts, len(ids)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for id := range jobs {
				restored, err := s.restoreMappingContext(ctx, id)
				if !restored {
					continue
				}
				if err != nil {
					debuglog.Default.Printf("restore: mapping %s failed: %v", id, err)
					continue
				}
				debuglog.Default.Printf("restore: mapping %s ok", id)
			}
		}()
	}
	defer workers.Wait()
	defer close(jobs)
	for _, id := range ids {
		select {
		case jobs <- id:
		case <-ctx.Done():
			return
		}
	}
}

func (s *MappingService) restoreMapping(id string) (bool, error) {
	return s.restoreMappingContext(context.Background(), id)
}

func (s *MappingService) restoreMappingContext(ctx context.Context, id string) (bool, error) {
	if err := lockutil.RLock(ctx, &s.stateGate); err != nil {
		return false, err
	}
	defer s.stateGate.RUnlock()
	unlock, lockErr := s.acquireMappingLock(ctx, id)
	if lockErr != nil {
		return false, lockErr
	}
	defer unlock()
	s.mu.Lock()
	shuttingDown := s.shuttingDown
	alreadyStarted := s.health[id] != nil
	s.mu.Unlock()
	m, ok := s.store.GetMapping(id)
	if !ok || m.Status != model.StatusRunning || shuttingDown || alreadyStarted {
		return false, nil
	}
	err := s.startLocked(ctx, id)
	if err != nil && network.ValidateMapping(m) == nil && m.L2TPUser != "" && m.L2TPPass != "" {
		if _, ok := s.store.GetNode(m.NodeID); ok {
			err = errors.Join(err, s.scheduleStartupRetry(m, err))
		}
	}
	return true, err
}

// SynchronizeState coordinates API state edits with startup and recovery.
// The callback must not call lifecycle methods, which acquire the same lock.
func (s *MappingService) SynchronizeState(change func()) {
	s.stateGate.Lock()
	defer s.stateGate.Unlock()
	change()
}

// Start 启动一条映射：sing-box → 策略路由/iptables → L2TP 账号
func (s *MappingService) Start(id string) error {
	return s.StartContext(context.Background(), id)
}

func (s *MappingService) StartContext(ctx context.Context, id string) error {
	if err := lockutil.RLock(ctx, &s.stateGate); err != nil {
		return err
	}
	defer s.stateGate.RUnlock()
	unlock, lockErr := s.acquireMappingLock(ctx, id)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()
	s.mu.Lock()
	shuttingDown := s.shuttingDown
	s.mu.Unlock()
	if shuttingDown {
		return fmt.Errorf("service is shutting down")
	}
	return s.startLocked(ctx, id)
}

func (s *MappingService) startLocked(ctx context.Context, id string) error {
	defer s.snapshotDirty.Store(true)
	started := time.Now()
	select {
	case s.startSlots <- struct{}{}:
		defer func() { <-s.startSlots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := lockutil.Lock(ctx, &s.lifecycleMu); err != nil {
		return err
	}
	defer func() { debuglog.Default.Printf("startup: mapping %s total=%s", id, time.Since(started)) }()
	defer s.lifecycleMu.Unlock()
	m, ok := s.store.GetMapping(id)
	if !ok {
		return fmt.Errorf("mapping %s not found", id)
	}
	if err := network.ValidateMapping(m); err != nil {
		cause := fmt.Errorf("invalid mapping: %w", err)
		return errors.Join(cause, s.updateMappingStatus(id, model.StatusError, cause.Error()))
	}
	if err := validation.WANBindings(s.store.ListNodes(), s.store.ListMappings()); err != nil {
		return errors.Join(err, s.updateMappingStatus(id, model.StatusError, err.Error()))
	}
	node, ok := s.store.GetNode(m.NodeID)
	if !ok {
		cause := fmt.Errorf("node %s not found", m.NodeID)
		return errors.Join(cause, s.updateMappingStatus(id, model.StatusError, cause.Error()))
	}
	if m.L2TPUser == "" || m.L2TPPass == "" {
		cause := fmt.Errorf("l2tp_user/l2tp_pass required")
		return errors.Join(cause, s.updateMappingStatus(id, model.StatusError, cause.Error()))
	}
	if err := network.CheckResources(m, s.singbox.IsRunning(m.TunName)); err != nil {
		return fmt.Errorf("network resource conflict: %w", err)
	}
	host, _, _ := net.SplitHostPort(node.Addr)
	_, clientSubnet, _ := net.ParseCIDR(m.Subnet)
	if ip := net.ParseIP(host); ip != nil && clientSubnet.Contains(ip) {
		return fmt.Errorf("SOCKS5 endpoint overlaps client subnet")
	}
	s.mu.Lock()
	knownHealthy := s.health[id] != nil && s.health[id].LocalState == "healthy"
	s.mu.Unlock()
	if m.Status == model.StatusRunning && knownHealthy && s.singbox.IsRunning(m.TunName) && network.WaitInterface(m.TunName, 100*time.Millisecond) == nil {
		return nil
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.health, id)
	s.mu.Unlock()

	// 幂等：先清残留（适配开机恢复 / 重复 start）
	if err := s.cleanupRuntime(m); err != nil {
		_ = s.updateMappingStatus(id, model.StatusError, "pre-start cleanup failed; enable Debug, reproduce and export logs")
		return fmt.Errorf("pre-start cleanup: %w", err)
	}

	if node.IsWAN() {
		if err := s.net.EnableWANResetGuard(); err != nil {
			return s.failStart(m, s.activeAfter(m, false), fmt.Errorf("WAN reset guard: %w", err))
		}
	}
	// The per-ID lock and stateGate still reserve this mapping's unique
	// TUN, table and subnet. Only process creation and TUN wait overlap.
	err := s.prepareRuntime(func() error {
		if err := s.singbox.Start(node, m); err != nil {
			return fmt.Errorf("sing-box: %w", err)
		}
		if err := network.WaitInterfaceContext(ctx, m.TunName, 15*time.Second); err != nil {
			return fmt.Errorf("tun: %w; enable Debug and export logs from settings", err)
		}
		return nil
	})
	// Other mappings may have committed or stopped while the lock was released.
	previousActive := s.activeAfter(m, false)
	debuglog.Default.Printf("startup: mapping %s preparation=%s", id, time.Since(started))
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return s.failStart(m, previousActive, err)
	}
	if err := s.net.Setup(m); err != nil {
		return s.failStart(m, previousActive, fmt.Errorf("network: %w", err))
	}
	s.requestSessionRefresh()

	if err := s.net.Verify(m); err != nil {
		return s.failStart(m, previousActive, err)
	}
	// New clients may authenticate as soon as chap-secrets is written. Publish
	// the account only once TUN, NAT and forwarding checks have succeeded.
	if hardErr, reloadErr := s.l2tp.ApplyStart(m, s.activeAfter(m, true)); hardErr != nil {
		return s.failStart(m, previousActive, hardErr)
	} else if reloadErr != nil {
		return s.failStart(m, previousActive, fmt.Errorf("xl2tpd reload: %w", reloadErr))
	}
	if err := s.updateMappingStatus(id, model.StatusRunning, ""); err != nil {
		cleanupErr := s.cleanupRuntime(m)
		rollbackErr := s.l2tp.ApplyStop(m.ID, previousActive)
		return errors.Join(fmt.Errorf("persist running status: %w", err), cleanupErr, rollbackErr)
	}
	s.mu.Lock()
	s.health[id] = &healthRecord{UpstreamHealth: model.UpstreamHealth{State: "checking", UDPPolicy: m.EffectiveUDPPolicy(), TunName: m.TunName, LocalState: "healthy", LocalCheckedAt: time.Now()}}
	s.mu.Unlock()
	return nil
}

// Caller owns lifecycleMu. Always reacquire it before commit or rollback.
func (s *MappingService) prepareRuntime(prepare func() error) error {
	s.lifecycleMu.Unlock()
	defer s.lifecycleMu.Lock()
	return prepare()
}

// Stop 停止映射并清理网络 / 进程 / L2TP
func (s *MappingService) Stop(id string) error {
	s.stateGate.RLock()
	defer s.stateGate.RUnlock()
	unlock := s.lockMapping(id)
	defer unlock()
	return s.stopLocked(id)
}

type mappingLock struct {
	mu    sync.Mutex
	users int
}

func (s *MappingService) lockMapping(id string) func() {
	unlock, _ := s.acquireMappingLock(nil, id)
	return unlock
}

func (s *MappingService) acquireMappingLock(ctx context.Context, id string) (func(), error) {
	s.operationMu.Lock()
	if s.operationLocks == nil {
		s.operationLocks = make(map[string]*mappingLock)
	}
	entry := s.operationLocks[id]
	if entry == nil {
		entry = &mappingLock{}
		s.operationLocks[id] = entry
	}
	entry.users++
	s.operationMu.Unlock()

	release := func() {
		s.operationMu.Lock()
		entry.users--
		if entry.users == 0 {
			delete(s.operationLocks, id)
		}
		s.operationMu.Unlock()
	}
	if ctx == nil {
		entry.mu.Lock()
	} else if err := lockutil.Lock(ctx, &entry.mu); err != nil {
		release()
		return nil, err
	}
	return func() {
		entry.mu.Unlock()
		release()
	}, nil
}

func (s *MappingService) updateMappingStatus(id, status, message string) error {
	err := s.store.UpdateMappingStatus(id, status, message)
	if store.WasCommitted(err) {
		log.Printf("mapping %s status %s committed with a durability warning: %v", id, status, err)
		return nil
	}
	return err
}

func (s *MappingService) DeleteMapping(id string) error {
	return s.DeleteMappingIf(id, nil)
}

// DeleteMappingIf checks the confirmed version before touching runtime resources.
func (s *MappingService) DeleteMappingIf(id string, matches func(model.TunnelMapping) bool) error {
	s.stateGate.Lock()
	defer s.stateGate.Unlock()
	unlock := s.lockMapping(id)
	defer unlock()
	m, ok := s.store.GetMapping(id)
	if !ok {
		return fmt.Errorf("mapping not found")
	}
	if matches != nil && !matches(m) {
		return store.ErrChanged
	}
	if err := s.stopLocked(id); err != nil {
		return err
	}
	return s.store.DeleteMapping(id)
}

func (s *MappingService) stopLocked(id string) error {
	defer s.snapshotDirty.Store(true)
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	m, ok := s.store.GetMapping(id)
	if !ok {
		return fmt.Errorf("mapping %s not found", id)
	}

	s.mu.Lock()
	delete(s.health, id)
	s.mu.Unlock()
	cleanupErr := s.cleanupRuntime(m)
	active := s.activeAfter(m, false)
	l2tpErr := s.l2tp.ApplyStop(m.ID, active)
	if cleanupErr != nil || l2tpErr != nil {
		msg := errors.Join(cleanupErr, l2tpErr).Error()
		_ = s.updateMappingStatus(id, model.StatusError, msg)
		return fmt.Errorf("stop mapping: %s", msg)
	}

	return s.updateMappingStatus(id, model.StatusStopped, "")
}

// Shutdown 优雅退出：拆掉运行时资源，但保留 status=running，以便下次开机恢复
func (s *MappingService) Shutdown() {
	s.stateGate.Lock()
	defer s.stateGate.Unlock()
	s.mu.Lock()
	s.shuttingDown = true
	s.mu.Unlock()
	for _, m := range s.store.ListMappings() {
		if m.Status == model.StatusRunning {
			_ = s.cleanupRuntime(m)
		}
	}
	if err := s.net.TeardownAll(); err != nil {
		debuglog.Default.Printf("network shutdown cleanup warning: %v", err)
	}
	s.singbox.StopAll()
}

// Status 汇总运行状态与 TUN 流量
func (s *MappingService) Status() model.SystemStatus {
	s.mu.Lock()
	mappings := s.store.ListMappings()
	health := make(map[string]model.UpstreamHealth)
	for id, h := range s.health {
		health[id] = h.UpstreamHealth
		value := health[id]
		value.Recovery = h.recovery.status(h.localNext, h.recoveryFailures)
		health[id] = value
		if h.LocalState != "" && h.LocalState != "healthy" {
			value := health[id]
			value.State = h.LocalState
			value.Error = h.RecoveryError
			health[id] = value
		}
	}
	s.mu.Unlock()
	runtime := s.singbox.RuntimeSnapshot()
	pids := make(map[string]int)
	for name, stats := range runtime {
		if stats.PID > 0 {
			pids[name] = stats.PID
		}
	}
	traffic := make([]model.TunTraffic, 0, len(mappings))
	for _, m := range mappings {
		if m.Status != model.StatusRunning {
			continue
		}
		t, err := network.ReadTunTraffic(m.TunName)
		if err != nil || s.singbox.PID(m.TunName) != runtime[m.TunName].PID {
			t = model.TunTraffic{TunName: m.TunName, Error: "interface statistics unavailable"}
		}
		if h, ok := health[m.ID]; ok {
			h.Resolver = runtime[m.TunName].Resolver
			h.Process = runtime[m.TunName].Process
			health[m.ID] = h
		}
		traffic = append(traffic, t)
	}
	peers, peersAt, peersError := s.peerSnapshot()
	return model.SystemStatus{CollectedAt: time.Now(), HostStats: network.HostStats(), Sessions: peers, SessionsCheckedAt: peersAt, SessionsError: peersError,
		Uptime:         time.Since(s.startedAt),
		Mappings:       mappings,
		TunTraffic:     traffic,
		SingboxPIDs:    pids,
		UpstreamHealth: health,
	}
}

func (s *MappingService) cleanupRuntime(m model.TunnelMapping) error {
	networkErr := s.net.Teardown(m)
	if err := s.singbox.Stop(m.TunName); err != nil {
		return errors.Join(networkErr, err)
	}
	return errors.Join(networkErr, s.net.ReleaseTUNEgress(m))
}

func (s *MappingService) failStart(m model.TunnelMapping, previous []model.TunnelMapping, cause error) error {
	cause = errors.Join(cause, s.cleanupRuntime(m))
	rollbackErr := s.l2tp.ApplyStop(m.ID, previous)
	if rollbackErr != nil {
		cause = errors.Join(cause, fmt.Errorf("L2TP rollback: %w", rollbackErr))
	}
	_ = s.updateMappingStatus(m.ID, model.StatusError, cause.Error())
	return cause
}

// activeAfter 计算启停后应写入 xl2tpd 的活跃映射列表
func (s *MappingService) activeAfter(target model.TunnelMapping, starting bool) []model.TunnelMapping {
	var out []model.TunnelMapping
	for _, m := range s.store.ListMappings() {
		if m.ID == target.ID {
			if starting {
				out = append(out, target)
			}
			continue
		}
		if m.Status == model.StatusRunning {
			out = append(out, m)
		}
	}
	return out
}
