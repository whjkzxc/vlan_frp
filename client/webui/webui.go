// Package webui 提供 vlan-frpc 客户端的本地 Web 管理界面：
// 通过浏览器完成服务端地址/校验码配置、连接与断开控制，
// 并查看局域网内其他在线主机（数据统一经服务端中继转发）。
//
// 默认仅监听本机回环地址，未做访问鉴权；如监听非本机地址，
// 任何能访问该端口的人都可控制客户端，请自行确保网络可信。
package webui

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/vlan-frp/client"
	"github.com/vlan-frp/pkg/config"
)

//go:embed static
var staticFS embed.FS

// 客户端生命周期状态
const (
	StateDisconnected = "disconnected" // 已断开（含从未连接）
	StateConnecting   = "connecting"   // 连接中
	StateConnected    = "connected"    // 已连接
	StateError        = "error"        // 上次连接失败
)

// 日志环形缓冲容量
const logRingMax = 500

// Server Web UI 服务：持有可编辑的客户端配置，按需创建/销毁 Client 实例，
// 并通过 REST API 向前端页面暴露状态、对端列表与日志。
type Server struct {
	mu      sync.Mutex
	cfg     *config.ClientConfig
	cfgPath string // 配置持久化路径，空表示仅内存（不落盘）
	version string

	client      *client.Client // 当前客户端实例，nil 表示未连接
	state       string
	stopPending bool // connecting 期间收到断开请求，连接完成后立即停止
	lastErr     string
	connectedAt time.Time

	listener   net.Listener
	httpServer *http.Server

	logMu   sync.Mutex
	logBase int // ring 中首行的全局序号（序号单调递增，供前端增量拉取）
	logRing []string
}

// New 创建 Web UI 服务。cfg 为初始配置（会被 UI 修改），
// cfgPath 非空时配置修改将持久化到该 YAML 文件。
func New(cfg *config.ClientConfig, cfgPath, version string) *Server {
	return &Server{
		cfg:     cfg,
		cfgPath: cfgPath,
		version: version,
		state:   StateDisconnected,
	}
}

// Start 启动 HTTP 服务（非阻塞）。
func (s *Server) Start(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	s.listener = ln
	s.httpServer = &http.Server{Handler: s.Handler()}

	go func() {
		if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("[webui] http server error: %v", err)
		}
	}()

	log.Printf("[webui] web ui started on http://%s", s.DisplayAddr())
	return nil
}

// Stop 停止 HTTP 服务并断开客户端。
func (s *Server) Stop() error {
	s.mu.Lock()
	cli := s.client
	s.client = nil
	s.state = StateDisconnected
	s.stopPending = false
	s.mu.Unlock()

	if cli != nil {
		_ = cli.Stop()
	}

	if s.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return s.httpServer.Shutdown(ctx)
	}
	return nil
}

// Addr 返回实际监听地址（Start 之前为空）。
func (s *Server) Addr() string {
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// DisplayAddr 返回适合在浏览器打开的地址（通配监听显示为 127.0.0.1）。
func (s *Server) DisplayAddr() string {
	addr := s.Addr()
	if addr == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// Write 实现 io.Writer，用于捕获全局日志输出到 UI 日志面板。
func (s *Server) Write(p []byte) (int, error) {
	s.appendLogs(string(p))
	return len(p), nil
}

// Handler 构建路由（独立暴露便于测试）。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		log.Fatalf("[webui] embed static fs: %v", err)
	}
	mux.Handle("/", http.FileServer(http.FS(sub)))

	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/config", s.handleConfig)
	mux.HandleFunc("/api/connect", s.handleConnect)
	mux.HandleFunc("/api/disconnect", s.handleDisconnect)
	mux.HandleFunc("/api/peers", s.handlePeers)
	mux.HandleFunc("/api/logs", s.handleLogs)

	return mux
}

// ---- API 处理 ----

// handleStatus GET /api/status 客户端整体状态（含当前配置快照）。
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	s.mu.Lock()
	cfg := *s.cfg
	state := s.state
	lastErr := s.lastErr
	cli := s.client
	connectedAt := s.connectedAt
	s.mu.Unlock()

	serverIP, serverPort := splitServerAddr(cfg.ServerAddr)
	verifyCode := cfg.AuthCode
	if verifyCode == "" {
		verifyCode = cfg.VerifyCode
	}

	resp := map[string]interface{}{
		"ok":           true,
		"version":      s.version,
		"state":        state,
		"link_up":      false,
		"server_addr":  cfg.ServerAddr,
		"server_ip":    serverIP,
		"server_port":  serverPort,
		"verify_code":  verifyCode,
		"client_name":  cfg.ClientName,
		"tun_enabled":  cfg.TUNEnabled,
		"tun_running":  false,
		"tun_name":     "",
		"data_encrypt": cfg.DataEncrypt,
		"virtual_ip":   "",
		"client_id":    "",
		"connected_at": "",
		"uptime_sec":   0,
		"last_error":   lastErr,
		"config_file":  s.cfgPath,
	}

	if cli != nil {
		connector := cli.GetConnector()
		linkUp := cli.IsRunning() && connector != nil && connector.IsConnected()
		resp["link_up"] = linkUp
		resp["virtual_ip"] = cli.GetVirtualIP()
		resp["client_id"] = cli.GetClientID()

		if tun := cli.GetTUNDevice(); tun != nil && tun.IsRunning() {
			resp["tun_running"] = true
			resp["tun_name"] = tun.GetName()
		}

		if state == StateConnected && !connectedAt.IsZero() {
			resp["connected_at"] = connectedAt.Format(time.RFC3339)
			resp["uptime_sec"] = int(time.Since(connectedAt).Seconds())
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleConfig POST /api/status 之外的配置项更新入口。
// body: {"server_ip","server_port","verify_code","client_name","tun_enabled"}
// 仅在未连接状态下立即生效；已连接时保存的配置在下次连接时生效。
func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var req struct {
		ServerIP   string `json:"server_ip"`
		ServerPort int    `json:"server_port"`
		VerifyCode string `json:"verify_code"`
		ClientName string `json:"client_name"`
		TUNEnabled bool   `json:"tun_enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body: "+err.Error())
		return
	}

	ip := strings.TrimSpace(req.ServerIP)
	// 兼容在 IP 栏直接粘贴 host:port 的情况
	if host, port, err := net.SplitHostPort(ip); err == nil && port != "" {
		if p, err := strconv.Atoi(port); err == nil && req.ServerPort == 0 {
			ip, req.ServerPort = host, p
		}
	}
	if ip == "" {
		writeError(w, http.StatusBadRequest, "服务端 IP 不能为空")
		return
	}
	if req.ServerPort <= 0 || req.ServerPort > 65535 {
		writeError(w, http.StatusBadRequest, "服务端端口必须在 1-65535 之间")
		return
	}
	name := strings.TrimSpace(req.ClientName)
	if name == "" {
		writeError(w, http.StatusBadRequest, "客户端名称不能为空")
		return
	}

	s.mu.Lock()
	s.cfg.ServerAddr = net.JoinHostPort(ip, strconv.Itoa(req.ServerPort))
	s.cfg.AuthCode = req.VerifyCode
	s.cfg.VerifyCode = req.VerifyCode
	s.cfg.ClientName = name
	s.cfg.TUNEnabled = req.TUNEnabled
	s.mu.Unlock()

	persisted := false
	var persistErr error
	if s.cfgPath != "" {
		if err := s.saveConfigFile(); err != nil {
			persistErr = err
		} else {
			persisted = true
		}
	}

	log.Printf("[webui] config updated: server=%s name=%s tun=%v (persisted=%v)",
		net.JoinHostPort(ip, strconv.Itoa(req.ServerPort)), name, req.TUNEnabled, persisted)

	if persistErr != nil {
		writeError(w, http.StatusInternalServerError, "配置已更新但保存文件失败: "+persistErr.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":          true,
		"persisted":   persisted,
		"config_file": s.cfgPath,
	})
}

// handleConnect POST /api/connect 异步发起连接（连接结果通过 /api/status 反映）。
func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	if err := s.Connect(); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]interface{}{"ok": true, "state": StateConnecting})
}

// Connect 使用当前配置异步发起连接；已处于连接中/已连接时返回错误。
// 供 HTTP API 与 UI 模式启动时的自动连接共用。
func (s *Server) Connect() error {
	s.mu.Lock()
	if s.state == StateConnecting || s.state == StateConnected {
		state := s.state
		s.mu.Unlock()
		return fmt.Errorf("客户端已在连接中或已连接（当前状态: %s）", state)
	}
	cfgCopy := *s.cfg
	s.state = StateConnecting
	s.stopPending = false
	s.lastErr = ""
	s.mu.Unlock()

	log.Printf("[webui] connecting to server %s (name=%s) ...", cfgCopy.ServerAddr, cfgCopy.ClientName)

	go func() {
		cli, err := client.NewClient(&cfgCopy)
		if err == nil {
			err = cli.Start()
		}
		if err != nil {
			_ = cli.Stop() // 清理半启动资源（连接器等）
			s.mu.Lock()
			if s.stopPending {
				s.state = StateDisconnected
			} else {
				s.state = StateError
				s.lastErr = err.Error()
			}
			s.stopPending = false
			s.mu.Unlock()
			log.Printf("[webui] connect failed: %v", err)
			return
		}

		s.mu.Lock()
		if s.stopPending {
			// 连接过程中用户请求了断开
			s.stopPending = false
			s.state = StateDisconnected
			s.mu.Unlock()
			_ = cli.Stop()
			log.Printf("[webui] connect cancelled by user")
			return
		}
		s.client = cli
		s.state = StateConnected
		s.connectedAt = time.Now()
		s.mu.Unlock()

		log.Printf("[webui] connected: clientID=%s virtualIP=%s",
			cli.GetClientID(), cli.GetVirtualIP())
	}()

	return nil
}

// handleDisconnect POST /api/disconnect 断开连接（幂等）。
func (s *Server) handleDisconnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	s.mu.Lock()
	cli := s.client
	s.client = nil
	wasConnecting := s.state == StateConnecting
	if wasConnecting {
		s.stopPending = true // 通知连接 goroutine 完成后立即停止
	}
	s.state = StateDisconnected
	s.lastErr = ""
	s.connectedAt = time.Time{}
	s.mu.Unlock()

	if cli != nil {
		_ = cli.Stop()
	}

	if cli != nil || wasConnecting {
		log.Printf("[webui] disconnected by user")
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "state": StateDisconnected})
}

// peerView 前端展示的对端主机信息。
type peerView struct {
	ClientID    string `json:"client_id"`
	ClientName  string `json:"client_name"`
	VirtualIP   string `json:"virtual_ip"`
	RealAddr    string `json:"real_addr"`
	ConnectedAt int64  `json:"connected_at"`
	Mode        string `json:"mode"` // 固定为 "relay"（数据统一经服务端中继转发）
}

// handlePeers GET /api/peers 局域网其他在线主机列表。
func (s *Server) handlePeers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	s.mu.Lock()
	cli := s.client
	selfName := s.cfg.ClientName
	s.mu.Unlock()

	resp := map[string]interface{}{
		"ok":    true,
		"self":  map[string]string{"client_name": selfName},
		"peers": []peerView{},
	}
	if cli == nil || !cli.IsRunning() {
		writeJSON(w, http.StatusOK, resp)
		return
	}

	selfID := cli.GetClientID()
	resp["self"] = map[string]string{
		"client_id":   selfID,
		"client_name": selfName,
		"virtual_ip":  cli.GetVirtualIP(),
	}

	peers := make([]peerView, 0)
	for _, ci := range cli.GetClientList() {
		if ci.ClientID == selfID {
			continue
		}
		peers = append(peers, peerView{
			ClientID:    ci.ClientID,
			ClientName:  ci.ClientName,
			VirtualIP:   ci.VirtualIP,
			RealAddr:    ci.RealAddr,
			ConnectedAt: ci.ConnectedAt,
			Mode:        "relay",
		})
	}
	sortPeersByVirtualIP(peers)
	resp["peers"] = peers

	writeJSON(w, http.StatusOK, resp)
}

// handleLogs GET /api/logs?after=N 增量拉取日志（N 为上次返回的 next 序号）。
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	after := -1
	if v := r.URL.Query().Get("after"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			after = n
		}
	}

	s.logMu.Lock()
	base := s.logBase
	lines := make([]string, len(s.logRing))
	copy(lines, s.logRing)
	s.logMu.Unlock()

	// 游标早于缓冲起点（日志被截断）：从头返回，前端自行重置视图
	if after < base {
		after = base - 1
	}
	idx := after - base // lines 中第一个序号大于 after 的下标
	if idx < 0 {
		idx = 0
	}
	if idx > len(lines) {
		idx = len(lines)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":    true,
		"base":  base,
		"next":  base + len(lines),
		"lines": lines[idx:],
	})
}

// ---- 内部辅助 ----

// appendLogs 追加日志行到环形缓冲。
func (s *Server) appendLogs(text string) {
	s.logMu.Lock()
	defer s.logMu.Unlock()

	for _, ln := range strings.Split(text, "\n") {
		ln = strings.TrimRight(ln, "\r")
		if ln == "" {
			continue
		}
		s.logRing = append(s.logRing, ln)
	}
	if drop := len(s.logRing) - logRingMax; drop > 0 {
		s.logRing = s.logRing[drop:]
		s.logBase += drop
	}
}

// saveConfigFile 将当前配置持久化到 cfgPath。
func (s *Server) saveConfigFile() error {
	s.mu.Lock()
	cfg := *s.cfg
	s.mu.Unlock()

	data, err := yaml.Marshal(&cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	content := append([]byte("# VLAN-FRP 客户端配置文件（由 Web UI 保存）\n\n"), data...)
	return os.WriteFile(s.cfgPath, content, 0644)
}

// splitServerAddr 拆分 host:port，失败时返回原串与 0。
func splitServerAddr(addr string) (string, int) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr, 0
	}
	p, _ := strconv.Atoi(port)
	return host, p
}

// sortPeersByVirtualIP 按虚拟 IP 数值升序排序，保证列表顺序稳定。
func sortPeersByVirtualIP(peers []peerView) {
	for i := 1; i < len(peers); i++ {
		for j := i; j > 0; j-- {
			if compareIP(peers[j-1].VirtualIP, peers[j].VirtualIP) <= 0 {
				break
			}
			peers[j-1], peers[j] = peers[j], peers[j-1]
		}
	}
}

func compareIP(a, b string) int {
	ipA := net.ParseIP(a).To4()
	ipB := net.ParseIP(b).To4()
	if ipA == nil || ipB == nil {
		return strings.Compare(a, b)
	}
	for i := range ipA {
		if ipA[i] != ipB[i] {
			if ipA[i] < ipB[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]interface{}{"ok": false, "error": msg})
}

var _ io.Writer = (*Server)(nil)
