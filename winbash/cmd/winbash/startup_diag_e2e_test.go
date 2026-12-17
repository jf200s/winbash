package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAutoDaemonStartupFailureExplainsMissingUsername(t *testing.T) {
	exe := buildWinbash(t)
	endpoint := benchEndpoint(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--endpoint", endpoint, "-c", "echo should-not-run")
	cmd.Env = append(os.Environ(), "USERNAME=")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("没有在启动预算前报告失败: %s", stderr.String())
	}
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 1 || stdout.Len() != 0 ||
		!strings.Contains(stderr.String(), "USERNAME 为空") ||
		!strings.Contains(stderr.String(), "daemon 启动时退出") {
		t.Fatalf("期待退出码 1、空 stdout 和具体启动诊断: err=%v stdout=%q stderr=%q",
			err, stdout.String(), stderr.String())
	}
	for _, path := range []string{endpoint, endpoint + ".lock"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("失败后不应残留端点或启动锁 %s: %v", path, err)
		}
	}
}

// TestAutoDaemonStderrSurvivesLaunchingClientExit uses a build overlay rather
// than adding a test command/flag to the production executable.
func TestAutoDaemonStderrSurvivesLaunchingClientExit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WINBASH_TEST_STDERR_PROBE", dir)
	exe := filepath.Join(dir, "winbash.exe")
	source, err := filepath.Abs("main.go")
	if err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	overlaySource := filepath.Join(dir, "overlay_main.go")
	const probe = `
func init() {
	dir := os.Getenv("WINBASH_TEST_STDERR_PROBE")
	if dir == "" || os.Getenv(client.AutoServeEnv) != "1" {
		return
	}
	go func() {
		// The test creates this file only after the launching CLI has returned.
		until := time.Now().Add(20*time.Second)
		for time.Now().Before(until) {
			if _, err := os.Stat(filepath.Join(dir, "probe-start")); err == nil {
				_, goErr := fmt.Fprintln(os.Stderr, "late Go stderr")
				h, nativeErr := syscall.GetStdHandle(syscall.STD_ERROR_HANDLE)
				if nativeErr == nil {
					var written uint32
					p := []byte("late Win32 stderr\n")
					nativeErr = syscall.WriteFile(h, p, &written, nil)
					if nativeErr == nil && int(written) != len(p) {
						nativeErr = fmt.Errorf("short write: %d", written)
					}
				}
				tmp := filepath.Join(dir, "probe-result.tmp")
				if err := os.WriteFile(tmp, []byte(fmt.Sprintf("go=%v win32=%v", goErr, nativeErr)), 0600); err == nil {
					_ = os.Rename(tmp, filepath.Join(dir, "probe-result"))
				}
				return
			}
			time.Sleep(20*time.Millisecond)
		}
	}()
}
`
	if err := os.WriteFile(overlaySource, append(contents, probe...), 0o600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "overlay.json")
	raw, err := json.Marshal(struct{ Replace map[string]string }{map[string]string{source: overlaySource}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-overlay", config, "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("构建 stderr 探针: %v: %s", err, out)
	}
	endpoint := benchEndpoint(t)
	t.Cleanup(func() { runWinbash(t, exe, endpoint, "--stop") })
	if out, code := runWinbash(t, exe, endpoint, "--idle", "30s", "-c", "echo launched"); code != 0 || strings.TrimSpace(out) != "launched" {
		t.Fatalf("首次请求失败: exit=%d, out=%q", code, out)
	}
	first := pidFromStatus(t, mustStatus(t, exe, endpoint))
	if err := os.WriteFile(filepath.Join(dir, "probe-start"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	result := filepath.Join(dir, "probe-result")
	until := time.Now().Add(5 * time.Second)
	for {
		out, err := os.ReadFile(result)
		if err == nil && len(out) > 0 {
			if got := string(out); got != "go=<nil> win32=<nil>" {
				t.Fatalf("启动 client 退出后 stderr 不可写: %q", got)
			}
			break
		}
		if time.Now().After(until) {
			t.Fatalf("daemon 没有写出 stderr 探针结果: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if out, code := runWinbash(t, exe, endpoint, "-c", "echo reused"); code != 0 || strings.TrimSpace(out) != "reused" {
		t.Fatalf("stderr 写入后同一 daemon 应能继续服务: exit=%d, out=%q", code, out)
	}
	if after := pidFromStatus(t, mustStatus(t, exe, endpoint)); after != first {
		t.Fatalf("daemon 被替换: pid %d → %d", first, after)
	}
}
