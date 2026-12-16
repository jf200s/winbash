package shell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestJSONBatchQueries(t *testing.T) {
	t.Parallel()
	var calls [][]string
	out, exit, diagnostics := runJSONBatch(context.Background(), `sys os; ps "a;b"
reg get 'HKCU\A; B'; svc list`, func(args []string, out, errw io.Writer) int {
		calls = append(calls, args)
		if len(calls) == 1 {
			// 一条命令可以输出多行；超过 2^53 的数字在封装时也不该再经 float64。
			fmt.Fprintln(out, `[
 {"value":9007199254740993}
]`)
		} else {
			fmt.Fprintln(out, "[]")
		}
		return 0
	})
	want := [][]string{{"sys", "os"}, {"ps", "a;b"}, {"reg", "get", `HKCU\A; B`}, {"svc", "list"}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("queries = %q", calls)
	}
	var doc batchResponse
	if err := json.Unmarshal([]byte(out), &doc); err != nil || !doc.OK || exit != 0 || doc.Exit != exit || len(diagnostics) != 0 || doc.Errors == nil || len(doc.Errors) != 0 || len(doc.Results) != len(want) {
		t.Fatalf("exit=%d out=%q stderr=%q err=%v", exit, out, diagnostics, err)
	}
	if string(doc.Results[0].Rows) != `[{"value":9007199254740993}]` || string(doc.Results[1].Rows) != "[]" {
		t.Fatalf("rows: %s", out)
	}
}

func TestJSONBatchRejectBeforeExecution(t *testing.T) {
	t.Parallel()
	for _, script := range []string{
		"", "# comment", "sys os; '", "sys os; echo hello", "sys os; svc stop X", "sys os; reg set",
		"sys os; reg del", "sys os; pwsh -c 1", "sys os; X=1 ps", "sys os; ps | ps",
		"sys os && ps", "sys os; ps > file", "sys os; ! ps", "sys os; ps &",
		`sys os; ps "$(echo a)"`, "sys os; ps $1", "sys os; ps *", "sys os; ps ~",
		"sys os; (ps)", "sys os; for i in 1; do ps; done",
	} {
		out, exit, diagnostics := runJSONBatch(context.Background(), script, func(args []string, _, _ io.Writer) int {
			t.Fatalf("invalid batch %q started %q", script, args)
			return 0
		})
		if exit != 2 || out != "" || len(diagnostics) == 0 {
			t.Errorf("%q: exit=%d out=%q stderr=%q", script, exit, out, diagnostics)
		}
	}
}

func TestJSONBatchPartialFailure(t *testing.T) {
	t.Parallel()
	out, exit, diagnostics := runJSONBatch(context.Background(), "sys os; sys --bad; ps; svc list", func(args []string, out, errw io.Writer) int {
		switch strings.Join(args, " ") {
		case "sys --bad":
			fmt.Fprint(out, "[")
			fmt.Fprintln(errw, "bad flag")
			return 2
		case "ps":
			fmt.Fprintln(errw, "query failed")
			return 1
		default:
			fmt.Fprint(out, "[]")
			return 0
		}
	})
	var doc batchResponse
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.OK || exit != 2 || doc.Exit != exit || len(doc.Results) != 4 || len(diagnostics) != 2 || !reflect.DeepEqual(doc.Errors, diagnostics) {
		t.Fatalf("exit=%d out=%q stderr=%q err=%v", exit, out, diagnostics, err)
	}
	if !strings.Contains(doc.Errors[0], "第 2 条查询: bad flag") || !strings.Contains(doc.Errors[1], "第 3 条查询: query failed") {
		t.Fatalf("errors: %q", doc.Errors)
	}
	for i, code := range []int{0, 2, 1, 0} {
		want := "[]"
		if code != 0 {
			want = "null"
		}
		if doc.Results[i].Exit != code || string(doc.Results[i].Rows) != want {
			t.Errorf("result %d: %s", i, out)
		}
	}
}

func TestJSONBatchMalformedRows(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"", "null", "{}", "[1", "[]\n[]"} {
		out, exit, diagnostics := runJSONBatch(context.Background(), "ps", func(_ []string, w, _ io.Writer) int {
			fmt.Fprint(w, raw)
			return 0
		})
		var doc batchResponse
		if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.OK || exit == 0 || doc.Exit != exit || len(diagnostics) == 0 || len(doc.Results) != 1 || string(doc.Results[0].Rows) != "null" {
			t.Errorf("raw=%q exit=%d out=%q stderr=%q err=%v", raw, exit, out, diagnostics, err)
		}
	}
}

func TestJSONBatchCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	count := 0
	out, exit, diagnostics := runJSONBatch(ctx, "sys os; sys mem", func(_ []string, w, _ io.Writer) int {
		count++
		cancel()
		fmt.Fprint(w, "[]")
		return 0
	})
	var doc batchResponse
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.OK || exit == 0 || doc.Exit != exit || len(diagnostics) == 0 || count != 1 || len(doc.Results) != 1 {
		t.Errorf("count=%d exit=%d out=%q stderr=%q err=%v", count, exit, out, diagnostics, err)
	}
}

func TestJSONBatchLegacyWarning(t *testing.T) {
	s := NewSession()
	defer s.Close()
	s.engineErr = errors.New("test engine unavailable")
	for _, tc := range []struct {
		script  string
		jsonOut bool
		want    int
	}{
		{"sys os; sys mem", true, 1},
		{"sys os", true, 0},
		{"sys os; sys mem", false, 0},
		{"false && sys os; sys mem", true, 0},
		{"for i in 1 2 3; do sys mem; done", true, 1},
	} {
		_, _, diagnostics := s.Run(context.Background(), tc.script, tc.jsonOut)
		if n := strings.Count(strings.Join(diagnostics, "\n"), "--json-batch"); n != tc.want {
			t.Errorf("%q --json=%v: got %d warnings, want %d, stderr=%q", tc.script, tc.jsonOut, n, tc.want, diagnostics)
		}
	}
}
