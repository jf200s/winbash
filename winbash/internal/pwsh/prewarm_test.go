package pwsh

import (
	"context"
	"sync"
	"testing"
	"time"
)

// 用阻塞的握手钉住「状态查询不等、请求可取消、关停主动中断预热」。
func TestWarmSlotPending(t *testing.T) {
	w := newWarmSlot(func(ctx context.Context) (*Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if pid, failed := w.Status(); pid != 0 || failed {
		t.Fatalf("握手尚未完成: pid=%d failed=%v", pid, failed)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if c, err := w.Take(ctx); c != nil || err != context.Canceled {
		t.Fatalf("已取消的请求不应该等预热: %p %v", c, err)
	}
	cleaned := make(chan struct{})
	go func() { w.Close(); close(cleaned) }()
	select {
	case <-cleaned:
	case <-time.After(5 * time.Second):
		t.Fatal("关停没有中断预热")
	}
}

func TestWarmSlotSingleOwner(t *testing.T) {
	w := NewWarmSlot()
	defer w.Close()
	<-w.done
	pid, failed := w.Status()
	if pid <= 0 || failed {
		t.Fatalf("预热失败: pid=%d failed=%v", pid, failed)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if c, err := w.Take(ctx); err != context.Canceled || c != nil {
		t.Fatalf("已取消的请求领取了引擎: %p, %v", c, err)
	}

	var wg sync.WaitGroup
	owners := make(chan *Conn, 8)
	for range cap(owners) {
		wg.Go(func() {
			c, err := w.Take(t.Context())
			if err != nil {
				t.Error(err)
			}
			if c != nil {
				owners <- c
			}
		})
	}
	wg.Wait()
	close(owners)
	if len(owners) != 1 {
		t.Fatalf("同一引擎交给了 %d 个会话", len(owners))
	}
	c := <-owners
	defer c.Close()
	w.Close()
	if c.Pid() != pid || c.Dead() || c.Calls() != 1 {
		t.Fatal("交接后不应销毁、重启或执行脚本")
	}
	if _, err := c.Run(t.Context(), "42"); err != nil {
		t.Fatalf("交接后引擎不可用: %v", err)
	}
}

func TestWarmSlotReapsUnclaimedProcess(t *testing.T) {
	w := NewWarmSlot()
	<-w.done
	c := w.conn.Load()
	w.Close()
	if c == nil || !c.Dead() || c.cmd.ProcessState == nil {
		t.Fatal("进程未成功启动或待领取引擎没有被回收")
	}
}
