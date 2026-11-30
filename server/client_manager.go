package server

import (
	"fmt"
	"log"
	"net"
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

	// 同名接管：客户端重连（网络抖动、休眠唤醒、NAT 重绑定）时，其残留的
	// 半开连接最长在 heartbeat_timeout 内仍占用保留 IP。若不在注册时踢掉
	// 同名旧连接并释放 IP，保留 IP 分配会因“已被占用”回退自动分配，造成
	// 虚拟 IP 漂移。此处先接管同名连接，确保登记名称总能拿到保留 IP。
	for _, oldID := range cm.clientIDsByName(reg.ClientName) {
		cm.logger.Printf("[INFO] Takeover: replacing stale connection %s of client %q", oldID, reg.ClientName)
		cm.RemoveClient(oldID)
	}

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
	}

	// Register client
	cm.mutex.Lock()
	cm.clients[clientID] = clientConn
	cm.mutex.Unlock()

	cm.logger.Printf("[INFO] Client registered: %s (name: %s, IP: %s, addr: %s)",
		clientID, reg.ClientName, virtualIP, remoteAddr)

	// Build client list for response
	clientList := cm.buildClientList()

	// Send registration acknowledgement
	ackData := proto.RegisterAckPayload{
		ClientID:   clientID,
		VirtualIP:  virtualIP,
		ClientList: clientList,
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

// clientIDsByName returns the IDs of all connections registered with the given name.
func (cm *ClientManager) clientIDsByName(name string) []string {
	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	var ids []string
	for id, c := range cm.clients {
		if c.ClientName == name {
			ids = append(ids, id)
		}
	}
	return ids
}

// KickByName kicks all connections of a client name (used by Dashboard to
// force re-registration, e.g. after changing a name's IP reservation).
// Returns the kicked client IDs. Clients reconnect automatically and pick
// up their (possibly new) reserved IP.
func (cm *ClientManager) KickByName(name string) []string {
	ids := cm.clientIDsByName(name)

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
