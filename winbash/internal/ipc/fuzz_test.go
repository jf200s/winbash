package ipc

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func FuzzReadMessage(f *testing.F) {
	var valid bytes.Buffer
	if err := WriteMessage(&valid, []byte(`{"op":"run"}`)); err != nil {
		f.Fatal(err)
	}
	second, _ := Encode(Request{Proto: ProtoVersion, Op: "run", Script: "echo hi"})
	var two bytes.Buffer
	if err := WriteMessage(&two, []byte("a")); err != nil {
		f.Fatal(err)
	}
	if err := WriteMessage(&two, second); err != nil {
		f.Fatal(err)
	}
	var zero [4]byte
	var maxHdr [4]byte
	binary.LittleEndian.PutUint32(maxHdr[:], maxMessageBytes)
	var overHdr [4]byte
	binary.LittleEndian.PutUint32(overHdr[:], maxMessageBytes+1)

	f.Add([]byte{})
	f.Add(zero[:])
	f.Add(maxHdr[:])
	f.Add(overHdr[:])
	f.Add(valid.Bytes())
	f.Add(two.Bytes())
	f.Add(valid.Bytes()[:3])
	f.Add(append([]byte{5, 0, 0, 0}, []byte("ab")...))

	f.Fuzz(func(t *testing.T, data []byte) {
		r := bytes.NewReader(data)
		for {
			before := r.Len()
			n, err := ReadFrameHeader(r)
			if err != nil {
				return
			}
			if n == 0 || n > maxMessageBytes {
				t.Fatalf("ReadFrameHeader 接受了非法长度 %d", n)
			}
			payload, err := ReadFramePayload(r, n)
			if err != nil {
				return
			}
			if uint32(len(payload)) != n {
				t.Fatalf("payload 长度 %d 与帧头 %d 不一致", len(payload), n)
			}
			if r.Len() >= before {
				t.Fatalf("解析一帧没有消费字节: before=%d after=%d", before, r.Len())
			}
		}
	})
}

func FuzzWriteReadMessage(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("x"))
	f.Add([]byte(`{"op":"run","script":"echo hi"}`))
	f.Add([]byte{0, 0xff, 0xfe, 0x80})
	f.Fuzz(func(t *testing.T, payload []byte) {
		var buf bytes.Buffer
		err := WriteMessage(&buf, payload)
		if len(payload) == 0 {
			if err == nil || buf.Len() != 0 {
				t.Fatalf("空帧: err=%v written=%d", err, buf.Len())
			}
			return
		}
		if len(payload) > maxMessageBytes {
			t.Skip()
		}
		if err != nil {
			t.Fatalf("合法长度写出失败: %v", err)
		}
		got, err := ReadMessage(&buf)
		if err != nil {
			t.Fatalf("读回失败: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("往返不一致: got %x want %x", got, payload)
		}
	})
}

func FuzzRequestJSON(f *testing.F) {
	valid, _ := Encode(Request{
		Proto:     ProtoVersion,
		Op:        "run",
		Script:    "echo hi",
		Args:      []string{"a"},
		StdinMode: StdinStream,
		StdinLen:  StdinUntilEOF,
	})
	f.Add(valid)
	f.Add([]byte(`{}`))
	f.Add([]byte(`null`))
	f.Add([]byte(`{"proto":6,"args":"not-array"}`))
	f.Add([]byte(`{"script":"x"} trailing`))
	f.Fuzz(func(t *testing.T, data []byte) {
		req, err := DecodeRequest(data)
		if err != nil {
			return
		}
		out, err := Encode(req)
		if err != nil {
			t.Fatalf("已解码请求无法编码: %v", err)
		}
		if _, err := DecodeRequest(out); err != nil {
			t.Fatalf("编码结果无法再次解码: %v\n%s", err, out)
		}
	})
}
