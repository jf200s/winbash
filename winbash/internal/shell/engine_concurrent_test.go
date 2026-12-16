package shell

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"

	"winbash/internal/pwsh"
)

// 模拟同次 Run 的并发 handler,不并发调用本来就不安全的 Session.Run。
// 第一条在工厂内停住,等其他调用方到齐;不靠 sleep 猜冷启动够不够慢。
func concurrentEngine(t *testing.T, s *Session, start func() (*pwsh.Conn, error)) (*pwsh.Conn, error) {
	t.Helper()
	const n = 4
	var starts atomic.Int32
	var ready, done sync.WaitGroup
	ready.Add(n)
	var conns [n]*pwsh.Conn
	var errs [n]error
	for i := range n {
		done.Go(func() {
			ready.Done()
			conns[i], errs[i] = s.getOrStartEngine(func() (*pwsh.Conn, error) {
				starts.Add(1)
				ready.Wait()
				if s.engineMu.TryLock() {
					s.engineMu.Unlock()
					t.Error("启动引擎时未持有生命周期锁")
				}
				return start()
			})
		})
	}
	done.Wait()
	// 即使断言失败,也收掉可能被后一次启动覆盖的进程。
	for _, conn := range conns {
		if conn != nil {
			t.Cleanup(func() { _ = conn.Close() })
		}
	}
	if starts.Load() != 1 {
		t.Fatalf("启动了 %d 次,应为 1 次", starts.Load())
	}
	for i := 1; i < n; i++ {
		if conns[i] != conns[0] || errs[i] != errs[0] {
			t.Fatalf("并发调用未共享同一次启动结果: %p/%v 与 %p/%v", conns[0], errs[0], conns[i], errs[i])
		}
	}
	return conns[0], errs[0]
}

func TestConcurrentEngineStartAndRecovery(t *testing.T) {
	s := NewSession()
	defer s.Close()
	first, err := concurrentEngine(t, s, pwsh.Start)
	if errors.Is(err, exec.ErrNotFound) {
		t.Skipf("未安装 pwsh: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := concurrentEngine(t, s, pwsh.Start)
	if err != nil || next == first || next.Dead() {
		t.Fatalf("坏连接未被替换: %p → %p, err=%v", first, next, err)
	}
	if err := s.Close(); err != nil || !next.Dead() {
		t.Fatalf("会话关闭后仍持有活动引擎: %v", err)
	}
	if conn, err := s.psEngine(context.Background()); conn != nil || err == nil {
		t.Fatal("会话已关闭,迟到的调用不应再拉起引擎")
	}
}

func TestConcurrentEngineCachesStartupFailure(t *testing.T) {
	s := NewSession()
	defer s.Close()
	want := errors.New("start failed")
	conn, err := concurrentEngine(t, s, func() (*pwsh.Conn, error) { return nil, want })
	if conn != nil || err != want {
		t.Fatalf("启动失败结果 = %p, %v", conn, err)
	}
	if got := s.EngineStatus(); got != "pwsh=unavailable(start failed)" {
		t.Fatalf("状态 = %q", got)
	}
}
