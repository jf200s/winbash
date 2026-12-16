package pwsh

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 只创建本测试自己的短寿命子进程；异常中断时也会自行退出。
func TestPwshJobHelper(t *testing.T) {
	if n := len(os.Args); n >= 3 && os.Args[n-2] == "--" && os.Args[n-1] == "hold" {
		time.Sleep(40 * time.Second)
	}
}

func holdHandle(t *testing.T, pid uint32) syscall.Handle {
	t.Helper()
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE|syscall.PROCESS_TERMINATE, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.TerminateProcess(h, 0)
		_ = syscall.CloseHandle(h)
	})
	return h
}

// 引擎串行完成第一帧后保留的独立进程，不得被第二帧的取消误杀。
// 等到新进程已创建且取到真实句柄再取消，不依赖 pwsh 启动耗时。
func TestPwshCancelOnlyCurrentDescendants(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	start := fmt.Sprintf(`$info = [Diagnostics.ProcessStartInfo]::new(%s, '-test.run=^TestPwshJobHelper$ -- hold')
$info.UseShellExecute = $false
$info.CreateNoWindow = $true
$info.RedirectStandardInput = $true
$info.RedirectStandardOutput = $true
$info.RedirectStandardError = $true
$child = [Diagnostics.Process]::Start($info)
`, quote(exe))
	c := startConn(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	output, err := c.Run(ctx, start+"$child.Id")
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.ParseUint(strings.TrimSpace(output), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	old := holdHandle(t, uint32(pid))
	path := filepath.Join(t.TempDir(), "child.pid")
	done := make(chan error, 1)
	go func() {
		_, err := c.Run(ctx, start+"[IO.File]::WriteAllText("+quote(path)+", [string]$child.Id); Start-Sleep -Seconds 30")
		done <- err
	}()
	var current syscall.Handle
	for current == 0 {
		select {
		case err := <-done:
			t.Fatalf("取消前提前返回: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(20 * time.Millisecond):
			data, err := os.ReadFile(path)
			if err != nil || len(data) == 0 {
				continue
			}
			pid, err := strconv.ParseUint(string(data), 10, 32)
			if err != nil {
				t.Fatal(err)
			}
			current = holdHandle(t, uint32(pid))
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || !c.Dead() {
			t.Fatalf("取消后引擎未失效: %v", err)
		}
		if status, e := syscall.WaitForSingleObject(old, 0); e != nil || status != uint32(syscall.WAIT_TIMEOUT) {
			t.Fatalf("之前成功帧的进程被误杀: %v %v", status, e)
		}
		if errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
			t.Skipf("宿主限制 Job: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("取消后未及时返回")
	}
	if status, err := syscall.WaitForSingleObject(current, 3000); err != nil || status != syscall.WAIT_OBJECT_0 {
		t.Fatalf("当前帧的后代仍在运行: %v %v", status, err)
	}
}
