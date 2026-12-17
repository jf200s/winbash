package procjob

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

// 沿用项目「唯一直接依赖 mvdan/sh」的约束，用系统调用管理 Job。
var (
	kernel32     = syscall.NewLazyDLL("kernel32.dll")
	createJob    = kernel32.NewProc("CreateJobObjectW")
	assignJob    = kernel32.NewProc("AssignProcessToJobObject")
	terminateJob = kernel32.NewProc("TerminateJobObject")
	queryJob     = kernel32.NewProc("QueryInformationJobObject")
	inJob        = kernel32.NewProc("IsProcessInJob")
)

// Run 仅用于 ③ 层执行的外部命令；不包裹 daemon、常驻引擎或 --detach 的启动器。
func Run(ctx context.Context, cmd *exec.Cmd) (error, error) {
	return run(ctx, cmd, newJob)
}

type windowsJob syscall.Handle

func newJob() (processJob, error) { return newWindowsJob() }

func newWindowsJob() (residentJob, error) {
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

// Prepare 必须在每次发送执行帧之前调用。宿主不允许嵌套时，调用方可照常发帧，
// 但取消只能终止引擎进程，不能沿用前一次的 Job。
func (r *Resident) Prepare(p *os.Process) error {
	return r.prepare(p, newWindowsJob)
}

func (j windowsJob) contains(processHandle uintptr) (bool, error) {
	var member int32 // Win32 BOOL
	if ok, _, err := inJob.Call(processHandle, uintptr(j), uintptr(unsafe.Pointer(&member))); ok == 0 {
		return false, fmt.Errorf("查询 Job 成员: %w", err)
	}
	return member != 0, nil
}

func (j windowsJob) alone(p *os.Process) (bool, error) {
	const jobObjectBasicAccountingInformation = 1
	// JOBOBJECT_BASIC_ACCOUNTING_INFORMATION (winnt.h)
	var info struct {
		totalUserTime, totalKernelTime, thisPeriodUserTime, thisPeriodKernelTime int64
		pageFaults, totalProcesses, activeProcesses, terminatedProcesses         uint32
	}
	if ok, _, err := queryJob.Call(uintptr(j), jobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), 0); ok == 0 {
		return false, fmt.Errorf("查询 Job: %w", err)
	}
	if info.activeProcesses != 1 {
		return false, nil
	}
	// 只剩一个时还要确认它确实是引擎，而不是引擎意外退出后留下的旧进程。
	var waitErr error
	if err := p.WithHandle(func(h uintptr) {
		var status uint32
		status, waitErr = syscall.WaitForSingleObject(syscall.Handle(h), 0)
		if waitErr == nil && status != uint32(syscall.WAIT_TIMEOUT) {
			waitErr = os.ErrProcessDone
		}
	}); err != nil {
		return false, err
	}
	return waitErr == nil, waitErr
}
