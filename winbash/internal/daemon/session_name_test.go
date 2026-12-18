package daemon

import (
	"net"
	"strings"
	"testing"
	"time"

	"winbash/internal/ipc"
)

func TestHandleConnRejectsInvalidSessionName(t *testing.T) {
	d := &daemon{token: "secret"}
	body, err := ipc.Encode(ipc.Request{
		Proto:   ipc.ProtoVersion,
		Token:   "secret",
		Op:      "status",
		Session: "bad\nname",
	})
	if err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		d.handleConn(server, 2*time.Second)
		close(done)
	}()
	if err := ipc.WriteMessage(client, body); err != nil {
		t.Fatalf("写请求失败: %v", err)
	}
	raw, err := ipc.ReadMessage(client)
	if err != nil {
		t.Fatalf("读响应失败: %v", err)
	}
	resp, err := ipc.DecodeResponse(raw)
	if err != nil {
		t.Fatal(err)
	}
	_ = client.Close()
	<-done
	if resp.Exit != 2 || resp.OK || len(resp.Errors) == 0 || !strings.Contains(resp.Errors[0], "控制字符") {
		t.Fatalf("resp=%+v, 期望 daemon 以 exit=2 拒绝非法会话名", resp)
	}
}
