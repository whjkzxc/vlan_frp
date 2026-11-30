package webui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/vlan-frp/pkg/config"
)

func newTestServer(t *testing.T, cfgPath string) (*Server, *httptest.Server) {
	t.Helper()
	cfg := config.DefaultClientConfig()
	cfg.ServerAddr = "10.1.2.3:7000"
	cfg.AuthCode = "secret"
	cfg.VerifyCode = "secret"
	cfg.ClientName = "test-client"

	s := New(cfg, cfgPath, "test")
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts
}

func getJSON(t *testing.T, url string) (int, map[string]interface{}) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	var m map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return resp.StatusCode, m
}

func postJSON(t *testing.T, url string, body interface{}) (int, map[string]interface{}) {
	t.Helper()
	var payload []byte
	if body != nil {
		payload, _ = json.Marshal(body)
	}
	resp, err := http.Post(url, "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	var m map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return resp.StatusCode, m
}

func TestStatusDisconnected(t *testing.T) {
	_, ts := newTestServer(t, "")

	code, m := getJSON(t, ts.URL+"/api/status")
	if code != http.StatusOK || m["ok"] != true {
		t.Fatalf("status: code=%d ok=%v", code, m["ok"])
	}
	if m["state"] != StateDisconnected {
		t.Fatalf("state = %v, want %s", m["state"], StateDisconnected)
	}
	if m["server_ip"] != "10.1.2.3" || m["server_port"].(float64) != 7000 {
		t.Fatalf("server addr split: %v:%v", m["server_ip"], m["server_port"])
	}
	if m["verify_code"] != "secret" || m["client_name"] != "test-client" {
		t.Fatalf("config echo: %v / %v", m["verify_code"], m["client_name"])
	}
}

func TestConfigUpdate(t *testing.T) {
	s, ts := newTestServer(t, "")

	req := map[string]interface{}{
		"server_ip":   "192.168.1.100",
		"server_port": 8000,
		"verify_code": "new-code",
		"client_name": "renamed",
		"tun_enabled": true,
	}
	code, m := postJSON(t, ts.URL+"/api/config", req)
	if code != http.StatusOK || m["ok"] != true {
		t.Fatalf("config update: code=%d resp=%v", code, m)
	}
	if m["persisted"] != false {
		t.Fatalf("no cfgPath: persisted should be false, got %v", m["persisted"])
	}

	if s.cfg.ServerAddr != "192.168.1.100:8000" {
		t.Fatalf("ServerAddr = %s", s.cfg.ServerAddr)
	}
	if s.cfg.AuthCode != "new-code" || s.cfg.VerifyCode != "new-code" {
		t.Fatalf("verify code not updated: %s / %s", s.cfg.AuthCode, s.cfg.VerifyCode)
	}
	if !s.cfg.TUNEnabled {
		t.Fatal("tun_enabled not updated")
	}

	// 非法输入被拒绝
	bad := map[string]interface{}{"server_ip": "1.2.3.4", "server_port": 70000, "client_name": "x"}
	if code, _ := postJSON(t, ts.URL+"/api/config", bad); code != http.StatusBadRequest {
		t.Fatalf("invalid port: code=%d, want 400", code)
	}
	bad = map[string]interface{}{"server_ip": "1.2.3.4", "server_port": 7000, "client_name": " "}
	if code, _ := postJSON(t, ts.URL+"/api/config", bad); code != http.StatusBadRequest {
		t.Fatalf("empty name: code=%d, want 400", code)
	}
	bad = map[string]interface{}{"server_ip": "", "server_port": 7000, "client_name": "x"}
	if code, _ := postJSON(t, ts.URL+"/api/config", bad); code != http.StatusBadRequest {
		t.Fatalf("empty ip: code=%d, want 400", code)
	}

	// IP 栏直接粘贴 host:port 也可解析
	paste := map[string]interface{}{"server_ip": "9.9.9.9:6000", "server_port": 0, "client_name": "x"}
	if code, _ := postJSON(t, ts.URL+"/api/config", paste); code != http.StatusOK {
		t.Fatalf("host:port paste: code=%d, want 200", code)
	}
	if s.cfg.ServerAddr != "9.9.9.9:6000" {
		t.Fatalf("host:port paste ServerAddr = %s", s.cfg.ServerAddr)
	}
}

func TestConfigPersist(t *testing.T) {
	path := t.TempDir() + "/client.yaml"
	_, ts := newTestServer(t, path)

	req := map[string]interface{}{
		"server_ip":   "172.16.0.9",
		"server_port": 7100,
		"verify_code": "persist-code",
		"client_name": "saved-client",
		"tun_enabled": false,
	}
	code, m := postJSON(t, ts.URL+"/api/config", req)
	if code != http.StatusOK || m["persisted"] != true {
		t.Fatalf("config persist: code=%d resp=%v", code, m)
	}

	loaded, err := config.LoadClientConfig(path)
	if err != nil {
		t.Fatalf("reload saved config: %v", err)
	}
	if loaded.ServerAddr != "172.16.0.9:7100" {
		t.Fatalf("loaded ServerAddr = %s", loaded.ServerAddr)
	}
	if loaded.VerifyCode != "persist-code" || loaded.ClientName != "saved-client" {
		t.Fatalf("loaded config mismatch: %+v", loaded)
	}
}

func TestConnectFailureLifecycle(t *testing.T) {
	// 指向必然拒绝连接的端口，验证 connect 异步流转到 error 状态
	s, ts := newTestServer(t, "")
	s.cfg.ServerAddr = "127.0.0.1:1"

	if code, m := postJSON(t, ts.URL+"/api/connect", nil); code != http.StatusAccepted || m["ok"] != true {
		t.Fatalf("connect: code=%d resp=%v", code, m)
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		_, m := getJSON(t, ts.URL+"/api/status")
		if m["state"] == StateError {
			if m["last_error"] == "" {
				t.Fatal("state=error but last_error empty")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("connect did not reach error state, got %v", m["state"])
		}
		time.Sleep(100 * time.Millisecond)
	}

	// error 状态下允许再次连接、也允许断开（幂等）
	if code, _ := postJSON(t, ts.URL+"/api/disconnect", nil); code != http.StatusOK {
		t.Fatalf("disconnect: code=%d", code)
	}
	_, m := getJSON(t, ts.URL+"/api/status")
	if m["state"] != StateDisconnected {
		t.Fatalf("after disconnect state = %v", m["state"])
	}
}

func TestLogsIncremental(t *testing.T) {
	s, ts := newTestServer(t, "")

	s.Write([]byte("line-1\nline-2\n"))
	code, m := getJSON(t, ts.URL+"/api/logs")
	if code != http.StatusOK {
		t.Fatalf("logs: code=%d", code)
	}
	if len(m["lines"].([]interface{})) != 2 {
		t.Fatalf("lines = %v", m["lines"])
	}

	next := int(m["next"].(float64))
	s.Write([]byte("line-3\n"))
	_, m = getJSON(t, ts.URL+"/api/logs?after="+itoa(next))
	lines := m["lines"].([]interface{})
	if len(lines) != 1 || lines[0] != "line-3" {
		t.Fatalf("incremental lines = %v", lines)
	}

	// 环形缓冲截断后游标回退，从头返回
	for i := 0; i < logRingMax+10; i++ {
		s.Write([]byte("bulk-" + itoa(i) + "\n"))
	}
	_, m = getJSON(t, ts.URL+"/api/logs?after="+itoa(next))
	if int(m["base"].(float64)) > next {
		// base 前移，返回从 base 开始的全部行
		if len(m["lines"].([]interface{})) != logRingMax {
			t.Fatalf("truncated lines = %d, want %d", len(m["lines"].([]interface{})), logRingMax)
		}
	}
}

func TestIndexPage(t *testing.T) {
	_, ts := newTestServer(t, "")
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("get index: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("index status = %d", resp.StatusCode)
	}
	buf := make([]byte, 512)
	n, _ := resp.Body.Read(buf)
	if n == 0 {
		t.Fatal("index page empty")
	}
}

func itoa(i int) string {
	return strconv.Itoa(i)
}
