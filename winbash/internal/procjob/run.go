// Package procjob 管理单条外部命令的取消。命令正常退出不代表其后代也应退出。
package procjob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"sync"
	"time"
)

type processJob interface {
	assign(*os.Process) error
	terminate() error
	close() error
}

// outputDrainBudget limits how long cancellation waits for output copies after
// the managed process tree was asked to terminate. A descendant can hold an
// inherited pipe open; normal successful commands keep the old lossless drain.
const outputDrainBudget = 300 * time.Millisecond

// managedOutput gives the child one end of a private pipe while a copy
// goroutine drains the read end into dst. Closing the read end on cancellation
// unblocks the copy even when a descendant still owns the write end.
type managedOutput struct {
	dst       io.Writer
	readFile  *os.File
	writeFile *os.File
	done      chan error
}

func newManagedOutput(dst io.Writer) (*managedOutput, error) {
	readFile, writeFile, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	return &managedOutput{
		dst:       dst,
		readFile:  readFile,
		writeFile: writeFile,
		done:      make(chan error, 1),
	}, nil
}

func (o *managedOutput) start() {
	go func() {
		_, err := io.Copy(o.dst, o.readFile)
		_ = o.readFile.Close()
		o.done <- err
	}()
}

func (o *managedOutput) closeRead() {
	_ = o.readFile.Close()
	if c, ok := o.dst.(io.Closer); ok {
		_ = c.Close()
	}
}

func (o *managedOutput) wait() error { return <-o.done }

// serialWriter keeps os/exec's guarantee that stdout and stderr writes are
// serialized when both streams target the same comparable writer.
type serialWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (w *serialWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(p)
}

func (w *serialWriter) Close() error {
	if c, ok := w.w.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

func sameWriter(a, b io.Writer) bool {
	if a == nil || b == nil {
		return false
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return reflect.ValueOf(a).Interface() == reflect.ValueOf(b).Interface()
}

func prepareOutputs(cmd *exec.Cmd) ([]*managedOutput, error) {
	var shared *serialWriter
	if cmd.Stdout != nil && sameWriter(cmd.Stdout, cmd.Stderr) {
		shared = &serialWriter{w: cmd.Stdout}
	}
	makeOne := func(dst io.Writer) (*managedOutput, error) {
		if dst == nil {
			return nil, nil
		}
		if _, ok := dst.(*os.File); ok {
			return nil, nil
		}
		if shared != nil && sameWriter(dst, shared.w) {
			dst = shared
		}
		return newManagedOutput(dst)
	}

	var outputs []*managedOutput
	stdout, err := makeOne(cmd.Stdout)
	if err != nil {
		return nil, err
	}
	if stdout != nil {
		cmd.Stdout = stdout.writeFile
		outputs = append(outputs, stdout)
	}
	stderr, err := makeOne(cmd.Stderr)
	if err != nil {
		closePreparedOutputs(outputs)
		return nil, err
	}
	if stderr != nil {
		cmd.Stderr = stderr.writeFile
		outputs = append(outputs, stderr)
	}
	return outputs, nil
}

func closePreparedOutputs(outputs []*managedOutput) {
	for _, o := range outputs {
		_ = o.readFile.Close()
		_ = o.writeFile.Close()
	}
}

func waitOutputs(outputs []*managedOutput) error {
	var first error
	for _, o := range outputs {
		if err := o.wait(); first == nil && err != nil {
			first = err
		}
	}
	return first
}

func waitOutputsAfterCancel(outputs []*managedOutput) error {
	if len(outputs) == 0 {
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- waitOutputs(outputs) }()
	return waitOutputsAfterCancelDone(outputs, done)
}

// waitOutputsAfterCancelDone waits for the single existing output waiter.
// Starting a second waiter on the same managedOutput.done channel loses a
// notification to the abandoned goroutine and hangs cancellation forever.
func waitOutputsAfterCancelDone(outputs []*managedOutput, done <-chan error) error {
	timer := time.NewTimer(outputDrainBudget)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		for _, o := range outputs {
			o.closeRead()
		}
		err := <-done
		timeoutErr := fmt.Errorf("取消后输出管道超过 %s 未收尾,已关闭读端", outputDrainBudget)
		if err == nil {
			return timeoutErr
		}
		return errors.Join(timeoutErr, err)
	}
}

func joinErr(a, b error) error {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return errors.Join(a, b)
}

// run 接收由 exec.CommandContext(ctx, ...) 新建的命令。第二个返回值仅报告取消时
// 无法回收整棵树或输出未收尾的原因，不覆盖原来的退出码，也不污染成功命令的 stderr。
func run(ctx context.Context, cmd *exec.Cmd, create func() (processJob, error)) (error, error) {
	if ctx.Done() == nil {
		return cmd.Run(), nil
	}
	j, setupErr := create()
	if j != nil {
		defer j.close()
	}

	outputs, err := prepareOutputs(cmd)
	if err != nil {
		return err, nil
	}

	// 保留 Start 的上下文预检，但不能让默认 Cancel 在加入 Job 前先杀掉包装进程。
	// 独立于 Cmd 的取消回调还要覆盖「根进程已退出、Wait 仍在等后代关闭输出管道」。
	cmd.Cancel = nil
	if err := cmd.Start(); err != nil {
		closePreparedOutputs(outputs)
		return err, nil
	}
	for _, o := range outputs {
		// The child inherited its copy directly. Close our copy now; os/exec
		// does not own this handle and would keep the pipe open otherwise.
		_ = o.writeFile.Close()
		o.start()
	}
	if setupErr == nil {
		setupErr = j.assign(cmd.Process)
	}
	done := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		err := setupErr
		if err == nil {
			err = j.terminate()
		}
		if err != nil {
			// 例如宿主 Job 禁止嵌套。只退回原来针对这个进程句柄的 Kill，绝不重启命令。
			if e := cmd.Process.Kill(); e != nil && !errors.Is(e, os.ErrProcessDone) {
				err = errors.Join(err, fmt.Errorf("直接终止子进程也失败: %w", e))
			}
		}
		done <- err
	})
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	select {
	case waitErr := <-waitDone:
		if len(outputs) == 0 {
			if stop() {
				return waitErr, nil
			}
			cleanupErr := <-done
			if ctxErr := ctx.Err(); ctxErr != nil {
				ret := ctxErr
				if waitErr != nil {
					ret = errors.Join(ctxErr, waitErr)
				}
				return ret, cleanupErr
			}
			return waitErr, cleanupErr
		}
		outDone := make(chan error, 1)
		go func() { outDone <- waitOutputs(outputs) }()
		select {
		case outErr := <-outDone:
			if waitErr == nil && outErr != nil {
				waitErr = outErr
			}
			if stop() {
				return waitErr, nil
			}
			cleanupErr := <-done
			if ctxErr := ctx.Err(); ctxErr != nil {
				ret := ctxErr
				if waitErr != nil {
					ret = errors.Join(ctxErr, waitErr)
				}
				return ret, cleanupErr
			}
			return waitErr, cleanupErr
		case <-ctx.Done():
			cleanupErr := <-done
			drainErr := waitOutputsAfterCancelDone(outputs, outDone)
			ret := ctx.Err()
			if waitErr != nil {
				ret = errors.Join(ret, waitErr)
			}
			return ret, joinErr(cleanupErr, drainErr)
		}
	case <-ctx.Done():
		cleanupErr := <-done
		waitErr := <-waitDone
		drainErr := waitOutputsAfterCancel(outputs)
		ret := ctx.Err()
		if waitErr != nil {
			ret = errors.Join(ret, waitErr)
		}
		return ret, joinErr(cleanupErr, drainErr)
	}
}
