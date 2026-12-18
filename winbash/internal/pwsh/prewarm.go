package pwsh

import (
	"context"
	"sync/atomic"
)

// WarmSlot 是 daemon 一次性预热的空白引擎，不是可归还的连接池。
// 领取后由一个 Session 独占，否则退出时由 daemon 回收。
type WarmSlot struct {
	cancel context.CancelFunc
	done   chan struct{}
	taking atomic.Bool
	failed atomic.Bool
	conn   atomic.Pointer[Conn]
}

// NewWarmSlot 不等握手。失败只反映在 Status，不写入任何会话的错误缓存。
func NewWarmSlot() *WarmSlot {
	return newWarmSlot(StartContext)
}

func newWarmSlot(start func(context.Context) (*Conn, error)) *WarmSlot {
	ctx, cancel := context.WithCancel(context.Background())
	w := &WarmSlot{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		conn, err := start(ctx)
		if err != nil {
			w.failed.Store(true)
			return
		}
		w.conn.Store(conn)
	}()
	return w
}

type WarmState uint8

const (
	WarmIdle WarmState = iota
	WarmStarting
	WarmReady
	WarmFailed
	WarmClaimed
)

type WarmStatus struct {
	State WarmState
	PID   int
}

// Status 只报未被领取的进程，不等握手，不暴露引擎的 stderr。
func (w *WarmSlot) Status() WarmStatus {
	if w == nil {
		return WarmStatus{}
	}
	if conn := w.conn.Load(); conn != nil {
		if conn.Dead() {
			return WarmStatus{State: WarmFailed}
		}
		return WarmStatus{State: WarmReady, PID: conn.Pid()}
	}
	select {
	case <-w.done:
		if w.failed.Load() {
			return WarmStatus{State: WarmFailed}
		}
		return WarmStatus{State: WarmClaimed}
	default:
		return WarmStatus{State: WarmStarting}
	}
}

// Take 至多让一个请求等握手，其他会话照常并行冷启动。取消等待不损坏预热。
// 返回 nil, nil 表示没有候选，调用方走原来的惰性启动路径。
func (w *WarmSlot) Take(ctx context.Context) (*Conn, error) {
	if w == nil || !w.taking.CompareAndSwap(false, true) {
		return nil, nil
	}
	defer w.taking.Store(false)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-w.done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn := w.conn.Swap(nil)
		if conn != nil && conn.Dead() {
			_ = conn.Close()
			return nil, nil
		}
		return conn, nil
	}
}

// Close 取消未完成的握手，等启动协程收尾。与 Take 竞争时只会有一方拿到连接。
func (w *WarmSlot) Close() {
	w.cancel()
	<-w.done
	if c := w.conn.Swap(nil); c != nil {
		_ = c.Close()
	}
}
