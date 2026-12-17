package main

import (
	"fmt"
	"os"
	"syscall"
)

var setStdHandle = syscall.NewLazyDLL("kernel32.dll").NewProc("SetStdHandle")

// Called only by the auto-started daemon, before serving requests. Detach both
// Go's os.Stderr and the Win32 standard handle so late diagnostics and runtime
// writes do not target the short-lived launching client's pipe.
func detachStartupStderr() error {
	discard, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("打开后台 daemon 的 stderr (NUL): %w", err)
	}
	// SetStdHandle expects a DWORD, including the signed constant STD_ERROR_HANDLE.
	id := int32(syscall.STD_ERROR_HANDLE)
	if ok, _, callErr := setStdHandle.Call(uintptr(uint32(id)), discard.Fd()); ok == 0 {
		_ = discard.Close()
		return fmt.Errorf("切换后台 daemon 的 stderr: %w", callErr)
	}
	startupPipe := os.Stderr
	os.Stderr = discard
	_ = startupPipe.Close()
	return nil
}
