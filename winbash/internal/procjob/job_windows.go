package procjob

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// 沿用项目「唯一直接依赖 mvdan/sh」的约束，三个 Job API 只传整数和句柄。
var (
	kernel32     = syscall.NewLazyDLL("kernel32.dll")
	createJob    = kernel32.NewProc("CreateJobObjectW")
	assignJob    = kernel32.NewProc("AssignProcessToJobObject")
	terminateJob = kernel32.NewProc("TerminateJobObject")
)

// Run 仅用于 ③ 层执行的外部命令；不包裹 daemon、常驻引擎或 --detach 的启动器。
func Run(ctx context.Context, cmd *exec.Cmd) (error, error) {
	return run(ctx, cmd, newJob)
}

type windowsJob syscall.Handle

func newJob() (processJob, error) {
	// 不设 KILL_ON_JOB_CLOSE：正常结束只释放句柄，不能误杀有意独立存活的后代。
	h, _, err := createJob.Call(0, 0)
	if h == 0 {
		return nil, fmt.Errorf("创建 Job: %w", err)
	}
	return windowsJob(h), nil
}

func (j windowsJob) assign(p *os.Process) error {
	// 用 os/exec 已持有的句柄，不按 PID 重查。Start 与分配之间先派生的后代不在
	// 这个 Job 内；Go 的 SysProcAttr 暂不能在创建时传 PROC_THREAD_ATTRIBUTE_JOB_LIST。
	var assignErr error
	if err := p.WithHandle(func(h uintptr) {
		if ok, _, err := assignJob.Call(uintptr(j), h); ok == 0 {
			assignErr = fmt.Errorf("加入 Job: %w", err)
		}
	}); err != nil {
		return fmt.Errorf("取得进程句柄: %w", err)
	}
	return assignErr
}

func (j windowsJob) terminate() error {
	if ok, _, err := terminateJob.Call(uintptr(j), 1); ok == 0 {
		return fmt.Errorf("终止 Job: %w", err)
	}
	return nil
}

func (j windowsJob) close() error { return syscall.CloseHandle(syscall.Handle(j)) }
