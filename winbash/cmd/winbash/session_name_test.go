package main

import (
	"os"
	"strings"
	"testing"
)

func TestInvalidSessionNameIsUsageError(t *testing.T) {
	ep := tmpEndpoint(t)
	bad := "bad\nname"
	if code, _, errOut := runCLI(t, "--endpoint", ep, "--session", bad, "-c", "echo hi"); code != 2 || !strings.Contains(errOut, "控制字符") {
		t.Fatalf("显式非法会话名应 exit 2, got %d: %s", code, errOut)
	}
	if code, _, errOut := runCLI(t, "--endpoint", ep, "--forget-session", bad); code != 2 || !strings.Contains(errOut, "控制字符") {
		t.Fatalf("非法 --forget-session 名应 exit 2, got %d: %s", code, errOut)
	}
	if _, err := os.Stat(ep); !os.IsNotExist(err) {
		t.Fatalf("用法错误不应创建端点: %v", err)
	}
	t.Setenv("WINBASH_SESSION_NAME", bad)
	if code, _, errOut := runCLI(t, "--endpoint", ep, "-c", "echo hi"); code != 2 || !strings.Contains(errOut, "控制字符") {
		t.Fatalf("环境变量中的非法会话名应 exit 2, got %d: %s", code, errOut)
	}
}
