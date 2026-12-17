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
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE|syscall.PROCESS_QUERY_INFORMATION|syscall.PROCESS_TERMINATE, false, pid)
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
	// 另持句柄：取消会在后台 Wait 并释放 cmd.Process，Dead 本身不能证明引擎真的退出。
	engine, err := syscall.OpenProcess(syscall.SYNCHRONIZE|syscall.PROCESS_QUERY_INFORMATION, false, uint32(c.Pid()))
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(engine)
	// 启动时的 ping 不应预占第一层 Job；本测试只有两个执行帧。
	if _, err := c.job.Contains(uintptr(engine)); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("握手后不应有已启用的执行 Job: %v", err)
	}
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
	// 本机同一引擎、同一启动方式的继承对照；旧句柄必须在切到内层前查。
	firstInherited, err := c.job.Contains(uintptr(old))
	if err != nil && !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "child.pid")
	done := make(chan error, 1)
	go func() {
		// 同目录重命名后才读取，避免拿到只写了一部分的 PID。
		_, err := c.Run(ctx, start+"[IO.File]::WriteAllText("+quote(path+".tmp")+", [string]$child.Id); "+
			"[IO.File]::Move("+quote(path+".tmp")+", "+quote(path)+"); Start-Sleep -Seconds 30")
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
	// 不能用 pwsh 的安装路径，或“是否属于任意 Job”推断本次继承情况。
	// 必须在取消前查询：取消后句柄会关闭，该 Job 也可能已不存在。
	armed, err := c.job.Contains(uintptr(engine))
	if err != nil && !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}
	if err == nil && !armed {
		t.Fatal("当前 Job 未包含引擎")
	}
	var inherited bool
	if armed {
		if in, err := c.job.Contains(uintptr(old)); err != nil || in {
			t.Fatalf("上一帧不应在本次取消范围: %v, %v", in, err)
		}
		inherited, err = c.job.Contains(uintptr(current))
		if err != nil {
			t.Fatal(err)
		}
		if firstInherited && !inherited {
			t.Error("首帧后代继承了 Job，第二帧后代却不在已启用的 Job 中")
		}
	}
	t.Logf("pwsh=%s, 首帧后代继承=%v, 本帧 Job 包含引擎=%v, 包含当前后代=%v",
		c.cmd.Path, firstInherited, armed, inherited)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || !c.Dead() {
			t.Fatalf("取消后引擎未失效: %v", err)
		}
		if !armed {
			if !errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
				t.Fatalf("没有当前 Job 且非宿主拒绝分配: %v", err)
			}
			t.Logf("宿主拒绝分配 Job，验证直接终止引擎: %v", err)
		} else if !strings.Contains(err.Error(), "未继承当前 Job") {
			t.Fatalf("终止 Job 失败或未说明回收边界: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("取消后未及时返回")
	}
	if status, err := syscall.WaitForSingleObject(engine, 3000); err != nil || status != syscall.WAIT_OBJECT_0 {
		t.Fatalf("取消后引擎仍在运行: %v %v", status, err)
	}
	if status, err := syscall.WaitForSingleObject(old, 0); err != nil || status != uint32(syscall.WAIT_TIMEOUT) {
		t.Fatalf("之前成功帧的进程被误杀: %v %v", status, err)
	}
	// 未继承时，后代可能存活，也可能因宿主策略退出；由 holdHandle 用原句柄清理。
	if inherited {
		if status, err := syscall.WaitForSingleObject(current, 3000); err != nil || status != syscall.WAIT_OBJECT_0 {
			t.Fatalf("当前 Job 内的后代仍在运行: %v %v", status, err)
		}
	}
}
