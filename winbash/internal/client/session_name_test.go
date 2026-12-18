package client

import (
	"strings"
	"testing"
	"time"
)

func TestRunTimeoutRejectsInvalidSessionName(t *testing.T) {
	resp, err := RunTimeout("unused-endpoint", "echo hi", "", false, time.Second, 0, Session("bad\nname"))
	if err != nil {
		t.Fatalf("非法会话名应在连接前返回用法响应, got err=%v", err)
	}
	if resp.Exit != 2 || len(resp.Errors) == 0 || !strings.Contains(resp.Errors[0], "控制字符") {
		t.Fatalf("resp=%+v, 期望 exit=2 且指出控制字符", resp)
	}
}

func TestForgetSessionRejectsInvalidName(t *testing.T) {
	err := ForgetSession("unused-endpoint", "bad\nname")
	if err == nil || !strings.Contains(err.Error(), "控制字符") {
		t.Fatalf("非法会话名应被拒绝, got %v", err)
	}
}
