package builtins

import (
	"path/filepath"
	"strings"
	"testing"

	"winbash/internal/testenv"
)

// 和搜索路径侧一样,只让真实 where.exe 参与动态探测。不借用本机已有的 Git。
func TestMSYSMountsFindChineseGitViaWhereOnCP936(t *testing.T) {
	_, usrBin := testenv.GitWhereCP936(t)
	oldOutput, oldProbe := probeOutput, gitBashUsrBinProbe
	t.Cleanup(func() { probeOutput, gitBashUsrBinProbe = oldOutput, oldProbe })
	probeOutput = func(name string, args ...string) string {
		if name != "where" {
			return "" // 不查询真实 Git 安装、不执行夹具。
		}
		return oldOutput(name, args...)
	}
	gitBashUsrBinProbe = &gitBashProbe{dynamic: gitBashUsrBinDynamicCandidates}

	root := filepath.Dir(filepath.Dir(usrBin))
	for _, tc := range []struct{ path, want string }{
		{"/usr/bin/bash.exe", filepath.Join(usrBin, "bash.exe")},
		{"/bin/bash.exe", filepath.Join(usrBin, "bash.exe")},
		{"/cmd/git.exe", filepath.Join(root, "cmd", "git.exe")},
	} {
		if got, ok := msysMountFor(tc.path); !ok || !strings.EqualFold(filepath.Clean(got), tc.want) {
			t.Fatalf("%s → %q, ok=%v; 应为 %q", tc.path, got, ok, tc.want)
		}
	}
}
