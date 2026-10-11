package client

import "net"

// defaultNetmask 返回有效子网掩码，空值时默认 /24。
func defaultNetmask(mask string) string {
	if mask == "" {
		return "255.255.255.0"
	}
	return mask
}

// netmaskToPrefix 将点分十进制掩码转换为前缀长度，非法时返回 24。
func netmaskToPrefix(mask string) int {
	ip := net.ParseIP(mask)
	if ip == nil {
		return 24
	}
	m := net.IPMask(ip.To4())
	if m == nil {
		return 24
	}
	ones, bits := m.Size()
	if bits != 32 || ones == 0 {
		return 24
	}
	return ones
}

// subnetOf 计算 IP 所在子网，返回 CIDR 形式（如 "10.0.0.0/24"）。
func subnetOf(ipStr, maskStr string) string {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return ipStr + "/24"
	}
	maskIP := net.ParseIP(defaultNetmask(maskStr))
	if maskIP == nil {
		return ip.String() + "/24"
	}
	mask := net.IPMask(maskIP.To4())
	if mask == nil {
		mask = net.CIDRMask(24, 32)
	}
	return (&net.IPNet{IP: ip.Mask(mask), Mask: mask}).String()
}
