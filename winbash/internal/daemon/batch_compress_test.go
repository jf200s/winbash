package daemon

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"winbash/internal/ipc"
	"winbash/internal/scriptbatch"
)

func batchEnvelopeRequest(t *testing.T, token, compression string, scripts []string) ipc.Request {
	t.Helper()
	payload, err := json.Marshal(scripts)
	if err != nil {
		t.Fatal(err)
	}
	return ipc.Request{
		Proto:            ipc.ProtoVersion,
		Token:            token,
		Op:               ipc.OpScriptBatchEnvelope,
		Script:           string(payload),
		BatchCompression: compression,
	}
}

func TestBatchEnvelopeCompressionRoundTrip(t *testing.T) {
	ep := startDaemon(t, DefaultReadTimeout)
	_, token := readEndpointFile(t, ep)
	script := "echo " + strings.Repeat("a", 1024)
	scripts := make([]string, 8)
	for i := range scripts {
		scripts[i] = script
	}

	compResp, err := rawRequest(t, ep, batchEnvelopeRequest(t, token, scriptbatch.CompressionZlib, scripts))
	if err != nil {
		t.Fatalf("compressed batch request: %v", err)
	}
	if !compResp.OK || compResp.Exit != 0 || compResp.ContentEncoding != scriptbatch.CompressionZlib ||
		compResp.UncompressedBytes <= 4<<10 || len(compResp.Out) >= compResp.UncompressedBytes {
		t.Fatalf("unexpected compressed response metadata: %+v", compResp)
	}
	decoded, err := scriptbatch.DecompressEnvelope(compResp.Out, compResp.ContentEncoding, compResp.UncompressedBytes)
	if err != nil {
		t.Fatalf("decompress response: %v", err)
	}
	if len(decoded) != compResp.UncompressedBytes {
		t.Fatalf("decoded=%d declared=%d", len(decoded), compResp.UncompressedBytes)
	}
	var env scriptbatch.Envelope
	if err := json.Unmarshal(decoded, &env); err != nil {
		t.Fatalf("decoded envelope is not JSON: %v", err)
	}
	wantStdout := strings.Repeat("a", 1024) + "\n"
	if env.Version != scriptbatch.EnvelopeVersion || env.TotalCount != len(scripts) ||
		env.CompletedCount != len(scripts) || env.Reason != scriptbatch.ReasonCompleted ||
		len(env.Results) != len(scripts) {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	for i := range env.Results {
		if env.Results[i].Exit != 0 || env.Results[i].Stdout == nil || *env.Results[i].Stdout != wantStdout {
			t.Fatalf("result %d: %+v", i, env.Results[i])
		}
	}

	plainResp, err := rawRequest(t, ep, batchEnvelopeRequest(t, token, "", scripts))
	if err != nil {
		t.Fatalf("plain batch request: %v", err)
	}
	if !plainResp.OK || plainResp.ContentEncoding != "" || plainResp.UncompressedBytes != 0 || !json.Valid(plainResp.Out) {
		t.Fatalf("unexpected plain response: %+v", plainResp)
	}
	if !bytes.Equal(decoded, plainResp.Out) {
		t.Fatalf("decompressed envelope differs from identity envelope")
	}
}

func TestBatchEnvelopeCompressionIdentityFallback(t *testing.T) {
	ep := startDaemon(t, DefaultReadTimeout)
	_, token := readEndpointFile(t, ep)
	resp, err := rawRequest(t, ep, batchEnvelopeRequest(t, token, scriptbatch.CompressionZlib, []string{"echo ok"}))
	if err != nil {
		t.Fatalf("small compressed batch request: %v", err)
	}
	if !resp.OK || resp.Exit != 0 || resp.ContentEncoding != "" || resp.UncompressedBytes != 0 || !json.Valid(resp.Out) {
		t.Fatalf("small envelope should fall back to identity: %+v", resp)
	}
	var env scriptbatch.Envelope
	if err := json.Unmarshal(resp.Out, &env); err != nil || env.CompletedCount != 1 || env.Reason != scriptbatch.ReasonCompleted {
		t.Fatalf("unexpected identity envelope: %+v err=%v", env, err)
	}
}

func TestBatchCompressionRejectsInvalidRequests(t *testing.T) {
	ep := startDaemon(t, DefaultReadTimeout)
	_, token := readEndpointFile(t, ep)

	legacy := batchEnvelopeRequest(t, token, scriptbatch.CompressionZlib, []string{"echo SHOULD-NOT-RUN"})
	legacy.Op = ipc.OpScriptBatch
	resp, err := rawRequest(t, ep, legacy)
	if err != nil {
		t.Fatalf("legacy op request: %v", err)
	}
	if resp.OK || resp.Exit != 2 || bytes.Contains(resp.Out, []byte("SHOULD-NOT-RUN")) ||
		len(resp.Errors) == 0 || !strings.Contains(strings.Join(resp.Errors, " "), "仅支持 --batch-envelope") {
		t.Fatalf("legacy compressed request was not rejected: %+v", resp)
	}

	unknown, err := rawRequest(t, ep, batchEnvelopeRequest(t, token, "gzip-v1", []string{"echo SHOULD-NOT-RUN"}))
	if err != nil {
		t.Fatalf("unknown encoding request: %v", err)
	}
	if unknown.OK || unknown.Exit != 2 || bytes.Contains(unknown.Out, []byte("SHOULD-NOT-RUN")) ||
		len(unknown.Errors) == 0 || !strings.Contains(strings.Join(unknown.Errors, " "), "不支持的 batch compression") {
		t.Fatalf("unknown compression was not rejected: %+v", unknown)
	}
}
