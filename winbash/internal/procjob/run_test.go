package procjob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// 只启动本测试程序的有界短任务；即使测试异常退出也会自行结束。
func TestJobFixture(t *testing.T) {
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "--" {
		return
	}
	switch os.Args[len(os.Args)-1] {
	case "exit":
		_, _ = io.Copy(os.Stdout, os.Stdin)
		fmt.Fprint(os.Stderr, "notice")
		os.Exit(7)
	case "ready":
		fmt.Fprintln(os.Stdout, "ready")
		time.Sleep(15 * time.Second)
		os.Exit(0)
	case "hold":
		time.Sleep(15 * time.Second)
		os.Exit(0)
	case "wrapper", "orphan", "normal":
		// 测试阶段握手：等父进程把本进程加入 Job 后才派生子进程。
		if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
			os.Exit(2)
		}
		mode := os.Args[len(os.Args)-1]
		child := fixture(context.Background(), "hold")
		if mode != "normal" {
			child.Stdout = os.Stdout
		}
		if err := child.Start(); err != nil {
			os.Exit(3)
		}
		fmt.Fprintln(os.Stdout, child.Process.Pid)
		if mode == "wrapper" {
			_ = child.Wait()
		}
		os.Exit(0)
	}
}

func fixture(ctx context.Context, mode string) *exec.Cmd {
	return exec.CommandContext(ctx, os.Args[0], "-test.run=^TestJobFixture$", "--", mode)
}

type notifyWriter struct{ ready chan struct{} }

func (w notifyWriter) Write(p []byte) (int, error) {
	select {
	case <-w.ready:
	default:
		close(w.ready)
	}
	return len(p), nil
}

type testJob struct {
	assigned                chan struct{}
	assignErr, terminateErr error
	p                       *os.Process
	terminated, closed      bool
}

func (j *testJob) assign(p *os.Process) error { j.p = p; close(j.assigned); return j.assignErr }
func (j *testJob) terminate() error {
	j.terminated = true
	if j.terminateErr != nil {
		return j.terminateErr
	}
	return j.p.Kill()
}
func (j *testJob) close() error { j.closed = true; return nil }

func TestRunPreservesExitAndStreams(t *testing.T) {
	for _, denied := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		j := &testJob{assigned: make(chan struct{})}
		if denied {
			j.assignErr = os.ErrPermission
		}
		cmd := fixture(ctx, "exit")
		var stdout, stderr bytes.Buffer
		cmd.Stdin = bytes.NewBufferString("input")
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err, diag := run(ctx, cmd, func() (processJob, error) { return j, nil })
		cancel() // 正常完成后不再触发终止。
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 7 || diag != nil || stdout.String() != "input" || stderr.String() != "notice" || j.terminated || !j.closed {
			t.Fatalf("denied=%t: err=%v diag=%v stdout=%q stderr=%q job=%+v", denied, err, diag, stdout.String(), stderr.String(), j)
		}
	}
}

func TestRunCancelsAndFallsBack(t *testing.T) {
	for _, mode := range []string{"ok", "create", "assign", "terminate"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			j := &testJob{assigned: make(chan struct{})}
			switch mode {
			case "assign":
				j.assignErr = os.ErrPermission
			case "terminate":
				j.terminateErr = os.ErrPermission
			}
			cmd := fixture(ctx, "hold")
			if mode == "create" {
				cmd = fixture(ctx, "ready")
				cmd.Stdout = notifyWriter{j.assigned}
			}
			go func() {
				select {
				case <-j.assigned:
					cancel()
				case <-ctx.Done():
				}
			}()
			err, diag := run(ctx, cmd, func() (processJob, error) {
				if mode == "create" {
					return nil, os.ErrPermission
				}
				return j, nil
			})
			if err == nil || j.closed != (mode != "create") || j.terminated != (mode == "terminate" || mode == "ok") || errors.Is(diag, os.ErrPermission) != (mode != "ok") {
				t.Fatalf("err=%v diag=%v job=%+v", err, diag, j)
			}
		})
	}
}

func TestRunPreservesLargeOutput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	j := &testJob{assigned: make(chan struct{})}
	cmd := fixture(ctx, "exit")
	input := bytes.Repeat([]byte("x"), 1<<20)
	cmd.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err, diag := run(ctx, cmd, func() (processJob, error) { return j, nil })
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 7 || diag != nil {
		t.Fatalf("err=%v diag=%v", err, diag)
	}
	if !bytes.Equal(stdout.Bytes(), input) || stderr.String() != "notice" {
		t.Fatalf("large output truncated: stdout=%d want=%d stderr=%q", stdout.Len(), len(input), stderr.String())
	}
}

func TestRunCancellationBoundsOrphanedOutputDrain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	j := &testJob{assigned: make(chan struct{})}
	cmd := fixture(ctx, "orphan")
	in, inWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	defer inWrite.Close()
	cmd.Stdin = in
	outRead, outWrite := io.Pipe()
	defer outRead.Close()
	defer outWrite.Close()
	cmd.Stdout = outWrite

	type result struct {
		err  error
		diag error
	}
	done := make(chan result, 1)
	go func() {
		waitErr, diag := run(ctx, cmd, func() (processJob, error) { return j, nil })
		done <- result{waitErr, diag}
	}()
	select {
	case <-j.assigned:
	case <-time.After(2 * time.Second):
		t.Fatal("command was not assigned to the test job")
	}
	if _, err := inWrite.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	var childPID int
	if _, err := fmt.Fscanln(outRead, &childPID); err != nil {
		t.Fatal(err)
	}
	child := findProcessByPID(childPID)
	defer func() {
		if child != nil {
			_ = child.Kill()
			_, _ = child.Wait()
		}
	}()

	started := time.Now()
	cancel()
	select {
	case got := <-done:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("cancellation error = %v, want context.Canceled (diag=%v)", got.err, got.diag)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("cancellation waited for orphaned output: %v", elapsed)
		}
		if got.diag == nil || !strings.Contains(got.diag.Error(), "未收尾") {
			t.Fatalf("diag=%v; want bounded output drain diagnostic", got.diag)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation blocked on an orphaned output pipe")
	}
}

func findProcessByPID(pid int) *os.Process {
	if pid <= 0 {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	return p
}

func TestRunCancellationErrorMatchesContext(t *testing.T) {
	for _, tc := range []struct {
		name    string
		makeCtx func() (context.Context, context.CancelFunc)
		want    error
	}{
		{
			name: "canceled",
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.WithCancel(context.Background())
			},
			want: context.Canceled,
		},
		{
			name: "deadline",
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 200*time.Millisecond)
			},
			want: context.DeadlineExceeded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.makeCtx()
			defer cancel()
			j := &testJob{assigned: make(chan struct{})}
			cmd := fixture(ctx, "hold")
			go func() {
				select {
				case <-j.assigned:
					if tc.want == context.Canceled {
						cancel()
					}
				case <-ctx.Done():
				}
			}()
			err, diag := run(ctx, cmd, func() (processJob, error) { return j, nil })
			if !errors.Is(err, tc.want) {
				t.Fatalf("err=%v; errors.Is(%v) = false", err, tc.want)
			}
			if diag != nil {
				t.Fatalf("diag=%v, want nil", diag)
			}
		})
	}
}

func TestStartFailureReleasesJob(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	j := &testJob{assigned: make(chan struct{})}
	err, diag := run(ctx, fixture(ctx, "hold"), func() (processJob, error) { return j, nil })
	if !errors.Is(err, context.Canceled) || diag != nil || !j.closed || j.p != nil || j.terminated {
		t.Fatalf("err=%v diag=%v job=%+v", err, diag, j)
	}
}
