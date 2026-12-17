package client

import (
	"os"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestOpenStartLock(t *testing.T) {
	const path = "bench.port.lock"
	openErr := func(errno syscall.Errno) error {
		return &os.PathError{Op: "open", Path: path, Err: errno}
	}
	denied := openErr(syscall.ERROR_ACCESS_DENIED)
	sharing := openErr(32) // ERROR_SHARING_VIOLATION
	exists := openErr(syscall.ERROR_FILE_EXISTS)
	missing := openErr(syscall.ERROR_PATH_NOT_FOUND)
	ms := time.Millisecond
	for _, tc := range []struct {
		name    string
		budget  time.Duration
		results []error // 每次独占创建的结果；如果又重试则测试失败。
		elapsed time.Duration
	}{
		{"直接成功", startupBudget, []error{nil}, 0},
		{"删锁与抢锁交错", startupBudget, []error{denied, sharing, nil}, 7 * ms},
		{"别人先拿到锁", startupBudget, []error{denied, exists}, 2 * ms},
		{"已有锁不重试", startupBudget, []error{exists}, 0},
		{"路径错误立即返回", startupBudget, []error{missing}, 0},
		{"超过首轮退避后恢复", startupBudget, []error{denied, denied, denied, denied, sharing, nil}, 57 * ms},
		{"持续拒绝保留原错", startupBudget, []error{denied, denied, denied, denied, denied, denied, denied, denied}, 97 * ms},
		{"不重置锁等待预算", 6 * ms, []error{sharing, denied}, 2 * ms},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				calls := 0
				file := &os.File{}
				f, err := openStartLock(path, start.Add(tc.budget), func(p string, flags int, mode os.FileMode) (*os.File, error) {
					if p != path || flags != os.O_CREATE|os.O_EXCL|os.O_WRONLY || mode != 0o600 {
						t.Fatalf("非预期的建锁参数: %q %#x %o", p, flags, mode)
					}
					if calls >= len(tc.results) {
						t.Fatal("不应再重试")
					}
					result := tc.results[calls]
					calls++
					if result != nil {
						return nil, result
					}
					return file, nil
				})
				want := tc.results[len(tc.results)-1]
				if err != want || (want == nil && f != file) || (want != nil && f != nil) {
					t.Fatalf("返回文件或错误不符: f=%p err=%v, 期望错误 %v", f, err, want)
				}
				if calls != len(tc.results) || time.Since(start) != tc.elapsed {
					t.Fatalf("尝试 %d 次, 退避 %v; 期望 %d 次, %v", calls, time.Since(start), len(tc.results), tc.elapsed)
				}
			})
		})
	}
}
