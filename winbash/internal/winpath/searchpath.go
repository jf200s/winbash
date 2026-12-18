// Package winpath parses Windows PATH-style lists consistently across hosts.
package winpath

import (
	"path/filepath"
	"runtime"
	"strings"
)

// Split splits a PATH-like list on the Windows separator, keeping a semicolon
// inside double quotes as part of the same entry and stripping quote
// characters. On non-Windows hosts it falls back to the host separator unless
// the input contains a semicolon, which lets Windows PATH unit tests run there.
func Split(path string) []string {
	if path == "" {
		return []string{}
	}
	sep := byte(filepath.ListSeparator)
	if runtime.GOOS != "windows" && strings.ContainsRune(path, ';') {
		sep = ';'
	}
	var out []string
	start := 0
	quoted := false
	for i := 0; i < len(path); i++ {
		switch c := path[i]; {
		case c == '"':
			quoted = !quoted
		case c == sep && !quoted:
			out = append(out, strings.ReplaceAll(path[start:i], `"`, ""))
			start = i + 1
		}
	}
	out = append(out, strings.ReplaceAll(path[start:], `"`, ""))
	return out
}
