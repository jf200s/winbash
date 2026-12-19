package shell

import (
	"os"
	"path/filepath"
	"strings"

	"winbash/internal/gitroot"
	"winbash/internal/winpath"
)

// BuildSearchPath 构造 ③ 层的搜索路径:Git Bash 的 usr\bin **在最前**,后面跟真实 PATH。
//
// 顺序不是小事 —— 这是语料扫描实测出来的:
// Windows 的 System32 里也有 `sort.exe` 与 `find.exe`,而它们与 Unix 同名工具**语义完全不同**。
// 把它们排在前面等于让 AI 的肌肉记忆必然失效:
//
//	`find . -maxdepth 1 -name '*.mod'`  →  FIND: 参数格式不正确   (Windows 的 find 是"在文件里找字符串")
//	`printf 'b\na\n' | sort`            →  乱码                    (Windows 的 sort 按本地代码页处理)
//
// 依据不是偏好,是**与 Git Bash 保持一致**:实测 Git Bash 自己解析 `sort`/`find` 拿到的是
// `/usr/bin/{sort,find}`,而 AI 对这些工具长相的预期正是从 Git Bash 来的。
//
// 仍然**返回新字符串,绝不改进程环境**(Global Constraints):这条路径只活在 Session 里,
// 以及我们派生的 ③ 层子进程的 cmd.Env 里(见 envList)。
func BuildSearchPath(realPath string) string {
	extra := gitBashUsrBin()
	if extra == "" {
		return realPath
	}

	// 把输入里的同一个目录去掉,再前置 —— 这样无论输入是什么样,
	// 结果都是「usr\bin 恰好出现一次,而且在最前」。
	parts := winpath.Split(realPath)
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		if strings.EqualFold(filepath.Clean(p), filepath.Clean(extra)) {
			continue
		}
		kept = append(kept, p)
	}
	if len(kept) == 0 {
		return quoteSearchPathEntry(extra)
	}
	sep := string(filepath.ListSeparator)
	if strings.ContainsRune(realPath, ';') {
		sep = ";"
	}
	var b strings.Builder
	b.WriteString(quoteSearchPathEntry(extra))
	for _, p := range kept {
		b.WriteString(sep)
		b.WriteString(quoteSearchPathEntry(p))
	}
	return b.String()
}

// quoteSearchPathEntry restores the quoting that Split removed when an entry
// itself contains a semicolon, so downstream PATH consumers keep its boundary.
func quoteSearchPathEntry(entry string) string {
	if !strings.ContainsRune(entry, ';') {
		return entry
	}
	return `"` + entry + `"`
}

// gitBashUsrBinProbe 是 shell 侧使用的共享探测实例;测试可替换它注入候选。
var gitBashUsrBinProbe = gitroot.Default()

// gitBashUsrBin 返回存在的 Git Bash usr\bin,没有则返回空串。
func gitBashUsrBin() string {
	return gitBashUsrBinProbe.Resolve()
}

// knownUnixCommands are names whose Windows System32 counterparts have
// materially different semantics from the Git Bash/MSYS tools agents expect.
var knownUnixCommands = map[string]struct{}{
	"awk": {}, "sed": {}, "grep": {}, "egrep": {}, "fgrep": {}, "find": {},
	"sort": {}, "head": {}, "tail": {}, "wc": {}, "xargs": {}, "cut": {},
	"tr": {}, "uniq": {}, "tee": {}, "diff": {}, "patch": {}, "basename": {},
	"dirname": {}, "env": {}, "expr": {}, "chmod": {}, "cp": {}, "mv": {},
	"rm": {}, "touch": {}, "ln": {}, "readlink": {}, "realpath": {},
	"stat": {}, "du": {}, "df": {}, "tar": {}, "gzip": {}, "gunzip": {},
	"zip": {}, "unzip": {}, "sh": {}, "bash": {},
}

func isKnownUnixCommand(name string) bool {
	name = strings.ToLower(filepath.Base(name))
	name = strings.TrimSuffix(name, ".exe")
	_, ok := knownUnixCommands[name]
	return ok
}

// isWindowsSystemBinary is deliberately conservative: it only identifies the
// two Windows system directories, never an arbitrary user PATH entry.
func isWindowsSystemBinary(path string) bool {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = os.Getenv("WINDIR")
	}
	if root == "" {
		return false
	}
	clean := filepath.Clean(path)
	for _, dir := range []string{filepath.Join(root, "System32"), filepath.Join(root, "SysWOW64")} {
		rel, err := filepath.Rel(dir, clean)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}
