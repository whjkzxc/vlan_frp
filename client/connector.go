package client

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vlan-frp/pkg/config"
	"github.com/vlan-frp/pkg/proto"
)

// Connector 管理与服务器的连接
type Connector struct {
	config        *config.ClientConfig
	conn          net.Conn
	clientID      string
	virtualIP     string
	serverAddr    string
	connected     int32 // atomic
	reconnectChan chan struct{}
	readHandler   func(proto.Message)
	readMu        sync.Mutex
	logger        *log.Logger
	mu            sync.Mutex
	writeMu       sync.Mutex
	stopChan      chan struct{}
}

// NewConnector 创建新的连接器
func NewConnector(cfg *config.ClientConfig) *Connector {
	return &Connector{
		config:        cfg,
		serverAddr:    cfg.GetServerAddr(),
		reconnectChan: make(chan struct{}, 1),
		logger:        log.New(log.Writer(), "[connector] ", log.LstdFlags|log.Lshortfile),
		stopChan:      make(chan struct{}),
	}
}

// Connect 连接服务器
func (c *Connector) Connect() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn != nil {
		_ = c.conn.Close()
	}

	tcpAddr, err := net.ResolveTCPAddr("tcp", c.serverAddr)
	if err != nil {
		return fmt.Errorf("resolve server address: %w", err)
	}

	conn, err := net.DialTimeout("tcp", tcpAddr.String(), 10*time.Second)
	if err != nil {
		return fmt.Errorf("dial server: %w", err)
	}

	c.conn = conn
	atomic.StoreInt32(&c.connected, 1)
	c.logger.Printf("connected to server %s", c.serverAddr)

	return nil
}

// Register 发送注册请求
func (c *Connector) Register() error {
	verifyCode := c.config.AuthCode
	if verifyCode == "" {
		verifyCode = c.config.VerifyCode
	}

	reg := proto.RegisterPayload{
		ClientName: c.config.ClientName,
		VerifyCode: verifyCode,
	}
	msg := proto.Message{Type: proto.MsgTypeRegister, Data: reg}

	if err := c.SendData(msg); err != nil {
		return fmt.Errorf("send register message: %w", err)
	}

	c.logger.Printf("register request sent (name=%s, requestedIP=%s)",
		c.config.ClientName, c.config.RequestedIP)
	return nil
}

// HandleRegistrationResp 处理注册响应
func (c *Connector) HandleRegistrationResp() error {
	msg, err := proto.Decode(c.conn)
	if err != nil {
		return fmt.Errorf("read register response: %w", err)
	}

	if msg.Type != proto.MsgTypeRegisterAck {
		// 服务端拒绝注册时透传其下发的错误原因（如 invalid verify code）
		if msg.Type == proto.MsgTypeError {
			if ep, ok := msg.Data.(proto.ErrorPayload); ok && ep.Message != "" {
				return fmt.Errorf("服务端拒绝注册: %s", ep.Message)
			}
			var ep proto.ErrorPayload
			if err := unmarshalJSON(msg.Payload, &ep); err == nil && ep.Message != "" {
				return fmt.Errorf("服务端拒绝注册: %s", ep.Message)
			}
		}
		return fmt.Errorf("expected register ack (0x%02x), got 0x%02x", proto.MsgTypeRegisterAck, msg.Type)
	}

	ack, ok := msg.Data.(proto.RegisterAckPayload)
	if !ok {
		// 尝试从 Payload 反序列化
		var ackPayload proto.RegisterAckPayload
		if err := unmarshalJSON(msg.Payload, &ackPayload); err != nil {
			return fmt.Errorf("parse register ack payload: %w", err)
		}
		ack = ackPayload
	}

	c.mu.Lock()
	c.clientID = ack.ClientID
	c.virtualIP = ack.VirtualIP
	c.mu.Unlock()

	c.logger.Printf("registered successfully: clientID=%s, virtualIP=%s",
		ack.ClientID, ack.VirtualIP)
	return nil
}

// SendHeartbeat 发送心跳
func (c *Connector) SendHeartbeat() error {
	c.mu.Lock()
	clientID := c.clientID
	c.mu.Unlock()

	msg := proto.NewHeartbeatMessage(clientID)

	if err := c.SendData(msg); err != nil {
		return fmt.Errorf("send heartbeat: %w", err)
	}

	c.logger.Printf("heartbeat sent (clientID=%s)", clientID)
	return nil
}

// StartHeartbeat 启动心跳goroutine
func (c *Connector) StartHeartbeat(interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				if !c.IsConnected() {
					c.logger.Println("heartbeat: not connected, skipping")
					continue
				}
				if err := c.SendHeartbeat(); err != nil {
					c.logger.Printf("heartbeat error: %v", err)
					atomic.StoreInt32(&c.connected, 0)
					// 触发重连
					select {
					case c.reconnectChan <- struct{}{}:
					default:
					}
				}
			case <-c.stopChan:
				c.logger.Println("heartbeat stopped")
				return
			}
		}
	}()
}

// Reconnect 重连逻辑
func (c *Connector) Reconnect() error {
	c.logger.Println("reconnecting to server...")
	atomic.StoreInt32(&c.connected, 0)

	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}

	// 等待重连间隔
	time.Sleep(c.config.ReconnectInterval)

	// 尝试连接
	if err := c.Connect(); err != nil {
		return fmt.Errorf("reconnect: %w", err)
	}

	// 重新注册
	if err := c.Register(); err != nil {
		_ = c.conn.Close()
		c.conn = nil
		atomic.StoreInt32(&c.connected, 0)
		return fmt.Errorf("reconnect register: %w", err)
	}

	// 处理注册响应
	if err := c.HandleRegistrationResp(); err != nil {
		_ = c.conn.Close()
		c.conn = nil
		atomic.StoreInt32(&c.connected, 0)
		return fmt.Errorf("reconnect register response: %w", err)
	}

	c.logger.Printf("reconnected successfully: clientID=%s, virtualIP=%s",
		c.clientID, c.virtualIP)

	// 重启读取循环：旧循环已随连接断开退出，
	// 不重启将导致重连后无法接收服务端消息（心跳ACK/列表/数据）
	c.readMu.Lock()
	handler := c.readHandler
	c.readMu.Unlock()
	if handler != nil {
		c.ReadLoop(handler)
	}
	return nil
}

// StartReconnectLoop 启动重连循环
func (c *Connector) StartReconnectLoop() {
	go func() {
		reconnectCount := 0

		for {
			select {
			case <-c.reconnectChan:
				if c.IsConnected() {
					continue
				}

				if c.config.MaxReconnectTimes > 0 &&
					reconnectCount >= c.config.MaxReconnectTimes {
					c.logger.Printf("max reconnect times (%d) reached, giving up",
						c.config.MaxReconnectTimes)
					return
				}

				if err := c.Reconnect(); err != nil {
					reconnectCount++
					c.logger.Printf("reconnect attempt %d failed: %v",
						reconnectCount, err)

					// 继续尝试重连
					select {
					case c.reconnectChan <- struct{}{}:
					default:
					}
				} else {
					reconnectCount = 0
				}

			case <-c.stopChan:
				c.logger.Println("reconnect loop stopped")
				return
			}
		}
	}()
}

// SendData 发送数据消息
func (c *Connector) SendData(msg proto.Message) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if c.conn == nil {
		return fmt.Errorf("not connected")
	}

	data, err := msg.Encode()
	if err != nil {
		return fmt.Errorf("encode message: %w", err)
	}

	_, err = c.conn.Write(data)
	if err != nil {
		return fmt.Errorf("write message: %w", err)
	}

	return nil
}

// ReadLoop 读取消息循环。
// 连接断开时循环退出；重连成功后由 Reconnect 自动重启（复用已注册的回调）。
func (c *Connector) ReadLoop(onMessage func(proto.Message)) {
	c.readMu.Lock()
	c.readHandler = onMessage
	c.readMu.Unlock()

	go func() {
		for {
			select {
			case <-c.stopChan:
				return
			default:
			}

			if c.conn == nil {
				time.Sleep(100 * time.Millisecond)
				continue
			}

			msg, err := proto.Decode(c.conn)
			if err != nil {
				c.logger.Printf("read error: %v", err)
				atomic.StoreInt32(&c.connected, 0)

				// 触发重连
				select {
				case c.reconnectChan <- struct{}{}:
				default:
				}
				return
			}

			if onMessage != nil {
				onMessage(*msg)
			}
		}
	}()
}

// Close 关闭连接
func (c *Connector) Close() error {
	select {
	case <-c.stopChan:
		// 已经关闭
	default:
		close(c.stopChan)
	}
	atomic.StoreInt32(&c.connected, 0)

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn != nil {
		// 发送断开连接消息
		if c.clientID != "" {
			msg := proto.NewDisconnectMessage(c.clientID)
			data, err := msg.Encode()
			if err == nil {
				_, _ = c.conn.Write(data)
			}
		}
		err := c.conn.Close()
		c.conn = nil
		return err
	}

	return nil
}

// IsConnected 检查是否已连接
func (c *Connector) IsConnected() bool {
	return atomic.LoadInt32(&c.connected) == 1
}

// GetVirtualIP 获取虚拟IP
func (c *Connector) GetVirtualIP() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.virtualIP
}

// GetClientID 获取客户端ID
func (c *Connector) GetClientID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clientID
}

// GetConn 获取底层连接（用于数据转发）
func (c *Connector) GetConn() net.Conn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn
}

// unmarshalJSON JSON反序列化辅助函数
func unmarshalJSON(data []byte, v interface{}) error {
	if len(data) == 0 {
		return fmt.Errorf("empty data")
	}
	return json.Unmarshal(data, v)
}
