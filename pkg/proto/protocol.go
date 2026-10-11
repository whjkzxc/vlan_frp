package proto

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
)

// Message types
const (
	MsgTypeRegister     byte = 0x01
	MsgTypeRegisterAck  byte = 0x02
	MsgTypeHeartbeat    byte = 0x03
	MsgTypeHeartbeatAck byte = 0x04
	MsgTypeData         byte = 0x05
	MsgTypeClientList   byte = 0x06
	MsgTypeDisconnect   byte = 0x07
	MsgTypeError        byte = 0xFF

	// P2P related message types
	MsgTypeP2PRequest      byte = 0x10 // 请求P2P打洞信息
	MsgTypeP2PInfo         byte = 0x11 // 服务端返回对端打洞信息
	MsgTypeP2PConnect      byte = 0x12 // P2P连接请求
	MsgTypeP2PConnectAck   byte = 0x13 // P2P连接确认
	MsgTypeP2PHeartbeat    byte = 0x14 // P2P心跳
	MsgTypeP2PHeartbeatAck byte = 0x15 // P2P心跳响应
	MsgTypeP2PData         byte = 0x16 // P2P数据（直接传输）
	MsgTypeP2PModeSwitch   byte = 0x17 // 切换转发模式通知

	// UDP 打洞相关（v1.3.0）
	MsgTypeP2PPunchReg byte = 0x18 // 客户端经UDP通道向服务端上报P2P UDP端点
	MsgTypeP2PPunch    byte = 0x19 // P2P打洞/保活数据报（客户端间UDP直传）
)

// Message represents a protocol message exchanged between client and server.
type Message struct {
	Type      byte        `json:"type"`
	ClientID  string      `json:"client_id,omitempty"`
	Payload   []byte      `json:"payload,omitempty"`
	Timestamp int64       `json:"timestamp,omitempty"`
	Data      interface{} `json:"data,omitempty"`
}

// RegisterPayload is the payload for registration messages.
type RegisterPayload struct {
	ClientName string `json:"client_name"`
	VerifyCode string `json:"verify_code"`
	// LocalAddrs 客户端自报的本机IPv4地址列表（用于同网段P2P直连），
	// 旧版服务端忽略该字段。
	LocalAddrs []string `json:"local_addrs,omitempty"`
}

// RegisterAckPayload is the payload for registration acknowledgement.
type RegisterAckPayload struct {
	ClientID   string       `json:"client_id"`
	VirtualIP  string       `json:"virtual_ip"`
	ClientList []ClientInfo `json:"client_list"`
	// ServerUDPPort 服务端UDP监听端口（P2P打洞端点上报通道），
	// 客户端用它组合 server host 得到服务端UDP地址；旧版服务端为0。
	ServerUDPPort int `json:"server_udp_port,omitempty"`
}

// ClientInfo contains basic information about a connected client.
type ClientInfo struct {
	ClientID    string `json:"client_id"`
	ClientName  string `json:"client_name"`
	VirtualIP   string `json:"virtual_ip"`
	RealAddr    string `json:"real_addr"`
	ConnectedAt int64  `json:"connected_at"`
}

// DataPayload represents tunneled data between clients.
type DataPayload struct {
	SrcIP    string `json:"src_ip"`
	DstIP    string `json:"dst_ip"`
	Data     []byte `json:"data"`
	Protocol string `json:"protocol"`
	SrcPort  int    `json:"src_port"`
	DstPort  int    `json:"dst_port"`
}

// ErrorPayload is the payload for error messages.
type ErrorPayload struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// P2PRequestPayload is the payload for requesting P2P hole punching info.
type P2PRequestPayload struct {
	TargetClientID  string `json:"target_client_id"`  // 目标客户端ID
	TargetVirtualIP string `json:"target_virtual_ip"` // 目标虚拟IP
}

// P2PInfoPayload contains hole punching information for P2P connection.
type P2PInfoPayload struct {
	TargetClientID  string   `json:"target_client_id"`
	TargetVirtualIP string   `json:"target_virtual_ip"`
	PublicAddr      string   `json:"public_addr"` // 对端TCP公网地址
	LocalAddrs      []string `json:"local_addrs"` // 对端自报的本机地址列表
	Token           string   `json:"token"`       // P2P连接令牌
	// PeerUDPPublicAddr 服务端观测到的对端P2P UDP端点（打洞目标）。
	// 为空表示对端UDP端点尚未上报，等待服务端刷新。
	PeerUDPPublicAddr string `json:"peer_udp_public_addr,omitempty"`
	// PeerUDPPort 对端自报的P2P UDP本地监听端口。
	// 与对端自报本地地址组合可构造同网段直连候选，不依赖NAT观测。
	PeerUDPPort int `json:"peer_udp_port,omitempty"`
}

// P2PPunchRegPayload 客户端->服务端(UDP)：上报本机P2P UDP端点。
// 服务端记录源地址作为该客户端的UDP公网映射，并刷新对端P2P信息。
type P2PPunchRegPayload struct {
	ClientID string `json:"client_id"`
	// LocalPort 本机P2P UDP监听端口（与LocalAddrs组合构造直连候选）
	LocalPort int `json:"local_port,omitempty"`
}

// P2PPunchPayload 客户端<->对端(UDP)：打洞探测与保活。
// 携带令牌校验来源合法性；Confirm 标识是对来包的应答。
type P2PPunchPayload struct {
	SourceClientID  string `json:"source_client_id"`
	SourceVirtualIP string `json:"source_virtual_ip"`
	Token           string `json:"token"`
	Confirm         bool   `json:"confirm,omitempty"`
}

// P2PConnectPayload is the payload for P2P connection request.
type P2PConnectPayload struct {
	SourceClientID  string `json:"source_client_id"`
	SourceVirtualIP string `json:"source_virtual_ip"`
	Token           string `json:"token"`
	IsDirect        bool   `json:"is_direct"` // 是否直连成功
}

// P2PConnectAckPayload is the payload for P2P connection acknowledgement.
type P2PConnectAckPayload struct {
	Accepted        bool   `json:"accepted"`
	TargetClientID  string `json:"target_client_id"`
	TargetVirtualIP string `json:"target_virtual_ip"`
	Message         string `json:"message"`
}

// P2PHeartbeatPayload is the payload for P2P heartbeat.
type P2PHeartbeatPayload struct {
	ClientID  string `json:"client_id"`
	Timestamp int64  `json:"timestamp"`
}

// P2PModeSwitchPayload notifies client to switch forwarding mode.
type P2PModeSwitchPayload struct {
	TargetClientID  string `json:"target_client_id"`
	TargetVirtualIP string `json:"target_virtual_ip"`
	Mode            string `json:"mode"` // "p2p" or "relay"
	Reason          string `json:"reason"`
}

// HeaderSize is the size of the message header in bytes.
const HeaderSize = 8

// Encode serializes a Message into bytes for transmission.
//
// 帧格式: [type 1B][reserved 1B][clientID 长度 2B][payload 长度 4B][clientID][payload]
func (m *Message) Encode() ([]byte, error) {
	var payload []byte
	var err error

	if m.Data != nil {
		payload, err = json.Marshal(m.Data)
		if err != nil {
			return nil, fmt.Errorf("marshal data: %w", err)
		}
	} else if len(m.Payload) > 0 {
		payload = m.Payload
	}

	totalLen := HeaderSize + len(m.ClientID) + len(payload)
	buf := make([]byte, totalLen)

	buf[0] = m.Type
	buf[1] = 0x00
	binary.BigEndian.PutUint16(buf[2:4], uint16(len(m.ClientID)))
	binary.BigEndian.PutUint32(buf[4:8], uint32(len(payload)))

	clientIDLen := len(m.ClientID)
	if clientIDLen > 0 {
		copy(buf[HeaderSize:HeaderSize+clientIDLen], []byte(m.ClientID))
	}
	if len(payload) > 0 {
		copy(buf[HeaderSize+clientIDLen:], payload)
	}

	return buf, nil
}

// Decode deserializes bytes into a Message from an io.Reader.
func Decode(r io.Reader) (*Message, error) {
	header := make([]byte, HeaderSize)
	if _, err := io.ReadFull(r, header); err != nil {
		return nil, fmt.Errorf("read header: %w", err)
	}

	msgType := header[0]
	clientIDLen := int(binary.BigEndian.Uint16(header[2:4]))
	payloadLen := binary.BigEndian.Uint32(header[4:8])

	if clientIDLen > 10*1024*1024 {
		return nil, errors.New("client id too large")
	}
	if payloadLen > 10*1024*1024 {
		return nil, errors.New("payload too large")
	}

	clientID := make([]byte, clientIDLen)
	if clientIDLen > 0 {
		if _, err := io.ReadFull(r, clientID); err != nil {
			return nil, fmt.Errorf("read client id: %w", err)
		}
	}

	payload := make([]byte, payloadLen)
	if payloadLen > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, fmt.Errorf("read payload: %w", err)
		}
	}

	msg := &Message{
		Type:     msgType,
		ClientID: string(clientID),
		Payload:  payload,
	}

	switch msgType {
	case MsgTypeRegister:
		var reg RegisterPayload
		if err := json.Unmarshal(payload, &reg); err != nil {
			return nil, fmt.Errorf("unmarshal register: %w", err)
		}
		msg.Data = reg
	case MsgTypeRegisterAck:
		var ack RegisterAckPayload
		if err := json.Unmarshal(payload, &ack); err != nil {
			return nil, fmt.Errorf("unmarshal register ack: %w", err)
		}
		msg.Data = ack
	case MsgTypeData:
		var data DataPayload
		if err := json.Unmarshal(payload, &data); err != nil {
			return nil, fmt.Errorf("unmarshal data: %w", err)
		}
		msg.Data = data
	case MsgTypeClientList:
		var list []ClientInfo
		if err := json.Unmarshal(payload, &list); err != nil {
			return nil, fmt.Errorf("unmarshal client list: %w", err)
		}
		msg.Data = list
	case MsgTypeError:
		var errP ErrorPayload
		if err := json.Unmarshal(payload, &errP); err != nil {
			return nil, fmt.Errorf("unmarshal error: %w", err)
		}
		msg.Data = errP
	case MsgTypeP2PRequest:
		var p2pReq P2PRequestPayload
		if err := json.Unmarshal(payload, &p2pReq); err != nil {
			return nil, fmt.Errorf("unmarshal p2p request: %w", err)
		}
		msg.Data = p2pReq
	case MsgTypeP2PInfo:
		var p2pInfo P2PInfoPayload
		if err := json.Unmarshal(payload, &p2pInfo); err != nil {
			return nil, fmt.Errorf("unmarshal p2p info: %w", err)
		}
		msg.Data = p2pInfo
	case MsgTypeP2PConnect:
		var p2pConn P2PConnectPayload
		if err := json.Unmarshal(payload, &p2pConn); err != nil {
			return nil, fmt.Errorf("unmarshal p2p connect: %w", err)
		}
		msg.Data = p2pConn
	case MsgTypeP2PConnectAck:
		var p2pAck P2PConnectAckPayload
		if err := json.Unmarshal(payload, &p2pAck); err != nil {
			return nil, fmt.Errorf("unmarshal p2p connect ack: %w", err)
		}
		msg.Data = p2pAck
	case MsgTypeP2PHeartbeat:
		var p2pHB P2PHeartbeatPayload
		if err := json.Unmarshal(payload, &p2pHB); err != nil {
			return nil, fmt.Errorf("unmarshal p2p heartbeat: %w", err)
		}
		msg.Data = p2pHB
	case MsgTypeP2PModeSwitch:
		var p2pSwitch P2PModeSwitchPayload
		if err := json.Unmarshal(payload, &p2pSwitch); err != nil {
			return nil, fmt.Errorf("unmarshal p2p mode switch: %w", err)
		}
		msg.Data = p2pSwitch
	case MsgTypeP2PPunchReg:
		var punchReg P2PPunchRegPayload
		if err := json.Unmarshal(payload, &punchReg); err != nil {
			return nil, fmt.Errorf("unmarshal p2p punch reg: %w", err)
		}
		msg.Data = punchReg
	case MsgTypeP2PPunch:
		var punch P2PPunchPayload
		if err := json.Unmarshal(payload, &punch); err != nil {
			return nil, fmt.Errorf("unmarshal p2p punch: %w", err)
		}
		msg.Data = punch
	}

	return msg, nil
}

// DecodeBytes deserializes bytes into a Message from a byte slice.
func DecodeBytes(data []byte) (*Message, error) {
	return Decode(newBytesReader(data))
}

// NewRegisterMessage creates a registration message.
func NewRegisterMessage(clientName, verifyCode string) Message {
	reg := RegisterPayload{
		ClientName: clientName,
		VerifyCode: verifyCode,
	}
	payload, _ := json.Marshal(reg)
	return Message{
		Type:    MsgTypeRegister,
		Payload: payload,
		Data:    reg,
	}
}

// NewRegisterAckMessage creates a registration acknowledgement message.
func NewRegisterAckMessage(clientID, virtualIP string, clientList []ClientInfo) Message {
	ack := RegisterAckPayload{
		ClientID:   clientID,
		VirtualIP:  virtualIP,
		ClientList: clientList,
	}
	payload, _ := json.Marshal(ack)
	return Message{
		Type:     MsgTypeRegisterAck,
		ClientID: clientID,
		Payload:  payload,
		Data:     ack,
	}
}

// NewHeartbeatMessage creates a heartbeat message.
func NewHeartbeatMessage(clientID string) Message {
	return Message{
		Type:     MsgTypeHeartbeat,
		ClientID: clientID,
	}
}

// NewHeartbeatAckMessage creates a heartbeat acknowledgement.
func NewHeartbeatAckMessage() Message {
	return Message{
		Type: MsgTypeHeartbeatAck,
	}
}

// NewDataMessage creates a data message for tunneling.
func NewDataMessage(srcIP, dstIP string, data []byte, protocol string, srcPort, dstPort int) Message {
	dp := DataPayload{
		SrcIP:    srcIP,
		DstIP:    dstIP,
		Data:     data,
		Protocol: protocol,
		SrcPort:  srcPort,
		DstPort:  dstPort,
	}
	payload, _ := json.Marshal(dp)
	return Message{
		Type:    MsgTypeData,
		Payload: payload,
		Data:    dp,
	}
}

// NewClientListMessage creates a client list update message.
func NewClientListMessage(clientList []ClientInfo) Message {
	payload, _ := json.Marshal(clientList)
	return Message{
		Type:    MsgTypeClientList,
		Payload: payload,
		Data:    clientList,
	}
}

// NewErrorMessage creates an error message.
func NewErrorMessage(code int, message string) Message {
	errP := ErrorPayload{
		Code:    code,
		Message: message,
	}
	payload, _ := json.Marshal(errP)
	return Message{
		Type:    MsgTypeError,
		Payload: payload,
		Data:    errP,
	}
}

// NewDisconnectMessage creates a disconnect message.
func NewDisconnectMessage(clientID string) Message {
	return Message{
		Type:     MsgTypeDisconnect,
		ClientID: clientID,
	}
}

// NewP2PRequestMessage creates a P2P hole punching request message.
func NewP2PRequestMessage(targetClientID, targetVirtualIP string) Message {
	req := P2PRequestPayload{
		TargetClientID:  targetClientID,
		TargetVirtualIP: targetVirtualIP,
	}
	payload, _ := json.Marshal(req)
	return Message{
		Type:    MsgTypeP2PRequest,
		Payload: payload,
		Data:    req,
	}
}

// NewP2PInfoMessage creates a P2P info message with hole punching information.
func NewP2PInfoMessage(targetClientID, targetVirtualIP, publicAddr string, localAddrs []string, token, peerUDPPublicAddr string, peerUDPPort int) Message {
	info := P2PInfoPayload{
		TargetClientID:    targetClientID,
		TargetVirtualIP:   targetVirtualIP,
		PublicAddr:        publicAddr,
		LocalAddrs:        localAddrs,
		Token:             token,
		PeerUDPPublicAddr: peerUDPPublicAddr,
		PeerUDPPort:       peerUDPPort,
	}
	payload, _ := json.Marshal(info)
	return Message{
		Type:    MsgTypeP2PInfo,
		Payload: payload,
		Data:    info,
	}
}

// NewP2PConnectMessage creates a P2P connection request message.
func NewP2PConnectMessage(sourceClientID, sourceVirtualIP, token string, isDirect bool) Message {
	conn := P2PConnectPayload{
		SourceClientID:  sourceClientID,
		SourceVirtualIP: sourceVirtualIP,
		Token:           token,
		IsDirect:        isDirect,
	}
	payload, _ := json.Marshal(conn)
	return Message{
		Type:    MsgTypeP2PConnect,
		Payload: payload,
		Data:    conn,
	}
}

// NewP2PConnectAckMessage creates a P2P connection acknowledgement message.
func NewP2PConnectAckMessage(accepted bool, targetClientID, targetVirtualIP, message string) Message {
	ack := P2PConnectAckPayload{
		Accepted:        accepted,
		TargetClientID:  targetClientID,
		TargetVirtualIP: targetVirtualIP,
		Message:         message,
	}
	payload, _ := json.Marshal(ack)
	return Message{
		Type:    MsgTypeP2PConnectAck,
		Payload: payload,
		Data:    ack,
	}
}

// NewP2PHeartbeatMessage creates a P2P heartbeat message.
func NewP2PHeartbeatMessage(clientID string, timestamp int64) Message {
	hb := P2PHeartbeatPayload{
		ClientID:  clientID,
		Timestamp: timestamp,
	}
	payload, _ := json.Marshal(hb)
	return Message{
		Type:    MsgTypeP2PHeartbeat,
		Payload: payload,
		Data:    hb,
	}
}

// NewP2PDataMessage creates a P2P data message.
func NewP2PDataMessage(srcIP, dstIP string, data []byte) Message {
	dp := DataPayload{
		SrcIP: srcIP,
		DstIP: dstIP,
		Data:  data,
	}
	payload, _ := json.Marshal(dp)
	return Message{
		Type:    MsgTypeP2PData,
		Payload: payload,
		Data:    dp,
	}
}

// NewP2PModeSwitchMessage creates a mode switch notification message.
func NewP2PModeSwitchMessage(targetClientID, targetVirtualIP, mode, reason string) Message {
	switchMsg := P2PModeSwitchPayload{
		TargetClientID:  targetClientID,
		TargetVirtualIP: targetVirtualIP,
		Mode:            mode,
		Reason:          reason,
	}
	payload, _ := json.Marshal(switchMsg)
	return Message{
		Type:    MsgTypeP2PModeSwitch,
		Payload: payload,
		Data:    switchMsg,
	}
}

// NewP2PPunchRegMessage creates a punch-endpoint registration message (UDP).
func NewP2PPunchRegMessage(clientID string, localPort int) Message {
	reg := P2PPunchRegPayload{
		ClientID:  clientID,
		LocalPort: localPort,
	}
	payload, _ := json.Marshal(reg)
	return Message{
		Type:    MsgTypeP2PPunchReg,
		Payload: payload,
		Data:    reg,
	}
}

// NewP2PPunchMessage creates a P2P punch/keepalive datagram.
func NewP2PPunchMessage(sourceClientID, sourceVirtualIP, token string, confirm bool) Message {
	punch := P2PPunchPayload{
		SourceClientID:  sourceClientID,
		SourceVirtualIP: sourceVirtualIP,
		Token:           token,
		Confirm:         confirm,
	}
	payload, _ := json.Marshal(punch)
	return Message{
		Type:    MsgTypeP2PPunch,
		Payload: payload,
		Data:    punch,
	}
}

// UDPMessage represents a UDP protocol message with source address.
type UDPMessage struct {
	Msg     *Message
	SrcAddr *net.UDPAddr
}

// bytesReader wraps []byte to implement io.Reader.
type bytesReader struct {
	data []byte
	pos  int
}

func newBytesReader(data []byte) *bytesReader {
	return &bytesReader{data: data}
}

func (r *bytesReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}
