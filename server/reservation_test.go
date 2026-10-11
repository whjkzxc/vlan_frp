package server

import (
	"os"
	"path/filepath"
	"testing"
)

func newTestResv(t *testing.T, path string) *ReservationManager {
	t.Helper()
	m, err := NewReservationManager("10.0.0.0/24", path)
	if err != nil {
		t.Fatalf("NewReservationManager: %v", err)
	}
	return m
}

func TestReservationSetGetDelete(t *testing.T) {
	m := newTestResv(t, "")

	if err := m.Set("win-dengb", "10.0.0.4", "manual"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	r, ok := m.GetByName("win-dengb")
	if !ok || r.IP != "10.0.0.4" || r.Source != "manual" {
		t.Fatalf("GetByName = %+v, ok=%v", r, ok)
	}

	// IP 冲突：其他名称占用同 IP 应报错
	if err := m.Set("other", "10.0.0.4", "manual"); err == nil {
		t.Fatal("expected conflict error for duplicate IP")
	}

	// 同名更新到新 IP 应成功
	if err := m.Set("win-dengb", "10.0.0.9", "manual"); err != nil {
		t.Fatalf("update same name: %v", err)
	}
	if r, _ := m.GetByName("win-dengb"); r.IP != "10.0.0.9" {
		t.Fatalf("updated IP = %s, want 10.0.0.9", r.IP)
	}
	// 旧 IP 反向索引释放后可分配给其他名称
	if err := m.Set("other", "10.0.0.4", "manual"); err != nil {
		t.Fatalf("reuse released IP: %v", err)
	}

	if err := m.Delete("win-dengb"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := m.GetByName("win-dengb"); ok {
		t.Fatal("expected reservation gone after delete")
	}
	if err := m.Delete("win-dengb"); err == nil {
		t.Fatal("deleting non-existent reservation should error")
	}
}

func TestReservationValidation(t *testing.T) {
	m := newTestResv(t, "")

	cases := []struct{ name, ip, wantErr string }{
		{"a", "not-an-ip", "invalid"},
		{"a", "192.168.1.1", "not in subnet"},
		{"a", "10.0.0.0", "network"},
		{"a", "10.0.0.255", "broadcast"},
		{"", "10.0.0.5", "name is required"},
	}
	for _, c := range cases {
		err := m.Set(c.name, c.ip, "manual")
		if err == nil {
			t.Errorf("Set(%q,%q) should fail", c.name, c.ip)
		}
	}

	if err := m.Set("a", "10.0.0.5", "manual"); err != nil {
		t.Fatalf("valid Set: %v", err)
	}
}

func TestReservationSetAutoNoOverride(t *testing.T) {
	m := newTestResv(t, "")

	// 手动保留不应被 auto 覆盖
	if err := m.Set("node", "10.0.0.7", "manual"); err != nil {
		t.Fatalf("Set manual: %v", err)
	}
	if err := m.SetAuto("node", "10.0.0.8"); err != nil {
		t.Fatalf("SetAuto: %v", err)
	}
	if r, _ := m.GetByName("node"); r.IP != "10.0.0.7" || r.Source != "manual" {
		t.Fatalf("auto overrode manual: %+v", r)
	}

	// 无记录时 auto 生效
	if err := m.SetAuto("fresh", "10.0.0.2"); err != nil {
		t.Fatalf("SetAuto fresh: %v", err)
	}
	if r, _ := m.GetByName("fresh"); r.IP != "10.0.0.2" || r.Source != "auto" {
		t.Fatalf("auto not applied: %+v", r)
	}
}

func TestReservationPersistence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "reservations.json")

	m1 := newTestResv(t, path)
	if err := m1.Set("alpha", "10.0.0.1", "auto"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := m1.Set("beta", "10.0.0.2", "manual"); err != nil {
		t.Fatalf("Set: %v", err)
	}

	// 重新加载应得到相同数据
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("persistence file not created: %v", err)
	}
	m2, err := NewReservationManager("10.0.0.0/24", path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if r, ok := m2.GetByName("alpha"); !ok || r.IP != "10.0.0.1" || r.Source != "auto" {
		t.Fatalf("alpha after reload = %+v ok=%v", r, ok)
	}
	if r, ok := m2.GetByName("beta"); !ok || r.IP != "10.0.0.2" {
		t.Fatalf("beta after reload = %+v ok=%v", r, ok)
	}

	// 重载后冲突检测依然生效
	if err := m2.Set("gamma", "10.0.0.1", "manual"); err == nil {
		t.Fatal("expected conflict after reload")
	}
}
