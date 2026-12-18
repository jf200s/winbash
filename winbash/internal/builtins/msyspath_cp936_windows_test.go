package builtins

import (
	"path/filepath"
	"testing"

	"winbash/internal/gitroot"
	"winbash/internal/testenv"
)

// 在真实 CP936 Windows 上用中文目录夹具走共享探测的 PATH 直遍历，
// 验证 /usr/bin、/bin 与安装根映射；不查询真实 Git 安装、不执行夹具。
func TestMSYSMountsFindChineseGitViaPathOnCP936(t *testing.T) {
	_, usrBin := testenv.GitPathCP936(t)
	old := gitBashUsrBinProbe
	t.Cleanup(func() { gitBashUsrBinProbe = old })
	p := gitroot.New()
	p.Static = nil
	p.Registry = nil
	p.Output = nil
	gitBashUsrBinProbe = p

	root := filepath.Dir(filepath.Dir(usrBin))
	for _, tc := range []struct{ path, want string }{
		{"/usr/bin/bash.exe", filepath.Join(usrBin, "bash.exe")},
		{"/bin/bash.exe", filepath.Join(usrBin, "bash.exe")},
		{"/cmd/git.exe", filepath.Join(root, "cmd", "git.exe")},
	} {
		if got, ok := msysMountFor(tc.path); !ok || !testenv.SameFixturePath(got, tc.want) {
			t.Fatalf("%s → %q, ok=%v; 应为 %q", tc.path, got, ok, tc.want)
		}
	}
}
