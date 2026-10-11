//go:build linux

package client

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

const (
	tunDevicePath = "/dev/net/tun"
	tunIFFNoPI    = 0x1000 // 不包含包信息
	tunIFFTUN     = 0x0001 // TUN设备（非TAP）
	tunIFFPersist = 0x0400 // 持久化设备
)

// TUNDevice TUN虚拟网卡设备
type TUNDevice struct {
	name           string // 设备名，如 "vlan0"
	fd             int    // 文件描述符
	virtualIP      string // 虚拟IP地址
	virtualNetmask string // 虚拟子网掩码
	mtu            int    // 最大传输单元
	readChan       chan []byte
	writeChan      chan []byte
	running        int32 // atomic, 1=运行中
	logger         *log.Logger
	mu             sync.Mutex
}

// ifreq 结构体用于 ioctl 调用
type ifreq struct {
	name  [16]byte
	flags uint16
	_     [22]byte
}

// NewTUNDevice 创建TUN设备（不立即打开）
func NewTUNDevice(name, virtualIP, netmask string) (*TUNDevice, error) {
	return &TUNDevice{
		name:           name,
		virtualIP:      virtualIP,
		virtualNetmask: netmask,
		mtu:            1400,
		readChan:       make(chan []byte, 256),
		writeChan:      make(chan []byte, 256),
		logger:         log.New(log.Writer(), "[tun] ", log.LstdFlags|log.Lshortfile),
	}, nil
}

// IsTUNAvailable 检测TUN设备是否可用
func IsTUNAvailable() (bool, error) {
	// 检查 /dev/net/tun 是否存在
	if _, err := os.Stat(tunDevicePath); os.IsNotExist(err) {
		return false, fmt.Errorf("%s does not exist", tunDevicePath)
	}

	// 尝试打开设备
	fd, err := syscall.Open(tunDevicePath, syscall.O_RDWR, 0)
	if err != nil {
		return false, fmt.Errorf("open %s (需 root 权限): %w", tunDevicePath, err)
	}
	syscall.Close(fd)

	return true, nil
}

// Open 打开TUN设备
func (t *TUNDevice) Open() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if available, err := IsTUNAvailable(); !available {
		return fmt.Errorf("TUN device not available: %v", err)
	}

	// 打开 /dev/net/tun
	fd, err := syscall.Open(tunDevicePath, syscall.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open tun device: %w", err)
	}

	// 设置 TUN 接口
	var ifr ifreq
	copy(ifr.name[:], t.name)
	ifr.flags = tunIFFTUN | tunIFFNoPI | tunIFFPersist

	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		uintptr(fd),
		uintptr(syscall.TUNSETIFF),
		uintptr(unsafe.Pointer(&ifr)),
	)
	if errno != 0 {
		syscall.Close(fd)
		return fmt.Errorf("ioctl TUNSETIFF: %v", errno)
	}

	t.fd = fd
	atomic.StoreInt32(&t.running, 1)

	t.logger.Printf("TUN device %s opened (fd=%d)", t.name, t.fd)
	return nil
}

// Close 关闭TUN设备
func (t *TUNDevice) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	atomic.StoreInt32(&t.running, 0)

	select {
	case <-t.readChan:
	default:
		close(t.readChan)
	}
	select {
	case <-t.writeChan:
	default:
		close(t.writeChan)
	}

	if t.fd > 0 {
		// 先禁用接口
		_ = exec.Command("ip", "link", "set", t.name, "down").Run()
		// 删除IP地址
		_ = exec.Command("ip", "addr", "flush", "dev", t.name).Run()
		// 关闭文件描述符
		err := syscall.Close(t.fd)
		t.fd = 0
		return err
	}

	return nil
}

// Read 从TUN设备读取数据
func (t *TUNDevice) Read(buf []byte) (int, error) {
	if t.fd <= 0 {
		return 0, fmt.Errorf("TUN device not opened")
	}

	n, err := syscall.Read(t.fd, buf)
	if err != nil {
		return 0, fmt.Errorf("read from tun: %w", err)
	}

	return n, nil
}

// Write 写入数据到TUN设备
func (t *TUNDevice) Write(buf []byte) (int, error) {
	if t.fd <= 0 {
		return 0, fmt.Errorf("TUN device not opened")
	}

	n, err := syscall.Write(t.fd, buf)
	if err != nil {
		return 0, fmt.Errorf("write to tun: %w", err)
	}

	return n, nil
}

// SetMTU 设置MTU
func (t *TUNDevice) SetMTU(mtu int) error {
	t.mtu = mtu

	if t.fd <= 0 {
		return nil // 设备未打开，仅保存设置
	}

	cmd := exec.Command("ip", "link", "set", t.name, "mtu", fmt.Sprintf("%d", mtu))
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("set mtu: %w, output: %s", err, string(output))
	}

	t.logger.Printf("TUN device %s MTU set to %d", t.name, mtu)
	return nil
}

// SetUp 启用接口
func (t *TUNDevice) SetUp() error {
	cmd := exec.Command("ip", "link", "set", t.name, "up")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("set interface up: %w, output: %s", err, string(output))
	}

	t.logger.Printf("TUN device %s is up", t.name)
	return nil
}

// SetDown 禁用接口
func (t *TUNDevice) SetDown() error {
	cmd := exec.Command("ip", "link", "set", t.name, "down")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("set interface down: %w, output: %s", err, string(output))
	}

	t.logger.Printf("TUN device %s is down", t.name)
	return nil
}

// Configure 配置TUN设备的IP地址
func (t *TUNDevice) Configure() error {
	if t.virtualIP == "" {
		return fmt.Errorf("virtual IP not set")
	}

	netmask := t.virtualNetmask
	if netmask == "" {
		netmask = "255.255.255.0"
	}

	// 设置 IP 地址
	cmd := exec.Command("ip", "addr", "add", t.virtualIP+"/"+netmaskToCIDR(netmask), "dev", t.name)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("add ip address: %w, output: %s", err, string(output))
	}

	// 设置 MTU
	if err := t.SetMTU(t.mtu); err != nil {
		t.logger.Printf("warning: failed to set MTU: %v", err)
	}

	// 启用接口
	if err := t.SetUp(); err != nil {
		return fmt.Errorf("set interface up: %w", err)
	}

	t.logger.Printf("TUN device %s configured: IP=%s/%s, MTU=%d",
		t.name, t.virtualIP, netmask, t.mtu)
	return nil
}

// ReadLoop 持续读取数据包
func (t *TUNDevice) ReadLoop(onPacket func([]byte)) {
	go func() {
		buf := make([]byte, 65535) // 足够大的缓冲区

		for atomic.LoadInt32(&t.running) == 1 {
			n, err := t.Read(buf)
			if err != nil {
				if atomic.LoadInt32(&t.running) == 0 {
					return
				}
				t.logger.Printf("read error: %v", err)
				continue
			}

			if n > 0 {
				packet := make([]byte, n)
				copy(packet, buf[:n])

				if onPacket != nil {
					onPacket(packet)
				}
			}
		}
	}()
}

// WriteLoop 持续写入数据包
func (t *TUNDevice) WriteLoop() {
	go func() {
		for {
			select {
			case data, ok := <-t.writeChan:
				if !ok {
					return
				}
				if _, err := t.Write(data); err != nil {
					if atomic.LoadInt32(&t.running) == 0 {
						return
					}
					t.logger.Printf("write error: %v", err)
				}
			default:
				if atomic.LoadInt32(&t.running) == 0 {
					return
				}
				// 短暂休眠避免CPU空转
				select {
				case data := <-t.writeChan:
					if _, err := t.Write(data); err != nil {
						if atomic.LoadInt32(&t.running) == 0 {
							return
						}
						t.logger.Printf("write error: %v", err)
					}
				}
			}
		}
	}()
}

// WritePacket 写入数据包（非阻塞）
func (t *TUNDevice) WritePacket(data []byte) bool {
	select {
	case t.writeChan <- data:
		return true
	default:
		t.logger.Println("write channel full, packet dropped")
		return false
	}
}

// ReadPacket 从读取通道获取数据包（非阻塞）
func (t *TUNDevice) ReadPacket() ([]byte, bool) {
	select {
	case data := <-t.readChan:
		return data, true
	default:
		return nil, false
	}
}

// IsRunning 检查设备是否运行中
func (t *TUNDevice) IsRunning() bool {
	return atomic.LoadInt32(&t.running) == 1
}

// GetName 获取设备名称
func (t *TUNDevice) GetName() string {
	return t.name
}

// GetVirtualIP 获取虚拟IP
func (t *TUNDevice) GetVirtualIP() string {
	return t.virtualIP
}

// netmaskToCIDR 将子网掩码转换为CIDR表示
func netmaskToCIDR(mask string) string {
	parsedIP := netParseIPv4(mask)
	if parsedIP == nil {
		return "24" // 默认值
	}

	bits := 0
	for _, b := range parsedIP {
		for b != 0 {
			bits += int(b & 1)
			b >>= 1
		}
	}

	return fmt.Sprintf("%d", bits)
}

// netParseIPv4 简单的IPv4解析
func netParseIPv4(s string) []byte {
	var parts [4]int
	n, _ := fmt.Sscanf(s, "%d.%d.%d.%d", &parts[0], &parts[1], &parts[2], &parts[3])
	if n != 4 {
		return nil
	}

	result := make([]byte, 4)
	for i := 0; i < 4; i++ {
		if parts[i] < 0 || parts[i] > 255 {
			return nil
		}
		result[i] = byte(parts[i])
	}

	return result
}

// SyncPeerRoutes 非 macOS 平台沿用整段子网路由，暂不实现按对端主机路由同步。
func (t *TUNDevice) SyncPeerRoutes(peerIPs []string) {}
