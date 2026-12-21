package model

import "time"

// 映射运行状态
const (
	StatusRunning = "running"
	StatusStopped = "stopped"
	StatusError   = "error"
)

// SocksNode defines a mapping's SOCKS5 or explicitly selected local WAN egress.
type SocksNode struct {
	Egress       string `json:"egress,omitempty"` // socks5 (default) | wan
	WANInterface string `json:"wan_interface,omitempty"`
	Group        string `json:"group,omitempty"`
	ID           string `json:"id"`
	Name         string `json:"name"`
	Addr         string `json:"addr"` // host:port
	Username     string `json:"username"`
	Password     string `json:"password"`
}

func (n SocksNode) IsWAN() bool { return n.Egress == "wan" }

// TunnelMapping 一条「SOCKS5 → TUN → 路由表 → L2TP」完整映射
type TunnelMapping struct {
	ObserveConnections bool   `json:"observe_connections,omitempty"`
	Group              string `json:"group,omitempty"`
	UploadKbps         int    `json:"upload_kbps,omitempty"`
	DownloadKbps       int    `json:"download_kbps,omitempty"`
	MaxSessions        int    `json:"max_sessions,omitempty"`
	ID                 string `json:"id"`
	NodeID             string `json:"node_id"`
	TunName            string `json:"tun_name"`  // 如 tun101
	TableID            int    `json:"table_id"`  // 如 101
	Subnet             string `json:"subnet"`    // L2TP 专属子网，如 10.0.101.0/24
	L2TPUser           string `json:"l2tp_user"` // L2TP 拨号账号
	L2TPPass           string `json:"l2tp_pass"` // L2TP 拨号密码
	Status             string `json:"status"`    // running / stopped / error
	ErrorMsg           string `json:"error_msg,omitempty"`
	MTU                int    `json:"mtu,omitempty"`
	MSS                int    `json:"mss,omitempty"`
	QueueLength        int    `json:"queue_length,omitempty"`
	UDPPolicy          string `json:"udp_policy,omitempty"` // reject (default) | allow | reject-quic
	DNSMode            string `json:"dns_mode,omitempty"`   // auto (default) | doh | tcp
	DNSDoHURL          string `json:"dns_doh_url,omitempty"`
	DNSTCPAddress      string `json:"dns_tcp_address,omitempty"`
}

func (m TunnelMapping) EffectiveMTU() int {
	if m.MTU == 0 {
		return 1400
	}
	return m.MTU
}
func (m TunnelMapping) EffectiveMSS() int {
	if m.MSS == 0 {
		return 1200
	}
	return m.MSS
}
func (m TunnelMapping) EffectiveQueueLength() int {
	if m.QueueLength == 0 {
		return 1000
	}
	return m.QueueLength
}
func (m TunnelMapping) EffectiveUDPPolicy() string {
	if m.UDPPolicy == "" {
		return "reject"
	}
	return m.UDPPolicy
}
func (m TunnelMapping) EffectiveDNSMode() string {
	if m.DNSMode == "" {
		return "auto"
	}
	return m.DNSMode
}

// DNSQueryFailure pairs attempts from one unsuccessful query. No question,
// client identity, response body or free-form transport error is retained.
type DNSQueryFailure struct {
	At        time.Time `json:"at"`
	Type      uint16    `json:"qtype"`
	ElapsedMS int64     `json:"elapsed_ms"`
	TCP       string    `json:"tcp,omitempty"`
	DoH       string    `json:"doh,omitempty"`
	Retry     string    `json:"retry,omitempty"`
}

type ResolverStatus struct {
	RecentFailures []DNSQueryFailure `json:"recent_failures,omitempty"`
	Mode           string            `json:"mode"`
	Active         string            `json:"active"`
	Queries        uint64            `json:"queries"`
	Failures       uint64            `json:"failures"`
	// Successful fallback by cause. Neither a hedge win nor a queue
	// deadline is proof of a remote resolver failure.
	HedgeWins          uint64             `json:"hedge_wins,omitempty"`
	PoolFallbacks      uint64             `json:"pool_fallbacks,omitempty"`
	ErrorFallbacks     uint64             `json:"error_fallbacks,omitempty"`
	TCPRetries         uint64             `json:"tcp_retries,omitempty"`
	TCPRecovered       uint64             `json:"tcp_recovered,omitempty"`
	Fallbacks          uint64             `json:"fallbacks"`
	Switches           uint64             `json:"switches"`
	DoHProxyRejections uint64             `json:"doh_proxy_rejections"`
	TCPProxyRejections uint64             `json:"tcp_proxy_rejections"`
	LastDoHFailure     *DNSAttemptFailure `json:"last_doh_failure,omitempty"`
	LastTCPFailure     *DNSAttemptFailure `json:"last_tcp_failure,omitempty"`
}

// DNSAttemptFailure describes a failed transport attempt, even when fallback succeeds.
type DNSAttemptFailure struct {
	ResponseCode int       `json:"response_code,omitempty"`
	At           time.Time `json:"at"`
	Endpoint     string    `json:"endpoint"`
	Stage        string    `json:"stage"`
	SOCKSReply   byte      `json:"socks_reply,omitempty"`
	AuthReply    byte      `json:"auth_reply,omitempty"`
}

type ProcessStatus struct {
	StartedAt            time.Time  `json:"started_at"`
	LastErrorAt          time.Time  `json:"last_error_at"`
	ErrorLines           uint64     `json:"error_lines"`
	DNSParseErrors       uint64     `json:"dns_parse_errors"`
	ProxyRejections      uint64     `json:"proxy_rejections"`
	LogBytes             uint64     `json:"log_bytes"`
	Timeouts             uint64     `json:"timeouts"`
	Refused              uint64     `json:"refused"`
	TLSFailures          uint64     `json:"tls_failures"`
	NetworkErrors        uint64     `json:"network_errors"`
	Exits                uint64     `json:"exits"`
	Restarts             uint64     `json:"restarts"`
	LastUnexpectedExitAt *time.Time `json:"last_unexpected_exit_at,omitempty"`
	LastUnexpectedExit   string     `json:"last_unexpected_exit,omitempty"`
}

// TunTraffic 单个 TUN 网卡流量快照（供 /api/status 使用）
type TunTraffic struct {
	TunName   string `json:"tun_name"`
	RxBytes   uint64 `json:"rx_bytes"`
	TxBytes   uint64 `json:"tx_bytes"`
	RxPackets uint64 `json:"rx_packets"`
	TxPackets uint64 `json:"tx_packets"`
	RxDropped uint64 `json:"rx_dropped"`
	TxDropped uint64 `json:"tx_dropped"`
	RxErrors  uint64 `json:"rx_errors"`
	TxErrors  uint64 `json:"tx_errors"`
	Error     string `json:"error,omitempty"`
}

// ProtocolHealth describes one separately verified upstream capability.
type ProtocolHealth struct {
	MeasuredState string         `json:"measured_state,omitempty"`
	ExitIP        string         `json:"exit_ip,omitempty"`
	State         string         `json:"state"`
	Method        string         `json:"method,omitempty"`
	Error         string         `json:"error,omitempty"`
	CheckedAt     time.Time      `json:"checked_at"`
	Stage         string         `json:"stage,omitempty"`
	StatusCode    int            `json:"status_code,omitempty"`
	SOCKSReply    byte           `json:"socks_reply,omitempty"`
	AuthReply     byte           `json:"auth_reply,omitempty"`
	DurationMS    int64          `json:"duration_ms,omitempty"`
	Attempts      []ProbeAttempt `json:"attempts,omitempty"`
}

type ProbeAttempt struct {
	Target     string `json:"target"`
	Method     string `json:"method,omitempty"`
	SOCKSReply byte   `json:"socks_reply,omitempty"`
	AuthReply  byte   `json:"auth_reply,omitempty"`
	Stage      string `json:"stage"`
	StatusCode int    `json:"status_code,omitempty"`
	DurationMS int64  `json:"duration_ms"`
}

type RecoveryStatus struct {
	Circuit      string    `json:"circuit"`
	Attempts     int       `json:"attempts"`
	Failures     int       `json:"failures"`
	NextRetry    time.Time `json:"next_retry"`
	HealthySince time.Time `json:"healthy_since"`
}

type UpstreamHealth struct {
	RepairAttempts  uint64         `json:"repair_attempts"`
	RepairSuccesses uint64         `json:"repair_successes"`
	UDPPolicy       string         `json:"udp_policy"`
	Recovery        RecoveryStatus `json:"recovery"`
	TCP             ProtocolHealth `json:"tcp"`
	UDP             ProtocolHealth `json:"udp"`
	DNS             ProtocolHealth `json:"dns"`
	Resolver        ResolverStatus `json:"resolver"`
	Process         ProcessStatus  `json:"process"`
	LocalState      string         `json:"local_state"`
	LocalCheckedAt  time.Time      `json:"local_checked_at"`
	RecoveryError   string         `json:"recovery_error,omitempty"`
	State           string         `json:"state"`
	TunName         string         `json:"tun_name"`
	Error           string         `json:"error,omitempty"`
	CheckedAt       time.Time      `json:"checked_at"`
	OutageSince     time.Time      `json:"outage_since"`
	RecoveredAt     time.Time      `json:"recovered_at"`
}

type SystemStatus struct {
	HostStats         map[string]uint64         `json:"host_stats"`
	CollectedAt       time.Time                 `json:"collected_at"`
	Sessions          []PPPSession              `json:"sessions"`
	SessionsError     string                    `json:"sessions_error,omitempty"`
	SessionsCheckedAt time.Time                 `json:"sessions_checked_at"`
	UpstreamHealth    map[string]UpstreamHealth `json:"upstream_health"`
	Uptime            time.Duration             `json:"uptime_ns"`
	Mappings          []TunnelMapping           `json:"mappings"`
	TunTraffic        []TunTraffic              `json:"tun_traffic"`
	SingboxPIDs       map[string]int            `json:"singbox_pids"` // tun_name -> pid
}

type MappingDiagnostic struct {
	Node           ProtocolHealth `json:"node"`
	ExitComparison string         `json:"exit_comparison"`
	MappingID      string         `json:"mapping_id"`
	Scope          string         `json:"scope"`
	UDPPolicy      string         `json:"udp_policy"`
	Rules          ProtocolHealth `json:"rules"`
	Forwarding     ProtocolHealth `json:"forwarding"`
	CheckedAt      time.Time      `json:"checked_at"`
	OK             bool           `json:"ok"`
}

type PPPSession struct {
	ConnectedAt    time.Time `json:"connected_at,omitempty"`
	Disconnectable bool      `json:"disconnectable"`
	Interface      string    `json:"interface"`
	Index          int       `json:"index"`
	MappingID      string    `json:"mapping_id,omitempty"`
	PeerIP         string    `json:"peer_ip"`
	MTU            int       `json:"mtu"`
	QueueLength    int       `json:"queue_length"`
	FirstSeen      time.Time `json:"first_seen"`
	RxBytes        uint64    `json:"rx_bytes"`
	TxBytes        uint64    `json:"tx_bytes"`
	Dropped        uint64    `json:"dropped"`
	Errors         uint64    `json:"errors"`
	Error          string    `json:"error,omitempty"`
}

// AppState 持久化到 data/state.json 的完整状态
type AppState struct {
	Nodes    []SocksNode     `json:"nodes"`
	Mappings []TunnelMapping `json:"mappings"`
}
