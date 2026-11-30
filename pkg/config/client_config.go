package config

import (
	"fmt"
	"net"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// ClientConfig 客户端配置
type ClientConfig struct {
	ServerAddr        string        `yaml:"server_addr"`
	ServerIP          string        `yaml:"server_ip"`
	AuthCode          string        `yaml:"auth_code"`
	VerifyCode        string        `yaml:"verify_code"`
	ClientName        string        `yaml:"client_name"`
	RequestedIP       string        `yaml:"requested_ip"`
	RequestIP         string        `yaml:"request_ip"`
	TUNName           string        `yaml:"tun_name"`
	TUNEnabled        bool          `yaml:"tun_enabled"`
	Subnet            string        `yaml:"subnet"`
	ReconnectInterval time.Duration `yaml:"reconnect_interval"`
	HeartbeatInterval time.Duration `yaml:"heartbeat_interval"`
	MaxReconnectTimes int           `yaml:"max_reconnect_times"`
	DataEncrypt       bool          `yaml:"data_encrypt"`
	LogFile           string        `yaml:"log_file"`
	LogLevel          string        `yaml:"log_level"`
	LogRotateMB       int           `yaml:"log_rotate_mb"`   // 日志轮转阈值（MB），<=0 使用默认 5
	LogRotateKeep     int           `yaml:"log_rotate_keep"` // 历史日志保留份数，<=0 使用默认 3
	UIAddr            string        `yaml:"ui_addr"`
}

// DefaultClientConfig 返回默认客户端配置
func DefaultClientConfig() *ClientConfig {
	return &ClientConfig{
		ServerAddr:        "127.0.0.1:7000",
		ServerIP:          "",
		AuthCode:          "",
		VerifyCode:        "",
		ClientName:        "client-1",
		RequestedIP:       "",
		RequestIP:         "",
		TUNName:           "vlan0",
		TUNEnabled:        false,
		Subnet:            "255.255.255.0",
		ReconnectInterval: 5 * time.Second,
		HeartbeatInterval: 30 * time.Second,
		MaxReconnectTimes: 0,
		DataEncrypt:       true,
		LogFile:           "",
		LogLevel:          "info",
	}
}

// GetServerAddr 获取服务器地址
func (c *ClientConfig) GetServerAddr() string {
	return c.ServerAddr
}

// Validate 验证配置
func (c *ClientConfig) Validate() error {
	if c.ServerAddr == "" {
		return fmt.Errorf("server_addr is required")
	}

	_, err := net.ResolveTCPAddr("tcp", c.ServerAddr)
	if err != nil {
		return fmt.Errorf("invalid server_addr %s: %w", c.ServerAddr, err)
	}

	if c.ClientName == "" {
		return fmt.Errorf("client_name is required")
	}

	return nil
}

// LoadClientConfig 从 YAML 配置文件加载客户端配置。
// 时间字段使用 duration 字符串 (如 "5s")。
func LoadClientConfig(path string) (*ClientConfig, error) {
	cfg := DefaultClientConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file failed: %w", err)
	}

	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config file failed: %w", err)
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate config file failed: %w", err)
	}

	return cfg, nil
}
