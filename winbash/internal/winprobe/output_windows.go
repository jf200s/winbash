// Package winprobe reads Windows command output used by both Git Bash probes.
package winprobe

import (
	"bytes"
	"context"
	"encoding/binary"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

const (
	probeTimeout      = 5 * time.Second
	createNoWindow    = 0x08000000
	mbErrInvalidChars = 0x00000008
)

var (
	kernel32        = syscall.NewLazyDLL("kernel32.dll")
	getConsoleCP    = kernel32.NewProc("GetConsoleOutputCP")
	getOEMCP        = kernel32.NewProc("GetOEMCP")
	multiByteToWide = kernel32.NewProc("MultiByteToWideChar")
)

// Output runs a probe without a visible window. Failed commands and undecodable
// output add no candidates; both callers retain their own fallback behavior.
func Output(name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	return OutputContext(ctx, name, args...)
}

// OutputContext is Output bounded by the caller's deadline. It is shared by the
// Git root probe so its fallback command stays inside the total probe budget.
func OutputContext(ctx context.Context, name string, args ...string) string {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	// These are code pages of the caller and system, not metadata from
	// the detached child or the stdout pipe.
	consoleCP, _, _ := getConsoleCP.Call()
	oemCP, _, _ := getOEMCP.Call()
	return decodeOutput(name, out, consoleCP, oemCP)
}

func decodeOutput(name string, out []byte, consoleCP, oemCP uintptr) string {
	if bytes.HasPrefix(out, []byte{0xef, 0xbb, 0xbf}) {
		if utf8.Valid(out[3:]) {
			return string(out[3:])
		}
		return ""
	}
	var order binary.ByteOrder
	switch {
	case bytes.HasPrefix(out, []byte{0xff, 0xfe}):
		order = binary.LittleEndian
	case bytes.HasPrefix(out, []byte{0xfe, 0xff}):
		order = binary.BigEndian
	}
	if order != nil {
		out = out[2:]
		if len(out)%2 != 0 {
			return ""
		}
		units := make([]uint16, len(out)/2)
		for i := range units {
			units[i] = order.Uint16(out[i*2:])
		}
		return string(utf16.Decode(units))
	}

	// With no BOM, the source encoding is not identifiable from bytes alone.
	// Prefer valid UTF-8 for Git, which can emit UTF-8 independently of the
	// Windows code page. For reg/where, prefer Win32 code pages instead:
	// some legacy byte sequences are also valid UTF-8.
	if strings.EqualFold(name, "git") && utf8.Valid(out) {
		return string(out)
	}
	// Use the caller's console CP first, then the system OEM CP if the
	// caller has no console or strict decoding fails. If both would decode
	// to different valid text, the first successful decode wins.
	if decoded, ok := fromCodePage(out, consoleCP); ok {
		return decoded
	}
	if oemCP != consoleCP {
		if decoded, ok := fromCodePage(out, oemCP); ok {
			return decoded
		}
	}
	return ""
}

func fromCodePage(out []byte, cp uintptr) (string, bool) {
	if cp == 0 {
		return "", false // 0 would ask the API for the ANSI CP, not "no console".
	}
	if len(out) == 0 {
		return "", true
	}
	size, _, _ := multiByteToWide.Call(cp, mbErrInvalidChars, uintptr(unsafe.Pointer(&out[0])), uintptr(len(out)), 0, 0)
	if size == 0 {
		return "", false
	}
	buf := make([]uint16, int(size))
	n, _, _ := multiByteToWide.Call(cp, mbErrInvalidChars, uintptr(unsafe.Pointer(&out[0])),
		uintptr(len(out)), uintptr(unsafe.Pointer(&buf[0])), size)
	if n != size {
		return "", false
	}
	return string(utf16.Decode(buf)), true
}
