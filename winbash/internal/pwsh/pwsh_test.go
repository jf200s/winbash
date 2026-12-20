package pwsh

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 计划里的 3 个用例照抄自 plan Task 7;后面几条是本轮补的,
// 补的理由写在各自注释里。

func startConn(t *testing.T) *Conn {
	t.Helper()
	c, err := Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestPwshRunReturnsJson(t *testing.T) {
	c := startConn(t)
	out, err := c.Run(context.Background(), "42")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "42" {
		t.Fatalf("got %q", out)
	}
}

func TestPwshRunKeepsSessionState(t *testing.T) {
	c := startConn(t)
	if _, err := c.Run(context.Background(), "$x = 41"); err != nil {
		t.Fatal(err)
	}
	out, err := c.Run(context.Background(), "$x + 1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "42" {
		t.Fatalf("state lost across calls: %q", out)
	}
}

func TestPwshRunReportsPowerShellErrorWithoutZeroExit(t *testing.T) {
	// spec 第 7 节：修掉 non-terminating error 仍返回 0
	c := startConn(t)
	_, err := c.Run(context.Background(), "throw 'boom'")
	if err == nil {
		t.Fatal("expected an error for a throwing script")
	}
}

// non-terminating error 才是 PowerShell 最危险的形态:默认不改退出码,
// 上层会以为成功了。这条钉住「它必须变成 error」。
func TestPwshNonTerminatingErrorBecomesError(t *testing.T) {
	c := startConn(t)
	_, err := c.Run(context.Background(), "Get-Item 'C:\\definitely-not-here-winbash-xyz'")
	if err == nil {
		t.Fatal("non-terminating error slipped through as success")
	}
	if !strings.Contains(err.Error(), "definitely-not-here-winbash-xyz") {
		t.Fatalf("error should name the offending path: %v", err)
	}
}

// 同一条错误只能报一次。实测 `Get-Service -Name 不存在 -ErrorAction Stop` 的终止错误
// 会同时出现在 catch 与 $Error 里,不去重就会报两遍 —— 使用者会以为有两处错误。
func TestPwshTerminatingErrorReportedOnce(t *testing.T) {
	c := startConn(t)
	_, err := c.Run(context.Background(), "Get-Service -Name definitely-not-a-service-xyz -ErrorAction Stop")
	if err == nil {
		t.Fatal("expected an error")
	}
	if n := strings.Count(err.Error(), "definitely-not-a-service-xyz"); n != 1 {
		t.Fatalf("error message mentions the service %d times (want 1): %v", n, err)
	}
}

// ConvertTo-Json 对**单元素**数组会退化成对象,调用方拿到的形状会随数据条数变化。
// 那正是「值保证」要消灭的歧义:条数不该改变结构。
func TestPwshSingleElementIsStillJsonArray(t *testing.T) {
	c := startConn(t)
	// 「单元素数组」要活着穿过 PowerShell 的输出流,只能靠 -NoEnumerate ——
	// 默认它会把这层数组展开掉。命令里显式写出来,是因为这正是要钉的形状。
	out, err := c.Run(context.Background(), "$a = @([ordered]@{ Id = 7 }); Write-Output -NoEnumerate $a")
	if err != nil {
		t.Fatal(err)
	}

	var arr []map[string]any
	if err := json.Unmarshal([]byte(out), &arr); err != nil {
		t.Fatalf("out is not a JSON array: %v (%q)", err, out)
	}
	if len(arr) != 1 {
		t.Fatalf("want 1 record, got %d: %q", len(arr), out)
	}
	if _, ok := arr[0]["Id"]; !ok {
		t.Fatalf("record lost its Id field: %q", out)
	}

	// 多元素也必须是同一个形状。
	out, err = c.Run(context.Background(), "Get-Process | Select-Object -First 3 -Property Id")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &arr); err != nil {
		t.Fatalf("multi-record out is not a JSON array: %v (%q)", err, out)
	}
	if len(arr) != 3 {
		t.Fatalf("want 3 records, got %d: %q", len(arr), out)
	}
}

// 形状由脚本的输出流决定(PowerShell 语义),引擎只保证「永远是合法 JSON」。
// 标量就是标量 —— 引擎不替调用方把它包装成数组,那会掩盖调用方的写法错误。
func TestPwshScalarStaysScalar(t *testing.T) {
	c := startConn(t)
	out, err := c.Run(context.Background(), "'hello'")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != `"hello"` {
		t.Fatalf("want a JSON string, got %q", out)
	}
}

// 值保证的另一半:任何输出不得带 ANSI 色码。pwsh 在终端里会自动上色,
// 而 winbash 的 pwsh 没有终端 —— 这条断言把「没有终端」这个前提钉住,
// 免得将来有人给它接上 ConPTY 时忘了同时关掉颜色。
func TestPwshOutputHasNoAnsiColors(t *testing.T) {
	c := startConn(t)
	out, err := c.Run(context.Background(), "Get-Process | Select-Object -First 1 -Property Id,ProcessName")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "\x1b") {
		t.Fatalf("ANSI escape leaked into the output: %q", out)
	}
}

// Close 之后 Run 必须立刻报错,不能挂起等待一个已经不在的引擎。
func TestPwshRunAfterCloseFailsInsteadOfHanging(t *testing.T) {
	c, err := Start()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := c.Run(context.Background(), "42")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error after Close")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run hung after Close")
	}
}

// 超时必须被尊重,而且超时后连接要明确失效 —— 不能留着半帧继续用。
func TestPwshRunHonorsContextDeadline(t *testing.T) {
	c := startConn(t)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := c.Run(ctx, "Start-Sleep -Seconds 30"); err == nil {
		t.Fatal("expected a deadline error")
	}

	// 会话已经作废:再问一次应当立刻得到错误,而不是读到上一条命令留下的半帧。
	_, err := c.Run(context.Background(), "42")
	if err == nil {
		t.Fatal("session should be marked dead after a timeout")
	}
}

// Pid 是给 --status 与排错用的:必须暴露 pwsh 子进程的真实 pid,而不是 0。
func TestPwshPidIsTheChildProcessPid(t *testing.T) {
	c := startConn(t)
	if got := c.Pid(); got <= 0 {
		t.Fatalf("Pid() = %d, want the child's pid", got)
	}
}

// Calls 是状态展示的计数来源。Start 的握手 ping 走同一条 call 路径,
// 也算一次请求 —— 所以新会话从 1 起步,每次 Run 再 +1。这是账本的真实口径,
// 在这里钉死,免得有人按「只数业务调用」的直觉误改断言。
func TestPwshCallsCountsHandshakeAndEveryRequest(t *testing.T) {
	c := startConn(t)
	if got := c.Calls(); got != 1 {
		t.Fatalf("fresh session Calls() = %d, want 1 (the handshake ping)", got)
	}
	if _, err := c.Run(context.Background(), "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Run(context.Background(), "2"); err != nil {
		t.Fatal(err)
	}
	if got := c.Calls(); got != 3 {
		t.Fatalf("Calls() = %d, want 3 (handshake + 2 runs)", got)
	}
}

// 失效是单向的:活着的会话 Dead 必须是 false;Close 之后必须变成 true,
// 让调用方(② 层的 psEngine)能据此重建而不是接着用。
func TestPwshDeadFlipsOnlyAfterClose(t *testing.T) {
	c := startConn(t)
	if c.Dead() {
		t.Fatal("fresh session reported dead")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !c.Dead() {
		t.Fatal("closed session still reported alive")
	}
}

// 协议是 4 字节小端长度 + 载荷(包注释与 pwshx 共用的约定)。把字节布局直接钉住:
// 端序搞反或改格式会在这里被抓住,而不是等到跨进程才失步。
func TestWireFrameIsLittleEndianLengthPlusBody(t *testing.T) {
	var buf bytes.Buffer
	if err := writeFrame(&buf, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	got := buf.Bytes()
	if len(got) != 6 {
		t.Fatalf("frame is %d bytes, want 4-byte header + 2-byte body", len(got))
	}
	if got[0] != 2 || got[1] != 0 || got[2] != 0 || got[3] != 0 {
		t.Fatalf("length prefix is not little-endian 2: %v", got[:4])
	}
	body, err := readFrame(bufio.NewReader(&buf))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "hi" {
		t.Fatalf("readFrame recovered %q, want %q", body, "hi")
	}
}

type shortFrameWriter struct {
	buf  bytes.Buffer
	step int
}

func (w *shortFrameWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.step > 0 && len(p) > w.step {
		p = p[:w.step]
	}
	return w.buf.Write(p)
}

func TestWriteFrameCompletesShortSuccessfulWrites(t *testing.T) {
	for _, step := range []int{1, 3} {
		w := &shortFrameWriter{step: step}
		if err := writeFrame(w, []byte("hello")); err != nil {
			t.Fatalf("step=%d: %v", step, err)
		}
		got := w.buf.Bytes()
		if len(got) != 9 || !bytes.Equal(got[4:], []byte("hello")) {
			t.Fatalf("step=%d: frame=%q", step, got)
		}
	}
}

type zeroFrameWriter struct{}

func (zeroFrameWriter) Write([]byte) (int, error) { return 0, nil }

func TestWriteFrameRejectsZeroProgress(t *testing.T) {
	if err := writeFrame(zeroFrameWriter{}, []byte("x")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("want io.ErrShortWrite, got %v", err)
	}
}

type frameErrorWriter struct{ err error }

func (w frameErrorWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return 1, w.err
}

func TestWriteFramePreservesWriteError(t *testing.T) {
	sentinel := errors.New("boom")
	if err := writeFrame(frameErrorWriter{err: sentinel}, []byte("abc")); !errors.Is(err, sentinel) {
		t.Fatalf("want sentinel write error, got %v", err)
	}
}

func TestWriteFrameRejectsInvalidRequestSize(t *testing.T) {
	for _, body := range [][]byte{nil, make([]byte, maxFrameBytes+1)} {
		var buf bytes.Buffer
		if err := writeFrame(&buf, body); err == nil {
			t.Fatalf("body length %d was accepted", len(body))
		}
		if buf.Len() != 0 {
			t.Fatalf("invalid body length %d wrote %d bytes", len(body), buf.Len())
		}
	}
}

// blockedWriteCloser models a StdinPipe whose child stopped reading. Close
// unblocks Write, matching os/exec's pipe behavior without requiring pwsh on
// the test host.
type blockedWriteCloser struct {
	closed chan struct{}
	once   sync.Once
	closer io.Closer
}

func (w *blockedWriteCloser) Write([]byte) (int, error) {
	<-w.closed
	return 0, io.ErrClosedPipe
}

func (w *blockedWriteCloser) Close() error {
	w.once.Do(func() { close(w.closed) })
	if w.closer != nil {
		return w.closer.Close()
	}
	return nil
}

func TestWriteFrameContextHonorsDeadlineWhenWriterBlocks(t *testing.T) {
	w := &blockedWriteCloser{closed: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()

	started := time.Now()
	err := writeFrameContext(ctx, w, []byte("request"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline error, got %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("blocked write ignored context for %s", elapsed)
	}
	select {
	case <-w.closed:
		// The cancellation hook must close the pipe to wake writeFrame.
	case <-time.After(time.Second):
		t.Fatal("context cancellation did not close the blocked writer")
	}
}

func TestPwshCallHonorsDeadlineWhenStdinWriteBlocks(t *testing.T) {
	c := startConn(t)
	c.stdin = &blockedWriteCloser{closed: make(chan struct{}), closer: c.stdin}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	started := time.Now()
	_, err := c.call(ctx, request{Op: "run", Script: "1"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline error from blocked stdin, got %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("blocked stdin ignored context for %s", elapsed)
	}
	if !c.Dead() {
		t.Fatal("blocked write must invalidate the connection")
	}
}

// 0 长度或超上限的帧长说明对端已经失步(脚本往主机流写了东西),必须报错 ——
// 绝不能把垃圾字节当 JSON 解析。长度虚报(要 10 字节只来 3 字节)同理,
// 且按 io.ReadFull 的语义应得到 ErrUnexpectedEOF。
func TestReadFrameRejectsGarbageFrames(t *testing.T) {
	frame := func(n uint32, body ...byte) *bytes.Buffer {
		var b bytes.Buffer
		var hdr [4]byte
		binary.LittleEndian.PutUint32(hdr[:], n)
		b.Write(hdr[:])
		b.Write(body)
		return &b
	}
	if _, err := readFrame(bufio.NewReader(frame(0))); err == nil {
		t.Fatal("zero-length frame must be rejected")
	}
	if _, err := readFrame(bufio.NewReader(frame(maxFrameBytes + 1))); err == nil {
		t.Fatal("over-limit frame must be rejected")
	}
	if _, err := readFrame(bufio.NewReader(frame(10, 'a', 'b', 'c'))); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated frame must be ErrUnexpectedEOF, got %v", err)
	}
}

// tailBuffer 的存在理由:留排错线索但不吃内存 —— 超过 limit 的旧内容必须被丢掉,
// 只留最后 limit 字节。hint 把多行 stderr 折成一行附在错误信息里;
// 没有内容时必须给空串,不能往错误里塞无意义的空提示。
func TestTailBufferKeepsOnlyLastBytesAndHintJoinsLines(t *testing.T) {
	tail := &tailBuffer{limit: 8}
	if _, err := tail.Write([]byte("abcdefghij")); err != nil {
		t.Fatal(err)
	}
	if got := tail.buf.String(); got != "cdefghij" {
		t.Fatalf("kept %q, want the last 8 bytes %q", got, "cdefghij")
	}

	if hint := (&tailBuffer{limit: 8}).hint(); hint != "" {
		t.Fatalf("empty stderr must not produce a hint, got %q", hint)
	}

	full := &tailBuffer{limit: stderrKeep}
	if _, err := full.Write([]byte("line one\nline two\n")); err != nil {
		t.Fatal(err)
	}
	hint := full.hint()
	if !strings.HasPrefix(hint, "\n         pwsh stderr: ") {
		t.Fatalf("hint must be prefixed for error-message appending, got %q", hint)
	}
	if !strings.Contains(hint, "line one | line two") {
		t.Fatalf("hint must join stderr lines with \" | \", got %q", hint)
	}
}

// —— unset:快照里消失的名字必须从常驻引擎里删掉 ——
//
// 修前的形态:`unset X` 之后 ① 层的快照里没有 X 了,但常驻引擎的进程环境是它**启动
// 那一刻**继承的、再加上以前每次同步设进去的 —— 于是 `pwsh -c '$env:X'` 仍给旧值,
// 与真 bash 相反。
//
// 边界(刻意不做):只删**本引擎通过 env 字段注入过**的名字。引擎启动时继承的系统变量
// 不在快照里,「快照里没有就全删」会把它们误伤。

// 快照里消失的名字必须被**删掉**,而不是设成空串 —— 空串仍然 `Test-Path Env:X`,
// 那是另一种"看起来对"。
func TestRunInEnvUnsetsNamesMissingFromSnapshot(t *testing.T) {
	c := startConn(t)
	ctx := context.Background()

	if _, err := c.RunInEnv(ctx, "", []string{"WB_UNSET_A=1", "WB_UNSET_B=2"}, "$env:WB_UNSET_A"); err != nil {
		t.Fatal(err)
	}
	out, err := c.RunInEnv(ctx, "", []string{"WB_UNSET_B=2"}, "$env:WB_UNSET_A")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "null" {
		t.Fatalf("快照里已经没有 WB_UNSET_A 了,引擎却还看得到它: %q", out)
	}

	// 必须是真删:留着空串的话 `Test-Path Env:X` 仍是 True。
	out, err = c.RunInEnv(ctx, "", []string{"WB_UNSET_B=2"}, "Test-Path Env:WB_UNSET_A")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "false" {
		t.Fatalf("WB_UNSET_A 只是被设成了空串,并没有删掉: %q", out)
	}
}

// 反向边界:从未注入过的名字一律不动 —— 引擎继承的系统变量不在快照里,
// 全删会把它们误伤(issue 建议的"快照里没有就全删"就栽在这里)。
func TestRunInEnvKeepsNamesItNeverInjected(t *testing.T) {
	c := startConn(t)
	ctx := context.Background()

	if _, err := c.Run(ctx, "[Environment]::SetEnvironmentVariable('WB_UNSET_NEVER','kept')"); err != nil {
		t.Fatal(err)
	}
	out, err := c.RunInEnv(ctx, "", []string{"WB_UNSET_OTHER=1"}, "$env:WB_UNSET_NEVER")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != `"kept"` {
		t.Fatalf("本引擎从未注入过的 WB_UNSET_NEVER 被删了: %q", out)
	}
}

// Windows 环境变量名不区分大小写:`export x=1` 之后 `unset X` 必须删得掉,
// 反过来快照里换成另一个大小写时又绝不能当成"消失"去删。
func TestRunInEnvUnsetComparesNamesCaseInsensitively(t *testing.T) {
	c := startConn(t)
	ctx := context.Background()

	for _, tc := range []struct{ injected, next string }{
		{"WB_UNSET_CI_A", "wb_unset_ci_a"},
		{"wb_unset_ci_b", "WB_UNSET_CI_B"},
	} {
		if _, err := c.RunInEnv(ctx, "", []string{tc.injected + "=1"}, "1"); err != nil {
			t.Fatal(err)
		}
		out, err := c.RunInEnv(ctx, "", []string{tc.next + "=2"}, "$env:"+tc.injected)
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(out) != `"2"` {
			t.Fatalf("注入 %q 后快照给的是 %q,引擎却把它删了(名字比较大小写敏感?): %q", tc.injected, tc.next, out)
		}
	}

	// 反方向:换个大小写之后从快照里消失,照样要删得掉。
	if _, err := c.RunInEnv(ctx, "", []string{"WB_UNSET_CI_A=1"}, "1"); err != nil {
		t.Fatal(err)
	}
	out, err := c.RunInEnv(ctx, "", []string{"WB_UNSET_OTHER=1"}, "$env:WB_UNSET_CI_A")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "null" {
		t.Fatalf("WB_UNSET_CI_A 已经不在快照里,引擎却还看得到: %q", out)
	}
}

// env == nil 是 Run / RunIn 的契约:不干预、也不动记账。
func TestRunInEnvNilEnvNeitherDeletesNorForgets(t *testing.T) {
	c := startConn(t)
	ctx := context.Background()

	if _, err := c.RunInEnv(ctx, "", []string{"WB_UNSET_RUN=1"}, "1"); err != nil {
		t.Fatal(err)
	}

	// 不干预:变量原样留着。
	out, err := c.Run(ctx, "$env:WB_UNSET_RUN")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != `"1"` {
		t.Fatalf("Run(env == nil) 干预了引擎: %q", out)
	}

	// 不清空记账:下一次带 env 的调用仍然必须把它删掉。
	out, err = c.RunInEnv(ctx, "", []string{}, "$env:WB_UNSET_RUN")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "null" {
		t.Fatalf("Run 把注入记录清掉了,后续 unset 删不掉 WB_UNSET_RUN: %q", out)
	}
}

// 引擎重建 = 一个全新的 Conn:注入记录必须为空,上一个引擎设过的名字不能带过来。
func TestFreshEngineStartsWithNoInjectedNames(t *testing.T) {
	ctx := context.Background()

	old := startConn(t)
	if _, err := old.RunInEnv(ctx, "", []string{"WB_UNSET_REBUILD=1"}, "1"); err != nil {
		t.Fatal(err)
	}
	// 让旧引擎失效 —— 与 ② 层 psEngine 判定重建走的是同一条路(超时即单向失效)。
	deadline, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := old.RunIn(deadline, "", "Start-Sleep -Seconds 30"); err == nil {
		t.Fatal("预期超时")
	}
	if !old.Dead() {
		t.Fatal("旧引擎应当已经失效")
	}

	fresh := startConn(t)
	if _, err := fresh.Run(ctx, "[Environment]::SetEnvironmentVariable('WB_UNSET_REBUILD','kept')"); err != nil {
		t.Fatal(err)
	}
	out, err := fresh.RunInEnv(ctx, "", []string{"WB_UNSET_OTHER=1"}, "$env:WB_UNSET_REBUILD")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != `"kept"` {
		t.Fatalf("新引擎删掉了一个自己从未注入过的名字(注入记录跨引擎泄漏?): %q", out)
	}
}

// `=C:` 这类 Windows 内部项(i <= 0)既设不进去也不该动:它们不能进注入记录,
// 否则下一份快照里"没有它们"时会被当成待删名字送下去。
//
// 这里**直接断言记账本身**,而不是只看「有没有报错」。后者对「把 i > 0 改成 i >= 0」
// 那种变异是假绿:那样 `=C:=x` 会以空名进记录,而 session.ps1 的空名检查会把它吞掉,
// 调用照样成功(评审实测)。空名键才是那个变异真正留下的痕迹。
func TestRunInEnvIgnoresInternalNamesWhenTrackingInjected(t *testing.T) {
	c := startConn(t)
	ctx := context.Background()

	if _, err := c.RunInEnv(ctx, "", []string{"=C:=x", "WB_UNSET_INTERNAL=1"}, "1"); err != nil {
		t.Fatalf("带 =C: 内部项的快照不该报错: %v", err)
	}

	c.injectedMu.Lock()
	got := c.injected
	c.injectedMu.Unlock()
	if len(got) != 1 {
		t.Fatalf("注入记录里应只有 WB_UNSET_INTERNAL 一个名字,实得 %d 个: %v", len(got), got)
	}
	if _, hasEmpty := got[""]; hasEmpty {
		t.Fatalf("`=C:=x` 以空名的形式进了注入记录: %v", got)
	}
	if _, ok := got["WB_UNSET_INTERNAL"]; !ok {
		t.Fatalf("注入记录里没有 WB_UNSET_INTERNAL: %v", got)
	}

	// 下一份快照里 =C: 必然不在,但它从来没进记录 —— 不该被当成待删名字送下去。
	if _, err := c.RunInEnv(ctx, "", []string{"WB_UNSET_INTERNAL=1"}, "1"); err != nil {
		t.Fatalf("=C: 内部项被当成了待删名字送进了引擎: %v", err)
	}
}

// 删除失败必须**响亮**:与设置失败同一条底线 —— 写进 errors 并让本次调用失败,
// 不得静默跳过(否则脚本会读到一个"看起来对"的旧值)。
//
// 正常调用链永远送不出含 `=` 的名字(envNames 按第一个 = 切,`i <= 0` 的条目根本不进
// 注入记录),所以这里直接构造请求来逼出引擎侧那一支:Windows 的 .NET 明确拒绝
// 名字里带等号,于是 session.ps1 的 catch 会被真正触发。
func TestUnsetFailureIsReportedAndFailsTheCall(t *testing.T) {
	c := startConn(t)
	_, err := c.call(context.Background(), request{
		Op:     "run",
		Script: "1",
		Unset:  []string{"A=B"},
	})
	if err == nil {
		t.Fatal("删除失败被静默吞掉了")
	}
	if !strings.Contains(err.Error(), "cannot unset environment variable") {
		t.Fatalf("错误没有点名是删除失败: %v", err)
	}
}

// 「找不到解释器」是 Windows 上最典型的翻车形态:PATH 里没有 pwsh 时,
// 必须按候选路径找到本机安装;全都落空才退回裸名字 "pwsh.exe"(让 exec 报自己的错)。
func TestFindPwshFindsKnownInstallsWhenPathMisses(t *testing.T) {
	t.Setenv("PATH", "")
	p := findPwsh()
	if p == "" {
		t.Fatal("findPwsh returned an empty path")
	}
	if _, err := os.Stat(p); err != nil && p != "pwsh.exe" {
		t.Fatalf("findPwsh returned %q, which is neither an existing file nor the fallback name", p)
	}
}

func TestFindPwshUsesExistingCandidateAndSkipsDirectories(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", "")
	pf := filepath.Join(root, "pf")
	la := filepath.Join(root, "la")
	t.Setenv("ProgramFiles", pf)
	t.Setenv("LOCALAPPDATA", la)
	t.Setenv("USERPROFILE", filepath.Join(root, "up"))

	if err := os.MkdirAll(filepath.Join(pf, "PowerShell", "7", "pwsh.exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if p, ok := FindPwsh(); ok {
		t.Fatalf("directory candidate accepted: %q", p)
	}

	want := filepath.Join(la, "Microsoft", "WindowsApps", "pwsh.exe")
	if err := os.MkdirAll(filepath.Dir(want), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, ok := FindPwsh()
	if !ok || !strings.EqualFold(got, want) {
		t.Fatalf("FindPwsh()=(%q,%v) want (%q,true)", got, ok, want)
	}
}

// 模拟已发出但没有回复的握手：截住帧，写时才取消，避免落入发送前的取消分支。
type stalledPing struct {
	io.Closer
	cancel context.CancelFunc
}

func (w stalledPing) Write(p []byte) (int, error) {
	w.cancel()
	return len(p), nil
}

func TestPwshCanceledPingDoesNotRequireJob(t *testing.T) {
	c := startConn(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.stdin = stalledPing{c.stdin, cancel}
	c.job.Close() // 若误用 Prepare 或 Terminate，会报告 os.ErrClosed。
	_, err := c.call(ctx, request{Op: "ping"})
	if !errors.Is(err, context.Canceled) || errors.Is(err, os.ErrClosed) || !c.Dead() {
		t.Fatalf("握手取消应直接废弃引擎，不操作执行 Job: %v", err)
	}
}

func TestPwshCanceledBeforeDispatchKeepsSession(t *testing.T) {
	c := startConn(t)
	if _, err := c.Run(t.Context(), "$x = 42; $env:WB_NEVER_SENT = 'keep'"); err != nil {
		t.Fatal(err)
	}
	pid, calls := c.Pid(), c.Calls()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.RunInEnv(ctx, "", []string{"WB_NEVER_SENT=changed"}, "$x = -1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("应返回取消: %v", err)
	}
	if c.Dead() || c.Calls() != calls {
		t.Fatal("未发送的请求不能废弃引擎或计入 Calls")
	}
	if out, err := c.RunInEnv(t.Context(), "", []string{"WB_PRESENT=1"}, "if ($env:WB_NEVER_SENT -eq 'keep') { $x }"); err != nil || strings.TrimSpace(out) != "42" || c.Pid() != pid {
		t.Fatalf("未发送的请求不能影响后续命令: %q, %v", out, err)
	}
}
