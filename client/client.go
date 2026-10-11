package client

import (
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vlan-frp/pkg/config"
	"github.com/vlan-frp/pkg/proto"
)

// Client 客户端主逻辑
type Client struct {
	config     *config.ClientConfig
	connector  *Connector
	tunDevice  *TUNDevice
	p2pManager *P2PManager
	dataCrypto *DataCrypto
	clientList []proto.ClientInfo
	logger     *log.Logger
	running    int32 // atomic
	mu         sync.RWMutex
	stopChan   chan struct{}
}

// NewClient 初始化客户端
func NewClient(cfg *config.ClientConfig) (*Client, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}

	// 数据面加密密钥与注册验证码保持一致
	verifyCode := cfg.AuthCode
	if verifyCode == "" {
		verifyCode = cfg.VerifyCode
	}

	client := &Client{
		config:     cfg,
		connector:  NewConnector(cfg),
		dataCrypto: NewDataCrypto(verifyCode, cfg.DataEncrypt),
		logger:     log.New(log.Writer(), "[client] ", log.LstdFlags|log.Lshortfile),
		stopChan:   make(chan struct{}),
	}

	// 初始化P2P管理器
	client.p2pManager = NewP2PManager(client)
	client.p2pManager.SetLogger(client.logger)

	return client, nil
}

// Start 启动客户端
func (c *Client) Start() error {
	if !atomic.CompareAndSwapInt32(&c.running, 0, 1) {
		return fmt.Errorf("client is already running")
	}
	defer func() {
		if !c.IsRunning() {
			atomic.StoreInt32(&c.running, 0)
		}
	}()

	// 1. 连接服务器
	c.logger.Printf("connecting to server %s ...", c.config.GetServerAddr())
	if err := c.connector.Connect(); err != nil {
		return fmt.Errorf("connect to server: %w", err)
	}

	// 2. 注册并获取虚拟IP
	c.logger.Println("registering with server...")
	if err := c.connector.Register(); err != nil {
		return fmt.Errorf("register: %w", err)
	}

	if err := c.connector.HandleRegistrationResp(); err != nil {
		return fmt.Errorf("handle registration response: %w", err)
	}

	virtualIP := c.connector.GetVirtualIP()
	c.logger.Printf("registered: clientID=%s, virtualIP=%s",
		c.connector.GetClientID(), virtualIP)

	// 3. 启动心跳
	c.connector.StartHeartbeat(c.config.HeartbeatInterval)
	c.logger.Printf("heartbeat started (interval=%v)", c.config.HeartbeatInterval)

	// 4. 启动重连循环
	c.connector.StartReconnectLoop()

	// 5. 尝试创建TUN设备
	if c.config.TUNEnabled {
		available, tunErr := IsTUNAvailable()
		if available {
			tun, err := NewTUNDevice(
				c.config.TUNName,
				virtualIP,
				c.config.Subnet,
			)
			if err != nil {
				c.logger.Printf("warning: failed to create TUN device: %v", err)
				c.logger.Println("continuing without TUN device...")
			} else {
				if err := tun.Open(); err != nil {
					c.logger.Printf("warning: failed to open TUN device: %v", err)
					c.logger.Println("continuing without TUN device...")
				} else {
					if err := tun.Configure(); err != nil {
						c.logger.Printf("warning: failed to configure TUN device: %v", err)
						_ = tun.Close()
						c.logger.Println("continuing without TUN device...")
					} else {
						c.tunDevice = tun
						c.logger.Printf("TUN device %s is ready (IP=%s)", tun.GetName(), virtualIP)
						// 注册应答若已带来客户端列表，立即同步对端主机路由
						c.syncPeerRoutes()
					}
				}
			}
		} else {
			c.logger.Printf("TUN device not available (%v), continuing in socket-only mode", tunErr)
		}
	}

	// 6. 启动消息读取循环
	c.connector.ReadLoop(c.handleServerMessage)

	// 7. 启动数据转发
	if c.tunDevice != nil {
		go c.forwardTUNToServer()
		// 接收路径：消费 writeChan，将服务端/P2P 数据写入 TUN 设备
		c.tunDevice.WriteLoop()
		c.logger.Println("data forwarding started")
	}

	if c.dataCrypto.Enabled() {
		c.logger.Println("data plane encryption enabled (AES-256-GCM)")
	}

	c.logger.Println("client started successfully")

	// 8. 启动P2P管理器（每分钟检测P2P连通性）
	if err := c.p2pManager.Start(); err != nil {
		c.logger.Printf("warning: failed to start P2P manager: %v", err)
	} else {
		c.logger.Println("P2P manager started (checking connectivity every minute)")
	}

	return nil
}

// Stop 停止客户端
func (c *Client) Stop() error {
	if !atomic.CompareAndSwapInt32(&c.running, 1, 0) {
		return nil
	}

	c.logger.Println("stopping client...")
	select {
	case <-c.stopChan:
	default:
		close(c.stopChan)
	}

	// 关闭P2P管理器
	if c.p2pManager != nil {
		if err := c.p2pManager.Stop(); err != nil {
			c.logger.Printf("close P2P manager error: %v", err)
		}
	}

	// 关闭TUN设备
	if c.tunDevice != nil {
		if err := c.tunDevice.Close(); err != nil {
			c.logger.Printf("close TUN device error: %v", err)
		}
		c.tunDevice = nil
	}

	// 关闭连接器
	if err := c.connector.Close(); err != nil {
		c.logger.Printf("close connector error: %v", err)
	}

	c.logger.Println("client stopped")
	return nil
}

// IsRunning 检查客户端是否运行中
func (c *Client) IsRunning() bool {
	return atomic.LoadInt32(&c.running) == 1
}

// handleServerMessage 处理服务端消息
func (c *Client) handleServerMessage(msg proto.Message) {
	switch msg.Type {
	case proto.MsgTypeRegisterAck:
		c.handleRegisterAck(&msg)

	case proto.MsgTypeHeartbeatAck:
		c.handleHeartbeatAck(&msg)

	case proto.MsgTypeData:
		c.handleDataMessage(&msg)

	case proto.MsgTypeClientList:
		c.handleClientListUpdate(&msg)

	case proto.MsgTypeError:
		c.handleError(&msg)

	case proto.MsgTypeDisconnect:
		c.handleDisconnect(&msg)

	// P2P相关消息处理
	case proto.MsgTypeP2PInfo:
		c.handleP2PInfo(&msg)

	case proto.MsgTypeP2PModeSwitch:
		c.handleP2PModeSwitch(&msg)

	default:
		c.logger.Printf("unknown message type: 0x%02x", msg.Type)
	}
}

// handleRegisterAck 处理注册确认
func (c *Client) handleRegisterAck(msg *proto.Message) {
	ack, ok := msg.Data.(proto.RegisterAckPayload)
	if !ok {
		c.logger.Printf("invalid register ack data type: %T", msg.Data)
		return
	}

	c.logger.Printf("server confirmed registration: clientID=%s, virtualIP=%s",
		ack.ClientID, ack.VirtualIP)

	// 更新客户端列表
	if len(ack.ClientList) > 0 {
		c.updateClientList(ack.ClientList)
	}
}

// handleHeartbeatAck 处理心跳确认
func (c *Client) handleHeartbeatAck(msg *proto.Message) {
	c.logger.Printf("heartbeat acknowledged (clientID=%s)", msg.ClientID)
}

// handleDataMessage 处理数据消息
func (c *Client) handleDataMessage(msg *proto.Message) {
	dp, ok := msg.Data.(proto.DataPayload)
	if !ok {
		// 尝试从 Payload 反序列化
		var dataPayload proto.DataPayload
		if err := json.Unmarshal(msg.Payload, &dataPayload); err != nil {
			c.logger.Printf("parse data message error: %v", err)
			return
		}
		dp = dataPayload
	}

	// 解密数据包（对端加密密钥不一致或数据损坏时丢弃）
	packet := c.dataCrypto.Decrypt(dp.Data)
	if packet == nil {
		c.logger.Printf("decrypt data from %s failed, dropped (%d bytes)", dp.SrcIP, len(dp.Data))
		return
	}

	// 如果有TUN设备，转发到TUN设备
	if c.tunDevice != nil && c.tunDevice.IsRunning() {
		if !c.tunDevice.WritePacket(packet) {
			c.logger.Println("failed to write packet to TUN device (channel full)")
		}
	} else {
		c.logger.Printf("received data from %s:%d to %s:%d (%s, %d bytes), no TUN device",
			dp.SrcIP, dp.SrcPort, dp.DstIP, dp.DstPort, dp.Protocol, len(dp.Data))
	}
}

// handleClientListUpdate 处理客户端列表更新
func (c *Client) handleClientListUpdate(msg *proto.Message) {
	clients, ok := msg.Data.([]proto.ClientInfo)
	if !ok {
		// 尝试从 Payload 反序列化
		var clientList []proto.ClientInfo
		if err := json.Unmarshal(msg.Payload, &clientList); err != nil {
			c.logger.Printf("parse client list error: %v", err)
			return
		}
		clients = clientList
	}

	c.updateClientList(clients)
}

// handleError 处理错误消息
func (c *Client) handleError(msg *proto.Message) {
	errPayload, ok := msg.Data.(proto.ErrorPayload)
	if !ok {
		var ep proto.ErrorPayload
		if err := json.Unmarshal(msg.Payload, &ep); err != nil {
			c.logger.Printf("server error (raw): %s", string(msg.Payload))
			return
		}
		errPayload = ep
	}
	c.logger.Printf("server error: code=%d, message=%s", errPayload.Code, errPayload.Message)
}

// handleDisconnect 处理断开连接消息
func (c *Client) handleDisconnect(msg *proto.Message) {
	c.logger.Printf("server requested disconnect")
	atomic.StoreInt32(&c.running, 0)
}

// handleP2PInfo 处理P2P打洞信息
func (c *Client) handleP2PInfo(msg *proto.Message) {
	info, ok := msg.Data.(proto.P2PInfoPayload)
	if !ok {
		var p2pInfo proto.P2PInfoPayload
		if err := json.Unmarshal(msg.Payload, &p2pInfo); err != nil {
			c.logger.Printf("parse P2P info error: %v", err)
			return
		}
		info = p2pInfo
	}

	c.logger.Printf("received P2P info for peer %s", info.TargetVirtualIP)
	c.p2pManager.HandleP2PInfo(&info)
}

// handleP2PModeSwitch 处理P2P模式切换通知
func (c *Client) handleP2PModeSwitch(msg *proto.Message) {
	switchMsg, ok := msg.Data.(proto.P2PModeSwitchPayload)
	if !ok {
		var p2pSwitch proto.P2PModeSwitchPayload
		if err := json.Unmarshal(msg.Payload, &p2pSwitch); err != nil {
			c.logger.Printf("parse P2P mode switch error: %v", err)
			return
		}
		switchMsg = p2pSwitch
	}

	c.p2pManager.HandleP2PModeSwitch(&switchMsg)
}

// forwardTUNToServer 将TUN设备数据转发到服务器（支持P2P模式）
func (c *Client) forwardTUNToServer() {
	if c.tunDevice == nil {
		return
	}

	virtualIP := c.connector.GetVirtualIP()

	c.tunDevice.ReadLoop(func(packet []byte) {
		if !c.IsRunning() || !c.connector.IsConnected() {
			return
		}

		// 从IP包头解析目标IP
		dstIP := ""
		srcPort := 0
		dstPort := 0
		protocol := "tcp"

		if len(packet) >= 20 {
			// IPv4 头部: 源IP在偏移 12-15, 目标IP在偏移 16-19
			_ = fmt.Sprintf("%d.%d.%d.%d",
				packet[12], packet[13], packet[14], packet[15])
			dstIP = fmt.Sprintf("%d.%d.%d.%d",
				packet[16], packet[17], packet[18], packet[19])

			// 协议在偏移 9
			if len(packet) > 9 {
				switch packet[9] {
				case 6:
					protocol = "tcp"
				case 17:
					protocol = "udp"
				default:
					protocol = "other"
				}
			}
		}

		// 根据P2P模式选择发送路径
		// 加密在发送前统一完成，中继与 P2P 路径密文一致
		packet = c.dataCrypto.Encrypt(packet)
		if packet == nil {
			c.logger.Println("encrypt packet failed, dropped")
			return
		}

		if c.p2pManager != nil && c.p2pManager.HasP2PConnection(dstIP) {
			// 使用P2P直接发送
			if err := c.p2pManager.SendData(dstIP, packet); err != nil {
				c.logger.Printf("P2P send failed, falling back to relay: %v", err)
				// 回退到relay模式
				msg := proto.NewDataMessage(virtualIP, dstIP, packet, protocol, srcPort, dstPort)
				if err := c.connector.SendData(msg); err != nil {
					c.logger.Printf("forward TUN to server error: %v", err)
				}
			}
		} else {
			// 使用服务器转发
			msg := proto.NewDataMessage(virtualIP, dstIP, packet, protocol, srcPort, dstPort)
			if err := c.connector.SendData(msg); err != nil {
				c.logger.Printf("forward TUN to server error: %v", err)
			}
		}
	})
}

// updateClientList 更新客户端列表
func (c *Client) updateClientList(clients []proto.ClientInfo) {
	c.mu.Lock()

	c.clientList = make([]proto.ClientInfo, len(clients))
	copy(c.clientList, clients)

	peerIPs := make([]string, 0, len(clients))
	for _, ci := range c.clientList {
		peerIPs = append(peerIPs, ci.VirtualIP)
	}
	c.mu.Unlock()

	c.logger.Printf("client list updated: %d clients", len(clients))
	for _, ci := range clients {
		c.logger.Printf("  - %s (%s) IP=%s",
			ci.ClientName, ci.ClientID, ci.VirtualIP)
	}

	// 列表变化后同步对端 /32 主机路由（macOS 生效，其余平台 no-op）
	if c.tunDevice != nil && c.tunDevice.IsRunning() {
		c.tunDevice.SyncPeerRoutes(peerIPs)
	}

	// 列表更新后立即探测新的可直连对端（限频）
	if c.p2pManager != nil {
		go c.p2pManager.OnClientListUpdate()
	}
}

// syncPeerRoutes 将当前在线对端同步到 TUN 设备的主机路由。
func (c *Client) syncPeerRoutes() {
	c.mu.RLock()
	peerIPs := make([]string, 0, len(c.clientList))
	for _, ci := range c.clientList {
		peerIPs = append(peerIPs, ci.VirtualIP)
	}
	c.mu.RUnlock()

	if c.tunDevice != nil && c.tunDevice.IsRunning() {
		c.tunDevice.SyncPeerRoutes(peerIPs)
	}
}

// GetClientList 获取客户端列表
func (c *Client) GetClientList() []proto.ClientInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()

	result := make([]proto.ClientInfo, len(c.clientList))
	copy(result, c.clientList)
	return result
}

// GetVirtualIP 获取虚拟IP
func (c *Client) GetVirtualIP() string {
	return c.connector.GetVirtualIP()
}

// GetClientID 获取客户端ID
func (c *Client) GetClientID() string {
	return c.connector.GetClientID()
}

// GetConnector 获取连接器
func (c *Client) GetConnector() *Connector {
	return c.connector
}

// GetTUNDevice 获取TUN设备
func (c *Client) GetTUNDevice() *TUNDevice {
	return c.tunDevice
}

// WaitForShutdown 等待客户端停止
func (c *Client) WaitForShutdown() {
	<-c.stopChan
	// 额外等待一段时间确保资源清理
	time.Sleep(1 * time.Second)
}
