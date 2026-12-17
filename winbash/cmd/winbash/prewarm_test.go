package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPrewarmRequiresServe(t *testing.T) {
	for _, flags := range [][]string{{}, {"--status"}, {"--stop"}, {"-c", "echo no"}} {
		args := append([]string{"--endpoint", tmpEndpoint(t), "--prewarm-pwsh"}, flags...)
		if code, out, diag := runCLI(t, args...); code != 2 || out != "" || !strings.Contains(diag, "--serve") {
			t.Errorf("%v: exit=%d out=%q err=%q", args, code, out, diag)
		}
	}
}

// 同一个测试进程内通过真正的 CLI、TCP 和 pwsh 验证交接，不以延迟阈值猜测是否复用。
func prewarmDaemon(t *testing.T, idle, want string, enable bool) (string, string, <-chan struct{}) {
	t.Helper()
	ep := tmpEndpoint(t)
	args := []string{"--endpoint", ep, "--serve", "--idle", idle}
	if enable {
		args = append(args, "--prewarm-pwsh")
	}
	var diag bytes.Buffer
	done := make(chan struct{})
	go func() {
		if code := run(args, io.Discard, &diag); code != 0 && diag.Len() == 0 {
			diag.WriteString("serve failed")
		}
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			runCLI(t, "--endpoint", ep, "--stop")
		}
		select {
		case <-done:
			if diag.Len() != 0 {
				t.Errorf("--serve: %s", diag.String())
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon 未退出")
		}
	})
	var last string
	for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline); time.Sleep(30 * time.Millisecond) {
		select {
		case <-done:
			t.Fatalf("daemon 意外退出: %s", diag.String())
		default:
		}
		if code, out, _ := runCLI(t, "--endpoint", ep, "--status"); code == 0 {
			last = out
			if strings.Contains(out, "\nengine="+want+"\n") {
				return ep, out, done
			}
		}
	}
	t.Fatalf("没看到 engine=%s: %s", want, last)
	return "", "", nil
}

func standbyPID(t *testing.T, status string) int {
	t.Helper()
	for _, line := range strings.Split(status, "\n") {
		if v, ok := strings.CutPrefix(line, "prewarm_pid="); ok {
			if pid, err := strconv.Atoi(v); err == nil && pid > 0 {
				return pid
			}
		}
	}
	t.Fatalf("未找到预热 PID: %s", status)
	return 0
}

func TestPrewarmFirstLayerTwoClaimsStandby(t *testing.T) {
	ep, status, _ := prewarmDaemon(t, "1m", "warm", true)
	pid := standbyPID(t, status)
	if !strings.Contains(status, "sessions=0 running=0") {
		t.Fatalf("预热不该创建会话: %s", status)
	}
	invoke := func(args ...string) string {
		t.Helper()
		code, out, diag := runCLI(t, append([]string{"--endpoint", ep}, args...)...)
		if code != 0 || diag != "" {
			t.Fatalf("%v: exit=%d out=%q err=%q", args, code, out, diag)
		}
		return strings.TrimSpace(out)
	}
	invoke("-c", "echo hello")
	if standbyPID(t, invoke("--status")) != pid {
		t.Fatal("纯 Go 命令不应占用引擎")
	}
	query := `pwsh -c '$PID'`
	if got := invoke("--session", "named", "-c", query); got != strconv.Itoa(pid) {
		t.Fatalf("具名会话未命中预热 PID %d: %q", pid, got)
	}
	if got := invoke("-c", query); got == strconv.Itoa(pid) {
		t.Fatal("默认会话不应共享具名会话的进程")
	}
	status = invoke("--status")
	if strings.Contains(status, "prewarm_pid=") || !strings.Contains(status, "engine=warm") {
		t.Fatalf("领取后的状态不对: %s", status)
	}
}

func TestPrewarmDisabledByDefault(t *testing.T) {
	_, status, _ := prewarmDaemon(t, "1m", "cold", false)
	if strings.Contains(status, "prewarm_pid=") {
		t.Fatalf("未开启预热: %s", status)
	}
}

func TestPrewarmFailureDoesNotBlockDaemon(t *testing.T) {
	// 仍允许 icacls 等系统工具正常启动，只让 PowerShell 7 启动失败。
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pwsh.exe"), []byte("not an executable"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ep, _, _ := prewarmDaemon(t, "1m", "failed", true)
	if code, out, diag := runCLI(t, "--endpoint", ep, "-c", "echo ok"); code != 0 || strings.TrimSpace(out) != "ok" || diag != "" {
		t.Fatalf("预热失败不应阻塞 ① 层: exit=%d out=%q err=%q", code, out, diag)
	}
}

func TestPrewarmIdleClosesStandby(t *testing.T) {
	_, status, done := prewarmDaemon(t, "2s", "warm", true)
	pid := standbyPID(t, status)
	select {
	case <-done:
		if runtime.GOOS == "windows" {
			waitForProcessGone(t, pid)
		}
	case <-time.After(12 * time.Second):
		t.Fatal("预热中的 daemon 未正常空闲退出")
	}
}
