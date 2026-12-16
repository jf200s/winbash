package daemon

import (
	"net"
	"strings"
	"testing"

	"winbash/internal/ipc"
)

func TestStatusShellOptions(t *testing.T) {
	d := newTestDaemon()
	defer d.stopStop()
	probe, peer := net.Pipe()
	defer probe.Close()
	defer peer.Close()
	if text := d.statusText(probe); len(d.sessions) != 0 || strings.Contains(text, "shell_session=") {
		t.Fatalf("查询不能创建或虚报会话:\n%s", text)
	}
	def, named := newTestEntry(t, "", nil), newTestEntry(t, "build", nil)
	d.sessions[""], d.sessions["build"] = def, named

	// 等 runJob 的收尾也跑完再查快照,不能只等响应写完。
	run := func(e *sessionEntry, script string, fresh bool) string {
		t.Helper()
		server, client := net.Pipe()
		defer client.Close()
		defer server.Close()
		if err := d.submit(e, job{req: ipc.Request{Script: script, Fresh: fresh}, conn: server}); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.runJob(e, <-e.jobs)
		}()
		data, err := ipc.ReadMessage(client)
		<-done
		if err != nil {
			t.Fatal(err)
		}
		resp, err := ipc.DecodeResponse(data)
		if err != nil || !resp.OK {
			t.Fatalf("%q: %+v, %v", script, resp, err)
		}
		return strings.TrimSpace(string(resp.Out))
	}

	run(def, "set -e; count=0; trap 'count=$((count+1))' EXIT", false)
	run(named, "trap 'echo private_callback' ERR", false)
	run(def, "trap 'echo fresh' ERR", true)
	const want = "shell_session=\"\" busy=false errexit=true trap_exit=true trap_err=false\n" +
		"shell_session=\"build\" busy=false errexit=false trap_exit=false trap_err=true\n"
	for i := 0; i < 2; i++ {
		text := d.statusText(probe)
		if !strings.HasSuffix(text, want) || !strings.Contains(text, "\nsession=build ") ||
			strings.Contains(text, "private_callback") || strings.Contains(text, "count=") {
			t.Fatalf("持久会话摘要错误或泄露了回调内容:\n%s", text)
		}
	}
	if got := run(def, "echo $count; set +e; trap - EXIT", false); got != "1" {
		t.Fatalf("--status 或 --fresh 额外触发了持久会话的 EXIT: count=%q", got)
	}
	run(named, "trap - ERR", false)
	if text := d.statusText(probe); strings.Count(text, "busy=false errexit=false trap_exit=false trap_err=false\n") != 2 {
		t.Fatalf("没有清除状态:\n%s", text)
	}

	// 模拟 worker 刚改完 runner、还没发布快照。查询不能碰工作中的 runner。
	named.busy = true
	if _, exit, errs := named.sess.Run(t.Context(), "set -e; trap 'echo busy' EXIT", false); exit != 0 {
		t.Fatalf("设置忙碌会话失败: %v", errs)
	}
	if text := d.statusText(probe); !strings.Contains(text, "shell_session=\"build\" busy=true errexit=false trap_exit=false trap_err=false\n") {
		t.Fatalf("忙碌会话应显示上一次快照:\n%s", text)
	}
}
