package client

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// Windows 上，上一位持锁者刚删除锁文件但仍有句柄未关闭时，CREATE_NEW
// 可能短暂返回拒绝访问；共享模式冲突也可能转瞬消失。只重试这两种错误，
// 最多退避 7 次（请求睡眠 2+5+10+4×20=97ms，实际调度可能更久），
// 仍受原等待截止时间约束，不能让真实权限错误等满 20 秒。
// 每次都要独占创建；绝不因拒绝访问就判定锁已存在、删除陈锁或无锁启动。
func openStartLock(path string, deadline time.Time, openFile func(string, int, os.FileMode) (*os.File, error)) (*os.File, error) {
	const sharingViolation = syscall.Errno(32) // ERROR_SHARING_VIOLATION
	const maxRetries = 7
	var backoff startupBackoff
	for i := 0; ; i++ {
		f, err := openFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil || i == maxRetries {
			return f, err
		}
		if !errors.Is(err, syscall.ERROR_ACCESS_DENIED) && !errors.Is(err, sharingViolation) {
			return f, err
		}
		delay := backoff.next()
		if time.Until(deadline) <= delay {
			return nil, err
		}
		pollSleep(delay)
		if !time.Now().Before(deadline) {
			return nil, err
		}
	}
}
