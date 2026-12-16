package main

import (
	"os"
	"strings"
	"testing"

	"winbash/internal/shell"
)

func TestForgetSessionUsage(t *testing.T) {
	t.Setenv("WINBASH_SESSION_NAME", "inherited")
	ep := tmpEndpoint(t)
	for _, args := range [][]string{
		{"--forget-session"}, {"--forget-session="},
		{"--forget-session", "a", "--forget-session", "b"},
		{"--forget-session", "a", "--session", "b"},
		{"--forget-session", "a", "--status"},
		{"--forget-session", "a", "--stop"},
		{"--forget-session", "a", "--serve"},
		{"--forget-session", "a", "--fresh"},
		{"--forget-session", "a", "--json"},
		{"--forget-session", "a", "--detach"},
		{"--forget-session", "a", "-c", "true"},
		{"--forget-session", "a", "extra"},
	} {
		if code, _, errOut := runCLI(t, append([]string{"--endpoint", ep}, args...)...); code != 2 || errOut == "" {
			t.Errorf("参数 %q 应当报用法错误, got %d: %s", args, code, errOut)
		}
	}
	if code, _, errOut := runCLI(t, "--endpoint", ep, "--forget-session", "a"); code != 1 || errOut == "" {
		t.Fatalf("无 daemon 时应明确失败, got %d: %s", code, errOut)
	}
	if _, err := os.Stat(ep); !os.IsNotExist(err) {
		t.Fatalf("管理命令不应创建端点: %v", err)
	}
	t.Setenv(shell.EnvNested, "1")
	if code, _, errOut := runCLI(t, "--endpoint", ep, "--forget-session", "a"); code != 1 || !strings.Contains(errOut, "会话外") {
		t.Fatalf("嵌套调用未被拒绝, got %d: %s", code, errOut)
	}
}
