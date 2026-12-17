package shell

import (
	"context"
	"strings"
	"testing"
)

func TestBackgroundJobRejectedBeforeExecution(t *testing.T) {
	s := NewSession()
	defer s.Close()

	// 拒绝的是 AST 上的后台语句,不判断该分支是否会被执行,也不猜 wait 是否能等完。
	for _, script := range []string{
		"nohup cmd &",
		"( echo BG ) & echo NOW",
		"echo a | cat & echo done",
		"echo a & echo b & echo c",
		"echo a & wait",
		"if false; then x & fi",
		"f() { echo BG & }",
		"echo $(echo BG &)",
		"echo BG & exit 3",
	} {
		out, exit, diag := s.Run(context.Background(), "echo BEFORE; "+script, false)
		if exit != 2 || out != "" || len(diag) != 1 ||
			!strings.Contains(diag[0], "cmd &") || strings.Count(diag[0], "winbash --detach -c 'sleep 10'") != 1 {
			t.Errorf("%q: 应整段拒绝并给一次脱离示例, got exit=%d stdout=%q errors=%q", script, exit, out, diag)
		}
	}
}

func TestBackgroundJobOnlyRejectsBackgroundStatements(t *testing.T) {
	s := NewSession()
	defer s.Close()
	for _, script := range []string{
		"echo a && echo b",
		"echo a || echo b",
		"echo 'a&b'",
		"echo a\\&b",
		"echo x >&1",
		"echo x # &",
	} {
		if out, exit, diag := s.Run(context.Background(), script, false); exit != 0 || out == "" || len(diag) != 0 {
			t.Errorf("%q: exit=%d stdout=%q errors=%q", script, exit, out, diag)
		}
	}
}

func TestBackgroundJobKeepsSyntaxErrorPriority(t *testing.T) {
	s := NewSession()
	defer s.Close()
	for script, want := range map[string]string{
		"echo a & cat <(echo b)":  "进程替换",
		"echo a & echo ${v/#a/b}": "锚定替换",
	} {
		if out, exit, diag := s.Run(context.Background(), script, false); exit != 2 || out != "" ||
			len(diag) != 1 || !strings.Contains(diag[0], want) {
			t.Errorf("%q: 应报%s, got exit=%d stdout=%q errors=%q", script, want, exit, out, diag)
		}
	}
}
