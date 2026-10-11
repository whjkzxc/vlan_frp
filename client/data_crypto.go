package client

import (
	"sync"

	vcrypt "github.com/vlan-frp/pkg/crypto"
)

// DataCrypto 数据面加密器：对经服务端中继或 P2P 直连传输的 IP 包
// 做 AES-256-GCM 端到端加解密。密钥由 verify_code 派生（SHA-256），
// 各客户端使用相同验证码即可互通；服务端仅按 DstIP 路由，不解密数据。
type DataCrypto struct {
	enc     *vcrypt.Encryptor
	enabled bool

	// 解密失败的日志限流
	mu       sync.Mutex
	failLast int64
	failCnt  int
}

// NewDataCrypto 创建数据面加密器。key 为空或 enabled=false 时为透传模式。
func NewDataCrypto(key string, enabled bool) *DataCrypto {
	dc := &DataCrypto{enabled: enabled && key != ""}
	if dc.enabled {
		dc.enc = vcrypt.NewEncryptor(key)
	}
	return dc
}

// Enabled 返回加密是否启用
func (d *DataCrypto) Enabled() bool { return d != nil && d.enabled }

// Encrypt 加密数据包。未启用或加密失败时返回原文（发送侧保持可用性优先）。
func (d *DataCrypto) Encrypt(packet []byte) []byte {
	if !d.Enabled() {
		return packet
	}
	out, err := d.enc.Encrypt(packet)
	if err != nil {
		// 加密失败时透传明文会造成意外的明文泄露，这里直接返回空让调用方丢弃
		return nil
	}
	return out
}

// Decrypt 解密数据包。未启用时原样返回；解密失败（密钥不一致或数据损坏）
// 返回 nil，调用方应丢弃该包。
func (d *DataCrypto) Decrypt(data []byte) []byte {
	if !d.Enabled() {
		return data
	}
	out, err := d.enc.Decrypt(data)
	if err != nil {
		return nil
	}
	return out
}
