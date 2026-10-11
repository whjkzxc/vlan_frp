package client

import (
	"fmt"
	"log"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vlan-frp/pkg/proto"
)

// P2P 打洞参数
const (
	p2pProbeInterval    = 60 * time.Second       // relay 模式下的周期探测间隔
	p2pMonitorInterval  = 2 * time.Second        // 已建立连接的保活/超时监测粒度
	p2pPunchInterval    = 500 * time.Millisecond // 打洞包发送间隔
	p2pPunchWindow      = 15 * time.Second       // 单轮打洞窗口
	p2pPunchRegInterval = 2 * time.Second        // UDP 端点上报间隔
	p2pKeepaliveEvery   = 5 * time.Second        // 保活包间隔
	p2pRecvTimeout      = 15 * time.Second       // 无对端流量判定超时（回退中继）

	p2pProbeMinInterval = 20 * time.Second // 列表驱动探测的最小间隔（限频）
	p2pFailCooldown     = 3 * time.Minute  // 打洞失败/直连失活后的冷却期（防数据黑洞反复出现）
)

// P2PPeer 表示一个 P2P 对端。
// v1.3.0：P2P 数据面为 UDP 直连（打洞），不再使用 TCP 直拨。
type P2PPeer struct {
	ClientID      string
	VirtualIP     string
	PublicAddr    string         // 对端 TCP 公网地址（参考信息）
	LocalAddrs    []string       // 对端自报的本机地址列表
	Token         string         // 本轮打洞令牌（服务端下发）
	UDPPublicAddr string         // 服务端观测到的对端 UDP 端点
	candidates    []*net.UDPAddr // 打洞候选地址
	udpAddr       *net.UDPAddr   // 已确认的直连地址（打洞成功后）
	punching      int32          // atomic, 1=打洞进行中
	punchDeadline time.Time
	lastRecv      time.Time // 最近收到对端 UDP 包（打洞包/保活包/数据）
	lastKeepalive time.Time
	cooldownUntil time.Time // 打洞失败/失活后的冷却截止（冷却期不再重试，防数据黑洞反复出现）
	Mode          string    // "p2p" or "relay"
	mutex         sync.RWMutex
}

// established 当前是否处于 UDP 直连状态。
func (p *P2PPeer) established() bool {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.Mode == "p2p" && p.udpAddr != nil
}

// P2PManager 管理到其他客户端的 UDP 打洞直连。
type P2PManager struct {
	client     *Client
	peers      map[string]*P2PPeer // key: clientID
	peersMutex sync.RWMutex
	udpConn    *net.UDPConn
	running    int32
	stopChan   chan struct{}
	logger     *log.Logger

	probeMu sync.Mutex
	probeAt map[string]time.Time // clientID -> 最近一次探测发起时间（限频）

	// Callbacks
	onP2PConnected    func(peer *P2PPeer)
	onP2PDisconnected func(peer *P2PPeer)
	onModeSwitch      func(peer *P2PPeer, mode string, reason string)
}

// NewP2PManager creates a new P2P manager.
func NewP2PManager(client *Client) *P2PManager {
	return &P2PManager{
		client:   client,
		peers:    make(map[string]*P2PPeer),
		stopChan: make(chan struct{}),
		probeAt:  make(map[string]time.Time),
		logger:   log.Default(),
	}
}

// SetLogger sets the logger for P2P manager.
func (pm *P2PManager) SetLogger(logger *log.Logger) {
	pm.logger = logger
}

// SetCallbacks sets the event callbacks.
func (pm *P2PManager) SetCallbacks(
	onConnected func(peer *P2PPeer),
	onDisconnected func(peer *P2PPeer),
	onModeSwitch func(peer *P2PPeer, mode string, reason string),
) {
	pm.onP2PConnected = onConnected
	pm.onP2PDisconnected = onDisconnected
	pm.onModeSwitch = onModeSwitch
}

// Start 启动 P2P 管理器：绑定 UDP 套接字并启动读取/监测/探测循环。
func (pm *P2PManager) Start() error {
	if !atomic.CompareAndSwapInt32(&pm.running, 0, 1) {
		return fmt.Errorf("P2P manager already running")
	}

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		atomic.StoreInt32(&pm.running, 0)
		return fmt.Errorf("bind P2P udp socket: %w", err)
	}
	pm.udpConn = conn

	go pm.udpReadLoop()
	go pm.checkLoop()
	go pm.monitorLoop()

	pm.logger.Printf("[INFO] P2P manager started (udp=%s)", conn.LocalAddr().String())
	return nil
}

// Stop stops the P2P manager.
func (pm *P2PManager) Stop() error {
	if !atomic.CompareAndSwapInt32(&pm.running, 1, 0) {
		return nil
	}

	close(pm.stopChan)
	if pm.udpConn != nil {
		_ = pm.udpConn.Close()
	}

	pm.peersMutex.Lock()
	pm.peers = make(map[string]*P2PPeer)
	pm.peersMutex.Unlock()

	pm.logger.Printf("[INFO] P2P manager stopped")
	return nil
}

// checkLoop 每 p2pProbeInterval 对 relay 模式的对端发起一次打洞探测。
func (pm *P2PManager) checkLoop() {
	ticker := time.NewTicker(p2pProbeInterval)
	defer ticker.Stop()

	for {
		select {
		case <-pm.stopChan:
			return
		case <-ticker.C:
			pm.probeAllPeers()
		}
	}
}

// probeAllPeers 对所有非直连状态的在线对端发起打洞（周期探测）。
func (pm *P2PManager) probeAllPeers() {
	selfID := pm.client.connector.GetClientID()
	for _, ci := range pm.client.GetClientList() {
		if ci.ClientID == selfID {
			continue
		}

		pm.peersMutex.RLock()
		peer, exists := pm.peers[ci.ClientID]
		pm.peersMutex.RUnlock()

		if exists {
			if peer.established() || atomic.LoadInt32(&peer.punching) == 1 {
				continue
			}
			peer.mutex.RLock()
			cooling := time.Now().Before(peer.cooldownUntil)
			peer.mutex.RUnlock()
			if cooling {
				continue
			}
		}
		pm.attemptP2PConnection(ci.ClientID, ci.VirtualIP, 0)
	}
}

// attemptP2PConnection 向服务端请求对端打洞信息（触发双向 P2PInfo 下发）。
// probeEvery 为同对端两次探测的最小间隔（限频），0 表示不限制。
func (pm *P2PManager) attemptP2PConnection(targetClientID, targetVirtualIP string, probeEvery time.Duration) {
	if probeEvery > 0 {
		pm.probeMu.Lock()
		if time.Since(pm.probeAt[targetClientID]) < probeEvery {
			pm.probeMu.Unlock()
			return
		}
		pm.probeAt[targetClientID] = time.Now()
		pm.probeMu.Unlock()
	}

	reqMsg := proto.NewP2PRequestMessage(targetClientID, targetVirtualIP)
	if err := pm.client.connector.SendData(reqMsg); err != nil {
		pm.logger.Printf("[ERROR] Failed to send P2P request: %v", err)
		return
	}
	pm.logger.Printf("[INFO] P2P punch probe sent to server for peer %s", targetVirtualIP)
}

// OnClientListUpdate 客户端列表更新回调：对未直连的对端立即发起探测
// （限频 p2pProbeMinInterval），实现"发现可打洞第一时间切换"。
func (pm *P2PManager) OnClientListUpdate() {
	if atomic.LoadInt32(&pm.running) == 0 || pm.client.connector == nil {
		return
	}
	selfID := pm.client.connector.GetClientID()
	for _, ci := range pm.client.GetClientList() {
		if ci.ClientID == selfID {
			continue
		}
		pm.peersMutex.RLock()
		peer := pm.peers[ci.ClientID]
		pm.peersMutex.RUnlock()
		if peer != nil {
			if peer.established() || atomic.LoadInt32(&peer.punching) == 1 {
				continue
			}
			peer.mutex.RLock()
			cooling := time.Now().Before(peer.cooldownUntil)
			peer.mutex.RUnlock()
			if cooling {
				continue
			}
		}
		pm.attemptP2PConnection(ci.ClientID, ci.VirtualIP, p2pProbeMinInterval)
	}
}

// HandleP2PInfo 处理服务端下发的对端打洞信息（可能多次刷新，端点逐步补全）。
func (pm *P2PManager) HandleP2PInfo(info *proto.P2PInfoPayload) {
	pm.peersMutex.Lock()
	peer, exists := pm.peers[info.TargetClientID]
	if !exists {
		peer = &P2PPeer{
			ClientID:  info.TargetClientID,
			VirtualIP: info.TargetVirtualIP,
			Mode:      "relay",
		}
		pm.peers[info.TargetClientID] = peer
	}
	peer.PublicAddr = info.PublicAddr
	peer.LocalAddrs = info.LocalAddrs
	peer.Token = info.Token
	peer.UDPPublicAddr = info.PeerUDPPublicAddr
	candidates := buildCandidates(info,
		pm.client.connector.GetVirtualIP(), pm.client.config.Subnet)
	pm.peersMutex.Unlock()

	peer.mutex.Lock()
	peer.candidates = candidates
	peer.mutex.Unlock()

	pm.logger.Printf("[INFO] P2P info for peer %s updated (udpEndpoint=%s, locals=%v)",
		info.TargetVirtualIP, info.PeerUDPPublicAddr, info.LocalAddrs)

	if peer.established() || atomic.LoadInt32(&peer.punching) == 1 {
		return
	}
	go pm.punch(peer)
}

// buildCandidates 由打洞信息构造候选地址：
// 服务端观测的 UDP 端点 + 对端自报本地地址×对端UDP端口（同机/同网段直连）。
// 端口优先取观测端点的端口，缺失时用对端自报端口（不依赖NAT观测）。
// 过滤：虚拟子网内地址（打洞包会经虚拟网隧道形成"伪直连"）与链路本地地址。
func buildCandidates(info *proto.P2PInfoPayload, ownVirtualIP, ownNetmask string) []*net.UDPAddr {
	var out []*net.UDPAddr
	seen := make(map[string]bool)

	port := ""
	if _, p, err := net.SplitHostPort(info.PeerUDPPublicAddr); err == nil && p != "" {
		port = p
	} else if info.PeerUDPPort > 0 {
		port = strconv.Itoa(info.PeerUDPPort)
	}
	if port == "" {
		return out // 无端口信息无法构造候选
	}

	// 虚拟子网过滤集（候选落入其中只会经虚拟网隧道到达，无直连意义）
	virtualNet := subnetOf(ownVirtualIP, ownNetmask)
	_, virtualIPNet, err := net.ParseCIDR(virtualNet)
	if err != nil {
		virtualIPNet = nil
	}

	add := func(s string) {
		if s == "" || seen[s] {
			return
		}
		a, err := net.ResolveUDPAddr("udp", s)
		if err != nil || a.IP == nil {
			return
		}
		ip4 := a.IP.To4()
		if ip4 == nil {
			return
		}
		// 链路本地地址（169.254/16）不可用于打洞
		if ip4[0] == 169 && ip4[1] == 254 {
			return
		}
		// 虚拟子网内地址
		if virtualIPNet != nil && virtualIPNet.Contains(ip4) {
			return
		}
		out = append(out, a)
		seen[s] = true
	}

	add(info.PeerUDPPublicAddr)
	for _, la := range info.LocalAddrs {
		add(net.JoinHostPort(la, port))
	}
	return out
}

// punch 执行一轮 UDP 打洞：周期上报本端 UDP 端点、向候选地址发打洞包，
// 窗口内收到对端打洞包即建立直连（establish 在 udpReadLoop 中完成）。
func (pm *P2PManager) punch(peer *P2PPeer) {
	serverUDP := pm.client.connector.GetServerUDPAddr()
	if serverUDP == "" {
		pm.logger.Printf("[WARN] P2P unavailable: server did not provide UDP channel (old server?)")
		return
	}
	if !atomic.CompareAndSwapInt32(&peer.punching, 0, 1) {
		return
	}
	defer atomic.StoreInt32(&peer.punching, 0)

	deadline := time.Now().Add(p2pPunchWindow)
	peer.mutex.Lock()
	peer.punchDeadline = deadline
	peer.mutex.Unlock()

	pm.logger.Printf("[INFO] Punching %s (candidates=%d, window=%v)",
		peer.VirtualIP, len(peer.candidates), p2pPunchWindow)

	ticker := time.NewTicker(p2pPunchInterval)
	defer ticker.Stop()

	lastReg := time.Time{}
	selfID := pm.client.connector.GetClientID()
	selfVIP := pm.client.connector.GetVirtualIP()

	for {
		select {
		case <-pm.stopChan:
			return
		case <-ticker.C:
		}

		if peer.established() || time.Now().After(deadline) {
			goto done
		}

		// 周期上报本端 UDP 端点（服务端据此刷新双方候选）
		if time.Since(lastReg) >= p2pPunchRegInterval {
			localPort := 0
			if la := pm.udpConn.LocalAddr(); la != nil {
				if _, p, err := net.SplitHostPort(la.String()); err == nil {
					localPort, _ = strconv.Atoi(p)
				}
			}
			regMsg := proto.NewP2PPunchRegMessage(selfID, localPort)
			regFrame, _ := regMsg.Encode()
			if addr, err := net.ResolveUDPAddr("udp", serverUDP); err == nil {
				_, _ = pm.udpConn.WriteToUDP(regFrame, addr)
			}
			// TCP通道兜底上报（服务端合成候选端点，不依赖其UDP端口开放）
			if err := pm.client.connector.SendData(regMsg); err != nil {
				pm.logger.Printf("[WARN] send punch reg via TCP: %v", err)
			}
			lastReg = time.Now()
		}

		// 向全部候选地址发打洞包
		punchMsg := proto.NewP2PPunchMessage(selfID, selfVIP, peer.Token, false)
		punchFrame, _ := punchMsg.Encode()
		peer.mutex.RLock()
		candidates := peer.candidates
		peer.mutex.RUnlock()
		for _, cand := range candidates {
			_, _ = pm.udpConn.WriteToUDP(punchFrame, cand)
		}
	}

done:
	if !peer.established() {
		peer.mutex.Lock()
		peer.cooldownUntil = time.Now().Add(p2pFailCooldown)
		peer.mutex.Unlock()
		pm.logger.Printf("[INFO] P2P punch to %s failed in this round, staying in relay mode (cooldown %v)",
			peer.VirtualIP, p2pFailCooldown)
	}
}

// establish 将对端切换为 UDP 直连模式（收到对端合法打洞包时调用）。
func (pm *P2PManager) establish(peer *P2PPeer, addr *net.UDPAddr) {
	peer.mutex.Lock()
	// 已建立直连后锁定地址：多条路径同时打洞时避免在地址间抖动导致
	// 双方选路不对称（一方换址后另一方的保活/数据仍发旧地址）
	changed := peer.Mode != "p2p" || peer.udpAddr == nil
	if changed {
		peer.Mode = "p2p"
		peer.udpAddr = addr
	}
	peer.lastRecv = time.Now()
	peer.mutex.Unlock()

	if !changed {
		return
	}

	pm.logger.Printf("[INFO] P2P connection established to %s via UDP %s (direct)",
		peer.VirtualIP, addr.String())

	if pm.onP2PConnected != nil {
		pm.onP2PConnected(peer)
	}
	if pm.onModeSwitch != nil {
		pm.onModeSwitch(peer, "p2p", "UDP punch succeeded")
	}
}

// udpReadLoop 读取 UDP 数据报：处理对端打洞包、保活包与直连数据。
func (pm *P2PManager) udpReadLoop() {
	buf := make([]byte, 65535)
	for {
		n, addr, err := pm.udpConn.ReadFromUDP(buf)
		if err != nil {
			if atomic.LoadInt32(&pm.running) == 0 {
				return
			}
			continue
		}
		if n <= 0 {
			continue
		}

		frame := make([]byte, n)
		copy(frame, buf[:n])
		pm.handleUDPDatagram(frame, addr)
	}
}

// handleUDPDatagram 解析并分发单个 UDP 数据报。
func (pm *P2PManager) handleUDPDatagram(frame []byte, addr *net.UDPAddr) {
	msg, err := proto.DecodeBytes(frame)
	if err != nil {
		return // 非本协议数据报，忽略
	}

	switch msg.Type {
	case proto.MsgTypeP2PPunch:
		punch, ok := msg.Data.(proto.P2PPunchPayload)
		if !ok {
			return
		}
		pm.peersMutex.RLock()
		peer := pm.peers[punch.SourceClientID]
		pm.peersMutex.RUnlock()
		if peer == nil {
			// 未知对端（尚未收到其信息），忽略但回送确认包帮助对端建立
			return
		}
		peer.mutex.RLock()
		token := peer.Token
		peer.mutex.RUnlock()
		if token == "" || punch.Token != token {
			pm.logger.Printf("[WARN] P2P punch from %s: token mismatch, ignored", addr.String())
			return
		}

		wasEstablished := peer.established()
		pm.establish(peer, addr)

		// 回送确认/保活包，帮助对端完成建立并维持映射
		if !wasEstablished || !punch.Confirm {
			selfID := pm.client.connector.GetClientID()
			selfVIP := pm.client.connector.GetVirtualIP()
			confirmMsg := proto.NewP2PPunchMessage(selfID, selfVIP, token, true)
			confirmFrame, _ := confirmMsg.Encode()
			for i := 0; i < 3; i++ {
				_, _ = pm.udpConn.WriteToUDP(confirmFrame, addr)
			}
		}

	case proto.MsgTypeP2PData:
		dp, ok := msg.Data.(proto.DataPayload)
		if !ok {
			return
		}
		peer := pm.peerByUDPAddr(addr)
		if peer == nil {
			peer = pm.peerByVirtualIP(dp.SrcIP)
		}
		if peer == nil {
			return
		}
		peer.mutex.Lock()
		peer.lastRecv = time.Now()
		peer.mutex.Unlock()
		pm.handleP2PData(&dp, peer)
	}
}

// peerByUDPAddr 按已确认直连地址查找对端。
func (pm *P2PManager) peerByUDPAddr(addr *net.UDPAddr) *P2PPeer {
	pm.peersMutex.RLock()
	defer pm.peersMutex.RUnlock()
	for _, p := range pm.peers {
		p.mutex.RLock()
		match := p.udpAddr != nil && p.udpAddr.String() == addr.String()
		p.mutex.RUnlock()
		if match {
			return p
		}
	}
	return nil
}

// peerByVirtualIP 按虚拟 IP 查找对端。
func (pm *P2PManager) peerByVirtualIP(vip string) *P2PPeer {
	pm.peersMutex.RLock()
	defer pm.peersMutex.RUnlock()
	for _, p := range pm.peers {
		p.mutex.RLock()
		match := p.VirtualIP == vip
		p.mutex.RUnlock()
		if match {
			return p
		}
	}
	return nil
}

// monitorLoop 高频监测已建立直连的对端：发送保活包；超过 p2pRecvTimeout
// 未收到对端任何流量则立即回退中继（并在下一轮周期探测中重新尝试打洞）。
func (pm *P2PManager) monitorLoop() {
	ticker := time.NewTicker(p2pMonitorInterval)
	defer ticker.Stop()

	for {
		select {
		case <-pm.stopChan:
			return
		case <-ticker.C:
		}

		now := time.Now()
		selfID := pm.client.connector.GetClientID()
		selfVIP := pm.client.connector.GetVirtualIP()

		pm.peersMutex.RLock()
		peers := make([]*P2PPeer, 0, len(pm.peers))
		for _, p := range pm.peers {
			peers = append(peers, p)
		}
		pm.peersMutex.RUnlock()

		for _, peer := range peers {
			if !peer.established() {
				continue
			}
			peer.mutex.Lock()
			lastRecv := peer.lastRecv
			lastKA := peer.lastKeepalive
			udpAddr := peer.udpAddr
			token := peer.Token
			peer.mutex.Unlock()

			// 保活
			if now.Sub(lastKA) >= p2pKeepaliveEvery {
				kaMsg := proto.NewP2PPunchMessage(selfID, selfVIP, token, true)
				kaFrame, _ := kaMsg.Encode()
				if _, err := pm.udpConn.WriteToUDP(kaFrame, udpAddr); err != nil {
					pm.logger.Printf("[WARN] P2P keepalive to %s failed: %v", peer.VirtualIP, err)
				}
				peer.mutex.Lock()
				peer.lastKeepalive = now
				peer.mutex.Unlock()
			}

			// 失活检测：立即回退中继
			if now.Sub(lastRecv) > p2pRecvTimeout {
				pm.switchToRelay(peer, fmt.Sprintf("no traffic for %v", now.Sub(lastRecv).Round(time.Second)))
			}
		}
	}
}

// handleP2PData handles data received via P2P UDP connection.
func (pm *P2PManager) handleP2PData(data *proto.DataPayload, peer *P2PPeer) {
	if pm.client.tunDevice != nil {
		packet := pm.client.dataCrypto.Decrypt(data.Data)
		if packet == nil {
			pm.logger.Printf("[WARN] Decrypt P2P data from %s failed, dropped", peer.VirtualIP)
			return
		}
		if _, err := pm.client.tunDevice.Write(packet); err != nil {
			pm.logger.Printf("[ERROR] Failed to write P2P data to TUN: %v", err)
		}
	}
}

// SendData 按当前模式发送数据：直连可用走 UDP 直发，失败立即回退中继。
func (pm *P2PManager) SendData(dstVirtualIP string, data []byte) error {
	pm.peersMutex.RLock()
	var peer *P2PPeer
	for _, p := range pm.peers {
		p.mutex.RLock()
		vip := p.VirtualIP
		p.mutex.RUnlock()
		if vip == dstVirtualIP {
			peer = p
			break
		}
	}
	pm.peersMutex.RUnlock()

	if peer != nil && peer.established() {
		peer.mutex.RLock()
		udpAddr := peer.udpAddr
		peer.mutex.RUnlock()

		dataMsg := proto.NewP2PDataMessage(pm.client.connector.GetVirtualIP(), dstVirtualIP, data)
		frame, err := dataMsg.Encode()
		if err == nil {
			_, err = pm.udpConn.WriteToUDP(frame, udpAddr)
		}
		if err == nil {
			return nil
		}

		// 直连发送失败：第一时间回退中继（本包立即改走服务端转发）
		pm.logger.Printf("[WARN] P2P send to %s failed (%v), falling back to relay", dstVirtualIP, err)
		pm.switchToRelay(peer, "send failed")
		return pm.sendViaRelay(dstVirtualIP, data)
	}

	return pm.sendViaRelay(dstVirtualIP, data)
}

// sendViaRelay sends data via server relay.
func (pm *P2PManager) sendViaRelay(dstVirtualIP string, data []byte) error {
	msg := proto.NewDataMessage(
		pm.client.connector.GetVirtualIP(),
		dstVirtualIP,
		data,
		"tcp",
		0, 0,
	)
	return pm.client.connector.SendData(msg)
}

// switchToRelay 将对端回退为中继模式（打洞失败/直连失活时）。
func (pm *P2PManager) switchToRelay(peer *P2PPeer, reason string) {
	peer.mutex.Lock()
	if peer.Mode != "p2p" {
		peer.mutex.Unlock()
		return
	}
	peer.Mode = "relay"
	peer.udpAddr = nil
	peer.cooldownUntil = time.Now().Add(p2pFailCooldown)
	peer.mutex.Unlock()

	pm.logger.Printf("[INFO] Switching peer %s to relay mode (reason: %s), punch cooldown %v",
		peer.VirtualIP, reason, p2pFailCooldown)

	if pm.onP2PDisconnected != nil {
		pm.onP2PDisconnected(peer)
	}
	if pm.onModeSwitch != nil {
		pm.onModeSwitch(peer, "relay", reason)
	}
}

// HandleP2PModeSwitch handles mode switch notification from server.
func (pm *P2PManager) HandleP2PModeSwitch(switchMsg *proto.P2PModeSwitchPayload) {
	pm.peersMutex.RLock()
	peer := pm.peers[switchMsg.TargetClientID]
	pm.peersMutex.RUnlock()
	if peer == nil {
		return
	}

	oldMode := peer.Mode
	if switchMsg.Mode == "relay" {
		pm.switchToRelay(peer, switchMsg.Reason)
	} else {
		peer.mutex.Lock()
		peer.Mode = switchMsg.Mode
		peer.mutex.Unlock()
	}
	if oldMode != switchMsg.Mode && pm.onModeSwitch != nil {
		pm.onModeSwitch(peer, switchMsg.Mode, switchMsg.Reason)
	}
}

// GetPeerMode returns the forwarding mode for a peer.
func (pm *P2PManager) GetPeerMode(dstVirtualIP string) string {
	pm.peersMutex.RLock()
	defer pm.peersMutex.RUnlock()

	for _, peer := range pm.peers {
		peer.mutex.RLock()
		vip := peer.VirtualIP
		mode := peer.Mode
		peer.mutex.RUnlock()
		if vip == dstVirtualIP {
			return mode
		}
	}
	return "relay"
}

// HasP2PConnection checks if a direct UDP connection is active for a peer.
func (pm *P2PManager) HasP2PConnection(dstVirtualIP string) bool {
	pm.peersMutex.RLock()
	defer pm.peersMutex.RUnlock()

	for _, peer := range pm.peers {
		peer.mutex.RLock()
		vip := peer.VirtualIP
		est := peer.Mode == "p2p" && peer.udpAddr != nil
		peer.mutex.RUnlock()
		if vip == dstVirtualIP {
			return est
		}
	}
	return false
}
