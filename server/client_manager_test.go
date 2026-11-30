package server

import (
	"io"
	"log"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/vlan-frp/pkg/config"
	"github.com/vlan-frp/pkg/ippool"
	"github.com/vlan-frp/pkg/proto"
)

// newTestClientManager 构造带保留表的 ClientManager（保留表写入临时文件）。
func newTestClientManager(t *testing.T) (*ClientManager, *ReservationManager, *ippool.IPPool) {
	t.Helper()

	cfg := config.DefaultServerConfig()
	cfg.VerifyCode = "test-code"

	pool, err := ippool.NewIPPool(cfg.Subnet)
	if err != nil {
		t.Fatalf("create IP pool: %v", err)
	}

	resvPath := filepath.Join(t.TempDir(), "reservations.json")
	resv, err := NewReservationManager(cfg.Subnet, resvPath)
	if err != nil {
		t.Fatalf("create reservations: %v", err)
	}

	cm := NewClientManager(cfg, pool, resv)
	cm.logger = log.New(io.Discard, "", 0)
	return cm, resv, pool
}

// serveConn 在 net.Pipe 上模拟一次客户端注册：返回客户端侧连接、
// 服务端推送消息的通道（含 Ack/广播），以及停止清理函数。
func serveConn(t *testing.T, cm *ClientManager, name, code string) (net.Conn, chan *proto.Message) {
	t.Helper()

	clientSide, serverSide := net.Pipe()

	msgs := make(chan *proto.Message, 64)
	go func() {
		for {
			msg, err := proto.Decode(clientSide)
			if err != nil {
				close(msgs)
				return
			}
			msgs <- msg
		}
	}()

	go cm.HandleConnection(serverSide)

	reg := proto.NewRegisterMessage(name, code)
	if _, err := clientSide.Write(mustEncode(t, &reg)); err != nil {
		t.Fatalf("write register: %v", err)
	}
	return clientSide, msgs
}

func mustEncode(t *testing.T, m *proto.Message) []byte {
	t.Helper()
	data, err := m.Encode()
	if err != nil {
		t.Fatalf("encode message: %v", err)
	}
	return data
}

// waitAck 从消息通道中等待注册应答（跳过其他广播消息）。
func waitAck(t *testing.T, msgs chan *proto.Message) proto.RegisterAckPayload {
	t.Helper()
	for {
		select {
		case msg, ok := <-msgs:
			if !ok {
				t.Fatalf("connection closed before register ack")
			}
			if msg.Type == proto.MsgTypeRegisterAck {
				ack, _ := msg.Data.(proto.RegisterAckPayload)
				return ack
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timeout waiting for register ack")
		}
	}
}

// TestHandleConnectionSameNameTakeover 验证同名客户端重连时接管旧连接：
// 旧连接未断开（模拟半开连接未超期）时，新注册应拿到同一保留 IP，
// 旧连接被踢除，且保留 IP 不再回退自动分配。
func TestHandleConnectionSameNameTakeover(t *testing.T) {
	cm, resv, pool := newTestClientManager(t)
	if err := resv.Set("vmware-1", "10.0.0.9", "manual"); err != nil {
		t.Fatalf("set reservation: %v", err)
	}

	// 第一次注册：正常拿到保留 IP
	conn1, msgs1 := serveConn(t, cm, "vmware-1", "test-code")
	ack1 := waitAck(t, msgs1)
	if ack1.VirtualIP != "10.0.0.9" {
		t.Fatalf("first registration got %s, want reserved 10.0.0.9", ack1.VirtualIP)
	}

	// 第二次注册同名客户端（旧连接 conn1 仍然在线，模拟半开连接未超期）
	conn2, msgs2 := serveConn(t, cm, "vmware-1", "test-code")
	ack2 := waitAck(t, msgs2)
	if ack2.VirtualIP != "10.0.0.9" {
		t.Fatalf("takeover registration got %s, want reserved 10.0.0.9 (drift)", ack2.VirtualIP)
	}
	if ack2.ClientID == ack1.ClientID {
		t.Fatalf("takeover should create a new client ID")
	}

	// 旧连接应被踢除：只剩 1 个在线客户端
	if got := cm.ClientCount(); got != 1 {
		t.Fatalf("client count = %d, want 1 after takeover", got)
	}

	// 旧连接已被关闭（读侧返回错误/EOF）
	conn1.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 16)
	if n, err := conn1.Read(buf); err == nil && n > 0 {
		t.Fatalf("stale connection should be closed after takeover")
	}

	// IP 池状态：10.0.0.9 由新 clientID 持有
	if ip, ok := pool.GetIP(ack2.ClientID); !ok || ip != "10.0.0.9" {
		t.Fatalf("pool maps new client to %s (found=%v), want 10.0.0.9", ip, ok)
	}

	// 保留表未被回退分配污染
	if r, ok := resv.GetByName("vmware-1"); !ok || r.IP != "10.0.0.9" {
		t.Fatalf("reservation changed: %+v", r)
	}

	conn2.Close()
}

// TestHandleConnectionDifferentNamesNoInterference 验证不同名称互不干扰：
// B 注册时不得抢走 A 的保留 IP，A 保持在线。
func TestHandleConnectionDifferentNamesNoInterference(t *testing.T) {
	cm, resv, _ := newTestClientManager(t)
	if err := resv.Set("vmware-1", "10.0.0.9", "manual"); err != nil {
		t.Fatalf("set reservation: %v", err)
	}

	connA, msgsA := serveConn(t, cm, "vmware-1", "test-code")
	ackA := waitAck(t, msgsA)
	if ackA.VirtualIP != "10.0.0.9" {
		t.Fatalf("client A got %s, want 10.0.0.9", ackA.VirtualIP)
	}

	// B 无保留，顺序分配应跳过被保留的 10.0.0.9
	connB, msgsB := serveConn(t, cm, "windows_client", "test-code")
	ackB := waitAck(t, msgsB)
	if ackB.VirtualIP == "10.0.0.9" {
		t.Fatalf("client B stole reserved IP 10.0.0.9")
	}

	if got := cm.ClientCount(); got != 2 {
		t.Fatalf("client count = %d, want 2", got)
	}

	connA.Close()
	connB.Close()
}
