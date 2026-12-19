// Package scriptbatch 实现 --batch 的输入和结果格式，不持有连接或会话。
package scriptbatch

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const (
	MaxInput = 1 << 20
	maxItems = 256
	// ipc.Response.Out 还会走一次 base64，为 64 MiB 传输帧留足余量。
	maxOutput = 8 << 20
	// Upper bound for the envelope fields surrounding the results array
	// (including a duplicated first_exit and failed_index). Below this margin
	// the per-item accounting is sufficient; the final/stop checks still
	// marshal and enforce the exact total.
	envelopeMetadataSlack = 512
)

// Parse 检查整个外层数组；只验证传输格式，不提前解释单条脚本的语义。
func Parse(raw string) ([]string, error) {
	if len(raw) > MaxInput || !utf8.ValidString(raw) {
		return nil, fmt.Errorf("--batch: 需要不超过 1 MiB 的 UTF-8 输入")
	}
	raw = strings.TrimPrefix(raw, "\uFEFF")
	if err := rejectIsolatedSurrogates(raw); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		return nil, fmt.Errorf("--batch: 需要非空 JSON 字符串数组")
	}
	var scripts []string
	for dec.More() {
		if len(scripts) == maxItems {
			return nil, fmt.Errorf("--batch: 每批最多 %d 条脚本", maxItems)
		}
		var s string
		if err := dec.Decode(&s); err != nil || strings.TrimSpace(s) == "" || strings.ContainsRune(s, 0) {
			return nil, fmt.Errorf("--batch: 第 %d 条必须是非空且不含 NUL 的脚本字符串", len(scripts)+1)
		}
		scripts = append(scripts, s)
	}
	if end, err := dec.Token(); err != nil || end != json.Delim(']') || len(scripts) == 0 {
		return nil, fmt.Errorf("--batch: 需要完整、非空的 JSON 字符串数组")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("--batch: 数组后还有多余内容")
	}
	return scripts, nil
}

func rejectIsolatedSurrogates(raw string) error {
	inString := false
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '"':
			inString = !inString
		case '\\':
			if !inString {
				continue
			}
			if i+1 >= len(raw) {
				return nil
			}
			if raw[i+1] != 'u' {
				i++
				continue
			}
			if i+6 > len(raw) {
				return nil
			}
			v, ok := parseHex4(raw[i+2 : i+6])
			if !ok {
				return nil
			}
			i += 5
			switch {
			case v >= 0xD800 && v <= 0xDBFF:
				if i+7 > len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
					return fmt.Errorf("--batch: 字符串含孤立的 UTF-16 高代理项转义 \\u%04X", v)
				}
				lo, ok := parseHex4(raw[i+3 : i+7])
				if !ok || lo < 0xDC00 || lo > 0xDFFF {
					return fmt.Errorf("--batch: 字符串含孤立的 UTF-16 高代理项转义 \\u%04X", v)
				}
				i += 6
			case v >= 0xDC00 && v <= 0xDFFF:
				return fmt.Errorf("--batch: 字符串含孤立的 UTF-16 低代理项转义 \\u%04X", v)
			}
		}
	}
	return nil
}

func parseHex4(s string) (uint16, bool) {
	if len(s) != 4 {
		return 0, false
	}
	var v uint16
	for i := 0; i < 4; i++ {
		c := s[i]
		var d byte
		switch {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			d = c - 'A' + 10
		default:
			return 0, false
		}
		v = v<<4 | uint16(d)
	}
	return v, true
}

const (
	// EnvelopeVersion 是 --batch --batch-envelope 输出封套的 schema 版本。
	EnvelopeVersion = 1

	// 封套终止原因：completed 表示全部脚本已执行完；其余表示提前停止。
	ReasonCompleted      = "completed"
	ReasonCancelled      = "cancelled"
	ReasonResultOverflow = "result_overflow"
	ReasonResultMissing  = "result_missing"
)

// Envelope 是 --batch --batch-envelope 的版本化结果封套。
//
// results 只包含已拿到完整结果的记录，completed_count == len(results)。
// stopped_at 是停止发生处的 0 基下标（全部完成时为 null）：
//   - execution_uncertain=true：stopped_at 这一条已经启动，但结果缺失（取消/超限/编码失败），
//     副作用可能已经发生；
//   - execution_uncertain=false：stopped_at 这一条尚未启动；其后所有下标都确定未执行。
//
// failed_index 指向 results 中第一条非零退出码，first_exit 是它的退出码（没有非零为 0）。
type Envelope struct {
	Version            int      `json:"version"`
	TotalCount         int      `json:"total_count"`
	CompletedCount     int      `json:"completed_count"`
	StoppedAt          *int     `json:"stopped_at"`
	Reason             string   `json:"reason"`
	Detail             string   `json:"detail,omitempty"`
	ExecutionUncertain bool     `json:"execution_uncertain"`
	FirstExit          int      `json:"first_exit"`
	FailedIndex        *int     `json:"failed_index"`
	Results            []result `json:"results"`
}

type result struct {
	Exit   int      `json:"exit"`
	Stdout *string  `json:"stdout"`
	Binary string   `json:"stdout_base64,omitempty"`
	Errors []string `json:"errors"`
}

// marshalEnvelopeWithinBudget always returns a parseable envelope.  Near the
// limit, completion/stop metadata can add bytes after the per-item accounting
// has passed; compacting the results is safer than returning an empty stdout.
func marshalEnvelopeWithinBudget(env Envelope) ([]byte, bool, error) {
	b, err := json.Marshal(env)
	if err != nil || len(b) <= maxOutput {
		return b, false, err
	}
	compact := env
	compact.Results = []result{}
	compact.CompletedCount = 0
	compact.FirstExit = 0
	compact.FailedIndex = nil
	compact.Detail = ""
	if compact.Reason == "" || compact.Reason == ReasonCompleted {
		compact.Reason = ReasonResultOverflow
		compact.StoppedAt = nil
		compact.ExecutionUncertain = false
	}
	b, err = json.Marshal(compact)
	if err != nil {
		return nil, true, err
	}
	if len(b) > maxOutput {
		return nil, true, fmt.Errorf("compact envelope exceeds 8 MiB (%d bytes)", len(b))
	}
	return b, true, nil
}

// RunEnvelope 与 Run 同样顺序执行脚本，但输出带版本和进度的单个 JSON 对象。
// 旧数组模式（Run）的字节输出保持不变。停止时保留此前已完成的 results，
// 而不是像旧模式那样整批输出为空；未执行与结果缺失由 stopped_at /
// execution_uncertain / completed_count 明确区分。
func RunEnvelope(ctx context.Context, scripts []string, run func(context.Context, string, bool) (string, int, []string)) (string, int, []string) {
	env := Envelope{
		Version:    EnvelopeVersion,
		TotalCount: len(scripts),
		Results:    make([]result, 0, len(scripts)),
	}
	used := 1 // 与旧 Run 的 '[' 预算口径一致，已编码 results 字节数（含分隔逗号）

	stop := func(reason, detail string, at int, uncertain bool) (string, int, []string) {
		idx := at
		env.StoppedAt = &idx
		env.Reason = reason
		env.Detail = detail
		env.ExecutionUncertain = uncertain
		env.CompletedCount = len(env.Results)
		b, compacted, err := marshalEnvelopeWithinBudget(env)
		if err != nil {
			return "", 1, []string{"--batch: 结果封套编码失败: " + err.Error()}
		}
		if compacted {
			return string(b), 1, []string{"--batch: " + detail + " (结果已压缩为最小封套)"}
		}
		return string(b), 1, []string{"--batch: " + detail}
	}

	for i, script := range scripts {
		if err := ctx.Err(); err != nil {
			return stop(ReasonCancelled, fmt.Sprintf("在第 %d 条前取消: %v", i+1, err), i, false)
		}
		out, code, errs := run(ctx, script, false)
		if err := ctx.Err(); err != nil {
			return stop(ReasonCancelled, fmt.Sprintf("第 %d 条已取消: %v", i+1, err), i, true)
		}
		if errs == nil {
			errs = []string{}
		}

		remain := maxOutput - used - 1
		if i != 0 {
			remain--
		}
		overflowDetail := fmt.Sprintf("执行到第 %d 条后结果超过 8 MiB，停止执行；该条可能已执行但结果缺失，后续条未执行，已发生的副作用不会回滚", i+1)
		if len(out) > remain {
			return stop(ReasonResultOverflow, overflowDetail, i, true)
		}
		size := len(out)
		for _, e := range errs {
			size += len(e) + 2
			if size > remain {
				return stop(ReasonResultOverflow, overflowDetail, i, true)
			}
		}
		item := result{Exit: code, Errors: errs}
		if utf8.ValidString(out) {
			item.Stdout = &out
		} else {
			item.Binary = base64.StdEncoding.EncodeToString([]byte(out))
		}
		b, err := json.Marshal(item)
		if err != nil {
			return stop(ReasonResultMissing, fmt.Sprintf("第 %d 条结果编码失败: %v；该条可能已执行但结果缺失，后续条未执行", i+1, err), i, true)
		}
		if len(b) > remain {
			return stop(ReasonResultOverflow, overflowDetail, i, true)
		}
		if i != 0 {
			used++
		}
		used += len(b)
		oldFirstExit, oldFailedIndex := env.FirstExit, env.FailedIndex
		env.Results = append(env.Results, item)
		if env.FirstExit == 0 && code != 0 {
			env.FirstExit = code
			idx := i
			env.FailedIndex = &idx
		}
		// The per-item estimate above intentionally avoids a large marshal on
		// every iteration, but JSON escaping and envelope metadata add bytes.
		// Only check the exact envelope near the limit; otherwise a large
		// near-limit batch would re-marshal every prior result for each item.
		if used > maxOutput-envelopeMetadataSlack {
			if encoded, marshalErr := json.Marshal(env); marshalErr != nil {
				env.Results = env.Results[:len(env.Results)-1]
				env.FirstExit, env.FailedIndex = oldFirstExit, oldFailedIndex
				return stop(ReasonResultMissing, fmt.Sprintf("第 %d 条结果编码失败: %v；该条可能已执行但结果缺失，后续条未执行", i+1, marshalErr), i, true)
			} else if len(encoded) > maxOutput {
				env.Results = env.Results[:len(env.Results)-1]
				env.FirstExit, env.FailedIndex = oldFirstExit, oldFailedIndex
				return stop(ReasonResultOverflow, overflowDetail, i, true)
			}
		}
	}

	env.Reason = ReasonCompleted
	env.CompletedCount = len(env.Results)
	b, compacted, err := marshalEnvelopeWithinBudget(env)
	if err != nil {
		return "", 1, []string{"--batch: 结果封套编码失败: " + err.Error()}
	}
	if compacted {
		return string(b), 1, []string{"--batch: 结果封套超过 8 MiB，已返回最小可解析封套"}
	}
	return string(b), env.FirstExit, nil
}

// Run 在同一个会话的队列内顺序执行。不把脚本拼接成一段源码，不重放已执行的项。
// 普通脚本失败不阻断后续项，最终退出码采用第一个非零值。
func Run(ctx context.Context, scripts []string, run func(context.Context, string, bool) (string, int, []string)) (string, int, []string) {
	var doc strings.Builder
	doc.WriteByte('[')
	code := 0
	for i, script := range scripts {
		if err := ctx.Err(); err != nil {
			return "", 1, []string{fmt.Sprintf("--batch: 在第 %d 条前取消: %v", i+1, err)}
		}
		out, exit, errs := run(ctx, script, false)
		if err := ctx.Err(); err != nil {
			return "", 1, []string{fmt.Sprintf("--batch: 第 %d 条已取消: %v", i+1, err)}
		}
		if code == 0 {
			code = exit
		}
		if errs == nil {
			errs = []string{}
		}
		tooBig := func() (string, int, []string) {
			return "", 1, []string{fmt.Sprintf("--batch: 执行到第 %d 条后结果超过 8 MiB，停止执行；已发生的副作用不会回滚", i+1)}
		}
		remaining := maxOutput - doc.Len() - 1
		if i != 0 {
			remaining--
		}
		if len(out) > remaining {
			return tooBig()
		}
		size := len(out)
		for _, e := range errs {
			size += len(e) + 2
			if size > remaining {
				return tooBig()
			}
		}
		item := result{Exit: exit, Errors: errs}
		// stdout 是字节流；不用 encoding/json 的无效 UTF-8 置换破坏原字节。
		if utf8.ValidString(out) {
			item.Stdout = &out
		} else {
			item.Binary = base64.StdEncoding.EncodeToString([]byte(out))
		}
		b, err := json.Marshal(item)
		if err != nil {
			return "", 1, []string{fmt.Sprintf("--batch: 第 %d 条结果编码失败: %v", i+1, err)}
		}
		if len(b) > remaining {
			return tooBig()
		}
		if i != 0 {
			doc.WriteByte(',')
		}
		doc.Write(b)
	}
	doc.WriteByte(']')
	return doc.String(), code, nil
}
