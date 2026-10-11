package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTemp(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	return path
}

func TestLoadServerConfig(t *testing.T) {
	path := writeTemp(t, "server.yaml", `
listen: ":7000"
udp_listen: ":7001"
subnet: "10.0.0.0/24"
verify_code: "vlan-frp-2024"
heartbeat_interval: 10s
heartbeat_timeout: 30s
dashboard_addr: ":7500"
dashboard_user: "admin"
dashboard_pass: "admin"
`)
	cfg, err := LoadServerConfig(path)
	if err != nil {
		t.Fatalf("LoadServerConfig: %v", err)
	}

	if cfg.Listen != ":7000" {
		t.Errorf("Listen = %q, want :7000", cfg.Listen)
	}
	if cfg.UDPListen != ":7001" {
		t.Errorf("UDPListen = %q, want :7001", cfg.UDPListen)
	}
	if cfg.VerifyCode != "vlan-frp-2024" {
		t.Errorf("VerifyCode = %q, want vlan-frp-2024", cfg.VerifyCode)
	}
	if cfg.HeartbeatInterval != 10*time.Second {
		t.Errorf("HeartbeatInterval = %v, want 10s", cfg.HeartbeatInterval)
	}
	if cfg.HeartbeatTimeout != 30*time.Second {
		t.Errorf("HeartbeatTimeout = %v, want 30s", cfg.HeartbeatTimeout)
	}
}

func TestLoadServerConfigRepoExample(t *testing.T) {
	cfg, err := LoadServerConfig("../../configs/server.yaml")
	if err != nil {
		t.Fatalf("LoadServerConfig(repo configs/server.yaml): %v", err)
	}
	if cfg.Listen != ":7000" || cfg.UDPListen != ":7001" {
		t.Errorf("unexpected listen addrs: %s / %s", cfg.Listen, cfg.UDPListen)
	}
	if cfg.HeartbeatTimeout <= cfg.HeartbeatInterval {
		t.Errorf("heartbeat_timeout %v must be greater than heartbeat_interval %v",
			cfg.HeartbeatTimeout, cfg.HeartbeatInterval)
	}
}

func TestLoadServerConfigInvalidDuration(t *testing.T) {
	// heartbeat_timeout 缺失时回落默认 30s，但显式写 5s 小于 interval 应校验失败
	path := writeTemp(t, "server.yaml", `
listen: ":7000"
udp_listen: ":7001"
subnet: "10.0.0.0/24"
verify_code: "x"
heartbeat_interval: 10s
heartbeat_timeout: 5s
`)
	if _, err := LoadServerConfig(path); err == nil {
		t.Fatal("expected validation error for heartbeat_timeout <= heartbeat_interval")
	}
}

func TestLoadClientConfigYAML(t *testing.T) {
	path := writeTemp(t, "client.yaml", `
server_addr: "10.1.2.3:7000"
verify_code: "vlan-frp-2024"
client_name: "office-pc"
tun_enabled: false
reconnect_interval: 5s
heartbeat_interval: 30s
`)
	cfg, err := LoadClientConfig(path)
	if err != nil {
		t.Fatalf("LoadClientConfig(yaml): %v", err)
	}

	if cfg.ServerAddr != "10.1.2.3:7000" {
		t.Errorf("ServerAddr = %q, want 10.1.2.3:7000", cfg.ServerAddr)
	}
	if cfg.ClientName != "office-pc" {
		t.Errorf("ClientName = %q, want office-pc", cfg.ClientName)
	}
	if cfg.ReconnectInterval != 5*time.Second {
		t.Errorf("ReconnectInterval = %v, want 5s", cfg.ReconnectInterval)
	}
	if cfg.HeartbeatInterval != 30*time.Second {
		t.Errorf("HeartbeatInterval = %v, want 30s", cfg.HeartbeatInterval)
	}
	if cfg.TUNEnabled {
		t.Error("TUNEnabled = true, want false")
	}
}

func TestLoadClientConfigInvalidAddr(t *testing.T) {
	path := writeTemp(t, "client.yaml", `
server_addr: "not a valid addr"
client_name: "c1"
`)
	if _, err := LoadClientConfig(path); err == nil {
		t.Fatal("expected validation error for invalid server_addr")
	}
}
