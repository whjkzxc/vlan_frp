// Package logfile 提供按文件大小轮转的日志写入器，
// 供客户端与服务端的 log_file 输出使用，避免日志文件无限增长。
package logfile

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// DefaultRotateMB 默认轮转阈值（MB）。
const DefaultRotateMB = 5

// DefaultKeep 默认保留的历史轮转文件份数（不含当前文件）。
const DefaultKeep = 3

// Writer 按大小轮转的日志文件写入器，实现 io.Writer。
// 写入并发安全（多个 log.Logger 共享同一底层文件时需要）。
type Writer struct {
	mu       sync.Mutex
	path     string // 当前日志文件路径
	maxBytes int64  // 轮转阈值
	keep     int    // 历史份数保留
	file     *os.File
	size     int64 // 当前文件已写入字节数
}

// Open 打开（或创建）日志文件并返回轮转写入器。
// rotateMB 为轮转阈值（<=0 使用默认 5MB），keep 为保留的历史份数（<=0 使用默认 3）。
// 若文件已超过阈值，首次写入前会立即轮转一次。
func Open(path string, rotateMB, keep int) (*Writer, error) {
	if rotateMB <= 0 {
		rotateMB = DefaultRotateMB
	}
	if keep <= 0 {
		keep = DefaultKeep
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat log file: %w", err)
	}

	w := &Writer{
		path:     path,
		maxBytes: int64(rotateMB) * 1024 * 1024,
		keep:     keep,
		file:     f,
		size:     info.Size(),
	}

	// 打开时已超阈值（如升级部署前的存量日志），先轮转出一份
	if w.size >= w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			// 轮转失败不阻断启动，继续写原文件
			_ = err
		}
	}
	return w, nil
}

// Write 写入日志数据，超过阈值时先轮转。
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file == nil {
		return 0, fmt.Errorf("log file is closed")
	}

	if w.size+int64(len(p)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			// 轮转失败时仍写入当前文件，保证日志不丢
			_ = err
		}
	}

	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

// Close 关闭当前日志文件。
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// rotateLocked 将当前文件改名为带时间戳的历史文件并新建当前文件，
// 随后清理超出保留份数的历史文件。调用方需持有 w.mu。
func (w *Writer) rotateLocked() error {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}

	backup := w.path + "." + time.Now().Format("20060102-150405")
	for i := 0; ; i++ {
		name := backup
		if i > 0 {
			name = fmt.Sprintf("%s.%d", backup, i)
		}
		if _, err := os.Stat(name); os.IsNotExist(err) {
			backup = name
			break
		}
	}
	if err := os.Rename(w.path, backup); err != nil {
		// 改名失败（如文件被占用）时重新以追加方式打开原文件继续使用
		if f, err2 := os.OpenFile(w.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err2 == nil {
			w.file = f
		}
		return fmt.Errorf("rotate log file: %w", err)
	}

	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return fmt.Errorf("reopen log file: %w", err)
	}
	w.file = f
	w.size = 0

	w.pruneBackupsLocked()
	return nil
}

// pruneBackupsLocked 删除超出保留份数的历史轮转文件（按文件名时间戳排序）。
func (w *Writer) pruneBackupsLocked() {
	base := filepath.Base(w.path)
	matches, err := filepath.Glob(w.path + ".*")
	if err != nil || len(matches) <= w.keep {
		return
	}
	sort.Strings(matches) // 时间戳字典序即时间序
	for _, old := range matches[:len(matches)-w.keep] {
		// 只删除「本日志名.YYYYmmdd-HHMMSS[.N]」形态的历史文件，避免误删同名前缀的其他文件
		if !isBackupName(filepath.Base(old)[len(base):]) {
			continue
		}
		_ = os.Remove(old)
	}
}

// isBackupName 判断后缀是否符合 ".YYYYmmdd-HHMMSS" 或 ".YYYYmmdd-HHMMSS.N" 形态。
func isBackupName(suffix string) bool {
	// "." + 15位时间戳 = 16；可选 ".N" 追加
	if len(suffix) < 16 || suffix[0] != '.' {
		return false
	}
	ts := suffix[1:]
	if len(ts) > 15 { // 去掉可选的 ".N"
		if ts[15] != '.' {
			return false
		}
		ts = ts[:15]
	}
	for i, c := range ts {
		if i == 8 {
			if c != '-' {
				return false
			}
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
