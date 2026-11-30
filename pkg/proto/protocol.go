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
}

// RegisterAckPayload is the payload for registration acknowledgement.
type RegisterAckPayload struct {
	ClientID   string       `json:"client_id"`
	VirtualIP  string       `json:"virtual_ip"`
	ClientList []ClientInfo `json:"client_list"`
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
