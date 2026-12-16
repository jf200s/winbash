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
)

// Parse 检查整个外层数组；只验证传输格式，不提前解释单条脚本的语义。
func Parse(raw string) ([]string, error) {
	if len(raw) > MaxInput || !utf8.ValidString(raw) {
		return nil, fmt.Errorf("--batch: 需要不超过 1 MiB 的 UTF-8 输入")
	}
	dec := json.NewDecoder(strings.NewReader(strings.TrimPrefix(raw, "\uFEFF")))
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

type result struct {
	Exit   int      `json:"exit"`
	Stdout *string  `json:"stdout"`
	Binary string   `json:"stdout_base64,omitempty"`
	Errors []string `json:"errors"`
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
