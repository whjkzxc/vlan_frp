//go:build windows

package client

import (
	"fmt"
	"log"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// wintun.dll 用户态 API 绑定（https://wintun.net/）。
// wintun.sys 驱动需已安装；vlan-frpc.exe 同目录需放置 wintun.dll（AMD64/X64 版）。
// 创建/删除适配器需要管理员权限。
const (
	wintunDLLName    = "wintun.dll"
	wintunTunnelType = "VLAN-FRP"
	wintunRingSize   = 0x400000 // 4 MiB 环形缓冲
)

var (
	modwintun                = syscall.NewLazyDLL(wintunDLLName)
	procCreateAdapter        = modwintun.NewProc("WintunCreateAdapter")
	procOpenAdapter          = modwintun.NewProc("WintunOpenAdapter")
	procCloseAdapter         = modwintun.NewProc("WintunCloseAdapter")
	procStartSession         = modwintun.NewProc("WintunStartSession")
	procEndSession           = modwintun.NewProc("WintunEndSession")
	procGetReadWait          = modwintun.NewProc("WintunGetReadWaitEvent")
	procReceivePacket        = modwintun.NewProc("WintunReceivePacket")
	procReleaseReceivePacket = modwintun.NewProc("WintunReleaseReceivePacket")
	procAllocateSendPacket   = modwintun.NewProc("WintunAllocateSendPacket")
	procSendPacket           = modwintun.NewProc("WintunSendPacket")

	// kernel32 内存拷贝：指针仅作为 syscall 参数传递（uintptr 方向），
	// 避免 vet 禁止的 uintptr -> unsafe.Pointer 返回值转换
	procRtlMoveMemory = syscall.NewLazyDLL("kernel32.dll").NewProc("RtlMoveMemory")
)

// copyMemory 在两段内存间拷贝 n 字节（任一侧可为裸地址）。
func copyMemory(dst, src uintptr, n int) {
	if n <= 0 || dst == 0 || src == 0 {
		return
	}
	syscall.SyscallN(procRtlMoveMemory.Addr(), dst, src, uintptr(n))
}

// TUNDevice Windows wintun 虚拟网卡设备。
type TUNDevice struct {
	name           string // 适配器名称（如 "vlan0"）
	adapter        uintptr
	session        uintptr
	readEvent      windows.Handle
	virtualIP      string
	virtualNetmask string
	mtu            int
	writeChan      chan []byte
	running        int32 // atomic, 1=运行中
	logger         *log.Logger
	mu             sync.Mutex
}

// NewTUNDevice 创建 TUN 设备对象（不立即打开）。
func NewTUNDevice(name, virtualIP, netmask string) (*TUNDevice, error) {
	if name == "" {
		name = "vlan0"
	}
	return &TUNDevice{
		name:           name,
		virtualIP:      virtualIP,
		virtualNetmask: netmask,
		mtu:            1400,
		writeChan:      make(chan []byte, 256),
		logger:         log.New(log.Writer(), "[tun] ", log.LstdFlags|log.Lshortfile),
	}, nil
}

// IsTUNAvailable 检查 wintun.dll 是否可加载（驱动是否安装），返回失败原因。
func IsTUNAvailable() (bool, error) {
	if err := modwintun.Load(); err != nil {
		return false, fmt.Errorf("load %s (需与 vlan-frpc.exe 同目录): %w", wintunDLLName, err)
	}
	return true, nil
}

// Open 打开（或复用）wintun 适配器并启动会话。
func (t *TUNDevice) Open() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if err := modwintun.Load(); err != nil {
		return fmt.Errorf("load %s (需与 vlan-frpc.exe 同目录，且已安装 wintun 驱动): %w", wintunDLLName, err)
	}

	namePtr, err := syscall.UTF16PtrFromString(t.name)
	if err != nil {
		return fmt.Errorf("adapter name: %w", err)
	}
	typePtr, err := syscall.UTF16PtrFromString(wintunTunnelType)
	if err != nil {
		return fmt.Errorf("tunnel type: %w", err)
	}

	// 优先复用已存在的同名适配器
	adapter, _, _ := syscall.SyscallN(procOpenAdapter.Addr(), uintptr(unsafe.Pointer(namePtr)))
	if adapter == 0 {
		// RequestedGUID 传 NULL，由系统生成
		var e1 syscall.Errno
		adapter, _, e1 = syscall.SyscallN(procCreateAdapter.Addr(),
			uintptr(unsafe.Pointer(namePtr)),
			uintptr(unsafe.Pointer(typePtr)),
			0)
		if adapter == 0 {
			return fmt.Errorf("WintunCreateAdapter (需要管理员权限): %v", e1)
		}
	}

	session, _, e1 := syscall.SyscallN(procStartSession.Addr(), adapter, wintunRingSize)
	if session == 0 {
		syscall.SyscallN(procCloseAdapter.Addr(), adapter)
		return fmt.Errorf("WintunStartSession: %v", e1)
	}

	readEvent, _, _ := syscall.SyscallN(procGetReadWait.Addr(), session)

	t.adapter = adapter
	t.session = session
	t.readEvent = windows.Handle(readEvent)
	atomic.StoreInt32(&t.running, 1)

	t.logger.Printf("TUN adapter %q opened (session=%x)", t.name, session)
	return nil
}

// Configure 通过 netsh 配置 IP 地址（Windows 自动添加 on-link 子网路由）。
func (t *TUNDevice) Configure() error {
	if t.virtualIP == "" {
		return fmt.Errorf("virtual IP not set")
	}
	netmask := defaultNetmask(t.virtualNetmask)

	// 静态 IP（无网关）；已配置时重复执行为覆盖语义
	if out, err := runCmd("netsh", "interface", "ipv4", "set", "address",
		fmt.Sprintf("name=%s", t.name), "source=static",
		fmt.Sprintf("address=%s", t.virtualIP),
		fmt.Sprintf("mask=%s", netmask)); err != nil {
		return fmt.Errorf("netsh set address: %w, output: %s", err, out)
	}

	// MTU
	if out, err := runCmd("netsh", "interface", "ipv4", "set", "subinterface",
		fmt.Sprintf("interface=%s", t.name),
		fmt.Sprintf("mtu=%d", t.mtu), "store=persistent"); err != nil {
		t.logger.Printf("warning: set mtu: %v, output: %s", err, out)
	}

	// 确保接口启用
	_, _ = runCmd("netsh", "interface", "set", "interface", fmt.Sprintf("name=%s", t.name), "admin=enabled")

	subnet := subnetOf(t.virtualIP, netmask)
	t.logger.Printf("TUN adapter %s configured: IP=%s/%s, subnet=%s, MTU=%d",
		t.name, t.virtualIP, netmask, subnet, t.mtu)
	return nil
}

// Read 读取一个数据包（阻塞，借助读等待事件避免忙轮询）。
func (t *TUNDevice) Read(buf []byte) (int, error) {
	if t.session == 0 {
		return 0, fmt.Errorf("TUN device not opened")
	}
	for {
		var size uint32
		packet, _, _ := syscall.SyscallN(procReceivePacket.Addr(),
			t.session, uintptr(unsafe.Pointer(&size)))
		if packet != 0 {
			if int(size) > len(buf) {
				syscall.SyscallN(procReleaseReceivePacket.Addr(), t.session, packet)
				return 0, fmt.Errorf("packet too large: %d > %d", size, len(buf))
			}
			copyMemory(uintptr(unsafe.Pointer(&buf[0])), packet, int(size))
			syscall.SyscallN(procReleaseReceivePacket.Addr(), t.session, packet)
			return int(size), nil
		}
		if atomic.LoadInt32(&t.running) == 0 {
			return 0, fmt.Errorf("tun closed")
		}
		// 无数据：等待读事件（或超时后重查，防 session 结束竞态）
		if _, werr := windows.WaitForSingleObject(t.readEvent, 1000); werr != nil {
			return 0, fmt.Errorf("wait read event: %w", werr)
		}
	}
}

// Write 写入一个数据包。
func (t *TUNDevice) Write(buf []byte) (int, error) {
	if t.session == 0 {
		return 0, fmt.Errorf("TUN device not opened")
	}
	if len(buf) == 0 {
		return 0, nil
	}
	mem, _, _ := syscall.SyscallN(procAllocateSendPacket.Addr(), t.session, uintptr(len(buf)))
	if mem == 0 {
		return 0, fmt.Errorf("allocate send packet failed (ring full)")
	}
	copyMemory(mem, uintptr(unsafe.Pointer(&buf[0])), len(buf))
	syscall.SyscallN(procSendPacket.Addr(), t.session, mem)
	return len(buf), nil
}

// Close 结束会话并移除适配器。
func (t *TUNDevice) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	atomic.StoreInt32(&t.running, 0)

	if t.session != 0 {
		syscall.SyscallN(procEndSession.Addr(), t.session)
		t.session = 0
	}
	if t.adapter != 0 {
		syscall.SyscallN(procCloseAdapter.Addr(), t.adapter)
		t.adapter = 0
		t.logger.Printf("TUN adapter %s closed", t.name)
	}
	return nil
}

// SetMTU 设置 MTU。
func (t *TUNDevice) SetMTU(mtu int) error {
	t.mtu = mtu
	if t.session == 0 {
		return nil
	}
	if out, err := runCmd("netsh", "interface", "ipv4", "set", "subinterface",
		fmt.Sprintf("interface=%s", t.name),
		fmt.Sprintf("mtu=%d", mtu), "store=persistent"); err != nil {
		return fmt.Errorf("set mtu: %w, output: %s", err, out)
	}
	return nil
}

// ReadLoop 持续读取数据包并回调。
func (t *TUNDevice) ReadLoop(onPacket func([]byte)) {
	go func() {
		buf := make([]byte, 65535)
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

// SyncPeerRoutes 非 macOS 平台沿用整段子网路由，暂不实现按对端主机路由同步。
func (t *TUNDevice) SyncPeerRoutes(peerIPs []string) {}
