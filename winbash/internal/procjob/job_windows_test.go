package procjob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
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
