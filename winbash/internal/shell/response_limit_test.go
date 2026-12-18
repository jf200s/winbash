package shell

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOutputLimitReturnsExplicitErrorAndKeepsSideEffectsVisible(t *testing.T) {
	s := NewSession()
	defer s.Close()
	s.SetOutputLimit(64)

	marker := filepath.Join(t.TempDir(), "ran")
	script := "echo ok > " + marker + "; echo " + strings.Repeat("x", 200)
	out, exit, errs := s.Run(context.Background(), script, false)
	if out != "" || exit != 1 {
		t.Fatalf("overflow result: out=%q exit=%d errs=%v", out, exit, errs)
	}
	if data, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(data)) != "ok" {
		t.Fatalf("side effect not visible: %q %v", string(data), err)
	}
	msg := strings.Join(errs, "\n")
	for _, want := range []string{"结果过大", "脚本可能已经执行", "结果未交付", "不要自动重试"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("missing %q in %q", want, msg)
		}
	}
	if s.outBuf.Cap() > 1024 || s.errBuf.Cap() > 1024 {
		t.Fatalf("buffers grew past bounded collection: out=%d err=%d", s.outBuf.Cap(), s.errBuf.Cap())
	}

	if out, exit, errs := s.Run(context.Background(), "echo ok", false); exit != 0 || out != "ok\n" || len(errs) != 0 {
		t.Fatalf("session unusable after overflow: out=%q exit=%d errs=%v", out, exit, errs)
	}
}

func TestOutputLimitBoundaryPreservesResult(t *testing.T) {
	s := NewSession()
	defer s.Close()
	s.SetOutputLimit(128)
	if out, exit, errs := s.Run(context.Background(), "echo ok", false); exit != 0 || out != "ok\n" || len(errs) != 0 {
		t.Fatalf("under limit: out=%q exit=%d errs=%v", out, exit, errs)
	}
}

func TestJSONBatchOutputLimitFailsClearWithoutRows(t *testing.T) {
	out, exit, errs := runJSONBatchWithLimit(context.Background(), "sys os; sys mem", 64,
		func(args []string, out, errw io.Writer) int {
			_, _ = out.Write([]byte(`["` + strings.Repeat("x", 200) + `"]`))
			return 0
		})
	if exit != 1 || len(errs) == 0 || !strings.Contains(strings.Join(errs, "\n"), "结果过大") {
		t.Fatalf("exit=%d errors=%v out=%q", exit, errs, out)
	}
	var doc batchResponse
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("json batch doc invalid: %v (%q)", err, out)
	}
	if doc.OK || doc.Exit != 1 || len(doc.Results) != 0 || !strings.Contains(strings.Join(doc.Errors, "\n"), "不要自动重试") {
		t.Fatalf("unexpected json batch doc: %+v", doc)
	}
}

func TestOutputBudgetWriteCounts(t *testing.T) {
	var dst bytes.Buffer
	b := newOutputBudget(5)
	w := b.wrap(&dst)
	if n, err := w.Write([]byte("abc")); n != 3 || err != nil {
		t.Fatalf("write abc: %d %v", n, err)
	}
	if n, err := w.Write([]byte("def")); n != 3 || err != nil {
		t.Fatalf("write def: %d %v", n, err)
	}
	if dst.String() != "abcde" || !b.overflow.Load() || b.used.Load() != 5 {
		t.Fatalf("dst=%q overflow=%v used=%d", dst.String(), b.overflow.Load(), b.used.Load())
	}
}
