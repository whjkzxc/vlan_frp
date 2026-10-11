//go:build !linux && !darwin && !windows

// 未支持平台（非 Linux/macOS/Windows）的 TUN 占位实现。
// 其他平台上 IsTUNAvailable 返回 false，客户端自动降级为 socket-only 模式。

package client

import (
	"fmt"
	"log"
)

// TUNDevice 非 Linux 平台的 TUN 设备占位
type TUNDevice struct {
	name           string
	virtualIP      string
	virtualNetmask string
	logger         *log.Logger
}

// NewTUNDevice 创建占位 TUN 设备（不分配文件描述符）
func NewTUNDevice(name, virtualIP, netmask string) (*TUNDevice, error) {
	return &TUNDevice{
		name:           name,
		virtualIP:      virtualIP,
		virtualNetmask: netmask,
		logger:         log.New(log.Writer(), "[tun] ", log.LstdFlags|log.Lshortfile),
	}, nil
}

// IsTUNAvailable 当前平台不支持 TUN 设备
func IsTUNAvailable() (bool, error) {
	return false, fmt.Errorf("TUN device not supported on this platform")
}

// Open 非 Linux 平台不支持打开 TUN 设备
func (t *TUNDevice) Open() error {
	return fmt.Errorf("TUN device not supported on this platform")
}

// Configure 非 Linux 平台不支持配置 TUN 设备
func (t *TUNDevice) Configure() error {
	return fmt.Errorf("TUN device not supported on this platform")
}

// Close 关闭占位设备（无资源需要释放）
func (t *TUNDevice) Close() error {
	return nil
}

// IsRunning 占位设备永远不在运行
func (t *TUNDevice) IsRunning() bool {
	return false
}

// GetName 获取设备名称
func (t *TUNDevice) GetName() string {
	return t.name
}

// GetVirtualIP 获取虚拟 IP
func (t *TUNDevice) GetVirtualIP() string {
	return t.virtualIP
}

// WritePacket 占位实现，丢弃数据包
func (t *TUNDevice) WritePacket(data []byte) bool {
	return false
}

// Read 占位实现，返回错误
func (t *TUNDevice) Read(buf []byte) (int, error) {
	return 0, fmt.Errorf("TUN device not supported on this platform")
}

// Write 占位实现，返回错误
func (t *TUNDevice) Write(buf []byte) (int, error) {
	return 0, fmt.Errorf("TUN device not supported on this platform")
}

// ReadLoop 占位实现，不读取任何数据
func (t *TUNDevice) ReadLoop(onPacket func([]byte)) {}

// WriteLoop 占位实现，不写入任何数据
func (t *TUNDevice) WriteLoop() {}

// SyncPeerRoutes 非 macOS 平台沿用整段子网路由，暂不实现按对端主机路由同步。
func (t *TUNDevice) SyncPeerRoutes(peerIPs []string) {}
