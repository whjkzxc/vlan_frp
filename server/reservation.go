package server

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Reservation 名称到虚拟 IP 的固定分配记录。
type Reservation struct {
	ClientName string    `json:"client_name"`
	IP         string    `json:"ip"`
	Source     string    `json:"source"` // "manual": Dashboard 手动配置; "auto": 首次分配自动固化
	CreatedAt  time.Time `json:"created_at"`
}

// ReservationManager 管理名称→IP 保留表（JSON 文件持久化）。
// 注册时优先按名称取保留 IP，无保留则顺序分配并自动固化（auto），
// 从而保证各节点重启后虚拟 IP 稳定。
type ReservationManager struct {
	mu     sync.RWMutex
	byName map[string]*Reservation
	byIP   map[string]string // ip -> clientName
	subnet *net.IPNet
	path   string // 空表示不持久化
}

// NewReservationManager 创建保留表管理器并从 path 加载（文件不存在则从空表开始）。
func NewReservationManager(subnet, path string) (*ReservationManager, error) {
	_, ipNet, err := net.ParseCIDR(subnet)
	if err != nil {
		return nil, fmt.Errorf("parse subnet %s: %w", subnet, err)
	}

	m := &ReservationManager{
		byName: make(map[string]*Reservation),
		byIP:   make(map[string]string),
		subnet: ipNet,
		path:   path,
	}
	if path != "" {
		if err := m.load(); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// load 从文件加载保留表（需持有写锁或仅在构造时调用）。
func (m *ReservationManager) load() error {
	data, err := os.ReadFile(m.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read reservations file %s: %w", m.path, err)
	}
	var list []*Reservation
	if err := json.Unmarshal(data, &list); err != nil {
		return fmt.Errorf("parse reservations file %s: %w", m.path, err)
	}
	for _, r := range list {
		m.byName[r.ClientName] = r
		m.byIP[r.IP] = r.ClientName
	}
	return nil
}

// save 持久化到文件（原子写：先写临时文件再改名）。
func (m *ReservationManager) save() error {
	if m.path == "" {
		return nil
	}
	list := make([]*Reservation, 0, len(m.byName))
	for _, r := range m.byName {
		list = append(list, r)
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal reservations: %w", err)
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return fmt.Errorf("write reservations tmp file: %w", err)
	}
	if err := os.Rename(tmp, m.path); err != nil {
		return fmt.Errorf("rename reservations file: %w", err)
	}
	return nil
}

// validateIP 校验 IP 合法且位于虚拟子网内（排除网络/广播地址）。
func (m *ReservationManager) validateIP(ipStr string) error {
	ip := net.ParseIP(ipStr)
	if ip == nil || ip.To4() == nil {
		return fmt.Errorf("invalid IPv4 address: %s", ipStr)
	}
	if !m.subnet.Contains(ip) {
		return fmt.Errorf("IP %s is not in subnet %s", ipStr, m.subnet.String())
	}
	// 排除网络地址与广播地址
	ipInt := uint32(ip.To4()[0])<<24 | uint32(ip.To4()[1])<<16 | uint32(ip.To4()[2])<<8 | uint32(ip.To4()[3])
	mask := m.subnet.Mask
	maskInt := uint32(mask[0])<<24 | uint32(mask[1])<<16 | uint32(mask[2])<<8 | uint32(mask[3])
	netInt := ipInt & maskInt
	broadcastInt := netInt | ^maskInt
	if ipInt == netInt || ipInt == broadcastInt {
		return fmt.Errorf("IP %s is the network or broadcast address", ipStr)
	}
	return nil
}

// GetByName 按名称查询保留记录。
func (m *ReservationManager) GetByName(name string) (Reservation, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if r, ok := m.byName[name]; ok {
		return *r, true
	}
	return Reservation{}, false
}

// Set 设置/更新保留记录（manual 或 auto）。IP 被其他名称保留时返回错误。
func (m *ReservationManager) Set(name, ip, source string) error {
	if name == "" {
		return fmt.Errorf("client name is required")
	}
	if err := m.validateIP(ip); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if holder, ok := m.byIP[ip]; ok && holder != name {
		return fmt.Errorf("IP %s is already reserved for client %q", ip, holder)
	}

	// 更新时清理旧的 IP 反向索引
	if old, ok := m.byName[name]; ok {
		if m.byIP[old.IP] == name {
			delete(m.byIP, old.IP)
		}
	}
	r := &Reservation{ClientName: name, IP: ip, Source: source, CreatedAt: time.Now()}
	m.byName[name] = r
	m.byIP[ip] = name
	return m.save()
}

// SetAuto 按自动策略固化（已存在手动保留时不覆盖）。
func (m *ReservationManager) SetAuto(name, ip string) error {
	m.mu.RLock()
	_, exists := m.byName[name]
	m.mu.RUnlock()
	if exists {
		return nil
	}
	return m.Set(name, ip, "auto")
}

// Delete 删除名称的保留记录。
func (m *ReservationManager) Delete(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	r, ok := m.byName[name]
	if !ok {
		return fmt.Errorf("no reservation for client %q", name)
	}
	delete(m.byName, name)
	if m.byIP[r.IP] == name {
		delete(m.byIP, r.IP)
	}
	return m.save()
}

// List 返回全部保留记录（按名称排序）。
func (m *ReservationManager) List() []Reservation {
	m.mu.RLock()
	defer m.mu.RUnlock()

	list := make([]Reservation, 0, len(m.byName))
	for _, r := range m.byName {
		list = append(list, *r)
	}
	// 简单插入排序，保持输出稳定
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j].ClientName < list[j-1].ClientName; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
	return list
}

// ReservedIPs 返回全部已保留的 IP -> 名称 映射（副本）。
// 顺序分配时应跳过这些 IP，防止其他客户端抢占保留地址。
func (m *ReservationManager) ReservedIPs() map[string]string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make(map[string]string, len(m.byIP))
	for ip, name := range m.byIP {
		out[ip] = name
	}
	return out
}

// Path 返回持久化文件路径。
func (m *ReservationManager) Path() string {
	return m.path
}

// ensureDir 确保持久化文件所在目录存在（部署时目录可能尚未创建）。
func (m *ReservationManager) ensureDir() error {
	if m.path == "" {
		return nil
	}
	return os.MkdirAll(filepath.Dir(m.path), 0755)
}
