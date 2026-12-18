package shell

import (
	"path/filepath"
	"testing"

	"winbash/internal/gitroot"
	"winbash/internal/testenv"
)

// 在真实 CP936 Windows 上用中文目录夹具走共享探测的 PATH 直遍历；
// 不修改机器代码页、注册表或真实 Git 安装，也不执行夹具里的占位文件。
func TestBuildSearchPathFindsChineseGitViaPathOnCP936(t *testing.T) {
	systemDir, want := testenv.GitPathCP936(t)
	old := gitBashUsrBinProbe
	t.Cleanup(func() { gitBashUsrBinProbe = old })
	p := gitroot.New()
	p.Static = nil
	p.Registry = nil
	p.Output = nil
	gitBashUsrBinProbe = p

	parts := filepath.SplitList(BuildSearchPath(systemDir))
	if len(parts) == 0 || !testenv.SameFixturePath(parts[0], want) {
		t.Fatalf("搜索路径 = %q，首项应为 %q", parts, want)
	}
}
