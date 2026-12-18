package ipc

import "testing"

func TestValidateSessionNameRejectsControls(t *testing.T) {
	for _, name := range []string{"line\nbreak", "tab\tname", "carriage\r", "esc\x1b[31m", "nul\x00", string([]byte{0xff})} {
		if err := ValidateSessionName(name); err == nil {
			t.Fatalf("含控制字符/非法 UTF-8 的会话名应被拒绝: %q", name)
		}
	}
	for _, name := range []string{"", "build-中文", "space name", "emoji-🚀"} {
		if err := ValidateSessionName(name); err != nil {
			t.Fatalf("合法会话名不应被拒绝 %q: %v", name, err)
		}
	}
}
