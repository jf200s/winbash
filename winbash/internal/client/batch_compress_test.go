package client

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"winbash/internal/ipc"
	"winbash/internal/scriptbatch"
)

func compressedEnvelopeFixture(t *testing.T) (raw, compressed []byte) {
	t.Helper()
	raw = []byte(`{"version":1,"total_count":1,"completed_count":1,"stopped_at":null,"reason":"completed","execution_uncertain":false,"first_exit":0,"failed_index":null,"results":[{"exit":0,"stdout":"` +
		strings.Repeat("x", 8<<10) + `","errors":[]}]}`)
	var ok bool
	var err error
	compressed, ok, err = scriptbatch.CompressEnvelope(raw, scriptbatch.CompressionZlib)
	if err != nil || !ok {
		t.Fatalf("compress fixture: ok=%v err=%v", ok, err)
	}
	return raw, compressed
}

func TestRunTimeoutDecompressesNegotiatedBatchEnvelope(t *testing.T) {
	raw, compressed := compressedEnvelopeFixture(t)
	reqs := make(chan ipc.Request, 1)
	fd := startFakeDaemon(t, func(conn net.Conn, seq int) {
		defer conn.Close()
		reqs <- readRequest(t, conn)
		reply(t, conn, ipc.Response{
			Proto:             ipc.ProtoVersion,
			OK:                true,
			Out:               compressed,
			ContentEncoding:   scriptbatch.CompressionZlib,
			UncompressedBytes: len(raw),
		})
	})

	resp, err := RunTimeout(fd.endpoint, `["ignored"]`, "", false, 5*time.Second, 0,
		ScriptBatchEnvelope(), BatchCompression(scriptbatch.CompressionZlib))
	if err != nil {
		t.Fatalf("compressed response rejected: %v", err)
	}
	if !resp.OK || resp.Exit != 0 || !bytes.Equal(resp.Out, raw) ||
		resp.ContentEncoding != "" || resp.UncompressedBytes != 0 {
		t.Fatalf("unexpected decompressed response: %+v", resp)
	}
	req := <-reqs
	if req.Op != ipc.OpScriptBatchEnvelope || req.BatchCompression != scriptbatch.CompressionZlib {
		t.Fatalf("request did not negotiate compression: %+v", req)
	}
}

func TestRunTimeoutAcceptsIdentityResponseWhenCompressionRequested(t *testing.T) {
	raw, _ := compressedEnvelopeFixture(t)
	reqs := make(chan ipc.Request, 1)
	fd := startFakeDaemon(t, func(conn net.Conn, seq int) {
		defer conn.Close()
		reqs <- readRequest(t, conn)
		reply(t, conn, ipc.Response{Proto: ipc.ProtoVersion, OK: true, Out: raw})
	})

	resp, err := RunTimeout(fd.endpoint, `["ignored"]`, "", false, 5*time.Second, 0,
		ScriptBatchEnvelope(), BatchCompression(scriptbatch.CompressionZlib))
	if err != nil {
		t.Fatalf("identity fallback rejected: %v", err)
	}
	if !resp.OK || resp.Exit != 0 || !bytes.Equal(resp.Out, raw) ||
		resp.ContentEncoding != "" || resp.UncompressedBytes != 0 {
		t.Fatalf("unexpected identity response: %+v", resp)
	}
	if req := <-reqs; req.BatchCompression != scriptbatch.CompressionZlib {
		t.Fatalf("request compression=%q", req.BatchCompression)
	}
}

func TestExchangeRejectsUnexpectedCompressedResponse(t *testing.T) {
	raw, compressed := compressedEnvelopeFixture(t)
	fd := startFakeDaemon(t, func(conn net.Conn, seq int) {
		defer conn.Close()
		readRequest(t, conn)
		reply(t, conn, ipc.Response{
			Proto:             ipc.ProtoVersion,
			OK:                true,
			Out:               compressed,
			ContentEncoding:   scriptbatch.CompressionZlib,
			UncompressedBytes: len(raw),
		})
	})

	_, err := RunTimeout(fd.endpoint, `["ignored"]`, "", false, 5*time.Second, 0,
		ScriptBatchEnvelope())
	if err == nil || !strings.Contains(err.Error(), "was not negotiated") {
		t.Fatalf("unnegotiated compressed response err=%v", err)
	}
}

func TestExchangeRejectsCorruptCompressedResponse(t *testing.T) {
	raw, compressed := compressedEnvelopeFixture(t)
	fd := startFakeDaemon(t, func(conn net.Conn, seq int) {
		defer conn.Close()
		readRequest(t, conn)
		reply(t, conn, ipc.Response{
			Proto:             ipc.ProtoVersion,
			OK:                true,
			Out:               compressed[:len(compressed)-1],
			ContentEncoding:   scriptbatch.CompressionZlib,
			UncompressedBytes: len(raw),
		})
	})

	_, err := RunTimeout(fd.endpoint, `["ignored"]`, "", false, 5*time.Second, 0,
		ScriptBatchEnvelope(), BatchCompression(scriptbatch.CompressionZlib))
	if err == nil || !strings.Contains(err.Error(), "解压批量响应失败") ||
		!strings.Contains(err.Error(), "请勿自动重试") {
		t.Fatalf("corrupt compressed response err=%v", err)
	}
}

func TestBatchCompressionRequiresEnvelopeOp(t *testing.T) {
	ep := filepath.Join(t.TempDir(), "never-created.port")
	resp, err := RunTimeout(ep, "echo hi", "", false, time.Second, 0,
		BatchCompression(scriptbatch.CompressionZlib))
	if err != nil || resp.Exit != 2 || len(resp.Errors) != 1 ||
		!strings.Contains(resp.Errors[0], "仅支持 --batch-envelope") {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
	if _, statErr := os.Stat(ep); !os.IsNotExist(statErr) {
		t.Fatalf("validation touched endpoint file: %v", statErr)
	}
}
