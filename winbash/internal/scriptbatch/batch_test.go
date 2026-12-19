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

func TestRunEnvelopeSuccessAndNonzero(t *testing.T) {
	names := []string{"one", "two", "three"}
	n := 0
	out, code, errs := RunEnvelope(context.Background(), names, func(_ context.Context, s string, jsonOut bool) (string, int, []string) {
		if jsonOut || s != names[n] {
			t.Fatalf("call %d: %q", n, s)
		}
		n++
		switch n {
		case 1:
			return "a\nb", 0, nil
		case 2:
			return "", 7, []string{"bad"}
		default:
			return "\xff\x00", 0, nil
		}
	})
	if errs != nil || code != 7 || n != 3 {
		t.Fatalf("code=%d calls=%d errs=%v out=%s", code, n, errs, out)
	}
	var env Envelope
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("envelope decode: %v\n%s", err, out)
	}
	if env.Version != EnvelopeVersion || env.TotalCount != 3 || env.CompletedCount != 3 ||
		env.StoppedAt != nil || env.Reason != ReasonCompleted || env.ExecutionUncertain ||
		env.FirstExit != 7 || env.FailedIndex == nil || *env.FailedIndex != 1 || len(env.Results) != 3 {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	if env.Results[0].Exit != 0 || env.Results[0].Stdout == nil || *env.Results[0].Stdout != "a\nb" ||
		env.Results[1].Exit != 7 || env.Results[1].Stdout == nil || *env.Results[1].Stdout != "" ||
		len(env.Results[1].Errors) != 1 || env.Results[1].Errors[0] != "bad" ||
		env.Results[2].Binary != "/wA=" || env.Results[2].Stdout != nil {
		t.Fatalf("unexpected results: %+v", env.Results)
	}
}

func TestRunEnvelopeStoppedStates(t *testing.T) {
	t.Run("cancel-before-next", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		calls := 0
		out, code, errs := RunEnvelope(ctx, []string{"a", "b"}, func(context.Context, string, bool) (string, int, []string) {
			calls++
			return "", 0, nil
		})
		var env Envelope
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatal(err)
		}
		if calls != 0 || code != 1 || len(errs) != 1 || env.Reason != ReasonCancelled ||
			env.CompletedCount != 0 || env.TotalCount != 2 || env.StoppedAt == nil || *env.StoppedAt != 0 ||
			env.ExecutionUncertain || len(env.Results) != 0 {
			t.Fatalf("env=%+v code=%d errs=%v calls=%d", env, code, errs, calls)
		}
	})

	t.Run("cancel-during-script", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		first := true
		out, code, _ := RunEnvelope(ctx, []string{"a", "b"}, func(context.Context, string, bool) (string, int, []string) {
			if first {
				first = false
				cancel()
				return "partial", 0, nil
			}
			t.Fatal("后续脚本不应再执行")
			return "", 0, nil
		})
		var env Envelope
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatal(err)
		}
		if code != 1 || env.Reason != ReasonCancelled || env.CompletedCount != 0 ||
			env.StoppedAt == nil || *env.StoppedAt != 0 || !env.ExecutionUncertain || len(env.Results) != 0 {
			t.Fatalf("env=%+v code=%d", env, code)
		}
	})

	t.Run("result-overflow-keeps-prior-results", func(t *testing.T) {
		calls := 0
		out, code, errs := RunEnvelope(context.Background(), []string{"ok", "big", "later"}, func(_ context.Context, s string, _ bool) (string, int, []string) {
			calls++
			if s == "big" {
				return strings.Repeat("x", maxOutput), 0, nil
			}
			return s + "-out", 0, nil
		})
		var env Envelope
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatal(err)
		}
		if calls != 2 || code != 1 || len(errs) != 1 || env.Reason != ReasonResultOverflow ||
			env.CompletedCount != 1 || env.TotalCount != 3 || env.StoppedAt == nil || *env.StoppedAt != 1 ||
			!env.ExecutionUncertain || len(env.Results) != 1 || env.Results[0].Stdout == nil || *env.Results[0].Stdout != "ok-out" {
			t.Fatalf("env=%+v code=%d errs=%v calls=%d", env, code, errs, calls)
		}
		if env.FirstExit != 0 || env.FailedIndex != nil {
			t.Fatalf("已完成的 ok 不应带非零 first_exit: %+v", env)
		}
	})

	t.Run("encoded-overflow-marks-missing-result", func(t *testing.T) {
		calls := 0
		out, code, _ := RunEnvelope(context.Background(), []string{"a", "b"}, func(_ context.Context, _ string, _ bool) (string, int, []string) {
			calls++
			return strings.Repeat("\x01", maxOutput/6+1), 9, nil
		})
		var env Envelope
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatal(err)
		}
		if calls != 1 || code != 1 || env.Reason != ReasonResultOverflow || env.CompletedCount != 0 ||
			env.StoppedAt == nil || *env.StoppedAt != 0 || !env.ExecutionUncertain ||
			env.Results == nil || len(env.Results) != 0 {
			t.Fatalf("env=%+v code=%d calls=%d", env, code, calls)
		}
	})

	t.Run("envelope-metadata-overflow-keeps-prior-results", func(t *testing.T) {
		calls := 0
		out, code, errs := RunEnvelope(context.Background(), []string{"near-limit", "later"}, func(_ context.Context, s string, _ bool) (string, int, []string) {
			calls++
			if s == "near-limit" {
				// Near the limit, the reserved envelope budget stops this
				// item before it can crowd out completion/stop metadata.
				return strings.Repeat("x", maxOutput-128), 0, nil
			}
			return "later", 0, nil
		})
		var env Envelope
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatal(err)
		}
		if calls != 1 || code != 1 || len(errs) != 1 || env.Reason != ReasonResultOverflow ||
			env.CompletedCount != 0 || env.StoppedAt == nil || *env.StoppedAt != 0 ||
			!env.ExecutionUncertain || len(env.Results) != 0 {
			t.Fatalf("env=%+v code=%d errs=%v calls=%d", env, code, errs, calls)
		}
	})

	t.Run("near-budget-stop-preserves-prior-results", func(t *testing.T) {
		near := strings.Repeat("x", maxOutput-envelopeBudgetReserve-64)
		calls := 0
		out, code, errs := RunEnvelope(context.Background(), []string{"near", "big", "later"}, func(_ context.Context, s string, _ bool) (string, int, []string) {
			calls++
			switch s {
			case "near":
				return near, 0, nil
			case "big":
				return strings.Repeat("y", maxOutput), 0, nil
			default:
				t.Fatal("overflow 后不应继续执行")
				return "", 0, nil
			}
		})
		if len(out) > maxOutput {
			t.Fatalf("封套超过预算: %d > %d", len(out), maxOutput)
		}
		var env Envelope
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("stop 封套应可解析: %v", err)
		}
		if calls != 2 || code != 1 || len(errs) != 1 || env.Reason != ReasonResultOverflow ||
			env.TotalCount != 3 || env.CompletedCount != 1 || env.StoppedAt == nil || *env.StoppedAt != 1 ||
			!env.ExecutionUncertain || len(env.Results) != 1 || env.Results[0].Stdout == nil ||
			*env.Results[0].Stdout != near || env.FirstExit != 0 || env.FailedIndex != nil {
			t.Fatalf("env=%+v code=%d errs=%v calls=%d", env, code, errs, calls)
		}
	})

	t.Run("near-budget-completion-preserves-result", func(t *testing.T) {
		near := strings.Repeat("x", maxOutput-envelopeBudgetReserve-64)
		out, code, errs := RunEnvelope(context.Background(), []string{"near"}, func(context.Context, string, bool) (string, int, []string) {
			return near, 0, nil
		})
		if len(out) > maxOutput {
			t.Fatalf("封套超过预算: %d > %d", len(out), maxOutput)
		}
		var env Envelope
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("完成封套应可解析: %v", err)
		}
		if code != 0 || errs != nil || env.Reason != ReasonCompleted || env.TotalCount != 1 ||
			env.CompletedCount != 1 || env.StoppedAt != nil || env.ExecutionUncertain ||
			len(env.Results) != 1 || env.Results[0].Stdout == nil || *env.Results[0].Stdout != near {
			t.Fatalf("env=%+v code=%d errs=%v", env, code, errs)
		}
	})

	t.Run("legacy-array-run-unchanged", func(t *testing.T) {
		out, code, errs := Run(context.Background(), []string{"x"}, func(context.Context, string, bool) (string, int, []string) {
			return "ok", 0, nil
		})
		if code != 0 || errs != nil || out != `[{"exit":0,"stdout":"ok","errors":[]}]` {
			t.Fatalf("legacy Run changed: out=%q code=%d errs=%v", out, code, errs)
		}
	})
}

func TestMarshalEnvelopeWithinBudgetTrimsDetailBeforeResults(t *testing.T) {
	idx := 1
	exit := 7
	kept := "kept"
	env := Envelope{
		Version:            EnvelopeVersion,
		TotalCount:         2,
		CompletedCount:     1,
		StoppedAt:          &idx,
		Reason:             ReasonResultOverflow,
		Detail:             strings.Repeat("d", maxOutput),
		ExecutionUncertain: true,
		FirstExit:          exit,
		FailedIndex:        &idx,
		Results:            []result{{Exit: exit, Stdout: &kept, Errors: []string{}}},
	}
	b, compacted, err := marshalEnvelopeWithinBudget(env)
	if err != nil || !compacted || len(b) > maxOutput {
		t.Fatalf("len=%d compacted=%v err=%v", len(b), compacted, err)
	}
	var got Envelope
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("trimmed envelope is not parseable: %v", err)
	}
	if got.Reason != ReasonResultOverflow || got.Detail != "" || got.TotalCount != 2 ||
		got.CompletedCount != 1 || got.StoppedAt == nil || *got.StoppedAt != 1 ||
		!got.ExecutionUncertain || got.FirstExit != 7 || got.FailedIndex == nil || *got.FailedIndex != 1 ||
		len(got.Results) != 1 || got.Results[0].Stdout == nil || *got.Results[0].Stdout != kept {
		t.Fatalf("trimmed envelope lost semantics: %+v", got)
	}
}

func TestMarshalEnvelopeWithinBudgetNeverDropsResults(t *testing.T) {
	big := strings.Repeat("x", maxOutput)
	env := Envelope{
		Version:        EnvelopeVersion,
		TotalCount:     1,
		CompletedCount: 1,
		Reason:         ReasonCompleted,
		Results:        []result{{Stdout: &big, Errors: []string{}}},
	}
	b, compacted, err := marshalEnvelopeWithinBudget(env)
	if err == nil || !compacted || b != nil || !strings.Contains(err.Error(), "保留 results") {
		t.Fatalf("b=%d compacted=%v err=%v", len(b), compacted, err)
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
