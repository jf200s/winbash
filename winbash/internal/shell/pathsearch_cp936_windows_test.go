package shell

import (
	"path/filepath"
	"strings"
	"testing"

	"winbash/internal/testenv"
)

// 用真实 Windows where.exe 走探测链和 BuildSearchPath。夹具只供查找，不执行；
// 测试不修改机器代码页、注册表或真实 Git 安装。
func TestBuildSearchPathFindsChineseGitViaWhereOnCP936(t *testing.T) {
	systemDir, want := testenv.GitWhereCP936(t)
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
