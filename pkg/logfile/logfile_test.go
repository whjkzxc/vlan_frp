package logfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotationBySize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")

	// 阈值 1KB，保留 2 份
	w, err := Open(path, 0, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// 手动收紧阈值便于测试（1MB 以下粒度）
	w.maxBytes = 1024
	w.keep = 2

	line := strings.Repeat("x", 100) + "\n"
	for i := 0; i < 40; i++ { // 约 4KB，应触发多次轮转
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// 当前文件 + 保留 2 份历史
	backups, _ := filepath.Glob(path + ".*")
	if len(backups) != 2 {
		t.Fatalf("backups = %v, want 2 kept", backups)
	}
	for _, b := range backups {
		if !isBackupName(filepath.Base(b)[len("app.log"):]) {
			t.Fatalf("unexpected backup file: %s", b)
		}
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("current log: %v", err)
	}
	if info.Size() > 1024 {
		t.Fatalf("current log size = %d, exceeds threshold", info.Size())
	}
}

func TestRotateOnOpenWhenOversized(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")

	// 预置一个超过阈值的存量文件（模拟升级部署场景）
	if err := os.WriteFile(path, []byte(strings.Repeat("a", 2048)), 0644); err != nil {
		t.Fatal(err)
	}

	w, err := Open(path, 0, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer w.Close()
	w.maxBytes = 1024

	if _, err := w.Write([]byte("new-line\n")); err != nil {
		t.Fatalf("write: %v", err)
	}

	// 存量内容应被轮转出去，当前文件只剩新写入
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new-line\n" {
		t.Fatalf("current log = %q, want only new content", data)
	}
	backups, _ := filepath.Glob(path + ".*")
	if len(backups) != 1 {
		t.Fatalf("backups = %v, want 1", backups)
	}
}

func TestDefaults(t *testing.T) {
	w, err := Open(filepath.Join(t.TempDir(), "a.log"), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if w.maxBytes != int64(DefaultRotateMB)*1024*1024 {
		t.Fatalf("maxBytes = %d, want %d MB", w.maxBytes, DefaultRotateMB)
	}
	if w.keep != DefaultKeep {
		t.Fatalf("keep = %d, want %d", w.keep, DefaultKeep)
	}
}
