package winprobe

import (
	"testing"
)

func TestDecodeProbeOutput(t *testing.T) {
	const wantPath = "D:\\工具\\Git"
	// “工具” in CP936, not UTF-8. Hold both code pages explicit so the
	// test covers Chinese installations even on an English Windows CI runner.
	const gbkPath = "D:\\\xb9\xa4\xbe\xdf\\Git"
	const regPrefix = "    InstallPath    REG_SZ    "
	const whereSuffix = "\\cmd\\git.exe\r\n"
	for _, tt := range []struct {
		desc, name, raw, want string
		consoleCP, oemCP      uintptr
	}{
		{"reg uses the console code page", "reg", regPrefix + gbkPath + "\r\n", regPrefix + wantPath + "\r\n", 936, 437},
		{"where uses OEM without a console", "where", gbkPath + whereSuffix, wantPath + whereSuffix, 0, 936},
		{"where can fall back from UTF-8 to OEM", "where", gbkPath + whereSuffix, wantPath + whereSuffix, 65001, 936},
		{"git preserves UTF-8", "git", wantPath + "\\libexec\r\n", wantPath + "\\libexec\r\n", 936, 936},
		{"git can fall back to the native code page", "git", gbkPath, wantPath, 0, 936},
		{"native CP437 is not guessed as UTF-8", "where", "C:\\\xc2\xa9\\git.exe", "C:\\┬⌐\\git.exe", 0, 437},
		{"UTF-16LE BOM", "reg", "\xff\xfeD\x00:\x00\\\x00\xe5\x5d\x77\x51", "D:\\工具", 936, 936},
		{"UTF-8 BOM", "reg", "\xef\xbb\xbf" + wantPath, wantPath, 936, 936},
		{"invalid bytes do not make a candidate", "reg", gbkPath, "", 65001, 65001},
	} {
		t.Run(tt.desc, func(t *testing.T) {
			if got := decodeOutput(tt.name, []byte(tt.raw), tt.consoleCP, tt.oemCP); got != tt.want {
				t.Fatalf("decodeOutput = %q, want %q", got, tt.want)
			}
		})
	}
}
