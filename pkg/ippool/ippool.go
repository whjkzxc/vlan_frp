package ippool

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

var (
	ErrIPPoolExhausted = errors.New("IP pool exhausted")
	ErrIPNotFound      = errors.New("IP not found in pool")
)

// ClientInfo 客户端信息
type ClientInfo struct {
	ClientID      string
	ClientName    string
	VirtualIP     string
	RealAddr      string // 实际地址 ip:port
	ConnectedAt   time.Time
	LastHeartbeat time.Time
}

// IPPool IP地址池管理器
type IPPool struct {
	subnet     string
	startIP    net.IP
	endIP      net.IP
	gatewayIP  net.IP
	allocated  map[string]*ClientInfo // virtualIP -> ClientInfo
	byClientID map[string]string      // clientID -> virtualIP
	mutex      sync.RWMutex
	totalIPs   int
}

// NewIPPool 创建IP地址池（兼容两种调用方式）
func NewIPPool(subnet string, args ...string) (*IPPool, error) {
	_, ipNet, err := net.ParseCIDR(subnet)
	if err != nil {
		return nil, fmt.Errorf("parse CIDR %s: %w", subnet, err)
	}

	// 计算可用IP范围: 子网起始地址+1 到 子网结束地址-1
	startIP := make(net.IP, len(ipNet.IP))
	copy(startIP, ipNet.IP)

	// 将IP转为32位整数以便计算
	networkInt := ipToInt(startIP)
	maskInt := ipToInt(net.IP(ipNet.Mask))
	broadcastInt := networkInt | (^maskInt)

	// 可用范围: network+1 到 broadcast-1
	firstIP := intToIP(networkInt + 1)
	lastIP := intToIP(broadcastInt - 1)

	totalIPs := int(ipToInt(lastIP) - ipToInt(firstIP) + 1)

	pool := &IPPool{
		subnet:     subnet,
		startIP:    firstIP,
		endIP:      lastIP,
		allocated:  make(map[string]*ClientInfo),
		byClientID: make(map[string]string),
		totalIPs:   totalIPs,
	}

	// 如果提供了 gatewayIP 参数
	if len(args) > 0 && args[0] != "" {
		gw := net.ParseIP(args[0])
		if gw == nil {
			return nil, fmt.Errorf("invalid gateway IP: %s", args[0])
		}
		if !ipNet.Contains(gw) {
			return nil, fmt.Errorf("gateway IP %s is not in subnet %s", args[0], subnet)
		}
		pool.gatewayIP = gw
		// 网关IP占用一个可用IP
		pool.totalIPs--
	}

	return pool, nil
}

// Allocate 分配IP地址（通过 clientID）
func (p *IPPool) Allocate(clientID string) (string, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	now := time.Now()

	// 如果该 clientID 已经分配过IP，返回已有的
	if existingIP, ok := p.byClientID[clientID]; ok {
		if info, ok := p.allocated[existingIP]; ok {
			info.LastHeartbeat = now
			return existingIP, nil
		}
	}

	// 自动分配: 从 startIP 开始查找第一个可用IP
	current := ipToInt(p.startIP)
	endVal := ipToInt(p.endIP)

	for current <= endVal {
		ip := intToIP(current)
		ipStr := ip.String()

		// 跳过网关IP
		if p.gatewayIP != nil && ipStr == p.gatewayIP.String() {
			current++
			continue
		}

		if _, ok := p.allocated[ipStr]; !ok {
			p.allocated[ipStr] = &ClientInfo{
				ClientID:      clientID,
				VirtualIP:     ipStr,
				ConnectedAt:   now,
				LastHeartbeat: now,
			}
			p.byClientID[clientID] = ipStr
			return ipStr, nil
		}

		current++
	}

	return "", ErrIPPoolExhausted
}

// AllocateWithRequest 分配IP地址（支持指定请求IP）
func (p *IPPool) AllocateWithRequest(clientID, clientName, realAddr string, requestIP string) (string, error) {
	return p.AllocateExcluding(clientID, clientName, realAddr, requestIP, nil)
}

// AllocateExcluding 分配IP地址；顺序分配时跳过 exclude 中列出的IP
// （用于跳过已保留给其他名称的IP，防止保留IP被抢占）。
// 指定 requestIP（保留IP分配路径）不受 exclude 影响。
func (p *IPPool) AllocateExcluding(clientID, clientName, realAddr string, requestIP string, exclude map[string]bool) (string, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	now := time.Now()

	// 如果该 clientID 已经分配过IP，返回已有的
	if existingIP, ok := p.byClientID[clientID]; ok {
		if info, ok := p.allocated[existingIP]; ok {
			info.LastHeartbeat = now
			info.RealAddr = realAddr
			return existingIP, nil
		}
	}

	// 如果指定了请求IP，尝试分配该IP
	if requestIP != "" {
		ip := net.ParseIP(requestIP)
		if ip == nil {
			return "", fmt.Errorf("invalid requested IP: %s", requestIP)
		}

		ipStr := ip.String()

		// 检查是否是网关IP
		if p.gatewayIP != nil && ipStr == p.gatewayIP.String() {
			return "", fmt.Errorf("requested IP %s is the gateway address", requestIP)
		}

		// 检查是否在范围内
		if !p.isInRange(ip) {
			return "", fmt.Errorf("requested IP %s is not in the subnet range", requestIP)
		}

		// 检查是否已被分配
		if _, ok := p.allocated[ipStr]; ok {
			return "", fmt.Errorf("requested IP %s is already allocated", requestIP)
		}

		p.allocated[ipStr] = &ClientInfo{
			ClientID:      clientID,
			ClientName:    clientName,
			VirtualIP:     ipStr,
			RealAddr:      realAddr,
			ConnectedAt:   now,
			LastHeartbeat: now,
		}
		p.byClientID[clientID] = ipStr
		return ipStr, nil
	}

	// 自动分配: 从 startIP 开始查找第一个可用IP（跳过保留IP）
	current := ipToInt(p.startIP)
	endVal := ipToInt(p.endIP)

	for current <= endVal {
		ip := intToIP(current)
		ipStr := ip.String()

		// 跳过网关IP
		if p.gatewayIP != nil && ipStr == p.gatewayIP.String() {
			current++
			continue
		}

		if exclude[ipStr] {
			current++
			continue
		}

		if _, ok := p.allocated[ipStr]; !ok {
			p.allocated[ipStr] = &ClientInfo{
				ClientID:      clientID,
				ClientName:    clientName,
				VirtualIP:     ipStr,
				RealAddr:      realAddr,
				ConnectedAt:   now,
				LastHeartbeat: now,
			}
			p.byClientID[clientID] = ipStr
			return ipStr, nil
		}

		current++
	}

	return "", ErrIPPoolExhausted
}

// Release 释放IP地址（通过 clientID 或 virtualIP）
func (p *IPPool) Release(id string) error {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	// 先尝试作为 virtualIP 查找
	if info, ok := p.allocated[id]; ok {
		delete(p.byClientID, info.ClientID)
		delete(p.allocated, id)
		return nil
	}

	// 再尝试作为 clientID 查找
	if vip, ok := p.byClientID[id]; ok {
		delete(p.byClientID, id)
		delete(p.allocated, vip)
		return nil
	}

	return ErrIPNotFound
}

// ReleaseIP 释放指定虚拟IP
func (p *IPPool) ReleaseIP(ip string) error {
	return p.Release(ip)
}

// GetClient 查询客户端
func (p *IPPool) GetClient(virtualIP string) (*ClientInfo, bool) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	info, ok := p.allocated[virtualIP]
	if !ok {
		return nil, false
	}
	// 返回副本以避免外部修改
	infoCopy := *info
	return &infoCopy, true
}

// GetIP 获取客户端的虚拟IP
func (p *IPPool) GetIP(clientID string) (string, bool) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	ip, ok := p.byClientID[clientID]
	return ip, ok
}

// GetClientID 获取虚拟IP对应的客户端ID
func (p *IPPool) GetClientID(ip string) (string, bool) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	info, ok := p.allocated[ip]
	if !ok {
		return "", false
	}
	return info.ClientID, true
}

// GetAllClients 获取所有客户端
func (p *IPPool) GetAllClients() []*ClientInfo {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	clients := make([]*ClientInfo, 0, len(p.allocated))
	for _, info := range p.allocated {
		infoCopy := *info
		clients = append(clients, &infoCopy)
	}
	return clients
}

// AllAllocated 返回所有已分配的 IP->clientID 映射
func (p *IPPool) AllAllocated() map[string]string {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	result := make(map[string]string, len(p.allocated))
	for ip, info := range p.allocated {
		result[ip] = info.ClientID
	}
	return result
}

// GetClientByRealAddr 通过实际地址查询客户端
func (p *IPPool) GetClientByRealAddr(addr string) (*ClientInfo, bool) {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	for _, info := range p.allocated {
		if info.RealAddr == addr {
			infoCopy := *info
			return &infoCopy, true
		}
	}
	return nil, false
}

// IsAvailable 检查IP是否可用
func (p *IPPool) IsAvailable(ip string) bool {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}

	ipStr := parsed.String()

	// 网关IP不可用
	if p.gatewayIP != nil && ipStr == p.gatewayIP.String() {
		return false
	}

	// 不在范围内不可用
	if !p.isInRange(parsed) {
		return false
	}

	// 已分配不可用
	if _, ok := p.allocated[ipStr]; ok {
		return false
	}

	return true
}

// GatewayIP 获取网关IP
func (p *IPPool) GatewayIP() string {
	if p.gatewayIP == nil {
		return ""
	}
	return p.gatewayIP.String()
}

// Subnet 获取子网
func (p *IPPool) Subnet() string {
	return p.subnet
}

// AvailableCount 可用IP数量
func (p *IPPool) AvailableCount() int {
	p.mutex.RLock()
	defer p.mutex.RUnlock()

	return p.totalIPs - len(p.allocated)
}

// Available 别名
func (p *IPPool) Available() int {
	return p.AvailableCount()
}

// TotalCount 总IP数量
func (p *IPPool) TotalCount() int {
	return p.totalIPs
}

// Total 别名
func (p *IPPool) Total() int {
	return p.totalIPs
}

// Allocated 已分配数量
func (p *IPPool) Allocated() int {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return len(p.allocated)
}

// isInRange 检查IP是否在范围内（不加锁，内部使用）
func (p *IPPool) isInRange(ip net.IP) bool {
	ipInt := ipToInt(ip)
	return ipInt >= ipToInt(p.startIP) && ipInt <= ipToInt(p.endIP)
}

// ipToInt 将 net.IP 转为 uint32
func ipToInt(ip net.IP) uint32 {
	ip = ip.To4()
	if ip == nil {
		return 0
	}
	return uint32(ip[0])<<24 | uint32(ip[1])<<16 | uint32(ip[2])<<8 | uint32(ip[3])
}

// intToIP 将 uint32 转为 net.IP
func intToIP(n uint32) net.IP {
	return net.IPv4(
		byte(n>>24),
		byte(n>>16),
		byte(n>>8),
		byte(n),
	)
}
