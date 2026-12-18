package daemon

import (
	"io"
	"net"
	"strings"
	"testing"

	"winbash/internal/ipc"
)

func TestWriteResponseOversizedReturnsExplicitSmallFrame(t *testing.T) {
	for _, origExit := range []int{0, 7} {
		client, server := net.Pipe()
		done := make(chan error, 1)
		go func() {
			err := writeResponseLimit(server, ipc.Response{
				OK:     origExit == 0,
				Out:    []byte(strings.Repeat("x", 2000)),
				Exit:   origExit,
				Errors: []string{"original"},
			}, 1024)
			_ = server.Close()
			done <- err
		}()
		raw, err := ipc.ReadMessage(client)
		_ = client.Close()
		if err != nil {
			t.Fatalf("exit=%d read fallback: %v", origExit, err)
		}
		if werr := <-done; werr != nil {
			t.Fatalf("exit=%d write fallback: %v", origExit, werr)
		}
		resp, err := ipc.DecodeResponse(raw)
		if err != nil {
			t.Fatalf("decode fallback: %v", err)
		}
		wantExit := origExit
		if wantExit == 0 {
			wantExit = 1
		}
		msg := strings.Join(resp.Errors, "\n")
		if resp.OK || resp.Exit != wantExit || len(resp.Out) != 0 || resp.Proto != ipc.ProtoVersion ||
			!strings.Contains(msg, "结果过大") || !strings.Contains(msg, "可能已经执行") ||
			!strings.Contains(msg, "结果未交付") || !strings.Contains(msg, "不要自动重试") {
			t.Fatalf("exit=%d fallback response = %+v", origExit, resp)
		}
	}
}

func TestWriteResponseBoundaryAndHalfFrame(t *testing.T) {
	resp := ipc.Response{Proto: ipc.ProtoVersion, OK: true, Out: []byte("hello"), Exit: 0}
	encoded, err := ipc.EncodeResponse(resp)
	if err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	done := make(chan error, 1)
	go func() {
		err := writeResponseLimit(server, resp, len(encoded))
		_ = server.Close()
		done <- err
	}()
	raw, err := ipc.ReadMessage(client)
	_ = client.Close()
	if err != nil || string(raw) != string(encoded) {
		t.Fatalf("boundary frame: err=%v raw=%q want=%q", err, raw, encoded)
	}
	if err := <-done; err != nil {
		t.Fatalf("boundary write error: %v", err)
	}

	client, server = net.Pipe()
	done = make(chan error, 1)
	go func() {
		done <- writeResponseLimit(server, resp, 4096)
		_ = server.Close()
	}()
	var hdr [4]byte
	if _, err := io.ReadFull(client, hdr[:]); err != nil {
		t.Fatalf("read header: %v", err)
	}
	_ = client.Close()
	if err := <-done; err == nil {
		t.Fatal("half-frame write should fail and not append a second frame")
	}
}
