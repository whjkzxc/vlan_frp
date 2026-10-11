package ippool

import "testing"

func TestAllocateExcludingSkipsReserved(t *testing.T) {
	p, err := NewIPPool("10.0.0.0/24")
	if err != nil {
		t.Fatalf("NewIPPool: %v", err)
	}
	// 模拟 .1/.3 已被保留（其他名称），顺序分配应跳过并给出 .2
	exclude := map[string]bool{"10.0.0.1": true, "10.0.0.3": true}
	ip, err := p.AllocateExcluding("c1", "c1", "", "", exclude)
	if err != nil {
		t.Fatalf("allocate: %v", err)
	}
	if ip != "10.0.0.2" {
		t.Fatalf("got %s, want 10.0.0.2 (should skip reserved .1/.3)", ip)
	}

	// 指定请求IP（保留IP路径）不受 exclude 影响
	ip2, err := p.AllocateExcluding("c2", "c2", "", "10.0.0.1", exclude)
	if err != nil {
		t.Fatalf("request reserved ip: %v", err)
	}
	if ip2 != "10.0.0.1" {
		t.Fatalf("got %s, want 10.0.0.1", ip2)
	}
}
