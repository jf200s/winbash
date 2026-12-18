package daemon

import (
	"io"
	"net"
	"testing"
	"time"

	"winbash/internal/ipc"
)

func TestFrameBudgetCapsInFlightPayloadBytes(t *testing.T) {
	b := &frameBudget{limit: 10}
	if !b.acquire(10) {
		t.Fatal("在预算内的帧不应被拒绝")
	}
	if b.acquire(1) {
		t.Fatal("超过聚合预算的帧必须被拒绝")
	}
	b.release(4)
	if !b.acquire(4) {
		t.Fatal("释放的预算应可再次使用")
	}
	if b.acquire(1) {
		t.Fatal("再次占满后应拒绝")
	}
	b.release(10)
	if !b.acquire(10) {
		t.Fatal("全部释放后预算应恢复")
	}
}

func TestFrameBudgetRejectsNegativeAndClampsRelease(t *testing.T) {
	b := &frameBudget{limit: 10}
	if b.acquire(-1) {
		t.Fatal("负数预约必须被拒绝")
	}
	b.acquire(3)
	b.release(100)
	if got := b.inUse(); got != 0 {
		t.Fatalf("过度释放后 used=%d, 期望 0", got)
	}
	if !b.acquire(10) {
		t.Fatal("过度释放不应破坏后续预算")
	}
}

func TestHandleConnReleasesBudgetAfterDecodeFailure(t *testing.T) {
	d := &daemon{frameBudget: &frameBudget{limit: 1024}}
	client, server := net.Pipe()
	done := make(chan error, 1)
	go func() {
		err := ipc.WriteMessage(client, []byte("{bad json"))
		_ = client.Close()
		done <- err
	}()
	d.handleConn(server, time.Second)
	if err := <-done; err != nil && err != io.ErrClosedPipe {
		t.Fatalf("写测试帧失败: %v", err)
	}
	if got := d.frameBudget.inUse(); got != 0 {
		t.Fatalf("解码失败后预算未释放: used=%d", got)
	}
}

func TestHandleConnReleasesBudgetAfterAuthFailure(t *testing.T) {
	d := &daemon{frameBudget: &frameBudget{limit: 1024}, token: "secret"}
	body, err := ipc.Encode(ipc.Request{Proto: ipc.ProtoVersion, Op: "status", Token: "wrong"})
	if err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	writeDone := make(chan error, 1)
	go func() {
		err := ipc.WriteMessage(client, body)
		// 读取鉴权失败响应，避免 server 写入阻塞；不关心内容。
		_, _ = io.ReadAll(client)
		_ = client.Close()
		writeDone <- err
	}()
	d.handleConn(server, time.Second)
	if err := <-writeDone; err != nil && err != io.ErrClosedPipe {
		t.Fatalf("写测试帧失败: %v", err)
	}
	if got := d.frameBudget.inUse(); got != 0 {
		t.Fatalf("鉴权失败路径预算未释放: used=%d", got)
	}
}

func TestHandleConnRejectsFrameWhenBudgetExhausted(t *testing.T) {
	d := &daemon{frameBudget: &frameBudget{limit: 0}}
	client, server := net.Pipe()
	writeDone := make(chan error, 1)
	go func() {
		err := ipc.WriteMessage(client, []byte(`{}`))
		_ = client.Close()
		writeDone <- err
	}()
	done := make(chan struct{})
	go func() {
		d.handleConn(server, time.Second)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("预算拒绝后连接未及时关闭")
	}
	<-writeDone
	if got := d.frameBudget.inUse(); got != 0 {
		t.Fatalf("拒绝时不应占用预算: used=%d", got)
	}
}
