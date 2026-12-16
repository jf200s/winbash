package main

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// 两个真正的前台 --serve 同时争一个端点。不能只检查 --status 有结果：
// 修复前它同样成功，但只能看到最后覆盖文件的那个进程。
func TestConcurrentManualServeOwnsOneEndpoint(t *testing.T) {
	exe, ep := buildWinbash(t), benchEndpoint(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	type result struct {
		pid, code int
		stderr    string
	}
	done := make(chan result, 2)
	var pids [2]int
	for i := range pids {
		cmd := exec.CommandContext(ctx, exe, "--serve", "--endpoint", ep)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pids[i] = cmd.Process.Pid
		wg.Go(func() {
			_ = cmd.Wait()
			done <- result{cmd.Process.Pid, cmd.ProcessState.ExitCode(), stderr.String()}
		})
	}
	loser := <-done
	if loser.code != 1 || !strings.Contains(loser.stderr, "拒绝重复启动") {
		t.Fatalf("应有一个 --serve 拒绝覆盖端点，exit=%d stderr=%q", loser.code, loser.stderr)
	}
	winner := pidFromStatus(t, mustStatus(t, exe, ep))
	if winner == loser.pid || (winner != pids[0] && winner != pids[1]) {
		t.Fatalf("端点没有指向胜者: pids=%v loser=%d status=%d", pids, loser.pid, winner)
	}
	if out, code := runWinbash(t, exe, ep, "--stop"); code != 0 {
		t.Fatalf("无法停止胜者: exit=%d out=%q", code, out)
	}
	if stopped := <-done; stopped.pid != winner || stopped.code != 0 {
		t.Fatalf("胜者未正常退出: %+v", stopped)
	}
}

func TestManualServeDoesNotReplaceAutoStartedDaemon(t *testing.T) {
	exe, ep := buildWinbash(t), benchEndpoint(t)
	t.Cleanup(func() { runWinbash(t, exe, ep, "--stop") })
	if out, code := runWinbash(t, exe, ep, "-c", "echo ok"); code != 0 {
		t.Fatalf("自动拉起失败: exit=%d out=%q", code, out)
	}
	first := pidFromStatus(t, mustStatus(t, exe, ep))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, "--serve", "--endpoint", ep).CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 || !strings.Contains(string(out), "拒绝重复启动") {
		t.Fatalf("没有明确拒绝重复启动: err=%v out=%q", err, out)
	}
	if got := pidFromStatus(t, mustStatus(t, exe, ep)); got != first {
		t.Fatalf("自动拉起的 daemon 被替换: pid=%d want=%d", got, first)
	}
}
