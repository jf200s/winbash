package shell

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func sameCleanDir(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func TestSessionChangeDirSkipsUserShellCode(t *testing.T) {
	s := NewSession()
	defer s.Close()
	marker := filepath.Join(t.TempDir(), "marker.log")
	target := t.TempDir()

	script := fmt.Sprintf(`cd() { printf 'cd-fn\n' >> %s; return 0; }; trap %s EXIT; :`,
		testShellQuote(marker), testShellQuote("printf 'exit-trap\\n' >> "+testShellQuote(marker)))
	if _, exit, errs := s.Run(context.Background(), script, false); exit != 0 {
		t.Fatalf("setup failed: exit=%d errs=%v", exit, errs)
	}
	_ = os.Remove(marker)

	if err := s.ChangeDir(context.Background(), target); err != nil {
		t.Fatalf("ChangeDir(%q): %v", target, err)
	}
	if data, err := os.ReadFile(marker); err == nil {
		t.Fatalf("ChangeDir executed user shell code: %q", data)
	}
	if !sameCleanDir(s.Dir(), target) {
		t.Fatalf("Dir() = %q, want %q", s.Dir(), target)
	}
}

func TestSessionChangeDirUpdatesCwdAndEnv(t *testing.T) {
	s := NewSession()
	defer s.Close()
	oldDir := s.Dir()
	target := t.TempDir()
	if err := s.ChangeDir(context.Background(), target); err != nil {
		t.Fatalf("ChangeDir(%q): %v", target, err)
	}
	out, exit, errsOut := s.Run(context.Background(), `printf '%s\n%s\n' "$PWD" "$OLDPWD"`, false)
	if exit != 0 {
		t.Fatalf("read env failed: exit=%d errs=%v", exit, errsOut)
	}
	lines := strings.Split(strings.TrimRight(out, "\r\n"), "\n")
	if len(lines) != 2 || !sameCleanDir(lines[0], target) || !sameCleanDir(lines[1], oldDir) {
		t.Fatalf("PWD/OLDPWD = %q (old dir %q), want %q / %q", lines, oldDir, target, oldDir)
	}

	sub := filepath.Join(target, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeDir(context.Background(), "sub"); err != nil {
		t.Fatalf("relative ChangeDir: %v", err)
	}
	if !sameCleanDir(s.Dir(), sub) {
		t.Fatalf("relative Dir() = %q, want %q", s.Dir(), sub)
	}

	missing := filepath.Join(target, "definitely-missing")
	if err := s.ChangeDir(context.Background(), missing); err == nil {
		t.Fatal("ChangeDir to a missing directory succeeded")
	}
	if !sameCleanDir(s.Dir(), sub) {
		t.Fatalf("failed ChangeDir mutated Dir() to %q, want %q", s.Dir(), sub)
	}
}
