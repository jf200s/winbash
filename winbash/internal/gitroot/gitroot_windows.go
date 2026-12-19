// Package gitroot locates the Git Bash usr\bin directory shared by the shell
// search path and the MSYS mount table.
package gitroot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"winbash/internal/winpath"
	"winbash/internal/winprobe"
)

const (
	// ProbeBudget caps the entire dynamic probe, including the git fallback.
	ProbeBudget = 5 * time.Second

	maxAncestors          = 5
	maxRegistryValueBytes = 1 << 20

	regSZ            = 1
	rrfRTAny         = 0x0000ffff
	rrfNoExpand      = 0x10000000
	rrfSubKeyWOW6464 = 0x00010000
	rrfSubKeyWOW6432 = 0x00020000
	gitForWindowsKey = `SOFTWARE\GitForWindows`
	installPathValue = "InstallPath"
)

var (
	advapi32         = syscall.NewLazyDLL("advapi32.dll")
	procRegGetValueW = advapi32.NewProc("RegGetValueW")

	// Static candidates ① and ② stay ahead of every dynamic source.
	staticCandidates = []string{
		`C:\Program Files\Git\usr\bin`,
		`C:\Program Files (x86)\Git\usr\bin`,
	}

	registryKeys = []struct {
		root   uintptr
		subkey string
	}{
		{uintptr(syscall.HKEY_LOCAL_MACHINE), gitForWindowsKey},
		{uintptr(syscall.HKEY_CURRENT_USER), gitForWindowsKey},
	}
)

// Probe resolves the first usable Git Bash usr\bin. Fields are injectable for
// tests; New returns the production probe.
type Probe struct {
	Static   []string
	Registry func(root uintptr, subkey string) (typ uint32, value string)
	Path     func() string
	Output   func(ctx context.Context, name string, args ...string) string
	Getenv   func(string) string

	once sync.Once
	dir  string
}

var defaultProbe = New()

// Default returns the shared production probe used by both shell and builtins,
// so the dynamic probe runs at most once per process.
func Default() *Probe {
	return defaultProbe
}

// New returns a probe using the real registry, process PATH, and git fallback.
func New() *Probe {
	return &Probe{
		Static:   append([]string(nil), staticCandidates...),
		Registry: ReadRegistryInstallPath,
		Path:     func() string { return os.Getenv("PATH") },
		Output:   winprobe.OutputContext,
		Getenv:   os.Getenv,
	}
}

// Resolve returns the first usable usr\bin in fixed order:
//
//	① C:\Program Files\Git\usr\bin
//	② C:\Program Files (x86)\Git\usr\bin
//	③ HKLM/HKCU SOFTWARE\GitForWindows InstallPath (REG_SZ only)
//	④ git.exe found by direct PATH traversal, then ancestor usr\bin
//	⑤ git --exec-path fallback, then ancestor usr\bin
//	⑥ Scoop / Winget common locations
//
// Each candidate is verified before moving on, so a hit short-circuits later
// sources; the dynamic result is cached for the lifetime of the probe.
func (p *Probe) Resolve() string {
	for _, dir := range p.Static {
		if HasGitBash(dir) {
			return dir
		}
	}
	p.once.Do(func() {
		p.dir = p.resolveDynamic()
	})
	return p.dir
}

func (p *Probe) resolveDynamic() string {
	ctx, cancel := context.WithTimeout(context.Background(), ProbeBudget)
	defer cancel()

	if p.Registry != nil {
		for _, key := range registryKeys {
			typ, root := p.Registry(key.root, key.subkey)
			if typ != regSZ || root == "" {
				continue
			}
			dir := filepath.Join(root, `usr`, `bin`)
			if HasGitBash(dir) {
				return dir
			}
		}
	}

	if p.Path != nil {
		for _, entry := range winpath.Split(p.Path()) {
			if entry == "" {
				continue
			}
			exe := filepath.Join(entry, "git.exe")
			if st, err := os.Stat(exe); err != nil || st.IsDir() {
				continue
			}
			for _, dir := range usrBinUnderAncestors(filepath.Dir(exe)) {
				if HasGitBash(dir) {
					return dir
				}
			}
		}
	}

	if p.Output != nil && time.Until(deadlineOf(ctx)) > 0 {
		out := p.Output(ctx, "git", "--exec-path")
		for _, pth := range parseExecPathOutput(out) {
			for _, dir := range usrBinUnderAncestors(pth) {
				if HasGitBash(dir) {
					return dir
				}
			}
		}
	}

	getenv := p.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	for _, dir := range scoopWingetUsrBins(getenv) {
		if HasGitBash(dir) {
			return dir
		}
	}
	return ""
}

func deadlineOf(ctx context.Context) time.Time {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline
	}
	return time.Now().Add(ProbeBudget)
}

// HasGitBash reports whether dir is a real Git Bash usr\bin: the directory
// exists and contains bash.exe.
func HasGitBash(dir string) bool {
	if dir == "" {
		return false
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return false
	}
	st, err := os.Stat(filepath.Join(dir, "bash.exe"))
	return err == nil && !st.IsDir()
}

// usrBinUnderAncestors lists <ancestor>\usr\bin from dir upwards, stopping
// after maxAncestors levels or at the volume root.
func usrBinUnderAncestors(dir string) []string {
	var out []string
	for i := 0; i < maxAncestors && dir != ""; i++ {
		out = append(out, filepath.Join(dir, `usr\bin`))
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return out
}

// parseExecPathOutput returns the first non-empty line of git --exec-path.
func parseExecPathOutput(out string) []string {
	for _, line := range strings.Split(out, "\n") {
		if v := strings.TrimSpace(line); v != "" {
			return []string{v}
		}
	}
	return nil
}

func scoopWingetUsrBins(getenv func(string) string) []string {
	var out []string
	appendUnique := func(dir string) {
		if dir == "" {
			return
		}
		for _, old := range out {
			if strings.EqualFold(filepath.Clean(old), filepath.Clean(dir)) {
				return
			}
		}
		out = append(out, dir)
	}
	// Scoop's installer supports overriding the per-user root with SCOOP and
	// the global root with SCOOP_GLOBAL. Prefer those explicit roots, while
	// retaining the documented USERPROFILE fallback when SCOOP is unset.
	if scoop := strings.TrimSpace(getenv("SCOOP")); scoop != "" {
		appendUnique(filepath.Join(scoop, `apps`, `git`, `current`, `usr`, `bin`))
	} else if up := strings.TrimSpace(getenv("USERPROFILE")); up != "" {
		appendUnique(filepath.Join(up, `scoop`, `apps`, `git`, `current`, `usr`, `bin`))
	}
	if global := strings.TrimSpace(getenv("SCOOP_GLOBAL")); global != "" {
		appendUnique(filepath.Join(global, `apps`, `git`, `current`, `usr`, `bin`))
	}
	if la := strings.TrimSpace(getenv("LOCALAPPDATA")); la != "" {
		appendUnique(filepath.Join(la, `Programs`, `Git`, `usr`, `bin`))
	}
	return out
}

// ReadRegistryInstallPath reads InstallPath with RegGetValueW. Only REG_SZ is
// accepted; RRF_NOEXPAND plus the explicit type check rejects REG_EXPAND_SZ and
// other value types instead of guessing or executing reg.exe.
func ReadRegistryInstallPath(root uintptr, subkey string) (uint32, string) {
	return probeRegistryInstallPath(func(view uint32) (uint32, string) {
		return readRegistryInstallPath(root, subkey, view)
	})
}

// probeRegistryInstallPath tries the native view, then both explicit WOW64
// views. Git for Windows may be installed by a 32-bit installer on a 64-bit
// host, and RegGetValue's default view follows the bitness of this process.
// Keep REG_SZ-only behavior: a valid REG_EXPAND_SZ must not be guessed or
// expanded by the shell.
func probeRegistryInstallPath(read func(view uint32) (uint32, string)) (uint32, string) {
	var lastType uint32
	for _, view := range []uint32{0, rrfSubKeyWOW6464, rrfSubKeyWOW6432} {
		typ, value := read(view)
		if typ == regSZ && value != "" {
			return typ, value
		}
		if typ != 0 {
			lastType = typ
		}
	}
	return lastType, ""
}

func readRegistryInstallPath(root uintptr, subkey string, view uint32) (uint32, string) {
	subkeyPtr, err := syscall.UTF16PtrFromString(subkey)
	if err != nil {
		return 0, ""
	}
	valuePtr, err := syscall.UTF16PtrFromString(installPathValue)
	if err != nil {
		return 0, ""
	}

	var typ, size uint32
	r1, _, _ := procRegGetValueW.Call(
		root,
		uintptr(unsafe.Pointer(subkeyPtr)),
		uintptr(unsafe.Pointer(valuePtr)),
		uintptr(rrfRTAny|rrfNoExpand|view),
		uintptr(unsafe.Pointer(&typ)),
		0,
		uintptr(unsafe.Pointer(&size)),
	)
	if r1 != 0 && r1 != uintptr(syscall.ERROR_MORE_DATA) {
		return 0, ""
	}
	if typ != regSZ || size == 0 || size > maxRegistryValueBytes {
		return typ, ""
	}

	buf := make([]uint16, int(size)/2+1)
	outSize := uint32(len(buf) * 2)
	r2, _, _ := procRegGetValueW.Call(
		root,
		uintptr(unsafe.Pointer(subkeyPtr)),
		uintptr(unsafe.Pointer(valuePtr)),
		uintptr(rrfRTAny|rrfNoExpand|view),
		uintptr(unsafe.Pointer(&typ)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&outSize)),
	)
	if r2 != 0 || int(outSize) > len(buf)*2 {
		return 0, ""
	}
	n := int(outSize) / 2
	if n > len(buf) {
		n = len(buf)
	}
	return typ, regSZString(typ, buf[:n])
}

func regSZString(typ uint32, buf []uint16) string {
	if typ != regSZ || len(buf) == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf)
}
