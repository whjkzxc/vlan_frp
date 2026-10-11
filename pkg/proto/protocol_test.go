package proto

import (
	"bytes"
	"reflect"
	"testing"
)

// TestEncodeDecodeRoundTrip 验证帧格式修复后的编解码回环:
// header 声明 clientID 长度，带 ClientID 的消息 body 不再错位。
func TestEncodeDecodeRoundTrip(t *testing.T) {
	ack := NewRegisterAckMessage("client-a-1234567890", "10.0.0.1", []ClientInfo{
		{ClientID: "client-a-1234567890", ClientName: "client-a", VirtualIP: "10.0.0.1", RealAddr: "1.2.3.4:5000", ConnectedAt: 1700000000},
	})

	data, err := ack.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	msg, err := Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	if msg.Type != MsgTypeRegisterAck {
		t.Errorf("Type = 0x%02x, want 0x%02x", msg.Type, MsgTypeRegisterAck)
	}
	if msg.ClientID != "client-a-1234567890" {
		t.Errorf("ClientID = %q, want client-a-1234567890", msg.ClientID)
	}
	decodedAck, ok := msg.Data.(RegisterAckPayload)
	if !ok {
		t.Fatalf("Data type = %T, want RegisterAckPayload", msg.Data)
	}
	if decodedAck.VirtualIP != "10.0.0.1" {
		t.Errorf("VirtualIP = %q, want 10.0.0.1", decodedAck.VirtualIP)
	}
	if len(decodedAck.ClientList) != 1 || decodedAck.ClientList[0].ClientName != "client-a" {
		t.Errorf("ClientList = %+v, want 1 entry for client-a", decodedAck.ClientList)
	}
}

func TestEncodeDecodeHeartbeatWithClientIDOnly(t *testing.T) {
	hb := NewHeartbeatMessage("client-b-9876543210")
	data, err := hb.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	msg, err := Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if msg.Type != MsgTypeHeartbeat {
		t.Errorf("Type = 0x%02x, want 0x%02x", msg.Type, MsgTypeHeartbeat)
	}
	if msg.ClientID != "client-b-9876543210" {
		t.Errorf("ClientID = %q, want client-b-9876543210", msg.ClientID)
	}
	if len(msg.Payload) != 0 {
		t.Errorf("Payload len = %d, want 0", len(msg.Payload))
	}
}

func TestEncodeDecodeDataPayload(t *testing.T) {
	payload := []byte("packet-bytes-001")
	dataMsg := NewDataMessage("10.0.0.1", "10.0.0.2", payload, "tcp", 1234, 80)

	data, err := dataMsg.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	msg, err := Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if msg.ClientID != "" {
		t.Errorf("ClientID = %q, want empty", msg.ClientID)
	}
	dp, ok := msg.Data.(DataPayload)
	if !ok {
		t.Fatalf("Data type = %T, want DataPayload", msg.Data)
	}
	if !bytes.Equal(dp.Data, payload) {
		t.Errorf("Data = %q, want %q", dp.Data, payload)
	}
	if dp.SrcIP != "10.0.0.1" || dp.DstIP != "10.0.0.2" || dp.Protocol != "tcp" {
		t.Errorf("DataPayload = %+v", dp)
	}
}

func TestEncodeDecodeClientList(t *testing.T) {
	list := []ClientInfo{
		{ClientID: "a", ClientName: "client-a", VirtualIP: "10.0.0.1"},
		{ClientID: "b", ClientName: "client-b", VirtualIP: "10.0.0.2"},
	}
	msg0 := NewClientListMessage(list)

	data, err := msg0.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	msg, err := Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	decoded, ok := msg.Data.([]ClientInfo)
	if !ok {
		t.Fatalf("Data type = %T, want []ClientInfo", msg.Data)
	}
	if !reflect.DeepEqual(decoded, list) {
		t.Errorf("ClientList = %+v, want %+v", decoded, list)
	}
}

func TestDecodeTruncatedInput(t *testing.T) {
	if _, err := Decode(bytes.NewReader([]byte{0x01, 0x00})); err == nil {
		t.Fatal("expected error decoding truncated header")
	}
}

func TestDecodeRejectsOversizedLengths(t *testing.T) {
	// clientID 长度字段超限
	bad := []byte{0x01, 0x00, 0xFF, 0xFF, 0x00, 0x00, 0x00, 0x00}
	if _, err := Decode(bytes.NewReader(bad)); err == nil {
		t.Fatal("expected error for oversized client id length")
	}
}
