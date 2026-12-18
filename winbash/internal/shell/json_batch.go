package shell

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"

	"winbash/internal/errs"
	"winbash/internal/winmgmt"
)

// jsonCallKey 按请求统计实际进入 ② 层的调用（包括循环与管道）。
// 只用于旧 --json 的兼容提示，不改变它逐条渲染的语义。
type jsonCallKey struct{}

// RunJSONBatch 明确选择只读查询语法，而不是在任意 shell 脚本输出中猜 JSON
// 边界。一次请求内复用同一个 Session 的引擎；不用脚本函数、cwd、stdin 或重定向。
func (s *Session) RunJSONBatch(ctx context.Context, script string) (string, int, []string) {
	return runJSONBatchWithLimit(ctx, script, s.outputLimit, func(args []string, out, errw io.Writer) int {
		conn, err := s.psEngine(ctx)
		if err != nil {
			fmt.Fprintln(errw, errs.Errorf(args[0], err.Error(), "确认 PowerShell 7（pwsh）可用"))
			return errs.ExitError
		}
		return winmgmt.Registry[args[0]](ctx, conn, args[1:], true, out, errw)
	})
}

func runJSONBatch(ctx context.Context, script string, query func([]string, io.Writer, io.Writer) int) (string, int, []string) {
	return runJSONBatchWithLimit(ctx, script, 0, query)
}

type batchResult struct {
	Exit int             `json:"exit"`
	Rows json.RawMessage `json:"rows"`
}

type batchResponse struct {
	OK      bool          `json:"ok"`
	Exit    int           `json:"exit"`
	Results []batchResult `json:"results"`
	Errors  []string      `json:"errors"`
}

// 单条查询的原始数组直接嵌入，避免数字被再次解成 float64。只在每条命令
// 自己的 writer 上收集，不切 stdout 行。普通查询失败不阻止后面的查询。
func runJSONBatchWithLimit(ctx context.Context, script string, outputLimit int, query func([]string, io.Writer, io.Writer) int) (string, int, []string) {
	calls, err := parseBatch(script)
	if err != nil {
		return "", errs.ExitUsage, []string{errs.Errorf("--json-batch", err.Error(),
			"只支持用分号或换行分隔的 ② 层只读查询；例：winbash --json-batch -c 'sys os; sys mem'")}
	}
	resp := batchResponse{Results: make([]batchResult, 0, len(calls)), Errors: []string{}}
	budget := newOutputBudget(outputLimit)
	for i, args := range calls {
		if err := ctx.Err(); err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("第 %d 条查询开始前中止: %s", i+1, err))
			if resp.Exit == 0 {
				resp.Exit = errs.ExitError
			}
			break
		}

		var out, diagnostics bytes.Buffer
		outWriter, diagWriter := io.Writer(&out), io.Writer(&diagnostics)
		if budget != nil {
			outWriter, diagWriter = budget.wrap(outWriter), budget.wrap(diagWriter)
		}
		result := batchResult{Exit: query(args, outWriter, diagWriter)}
		if budget != nil && budget.overflow.Load() {
			resp.Results = make([]batchResult, 0, len(calls))
			resp.Errors = append(resp.Errors, fmt.Sprintf("第 %d 条查询: %s", i+1, outputLimitMessage(outputLimit)))
			if resp.Exit == 0 {
				resp.Exit = errs.ExitError
			}
			break
		}
		if result.Exit == 0 {
			b := bytes.TrimSpace(out.Bytes())
			if len(b) == 0 || b[0] != '[' || !json.Valid(b) {
				result.Exit = errs.ExitError
				fmt.Fprintln(&diagnostics, "查询没有返回一个完整的 JSON 数组")
			} else {
				result.Rows = b
			}
		}
		if resp.Exit == 0 {
			resp.Exit = result.Exit
		}
		if diagnostics.Len() > 0 {
			resp.Errors = append(resp.Errors, fmt.Sprintf("第 %d 条查询: %s", i+1, strings.TrimSpace(diagnostics.String())))
		}
		resp.Results = append(resp.Results, result)
	}
	resp.OK = resp.Exit == 0
	b, err := json.Marshal(resp)
	if err != nil {
		return "", errs.ExitError, []string{"--json-batch: " + err.Error()}
	}
	return string(b) + "\n", resp.Exit, resp.Errors
}

// 先验证整份 AST，再发第一条查询。命令自身的参数错误仍是逐条的非零结果。
func parseBatch(script string) ([][]string, error) {
	file, err := syntax.NewParser().Parse(strings.NewReader(script), "")
	if err != nil {
		return nil, err
	}
	if len(file.Stmts) == 0 {
		return nil, fmt.Errorf("没有查询")
	}
	// expand.Literal 会原地初始化 Config，不能在并发请求间共用默认值。
	cfg := &expand.Config{}
	calls := make([][]string, 0, len(file.Stmts))
	for i, stmt := range file.Stmts {
		call, ok := stmt.Cmd.(*syntax.CallExpr)
		if !ok || stmt.Negated || stmt.Background || stmt.Coprocess || stmt.Disown ||
			len(stmt.Redirs) > 0 || len(call.Assigns) > 0 || len(call.Args) == 0 {
			return nil, fmt.Errorf("第 %d 条不是简单查询", i+1)
		}
		args := make([]string, len(call.Args))
		for j, word := range call.Args {
			if !literalBatchWord(word) {
				return nil, fmt.Errorf("第 %d 条只支持字面量参数，路径可用单引号包围", i+1)
			}
			args[j], err = expand.Literal(cfg, word)
			if err != nil {
				return nil, err
			}
		}
		switch args[0] {
		case "ps", "sys":
		case "svc":
			if len(args) < 2 || (args[1] != "list" && args[1] != "status") {
				return nil, fmt.Errorf("第 %d 条只支持 svc list/status", i+1)
			}
		case "reg":
			if len(args) < 2 || (args[1] != "get" && args[1] != "keys") {
				return nil, fmt.Errorf("第 %d 条只支持 reg get/keys", i+1)
			}
		default:
			return nil, fmt.Errorf("第 %d 条不是支持的只读查询", i+1)
		}
		calls = append(calls, args)
	}
	return calls, nil
}

// 只允许 Bash 的普通引号/拼接，不执行替换，不展开环境变量、通配符或用户目录。
func literalBatchWord(word *syntax.Word) bool {
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if strings.ContainsAny(p.Value, "\\*?[]{}~") {
				return false
			}
		case *syntax.SglQuoted:
			if p.Dollar {
				return false
			}
		case *syntax.DblQuoted:
			if p.Dollar {
				return false
			}
			for _, inner := range p.Parts {
				if _, ok := inner.(*syntax.Lit); !ok {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}
