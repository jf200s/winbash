package daemon

import (
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"winbash/internal/ipc"
	"winbash/internal/shell"
)

// 精确覆盖 jobs 已出队、busy 尚未置位的窗口,不靠 sleep 碰运气。
func TestForgetSessionInFlight(t *testing.T) {
	sess := shell.NewSession()
	synctest.Test(t, func(t *testing.T) {
		d := newTestDaemon()
		defer d.stopStop()
		e := &sessionEntry{
			name: "work", sess: sess, jobs: make(chan job, 1),
			workerDone: make(chan struct{}), retire: make(chan struct{}),
		}
		d.sessions[e.name] = e
		expectBusy := func(phase string) {
			t.Helper()
			if err := d.forgetSession(e.name); err == nil || !strings.Contains(err.Error(), "运行或排队") {
				t.Fatalf("%s: 未拒绝释放: %v", phase, err)
			}
		}

		server, client := net.Pipe()
		defer client.Close()
		if err := d.submit(e, job{req: ipc.Request{Script: "echo kept"}, conn: server}); err != nil {
			t.Fatal(err)
		}
		expectBusy("排队")
		if err := d.submit(e, job{}); err == nil {
			t.Fatal("队满仍接受投递")
		}
		j := <-e.jobs
		expectBusy("已取出,未开始")
		go d.runJob(e, j)
		synctest.Wait() // 响应堵在 Pipe 写端
		if !e.busy {
			t.Fatal("测试未进入运行阶段")
		}
		expectBusy("运行")
		body, err := ipc.ReadMessage(client)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := ipc.DecodeResponse(body); err != nil || !resp.OK || strings.TrimSpace(string(resp.Out)) != "kept" {
			t.Fatalf("已接受的工作丢失: %+v err=%v", resp, err)
		}
		synctest.Wait()
		if e.inFlight != 0 || d.running != 0 || e.busy {
			t.Fatalf("收尾后计数错误 inFlight=%d running=%d busy=%t", e.inFlight, d.running, e.busy)
		}

		// 故意把 worker 停在取下一条之前,观察摘表、旧指针投递和并发关停。
		forgot := make(chan error, 1)
		go func() { forgot <- d.forgetSession(e.name) }()
		synctest.Wait()
		if d.sessions[e.name] != nil || !e.stopped || d.submit(e, job{}) == nil {
			t.Fatal("已释放的旧指针仍可投递")
		}
		if err := d.forgetSession(e.name); err == nil {
			t.Fatal("同一份会话不能释放两次")
		}
		taken := make(chan []*sessionEntry, 1)
		go func() { taken <- d.takeSessions() }()
		synctest.Wait()
		select {
		case <-taken:
			t.Fatal("daemon 关停未等待已摘表的会话")
		case <-forgot:
			t.Fatal("未等 worker 退出就返回")
		default:
		}
		go d.serveSession(e)
		if err := <-forgot; err != nil {
			t.Fatal(err)
		}
		if len(<-taken) != 0 {
			t.Fatal("关停重复清理已摘表会话")
		}
	})
}

// 经真实分派释放并重建同名会话。默认会话和其他具名会话的状态必须保留。
func TestForgetSessionDispatch(t *testing.T) {
	t.Setenv("WB19_TEST", "")
	d := newTestDaemon()
	d.token = "test"
	defer func() {
		close(d.done)
		d.stopStop()
		d.closeSessions(d.takeSessions(), 5*time.Second)
	}()
	call := func(op, name, script string) ipc.Response {
		t.Helper()
		server, client := net.Pipe()
		defer client.Close()
		_ = client.SetDeadline(time.Now().Add(10 * time.Second))
		go d.handleConn(server, 0)
		frame, err := ipc.Encode(ipc.Request{Proto: ipc.ProtoVersion, Token: d.token, Op: op, Session: name, Script: script})
		if err != nil {
			t.Fatal(err)
		}
		if err := ipc.WriteMessage(client, frame); err != nil {
			t.Fatal(err)
		}
		body, err := ipc.ReadMessage(client)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := ipc.DecodeResponse(body)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for _, name := range []string{"target", "", "other"} {
		if resp := call("", name, "WB19_TEST=kept"); !resp.OK {
			t.Fatalf("设置会话 %q: %+v", name, resp)
		}
	}
	for _, name := range []string{"", "missing"} {
		if resp := call("forget-session", name, ""); resp.OK || resp.Exit != 1 {
			t.Fatalf("不应释放 %q: %+v", name, resp)
		}
	}
	// 响应写完不等于 worker 已完成记账。
	deadline := time.Now().Add(5 * time.Second)
	for {
		d.mu.Lock()
		idle := d.running == 0
		d.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("会话未变空闲")
		}
		time.Sleep(time.Millisecond)
	}
	if resp := call("forget-session", "target", ""); !resp.OK || string(resp.Out) != "target" {
		t.Fatalf("释放未确认: %+v", resp)
	}
	for name, want := range map[string]string{"target": "empty", "": "kept", "other": "kept"} {
		if resp := call("", name, "echo ${WB19_TEST:-empty}"); !resp.OK || strings.TrimSpace(string(resp.Out)) != want {
			t.Fatalf("会话 %q 应为 %s: %+v", name, want, resp)
		}
	}
}

func TestForgetSessionShutdownRejectsQueued(t *testing.T) {
	d := newTestDaemon()
	defer d.stopStop()
	e := &sessionEntry{
		name: "work", jobs: make(chan job, 1),
		workerDone: make(chan struct{}), retire: make(chan struct{}),
	}
	d.sessions[e.name] = e
	server, client := net.Pipe()
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	if err := d.submit(e, job{conn: server}); err != nil {
		t.Fatal(err)
	}
	close(d.done)
	go d.serveSession(e)
	body, err := ipc.ReadMessage(client)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := ipc.DecodeResponse(body); err != nil || resp.OK || resp.Exit != 1 {
		t.Fatalf("关停未明确拒绝排队请求: %+v err=%v", resp, err)
	}
	<-e.workerDone
	if e.inFlight != 0 || d.running != 0 {
		t.Fatalf("拒绝后计数未归零 inFlight=%d running=%d", e.inFlight, d.running)
	}
	if err := d.forgetSession(e.name); err == nil || !strings.Contains(err.Error(), "退出") {
		t.Fatalf("关停中仍可摘除会话: %v", err)
	}
}
