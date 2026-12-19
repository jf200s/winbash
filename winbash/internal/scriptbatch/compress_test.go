package scriptbatch

import (
	"bytes"
	"testing"
)

func TestCompressEnvelopeRoundTripAndIdentity(t *testing.T) {
	raw := bytes.Repeat([]byte(`{"version":1,"results":[{"stdout":"aaaaaaaaaaaaaaaa"}]}`), 512)
	compressed, ok, err := CompressEnvelope(raw, CompressionZlib)
	if err != nil || !ok {
		t.Fatalf("compress: ok=%v err=%v", ok, err)
	}
	got, err := DecompressEnvelope(compressed, CompressionZlib, len(raw))
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("round trip: %v equal=%v", err, bytes.Equal(got, raw))
	}
}

func TestCompressEnvelopeIdentityFallbacks(t *testing.T) {
	// Encoding empty or payload below the threshold stays identity.
	raw := []byte("small payload")
	for _, encoding := range []string{"", CompressionZlib} {
		got, ok, err := CompressEnvelope(raw, encoding)
		if err != nil || ok || !bytes.Equal(got, raw) {
			t.Fatalf("encoding %q: ok=%v err=%v got=%q", encoding, ok, err, got)
		}
	}

	// Incompressible bytes above the threshold must also stay identity when
	// base64-encoded compressed output would not be smaller.
	incompressible := make([]byte, 8<<10)
	var x uint64 = 0x9e3779b97f4a7c15
	for i := range incompressible {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		incompressible[i] = byte(x)
	}
	got, ok, err := CompressEnvelope(incompressible, CompressionZlib)
	if err != nil || ok || !bytes.Equal(got, incompressible) {
		t.Fatalf("incompressible payload: ok=%v err=%v equal=%v", ok, err, bytes.Equal(got, incompressible))
	}
}

func TestDecompressEnvelopeRejectsCorruptionAndBounds(t *testing.T) {
	raw := bytes.Repeat([]byte("x"), 32<<10)
	p, ok, err := CompressEnvelope(raw, CompressionZlib)
	if err != nil || !ok {
		t.Fatal("fixture did not compress")
	}
	for i, bad := range [][]byte{p[:len(p)-1], append(append([]byte{}, p...), 1)} {
		if _, err := DecompressEnvelope(bad, CompressionZlib, len(raw)); err == nil {
			t.Fatalf("case %d accepted", i)
		}
	}
	if _, err := DecompressEnvelope(p, CompressionZlib, len(raw)-1); err == nil {
		t.Fatal("size mismatch accepted")
	}
	if _, err := DecompressEnvelope(p, CompressionZlib, MaxInput*8+1); err == nil {
		t.Fatal("oversize declared length accepted")
	}
	concat := append(append([]byte{}, p...), p...)
	if _, err := DecompressEnvelope(concat, CompressionZlib, len(raw)); err == nil {
		t.Fatal("concatenated streams accepted")
	}
}

func TestCompressEnvelopeRequiresKnownEncoding(t *testing.T) {
	raw := bytes.Repeat([]byte("x"), 8<<10)
	if _, _, err := CompressEnvelope(raw, "unknown-v1"); err == nil {
		t.Fatal("unknown encoding accepted")
	}
	p, ok, err := CompressEnvelope(raw, CompressionZlib)
	if err != nil || !ok {
		t.Fatal("fixture did not compress")
	}
	if _, err := DecompressEnvelope(p, "unknown-v1", len(raw)); err == nil {
		t.Fatal("unknown decompression encoding accepted")
	}
}
