package scriptbatch

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestParseEnvelope(t *testing.T) {
	good, err := Parse("\ufeff" + `["echo \"a b\"","echo 一\necho 二"]` + "\r\n")
	if err != nil || len(good) != 2 || good[0] != `echo "a b"` || good[1] != "echo 一\necho 二" {
		t.Fatalf("%q: %v", good, err)
	}
	full := "[" + strings.Repeat(`"x",`, maxItems-1) + `"x"]`
	if got, err := Parse(full); err != nil || len(got) != maxItems {
		t.Fatalf("full: %d, %v", len(got), err)
	}
	for _, raw := range []string{"", "null", "[]", "{}", `"echo"`, `["one",false]`, `["one",null]`, `["one","   "]`, `["x\u0000"]`, `["one",]`, `["one"`, `["one"] []`, "[\"\xff\"]", `["x",` + full[1:], `["` + strings.Repeat("x", MaxInput) + `"]`} {
		if got, err := Parse(raw); err == nil || got != nil {
			t.Errorf("accepted malformed input, size=%d", len(raw))
		}
	}
}

func TestParseRejectsIsolatedSurrogates(t *testing.T) {
	for _, raw := range []string{
		`["\uD800"]`,
		`["\uDC00"]`,
		`["\uD800x"]`,
		`["\uD83D\u0041"]`,
		`["\uD83D\uD800"]`,
		`["echo ok","\uD800"]`,
	} {
		if got, err := Parse(raw); err == nil || got != nil {
			t.Errorf("accepted isolated surrogate in %s: got=%q err=%v", raw, got, err)
		}
	}
	for _, tc := range []struct{ raw, want string }{
		{`["\uD83D\uDE00"]`, "😀"},
		{`["\uD800\uDC00"]`, "\U00010000"},
		{`["literal \uFFFD 和 😀"]`, "literal \uFFFD 和 😀"},
		{`["\\uD800"]`, `\uD800`},
	} {
		got, err := Parse(tc.raw)
		if err != nil || len(got) != 1 || got[0] != tc.want {
			t.Errorf("Parse(%s) = %q, %v; want [%q]", tc.raw, got, err, tc.want)
		}
	}
}

func TestOrderedResults(t *testing.T) {
	names := []string{"one", "two", "three"}
	n := 0
	ctx := context.Background()
	out, code, errs := Run(ctx, names, func(c context.Context, s string, jsonOut bool) (string, int, []string) {
		if c != ctx || jsonOut || s != names[n] {
			t.Fatalf("call %d: %q", n, s)
		}
		n++
		switch n {
		case 1:
			return "a\nb", 3, []string{"bad"}
		case 2:
			return "\xff\x00", 7, nil
		default:
			return "", 0, nil
		}
	})
	var rows []result
	if err := json.Unmarshal([]byte(out), &rows); err != nil || code != 3 || len(errs) != 0 || n != 3 || len(rows) != 3 {
		t.Fatalf("code=%d calls=%d out=%q errors=%v: %v", code, n, out, errs, err)
	}
	if rows[0].Exit != 3 || rows[0].Stdout == nil || *rows[0].Stdout != "a\nb" || len(rows[0].Errors) != 1 || rows[0].Errors[0] != "bad" ||
		rows[1].Exit != 7 || rows[1].Stdout != nil || rows[1].Binary != "/wA=" ||
		rows[2].Exit != 0 || rows[2].Stdout == nil || *rows[2].Stdout != "" || rows[2].Errors == nil {
		t.Fatalf("unexpected results: %s", out)
	}
}

func TestStopBeforeNextScript(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{
		{"cancel-before", 0}, {"cancel-during", 1}, {"raw-overflow", 1}, {"encoded-overflow", 1}, {"accumulated", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.want == 0 {
				cancel()
			}
			calls := 0
			out, code, errs := Run(ctx, []string{"x", "y", "z"}, func(context.Context, string, bool) (string, int, []string) {
				calls++
				switch tc.name {
				case "cancel-during":
					cancel()
				case "raw-overflow":
					return strings.Repeat("x", maxOutput), 0, nil
				case "encoded-overflow":
					return strings.Repeat("\x01", maxOutput/6+1), 0, nil
				case "accumulated":
					return strings.Repeat("a", maxOutput/2), 0, nil
				}
				return "", 0, nil
			})
			if calls != tc.want || code != 1 || out != "" || len(errs) != 1 || !strings.Contains(errs[0], "--batch") {
				t.Fatalf("calls=%d exit=%d out=%d errors=%v", calls, code, len(out), errs)
			}
		})
	}
}
