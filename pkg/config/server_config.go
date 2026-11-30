package config

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// ServerConfig holds the server configuration.
type ServerConfig struct {
	// Listen is the TCP listen address (e.g., ":9000")
	Listen string `yaml:"listen" json:"listen"`
	// UDPListen is the UDP listen address (e.g., ":9001")
	UDPListen string `yaml:"udp_listen" json:"udp_listen"`
	// Subnet is the virtual IP subnet in CIDR notation (e.g., "10.0.0.0/24")
	Subnet string `yaml:"subnet" json:"subnet"`
	// VerifyCode is the authentication code clients must provide
	VerifyCode string `yaml:"verify_code" json:"verify_code"`
	// HeartbeatInterval is the interval between heartbeat checks
	HeartbeatInterval time.Duration `yaml:"heartbeat_interval" json:"heartbeat_interval"`
	// HeartbeatTimeout is the duration after which a client is considered dead
	HeartbeatTimeout time.Duration `yaml:"heartbeat_timeout" json:"heartbeat_timeout"`
	// DashboardAddr is the address for the dashboard HTTP server
	DashboardAddr string `yaml:"dashboard_addr" json:"dashboard_addr"`
	// DashboardUser is the username for dashboard login
	DashboardUser string `yaml:"dashboard_user" json:"dashboard_user"`
	// DashboardPass is the password for dashboard login
	DashboardPass string `yaml:"dashboard_pass" json:"dashboard_pass"`
	// LogFile is the path to the log file (empty means stdout)
	LogFile string `yaml:"log_file" json:"log_file"`
	// LogRotateMB is the size threshold (MB) to rotate the log file (<=0 = default 5)
	LogRotateMB int `yaml:"log_rotate_mb" json:"log_rotate_mb"`
	// LogRotateKeep is how many rotated history files to keep (<=0 = default 3)
	LogRotateKeep int `yaml:"log_rotate_keep" json:"log_rotate_keep"`
	// ReservationsFile is the path to the name→IP reservation store (JSON).
	// Empty disables persistence (reservations are kept in memory only).
	ReservationsFile string `yaml:"reservations_file" json:"reservations_file"`
}

// DefaultServerConfig returns a ServerConfig with sensible defaults.
func DefaultServerConfig() *ServerConfig {
	return &ServerConfig{
		Listen:            ":9000",
		UDPListen:         ":9001",
		Subnet:            "10.0.0.0/24",
		VerifyCode:        "vlan-frp-default",
		HeartbeatInterval: 10 * time.Second,
		HeartbeatTimeout:  30 * time.Second,
		DashboardAddr:     ":8080",
		DashboardUser:     "admin",
		DashboardPass:     "admin",
		LogFile:           "",
	}
}

// LoadServerConfig reads a YAML configuration file and returns a ServerConfig.
func LoadServerConfig(path string) (*ServerConfig, error) {
	cfg := DefaultServerConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file %s: %w", path, err)
	}

	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config file: %w", err)
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}

	return cfg, nil
}

// Validate checks the configuration for errors.
func (c *ServerConfig) Validate() error {
	if c.Listen == "" {
		return fmt.Errorf("listen address is required")
	}
	if c.UDPListen == "" {
		return fmt.Errorf("UDP listen address is required")
	}
	if c.Subnet == "" {
		return fmt.Errorf("subnet is required")
	}
	if c.VerifyCode == "" {
		return fmt.Errorf("verify code is required")
	}
	if c.HeartbeatInterval <= 0 {
		return fmt.Errorf("heartbeat interval must be positive")
	}
	if c.HeartbeatTimeout <= 0 {
		return fmt.Errorf("heartbeat timeout must be positive")
	}
	if c.HeartbeatTimeout <= c.HeartbeatInterval {
		return fmt.Errorf("heartbeat timeout must be greater than heartbeat interval")
	}
	return nil
}
