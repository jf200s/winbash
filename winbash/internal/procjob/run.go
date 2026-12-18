// Package procjob 管理单条外部命令的取消。命令正常退出不代表其后代也应退出。
package procjob

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
)

type processJob interface {
	assign(*os.Process) error
	terminate() error
	close() error
}

// run 接收由 exec.CommandContext(ctx, ...) 新建的命令。第二个返回值仅报告取消时
// 无法回收整棵树的原因，不覆盖原来的退出码，也不污染成功命令的 stderr。
func run(ctx context.Context, cmd *exec.Cmd, create func() (processJob, error)) (error, error) {
	if ctx.Done() == nil {
		return cmd.Run(), nil
	}
	j, setupErr := create()
	if j != nil {
		defer j.close()
	}

	// 保留 Start 的上下文预检，但不能让默认 Cancel 在加入 Job 前先杀掉包装进程。
	// 独立于 Cmd 的取消回调还要覆盖「根进程已退出、Wait 仍在等后代关闭输出管道」。
	cmd.Cancel = nil
	if err := cmd.Start(); err != nil {
		return err, nil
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
	err := cmd.Wait()
	if stop() {
		return err, nil
	}
	// 回调已经开始：先等它归还 Job 的使用权，再由 defer 关闭句柄。
	cleanupErr := <-done
	if ctxErr := ctx.Err(); ctxErr != nil {
		// 被取消/超时终止的进程通常以 *exec.ExitError(exit 1) 结束;保留它
		// 作为诊断信息,同时让 errors.Is 能识别 context.Canceled /
		// context.DeadlineExceeded,上层才能区分主动取消与命令自身退 1。
		if err != nil {
			return errors.Join(ctxErr, err), cleanupErr
		}
		return ctxErr, cleanupErr
	}
	return err, cleanupErr
}
