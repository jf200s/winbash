package shell

import (
	"os"
	"path/filepath"
	"strings"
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

func TestBuildSearchPathPutsInjectedNonStandardUsrBinFirst(t *testing.T) {
	usrBin := fakeUsrBin(t, true)
	old := gitBashUsrBinProbe
	t.Cleanup(func() { gitBashUsrBinProbe = old })
	p := gitroot.New()
	p.Static = []string{usrBin}
	gitBashUsrBinProbe = p

	got := BuildSearchPath(`C:\Windows\system32`)
	parts := filepath.SplitList(got)
	if len(parts) == 0 || !strings.EqualFold(filepath.Clean(parts[0]), filepath.Clean(usrBin)) {
		t.Fatalf("注入的非标准 usr\bin 必须在最前:got=%q want first=%q", got, usrBin)
	}
}
