package scriptbatch

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
)

// CompressionZlib is the first opt-in batch response encoding. The wire name
// intentionally includes the version so a future codec cannot be mis-decoded.
const CompressionZlib = "zlib-json-v1"

const (
	compressionThreshold = 4 << 10
	maxCompressedBytes   = 64 << 20
)

var ErrInvalidCompressedBatch = errors.New("scriptbatch: invalid compressed batch payload")

// CompressEnvelope applies an opt-in, lossless transport encoding. It never
// changes the logical batch budget: callers must budget the JSON before calling.
// The returned payload is base64-ready binary; false means identity is smaller.
func CompressEnvelope(raw []byte, encoding string) ([]byte, bool, error) {
	if encoding == "" {
		return raw, false, nil
	}
	if encoding != CompressionZlib {
		return nil, false, fmt.Errorf("unsupported batch compression %q", encoding)
	}
	if len(raw) < compressionThreshold {
		return raw, false, nil
	}
	var buf bytes.Buffer
	zw, err := zlib.NewWriterLevel(&buf, zlib.BestSpeed)
	if err != nil {
		return nil, false, err
	}
	if _, err = zw.Write(raw); err != nil {
		_ = zw.Close()
		return nil, false, err
	}
	if err = zw.Close(); err != nil {
		return nil, false, err
	}
	// Include the JSON/base64 field overhead in the decision. A compressed
	// response which is not smaller is deliberately sent as identity.
	if base64.StdEncoding.EncodedLen(buf.Len())+64 >= base64.StdEncoding.EncodedLen(len(raw)) || buf.Len() > maxCompressedBytes {
		return raw, false, nil
	}
	return buf.Bytes(), true, nil
}

// DecompressEnvelope validates declared size and the zlib checksum while
// bounding allocation. It rejects trailing bytes and compressed bombs.
func DecompressEnvelope(payload []byte, encoding string, uncompressed int) ([]byte, error) {
	if encoding != CompressionZlib || uncompressed <= 0 || uncompressed > MaxInput*8 {
		return nil, ErrInvalidCompressedBatch
	}
	if len(payload) == 0 || len(payload) > maxCompressedBytes {
		return nil, ErrInvalidCompressedBatch
	}
	all := bytes.NewReader(payload)
	zr, err := zlib.NewReader(all)
	if err != nil {
		return nil, ErrInvalidCompressedBatch
	}
	out, err := io.ReadAll(io.LimitReader(zr, int64(uncompressed)+1))
	closeErr := zr.Close()
	if err != nil || closeErr != nil || len(out) != uncompressed || all.Len() != 0 {
		return nil, ErrInvalidCompressedBatch
	}
	return out, nil
}
