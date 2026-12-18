package procjob

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 被测进程先等 stdin 的放行字节，明确区分加入 Job 后的继承与 Start 到分配间的窗口。
type observedJob struct {
	processJob
	assigned chan error
}

func (j observedJob) assign(p *os.Process) error {
	err := j.processJob.assign(p)
	j.assigned <- err
	return err
}

func TestExternalCommandJob(t *testing.T) {
	// wrapper: 父子都还在运行；orphan: 父已退出、子仍持有输出管道；normal: 独立子进程。
	for _, mode := range []string{"wrapper", "orphan", "normal"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := fixture(ctx, mode)
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			cmd.Stdin = r
			output, out := io.Pipe()
			defer output.Close()
			cmd.Stdout = out
			original, err := newJob()
			if err != nil {
				t.Fatal(err)
			}
			job := observedJob{original, make(chan error, 1)}
			done := make(chan error, 1)
			go func() {
				waitErr, diag := run(ctx, cmd, func() (processJob, error) { return job, nil })
				_ = out.Close()
				done <- errors.Join(waitErr, diag)
			}()
			select {
			case err := <-job.assigned:
				if errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
					t.Skipf("宿主拒绝分配 Job: %v", err)
				}
				if err != nil {
					t.Fatal(err)
				}
			case err := <-done:
				t.Fatalf("尚未分配 Job 就退出: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			root, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.CloseHandle(root)
			if _, err := w.Write([]byte{1}); err != nil {
				t.Fatal(err)
			}
			var pid uint32
			if _, err := fmt.Fscanln(output, &pid); err != nil {
				t.Fatal(err)
			}
			child, err := syscall.OpenProcess(syscall.SYNCHRONIZE|syscall.PROCESS_TERMINATE, false, pid)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.CloseHandle(child)
			defer syscall.TerminateProcess(child, 0) // 只清理本用例自己的有界测试进程。
			if mode != "wrapper" {
				if status, err := syscall.WaitForSingleObject(root, 5000); err != nil || status != syscall.WAIT_OBJECT_0 {
					t.Fatalf("包装进程未如期退出: %v, %v", status, err)
				}
			}
			if mode != "normal" {
				cancel()
			}
			select {
			case err := <-done:
				if (err == nil) != (mode == "normal") {
					t.Fatalf("Wait: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Wait 未返回，后代可能仍持有输出管道")
			}
			if mode == "normal" {
				if status, err := syscall.WaitForSingleObject(child, 0); err != nil || status != uint32(syscall.WAIT_TIMEOUT) {
					t.Fatalf("正常退出误杀了后代: %v, %v", status, err)
				}
			} else if status, err := syscall.WaitForSingleObject(child, 3000); err != nil || status != syscall.WAIT_OBJECT_0 {
				t.Fatalf("取消后后代仍在运行: %v, %v", status, err)
			}
		})
	}
}

// TestControlledProcessInheritsCurrentJob 不依赖 PowerShell 渠道：用本测试程序
// 作为受控子进程，直接断言当前 Job 的继承、终止以及 Job 外旧进程不被波及。
func TestControlledProcessInheritsCurrentJob(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	old := fixture(ctx, "hold")
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	oldHandle, err := syscall.OpenProcess(syscall.SYNCHRONIZE|syscall.PROCESS_QUERY_INFORMATION|syscall.PROCESS_TERMINATE, false, uint32(old.Process.Pid))
	if err != nil {
		_ = old.Process.Kill()
		_ = old.Wait()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.TerminateProcess(oldHandle, 0)
		_ = syscall.CloseHandle(oldHandle)
		_ = old.Wait()
	})

	cmd := fixture(ctx, "wrapper")
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer inR.Close()
	defer inW.Close()
	cmd.Stdin = inR
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	job, err := newWindowsJob()
	if err != nil {
		t.Skipf("job-acceptance: host=%s/%s go=%s available=false degradation=%q", runtime.GOOS, runtime.GOARCH, runtime.Version(), err.Error())
	}
	defer job.close()
	if err := job.assign(cmd.Process); err != nil {
		if errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
			t.Skipf("job-acceptance: host=%s/%s go=%s available=false degradation=%q", runtime.GOOS, runtime.GOARCH, runtime.Version(), err.Error())
		}
		t.Fatalf("把受控进程加入当前 Job 失败: %v", err)
	}
	var rootInJob bool
	var rootErr error
	if err := cmd.Process.WithHandle(func(h uintptr) {
		rootInJob, rootErr = job.contains(h)
	}); err != nil {
		t.Fatal(err)
	}
	if rootErr != nil || !rootInJob {
		t.Fatalf("受控根进程应在当前 Job 内: in=%v err=%v", rootInJob, rootErr)
	}

	if _, err := inW.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("读取受控子进程 pid 失败: %v (stderr=%q)", err, stderr.String())
	}
	pid, err := strconv.ParseUint(strings.TrimSpace(line), 10, 32)
	if err != nil {
		t.Fatalf("受控子进程 pid 不合法 %q: %v", line, err)
	}
	childHandle, err := syscall.OpenProcess(syscall.SYNCHRONIZE|syscall.PROCESS_QUERY_INFORMATION|syscall.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.TerminateProcess(childHandle, 0)
		_ = syscall.CloseHandle(childHandle)
	})
	var childInJob bool
	var childErr error
	childInJob, childErr = job.contains(uintptr(childHandle))
	if childErr != nil || !childInJob {
		t.Fatalf("受控后代应在当前可继承 Job 内: in=%v err=%v", childInJob, childErr)
	}
	if status, err := syscall.WaitForSingleObject(childHandle, 0); err != nil || status != uint32(syscall.WAIT_TIMEOUT) {
		t.Fatalf("终止 Job 前受控后代应仍在运行: status=%v err=%v", status, err)
	}

	if err := job.terminate(); err != nil {
		t.Fatalf("终止当前 Job 失败: %v", err)
	}
	if status, err := syscall.WaitForSingleObject(childHandle, 3000); err != nil || status != syscall.WAIT_OBJECT_0 {
		t.Fatalf("终止 Job 后受控后代仍在运行: status=%v err=%v", status, err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	waited = true
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("终止 Job 后受控根进程未退出")
	}
	if status, err := syscall.WaitForSingleObject(oldHandle, 0); err != nil || status != uint32(syscall.WAIT_TIMEOUT) {
		t.Fatalf("Job 外的旧进程被误杀: status=%v err=%v", status, err)
	}
	t.Logf("job-acceptance: host=%s/%s go=%s probe=controlled-process channel=direct available=true inherited=true old-process-preserved=true degradation=%q",
		runtime.GOOS, runtime.GOARCH, runtime.Version(), "none")
}
