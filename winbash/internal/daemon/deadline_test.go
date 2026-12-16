package daemon

import (
	"context"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"winbash/internal/ipc"
	"winbash/internal/shell"
)

// 暂不启动 worker,模拟前一条任务占住会话。用虚拟时钟精确走到截止时间,不靠 sleep 猜是否已入队。
func TestExpiredQueuedRequestsDoNotRun(t *testing.T) {
	sess := shell.NewSession()
	defer sess.Close()
	dir := sess.Dir()
	other := t.TempDir()
	if _, exit, errs := sess.Run(t.Context(), "wb_deadline_check=before", false); exit != 0 {
		t.Fatalf("准备会话: exit=%d errors=%v", exit, errs)
	}
	synctest.Test(t, func(t *testing.T) {
		d := newTestDaemon()
		defer d.stopStop()
		d.token = "test"
		e := &sessionEntry{sess: sess, jobs: make(chan job, 3), workerDone: make(chan struct{})}
		d.sessions[""] = e

		enqueue := func(req ipc.Request) net.Conn {
			t.Helper()
			req.Token, req.Proto = d.token, ipc.ProtoVersion
			body, err := ipc.Encode(req)
			if err != nil {
				t.Fatal(err)
			}
			c, server := net.Pipe()
			t.Cleanup(func() { c.Close() })
			go d.handleConn(server, DefaultReadTimeout)
			if err := ipc.WriteMessage(c, body); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			return c
		}
		read := func(c net.Conn) ipc.Response {
			t.Helper()
			body, err := ipc.ReadMessage(c)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := ipc.DecodeResponse(body)
			if err != nil {
				t.Fatal(err)
			}
			return resp
		}

		stale := enqueue(ipc.Request{TimeoutMS: 10, Cwd: other, Script: "wb_deadline_check=after; echo late"})
		fresh := enqueue(ipc.Request{TimeoutMS: 10, Fresh: true, Script: "echo late"})
		next := enqueue(ipc.Request{Script: "echo $wb_deadline_check"}) // 零超时仍应执行
		if len(e.jobs) != 3 || d.running != 3 {
			t.Fatalf("未全部入队: queued=%d running=%d", len(e.jobs), d.running)
		}

		time.Sleep(10 * time.Millisecond)
		go d.serveSession(e)
		defer func() { close(d.done); <-e.workerDone }()
		for _, c := range []net.Conn{stale, fresh} {
			r := read(c)
			if r.OK || r.Exit == 0 || len(r.Out) != 0 || !strings.Contains(strings.Join(r.Errors, ""), "超时") {
				t.Fatalf("到期请求应明确拒绝: %+v", r)
			}
		}
		if r := read(next); !r.OK || strings.TrimSpace(string(r.Out)) != "before" {
			t.Fatalf("后续请求应仍能运行,且变量未被改写: %+v", r)
		}
		synctest.Wait()
		if sess.Dir() != dir || e.busy || d.running != 0 {
			t.Fatalf("会话目录或记账异常: dir=%q want=%q busy=%v running=%d", sess.Dir(), dir, e.busy, d.running)
		}
	})
}

func TestExpiredRequestRejectedBeforeAdmission(t *testing.T) {
	d := newTestDaemon()
	defer d.stopStop()
	past := time.Now().Add(-time.Second)
	if _, err := d.pickSession("late", past); err == nil || len(d.sessions) != 0 {
		t.Fatalf("过期请求不应占用具名槽: err=%v sessions=%d", err, len(d.sessions))
	}
	e := &sessionEntry{jobs: make(chan job, 1)}
	if err := d.submit(e, job{deadline: past}); err == nil || d.running != 0 || len(e.jobs) != 0 {
		t.Fatalf("会话初始化后已过期的请求不应入队: err=%v running=%d", err, d.running)
	}
}

func TestJobKeepsOriginalDeadlineAndStopCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, stop := context.WithCancel(t.Context())
		defer stop()
		j := job{deadline: time.Now().Add(time.Second)}
		time.Sleep(900 * time.Millisecond)
		ctx, cancel := j.executionContext(parent)
		defer cancel()
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) != 100*time.Millisecond {
			t.Fatalf("出队后应只剩 100ms: deadline=%v ok=%v", deadline, ok)
		}
		unlimited, release := (job{}).executionContext(parent)
		defer release()
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		if ctx.Err() != context.DeadlineExceeded || unlimited.Err() != nil {
			t.Fatalf("到期状态不对: timed=%v unlimited=%v", ctx.Err(), unlimited.Err())
		}
		stop()
		if unlimited.Err() != context.Canceled {
			t.Fatal("不限时的请求也应响应 --stop")
		}
	})
}
