package client

import (
	"bytes"
	"testing"
)

func TestDataCryptoRoundTrip(t *testing.T) {
	dc := NewDataCrypto("vlan-frp-2024", true)
	if !dc.Enabled() {
		t.Fatal("expected encryption enabled")
	}

	plain := []byte{0x45, 0x00, 0x00, 0x28, 0x10, 0x0a, 0x00, 0x01, 0x0a, 0x00, 0x00, 0x02}

	cipher1 := dc.Encrypt(plain)
	if cipher1 == nil {
		t.Fatal("encrypt returned nil")
	}
	if bytes.Equal(cipher1, plain) {
		t.Fatal("ciphertext equals plaintext")
	}

	// 相同明文两次加密应产生不同密文（随机 nonce）
	cipher2 := dc.Encrypt(plain)
	if bytes.Equal(cipher1, cipher2) {
		t.Fatal("nonce reuse detected: two ciphertexts identical")
	}

	got := dc.Decrypt(cipher1)
	if got == nil {
		t.Fatal("decrypt returned nil")
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("round-trip mismatch: got %v want %v", got, plain)
	}
}

func TestDataCryptoWrongKey(t *testing.T) {
	a := NewDataCrypto("key-a", true)
	b := NewDataCrypto("key-b", true)

	cipher := a.Encrypt([]byte("secret"))
	if cipher == nil {
		t.Fatal("encrypt returned nil")
	}
	if got := b.Decrypt(cipher); got != nil {
		t.Fatalf("decrypt with wrong key should fail, got %q", got)
	}
}

func TestDataCryptoDisabled(t *testing.T) {
	dc := NewDataCrypto("key", false)
	if dc.Enabled() {
		t.Fatal("expected encryption disabled")
	}

	plain := []byte("passthrough")
	if got := dc.Encrypt(plain); !bytes.Equal(got, plain) {
		t.Fatalf("disabled encrypt must be passthrough, got %v", got)
	}
	if got := dc.Decrypt(plain); !bytes.Equal(got, plain) {
		t.Fatalf("disabled decrypt must be passthrough, got %v", got)
	}
}

func TestSubnetOf(t *testing.T) {
	cases := []struct {
		ip, mask, want string
	}{
		{"10.0.0.5", "255.255.255.0", "10.0.0.0/24"},
		{"10.0.0.5", "", "10.0.0.0/24"},
		{"192.168.10.77", "255.255.0.0", "192.168.0.0/16"},
	}
	for _, c := range cases {
		if got := subnetOf(c.ip, c.mask); got != c.want {
			t.Errorf("subnetOf(%q,%q) = %q, want %q", c.ip, c.mask, got, c.want)
		}
	}
}
