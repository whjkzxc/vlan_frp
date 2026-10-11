//go:build darwin

package client

import (
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"
)

// utun 控制通道常量（Kernel Control API）
const (
	utunControlName = "com.apple.net.utun_control"
	// SYSPROTO_CONTROL: x/sys/unix 未导出，取自 Darwin 内核头 (sys/socket.h)
	sysProtoControl = 0x2
	// 扫描起始 unit：内核要求显式指定 unit（不接受 0 自动分配），
	// 从较高编号开始避开系统/其他 VPN 已占用的 utun0~15
	utunUnitStart = 16
)

// utunAFInet / utunAFInet6 utun 读写的 4 字节伪包头（主机字节序的协议族）
const (
	utunAFInet  = 0x00000002 // AF_INET
	utunAFInet6 = 0x0000001E // AF_INET6 (30)
)

// TUNDevice macOS utun 虚拟网卡设备。
// 通过 Kernel Control (PF_SYSTEM/SYSPROTO_CONTROL) 创建，需要 root 权限。
// 注意：utun 为点对点设备，读写均带 4 字节协议族伪包头，本文件负责剥离/附加。
type TUNDevice struct {
	name           string // 创建后的实际设备名，如 "utun8"（由内核分配）
	fd             int
	virtualIP      string
	virtualNetmask string
	mtu            int
	writeChan      chan []byte
	running        int32           // atomic, 1=运行中
	peerRoutes     map[string]bool // 已下发的对端 /32 主机路由
	logger         *log.Logger
	mu             sync.Mutex
}

// NewTUNDevice 创建 TUN 设备对象（不立即打开）。
// name 参数在 macOS 上仅作为期望名称记录，实际设备名由内核分配（utunN）。
func NewTUNDevice(name, virtualIP, netmask string) (*TUNDevice, error) {
	return &TUNDevice{
		name:           name,
		virtualIP:      virtualIP,
		virtualNetmask: netmask,
		mtu:            1400,
		writeChan:      make(chan []byte, 256),
		peerRoutes:     make(map[string]bool),
		logger:         log.New(log.Writer(), "[tun] ", log.LstdFlags|log.Lshortfile),
	}, nil
}

// dialUTun 打开控制 socket 并连接 utun 控制器，返回 fd 与连接的 unit。
// macOS 内核不接受 sc_unit=0（自动分配），需显式指定 unit（与 WireGuard 实现一致）；
// 从 utunUnitStart 起扫描，被占用（EBUSY）则尝试下一个。
func dialUTun() (int, uint32, error) {
	fd, err := unix.Socket(unix.AF_SYSTEM, unix.SOCK_DGRAM, sysProtoControl)
	if err != nil {
		return -1, 0, fmt.Errorf("create control socket: %w", err)
	}

	var info unix.CtlInfo
	copy(info.Name[:], utunControlName)
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.CTLIOCGINFO, uintptr(unsafe.Pointer(&info))); errno != 0 {
		unix.Close(fd)
		return -1, 0, fmt.Errorf("ioctl CTLIOCGINFO: %v", errno)
	}

	var lastErr error
	for unit := uint32(utunUnitStart); unit < 256; unit++ {
		err := unix.Connect(fd, &unix.SockaddrCtl{ID: info.Id, Unit: unit})
		if err == nil {
			return fd, unit, nil
		}
		lastErr = fmt.Errorf("connect utun unit %d (需 root 权限): %w", unit, err)
		// 权限等非占用类错误，换 unit 无意义
		if err != unix.EBUSY {
			break
		}
	}
	unix.Close(fd)
	return -1, 0, lastErr
}

// IsTUNAvailable 探测能否创建 utun 设备（需要 root），返回失败原因便于排查。
func IsTUNAvailable() (bool, error) {
	fd, _, err := dialUTun()
	if err != nil {
		return false, err
	}
	unix.Close(fd)
	return true, nil
}

// Open 打开 utun 设备。
func (t *TUNDevice) Open() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	fd, unit, err := dialUTun()
	if err != nil {
		return err
	}

	// 内核返回的 unit 从 1 开始，对应设备名 utun{unit-1}
	t.name = fmt.Sprintf("utun%d", unit-1)
	t.fd = fd
	atomic.StoreInt32(&t.running, 1)

	t.logger.Printf("TUN device %s opened (fd=%d)", t.name, t.fd)
	return nil
}

// Configure 配置 IP 地址（ifconfig 命令）。
// 点对点接口显式指定 /32 掩码：若不指定，macOS 会按地址类别给 10.x 地址
// 默认配 255.0.0.0（/8）掩码，使本机对外宣称整个 10.0.0.0/8 都挂在
// utun 接口上，与企业 VPN（如 Sangfor aTrust）推送的 10.x 内网路由冲突。
// 虚拟子网不再整段下发 /24 路由（会遮蔽企业网内落在该网段的资源），
// 改为按在线对端逐个添加 /32 主机路由，见 SyncPeerRoutes。
func (t *TUNDevice) Configure() error {
	if t.virtualIP == "" {
		return fmt.Errorf("virtual IP not set")
	}

	// 点对点接口配置（对端地址填本机 IP，掩码显式 /32）
	if out, err := runCmd("ifconfig", t.name, "inet", t.virtualIP, t.virtualIP,
		"netmask", "255.255.255.255",
		"mtu", fmt.Sprintf("%d", t.mtu), "up"); err != nil {
		return fmt.Errorf("ifconfig %s: %w, output: %s", t.name, err, out)
	}

	t.logger.Printf("TUN device %s configured: IP=%s/32, MTU=%d (peer routes managed per-host)",
		t.name, t.virtualIP, t.mtu)
	return nil
}

// SyncPeerRoutes 按在线对端虚拟 IP 增删 /32 主机路由。
// 只路由实际存在的对端地址，虚拟子网内其余地址不受影响，
// 避免遮蔽企业 VPN（aTrust 等）在企业内网推送的同网段路由。
func (t *TUNDevice) SyncPeerRoutes(peerIPs []string) {
	if t.fd <= 0 {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	desired := make(map[string]bool, len(peerIPs))
	for _, ip := range peerIPs {
		if ip == "" || ip == t.virtualIP || net.ParseIP(ip) == nil {
			continue
		}
		desired[ip] = true
	}

	for ip := range desired {
		if t.peerRoutes[ip] {
			continue
		}
		// 重复添加时忽略 File exists 错误
		if out, err := runCmd("route", "-n", "add", "-host", ip, "-interface", t.name); err != nil &&
			!containsStr(out, "File exists") {
			t.logger.Printf("route add -host %s: %v, output: %s", ip, err, out)
			continue
		}
		t.peerRoutes[ip] = true
	}
	for ip := range t.peerRoutes {
		if desired[ip] {
			continue
		}
		_, _ = runCmd("route", "-n", "delete", "-host", ip, "-interface", t.name)
		delete(t.peerRoutes, ip)
	}
}

// Read 从 utun 读取一个 IP 包（剥离并校验 4 字节伪包头）。
func (t *TUNDevice) Read(buf []byte) (int, error) {
	if t.fd <= 0 {
		return 0, fmt.Errorf("TUN device not opened")
	}

	if len(buf) < 4 {
		return 0, fmt.Errorf("buffer too small")
	}
	n, err := unix.Read(t.fd, buf[:len(buf)])
	if err != nil {
		return 0, fmt.Errorf("read from utun: %w", err)
	}
	if n < 4 {
		return 0, fmt.Errorf("short read from utun: %d bytes", n)
	}
	// 校验伪包头协议族（大端 IPv4=2/IPv6=30；兼容接受小端形式）
	switch proto := binary.BigEndian.Uint32(buf[:4]); proto {
	case utunAFInet, utunAFInet6, 0x02000000, 0x1E000000:
	default:
		return 0, fmt.Errorf("unexpected utun protocol header: 0x%08x", proto)
	}
	copy(buf, buf[4:n])
	return n - 4, nil
}

// Write 向 utun 写入一个 IP 包（附加 4 字节伪包头，网络字节序/大端）。
// 注意：伪包头协议族必须是大端（与 sing-tun/WireGuard 实现一致），
// 小端写法会被内核静默丢弃。
func (t *TUNDevice) Write(buf []byte) (int, error) {
	if t.fd <= 0 {
		return 0, fmt.Errorf("TUN device not opened")
	}
	if len(buf) == 0 {
		return 0, nil
	}

	var hdr [4]byte
	switch buf[0] >> 4 {
	case 4:
		binary.BigEndian.PutUint32(hdr[:], utunAFInet)
	case 6:
		binary.BigEndian.PutUint32(hdr[:], utunAFInet6)
	default:
		return 0, fmt.Errorf("unsupported packet version: %d", buf[0]>>4)
	}

	packet := make([]byte, 4+len(buf))
	copy(packet, hdr[:])
	copy(packet[4:], buf)

	if _, err := unix.Write(t.fd, packet); err != nil {
		return 0, fmt.Errorf("write to utun: %w", err)
	}
	return len(buf), nil
}

// Close 关闭设备并清理对端主机路由（接口随 fd 关闭自动移除）。
func (t *TUNDevice) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	atomic.StoreInt32(&t.running, 0)

	if t.fd > 0 {
		for ip := range t.peerRoutes {
			_ = exec.Command("route", "-n", "delete", "-host", ip, "-interface", t.name).Run()
		}
		t.peerRoutes = make(map[string]bool)
		err := unix.Close(t.fd)
		t.fd = 0
		t.logger.Printf("TUN device %s closed", t.name)
		return err
	}
	return nil
}

// SetMTU 设置 MTU（需在 Open/Configure 之后调用）。
func (t *TUNDevice) SetMTU(mtu int) error {
	t.mtu = mtu
	if t.fd <= 0 {
		return nil
	}
	if out, err := runCmd("ifconfig", t.name, "mtu", fmt.Sprintf("%d", mtu)); err != nil {
		return fmt.Errorf("set mtu: %w, output: %s", err, out)
	}
	return nil
}

// ReadLoop 持续读取数据包并回调。
func (t *TUNDevice) ReadLoop(onPacket func([]byte)) {
	go func() {
		buf := make([]byte, 65535+4)
		for atomic.LoadInt32(&t.running) == 1 {
			n, err := t.Read(buf)
			if err != nil {
				if atomic.LoadInt32(&t.running) == 0 {
					return
				}
				t.logger.Printf("read error: %v", err)
				continue
			}
			if n > 0 && onPacket != nil {
				packet := make([]byte, n)
				copy(packet, buf[:n])
				onPacket(packet)
			}
		}
	}()
}

// WriteLoop 持续将 writeChan 中的数据包写入设备。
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
			}
		}
	}()
}

// WritePacket 写入数据包（非阻塞，缓冲满时丢弃）。
func (t *TUNDevice) WritePacket(data []byte) bool {
	select {
	case t.writeChan <- data:
		return true
	default:
		t.logger.Println("write channel full, packet dropped")
		return false
	}
}

// IsRunning 检查设备是否运行中。
func (t *TUNDevice) IsRunning() bool {
	return atomic.LoadInt32(&t.running) == 1
}

// GetName 获取设备名称。
func (t *TUNDevice) GetName() string {
	return t.name
}

// GetVirtualIP 获取虚拟 IP。
func (t *TUNDevice) GetVirtualIP() string {
	return t.virtualIP
}

// runCmd 执行命令并返回合并输出。
func runCmd(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return string(out), err
}

func containsStr(s, sub string) bool {
	return strings.Contains(s, sub)
}
