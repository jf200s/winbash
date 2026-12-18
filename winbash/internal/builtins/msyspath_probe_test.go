package builtins

import (
	"os"
	"path/filepath"
	"testing"

	"winbash/internal/gitroot"
)

func fakeUsrBin(t *testing.T, withBash bool) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "usr", "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if withBash {
		if err := os.WriteFile(filepath.Join(dir, "bash.exe"), []byte("MZ"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestMountsFollowInjectedNonStandardUsrBin(t *testing.T) {
	usrBin := fakeUsrBin(t, true)
	old := gitBashUsrBinProbe
	t.Cleanup(func() { gitBashUsrBinProbe = old })
	p := gitroot.New()
	p.Static = []string{usrBin}
	gitBashUsrBinProbe = p

	if got := gitUsrBin(); got != usrBin {
		t.Fatalf("gitUsrBin 应返回注入的目录:got=%q want=%q", got, usrBin)
	}
	wantRoot := filepath.Dir(filepath.Dir(usrBin))
	if got := gitInstallRoot(); got != wantRoot {
		t.Fatalf("安装根应从 usr\bin 反推:got=%q want=%q", got, wantRoot)
	}
	if got, ok := msysMountFor("/usr/bin/grep"); !ok || got != filepath.Join(usrBin, "grep") {
		t.Fatalf("/usr/bin 挂载点没跟上:got=%q ok=%v", got, ok)
	}
	if got, ok := msysMountFor("/bin/sh"); !ok || got != filepath.Join(usrBin, "sh") {
		t.Fatalf("/bin 挂载点没跟上:got=%q ok=%v", got, ok)
	}
	if got, ok := msysMountFor("/etc"); !ok || got != filepath.Join(wantRoot, "etc") {
		t.Fatalf("/ 挂载点没跟上:got=%q ok=%v", got, ok)
	}
}
