//go:build windows

package shell

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winbash/internal/errs"
	"winbash/internal/gitroot"
)

func TestSessionHardFailsKnownUnixSystemBinaryWithoutGitBash(t *testing.T) {
	root := t.TempDir()
	system32 := filepath.Join(root, "System32")
	if err := os.MkdirAll(system32, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(system32, "find.exe"), []byte("not a PE"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SystemRoot", root)
	t.Setenv("PATH", system32)
	old := gitBashUsrBinProbe
	t.Cleanup(func() { gitBashUsrBinProbe = old })
	p := gitroot.New()
	p.Static = nil
	p.Registry = func(uintptr, string) (uint32, string) { return 0, "" }
	p.Path = func() string { return "" }
	p.Output = func(context.Context, string, ...string) string { return "" }
	p.Getenv = func(string) string { return "" }
	gitBashUsrBinProbe = p
	s := NewSession()
	defer s.Close()
	for _, command := range []string{"find pattern", "find.exe pattern"} {
		_, exit, errLines := s.Run(context.Background(), command, false)
		if exit != errs.ExitNotFound {
			t.Fatalf("%q exit=%d want %d errs=%v", command, exit, errs.ExitNotFound, errLines)
		}
		joined := strings.Join(errLines, "\n")
		if !strings.Contains(joined, "Git Bash") || !strings.Contains(joined, "拒绝执行") {
			t.Fatalf("%q missing hard-fail explanation: %q", command, joined)
		}
	}
}
