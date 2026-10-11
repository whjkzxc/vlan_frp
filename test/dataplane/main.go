// dataplane 是端到端数据面测试工具。
//
// 它以真实协议客户端的身份连接 vlan-frps 服务端，验证:
//  1. 两个客户端注册并获得不同的虚拟 IP
//  2. 客户端 A -> 客户端 B 的数据经服务端中继后原样到达
//  3. 目标 IP 不在线时服务端不崩溃 (静默丢弃)
//  4. 客户端发送 Disconnect 后，服务端广播的客户端列表中不再包含它
//
// 用法:
//
//	go run ./test/dataplane -server 127.0.0.1:19700 -code <verify_code> -a relay-a -b relay-b
//
// 全部断言通过时退出码为 0，否则打印 FAIL 并以非 0 退出。
package main

import (
	"bytes"
	"flag"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/vlan-frp/pkg/proto"
)

var (
	serverAddr = flag.String("server", "127.0.0.1:7000", "服务端 TCP 地址")
	verifyCode = flag.String("code", "", "验证码")
	nameA      = flag.String("a", "relay-a", "客户端 A 名称")
	nameB      = flag.String("b", "relay-b", "客户端 B 名称")
)

func fatalf(format string, args ...interface{}) {
	fmt.Printf("FAIL: "+format+"\n", args...)
	os.Exit(1)
}

// dialClient 连接服务端并完成注册，返回连接、clientID 和虚拟 IP。
func dialClient(name string) (net.Conn, string, string) {
	conn, err := net.DialTimeout("tcp", *serverAddr, 5*time.Second)
	if err != nil {
		fatalf("client %s dial: %v", name, err)
	}

	reg := proto.NewRegisterMessage(name, *verifyCode)
	if err := sendMsg(conn, &reg); err != nil {
		fatalf("client %s send register: %v", name, err)
	}

	msg, err := proto.Decode(conn)
	if err != nil {
		fatalf("client %s read register ack: %v", name, err)
	}
	if msg.Type != proto.MsgTypeRegisterAck {
		fatalf("client %s expected register ack, got 0x%02x", name, msg.Type)
	}
	ack, ok := msg.Data.(proto.RegisterAckPayload)
	if !ok {
		fatalf("client %s invalid register ack payload", name)
	}
	if ack.ClientID == "" || ack.VirtualIP == "" {
		fatalf("client %s empty clientID/virtualIP in ack", name)
	}
	return conn, ack.ClientID, ack.VirtualIP
}

func sendMsg(conn net.Conn, msg *proto.Message) error {
	data, err := msg.Encode()
	if err != nil {
		return err
	}
	_, err = conn.Write(data)
	return err
}

func main() {
	flag.Parse()
	if *verifyCode == "" {
		fatalf("verify code is required (-code)")
	}

	connA, idA, ipA := dialClient(*nameA)
	defer connA.Close()
	connB, _, ipB := dialClient(*nameB)
	defer connB.Close()
	fmt.Printf("PASS registered: %s=%s, %s=%s\n", *nameA, ipA, *nameB, ipB)

	if ipA == ipB {
		fatalf("duplicate virtual IP allocated: %s", ipA)
	}

	// A -> B 发送一段带随机前缀的数据
	payload := []byte(fmt.Sprintf("e2e-payload-%d", time.Now().UnixNano()))
	dataMsg := proto.NewDataMessage(ipA, ipB, payload, "tcp", 12345, 54321)
	if err := sendMsg(connA, &dataMsg); err != nil {
		fatalf("send data A->B: %v", err)
	}

	// B 读取消息直到收到 Data (途中可能先收到 ClientList 广播)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if time.Now().After(deadline) {
			fatalf("timed out waiting for data message on client B")
		}
		connB.SetReadDeadline(deadline)
		msg, err := proto.Decode(connB)
		if err != nil {
			fatalf("client B read: %v", err)
		}
		if msg.Type != proto.MsgTypeData {
			continue
		}
		dp, ok := msg.Data.(proto.DataPayload)
		if !ok {
			fatalf("client B invalid data payload")
		}
		if !bytes.Equal(dp.Data, payload) {
			fatalf("payload mismatch: got %q want %q", dp.Data, payload)
		}
		if dp.SrcIP != ipA || dp.DstIP != ipB {
			fatalf("route mismatch: got %s->%s want %s->%s", dp.SrcIP, dp.DstIP, ipA, ipB)
		}
		fmt.Printf("PASS relay: %s -> %s (%d bytes)\n", ipA, ipB, len(payload))
		break
	}

	// 发往不存在 IP 的数据应被服务端安全忽略，A 不受影响
	ghost := proto.NewDataMessage(ipA, "10.255.255.254", []byte("nobody-home"), "tcp", 1, 1)
	if err := sendMsg(connA, &ghost); err != nil {
		fatalf("send data to unknown dst: %v", err)
	}

	// A 发送 Disconnect 后，B 收到的客户端列表更新中不应再有 A
	dcMsg := proto.NewDisconnectMessage(idA)
	if err := sendMsg(connA, &dcMsg); err != nil {
		fatalf("send disconnect: %v", err)
	}
	connA.Close()

	deadline = time.Now().Add(10 * time.Second)
	for {
		if time.Now().After(deadline) {
			fatalf("timed out waiting for client list update after disconnect")
		}
		connB.SetReadDeadline(deadline)
		msg, err := proto.Decode(connB)
		if err != nil {
			fatalf("client B read after disconnect: %v", err)
		}
		if msg.Type != proto.MsgTypeClientList {
			continue
		}
		list, ok := msg.Data.([]proto.ClientInfo)
		if !ok {
			fatalf("client B invalid client list payload")
		}
		for _, ci := range list {
			if ci.ClientID == idA {
				fatalf("client A still present in list after disconnect")
			}
		}
		fmt.Printf("PASS disconnect cleanup: list now has %d clients\n", len(list))
		break
	}

	fmt.Println("ALL DATAPLANE TESTS PASSED")
}
