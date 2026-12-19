package shell

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func syntheticPE(dll string, tail int) []byte {
	const (
		peOff     = 0x40
		optSize   = 0xe0
		rawPtr    = 0x200
		sectionVA = 0x1000
		rawSize   = 0x200
	)
	buf := make([]byte, rawPtr+rawSize+tail)
	copy(buf, "MZ")
	binary.LittleEndian.PutUint32(buf[0x3c:], peOff)
	copy(buf[peOff:], "PE\x00\x00")
	coff := peOff + 4
	binary.LittleEndian.PutUint16(buf[coff+2:], 1)        // NumberOfSections
	binary.LittleEndian.PutUint16(buf[coff+16:], optSize) // SizeOfOptionalHeader
	opt := coff + 20
	binary.LittleEndian.PutUint16(buf[opt:], 0x10b) // PE32
	binary.LittleEndian.PutUint32(buf[opt+92:], 2)  // NumberOfRvaAndSizes
	dd := opt + 96
	binary.LittleEndian.PutUint32(buf[dd+8:], sectionVA)
	binary.LittleEndian.PutUint32(buf[dd+12:], 40)
	sec := opt + optSize
	binary.LittleEndian.PutUint32(buf[sec+12:], sectionVA)
	binary.LittleEndian.PutUint32(buf[sec+16:], rawSize)
	binary.LittleEndian.PutUint32(buf[sec+20:], rawPtr)
	binary.LittleEndian.PutUint32(buf[rawPtr+12:], sectionVA+0x28)
	copy(buf[rawPtr+0x28:], dll)
	return buf
}

type countingReaderAt struct {
	r    *bytes.Reader
	read int
}

type cacheFileInfo struct {
	name string
	size int64
	mod  time.Time
}

func (f cacheFileInfo) Name() string       { return f.name }
func (f cacheFileInfo) Size() int64        { return f.size }
func (f cacheFileInfo) Mode() os.FileMode  { return 0o700 }
func (f cacheFileInfo) ModTime() time.Time { return f.mod }
func (f cacheFileInfo) IsDir() bool        { return false }
func (f cacheFileInfo) Sys() any           { return nil }

func TestMSYSBinaryCacheIsBounded(t *testing.T) {
	c := newMSYSBinaryCache()
	mod := time.Now()
	for i := 0; i < maxMSYSBinaryCacheEntries+1; i++ {
		path := filepath.Join("cache", strconv.Itoa(i))
		c.store(path, cacheFileInfo{name: path, mod: mod}, i%2 == 0)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if got := len(c.entries); got != maxMSYSBinaryCacheEntries {
		t.Fatalf("cache entries=%d want %d", got, maxMSYSBinaryCacheEntries)
	}
	if _, ok := c.entries[filepath.Join("cache", "0")]; ok {
		t.Fatal("least-recently-used cache entry was not evicted")
	}
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.read += n
	return n, err
}

func TestImportedDLLsBoundedReadIndependentOfFileSize(t *testing.T) {
	for _, tail := range []int{0, 4 << 20} {
		data := syntheticPE("msys-2.0.dll", tail)
		r := &countingReaderAt{r: bytes.NewReader(data)}
		got := importedDLLsFrom(r, int64(len(data)))
		if len(got) != 1 || got[0] != "msys-2.0.dll" {
			t.Fatalf("tail=%d imports=%q", tail, got)
		}
		if r.read > 2048 {
			t.Fatalf("tail=%d read %d bytes, want bounded PE metadata reads", tail, r.read)
		}
	}
}

func TestMSYSBinaryCacheInvalidatesOnFileChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.exe")
	write := func(data []byte, mod time.Time) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Now().Add(-time.Hour)
	write(syntheticPE("msys-2.0.dll", 0), base)
	if !isMSYSBinary(path) {
		t.Fatal("synthetic MSYS PE was not detected")
	}
	write(syntheticPE("kernel32.dll", 32), base.Add(time.Second))
	if isMSYSBinary(path) {
		t.Fatal("cache did not invalidate after size/content change")
	}
	write(syntheticPE("cygwin1.dll", 0), base.Add(2*time.Second))
	if !isMSYSBinary(path) {
		t.Fatal("cache did not detect new MSYS import")
	}
	// Same size, different mtime/content: must also invalidate.
	write(syntheticPE("kernel32.dll", 0), base.Add(3*time.Second))
	if isMSYSBinary(path) {
		t.Fatal("cache did not invalidate after same-size content/mtime change")
	}
}

func TestSyntheticPENonPEFallback(t *testing.T) {
	if got := importedDLLs([]byte("not a pe")); got != nil {
		t.Fatalf("non-PE imports = %q", got)
	}
	truncated := syntheticPE("msys-2.0.dll", 0)[:0x150]
	if got := importedDLLs(truncated); got != nil {
		t.Fatalf("truncated PE imports = %q", got)
	}
	if !strings.Contains(string(syntheticPE("msys-2.0.dll", 0)), "msys-2.0.dll") {
		t.Fatal("fixture lost DLL name")
	}
}

func TestImportedDLLsRejectsMalformedImportDirectory(t *testing.T) {
	t.Run("missing directory count", func(t *testing.T) {
		data := syntheticPE("msys-2.0.dll", 0)
		binary.LittleEndian.PutUint32(data[0x58+92:], 1)
		if got := importedDLLs(data); got != nil {
			t.Fatalf("imports=%q, want nil", got)
		}
	})
	t.Run("zero directory size", func(t *testing.T) {
		data := syntheticPE("msys-2.0.dll", 0)
		binary.LittleEndian.PutUint32(data[0x58+96+12:], 0)
		if got := importedDLLs(data); got != nil {
			t.Fatalf("imports=%q, want nil", got)
		}
	})
	t.Run("virtual tail has no file bytes", func(t *testing.T) {
		data := syntheticPE("msys-2.0.dll", 0)
		binary.LittleEndian.PutUint32(data[0x58+0xe0+8:], 0x400)
		binary.LittleEndian.PutUint32(data[0x58+96+8:], 0x1300)
		if got := importedDLLs(data); got != nil {
			t.Fatalf("imports=%q, want nil", got)
		}
	})
	t.Run("unterminated DLL name", func(t *testing.T) {
		data := syntheticPE("msys-2.0.dll", 0)
		for i := 0x200 + 0x28; i < len(data); i++ {
			data[i] = 'x'
		}
		if got := importedDLLs(data); got != nil {
			t.Fatalf("imports=%q, want nil", got)
		}
	})
}
