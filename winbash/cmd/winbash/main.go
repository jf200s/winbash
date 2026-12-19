// Command winbash 是一个 bash 语法 + pwsh 能力的常驻 shell。
//
// 它让 AI 不必在"我熟悉的语法"和"够用的能力"之间做取舍 —— 这正是当前在 Windows 上
// 翻车的根源:bash 熟但管不了 Windows,pwsh 管得了但不熟且慢。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"winbash/internal/client"
	"winbash/internal/daemon"
	"winbash/internal/ipc"
	"winbash/internal/scriptbatch"
)

// --detach 拉起子进程用的创建旗标(Windows)。与仓库其余 SysProcAttr 用法同一先例:
// 裸十六进制常量 + syscall(见 internal/pwsh/pwsh.go、internal/client/client.go),
// 不为两个数字引入 golang.org/x/sys 直接依赖。
const (
	// detachedProcess:子进程不挂当前控制台 —— 调用方(AI 宿主)结束、控制台关闭
	// 都不影响它;输出本来就走日志文件,控制台对它无用。
	detachedProcess = 0x00000008 // DETACHED_PROCESS
	// createNewProcessGroup:独立进程组,不随调用方的 Ctrl+C/控制台事件被连坐。
	createNewProcessGroup = 0x00000200 // CREATE_NEW_PROCESS_GROUP
)

// keepDetachLogs 是 `--detach` 日志在 %TEMP% 里保留的份数(按 mtime 新的留下)。
// 每次 --detach 都新建一个日志,不清理就是只增不减;20 份够回看最近几次的脱离
// 任务,再多也不必 —— 老的日志没人看,而它们占的是用户的临时目录。
const keepDetachLogs = 20

// waitFlag 记下 --wait 被给了几次。
//
// 用 flag.Value 而不是 BoolVar:flag 包对重复给的开关是「静默取最后一个」,而
// `--wait --wait=false` 这种自相矛盾的写法必须响亮拒绝(项目底线:不静默做错事)。
// IsBoolFlag 让 `--wait` 不带值也能用,与其它 bool 开关的写法一致。
type waitFlag struct {
	value bool
	count int
}

func (w *waitFlag) String() string   { return strconv.FormatBool(w.value) }
func (w *waitFlag) IsBoolFlag() bool { return true }

func (w *waitFlag) Set(v string) error {
	b, err := strconv.ParseBool(v)
	if err != nil {
		return err
	}
	w.count++
	w.value = b
	return nil
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// run 是 main 的全部逻辑,参数与输出都可注入 —— 这样测试能直接驱动它。
//
// 早先它读**全局** flag.CommandLine、只写 os.Stdout/os.Stderr,于是 cmd/winbash 的
// 覆盖率是 0%(审计报告点过这一条):既不能重复调用(第二次注册同名 flag 会 panic),
// 也没法断言它往哪儿写了什么。换成局部 FlagSet 之后两件事都成立。
//
// 不把 main 本身纳入覆盖:那要构建真 exe 再 os/exec 跑,而子进程的覆盖率不会回传给
// go test(除非 go build -cover + GOCOVERDIR 那一整套),收益不抵复杂度。它只剩一行。
func run(args []string, stdout, stderr io.Writer) int {
	var (
		script       string
		jsonOut      bool
		serve        bool
		stop         bool
		status       bool
		statusJSON   bool
		fresh        bool
		detach       bool
		strictCwd    bool
		version      bool
		capabilities bool
		wait         waitFlag
		session      string
		endpoint     string
		idle         time.Duration
		timeout      time.Duration
	)

	fs := flag.NewFlagSet("winbash", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	var forget string
	fs.Func("forget-session", "释放一个空闲具名会话及其全部状态(不影响其他会话)", func(name string) error {
		if name == "" || forget != "" {
			return fmt.Errorf("必须且只能给一个非空会话名")
		}
		forget = name
		return nil
	})
	fs.BoolVar(&version, "version", false, "打印版本并退出(本地操作,不连接 daemon)")
	fs.BoolVar(&capabilities, "capabilities", false, "打印版本化能力清单并退出(本地操作,不连接 daemon);可配 --json")
	batch := fs.Bool("batch", false, "从 stdin 读取 UTF-8 JSON 脚本数组，一次请求按顺序执行并返回结果数组")
	batchEnvelope := fs.Bool("batch-envelope", false, "与 --batch 同用：输出带版本与进度的 JSON 结果封套（旧数组模式不变）")
	batchCompress := fs.Bool("batch-compress", false, "与 --batch-envelope 同用：仅压缩 daemon↔client 传输，stdout 仍为 JSON")
	fs.StringVar(&script, "c", "", "要执行的脚本")
	fs.StringVar(&script, "script", "", "要执行的脚本(同 -c)")
	fs.BoolVar(&jsonOut, "json", false, "输出类型化 JSON")
	fs.BoolVar(&jsonOut, "j", false, "输出类型化 JSON(同 --json)")
	jsonBatch := fs.Bool("json-batch", false, "将 -c 中顺序执行的 ② 层只读查询输出为单个 JSON 文档")
	fs.BoolVar(&serve, "serve", false, "前台运行 daemon")
	prewarm := fs.Bool("prewarm-pwsh", false, "仅与 --serve 同用:后台预热一个 PowerShell 7 引擎")
	fs.BoolVar(&stop, "stop", false, "停止 daemon")
	fs.BoolVar(&status, "status", false, "打印 daemon 状态")
	fs.BoolVar(&statusJSON, "status-json", false, "以 schema=1 JSON 打印 daemon 状态，不拉起 daemon")
	fs.BoolVar(&fresh, "fresh", false, "这条命令跑在一次性会话里:之前的变量/set -e/trap/cwd 影响不到它,它也不影响后面的命令")
	fs.BoolVar(&fresh, "no-state", false, "同 --fresh")
	fs.BoolVar(&detach, "detach", false, "把脚本交给一个脱离的 winbash 子进程执行,本进程立即返回;子进程输出写入日志文件,日志路径随 pid 一起打印。要求与 -c/--script 同用")
	fs.BoolVar(&strictCwd, "strict-cwd", false, "严格工作目录模式:当前目录必须是可验证、可进入的绝对路径,否则不执行脚本")
	fs.Var(&wait, "wait", "与 --detach 同用:父进程等脱离的子进程跑完,并回传子进程的真实退出码(不带时父进程立即返回 exit 0)")
	fs.StringVar(&session, "session", os.Getenv("WINBASH_SESSION_NAME"),
		"落到哪个会话:同名会话内串行且状态持久,不同名会话之间并行。默认从环境变量 WINBASH_SESSION_NAME 取,空 = 默认会话")
	fs.StringVar(&endpoint, "endpoint", defaultEndpoint(), "daemon 的端口文件路径")
	fs.DurationVar(&idle, "idle", 30*time.Minute, "空闲多久后 daemon 自行退出(0 = 永不);自动拉起 daemon 时也会转给它")
	fs.DurationVar(&timeout, "timeout", 300*time.Second, "单次请求的超时(0 = 不设限)")

	// bash 的**启动选项**。把 winbash 设成默认 shell 之后,宿主/工具链会按 bash 的
	// 约定拼命令行(实测 Reasonix 的 persistent shell 就是 `winbash.exe -noprofile -c …`),
	// 于是不认识它们 = 命令在**启动阶段**就失败,一句话都执行不了:
	//
	//	flag provided but not defined: -noprofile
	//
	// 为什么「接受但无作用」不等于静默做错事:这些选项要求的都是**别做额外的事**
	// —— 不读 profile/rc、不开行编辑、POSIX 模式、login shell 只是多读几个 profile
	// 文件。而 winbash 本来就不读 /etc/profile 与 ~/.bashrc、没有交互 REPL,所以
	// 行为上已经满足,没有「被忽略的副作用」可言。
	//
	// 反过来,要求**额外行为**的选项不在这个名单里(`-s` 表示从 stdin 读脚本,语义
	// 与 `-c` 不同),照旧按未知 flag 报错退出 2 —— 底线不变。
	var bashStartup bool
	for _, name := range []string{
		"noprofile", "norc", "noediting", "posix", "login", "l", "interactive", "i",
	} {
		fs.BoolVar(&bashStartup, name, false,
			"bash 启动选项:winbash 不读 profile、无交互 REPL,行为上已满足,因此无作用")
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if err := writeOutput(stdout, "--help", []byte(shortHelpText), stderr); err != nil {
				return 1
			}
			return 0
		}
		// 不认识的 flag 一律非零退出(项目底线)。
		fmt.Fprintln(stderr, "winbash: 输入 `winbash --help` 查看简短用法")
		return 2
	}

	// 收集用户**显式**写了哪些 flag。
	//
	// 为什么不能只看「值非空」:--session 的默认值来自 WINBASH_SESSION_NAME 环境变量
	// (见上面 StringVar),而那个变量是给**执行脚本**那条路用的默认值。按值判断的话,
	// 只要环境里设了它,`--status` / `--stop` / `--serve` 就全部 exit 2 ——
	// 实测过:连 daemon 都起不来(client 拉起的 `--serve` 子进程继承了同一个环境),
	// 而 `--stop` 正是版本不匹配时唯一的处置。README 又恰恰推荐并行子代理设这个变量。
	// 所以互斥校验的判据必须是「用户显式给了」,不是「值非空」。
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	// 本地发现命令必须严格独立:不碰端点、不连 daemon、不执行脚本。
	if version {
		if len(explicit) != 1 || fs.NArg() != 0 {
			fmt.Fprintln(stderr, "winbash: --version 是独立的本地信息命令,不能与其他参数或位置参数同用")
			return 2
		}
		if err := writeOutput(stdout, "--version", []byte(fmt.Sprintf("winbash version=%s protocol=%d\n", programVersion(), ipc.ProtoVersion)), stderr); err != nil {
			return 1
		}
		return 0
	}
	if capabilities {
		allowed := map[string]bool{"capabilities": true, "json": true, "j": true}
		for name := range explicit {
			if !allowed[name] {
				fmt.Fprintf(stderr, "winbash: --capabilities 只读取本地信息,不能与 --%s 同用\n", name)
				return 2
			}
		}
		if fs.NArg() != 0 {
			fmt.Fprintln(stderr, "winbash: --capabilities 不接受位置参数")
			return 2
		}
		if err := writeCapabilities(stdout, jsonOut); err != nil {
			fmt.Fprintln(stderr, "winbash: 输出能力清单失败:", err)
			return 1
		}
		return 0
	}

	// 负时长是误配置，不能静默等同于「不设限/永不退出」；无限制必须显式写 0。
	if timeout < 0 {
		fmt.Fprintf(stderr, "winbash: --timeout 不能为负数（%s）；0 表示不设限\n", timeout)
		return 2
	}
	if idle < 0 {
		fmt.Fprintf(stderr, "winbash: --idle 不能为负数（%s）；0 表示永不退出\n", idle)
		return 2
	}

	// 销毁状态必须是独立的显式动作;绝不把环境变量中的会话名当作目标。
	if forget != "" {
		delete(explicit, "forget-session")
		delete(explicit, "endpoint")
		if len(explicit) != 0 || fs.NArg() != 0 {
			fmt.Fprintln(stderr, "winbash: --forget-session <名> 只能与 --endpoint 同用,不能同时执行脚本或其他管理动作")
			return 2
		}
		if err := ipc.ValidateSessionName(forget); err != nil {
			fmt.Fprintln(stderr, "winbash:", err)
			return 2
		}
		if err := client.ForgetSession(endpoint, forget); err != nil {
			fmt.Fprintln(stderr, "winbash:", err)
			return 1
		}
		return 0
	}
	// --fresh 与 --no-state 是同一个变量的两个别名，行为只用解析后的值 fresh 判定：
	// `--fresh=false` 表示明确不启用一次性会话，不是「显式给了 --fresh」；
	// 冲突校验与执行路径都按这个实际值走。
	sessionGiven := explicit["session"]

	// --fresh 只对「执行脚本」这条路有意义。和 --serve/--stop/--status 一起给时
	// 报用法错误,而不是默默忽略 —— 静默忽略会让人以为隔离生效了。
	if fresh && (serve || stop || status || statusJSON) {
		fmt.Fprintln(stderr, "winbash: --fresh / --no-state 只用于执行脚本,不能与 --serve/--stop/--status 同用")
		return 2
	}

	// --session 只对「执行脚本」这条路有意义。和 --serve/--stop/--status 一起给时
	// 报用法错误,而不是默默忽略 —— 静默忽略会让人以为会话隔离生效了。
	if sessionGiven && (serve || stop || status || statusJSON) {
		fmt.Fprintln(stderr, "winbash: --session 只用于执行脚本,不能与 --serve/--stop/--status 同用")
		return 2
	}

	if *jsonBatch && (serve || stop || status || statusJSON || detach || len(fs.Args()) > 0 ||
		(!explicit["c"] && !explicit["script"]) || ((explicit["json"] || explicit["j"]) && !jsonOut)) {
		fmt.Fprintln(stderr, "winbash: --json-batch 需要 -c/--script，不能与管理操作、--detach、位置参数或 --json=false 同用")
		return 2
	}
	if strictCwd && (serve || stop || status || statusJSON) {
		fmt.Fprintln(stderr, "winbash: --strict-cwd 只用于执行脚本,不能与 --serve/--stop/--status 同用")
		return 2
	}
	if strictCwd && *jsonBatch {
		fmt.Fprintln(stderr, "winbash: --strict-cwd 不能与 --json-batch 同用（json-batch 不切换目录）")
		return 2
	}

	// --detach 只对「执行脚本」这条路有意义,且必须有明确的脚本文本。
	// 与 --serve/--stop/--status 同给时报用法错误(与 --fresh/--session 的守卫同一原则);
	// 位置参数形式的脚本(`winbash --detach ls -l`)也算「没给 -c」—— --detach 的
	// 语义是「把**这段脚本**交给脱离进程」,靠 -c/--script 把边界画清楚。
	if detach && (serve || stop || status || statusJSON) {
		fmt.Fprintln(stderr, "winbash: --detach 只用于执行脚本,不能与 --serve/--stop/--status 同用")
		return 2
	}
	if detach && !explicit["c"] && !explicit["script"] {
		fmt.Fprintln(stderr, "winbash: --detach 必须与 -c/--script 同用(位置参数不算:要脱离执行的脚本文本得写在 -c 后)")
		return 2
	}

	// --wait 是 --detach 的修饰开关:它只决定父进程等不等子进程。
	//
	// 重复给同一个开关时 flag 包会静默取最后一个 —— `--wait --wait=false` 这种
	// 自相矛盾的写法必须响亮拒绝,否则调用方以为在等、实际立即返回。
	if wait.count > 1 {
		fmt.Fprintln(stderr, "winbash: --wait 给了多次:按最后一次本可判定,但本项目不猜")
		fmt.Fprintln(stderr, "原因: 重复给同一个开关时 flag 包会静默取最后一个,而 --wait 决定的是父进程的退出码")
		fmt.Fprintln(stderr, "怎么办: 只写一次 --wait(要等就 --detach --wait -c '…',不等就只写 --detach)")
		return 2
	}
	// 不带 --detach 时本进程自己就是执行者,没有子进程可等;与 --serve/--stop/
	// --status 同给也一样。静默忽略会让人以为退出码被回传了。
	if wait.value && !detach {
		fmt.Fprintln(stderr, "winbash: --wait 只对 --detach 有意义:它让父进程等脱离的子进程跑完,并回传子进程的真实退出码")
		fmt.Fprintln(stderr, "原因: 不带 --detach 时本进程自己就是执行者(与 --serve/--stop/--status 同理),没有子进程可等")
		fmt.Fprintln(stderr, "怎么办: 去掉 --wait,或写成 winbash --detach --wait -c '…'")
		return 2
	}

	// --fresh 是「一次性会话」,--session 是「长期存在的具名会话」,两者语义正交
	// 且组合起来没有说得通的含义(是 build 的一次性副本?还是忽略 build?)。
	// 与其猜一个,不如按项目底线报用法错误。
	//
	// 注意判的是**显式**的 --session:环境变量给的那个默认会话名与 --fresh 不冲突 ——
	// `--fresh` 已经把"不要持久会话"说清楚了,这时忽略环境变量的会话名不叫静默
	// (它本来就是个默认值,不是使用者此刻的意图)。
	if fresh && sessionGiven {
		fmt.Fprintln(stderr, "winbash: --fresh / --no-state 与 --session 不能同用:前者是一次性会话,后者是具名长期会话")
		return 2
	}

	// 脚本(-c / --script / 位置参数)与 --json/-j 都只对「执行脚本」这条路有意义。
	// 与管理开关同给时报用法错误,而不是静默只走管理动作 —— 修之前
	// `winbash -c 'echo hi' --status` 只回状态、脚本从不执行,且无任何提示;
	// `--json --status` 同样把 --json 静默吞掉。与上面 --fresh/--session 的守卫同一原则:
	// --serve/--stop/--status 只用于 daemon 管理,组合不合法就响亮拒绝。
	scriptGiven := explicit["c"] || explicit["script"] || len(fs.Args()) > 0
	if (*batchEnvelope || *batchCompress) && !*batch {
		fmt.Fprintln(stderr, "winbash: --batch-envelope/--batch-compress 只能与 --batch 同用")
		return 2
	}
	if *batchCompress && !*batchEnvelope {
		fmt.Fprintln(stderr, "winbash: --batch-compress 只能与 --batch-envelope 同用")
		return 2
	}
	if *batch && (scriptGiven || serve || stop || status || statusJSON || detach || wait.count != 0 || *jsonBatch || jsonOut) {
		fmt.Fprintln(stderr, "winbash: --batch 从 stdin 读取脚本数组，不能与 -c、位置参数、管理操作、--detach、--wait、--json 或 --json-batch 同用")
		return 2
	}
	if scriptGiven && (serve || stop || status || statusJSON) {
		fmt.Fprintln(stderr, "winbash: -c / 位置参数是要执行的脚本;--serve/--stop/--status 只用于 daemon 管理,不能同用")
		return 2
	}
	if jsonOut && (serve || stop || status || statusJSON) {
		fmt.Fprintln(stderr, "winbash: --json/-j 只用于执行脚本的输出;--serve/--stop/--status 只用于 daemon 管理,不能同用")
		return 2
	}

	// --serve / --stop / --status / --status-json 是四个**互斥**的管理动作,必须三选一。
	//
	// 不校验的后果不是"忽略一个"那么轻 —— 它们按 if 顺序取第一个,而 `if serve` 在最前,
	// 于是实测:`--serve --stop` **真的去 serve 并常驻**,使用者想停掉 daemon,却把
	// 自己挂在一个前台 daemon 上;`--serve --status` 同样挂住。这是「不静默做错事」
	// 的直接违反,而且是最容易踩到的一种(两个开关都在手边、以为可以一起给)。
	if n := btoi(serve) + btoi(stop) + btoi(status) + btoi(statusJSON); n > 1 {
		fmt.Fprintln(stderr, "winbash: --serve / --stop / --status / --status-json 是四个互斥的管理动作,只能给一个")
		return 2
	}

	if explicit["prewarm-pwsh"] && !serve {
		fmt.Fprintln(stderr, "winbash: --prewarm-pwsh 只能与 --serve 同用")
		return 2
	}
	if serve {
		var ready func() error
		if os.Getenv(client.AutoServeEnv) == "1" && stderr == os.Stderr {
			if err := os.Unsetenv(client.AutoServeEnv); err != nil {
				fmt.Fprintln(stderr, "winbash: serve:", err)
				return 1
			}
			ready = detachStartupStderr
		}
		opts := daemon.Options{Ready: ready, PrewarmPwsh: *prewarm}
		if err := daemon.ServeWithOptions(endpoint, idle, daemon.DefaultReadTimeout, opts); err != nil {
			if ready != nil {
				stderr = os.Stderr // startup failure uses the pipe; later errors use NUL.
			}
			fmt.Fprintln(stderr, "winbash: serve:", err)
			return 1
		}
		return 0
	}

	// --stop / --status 都不会把 daemon 拉起来:为了停掉它而先启动它、
	// 或者为了看状态而启动一个,都不合理(engine 那边踩过同类的坑)。
	if stop {
		if err := client.Stop(endpoint); err != nil {
			fmt.Fprintln(stderr, "winbash:", err)
			return 1
		}
		return 0
	}
	if statusJSON {
		out, err := client.StatusJSON(endpoint)
		if err != nil {
			fmt.Fprintln(stderr, "winbash:", err)
			return 1
		}
		if err := writeOutput(stdout, "--status-json", []byte(out+"\n"), stderr); err != nil {
			return 1
		}
		return 0
	}
	if status {
		out, err := client.Status(endpoint)
		if err != nil {
			fmt.Fprintln(stderr, "winbash:", err)
			return 1
		}
		if err := writeOutput(stdout, "--status", []byte(out), stderr); err != nil {
			return 1
		}
		return 0
	}

	// 会话名会回显到 --status / 错误消息:拒绝控制字符与非法 UTF-8，避免输出歧义或
	// 终端控制序列注入。仅校验实际会传给 daemon 的会话名（--fresh 时忽略会话名）。
	if !fresh {
		if err := ipc.ValidateSessionName(session); err != nil {
			fmt.Fprintln(stderr, "winbash:", err)
			return 2
		}
	}

	// 位置参数的两种去向:
	//   - 没有 -c/--script:整体拼成脚本(README 承诺的 `winbash ls -l` 写法),沿用原行为;
	//   - 有 -c/--script:按真 bash 语义绑成 $0/$1…(`bash -c 'script' name arg1` 把 name 绑成
	//     $0、arg1 绑成 $1)。显式给的脚本即使为空也不再被位置参数顶替：空脚本是用法错误，
	//     位置参数不会被当作第二份脚本执行。
	scriptFlagGiven := explicit["c"] || explicit["script"]
	positional := fs.Args()
	if *batch {
		if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprintln(stderr, "winbash: --batch 需要从管道或文件读入 UTF-8 JSON 脚本数组")
			return 2
		}
		raw, err := io.ReadAll(io.LimitReader(os.Stdin, scriptbatch.MaxInput+1))
		if err != nil {
			fmt.Fprintln(stderr, "winbash: --batch 读取失败:", err)
			return 1
		}
		script = string(raw)
		if _, err := scriptbatch.Parse(script); err != nil {
			fmt.Fprintln(stderr, "winbash:", err)
			return 2
		}
	}
	if !scriptFlagGiven && script == "" {
		script = strings.Join(positional, " ")
		positional = nil
	}
	if strings.TrimSpace(script) == "" {
		fmt.Fprintln(stderr, "winbash: 没有要执行的脚本。用法: winbash -c 'ls -l'")
		return 2
	}

	cwd, cwdErr := os.Getwd()
	if strictCwd {
		if cwdErr != nil || cwd == "" {
			fmt.Fprintln(stderr, "winbash: --strict-cwd 无法读取当前工作目录，脚本未执行:", cwdErr)
			return 1
		}
		if !filepath.IsAbs(cwd) {
			fmt.Fprintf(stderr, "winbash: --strict-cwd 需要绝对工作目录，得到 %q；脚本未执行\n", cwd)
			return 1
		}
		info, statErr := os.Stat(cwd)
		if statErr != nil || !info.IsDir() {
			if statErr == nil {
				statErr = fmt.Errorf("不是目录")
			}
			fmt.Fprintf(stderr, "winbash: --strict-cwd 无法验证当前工作目录 %s: %v；脚本未执行\n", cwd, statErr)
			return 1
		}
	} else if cwdErr != nil {
		cwd = ""
	}
	// --detach:把脚本交给一个**脱离的** winbash 子进程,本进程立即返回(2026-10-31
	// 会话语义决议)。shell 层在执行前拒绝 `cmd &`,
	// 真正要常驻的脚本用它:调用方拿到 pid 与日志路径,脚本活过本次调用。
	// 空脚本已被上面拦住,不会出现「父进程报成功、子进程在日志里报用法错误」的错位。
	if detach {
		return detachRun(script, positional, explicit, jsonOut, fresh, strictCwd, sessionGiven,
			session, endpoint, timeout, idle, wait.value, stdout, stderr)
	}

	var opts []client.Option
	if *batch {
		if *batchEnvelope {
			opts = append(opts, client.ScriptBatchEnvelope())
			if *batchCompress {
				opts = append(opts, client.BatchCompression(scriptbatch.CompressionZlib))
			}
		} else {
			opts = append(opts, client.ScriptBatch())
		}
	}
	if *jsonBatch {
		opts = append(opts, client.JSONBatch())
	}
	if fresh {
		opts = append(opts, client.Fresh())
	}
	if strictCwd {
		opts = append(opts, client.StrictCwd())
	}
	// 会话名照传;空串也传(daemon 侧会当成默认会话,与引入 --session 之前等价)。
	//
	// 但 --fresh 时不传:它要的是**一次性会话**,而 session 此刻的值只可能来自
	// 环境变量的默认值(显式组合已被上面拦成用法错误)。把环境变量的会话名带过去
	// 是没意义的噪音 —— daemon 侧本来也会因为 fresh 而忽略它。
	if !fresh {
		opts = append(opts, client.Session(session))
	}
	// -c 后面的位置参数按参数传(不拼进脚本文本):引号与空格要原样活到 $0/$1。
	// 没有位置参数时不传,daemon 侧与引入之前完全等价。
	if len(positional) > 0 {
		opts = append(opts, client.Args(positional...))
	}
	resp, err := client.RunTimeout(endpoint, script, cwd, jsonOut, timeout, idle, opts...)
	if err != nil {
		fmt.Fprintln(stderr, "winbash:", err)
		return 1
	}

	// 直接写字节,不走 string —— 保证二进制输出不被改写。
	if len(resp.Out) > 0 {
		mode := ""
		if *batch {
			mode = "--batch"
		} else if *jsonBatch {
			mode = "--json-batch"
		}
		if writeOutput(stdout, mode, resp.Out, stderr) != nil && resp.Exit == 0 {
			resp.Exit = 1
		}
	}
	for _, e := range resp.Errors {
		fmt.Fprintln(stderr, e)
	}
	return resp.Exit
}

// detachRun 把脚本交给一个**脱离的** winbash 子进程执行,父进程立即返回(2026-10-31
// 会话语义决议:shell 层拒绝 `cmd &`,真正要常驻的脚本用它 ——
// 调用方拿到 pid 与日志路径,脚本活过本次调用)。
//
// 脱离的三件套(Windows):DETACHED_PROCESS(不挂调用方控制台,调用方结束/控制台
// 关闭都不影响它)、CREATE_NEW_PROCESS_GROUP(独立进程组,不随调用方的 Ctrl+C
// 连坐)、父进程不 Wait(子进程活过父进程 —— 这正是 --detach 的目的)。
// 给了 --wait 时前两件不变,第三件改成等它跑完并回传退出码。
//
// 输出去向:子进程的 stdout+stderr 都重定向到日志文件。日志名用 CreateTemp 的
// 随机名(而不是设想中的 winbash-detach-<pid>.log):文件句柄必须在 Start 之前就绪,
// 而那时子进程 pid 还不存在;起来之后再改名做不到 —— 子进程长期持有句柄,Windows
// 对没有 FILE_SHARE_DELETE 的打开句柄拒绝改名。随机名稳定且不重名,父进程打印的
// 路径就是最终路径,不用猜。
//
// 透传:子进程拿到「执行脚本」这条路的全部**显式**参数(--json/-j、--fresh、
// --session、--endpoint、--timeout、--idle、-c 脚本与位置参数);bash 启动选项
// (-noprofile 之流)不透传 —— 它们在 winbash 里本来就无作用,不传行为完全一致;
// 也不透传 --detach 自己(子进程不需要,更不能让它再拉一个)与 --wait(父进程自己
// 的开关,子进程不认识它)。会话名若来自
// WINBASH_SESSION_NAME 环境变量,子进程按同一个环境推导出同一个默认,无需显式传。
//
// stdin 给空(NUL 设备):脱离进程没有调用方的 stdin 可言,脚本里读 stdin 的命令
// 立即 EOF,与「请求没有 stdin」的现有语义一致。
//
// Start 失败(极罕见:exe 消失、临时目录不可写)时清掉半成品日志并报错返回 1;
// Start 成功之后的一切(脚本语法错、daemon 不在、退出码非零)在**默认**路径上
// 都只落在日志里,父进程的职责就是把 pid 与日志完整路径交出去,然后 exit 0。
//
// wait 为真(--detach --wait)时父进程改为等子进程跑完,并把子进程的退出码原样
// 带出去:脚本非零退出、语法错、daemon 起不来都不再被父进程的 exit 0 吞掉。
func detachRun(script string, positional []string, explicit map[string]bool,
	jsonOut, fresh, strictCwd, sessionGiven bool, session, endpoint string,
	timeout, idle time.Duration, wait bool, stdout, stderr io.Writer) int {
	child := detachChildArgs(script, positional, explicit, jsonOut, fresh, strictCwd, sessionGiven,
		session, endpoint, timeout, idle)

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, "winbash: --detach 找不到自身可执行文件:", err)
		return 1
	}
	// 先清旧的再建新的:清理失败(目录读不了、文件被占用)一律不影响 --detach 本身。
	pruneDetachLogs(os.TempDir(), keepDetachLogs)
	logFile, err := os.CreateTemp(os.TempDir(), "winbash-detach-*.log")
	if err != nil {
		fmt.Fprintln(stderr, "winbash: --detach 建不了日志文件:", err)
		return 1
	}
	cmd := exec.Command(exe, child...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: detachedProcess | createNewProcessGroup,
	}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		_ = os.Remove(logFile.Name())
		fmt.Fprintln(stderr, "winbash: --detach 拉起子进程失败:", err)
		return 1
	}
	pid := cmd.Process.Pid
	var reportErr error
	if !jsonOut {
		line := fmt.Sprintf("winbash: 已脱离启动,pid=%d,日志: %s\n", pid, logFile.Name())
		reportErr = writeOutput(stdout, "--detach", []byte(line), stderr)
	}

	var code int
	if !wait {
		// 不 Wait:子进程要活过本进程。Release 交还句柄、解除「将来要 Wait」的约定。
		// 与 cmd.Wait() 互斥 —— --wait 那条路不 Release。
		_ = cmd.Process.Release()
		_ = logFile.Close() // 子进程持有自己那份重定向句柄,父进程这份立即关掉
	} else {
		waitErr := cmd.Wait()
		_ = logFile.Close()
		if waitErr != nil {
			var ee *exec.ExitError
			if errors.As(waitErr, &ee) {
				code = ee.ExitCode()
			}
			// Wait() 失败却没有可用的退出码时,绝不能退化成 0。
			if code <= 0 {
				code = 1
			}
		}
		// JSON 已经携带成功的退出码,不再往 stderr 写一条成功提示;失败诊断仍保留。
		if !jsonOut || code != 0 {
			fmt.Fprintf(stderr, "winbash: --detach --wait: 子进程 pid=%d 已结束,退出码=%d\n", pid, code)
		}
	}

	if jsonOut {
		// 父进程的 stdout 只写一个 JSON 对象。非等待模式尚无子进程退出码;
		// 等待模式只在 Wait 后写,包括真实的 exit 0。子进程输出仍进日志。
		report := struct {
			PID  int    `json:"pid"`
			Log  string `json:"log"`
			Wait bool   `json:"wait"`
			Exit *int   `json:"exit,omitempty"`
		}{PID: pid, Log: logFile.Name(), Wait: wait}
		if wait {
			report.Exit = &code
		}
		data, err := json.Marshal(report)
		if err != nil {
			fmt.Fprintln(stderr, "winbash: --detach 编码报告失败:", err)
			reportErr = err
		} else if err := writeOutput(stdout, "--detach", append(data, '\n'), stderr); err != nil {
			reportErr = err
		}
	}
	if reportErr != nil {
		fmt.Fprintf(stderr, "winbash: --detach 子进程已启动，pid=%d，日志: %s\n", pid, logFile.Name())
		if code == 0 {
			code = 1
		}
	}
	return code
}

func detachChildArgs(script string, positional []string, explicit map[string]bool,
	jsonOut, fresh, strictCwd, sessionGiven bool, session, endpoint string,
	timeout, idle time.Duration) []string {
	child := []string{"-c", script}
	if jsonOut {
		child = append(child, "--json")
	}
	if fresh {
		child = append(child, "--fresh")
	}
	if strictCwd {
		child = append(child, "--strict-cwd")
	}
	if sessionGiven {
		child = append(child, "--session", session)
	}
	if explicit["endpoint"] {
		child = append(child, "--endpoint", endpoint)
	}
	if explicit["timeout"] {
		child = append(child, "--timeout", timeout.String())
	}
	if explicit["idle"] {
		child = append(child, "--idle", idle.String())
	}
	// 恢复 `--` 终止符：否则以横杠开头的位置参数在子进程里会被再次当成开关。
	// --wait 绝不进 child:它是父进程自己的开关,子进程不认识它(会 exit 2)。
	if len(positional) > 0 {
		child = append(child, "--")
		child = append(child, positional...)
	}
	return child
}

func writeOutput(w io.Writer, label string, p []byte, stderr io.Writer) error {
	if len(p) == 0 {
		return nil
	}
	n, err := w.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		if label == "" {
			fmt.Fprintln(stderr, "winbash: 输出未写完:", err)
		} else {
			fmt.Fprintln(stderr, "winbash:", label, "输出未写完:", err)
		}
	}
	return err
}

// pruneDetachLogs 清掉 dir 下**本工具自己命名**的旧 --detach 日志,只留 mtime 最新的
// keep 份。
//
// 匹配规则刻意收得很紧:名字必须以 `winbash-detach-` 开头、以 `.log` 结尾,且是
// **普通文件**(目录同名也不碰)。用 ReadDir 逐项比对而不是 filepath.Glob —— 临时
// 目录路径里若带 `[` 之类的通配字符,Glob 会把它当模式,可能匹配到别的东西。
//
// 删不掉的(还在跑的子进程攥着句柄、Windows 不允许删)一律留着,不报错、不重试:
// 清理是顺手的事,绝不能让它把 --detach 本身变成失败。
func pruneDetachLogs(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type logEntry struct {
		path string
		mod  time.Time
	}
	var logs []logEntry
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, "winbash-detach-") || !strings.HasSuffix(name, ".log") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		logs = append(logs, logEntry{filepath.Join(dir, name), info.ModTime()})
	}
	if len(logs) <= keep {
		return
	}
	sort.Slice(logs, func(i, j int) bool { return logs[i].mod.After(logs[j].mod) })
	for _, l := range logs[keep:] {
		_ = os.Remove(l.path)
	}
}

// btoi 把 bool 当 0/1 用,给「有几个互斥开关被给了」这种计数用。
func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// defaultEndpoint 是端口文件的路径。按用户名区分,避免同机多用户互踩。
func defaultEndpoint() string {
	user := os.Getenv("USERNAME")
	if user == "" {
		user = "default"
	}
	return filepath.Join(os.TempDir(), "winbash-"+sanitize(user)+".port")
}

// sanitize 只保留可安全放进文件名的字符(本机的用户名含空格,例如 "Test User")。
func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}
