package testenv

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSameFixturePath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if !SameFixturePath(dir, dir) || SameFixturePath(".", dir) || SameFixturePath(t.TempDir(), dir) {
		t.Fatal("必须是指向同一夹具的绝对路径")
	}
	missing := filepath.Join(dir, "missing")
	if SameFixturePath(missing, missing) {
		t.Fatal("不存在的路径不能命中")
	}
}

// 这里不依赖 CP936。只有本项需要真实短名，不能因此跳过两个 where.exe 验收用例。
func TestSameFixturePathShortName(t *testing.T) {
	long := t.TempDir()
	p, err := syscall.UTF16PtrFromString(long)
	if err != nil {
		t.Fatal(err)
	}
	var buf [32768]uint16
	n, err := syscall.GetShortPathName(p, &buf[0], uint32(len(buf)))
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skipf("当前卷不支持短名: %v", err)
	}
	if err != nil || n >= uint32(len(buf)) {
		t.Fatalf("GetShortPathName(%q): n=%d, err=%v", long, n, err)
	}
	short := syscall.UTF16ToString(buf[:n])
	if strings.EqualFold(short, long) {
		t.Skip("临时目录没有独立的 8.3 短名")
	}

	file := filepath.Join(long, "bash.exe")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !SameFixturePath(long, short) || !SameFixturePath(file, filepath.Join(short, "bash.exe")) {
		t.Fatalf("长短名应指向同一目录和文件: %q / %q", long, short)
	}
}
