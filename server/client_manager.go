package server

import (
	"fmt"
	"log"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vlan-frp/pkg/config"
	"github.com/vlan-frp/pkg/crypto"
	"github.com/vlan-frp/pkg/ippool"
	"github.com/vlan-frp/pkg/proto"
)

// ClientConn represents a connected client.
type ClientConn struct {
	ClientID      string
	ClientName    string
	VirtualIP     string
	RealAddr      string
	Conn          net.Conn
	ConnectedAt   time.Time
	LastHeartbeat time.Time
	sendChan      chan proto.Message
	closed        int32
	closeOnce     sync.Once

	// P2P related fields
	P2PSupported  bool            // 是否支持P2P
	LocalAddrs    []string        // 客户端注册时自报的本机地址列表
	P2PToken      string          // P2P连接令牌
	P2PPeers      map[string]bool // 已建立P2P连接的客户端ID
	P2PPeersMutex sync.RWMutex    // P2P peers锁
	// UDPPublicAddr 服务端观测到的该客户端P2P UDP端点（来自打洞端点上报）
	UDPPublicAddr string
	// UDPLocalPort 客户端自报的P2P UDP本地监听端口（构造同网段直连候选）
	UDPLocalPort int
	// P2PPartners 近期P2P配对的对端集合（clientID -> 最近配对时间）。
	// 端点上报时向全部近期配对对象刷新，避免多对并发探测时单一指针被覆盖。
	P2PPartners map[string]time.Time
}

// IsClosed returns whether the client connection is closed.
func (c *ClientConn) IsClosed() bool {
	return atomic.LoadInt32(&c.closed) == 1
}

// Close closes the client connection.
func (c *ClientConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		atomic.StoreInt32(&c.closed, 1)
		close(c.sendChan)
		err = c.Conn.Close()
	})
	return err
}

// Send queues a message to be sent to the client.
func (c *ClientConn) Send(msg proto.Message) error {
	if c.IsClosed() {
		return fmt.Errorf("client %s connection closed", c.ClientID)
	}
	select {
	case c.sendChan <- msg:
		return nil
	default:
		return fmt.Errorf("send channel full for client %s", c.ClientID)
	}
}

// ClientManager manages all connected clients.
type ClientManager struct {
	clients      map[string]*ClientConn
	ipPool       *ippool.IPPool
	reservations *ReservationManager
	mutex        sync.RWMutex
	verifyCode   string
	config       *config.ServerConfig
	logger       *log.Logger
}

// NewClientManager creates a new ClientManager.
func NewClientManager(cfg *config.ServerConfig, pool *ippool.IPPool, resv *ReservationManager) *ClientManager {
	return &ClientManager{
		clients:      make(map[string]*ClientConn),
		ipPool:       pool,
		reservations: resv,
		verifyCode:   cfg.VerifyCode,
		config:       cfg,
		logger:       log.Default(),
	}
}

// HandleConnection handles a new TCP connection from a client.
func (cm *ClientManager) HandleConnection(conn net.Conn) {
	remoteAddr := conn.RemoteAddr().String()
	cm.logger.Printf("[INFO] New connection from %s", remoteAddr)

	// Set read deadline for registration
	conn.SetReadDeadline(time.Now().Add(30 * time.Second))

	// Read registration message
	msg, err := proto.Decode(conn)
	if err != nil {
		cm.logger.Printf("[ERROR] Failed to read registration from %s: %v", remoteAddr, err)
		conn.Close()
		return
	}

	if msg.Type != proto.MsgTypeRegister {
		cm.logger.Printf("[ERROR] Expected register message from %s, got type 0x%02x", remoteAddr, msg.Type)
		conn.Close()
		return
	}

	reg, ok := msg.Data.(proto.RegisterPayload)
	if !ok {
		cm.logger.Printf("[ERROR] Invalid register payload from %s", remoteAddr)
		conn.Close()
		return
	}

	// Verify code
	if !crypto.VerifyCode(cm.verifyCode, reg.VerifyCode) {
		cm.logger.Printf("[WARN] Invalid verify code from %s (name: %s)", remoteAddr, reg.ClientName)
		errMsg := proto.NewErrorMessage(401, "invalid verify code")
		data, _ := errMsg.Encode()
		conn.Write(data)
		conn.Close()
		return
	}

	// Clear read deadline after successful registration
	conn.SetReadDeadline(time.Time{})

	// Generate unique client ID
	clientID := fmt.Sprintf("%s-%d", reg.ClientName, time.Now().UnixNano())

	// Allocate virtual IP: name reservation first, sequential fallback
	virtualIP := ""
	var exclude map[string]bool
	if cm.reservations != nil {
		// 顺序分配需跳过全部已保留IP（无论归属），防止抢占其他名称的保留地址
		if reserved := cm.reservations.ReservedIPs(); len(reserved) > 0 {
			exclude = make(map[string]bool, len(reserved))
			for ip := range reserved {
				exclude[ip] = true
			}
		}
		if r, ok := cm.reservations.GetByName(reg.ClientName); ok {
			virtualIP, err = cm.ipPool.AllocateExcluding(clientID, reg.ClientName, remoteAddr, r.IP, exclude)
			if err != nil {
				// 保留 IP 被其他在线客户端占用等场景：回退自动分配并告警
				cm.logger.Printf("[WARN] Reserved IP %s for %s unavailable (%v), falling back to auto allocation",
					r.IP, reg.ClientName, err)
				virtualIP = ""
			}
		}
	}
	if virtualIP == "" {
		virtualIP, err = cm.ipPool.AllocateExcluding(clientID, reg.ClientName, remoteAddr, "", exclude)
		if err != nil {
			cm.logger.Printf("[ERROR] Failed to allocate IP for client %s: %v", reg.ClientName, err)
			errMsg := proto.NewErrorMessage(503, "IP pool exhausted")
			data, _ := errMsg.Encode()
			conn.Write(data)
			conn.Close()
			return
		}
	}

	// 无保留记录时自动固化当前分配，保证重启后 IP 稳定
	if cm.reservations != nil {
		if err := cm.reservations.SetAuto(reg.ClientName, virtualIP); err != nil {
			cm.logger.Printf("[WARN] Failed to persist auto reservation %s=%s: %v", reg.ClientName, virtualIP, err)
		}
	}

	// Create client connection
	clientConn := &ClientConn{
		ClientID:      clientID,
		ClientName:    reg.ClientName,
		VirtualIP:     virtualIP,
		RealAddr:      remoteAddr,
		Conn:          conn,
		ConnectedAt:   time.Now(),
		LastHeartbeat: time.Now(),
		sendChan:      make(chan proto.Message, 256),
		P2PSupported:  true, // 默认支持P2P
		P2PPeers:      make(map[string]bool),
		P2PPartners:   make(map[string]time.Time),
		LocalAddrs:    reg.LocalAddrs, // 客户端自报地址（同网段直连探测用）
	}

	// Register client
	cm.mutex.Lock()
	cm.clients[clientID] = clientConn
	cm.mutex.Unlock()

	cm.logger.Printf("[INFO] Client registered: %s (name: %s, IP: %s, addr: %s)",
		clientID, reg.ClientName, virtualIP, remoteAddr)

	// Build client list for response
	clientList := cm.buildClientList()

	// Send registration acknowledgement（附带服务端UDP端口，供P2P端点上报）
	ackData := proto.RegisterAckPayload{
		ClientID:      clientID,
		VirtualIP:     virtualIP,
		ClientList:    clientList,
		ServerUDPPort: udpPortOf(cm.config.UDPListen),
	}
	ackMsg := proto.Message{Type: proto.MsgTypeRegisterAck, ClientID: clientID, Data: ackData}
	data, err := ackMsg.Encode()
	if err != nil {
		cm.logger.Printf("[ERROR] Failed to encode register ack: %v", err)
		cm.RemoveClient(clientID)
		return
	}
	if _, err := conn.Write(data); err != nil {
		cm.logger.Printf("[ERROR] Failed to send register ack: %v", err)
		cm.RemoveClient(clientID)
		return
	}

	// Broadcast updated client list to all clients
	cm.BroadcastToAll(proto.NewClientListMessage(cm.buildClientList()))

	// Start read goroutine
	go cm.readLoop(clientConn)

	// Start write goroutine
	go cm.writeLoop(clientConn)
}

// readLoop reads messages from the client connection.
func (cm *ClientManager) readLoop(c *ClientConn) {
	defer func() {
		cm.logger.Printf("[INFO] Client %s read loop exited", c.ClientID)
		cm.RemoveClient(c.ClientID)
	}()

	for {
		msg, err := proto.Decode(c.Conn)
		if err != nil {
			if !c.IsClosed() {
				cm.logger.Printf("[WARN] Read error from client %s: %v", c.ClientID, err)
			}
			return
		}

		switch msg.Type {
		case proto.MsgTypeHeartbeat:
			c.LastHeartbeat = time.Now()
			ack := proto.NewHeartbeatAckMessage()
			ack.ClientID = c.ClientID
			c.Send(ack)

		case proto.MsgTypeData:
			if data, ok := msg.Data.(proto.DataPayload); ok {
				cm.routeData(&data)
			}

		case proto.MsgTypeDisconnect:
			cm.logger.Printf("[INFO] Client %s sent disconnect", c.ClientID)
			return

		case proto.MsgTypeP2PRequest:
			// 处理P2P打洞请求
			if p2pReq, ok := msg.Data.(proto.P2PRequestPayload); ok {
				cm.handleP2PRequest(c, &p2pReq)
			}

		case proto.MsgTypeP2PConnect:
			// 处理P2P连接确认
			if p2pConn, ok := msg.Data.(proto.P2PConnectPayload); ok {
				cm.handleP2PConnect(c, &p2pConn)
			}

		case proto.MsgTypeP2PPunchReg:
			// P2P UDP端点上报（经TCP控制通道，规避服务端UDP端口未开放场景）
			if reg, ok := msg.Data.(proto.P2PPunchRegPayload); ok {
				if reg.ClientID != c.ClientID {
					continue
				}
				host, _, err := net.SplitHostPort(c.RealAddr)
				if err == nil && reg.LocalPort > 0 {
					cm.HandleP2PPunchRegTCP(c.ClientID, net.JoinHostPort(host, strconv.Itoa(reg.LocalPort)), reg.LocalPort)
				}
			}
		}
	}
}

// writeLoop writes messages to the client connection.
func (cm *ClientManager) writeLoop(c *ClientConn) {
	defer func() {
		cm.logger.Printf("[INFO] Client %s write loop exited", c.ClientID)
	}()

	for msg := range c.sendChan {
		data, err := msg.Encode()
		if err != nil {
			cm.logger.Printf("[ERROR] Failed to encode message for client %s: %v", c.ClientID, err)
			continue
		}
		if _, err := c.Conn.Write(data); err != nil {
			if !c.IsClosed() {
				cm.logger.Printf("[WARN] Write error to client %s: %v", c.ClientID, err)
			}
			return
		}
	}
}

// routeData routes data to the target client based on destination IP.
func (cm *ClientManager) routeData(data *proto.DataPayload) {
	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	for _, c := range cm.clients {
		if c.VirtualIP == data.DstIP {
			msg := proto.NewDataMessage(data.SrcIP, data.DstIP, data.Data, data.Protocol, data.SrcPort, data.DstPort)
			if err := c.Send(msg); err != nil {
				cm.logger.Printf("[ERROR] Failed to route data to %s: %v", data.DstIP, err)
			}
			return
		}
	}

	cm.logger.Printf("[WARN] No client found for destination IP: %s", data.DstIP)
}

// RemoveClient removes a client and releases its IP.
func (cm *ClientManager) RemoveClient(clientID string) {
	cm.mutex.Lock()
	client, ok := cm.clients[clientID]
	if !ok {
		cm.mutex.Unlock()
		return
	}
	delete(cm.clients, clientID)
	cm.mutex.Unlock()

	// Close connection
	client.Close()

	// Release IP
	if err := cm.ipPool.Release(clientID); err != nil {
		cm.logger.Printf("[WARN] Failed to release IP for client %s: %v", clientID, err)
	}

	cm.logger.Printf("[INFO] Client removed: %s (name: %s, IP: %s)", clientID, client.ClientName, client.VirtualIP)

	// Broadcast updated client list
	cm.BroadcastToAll(proto.NewClientListMessage(cm.buildClientList()))
}

// GetClient returns a client by its ID.
func (cm *ClientManager) GetClient(clientID string) (*ClientConn, bool) {
	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	c, ok := cm.clients[clientID]
	return c, ok
}

// KickByName kicks all connections of a client name (used by Dashboard to
// force re-registration, e.g. after changing a name's IP reservation).
// Returns the kicked client IDs. Clients reconnect automatically and pick
// up their (possibly new) reserved IP.
func (cm *ClientManager) KickByName(name string) []string {
	cm.mutex.RLock()
	var ids []string
	for id, c := range cm.clients {
		if c.ClientName == name {
			ids = append(ids, id)
		}
	}
	cm.mutex.RUnlock()

	for _, id := range ids {
		cm.RemoveClient(id)
	}
	if len(ids) > 0 {
		cm.logger.Printf("[INFO] Kicked %d connection(s) of client %q (will re-register)", len(ids), name)
	}
	return ids
}

// GetClientByIP returns a client by its virtual IP.
func (cm *ClientManager) GetClientByIP(virtualIP string) (*ClientConn, bool) {
	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	for _, c := range cm.clients {
		if c.VirtualIP == virtualIP {
			return c, true
		}
	}
	return nil, false
}

// GetAllClients returns all connected clients.
func (cm *ClientManager) GetAllClients() []*ClientConn {
	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	clients := make([]*ClientConn, 0, len(cm.clients))
	for _, c := range cm.clients {
		clients = append(clients, c)
	}
	return clients
}

// SendToClient sends a message to a specific client.
func (cm *ClientManager) SendToClient(clientID string, msg proto.Message) error {
	cm.mutex.RLock()
	c, ok := cm.clients[clientID]
	cm.mutex.RUnlock()

	if !ok {
		return fmt.Errorf("client %s not found", clientID)
	}

	return c.Send(msg)
}

// BroadcastToAll sends a message to all connected clients.
func (cm *ClientManager) BroadcastToAll(msg proto.Message) {
	cm.mutex.RLock()
	clients := make([]*ClientConn, 0, len(cm.clients))
	for _, c := range cm.clients {
		clients = append(clients, c)
	}
	cm.mutex.RUnlock()

	for _, c := range clients {
		if err := c.Send(msg); err != nil {
			cm.logger.Printf("[WARN] Failed to broadcast to client %s: %v", c.ClientID, err)
		}
	}
}

// CheckHeartbeats checks all clients for heartbeat timeout and removes timed-out ones.
func (cm *ClientManager) CheckHeartbeats() {
	timeout := cm.config.HeartbeatTimeout
	now := time.Now()

	clients := cm.GetAllClients()
	for _, c := range clients {
		if now.Sub(c.LastHeartbeat) > timeout {
			cm.logger.Printf("[WARN] Client %s heartbeat timeout (last: %s)",
				c.ClientID, c.LastHeartbeat.Format(time.RFC3339))
			cm.RemoveClient(c.ClientID)
		}
	}
}

// ClientCount returns the number of connected clients.
func (cm *ClientManager) ClientCount() int {
	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	return len(cm.clients)
}

// buildClientList builds a list of client info for broadcasting.
func (cm *ClientManager) buildClientList() []proto.ClientInfo {
	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	list := make([]proto.ClientInfo, 0, len(cm.clients))
	for _, c := range cm.clients {
		list = append(list, proto.ClientInfo{
			ClientID:    c.ClientID,
			ClientName:  c.ClientName,
			VirtualIP:   c.VirtualIP,
			RealAddr:    c.RealAddr,
			ConnectedAt: c.ConnectedAt.Unix(),
		})
	}
	return list
}

// handleP2PRequest handles P2P hole punching request from a client.
func (cm *ClientManager) handleP2PRequest(c *ClientConn, req *proto.P2PRequestPayload) {
	cm.mutex.RLock()
	targetClient, ok := cm.clients[req.TargetClientID]
	cm.mutex.RUnlock()

	if !ok {
		cm.logger.Printf("[WARN] P2P request: target client %s not found", req.TargetClientID)
		errMsg := proto.NewErrorMessage(404, "target client not found")
		c.Send(errMsg)
		return
	}

	if !targetClient.P2PSupported {
		cm.logger.Printf("[WARN] P2P request: target client %s does not support P2P", req.TargetClientID)
		errMsg := proto.NewErrorMessage(400, "target client does not support P2P")
		c.Send(errMsg)
		return
	}

	// 生成P2P连接令牌
	token, err := crypto.GenerateToken()
	if err != nil {
		cm.logger.Printf("[ERROR] Failed to generate P2P token: %v", err)
		return
	}

	// 记录配对关系（集合），端点上报时向全部近期配对对象刷新
	cm.mutex.Lock()
	c.P2PToken = token
	targetClient.P2PToken = token
	if c.P2PPartners == nil {
		c.P2PPartners = make(map[string]time.Time)
	}
	if targetClient.P2PPartners == nil {
		targetClient.P2PPartners = make(map[string]time.Time)
	}
	c.P2PPartners[targetClient.ClientID] = time.Now()
	targetClient.P2PPartners[c.ClientID] = time.Now()
	cm.mutex.Unlock()

	// 双向下发打洞信息：LocalAddrs 为对端注册时自报的本机地址，
	// PeerUDPPublicAddr 为服务端观测到的对端UDP端点（可能为空，待上报后刷新）
	if err := c.Send(proto.NewP2PInfoMessage(
		targetClient.ClientID, targetClient.VirtualIP, targetClient.RealAddr,
		targetClient.LocalAddrs, token, targetClient.UDPPublicAddr, targetClient.UDPLocalPort)); err != nil {
		cm.logger.Printf("[ERROR] Failed to send P2P info to client %s: %v", c.ClientID, err)
		return
	}
	if err := targetClient.Send(proto.NewP2PInfoMessage(
		c.ClientID, c.VirtualIP, c.RealAddr,
		c.LocalAddrs, token, c.UDPPublicAddr, c.UDPLocalPort)); err != nil {
		cm.logger.Printf("[ERROR] Failed to send P2P info to client %s: %v", targetClient.ClientID, err)
		return
	}

	cm.logger.Printf("[INFO] P2P hole punching info exchanged between %s and %s", c.ClientID, targetClient.ClientID)
}

// HandleP2PPunchReg 处理客户端经UDP通道上报的P2P端点：
// 记录该客户端的UDP公网映射，并向其P2P配对双方刷新打洞信息。
func (cm *ClientManager) HandleP2PPunchReg(clientID string, udpAddr string, localPort int) {
	cm.handleP2PPunchReg(clientID, udpAddr, localPort, false)
}

// HandleP2PPunchRegTCP 处理经TCP通道上报的端点（合成的"公网IP×本地端口"），
// 不覆盖经UDP通道观测到的真实NAT映射。
func (cm *ClientManager) HandleP2PPunchRegTCP(clientID string, synthesizedAddr string, localPort int) {
	cm.handleP2PPunchReg(clientID, synthesizedAddr, localPort, true)
}

func (cm *ClientManager) handleP2PPunchReg(clientID string, udpAddr string, localPort int, synthesized bool) {
	cm.mutex.Lock()
	c, ok := cm.clients[clientID]
	if !ok {
		cm.mutex.Unlock()
		return
	}
	if synthesized && c.UDPPublicAddr != "" && !isSynthesized(c) {
		// 已有UDP真实观测，合成端点不覆盖
		cm.mutex.Unlock()
		return
	}
	c.UDPPublicAddr = udpAddr
	c.UDPLocalPort = localPort
	// 取近期配对对象（10分钟内），过期的清理掉
	var partnerIDs []string
	now := time.Now()
	for id, at := range c.P2PPartners {
		if now.Sub(at) > 10*time.Minute {
			delete(c.P2PPartners, id)
			continue
		}
		partnerIDs = append(partnerIDs, id)
	}
	cm.mutex.Unlock()

	if len(partnerIDs) == 0 {
		return
	}

	// 向全部近期配对对象刷新携带最新UDP端点的打洞信息
	for _, pid := range partnerIDs {
		cm.mutex.RLock()
		partner, pok := cm.clients[pid]
		cm.mutex.RUnlock()
		if !pok {
			continue
		}

		_ = partner.Send(proto.NewP2PInfoMessage(
			c.ClientID, c.VirtualIP, c.RealAddr,
			c.LocalAddrs, c.P2PToken, c.UDPPublicAddr, c.UDPLocalPort))
		_ = c.Send(proto.NewP2PInfoMessage(
			partner.ClientID, partner.VirtualIP, partner.RealAddr,
			partner.LocalAddrs, partner.P2PToken, partner.UDPPublicAddr, partner.UDPLocalPort))

		cm.logger.Printf("[INFO] P2P UDP endpoint registered: %s -> %s (partner %s)",
			clientID, udpAddr, pid)
	}
}

// isSynthesized 判断客户端当前端点是否为TCP合成（公网IP×自报端口，非UDP观测）。
func isSynthesized(c *ClientConn) bool {
	if c.UDPLocalPort <= 0 || c.UDPPublicAddr == "" {
		return false
	}
	host, port, err := net.SplitHostPort(c.UDPPublicAddr)
	if err != nil {
		return false
	}
	rhost, _, err := net.SplitHostPort(c.RealAddr)
	if err != nil {
		return false
	}
	return host == rhost && port == strconv.Itoa(c.UDPLocalPort)
}

// udpPortOf 从监听地址（如 ":7001" 或 "0.0.0.0:7001"）解析UDP端口号。
func udpPortOf(listen string) int {
	_, portStr, err := net.SplitHostPort(listen)
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return 0
	}
	return port
}

// handleP2PConnect handles P2P connection establishment confirmation.
func (cm *ClientManager) handleP2PConnect(c *ClientConn, conn *proto.P2PConnectPayload) {
	cm.mutex.RLock()
	targetClient, ok := cm.clients[conn.SourceClientID]
	cm.mutex.RUnlock()

	if !ok {
		cm.logger.Printf("[WARN] P2P connect: source client %s not found", conn.SourceClientID)
		return
	}

	// 验证令牌
	if conn.Token != c.P2PToken || conn.Token != targetClient.P2PToken {
		cm.logger.Printf("[WARN] P2P connect: invalid token from client %s", c.ClientID)
		ack := proto.NewP2PConnectAckMessage(false, conn.SourceClientID, conn.SourceVirtualIP, "invalid token")
		c.Send(ack)
		return
	}

	// 记录P2P连接建立
	c.P2PPeersMutex.Lock()
	c.P2PPeers[conn.SourceClientID] = true
	c.P2PPeersMutex.Unlock()

	targetClient.P2PPeersMutex.Lock()
	targetClient.P2PPeers[c.ClientID] = true
	targetClient.P2PPeersMutex.Unlock()

	cm.logger.Printf("[INFO] P2P connection established between %s and %s (direct: %v)",
		c.ClientID, conn.SourceClientID, conn.IsDirect)

	// 发送确认
	ack := proto.NewP2PConnectAckMessage(true, conn.SourceClientID, conn.SourceVirtualIP, "P2P connection established")
	c.Send(ack)

	// 通知对端
	ack2 := proto.NewP2PConnectAckMessage(true, c.ClientID, c.VirtualIP, "P2P connection established")
	targetClient.Send(ack2)
}

// NotifyP2PModeSwitch notifies clients to switch forwarding mode.
func (cm *ClientManager) NotifyP2PModeSwitch(clientID1, clientID2, mode, reason string) {
	cm.mutex.RLock()
	client1, ok1 := cm.clients[clientID1]
	client2, ok2 := cm.clients[clientID2]
	cm.mutex.RUnlock()

	if ok1 && ok2 {
		switchMsg1 := proto.NewP2PModeSwitchMessage(clientID2, client2.VirtualIP, mode, reason)
		client1.Send(switchMsg1)

		switchMsg2 := proto.NewP2PModeSwitchMessage(clientID1, client1.VirtualIP, mode, reason)
		client2.Send(switchMsg2)

		cm.logger.Printf("[INFO] Notified P2P mode switch to %s and %s: mode=%s, reason=%s",
			clientID1, clientID2, mode, reason)
	}
}
