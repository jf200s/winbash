package ipc

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestEndpointContentIsUnifiedTwoLineFormat(t *testing.T) {
	got := EndpointContent("127.0.0.1:62615", "abc123")
	if want := "127.0.0.1:62615\nabc123\n"; string(got) != want {
		t.Fatalf("EndpointContent = %q, want %q", got, want)
	}
}

func TestWriteReadMessageRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	payload := []byte(`{"script":"echo hi"}`)
	if err := WriteMessage(&buf, payload); err != nil {
		t.Fatal(err)
	}
	got, err := ReadMessage(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("got %q want %q", got, payload)
	}
}

func TestReadMessageRejectsZeroLength(t *testing.T) {
	var buf bytes.Buffer
	buf.Write([]byte{0, 0, 0, 0})
	if _, err := ReadMessage(&buf); err == nil {
		t.Fatal("expected error for zero length")
	}
}

func TestWriteMessageRejectsEmptyWithoutWriting(t *testing.T) {
	var buf bytes.Buffer
	err := WriteMessage(&buf, nil)
	if err == nil {
		t.Fatal("空 payload 必须被拒")
	}
	if !strings.Contains(err.Error(), "bad frame length 0") {
		t.Fatalf("错误文本应与读端一致: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("空帧失败时不应写出字节: %d", buf.Len())
	}
	if err := WriteMessage(&buf, []byte{}); err == nil || buf.Len() != 0 {
		t.Fatalf("零长度切片同样拒绝且不写: err=%v len=%d", err, buf.Len())
	}
}

func TestReadMessageTruncatedFrames(t *testing.T) {
	full := func(payload []byte) []byte {
		var b bytes.Buffer
		if err := WriteMessage(&b, payload); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}([]byte(`{"op":"run"}`))
	for _, n := range []int{0, 1, 3, 4, 5, len(full) - 1} {
		if _, err := ReadMessage(bytes.NewReader(full[:n])); err == nil {
			t.Fatalf("截断到 %d 字节仍被接受", n)
		}
	}
}

func TestReadMessageTwoFramesSequentially(t *testing.T) {
	var buf bytes.Buffer
	first := []byte(`{"n":1}`)
	second := []byte(`{"n":2}`)
	if err := WriteMessage(&buf, first); err != nil {
		t.Fatal(err)
	}
	if err := WriteMessage(&buf, second); err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]byte{first, second} {
		got, err := ReadMessage(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("got %q want %q", got, want)
		}
	}
	if buf.Len() != 0 {
		t.Fatalf("读完两帧后应无剩余: %d", buf.Len())
	}
}

type discardCounter struct{ n int }

func (w *discardCounter) Write(p []byte) (int, error) {
	w.n += len(p)
	return len(p), nil
}

func TestFrameLengthBoundary(t *testing.T) {
	header := func(n uint32) []byte {
		var hdr [4]byte
		binary.LittleEndian.PutUint32(hdr[:], n)
		return hdr[:]
	}
	if _, err := ReadFrameHeader(bytes.NewReader(header(maxMessageBytes))); err != nil {
		t.Fatalf("上限长度头应被接受: %v", err)
	}
	if _, err := ReadFrameHeader(bytes.NewReader(header(maxMessageBytes + 1))); err == nil {
		t.Fatal("上限+1 长度头必须被拒绝")
	}

	payload := bytes.Repeat([]byte{'x'}, maxMessageBytes)
	var out discardCounter
	if err := WriteMessage(&out, payload); err != nil {
		t.Fatalf("恰好上限的帧应能写出: %v", err)
	}
	if out.n != 4+maxMessageBytes {
		t.Fatalf("写出字节数=%d want %d", out.n, 4+maxMessageBytes)
	}
	if err := WriteMessage(&out, append(payload, 'x')); !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("超限一字节必须返回 ErrPayloadTooLarge: %v", err)
	}
	if out.n != 4+maxMessageBytes {
		t.Fatalf("超限失败不应写出字节: %d", out.n)
	}

	got, err := ReadMessage(io.MultiReader(bytes.NewReader(header(maxMessageBytes)),
		bytes.NewReader(payload)))
	if err != nil {
		t.Fatalf("恰好上限的帧应能读回: %v", err)
	}
	if len(got) != maxMessageBytes || got[0] != 'x' || got[len(got)-1] != 'x' {
		t.Fatalf("边界 payload 损坏: len=%d", len(got))
	}
}

func TestProtocolJSONRoundTrips(t *testing.T) {
	req := Request{
		Proto:     ProtoVersion,
		Token:     "tok",
		Op:        "run",
		Script:    "echo 中文\n\ttab\x00nul",
		Cwd:       `C:\目录 空格`,
		JSON:      true,
		StrictCwd: true,
		StdinMode: StdinStream,
		StdinLen:  StdinUntilEOF,
		TimeoutMS: 1234,
		Fresh:     true,
		Session:   "build",
		Args:      []string{"", "a b", `q"uote`, "参数"},
	}
	b, err := Encode(req)
	if err != nil {
		t.Fatal(err)
	}
	gotReq, err := DecodeRequest(b)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotReq, req) {
		t.Fatalf("请求往返不一致:\n got=%+v\nwant=%+v", gotReq, req)
	}
	resp := Response{
		Proto:  ProtoVersion,
		OK:     true,
		Out:    []byte{0, 0xff, 0xfe, 'A'},
		Errors: []string{"e1", "错误"},
		Exit:   7,
		Auth:   true,
	}
	b, err = EncodeResponse(resp)
	if err != nil {
		t.Fatal(err)
	}
	gotResp, err := DecodeResponse(b)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotResp, resp) {
		t.Fatalf("响应往返不一致:\n got=%+v\nwant=%+v", gotResp, resp)
	}
}

func TestEncodeDecodeKeepsScriptVerbatim(t *testing.T) {
	// 中文与换行必须原样往返
	script := "cd 'D:\\work\\中文 目录'\necho 中文\n"
	b, err := Encode(Request{Script: script})
	if err != nil {
		t.Fatal(err)
	}
	var got Request
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Script != script {
		t.Fatalf("script mangled: %q", got.Script)
	}
}

func TestResponseOutSurvivesBinaryBytes(t *testing.T) {
	// Review Focus 第 4 条：非法 UTF-8 字节必须原样往返，不得被替换成 U+FFFD
	raw := []byte{0x00, 0xff, 0xfe, 0x80, 0x41}
	b, err := json.Marshal(Response{OK: true, Out: raw})
	if err != nil {
		t.Fatal(err)
	}
	var got Response
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Out, raw) {
		t.Fatalf("binary mangled: %v", got.Out)
	}
}

// 超长帧必须能被**识别**出来,而不只是一句文本错误。
//
// 为什么值得一个哨兵错误:client 侧要根据它决定"这条失败要不要重试"。超长帧
// 重发一次还是超长,而重试路径会先删端口文件、再 spawn 一个新 daemon ——
// 为一个必然失败的原因把健康的 daemon 干掉。靠字符串匹配判定太脆(文案一改
// 就静默失效),所以用 errors.Is。
func TestWriteMessageReportsOversizeAsSentinel(t *testing.T) {
	var buf bytes.Buffer
	// 比上限多一个字节。不真分配 64MiB 以上再写:WriteMessage 先判长度再写。
	huge := make([]byte, maxMessageBytes+1)
	err := WriteMessage(&buf, huge)
	if err == nil {
		t.Fatal("超过单帧上限的 payload 必须报错")
	}
	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("errors.Is(err, ErrPayloadTooLarge) = false, err = %v", err)
	}
	// 错误文本要保持修前的措辞(有测试/文档按它对照)。
	if !strings.Contains(err.Error(), "ipc: payload too large") {
		t.Fatalf("错误文本变了: %q", err.Error())
	}
	// 失败时一个字节都不该写出去 —— 否则对端会看到半帧。
	if buf.Len() != 0 {
		t.Fatalf("超长帧不该写出任何字节, got %d", buf.Len())
	}
}

// shortSuccessWriter 每次最多写 step 字节并返回 nil error，模拟 io.Writer 允许的短写成功。
type shortSuccessWriter struct {
	buf  bytes.Buffer
	step int
}

func (w *shortSuccessWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.step > 0 && len(p) > w.step {
		p = p[:w.step]
	}
	return w.buf.Write(p)
}

func TestWriteMessageCompletesShortSuccessfulWrites(t *testing.T) {
	payload := []byte(`{"script":"echo hi"}`)
	for _, step := range []int{1, 3} {
		w := &shortSuccessWriter{step: step}
		if err := WriteMessage(w, payload); err != nil {
			t.Fatalf("step=%d: %v", step, err)
		}
		got, err := ReadMessage(&w.buf)
		if err != nil {
			t.Fatalf("step=%d: 读取失败: %v", step, err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("step=%d: got %q want %q", step, got, payload)
		}
	}
}

type zeroProgressWriter struct{}

func (zeroProgressWriter) Write([]byte) (int, error) { return 0, nil }

func TestWriteMessageRejectsZeroProgress(t *testing.T) {
	if err := WriteMessage(zeroProgressWriter{}, []byte("x")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("应返回 io.ErrShortWrite, got %v", err)
	}
}

type badCountWriter struct{}

func (badCountWriter) Write(p []byte) (int, error) { return len(p) + 1, nil }

func TestWriteMessageRejectsInvalidWriteCount(t *testing.T) {
	if err := WriteMessage(badCountWriter{}, []byte("x")); err == nil {
		t.Fatal("非法写入计数必须报错")
	}
}

type errorAfterPartialWriter struct{ err error }

func (w errorAfterPartialWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return 1, w.err
}

func TestWriteMessagePreservesWriteError(t *testing.T) {
	sentinel := errors.New("boom")
	err := WriteMessage(errorAfterPartialWriter{err: sentinel}, []byte("abc"))
	if !errors.Is(err, sentinel) {
		t.Fatalf("应保留底层写错误, got %v", err)
	}
}

func TestReadFrameHeaderAndPayloadAreSeparatelyBounded(t *testing.T) {
	payload := []byte("hello")
	var buf bytes.Buffer
	if err := WriteMessage(&buf, payload); err != nil {
		t.Fatal(err)
	}
	n, err := ReadFrameHeader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if n != uint32(len(payload)) {
		t.Fatalf("header length=%d want %d", n, len(payload))
	}
	if buf.Len() != len(payload) {
		t.Fatalf("ReadFrameHeader 不应消费 payload, 剩余 %d 字节", buf.Len())
	}
	got, err := ReadFramePayload(&buf, n)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %q want %q", got, payload)
	}
}

func TestReadFrameHeaderRejectsOversizeBeforeAllocation(t *testing.T) {
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], maxMessageBytes+1)
	if _, err := ReadFrameHeader(bytes.NewReader(hdr[:])); err == nil {
		t.Fatal("超限帧头必须被拒绝")
	}
	if _, err := ReadFramePayload(bytes.NewReader(nil), 0); err == nil {
		t.Fatal("零长度 payload 必须被拒绝")
	}
	if _, err := ReadFramePayload(bytes.NewReader(nil), maxMessageBytes+1); err == nil {
		t.Fatal("超限 payload 必须被拒绝")
	}
}
