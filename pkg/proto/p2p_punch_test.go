package proto

import (
	"bytes"
	"testing"
)

func TestP2PPunchMessagesRoundTrip(t *testing.T) {
	// 打洞端点上报
	reg := NewP2PPunchRegMessage("client-a-123", 53057)
	frame, err := reg.Encode()
	if err != nil {
		t.Fatalf("encode punch reg: %v", err)
	}
	decoded, err := DecodeBytes(frame)
	if err != nil {
		t.Fatalf("decode punch reg: %v", err)
	}
	if decoded.Type != MsgTypeP2PPunchReg {
		t.Fatalf("type = 0x%02x", decoded.Type)
	}
	got, ok := decoded.Data.(P2PPunchRegPayload)
	if !ok || got.ClientID != "client-a-123" || got.LocalPort != 53057 {
		t.Fatalf("payload = %+v ok=%v", got, ok)
	}

	// 打洞包
	punch := NewP2PPunchMessage("client-a-123", "10.0.0.1", "token-xyz", true)
	frame2, err := punch.Encode()
	if err != nil {
		t.Fatalf("encode punch: %v", err)
	}
	decoded2, err := DecodeBytes(frame2)
	if err != nil {
		t.Fatalf("decode punch: %v", err)
	}
	p, ok := decoded2.Data.(P2PPunchPayload)
	if !ok || p.SourceClientID != "client-a-123" || p.SourceVirtualIP != "10.0.0.1" ||
		p.Token != "token-xyz" || !p.Confirm {
		t.Fatalf("payload = %+v ok=%v", p, ok)
	}
}

func TestP2PInfoWithUDPEndpoint(t *testing.T) {
	info := NewP2PInfoMessage("peer-1", "10.0.0.4", "1.2.3.4:5000",
		[]string{"192.168.1.10"}, "tok", "5.6.7.8:40000", 40000)
	frame, err := info.Encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	decoded, err := DecodeBytes(frame)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	got, ok := decoded.Data.(P2PInfoPayload)
	if !ok {
		t.Fatalf("payload type %T", decoded.Data)
	}
	if got.PeerUDPPublicAddr != "5.6.7.8:40000" || got.PeerUDPPort != 40000 || got.TargetVirtualIP != "10.0.0.4" ||
		len(got.LocalAddrs) != 1 || got.LocalAddrs[0] != "192.168.1.10" || got.Token != "tok" {
		t.Fatalf("payload = %+v", got)
	}
}

func TestRegisterPayloadLocalAddrs(t *testing.T) {
	reg := RegisterPayload{
		ClientName: "n",
		VerifyCode: "c",
		LocalAddrs: []string{"127.0.0.1", "192.168.1.5"},
	}
	frame, err := (&Message{Type: MsgTypeRegister, Data: reg}).Encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	decoded, err := DecodeBytes(frame)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	got, ok := decoded.Data.(RegisterPayload)
	if !ok || len(got.LocalAddrs) != 2 || got.LocalAddrs[0] != "127.0.0.1" {
		t.Fatalf("payload = %+v ok=%v", got, ok)
	}
	_ = bytes.MinRead
}
