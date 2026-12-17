package testenv

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// GitWhereCP936 在 CP936 环境中隔离 where.exe 的搜索范围。
// 两个探测包共用同样的测试环境。仅限非并行测试,不得执行夹具中的占位文件。
func GitWhereCP936(t *testing.T) (systemDir, usrBin string) {
	t.Helper()
	kernel := syscall.NewLazyDLL("kernel32.dll")
	oem, _, _ := kernel.NewProc("GetOEMCP").Call()
	console, _, _ := kernel.NewProc("GetConsoleOutputCP").Call()
	acp, _, _ := kernel.NewProc("GetACP").Call()
	t.Logf("OEM CP=%d; console output CP=%d; ACP=%d", oem, console, acp)
	if oem != 936 {
		t.Skipf("需要 OEM CP936；本机 OEM CP 为 %d", oem)
	}
	if console != 0 && console != 936 {
		t.Skipf("需要无控制台或控制台输出 CP936；当前为 %d", console)
	}

	systemRoot := os.Getenv("SystemRoot")
	if systemRoot == "" {
		t.Skip("找不到 SystemRoot")
	}
	systemDir = filepath.Join(systemRoot, "System32")
	if _, err := os.Stat(filepath.Join(systemDir, "where.exe")); err != nil {
		t.Skipf("找不到系统 where.exe: %v", err)
	}
	// where 也会搜索当前目录。使用空的临时工作目录以排除宿主仓库里的同名文件。
	base := t.TempDir()
	t.Chdir(base)
	root := filepath.Join(base, "工具", "Git")
	gitCmd := filepath.Join(root, "cmd")
	usrBin = filepath.Join(root, "usr", "bin")
	for _, item := range []string{filepath.Join(gitCmd, "git.exe"), filepath.Join(usrBin, "bash.exe")} {
		if err := os.MkdirAll(filepath.Dir(item), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(item, []byte("probe marker; do not execute"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", gitCmd+string(filepath.ListSeparator)+systemDir)
	t.Setenv("PATHEXT", ".EXE")
	t.Setenv("USERPROFILE", "")
	t.Setenv("LOCALAPPDATA", "")
	return systemDir, usrBin
}

// SameFixturePath 比较夹具中的绝对路径。TEMP 可能用 8.3 短名，where.exe
// 则返回长名；只有实际指向同一目录或文件才算命中。
func SameFixturePath(got, want string) bool {
	if !filepath.IsAbs(got) || !filepath.IsAbs(want) {
		return false
	}
	a, err := os.Stat(got)
	if err != nil {
		return false
	}
	b, err := os.Stat(want)
	return err == nil && os.SameFile(a, b)
}
