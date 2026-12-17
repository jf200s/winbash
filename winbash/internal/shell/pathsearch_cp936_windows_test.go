package shell

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// 用真实 Windows where.exe 走探测链和 BuildSearchPath。夹具只供查找，不执行；
// 测试不修改机器代码页、注册表或真实 Git 安装。
func TestBuildSearchPathFindsChineseGitViaWhereOnCP936(t *testing.T) {
	kernel := syscall.NewLazyDLL("kernel32.dll")
	if cp, _, _ := kernel.NewProc("GetOEMCP").Call(); cp != 936 {
		t.Skipf("需要 OEM CP936；本机 OEM CP 为 %d", cp)
	}
	if cp, _, _ := kernel.NewProc("GetConsoleOutputCP").Call(); cp != 0 && cp != 936 {
		t.Skipf("需要无控制台或控制台输出 CP936；当前为 %d", cp)
	}

	systemRoot := os.Getenv("SystemRoot")
	if systemRoot == "" {
		t.Skip("找不到 SystemRoot")
	}
	systemDir := filepath.Join(systemRoot, "System32")
	if _, err := os.Stat(filepath.Join(systemDir, "where.exe")); err != nil {
		t.Skipf("找不到系统 where.exe: %v", err)
	}
	root := filepath.Join(t.TempDir(), "工具", "Git")
	gitCmd := filepath.Join(root, "cmd")
	want := filepath.Join(root, "usr", "bin")
	for _, item := range []string{filepath.Join(gitCmd, "git.exe"), filepath.Join(want, "bash.exe")} {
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

	oldOutput, oldProbe := probeOutput, gitBashUsrBinProbe
	t.Cleanup(func() { probeOutput, gitBashUsrBinProbe = oldOutput, oldProbe })
	probeOutput = func(name string, args ...string) string {
		if name != "where" {
			return "" // 不查询真实 Git 安装、不执行夹具。
		}
		return oldOutput(name, args...)
	}
	gitBashUsrBinProbe = &gitBashProbe{dynamic: gitBashUsrBinDynamicCandidates}

	parts := filepath.SplitList(BuildSearchPath(systemDir))
	if len(parts) == 0 || !strings.EqualFold(filepath.Clean(parts[0]), want) {
		t.Fatalf("搜索路径 = %q，首项应为 %q", parts, want)
	}
}
