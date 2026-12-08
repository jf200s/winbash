package shell

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// gitBashUsrBinCandidates 是 Git Bash 的 usr\bin **静态**候选(探测链的 ① ②)。
//
// 本机实测(spec 第 1 节):真 Git Bash 在 `C:\Program Files\Git\bin\bash.exe`,
// **不在 PATH 里**;而 PATH 里的 `bash` 指向的是损坏的 WSL relay。
// 所以这里的候选表不是"以防万一",是这台机器上的事实。
//
// 这两条恒在最前,是为了不让动态探测(要起子进程)拖慢常态路径。装在别处的机器上
// 它们不存在,于是落到 gitBashUsrBinDynamicCandidates 的 ③~⑥。
//
// **与 internal/builtins/msyspath.go 的 gitUsrBinCandidates 是同一份表,两处都要改**:
// shell import builtins,builtins 反向 import shell 会成环,共享不了。
var gitBashUsrBinCandidates = []string{
	`C:\Program Files\Git\usr\bin`,
	`C:\Program Files (x86)\Git\usr\bin`,
}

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
	parts := filepath.SplitList(realPath)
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
		return extra
	}
	return extra + string(filepath.ListSeparator) + strings.Join(kept, string(filepath.ListSeparator))
}

// gitBashProbe 把「静态候选 + 动态探测 + 缓存」收在一处。
//
// 缓存粒度:**每个包各缓存一次,一个进程里最多跑两遍**(shell 与 builtins 各有一份
// 实现,反向 import 会成环,共享不了)—— 所以注释里不写「进程内只跑一次」。
//
// 做成结构体而不是几个包级函数,是因为**非标准安装位置在这台机器上根本不存在**:
// 不把候选来源做成可注入的字段,「Git 装在别处时能不能找到」就只能靠真机复现,
// 等于没有测试。测试自己造一个 gitBashProbe 即可,与全局那一个互不干扰。
type gitBashProbe struct {
	// static 是 ①② 两条固定候选,顺序即优先级,恒在 dynamic 之前。
	static []string
	// dynamic 是 ③~⑥ 的动态探测,只在 static 全 miss 时调用。
	dynamic func() []string

	once sync.Once
	dir  string
}

// resolve 按 ①→⑥ 的固定顺序返回第一个可用的 usr\bin,都没有则返回空串。
//
// ①② 是 static,恒在最前;③~⑥ 是 dynamic,**只在 static 全 miss 时跑**,结果由
// once 缓存 —— **每个包各缓存一次,一个进程里最多跑两遍**。
//
// 为什么要缓存:BuildSearchPath 本身不常跑(会话初始化一次,之后只在 `export PATH`
// 真的改了值时才重派生,见 shell.go 的 syncSearchPath),但它一旦跑就要付一次
// dynamic 的子进程钱(③ 两次 `reg query` + ④ `where` + ⑤ `git --exec-path`),
// 而这四条命令的结果与 PATH 无关,重跑一遍纯属浪费。
//
// 缓存的是「Git 装在哪」,不是「PATH 长什么样」—— 会话里 `export PATH` 只影响
// BuildSearchPath 的拼接,不影响 Git 的安装位置,所以不需要跟着 PATH 重新探测。
func (p *gitBashProbe) resolve() string {
	for _, dir := range p.static {
		if hasGitBash(dir) {
			return dir
		}
	}
	p.once.Do(func() {
		for _, dir := range p.dynamic() {
			if hasGitBash(dir) {
				p.dir = dir
				return
			}
		}
	})
	return p.dir
}

// hasGitBash 判 dir 是不是一个真的 Git Bash usr\bin:目录存在 **且** 里面有 bash.exe。
//
// 为什么不能只判目录:一个恰好叫 `usr\bin` 的目录(旧安装残留、被删掉 bash.exe 的
// 半残安装、别的工具建的)会被排到 ③ 层搜索路径最前,而 `sort`/`find` 照样落回
// System32 —— 故障形态与「没装 Git」一模一样,却更难查。
func hasGitBash(dir string) bool {
	if dir == "" {
		return false
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return false
	}
	st, err := os.Stat(filepath.Join(dir, "bash.exe"))
	return err == nil && !st.IsDir()
}

// gitBashUsrBinProbe 是生产用的那一个;测试不要改它,自己造 gitBashProbe。
var gitBashUsrBinProbe = &gitBashProbe{
	static:  gitBashUsrBinCandidates,
	dynamic: gitBashUsrBinDynamicCandidates,
}

// gitBashUsrBin 返回存在的 Git Bash usr\bin,没有则返回空串。
func gitBashUsrBin() string {
	return gitBashUsrBinProbe.resolve()
}

// gitBashUsrBinDynamicCandidates 是探测链的 ③~⑥,顺序固定,命中即用:
//
//	③ 注册表 HKLM\SOFTWARE\GitForWindows 的 InstallPath(再试 HKCU)
//	④ `where git` 拿到的 git.exe,往上级回溯找 `<祖先>\usr\bin`
//	⑤ `git --exec-path`,同样往上级回溯
//	⑥ Scoop / Winget 的两个常见落点
//
// 每一条只负责**产出候选目录**,能不能用由 hasGitBash 说了算 —— 所以任何一步失败
// (命令不存在 / 非零退出 / 输出解析不出来)都只是少几个候选,不会让 BuildSearchPath
// 失败;最终一条都不中时行为与改动前一致(退回进程原 PATH)。
func gitBashUsrBinDynamicCandidates() []string {
	var out []string
	for _, root := range gitForWindowsInstallPaths() {
		out = append(out, filepath.Join(root, `usr\bin`))
	}
	for _, exe := range whereGitExes() {
		out = append(out, usrBinUnderAncestors(filepath.Dir(exe))...)
	}
	for _, p := range gitExecPaths() {
		out = append(out, usrBinUnderAncestors(p)...)
	}
	return append(out, scoopWingetUsrBins()...)
}

// maxAncestors 是从 git.exe / exec-path 往上回溯的层数上限。
//
// 本机实测两种形态:`where git` 的第一条 `C:\Program Files\Git\ucrt64\bin\git.exe`
// 要到**第 3 个**候选才碰到安装根,`git --exec-path` 的
// `C:/Program Files/Git/ucrt64/libexec/git-core` 要到**第 4 个**。上限取 5,
// 两种形态各留一格。
const maxAncestors = 5

// usrBinUnderAncestors 从 dir 往上列出 `<祖先>\usr\bin`,回溯 maxAncestors 层或到盘根为止。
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

// gitForWindowsInstallPaths 读注册表里的 InstallPath(③)。
func gitForWindowsInstallPaths() []string {
	var out []string
	for _, key := range []string{
		`HKLM\SOFTWARE\GitForWindows`,
		`HKCU\SOFTWARE\GitForWindows`,
	} {
		if v := parseRegSZ(probeOutput("reg", "query", key, "/v", "InstallPath")); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// parseRegSZ 从 `reg query` 的输出里取 REG_SZ 的值;取不到返回空串。
//
// 只认 REG_SZ:Git for Windows 写的就是 REG_SZ(本机实测 `InstallPath REG_SZ
// C:\Program Files\Git`)。别的类型(含未展开的 REG_EXPAND_SZ)一律当没读到。
func parseRegSZ(out string) string {
	for _, line := range strings.Split(out, "\n") {
		i := strings.Index(line, "REG_SZ")
		if i < 0 {
			continue
		}
		if v := strings.TrimSpace(line[i+len("REG_SZ"):]); v != "" {
			return v
		}
	}
	return ""
}

// whereGitExes 跑 `where git`,取回所有 basename 是 git.exe 的行(④)。
func whereGitExes() []string {
	return parseWhereOutput(probeOutput("where", "git"))
}

// parseWhereOutput 解析 `where git` 的输出:一行一个路径,取 basename 是 git.exe 的那些。
func parseWhereOutput(out string) []string {
	var res []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || !strings.EqualFold(filepath.Base(line), "git.exe") {
			continue
		}
		res = append(res, line)
	}
	return res
}

// gitExecPaths 跑 `git --exec-path`(⑤)。
func gitExecPaths() []string {
	return parseExecPathOutput(probeOutput("git", "--exec-path"))
}

// parseExecPathOutput 解析 `git --exec-path` 的输出:第一行非空就是那条路径。
func parseExecPathOutput(out string) []string {
	for _, line := range strings.Split(out, "\n") {
		if v := strings.TrimSpace(line); v != "" {
			return []string{v}
		}
	}
	return nil
}

// scoopWingetUsrBins 是 ⑥ 的两个常见落点。
func scoopWingetUsrBins() []string {
	var out []string
	if up := strings.TrimSpace(os.Getenv("USERPROFILE")); up != "" {
		out = append(out, filepath.Join(up, `scoop`, `apps`, `git`, `current`, `usr`, `bin`))
	}
	if la := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); la != "" {
		out = append(out, filepath.Join(la, `Programs`, `Git`, `usr`, `bin`))
	}
	return out
}

// gitBashProbeTimeout 是单条探测命令的预算。探测链每个包各跑一次(一个进程里最多
// 两遍),但它一旦卡住就等于会话初始化卡住,所以给一个上限。
const gitBashProbeTimeout = 5 * time.Second

// createNoWindow 是 CREATE_NO_WINDOW(与 internal/daemon、internal/client 同值)。
const createNoWindow = 0x08000000

// probeOutput 跑一条探测命令并返回 stdout。
//
// 做成包级 var 而不是 func,是为了让测试能把它换成一张「命令 → 输出」的表,
// 从而在不依赖本机装没装 Git 的前提下断言**整条探测链的候选序列**(见
// pathsearch_probe_test.go 的 TestGitBashUsrBinDynamicCandidatesSequence)。
// 生产行为与写成 func 时完全一致。
//
// **任何**失败(命令不存在 / 非零退出 / 超时 / 输出解析不出来)都返回空串:探测链只
// 负责「多给几个候选」,失败必须静默跳过 —— 不得报错、不得让 BuildSearchPath 失败。
var probeOutput = func(name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), gitBashProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(out)
}
