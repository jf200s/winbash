package shell

import (
	"strings"

	"winbash/internal/builtins"
	"winbash/internal/winmgmt"
)

// layer 是四层路由里的一层,编号与 spec §4 保持一致,便于对着文档读代码。
type layer int

const (
	layerBuiltin layer = iota // ① 纯 Go 内建:ls / cat / grep …
	layerWinmgmt              // ② Go 内建,底层转常驻 pwsh:svc / reg / ps / sys / pwsh
	layerPath                 // ③ 真实 PATH(含 Git Bash 的 usr\bin)
	layerMissing              // ④ 都没有:报错 + 可操作建议
)

// locate 是 ③/④ 层命令定位的**单入口**:判层与找路径对同一条命令只扫一遍,
// (层, 绝对路径)一起返回,由调用方带走。
//
// 改动前的形状是同一条命令扫两遍:execHandler 判层调一次 Which,runExternal
// 拿路径又对同一个 searchPath 完整跑一遍 —— 每遍都是逐目录 ×(1+len(PATHEXT))
// 次 os.Stat,外加无扩展名命中的 isScript os.Open(本机实测:进程 PATH 47 目录、
// PATHEXT 11 项,searchPath 前置 usr\bin 后一次全表 miss ≈ 48×12 次 os.Stat)。
//
// 判定顺序就是优先级,而且 ①/② 命中后就不再去看进程 PATH —— 这是刻意的:
// `ls` 永远是我们的 ls,不是某个碰巧排在前面的 exe。Windows 上 find / sort / where
// 这类重名冲突,根源就是「谁排在 PATH 前面谁说话」;这里的名字由我们自己定义。
//
// ③ 与 ④ 的分界靠 Which:能定位到可执行文件就是 ③,否则是 ④(报错 + 建议)。
// searchPath 由调用方给出(真实 PATH + Git Bash 的 usr\bin),**不是**进程 PATH ——
// 进程环境在整个生命周期里都不被改动(Global Constraints)。
//
// 判定结果**不做跨请求缓存**:命中型扫描停在第一个命中目录,代价小;miss 每次
// 重扫才能在会话中途安装新工具后立即可见,也不会把文件删除/替换后的旧绝对路径
// 交给执行。自带路径的写法(含 / 或 \)基准是进程 cwd,最终判定以 runExternal
// 按会话 cwd 重新解析的结果为准,这里的结论只用来排除 ①/②。
func locate(cmd, searchPath string, extOverride ...[]string) (layer, string) {
	if _, ok := builtins.Registry[cmd]; ok {
		return layerBuiltin, ""
	}
	if _, ok := winmgmt.Registry[cmd]; ok {
		return layerWinmgmt, ""
	}
	if strings.ContainsAny(cmd, `/\`) {
		abs, ok := builtins.Which(cmd, searchPath, extOverride...)
		if ok {
			return layerPath, abs
		}
		return layerMissing, ""
	}
	abs, ok := builtins.Which(cmd, searchPath, extOverride...)
	if !ok {
		return layerMissing, ""
	}
	return layerPath, abs
}
