package client

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"syscall"
)

const startLockParentEnv = "WINBASH_INTERNAL_START_LOCK_PARENT"

// LockForServe 在 Serve 打开端口文件前串行化发布。自动拉起时 client 正在
// 持锁等这个子进程写端点，不能再向自己抢锁，也不能代替父进程放锁。
func LockForServe(endpoint string) (func(), error) {
	if marker := os.Getenv(startLockParentEnv); marker != "" {
		if err := os.Unsetenv(startLockParentEnv); err != nil {
			return nil, err
		}
		b, err := os.ReadFile(startLockPath(endpoint))
		pid, _, ok := parseStartLock(b)
		if err == nil && ok && pid > 0 && marker == strconv.FormatInt(pid, 10) && pid == int64(os.Getppid()) {
			// 仍要确认该端点无人监听。环境标记和锁内容都不是鉴权凭据。
			if _, err := vacantEndpoint(endpoint); err != nil {
				return nil, err
			}
			return func() {}, nil
		}
	}

	dead, err := vacantEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	release, up, err := acquireStartLockExcept(endpoint, dead)
	if err != nil {
		return nil, err
	}
	if up {
		return nil, fmt.Errorf("其它进程已发布端点，拒绝重复启动 daemon")
	}
	// 从第一次检查到抢到锁之间，另一个启动者可能已发布端点并放锁。
	if _, err := vacantEndpoint(endpoint); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// vacantEndpoint 返回可接管的旧地址。只探测本机监听，不发送 token、脚本或
// 管理请求；端口已被其它程序重用时也保守拒绝，不能凭一次超时覆盖活端点。
func vacantEndpoint(endpoint string) (string, error) {
	info, err := readEndpoint(endpoint)
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) && !os.IsNotExist(err) {
			return "", err
		}
		return "", nil // 端点不存在，或上次初始化在写入地址前中断
	}
	addr, err := netip.ParseAddrPort(info.addr)
	if err != nil || !addr.Addr().IsLoopback() {
		return "", fmt.Errorf("不是有效的本机监听地址，拒绝覆盖端点")
	}
	conn, err := net.DialTimeout("tcp", info.addr, probeTimeout)
	if err == nil {
		_ = conn.Close()
		return "", fmt.Errorf("端点已有监听，拒绝重复启动 daemon；请先用 --status 查看")
	}
	const wsaeconnrefused = syscall.Errno(10061)
	if errors.Is(err, wsaeconnrefused) || errors.Is(err, syscall.ECONNREFUSED) {
		return info.addr, nil
	}
	return "", fmt.Errorf("不能确认原监听已退出，拒绝覆盖端点: %w", err)
}
