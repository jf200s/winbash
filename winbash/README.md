# winbash

bash 语法 + pwsh 能力的常驻 shell,给在 Windows 上干活的 AI 用。

> 解决的问题:AI 熟悉 bash 但 bash 管不了 Windows;pwsh 管得了但不熟、而且每次冷启约 480 ms。
> winbash 让 `ls | grep go` 这种命令照常跑,需要 Windows 能力时(服务、注册表、进程、系统信息)
> 不用换语法;上百条命令的总耗时从分钟级降到秒级。**连 `pwsh` 本身也被接管**,
> 所以 AI 顺手写的 `pwsh -Command '...'` 同样不再每次付 ~350 ms 的启动成本。

## 快速开始

**从源码构建** —— 新 clone 没有 `winbash.exe`(构建产物不进库),需要 Go 工具链:

```powershell
cd winbash
$env:GOPROXY = 'https://goproxy.cn,direct'   # 必须(海外网络可省):proxy.golang.org 在国内不通
go build -o winbash.exe ./cmd/winbash
```

构建产物就在 `winbash\` 下,直接跑:

```powershell
.\winbash.exe -c 'ls | grep go'          # bash 语义,但 ls/grep 是我们自己的实现
.\winbash.exe -c 'svc list --running'    # Windows 服务,不用切到 pwsh 语法
.\winbash.exe --json -c 'sys mem'        # 类型化 JSON 输出
```

- 第一次调用会自动拉起常驻 daemon,之后每条命令:**冷启动 63 ms / 已热 15 ms**
  (2026-10-17 实测,见下一行的口径)。
  原先这里写的是「约 70 ms / 约 22 ms」并标注**早期观察、本机无法证实** ——
  用 PowerShell 的 `Stopwatch` **直调进程**复测后,数字与那个量级**对得上了**,
  所以去掉「无法证实」的措辞;详见「性能怎么量」里的口径说明。
- daemon 空闲 30 分钟后自行退出,不留僵尸进程;也可以显式管理:

```powershell
 .\winbash.exe --status-json # schema=1 机器可解析状态（不拉起 daemon）
.\winbash.exe --status    # pid / cwd / 地址 / 引擎状态 + sessions=N running=M 与各具名会话的明细
.\winbash.exe --stop      # 停掉 daemon(不会为了停掉它而先把它拉起来)
```

想把 `winbash` 当命令名用,把 `winbash\` 目录加进用户 `PATH` 即可 —— 没有安装器、没有服务、
没有注册表项,卸载就是从 `PATH` 里删掉那一条。(**本机附注**:作者机器 2026-10-17 已这么配
—— 把 `winbash\` 追加进了 `HKCU\Environment` 的用户 `Path`,所以那台机器上直接写命令名就能跑;
这是本机配置,不是开箱状态。)

**③ 层有个硬前提**:真实工具(`sed`/`awk`/`find`/`head`/`tail`/`wc`/`sort`…)来自 Git for Windows
的 `usr\bin`(③ 层搜索路径把它排在最前)。没装 Git for Windows 时，不在搜索路径里的这些命令会 `127`；
如果裸命令只命中 `C:\Windows\System32` / `SysWOW64` 的同名程序，winbash 也会以 `127` 拒绝并提示
安装 Git for Windows 或改用显式路径，不再静默执行语义不同的 Windows `find`/`sort`
(Windows 的 `find` 是"在文件里找字符串"、`sort` 按本地代码页；显式路径仍可调用 Windows 程序)。

## 命令行

**一批查询要解析成一份 JSON**，用 `--json-batch -c 'sys os; sys mem'`。旧 `--json` 仍按命令输出数组。见下方「批量查询」的范围与失败语义。

| 参数 | 说明 |
|---|---|
| `--version` | 打印 `winbash version=<版本> protocol=<协议版本>` 并退出 0。纯本地信息命令，不连接/启动 daemon、不执行用户命令、不泄露 token，也不能与其他参数或位置参数同用 |
| `--help` / `-h` | 在 stdout 打印简短用法并退出 0（本地操作，不启动 daemon）；完整说明见本文件 |
| `--capabilities` | 打印本地能力清单：版本、协议版本、平台、稳定排序的 `features` 与 `output_modes`。配 `--json`（或 `-j`）输出 schema=2 的 JSON 对象，包含 `dependencies` 与 `native_validation`；纯本地、无副作用，只允许搭配 `--json`，不能与管理动作、脚本或其他参数同用 |
| `--batch` | 从 stdin 读 UTF-8 JSON 脚本数组；一批只用一个 CLI 进程、一次请求，按输入顺序返回结果数组。见「批量脚本」 |
| `--batch-envelope` | 仅与 `--batch` 同用：stdout 改为 schema=1 的**版本化结果封套**（`version` / `results` / `completed_count` / `stopped_at` / `reason` / `execution_uncertain` / `first_exit` / `failed_index`），在取消或结果超限时保留已完成进度并区分「结果缺失」与「未执行」。不带该旗标时旧数组输出字节不变。见「批量脚本」 |
| `--batch-compress` | 与 `--batch --batch-envelope` 同用；只压缩 daemon↔client 传输，stdout 仍输出原 JSON，压缩无收益时保持未压缩。 |
| `-c` / `--script` | 要执行的脚本(也可以直接写位置参数:`winbash ls -l`)。**-c 后面的位置参数**按真 bash 语义绑成 $0/$1…(`winbash -c 'echo $0 $1' foo bar` 输出 `foo bar`,与 `bash -c` 及脚本文件路径的绑法一致;修之前它们被静默扔掉)。参数按参数传,引号与空格原样保留。**与 `--serve`/`--stop`/`--status`/`--status-json` 不能同用**(`exit 2`)—— 管理开关只用于 daemon 管理,不会顺带执行脚本 |
| `--json` / `-j` | 输出类型化 JSON 数组。与 `--detach` 同用时,父进程 stdout 改为单个状态对象(`pid` / `log` / `wait`,等待时另带 `exit`),子进程的实际输出仍进日志。**是整次调用的开关,写在 `-c` 之前**。**与 `--serve`/`--stop`/`--status`/`--status-json` 不能同用**(`exit 2`)—— 管理开关只用于 daemon 管理,要看状态 JSON 用 `--status-json`(两者不能同用) |
| `--serve` | 前台运行 daemon |
| `--prewarm-pwsh` | 仅与 `--serve` 同用。后台提前启动一个 PowerShell 7 进程，占用相应内存，不阻塞监听。默认及自动拉起时不预热。见下文 |
| `--stop` / `--status` / `--status-json` | 停掉 / 查看 daemon(都不会把它拉起来)。三者都有 **5 s 上限**(`client.manageTimeout`),但那是**最后的保险**,不是常态:并发化之后它们**不再排队** —— op 分派在会话队列**之前**(见 `daemon.handleConn`),所以 daemon 正被一条长命令占着时它们仍会**立刻**返回真状态。5 s 只在 daemon 卡在关停这类极端情况下才兑现(端到端测试 `TestManageCommandsDoNotQueueBehindLongCommand` 钉着「忙时立刻返回」)。**`--stop` 的执行语义**:先把监听关掉、端口文件删掉(client 收到 OK 时 daemon 已经"消失"),再给正在跑的命令 **5 s 宽限**(`daemon.stopGrace`)让它收尾,到点仍在跑的会被取消 |
| `--endpoint` | 端口文件路径,默认 `%TEMP%\winbash-<用户名>.port`(按用户名区分,同机多用户不互踩)。文件里是**两行**:地址 + 随机 token |
| `--idle` | 空闲多久后 daemon 退出,默认 `30m`(`0` = 永不；负数用法错误 `exit 2`) |
| `--timeout` | 单次请求超时,默认 `300s`（`0` = 不设限；负数用法错误 `exit 2`）。客户端从编码请求开始计时；daemon 从收齐请求帧开始计时，会话初始化、排队和执行共用一份预算，出队已超时的脚本不会启动。两端计时差包括编码和传输时间，客户端超时本身不保证脚本未执行。自动启动 daemon 的等待另计；嵌套执行也受超时约束。 |
| `--fresh` / `--no-state` | 这条命令跑在**一次性会话**里:前面的变量 / `set -e` / `trap` / 函数影响不到它,它设的也不留给后面的命令。默认**不用**,会话照旧持久(见下文「会话级状态」) |
| `--strict-cwd` | **严格工作目录模式**:当前目录必须是可验证、可实际进入的绝对路径（daemon 在执行前重新验证，包括排队期间目录被删除的情况），否则返回非零且**不执行脚本**。默认关闭以保持旧交互兼容（切目录失败仅提示、仍在原目录执行）。支持 `-c`/`--script`、`--batch` 与 `--detach`；不能与 `--serve`/`--stop`/`--status`/`--status-json`、`--json-batch` 同用（`exit 2`） |
| `--session <名>` | 这条命令落到哪个**会话**。同名会话内严格 FIFO 串行、状态(变量 / 函数 / `set -e` / `trap`)照旧跨命令持久;不同名会话之间**真并行**。默认值取自环境变量 `WINBASH_SESSION_NAME`(并行子代理就不必每条命令都写这个 flag),空 = **默认会话**,与引入本选项之前完全等价。与 `--fresh` 不能同用(`exit 2`),也不能与 `--serve`/`--stop`/`--status`/`--status-json` 同用(`exit 2`)。会话名须为合法 UTF-8 且不含控制字符(换行/制表/ESC/NUL 等),否则 `exit 2`;空串为默认会话。**嵌套调用里静默不生效**,见下文 |
| `--detach` | 把 `-c`/`--script` 的脚本交给一个**脱离的** winbash 子进程执行,本进程立即返回:拉起 DETACHED_PROCESS + 独立进程组的子进程(父进程不 wait,脚本活过本次调用),子进程的 stdout+stderr 全部落进日志文件 `%TEMP%\winbash-detach-*.log`,父进程打出一行结果(含 pid 与日志完整路径)后 `exit 0`。**必须与 `-c`/`--script` 同用**(`exit 2`;位置参数不算),也不能与 `--serve`/`--stop`/`--status`/`--status-json` 同用(`exit 2`)。透传给子进程的是「执行脚本」这条路的**显式**参数:`--json`/`--fresh`/`--session`/`--endpoint`/`--timeout`/`--idle` 与 `-c` 后的位置参数;没显式给的用各自的默认(`--endpoint` 默认端口文件没问题 —— daemon 常驻 30 分钟,脱离进程来得及接上)。脚本跑成什么样(语法错、daemon 不在、退出码)只看日志,父进程一律报成功 —— **要父进程回传子进程的真实退出码就加 `--wait`**。拉起失败(exe 消失、临时目录不可写)才是父进程的错误。详见下文「后台任务:`cmd &` 与 `--detach`」 |
| `--wait` | 与 `--detach` 同用:父进程**等**脱离的子进程跑完,并把子进程的**真实退出码**原样带出去(脚本 `exit 7` → 父进程 7;语法错 → 与直接跑同码)。`Wait()` 返回非 `ExitError` 的失败、或 `ExitCode()` 给出非正值时给确定的非零码 `1`,绝不退化成 0。**必须与 `--detach` 同用**(`exit 2` + 三行式指路),重复给也 `exit 2`。不转发给子进程 |
| `--forget-session <名>` | 只销毁指定的空闲具名会话，不会拉起 daemon；只能搭配 `--endpoint`。详见下方「会话级状态与当前限制」 |
| bash 的启动选项 | `-noprofile` / `--norc` / `--noediting` / `--posix` / `-l` / `-i` **接受但无作用**。把 winbash 设成默认 shell 后,宿主/工具链会按 bash 的约定拼命令行(实测 `winbash.exe -noprofile -c …`),不接受它们就等于**一条命令都跑不了**。它们要求的都是"别做额外的事"(不读 profile/rc、无行编辑),而 winbash 本来就不读 profile、没有交互 REPL,所以行为上已经满足 —— 不存在被忽略的副作用。要求**额外行为**的选项(如 `-s` 从 stdin 读脚本)不在名单里,照旧按未知 flag 报错 `2` |

### 本地发现接口（无副作用）

AI 或脚本需要探测本机 winbash 时，优先用这三个纯本地命令，而不是先执行一条命令或读取端口文件：

```powershell
.\winbash.exe --version                 # winbash version=devel protocol=6
.\winbash.exe --help                    # 简短用法，stdout，exit 0
.\winbash.exe --capabilities            # 行式 key=value
.\winbash.exe --capabilities --json     # 单个 JSON 对象，schema=2
```

`--status-json` 输出 schema=1 的 daemon 状态 JSON（`schema` / `protocol` / `pid` / `cwd` / `addr` / `engine` / `prewarm_pid` / `sessions` / `running` / `dependencies` / `native_validation`）；daemon 直接构造结构化快照，不把人类文本反解析为 JSON。

`--capabilities --json` 输出结构（稳定键顺序，schema=2）：

```json
{
  "schema": 2,
  "program": "winbash",
  "version": "devel",
  "protocol": 6,
  "platform": "windows/amd64",
  "features": ["args", "batch", "capabilities", "..."],
  "output_modes": ["batch", "json", "json-batch", "text"],
  "dependencies": [
    {"name": "Git for Windows", "required_for": "Unix command layer", "status": "available", "path": "C:\\Program Files\\Git\\usr\\bin"},
    {"name": "PowerShell 7", "required_for": "resident Windows management layer", "status": "missing", "detail": "pwsh.exe not found in PATH or standard install locations"}
  ],
  "native_validation": {"acceptance": "not_run", "note": "cross-compilation is not runtime proof"}
}
```

- `dependencies[].status` 取值 `available` / `missing`；`path` 仅在 `available` 时给出，`detail` 仅在 `missing` 时给出原因。

- 这些命令不启动或连接 daemon、不创建/读取端点文件、不执行用户命令；输出不含 daemon token。
- `feature` 与 `output_modes` 列表去重并字典序稳定排序；新能力只增列，不删除或改名既有条目。
- `protocol` 是 client/daemon 共用的 `ipc.ProtoVersion`；新旧 daemon 混用时的拒绝规则见「升级与协议版本」。发现接口本身不探测正在运行的 daemon。
- 发布构建可在构建时用 `-ldflags "-X main.Version=<版本>"` 写入 `version`；未注入时为模块版本或 `devel`。

### CLI 最小契约矩阵与迁移说明

**迁移说明（负时长）**：此前 `--timeout`/`--idle` 给负数会被 `<=0` 当作「不设限 / 永不退出」，
容易把误配置静默当成无限制。现在负数一律是用法错误（`exit 2`，stderr 点名旗标并提示用 `0`）；
无限制必须显式写 `--timeout 0` / `--idle 0`。`0` 的既有含义不变，旧脚本若确实想无限制请改成 `0`。

| 场景 | 契约 | 副作用 / 失败语义 |
|---|---|---|
| `--serve` / `--stop` / `--status` / `--status-json` | 四者互斥，只能给一个；不能与 `-c`/`--script`、位置参数、`--json`、`--fresh`、`--session`、`--strict-cwd`、`--detach`/`--wait`、`--json-batch`、`--batch` 等脚本/JSON 参数同用（`exit 2`） | `--stop`/`--status`/`--status-json` 不自动拉起 daemon；`--stop` 先关监听并删端点，再给运行中命令最多 5 s 宽限；管理操作不受协议版本检查阻挡 |
| `--` | 终止 flag 解析；其后以 `-` 开头的词都是位置参数。有 `-c`/`--script` 时按 `$0/$1…` 原样绑定（含 `-dash`、`--json`）；没有 `-c`/`--script` 时位置参数拼成脚本文本 | `--detach` 子进程命令行同样在位置参数前补 `--`，避免二次被当 flag |
| 空脚本 `-c ''` / `--script ''` | 显式给了脚本旗标但文本为空（或仅空白）→ `exit 2`；不会再拿位置参数顶替第二份脚本 | 不执行任何命令，无副作用 |
| `--fresh=false` / `--no-state=false` | 布尔否定按实际值 false 处理：不启用一次性会话，仍复用默认/显式 `--session`；只有值为 true 才触发一次性会话及与显式 `--session` 的冲突（`exit 2`） | 环境变量 `WINBASH_SESSION_NAME` 只是 `--session` 默认值，不与 `--fresh` 冲突 |
| `--json=false` / `--wait=false` / `--detach=false` / `--strict-cwd=false` | 显式 false 等同关闭该开关：例如 `--wait=false` 无 `--detach` 也可正常运行脚本；`--detach=false` 本进程直接执行；`--strict-cwd=false` 走旧 cwd 路径 | 与必须开启的互斥项同给仍拒绝（如 `--json-batch --json=false` → `exit 2`） |
| `--timeout` / `--idle` | 默认 `300s` / `30m`；`0` 明确表示不设限 / 永不退出；负数 `exit 2` | `--timeout` 约束执行与排队（两端计时差见旗标说明）；自动拉起的 daemon 不转发 `--idle 0`，要永不退出请显式 `--serve --idle 0` |
| `--json` / `--json-batch` / `--batch` | `--json` 是整次调用开关，写在 `-c` 前；`--json-batch` 自带 JSON，只接受 `-c` 中的 ② 层只读查询且不能配 `--json=false`/位置参数/管理/`--detach`；`--batch` 从 stdin 读 JSON 脚本数组，不能与 `-c`、位置参数、管理、`--detach`、`--wait`、`--json`、`--json-batch` 同用（冲突均 `exit 2`）；`--batch-envelope` 只能搭配 `--batch` | `--json-batch` 在执行前整批校验，写入类查询一条都不执行；`--batch` 按序执行、非事务，已发生的副作用不回滚；两者遇到超时/结果过大/传输失败都不保证完整结果，不要自动重放 |
| `--detach` / `--wait` | `--detach` 必须配非空 `-c`/`--script`；`--wait` 必须配 `--detach` 且不能重复给（`exit 2`）。透传显式脚本参数并在位置参数前加 `--` | 父进程默认立即 `exit 0`，脚本结果只看日志；加 `--wait` 才等待并回传子进程真实退出码；`--wait` 自身不转发给子进程 |
| `--strict-cwd` | 当前目录须为可验证、可进入的绝对目录，否则 `exit 1` 且不执行脚本；不能配管理开关或 `--json-batch`（`exit 2`）；`--detach` 透传 | 排队期间目录消失也不执行；非严格模式默认仍只提示并在原目录执行 |

### 后台任务:`cmd &` 与 `--detach`

winbash 在执行前检查传入脚本的语法树。发现 `cmd &` 会**拒绝整段脚本,退出码为 2**,
不再只警告后继续执行。原因是请求结束会取消未完成的后台任务,即使返回成功也可能丢失结果。
例如 `echo before; sleep 10 &` 连 `before` 也不会输出。要前台运行就去掉 `&`;
要独立运行改用 `winbash --detach -c 'sleep 10'`,不要在脚本里再加 `&`。

检查包括子 shell、管道、函数体和条件分支里的后台语句,即使有 `wait` 也一样。
`&&`、重定向和引号里的字面 `&` 不受影响。检查不展开运行时才由 `eval` 或 `source` 读入的代码。

跨请求的后台任务用 `--detach`:

```text
winbash --detach -c '长任务 …'
winbash: 已脱离启动,pid=12345,日志: C:\Users\…\Temp\winbash-detach-4217712507.log
```

父进程立即返回;日志文件里看脚本的全部输出与退出情况。日志名用随机后缀而不是 pid:
日志句柄必须在子进程启动**之前**就绪,那时 pid 还不存在;起来之后再改名做不到
(子进程长期持有句柄,Windows 对无 `FILE_SHARE_DELETE` 的打开句柄拒绝改名)。

默认的 `--detach` 父进程一律 `exit 0` —— 脚本成败只落在日志里。要**拿到退出码**就加 `--wait`:

```text
winbash --detach --wait -c 'echo hi; exit 7'
winbash: 已脱离启动,pid=12345,日志: C:\Users\…\Temp\winbash-detach-4217712507.log
winbash: --detach --wait: 子进程 pid=12345 已结束,退出码=7
```

父进程此时会 `Wait` 子进程,并以**它的退出码**退出(`exit 7` → 父进程 7;语法错 → 与直接跑
同码;`Wait()` 返回非 `ExitError` 的失败、或 `ExitCode()` 给出非正值时 → 确定的非零码 `1`)。
`--wait` 不转发给子进程,单独给或重复给都是 `exit 2`。不带 `--wait` 的行为一字不变。

和 `--json` 同用时,父进程的 stdout 只输出一个 JSON 对象,不打印人读的启动文案:
`{"pid":12345,"log":"C:\\Temp\\winbash-detach-4217712507.log","wait":false}`。
加 `--wait` 时,对象在子进程结束后输出,`wait` 是 `true`,并包含 `exit`(包括成功的 `0`),
父进程自己的退出码不变。JSON 模式下等待成功时父进程不写 stderr,失败时仍保留诊断。
子进程的实际输出仍在日志里,`--json` 也仍然传给子进程。
拉起失败时没有 pid,因此不输出这个对象,错误照旧写 stderr。

日志回收:每次启动 `--detach` 时(**默认不带 `--wait` 也一样**)先清 `%TEMP%` 下**本工具
自己命名**的旧日志(`winbash-detach-*.log`,且必须是普通文件),按 mtime 清理后留 **20** 份,
加上本次新建的共 **21** 份;删不掉的(还在跑的子进程攥着句柄)留着,清理失败不影响 `--detach` 本身。

### 外部命令取消的边界（#16）

请求超时或 `--stop` 取消正在执行的 ③ 层外部命令时，winbash 尝试通过该命令专属的
Windows Job Object 终止其中的进程，包括加入 Job 之后派生并继承它的后代。
正常退出只释放 Job 句柄，保留命令原退出码；不会因命令正常返回就清掉有意留下的进程。
已经转发的输出不回滚。客户端若已先超时，可能收不到 daemon 的诊断。

② 层常驻 PowerShell 握手不占用执行 Job；握手取消时只终止引擎。
每次发送执行请求前才将引擎加入或复用 Job。已在排队时取消的请求不会发给引擎；
执行中取消则废弃引擎，尝试同时终止**实际继承本次 Job** 的后代。某些宿主（如部分
Microsoft Store / MSIX 版 pwsh）启动的子进程不继承 Job。即使引擎已加入 Job 且
终止 Job 成功，这些进程仍可能继续运行。winbash 不按 PID 扫描并强杀进程树。

若先前请求仍有活动进程，只把引擎加入新的内层 Job，让旧进程留在外层。每个引擎最多
自建两层；内层也有旧进程时，本次取消只终止引擎，避免误杀。旧进程退出后可再次复用内层 Job。

这是尽力回收，不是所有进程都已退出的保证：③ 层从启动到加入 Job 之间先创建的后代不在其中。
宿主限制等导致创建、查询、分配或终止 Job 失败时，取消操作回退到直接终止子进程并报告原因，
未被回收的后代仍可能持有管道。此机制不负责 daemon 崩溃或已正常结束的请求遗留的后代，
也不改变 `--detach` 启动器的行为。

验收（#53）：`internal/procjob` 用受控子进程直接检查 `IsProcessInJob`，强验当前 Job 的继承与终止，
并确认 Job 外的旧进程不会被误杀；`internal/pwsh` 的真实引擎用例按安装渠道分别断言 MSI 子进程继承
Job、MSIX/Store 子进程不继承，同时保留首帧旧子进程。测试日志用
`job-acceptance: host=... channel=... pwsh=... available=... inherited=... old-request-child-preserved=... descendant-survived-cancel=... degradation=...`
记录宿主、可用性与退化原因（MSIX 宿主限制或宿主拒绝分配 Job）；实现与测试都不扫描 PID 或强杀未确认属于当前 Job 的进程。

## 升级与协议版本

client 与 daemon 之间有协议版本(当前 **6**,见 `internal/ipc/ipc.go` 的 `ProtoVersion`)。
daemon 是**常驻**的(默认 30 分钟才退),且它由 client 用**同一个 exe 路径**拉起 —— 所以
「你替换了 `winbash.exe`、而旧 daemon 还活着」是**正常状态**,不是意外。

这种情况下新 client 连旧 daemon **会明确报错,不静默执行**:

```text
winbash: client: daemon 没有协议版本(它是旧版),与本端(6)不兼容
怎么办: 运行 `winbash --stop` 停掉旧 daemon,下次调用会自动用新 exe 重建
```

为什么宁可报错也不静默降级:协议一旦变化(例如 2026-10-16 把 stdin 从「一次性缓存」
改成「流式转发」),旧 daemon 会**忽略**新 client 发来的 stdin —— 脚本照样 `exit 0`,
而输入其实丢了。那正是本项目「不静默做错事」要消灭的失败形态,不能在新入口复现。
同一理由适用于 **3**:旧 daemon 不认识 `fresh` 字段,会当成没写 —— 于是 `--fresh`
静默退化成「复用会话」,而调用方以为已经隔离了。

同一理由适用于 **4**:旧 daemon 不认识 `session` 字段,会当成没写 —— 于是 `--session build`
静默退化成默认会话,并行的几条命令全挤在同一个队列里排队,而调用方以为已经分开了。

同一理由适用于 **5**:旧 daemon 不认识 `args` 字段,会当成没写 —— 于是 `winbash -c 'echo $0 $1' foo bar`
里的 `foo bar` 被静默扔掉,而真 bash 把它们绑成 $0/$1。

同一理由适用于 **6**:旧 daemon 不认识 `strict_cwd` 字段,会当成没写并在原目录执行 ——
`--strict-cwd` 承诺目录不可验证时不运行脚本,静默降级到旧目录比直接报错更危险。

处置只有一步:**`winbash --stop`**。`--stop`、`--status` 与 `--status-json` **刻意不参与版本检查** ——
否则「版本不匹配时先 `--stop`」这个推荐处置会被版本检查自己挡掉,陷入「要停它得先连上它」的死锁。

同理,**不认识的 `op` 一律拒绝**(`exit 2`),不落到「执行脚本」路径上。修之前 `switch req.Op`
只列了 `stop`/`status` 两个 case、没有 `default`,于是 `op:"restart"` 这类值会**静默执行请求里的脚本**
—— 调用方以为发的是管理命令,实际跑了任意命令。

另外两个**同类陷阱**(都是本机实测过的,不是推测):
- **`WINBASH_SESSION_NAME` 只影响「执行脚本」那条路**。它给 `--session` 提供默认值,但**不会**
  让 `--serve`/`--stop`/`--status`/`--status-json`/`--fresh` 变成用法错误 —— 判据是「用户有没有显式写这个 flag」,
  不是「值非空」。修之前按值判断,结果设了它连 daemon 都起不来,而 `--stop` 恰恰是上面那唯一的处置。
- **`--idle 0`(永不退出)只在 `--serve` 这条显式路径上成立**。自动拉起 daemon 时 `0` 不会被转发
  (它表达的是「不指定」而不是「永不」),所以用 `-c` 调起来的那只会落回默认的 30 分钟。
  真要常驻不退出,就显式跑 `winbash --serve --idle 0`。
- **同一 `--endpoint` 只启动一个 daemon**。手动 `--serve` 与自动拉起共用启动锁。
  已有监听时,再次手动启动会报错并以 1 退出,不覆盖原端点。用 `--status` 查看,
  需要重启时先 `--stop`,或者用不同的 `--endpoint` 隔离实例。

**启动就绪与端点代际**：daemon 先创建空端点文件、收紧 ACL、完成内部初始化并调用就绪钩子，
成功后才写入地址 + token；就绪失败或延迟期间端点没有可读地址，失败会清理未发布的空文件并返回明确诊断，
不会破坏新实例。token 每次 daemon 启动重新随机生成，充当该实例的**代际标识**：client 重试清理和
daemon 退出删除只对「地址 + token 都属于失败/退出那一代」的端点文件生效，同地址被新实例复用也不会误删。
传输不确定（超时、读响应失败、请求已送达 daemon 后连接断开）时**不重放用户脚本**；只有请求帧未完整送出的
发送阶段失败才允许安全重试一次。

另外两个环境变量,作用范围各不相同,别混:

| 变量 | 影响什么 | 默认 |
|---|---|---|
| `WINBASH_SESSION_NAME` | 只给 **`--session`** 提供默认值(不碰管理开关) | 空 = 默认会话 |
| `WINBASH_SESSION` | winbash **自己**派给 ③ 层子进程的标记,用来识别嵌套调用。使用者不该设它 | 不设 |
| `WINBASH_CMD_SHELL` | 认不出的 `.cmd`/`.bat` 是否交 `cmd /c` 代跑(代价:参数经 cmd 重新解析)。**必须在启动 daemon 前设置**；会话内 `export` 不会改变已运行 daemon 的环境 | **关** |
| `WINBASH_BENCH` | `go test ./cmd/winbash/ -run Latency` 是否跑延迟报告 | 关 |

## 可选的 PowerShell 预热

希望第一条 ② 层命令省去冷启动时，在单独的终端运行 `winbash --serve --prewarm-pwsh`。
预热只做握手，不创建会话。第一条使用 ② 层的请求（含具名、`--fresh`）独占这一个进程；
如果握手还没完成，请求会等它，仍受请求超时约束。其他会话按需启动自己的引擎，不共享状态，也不补充预热进程。
预热失败不会阻止 daemon 提供服务，真正需要 ② 层时再按原逻辑尝试启动。未被领取的进程会在 `--stop` 或 `--idle` 退出时回收。

`winbash --status` 的 `engine=warm` 表示有待领取的引擎（另列 `prewarm_pid=`）或已有会话报告引擎仍存活；
`warming` 表示预热握手尚未完成，`cold` 表示尚未启动，没有热引擎且启动失败时为 `failed`。
已失效或取消的引擎不会以旧 PID 继续报为 `warm`，下一次请求会重建。忙碌会话取上次完成的结构化快照，
具体会话请看原有的 `pwsh=` 行。只有 `prewarm_pid=` 表示下一个新会话可直接领取。

## 四层路由

每条命令由 `ExecHandler` 判层,顺序如下。

### ① 层:纯 Go 内建(bash 文本语义)

| 命令 | 参数 |
|---|---|
| `ls` | `[-l -a -h -1 -d -t -r] [路径...]`;默认按 POSIX **不列点文件**(要列用 `-a`)。`-d` 列**参数本身**而不展开目录:`ls -d */` 只给子目录名、`ls -ld 某目录` 只看那个目录的属性(与 bash 一致,也不打 `total` 行)。`-t` 按 ModTime **新→旧**(`ls -lt \| head` 看最近改动),并列 mtime 按名字升序;`-r` 逆序 —— 与真 ls 一致,逆转的是整个比较器,所以 `-tr` 的并列条目名字也是倒序;文件操作数(`ls -t *.go`)攒成一组排序、排在目录前面 |
| `cat` | `[-n] [文件...]`;无参数 = 读 stdin,`-` 也是 stdin |
| `grep` | `[-i -n -v -c -l -r -E -F -q -A N -B N -C N -m N -o -w -x -e P] PATTERN [文件...]`;无文件 = 读 stdin,`-` 也是 stdin |
| `egrep` | `grep -E` 的历史同义词。前置的 `-E` 算**显式**方言:`egrep -F` 按冲突拒绝(`conflicting matchers specified`,GNU 同)。不走 ③ 层是有意的:usr\bin 里的 `egrep`/`fgrep` 是**无扩展名 wrapper 脚本**,Windows 的 CreateProcess 执行不了,所以映射到自己的 grep(同一套方言仲裁) |
| `fgrep` | `grep -F` 的历史同义词。前置的 `-F` 算**显式**方言(修之前这个前置 `-F` 被**静默丢掉**,fixed-string 从未生效,`fgrep 'a.c'` 连 `abc` 都匹配);单独再给一遍 `-F` 不算冲突 |
| `which` | `[-a\|--all] [--layers] 名字 [名字...]`;认识下面**四层**,①/② 层报名字,③ 层报绝对路径。`-a` 列出**所有**匹配位置(按 PATH 顺序)。`--layers` 是**诊断**开关:逐行报出 ①② 层各命中与否、③ 层的每个目录分别是否命中,全都没有时给一行「结论 所有层都没有」并以 `1` 退出 —— 它回答的是「为什么没落到」而不是「落到哪」,所以不打印最终位置。不认识的开关**响亮拒绝**(`exit 2`)而不是当名字搜 |

`kill` 不在这张表里,但同样被接管了(2026-10-31 起)。它挂在 mvdan/sh 的**内建名表**上 ——
内建不走 `ExecHandler`,四层路由根本轮不到它,而上游又没有实现,原先任何形式都报
`unsupported builtin`。winbash 在 CallHandler 层把它翻译成 Windows 语义(Windows 没有
信号,只有两档力度):`kill <pid>...` 逐个执行 `taskkill /PID`(优雅尝试,成功静默);
`kill -9 <pid>` / `-KILL` 加 `/F` 强杀。`kill -l` 列出 POSIX 1–15 信号名对照表(注明
Windows 无信号,这只是名字到 taskkill 语义的映射),`kill -l 9` 给 `KILL`。`%1` 这类
作业号与 `-s` 等其它旗标一律**响亮拒绝**并给替代写法(查 PID 用 `ps`)。两点要知道:
优雅信号只有**带窗口**的程序收得到,控制台程序(如 `ping`)要用 `kill -9`;失败时该
命令 `rc=1` 且脚本继续(与真 bash 一致,`kill $PID || echo gone` 可用)。细则与回归见
[已知差异与限制.md](已知差异与限制.md) 的 `kill` 行(`internal/shell/killguard.go`)。

GNU grep 的两个高频选项 `--include` / `--exclude` **不支持**(① 层只有上表那些开关)。它们常被
写在 PATTERN **之后**(`grep -rn x --include='*.go' .`),而真 grep 靠 getopt 的 **permutation**
把选项挪到前面 —— 我们不做置换,所以这类写法里的 `--include` 会被当成**文件名**。修之前它的
行为是**静默半错**:stderr 报一句"路径不存在",stdout 却把全部文件都搜了,最后 `exit 0`
(过滤没生效而退出码说成功)。现在**响亮拒绝** `exit 2` 并给出替代写法:

```bash
find . -name '*.go' -exec grep -n PATTERN {} +     # 按文件名过滤
```

要 GNU 的完整方言就显式调真 grep(`<Git 安装根>\usr\bin\grep.exe`)。同理 `ls -R` 不支持 ——
错误信息直接指向 `find`(递归列目录在 bash 里的标准解法),不再只说"不认识的参数"。

`grep` 的方言仲裁(2026-10-31 起):**默认是 BRE**(真 grep 的默认方言,不是"整串字面")——
`.` `*` `[ ]` `^` `$` `\` 都是元字符,`\(...\)` 分组、`\{n,m\}` 区间重复,而裸的
`( ) { } + ? |` 是**字面**;`-E` 走 POSIX ERE;**`-F` 按字面匹配**。`-E` 与 `-F` 同给
(含 `egrep -F` / `fgrep -E` 这种经别名前置的)按 GNU **响亮拒绝**:
`conflicting matchers specified`、`exit 2` —— 修之前是静默按其中一个跑,而 `fgrep` 的
前置 `-F` 更是从未生效过(`fgrep 'a.c'` 连 `abc` 都匹配)。

高频选项都有真语义(输出格式逐字对齐真 grep,全部实测钉在 `grep_switches_test.go`):

- `-A N` / `-B N` / `-C N`:命中行之后/之前/两侧各带 N 行上下文。行号(`-n`)在上下文行
  用 `-` 后缀(命中行仍是 `:`);两组之间有没被覆盖的空档时补一条裸 `--`,相邻/重叠合并,
  **文件边界上也补**(游标是调用级的);`-A0`/`-B0`/`-C0` 显式给 0 也启用分组,完全不给
  上下文开关则永不打 `--`。某维度被 `-A`/`-B` 显式给过时 `-C` 对该维度让位(与顺序无关:
  `-A3 -C1` 与 `-C1 -A3` 都是 after=3/before=1)。`-c`/`-l`/`-q` 下上下文全部失效。
  非法的行数(`-Ax`、`-A 2x`、`-A -1`)按 GNU 报 `<值>: invalid context length argument`、
  `exit 2`。
- `-o`:只输出命中段,一段一行,行号/文件名前缀与整行同款;空命中不输出;与 `-v` 同给
  **一个字都不出**(被选中的行本来就不含命中段)但 exit 仍看有没有行被选中;与上下文同给
  时不打印上下文行但组间隔线照打;`-c`/`-l`/`-q` 优先。
- `-w`:全词匹配。词字符是字母、数字、下划线,按 **rune 解码的 Unicode** 判定(非
  ASCII 字母/数字也算:实测 `-w '中'` 不命中 `中文` —— 右邻的「文」挡住词尾边界;
  旧实现按 ASCII byte 判,在这类文本上会错放)。检查的是**命中段**两侧的词边界,不是给
  模式包 `\b`(模式以非词字符开头/结尾时两者不等价);对 `-F`、`-E`、`-o`、`-c`、`-x`
  都生效。已知残留:GNU 3.0 的左边界对非 ASCII 前邻字符**不拦**(实测 `-w '文'` 命中
  `中文`),我们按对称 Unicode 判、不命中 —— 详见已知差异表。
- `-x`:整行匹配,模式被隐式锚定到**整行**(部分命中一律不算);`-F` 时等价于"整行
  字面相等";`-o` 下唯一的命中段就是整行;`-v`/`-c`/`-n`/`-m` 照常叠加;整行命中两端
  是行首/行尾,天然是词边界,所以与 `-w` 叠加不用另设卡。
- `-m N`:每个输入最多 **N 条选中行**(即使 `-o` 也按行算:`-m1 -o` 对一行里三个 a
  照样给 3 段);`-c` 的计数同样封顶;`-m 0` 无输出、`exit 1`,连 `-c` 的计数行都不给
  (GNU 实测如此);负数不设上限(GNU 的 strtoumax 回绕);多个 `-m` 后者胜;到顶后
  **停止读入**:尾随 `-A` 上下文只吐已读到的行,到顶后本应选中的行整个跳过 —— 不输出、
  也不当作上一组的上下文(实测 `-m1 -A1` 对 `a1,a2,a3` 只给 `a1`)。非法值(非数字)
  按 GNU 报 `invalid max count`、`exit 2`。
- `-e PATTERN`:多模式(OR);模式可以 `-` 开头(`grep -e -x`);给了 `-e` 之后**所有**
  位置参数都是文件名(实测 GNU 同款);多个 `-e` 的 `-o` 输出按**行内位置**排序,不按
  `-e` 给出顺序;`-e` 缺参数 `exit 2`。

BRE 这一条是修过的:**早先默认按整串字面匹配**,于是这几个高频写法全部**静默给错值**
(同一份 `abc\nabbbc\nxyz\n` 输入、`grep -c` 的结果):

| pattern | 旧实现 | 真 grep |
|---|---|---|
| `^abc` | 0 | 1 |
| `abc$` | 0 | 1 |
| `a.c` | 0 | 1 |
| `ab*c` | 0 | 2 |
| `[ab]` | 0 | 2 |

`grep -q '^foo' file` 是最常见的一类判断,静默不匹配会让 `if` 直接走错分支 —— 所以默认
方言现在与真 grep 一致。实现在 `breToEre`:先把 BRE 翻译成 ERE,再走与 `-E` 相同的编译
路径(`internal/builtins/grep.go`)。

`-E` 里的 Perl 简写(`\d \w \s` 等)、`(?i)` 内联开关**明确拒收**,并给出 POSIX
替代写法(`[0-9]` / `[[:digit:]]` / `[[:alpha:]]` / `[[:space:]]`)—— 真 bash 在这里是**静默**按字面
处理的(`\d` 退化成 `d`),我们选择报错。

`-E` 的字符类按 **ERE 原意**处理:`[\d]` 是「反斜杠或字母 d」,不是 Perl 的数字类。这条值得写出来,
因为 Go 的 `regexp.CompilePOSIX` **不是**完整的 ERE —— 它不认字符类里的 `\`,直接报语法错。而 `[\d]`
是**合法**的 ERE,按"Perl 简写"拒掉会让脚本凭空失败(真 bash 给的是 exit 1「无匹配」)。
内部做法是把字符类内的 `\X` 归一化成 `\\X` 再交给 POSIX 引擎 —— 精确改写,而不是退回 Perl 引擎
(那样 `[\w]` 会变成词字符、语义静默改变,只在内容里正好有词字符时才显形)。

归一化要守住两个边界,**两个都踩过一次**:`\\` 是**已经转义**的反斜杠,不能再转一次(否则
`[\\]` 会变成未闭合的 `[\\\]`、`[\\d]` 会直接报语法错);`[` 或 `[^` 后**紧跟**的 `]` 是字面量,
不结束字符类(否则 `[\]]` 被截断成空集合,**静默**返回"无匹配")。这类改动的坏表现都是哑的 ——
一种像"你的模式写错了",一种像"真的没有东西匹配" —— 所以现在有 11 个 pattern 的 golden 表钉着,
期望值由真 Git Bash 生成,不手写。

`[:name:]` 这类**括号子结构**也算在内:`[[:alpha:]\d]` 是合法 ERE,类内的 `\` 按字面处理。
字符类的边界规则只有**一份**实现(`classEnd`),"这个位置在类内还是类外"这件事只判定一次 ——
早先 `normalizeEreClasses` 与 `firstPerlClass` 各写一套,于是 `[:alpha:]` 的收尾 `]` 被当成类的
结束,`\d` 落到"类外"而把一整段合法 ERE 响亮拒掉了。

### ② 层:Go 内建(底下转常驻 pwsh 子进程)

| 命令 | 参数 |
|---|---|
| `svc` | `list [--running\|--stopped] [--header]` · `status <名称>` · `start\|stop\|restart <名称>`;`Status` / `StartType` 取不到时（`Get-Service` 自己会给 null，少数服务如此）给 `Unknown` |
| `reg` | `get <键> [值名] [--header]` · `set <键> <值名> <数据> [--type T]` · `del <键> [值名]` · `keys <键>` |
| `ps` | `[名称或PID] [--header]`;经典旗标(`aux` / `-ef` / `-e` / `-f` / `-l` / `-u` / `-p`)与其它 `-` 开头参数**响亮拒绝**并给等价写法 |
| `sys` | `[os\|cpu\|mem\|disk] [--header]` |
| `pwsh` | `-c '<脚本>'` · `-Command '<脚本>'` · `<脚本文件.ps1>`(可带 `-NoProfile` / `-NoLogo` / `-NonInteractive`) |

默认输出 TSV 且**列序固定**;`--header` 给表头。要类型化 JSON 用全局的 `--json`。

**`pwsh` 接管了 pwsh 本身**:AI 顺手写的 `pwsh -Command '...'` 走常驻引擎,不再每次付
~350 ms 启动成本。它与其它 ② 层命令有一处不同 —— 列**来自数据本身**(PowerShell 对象的属性),
所以列名按字母序固定,而不是事先声明:单个标量给裸值(不套列名)、标量数组一行一个、对象成表。

- 被接管的形式:**只有** `-c` / `-Command` / 脚本文件。其它形式(`-File` 之外的 `-EncodedCommand`、
  `-Version`、交互式)一律**报错并指路**,不悄悄换成原生 pwsh —— 两者差 20 倍启动成本,
  静默切换会让人以为"反正都一样"(不认识的 flag 必须报错,这条在 ② 层也同样成立)。
- 兜底是**原生 pwsh 的全路径**(路径:`where.exe pwsh`);要交互式 shell 就直接用它。
- `pwsh -c 'Write-Host hi; Write-Output 7'` 按顺序返回文本和数字，配全局 `--json` 得到
  `["hi",7]`。每次未被抑制的 `Write-Host` 是一条字符串，不模拟颜色或 `-NoNewline` 拼接。
  普通信息记录不作为结果；要返回信息内容，请在脚本中显式取出 `MessageData`。
  `$Host.UI.Write*` 等直接主机写入不经过信息流，可能导致帧失步，请改用原生 pwsh 全路径。
- bash 的 `export` 对它是可见的(每次调用同步环境,走协议字段 `env`)。所以写 `pwsh -c '$env:X'` 要**用单引号**:
  双引号会被 bash 先展开 `$env` —— 这一点与真 bash 完全一致。
  **为什么走协议而不是拼在脚本前面**(2026-10-18 修):任何文本前导都会让「脚本以
  `param(...)` 或 `#Requires` 开头」失效 —— 那两样必须是 scriptblock 的第一条语句,
  否则报 `The term 'param' is not recognized`(实测;原生 `pwsh -File` 正常)。
  `cwd` 与 `env` 因此都收进了协议,由 `session.ps1` 在脚本**之外**处理。
- **`pwsh` 子命令跟随会话的 `cd`**(2026-10-18 修)。引擎是常驻进程,它的 cwd 是**启动那一刻**
  继承的 daemon 目录,而会话的 `cd` 发生在那之后 —— 所以 `pwsh` 子命令每条都把会话 cwd
  随请求带过去(协议字段 `cwd`,不是拼文本)。修前 `cd /tmp; pwsh -c 'New-Item x'` 会把文件
  **静默写进 daemon 的 cwd**,`cd /tmp; pwsh rel.ps1` 会报"读不到脚本文件"。
  相对路径的**脚本文件**也按会话 cwd 解析(修前按进程 cwd,明明在`/tmp`里的文件读不到)。

  **范围要说准**:这条只覆盖 `pwsh` 子命令。`svc` / `reg` / `ps` / `sys` 是 ② 层的**固定脚本**,
  不接收 `cwd` / `env` 协议字段,仍在引擎启动时那个 cwd / 环境下执行 —— 它们本来也不读写
  会话的相对路径,所以行为是对的;但**别指望** `cd /tmp; svc list` 会落到 `/tmp`。
  要跨这两类共享 cwd,先把 `pwsh -c 'Set-Location ...'` 之后的命令写进同一条 `pwsh` 调用。

  这里有一个 Windows 特有的坑,写下来免得下一个人重踩:`Set-Location` 会把路径里的
  `~` 当 home 展开,**连 `-LiteralPath` 都挡不住**,而 8.3 短名恰好含 `~` ——
  daemon 的 cwd 常落在 `C:\Users\TESTUS~1\AppData\Local\Temp` 这种形态上,于是它报
  `An object at the specified path C:\Users\TESTUS~1 does not exist.`,而同一路径
  `Test-Path` 为真。所以切目录前先 `(Get-Item -LiteralPath ...).FullName` 拿长名;
  `Resolve-Path` / `Convert-Path` 对短名原样返回,只有 `Get-Item` 给长名(都实测过)。

#### 批量脚本：`--batch`

```powershell
'["v=hello","echo $v","false","echo still-running"]' | .\winbash.exe --fresh --batch
```

上例第三条退出 1，第四条仍执行。stdout 是一个 JSON 数组，每项含 `exit`、`stdout` 和
`errors`（该脚本的诊断行和警告）；若 stdout 不是有效 UTF-8，`stdout` 为 `null`，
原字节在 `stdout_base64`。整次调用取首个非零退出码，全成功才返回 0。
与 `--json-batch` 不同，**这里执行的是任意普通脚本**，不限于只读查询，只接收可信输入。

- 从文件或管道读到 EOF 后才提交。先校验整个数组格式（1–256 条非空字符串，不能含 NUL，输入最多 1 MiB），再逐项解析执行。脚本本身拿到空 stdin。不能与 `-c`、位置参数、管理动作、`--detach`、`--wait`、`--json` 或 `--json-batch` 同用。
- 一批对应一个长度前缀请求帧（`op=script-batch`），在同一会话中顺序执行，排队和执行共享一次 `--timeout` 预算，结果收齐后一次返回，不是交互流。目录仅在批首对齐，变量和目录变化会传给下一项。`--fresh` 作用于整批，`--session` 指定持久会话，二者互斥。嵌套调用照旧在本地一次性会话运行。
- 超时、取消或编码后的结果超过 8 MiB 时不再启动剩余项。批次不是事务，已发生的副作用不会回滚。遇到传输、写出或结果超限错误，可能拿不到完整结果；请检查进程退出码及 stderr，不要自动重放。旧 daemon 不认识新操作时先执行 `winbash --stop`。
- **可选版本化封套（`--batch-envelope`）**：与 `--batch` 同用，stdout 改为单个 JSON 对象，旧 `--batch` 数组输出保持字节兼容。`--batch-compress` 仅对 daemon↔client 的封套传输启用 `zlib-json-v1`，客户端解压后 stdout 仍是同一份 JSON；默认关闭、压缩无净收益时回退未压缩，也不会提高 8 MiB 的逻辑结果上限。字段：`version`（当前 1）、`total_count`、`results`（只含已拿到完整结果的记录，格式同旧数组项）、`completed_count`（`== len(results)`）、`stopped_at`（0 基停止下标，全部完成为 `null`）、`reason`（`completed` / `cancelled` / `result_overflow` / `result_missing`）、`detail`、`execution_uncertain`、`first_exit`（`results` 中首个非零退出码，无则 0）、`failed_index`（`results` 中首个非零项下标，无则 `null`）。
  - `execution_uncertain=true` 表示 `stopped_at` 指向的脚本**已经启动但结果缺失**（取消/超限/编码失败），副作用可能已发生；`false` 表示该脚本尚未启动，且 `stopped_at` 之后的所有下标确定**未执行**。完整完成时 `stopped_at=null`、`execution_uncertain=false`。
  - 封套预算会预留外层元数据余量，结果接近 8 MiB 时可能提前停止以保住已完成 `results`。极端情况下仅省略 `detail` 以保持 JSON 可解析，不改写 `reason`/`stopped_at`/`execution_uncertain`/`results`；原始诊断仍在 stderr。
  - 非零退出但整批仍执行完时 `reason=completed`、`first_exit`/`failed_index` 给出第一处非零；CLI 退出码沿用首个非零（提前停止时为 1）。协议上是显式 `op=script-batch-envelope`，旧 daemon 会明确拒绝而不会伪装成旧数组。
- 在 Windows 上从本目录运行 `py bench-batch.py .\winbash.exe`，用独立热 daemon 对比 100 次直接调用与一批 100 条，报告 5 轮中位数。此处量的是每条脚本的端到端成本，不是纯 TCP 延迟。

#### 批量查询：`--json-batch`

```powershell
.\winbash.exe --json --json-batch -c 'sys os; sys mem'
```

- `--json-batch` 自带 JSON 输出，`--json` 可省略。仅用 `--json` 时仍逐命令渲染：单条 ② 层查询返回数组；执行多条时 stdout 可能拼接多份 JSON，stderr 会提示一次，不要把它当作一份文档。
- 用 `-c` / `--script` 给一组以分号或换行隔开的**只读查询**：`sys`、`ps`、`svc list/status`、`reg get/keys`。参数限字面量，含空格、反斜杠或通配符的值请用单引号。直接调用内建查询，不解析会话里的函数，不切换目录，不读取 stdin。与 `--detach`、管理操作、位置参数和 `--json=false` 互斥。
- 整批先检查语法和命令范围。混入写操作、`pwsh`、变量展开、管道、重定向、`&&`、后台任务等时，**没有一条会执行**，退出 2，stdout 为空，原因见 stderr。支持的查询自身的参数错误则计入对应的结果。
- 正常往返只输出一个对象，例如两条查询均无记录时：`{"ok":true,"exit":0,"results":[{"exit":0,"rows":[]},{"exit":0,"rows":[]}],"errors":[]}`。`results` 与执行顺序一致，成功的 `rows` 是数组，失败为 `null`。单条失败后继续；整体 `exit` 取首个非零码，也是 CLI 退出码，`ok` 表示整体成功。`errors` 是带查询序号的诊断数组，也写入 stderr。
- 协议：一次 `op=json-batch` 请求的 `script` 是查询列表，`out` 是上述单个文档的字节串。沿用会话队列和整次请求的超时；取消后不再启动余下的查询。超时、连接或输出写入失败时不能保证拿到完整文档，调用方也要检查进程退出码和 stderr。若旧 daemon 不认识此操作，请运行 `winbash --stop` 后重试。

### ③ 层:真实工具

搜索顺序 = **Git Bash 的 `usr\bin` 在最前**,后面跟真实 PATH。

- 所以 `sed`、`awk`、`xargs`、`sort`、`find`、`head`、`tail`、`wc`、`tr`、`cut` 都是 **Unix 语义**
  (Git Bash 版),不会撞上 `C:\Windows\System32` 里同名的 Windows 程序
  —— `find . -name '*.go'` 在 System32 那个 `find.exe`(在文件里找字符串)上会直接报参数错误。
- `git`、`go`、`node` 这些走系统 PATH,与你在终端里跑的一致。
- **自带路径的写法**(`./x.sh`、`/c/x/y.sh`、`C:\x\y.exe`)按**会话 cwd** 解析,不是进程 cwd
  —— 否则 `cd /tmp && ./t.sh` 会去 daemon 启动时那个目录里找。判"能不能直接执行"看的是
  **文件头是不是 PE**,不是扩展名:`.sh`/`.py` 这类带 shebang 的脚本因此能像在真 bash 里
  一样跑(`usr\bin` 的 `env.exe` 读 shebang 找解释器)。
- **`.cmd` / `.bat` 垫片会被翻译,而不是一律拒绝**(2026-10-19)。npm / pnpm / tsc 这些工具的
  入口都是批处理,一律拒绝等于把整个 Node 生态挡在门外。所以先认垫片的**形状**:只要它符合
  npm 系模板(收尾是 `"%_prog%" "%_cli%" %*`,变量值能一路展开到真实路径),就把「它要调哪个
  node 脚本」翻译成一次直接 exec —— **使用者传来的参数一个字节都不经过 cmd**,`&` `|` `^`
  `%VAR%` 原样到达(实测 `npm exec -- node -e ... 'c&d' 'e%F%g'` 四个参数逐字一致)。
  认不出来的批处理**保持拒绝**(`exit 126`)并给两条出路;想让 winbash 代劳必须**显式 opt-in**:
  在**启动 daemon 之前**设置 `WINBASH_CMD_SHELL=1`(PowerShell: `$env:WINBASH_CMD_SHELL='1'` 后调用 winbash;
  Git Bash: `WINBASH_CMD_SHELL=1 ./winbash.exe ...`;旧 daemon 已运行时先 `winbash --stop` 再设环境重新拉起)。
  **会话内 `export WINBASH_CMD_SHELL=1` 只改变当前 shell 会话的变量,不会改变已运行 daemon 进程的环境,
  因此不会打开兜底**;只想单次使用就直接写 `cmd /c ...`。兜底那条路会把参数交给 cmd 重新解析,
  所以它**默认关**,不替人做主。
- 子进程拿到的是**同一条** PATH,所以 `xargs`、`find -exec`、`make` 这类"子进程再 exec"也能找到工具集。
- **参数怎么送进去,这两类目标不是同一套规则。** Windows 上"父→子"的参数是拼成一条命令行字符串
  传的,由**子进程自己**按它认的规则拆回 argv,而这个规则不是 ABI 钉死的:
  - 原生程序(`git`、`go`、`node`)走 MSVC CRT 规则,Go 默认的 `syscall.EscapeArg` 正是这一套,没问题;
  - **MSYS/Cygwin 系程序**(`usr\bin` 里的 `awk`、`sed`、`find`、`grep`、`sort`、`xargs`…)走的是
    bash 式 `build_argv`,里面 `\` **没有任何转义含义**。两套规则不兼容,所以凡是从我们(原生进程)
    启动它们,MSVC 风格的 `\"` 会被解析成"字面 `\` + 引号结束":

        awk 'NR==1{print "quoted-ok"}' f   →  awk: NR==1{print \quoted-ok\}  (backslash not last character)

    修法是不给它们走 MSVC 规则:按其自身规则改用**混合引号 + 相邻段拼接**(含 `'` 的段用 `"` 包,
    其余用 `'` 包),这条路不需要任何转义,任意字节串都能完整送达。判定靠"文件里有没有导入
    `msys-2.0.dll`/`cygwin1.dll`",结果按路径缓存且不进热路径。实现与实测表见
    `internal/shell/msysargv.go`。
  - **`cmd.exe` / 批处理**是第三套规则:cmd 自己重新解析整条命令行,不是 MSVC CRT。Go 在
    Windows 上只把 argv 拼成一条命令行字符串,`syscall.EscapeArg` 的规则挡不住 cmd 的元字符
    (`&` `|` `^` `%VAR%` `!VAR!` 等)被二次解释。因此默认绝不把参数交给 `cmd /c`;
    只有显式开启 `WINBASH_CMD_SHELL=1`(且必须在 daemon 启动前设置)才走那条兜底。


### ④ 层:兜底

找不到的命令给**三行式错误**(问题 + 怎么办)并返回 `127`;已识别的坑(bash 指向损坏的 WSL relay、
MSYS 的 `/v` 参数改写、把 POSIX 路径喂给 Windows 工具)会在原错误之后补一条翻译,原错误不改写。

**路径错误用 POSIX 措辞,不泄漏 Win32 细节**(2026-10-18)。`ls` / `cat` / `grep` 遇到路径失败时,
"问题"那行与真 Git Bash 的**对应命令**逐字对齐 —— 注意**各命令格式并不相同**,
这是 GNU coreutils 本身的做法,不是我们随意统一:

```
ls nope.txt      winbash: ls        问题: cannot access 'nope.txt': No such file or directory
                 真 bash           ls: cannot access 'nope.txt': No such file or directory

cat nope.txt     winbash: cat       问题: nope.txt: No such file or directory
                 真 bash           cat: nope.txt: No such file or directory

grep x nope.txt  winbash: grep      问题: nope.txt: No such file or directory
                 真 bash           grep: nope.txt: No such file or directory
```

只差三行式外壳(`winbash: <命令>` / `问题:` / `怎么办:`)。**`cannot access` 是 ls 独有的措辞**;
实测 GNU 内部就不统一 —— `cat` / `grep` / `wc` 给裸的 `<路径>: <原因>`,`head` / `tail` 用
`cannot open 'x' for reading`,`sed` 用 `can't read`,`awk` 用 `fatal: cannot open file`。
所以**不要**把三者统一成一种:统一必然与其中两个对不上。`TestCatPathProblemUsesBareCoreutilsFormat` /
`TestGrepPathProblemUsesBareCoreutilsFormat` / `TestLsPathProblemKeepsCannotAccess` 逐命令钉着这件事
(含 `ls -d` 分支,那是另一处独立调用点)。

**两条有意不照搬 GNU**:`cat 大文件 | head` 在真 bash 里是被 SIGPIPE 直接杀掉(rc=0、stderr 空),
`cat f > /bad/x` 由 **shell 层**拦截、cat 根本没启动 —— 所以那两种情况 GNU 并没有"cat 的措辞"可对齐。
winbash 不会因 SIGPIPE 被杀(它自己管着输出端),因此仍显式报 `cannot write output: …` /
`cannot read standard input: …`。报出来比照抄一句"什么都没有"有用(`TestCatWriteAndStdinProblemsStayExplicit`)。

修之前是 `GetFileAttributesEx C:\Users\...\nope.txt: The system cannot find the file
specified.` —— 三个问题都直接影响「AI 能不能自己修」:**泄漏 Win32 API 名**(`GetFileAttributesEx`
/ `CreateFile`)、**把用户写的相对路径换成绝对路径**、**用 Win32 长句而不是 POSIX 措辞**。
措辞在 `internal/builtins/oserr.go`,七类错误(`No such file or directory` / `Not a directory` /
`Permission denied` / `Is a directory` / 非法字符 / `EISDIR` / 未知 errno 的 `I/O error (Win32 error N)`)。

**重定向与 `source` 走的是另一条路,也已对齐**(2026-10-18)。它们的失败由 mvdan/sh 的
`OpenHandler` 产生,不经过上面那些命令内建的措辞层,原先原样端出 Go 的错误:

```
echo x > /bad/y    修前: open C:\Program Files\Git\bad\y: The system cannot find the path specified.
                   修后: /bad/y: No such file or directory
                   真 bash: line 1: /bad/y: No such file or directory
source nope.sh     修后: source: nope.sh: No such file or directory
echo x > adir      修后: adir: Is a directory
echo x > /c/Windows/System32/drivers/etc/__nope
                   修后: /c/Windows/.../__nope: Permission denied
```

覆盖 `>` / `>>` / `<` / `2>` 与 `source`。**这需要给 mvdan/sh 打一个补丁**(把
`switch err.(type)` 换成 `errors.As`,即上游自己的 TODO),见
`third_party/mvdan-sh/WINBASH-PATCH.md` §3 —— 否则 handler 无法自定义文案而不改变
"重定向失败只让那条命令失败、脚本继续"这个语义。回归在
`internal/shell/openerr_test.go`,其中 `TestRedirectFailureDoesNotAbortScript`
盯的是**控制流**而不是字符串。

两处细节值得知道:
- **`Not a directory` 与 `No such file or directory` 在 Windows 上是同一个 errno(3)**,
  靠"路径里有没有把文件当目录用"的结构检查区分 —— 真 bash 分得很清,而它决定 AI 下一步是改结构还是找文件。
- **`cat 某目录`**:Windows 上 `os.Open` 一个目录会**成功**,失败要到第一次 `Read` 才发生(给
  `Incorrect function.`)。所以 `cat` 在 open 之后显式 stat 判目录,而不是靠错误码猜 —— 猜 `ERROR_INVALID_FUNCTION`
  是错的,那是通用错误码。

**`cd` 与 `>&` / `<&` 也补完了**(2026-10-18)。它们比上面那批更难,因为都在 mvdan/sh 的
**内建**里:`cd` 直接改 runner 的当前目录,连 `OpenHandler` 都不过;`>&` / `<&` 是语法层
的重定向处理。所以只能给上游打补丁(`WINBASH-PATCH.md` §4):

```
cd nosuch          修前: cd: no such file or directory: "nosuch"
                   修后: cd: C:\Program Files\Git\nosuch: No such file or directory
                   真 bash: cd: nosuch: No such file or directory
cd plain.txt       修前: cd: no such file or directory: "plain.txt"     ← 它明明存在
                   修后: cd: plain.txt: Not a directory
cd ""              修前: cd: empty directory path
                   修后: cd: null directory                             (真 bash 同)
cd a b             修前: usage: cd [dir]
                   修后: cd: too many arguments                         (真 bash 同)
unset OLDPWD; cd - 修前: cd: null directory      ← 把「你还没 cd 过」说成「你给了个空目录」
                   修后: cd: OLDPWD not set                             (真 bash 同)
echo x >& 99       修前: unhandled >& arg: "99"
                   修后: 99: Bad file descriptor                        (真 bash 同)
```

三处共性缺陷:路径被 `%q` 多包一对引号、消息首字母小写、**错误原因被丢掉**。
最要紧的是第二行 —— 上游把「stat 失败」与「不是目录」合成一个分支,于是 `cd` 一个
**存在的文件**会说"不存在"。这决定 AI 下一步是去建目录还是查自己的路径,所以必拆。

`cd ""` 与 `cd -`(OLDPWD 未设置)这两条**都是空串**,但真 bash 给的措辞不同
(`null directory` / `OLDPWD not set`)。所以区分只能在 `case "cd"` 里做 ——
那是唯一还知道「用户写的是 `-`」的地方;等空串流进 `changeDir` 就已经分不出来了。

`cd` 报错里仍是 **Windows 绝对路径**(不是用户写的 `nosuch`),根因是 winbash 的
`normalizeCdPath` 在参数进 interp **之前**就改写了,而 interp 没有 API 能把原串带回来。
这与 `pwd` 的既定设计一致(见 [已知差异与限制.md](已知差异与限制.md) 的 `pwd` 那行),所以本轮只对齐措辞。
回归在 `internal/shell/cdwording_test.go`(8 个 Test / 18 子用例;多出的 `TestCloseStdoutReportsWriteError` 是 `>&-` 那轮补的)。

## 安全边界

daemon 监听 `127.0.0.1`,端口写在一个**端口文件**里 —— 两行:地址 + 一个 128 位随机 token,
每个请求都要带对 token。端口文件按「先建空文件 → 收紧 ACL → 再写地址与 token → 再收紧一次」
的顺序落盘,写 token 时 ACL 已收成**只有当前用户**
(`icacls /inheritance:r /grant:r <用户>:(R,W,D)`);收不紧(icacls 失败或拿不到 `USERNAME`)
时 daemon **拒绝启动**并删除文件,而不是带着可被同机进程读到的 token 继续服务。

端口文件的创建与发布全程持有**同一个句柄**(`internal/daemon/endpoint_windows.go`):
`CreateFileW(FILE_FLAG_OPEN_REPARSE_POINT)` + `GetFileInformationByHandle` 拒绝已是
reparse point(符号链接/junction)或目录的端点;共享模式只有 `FILE_SHARE_READ`
(不含 WRITE/DELETE),因此 ACL 收紧、Ready 回调到写 token/fsync 期间路径不能被写入、
改名、删除或替换,按路径调用的 `icacls` 只能作用于已锁定的文件;token 写入与 fsync 也走同一句柄,
不按路径重开。失败清理先关闭发布句柄,再按路径重开并用卷序列号 + 文件索引确认仍是本实例打开的文件
才标记删除；路径若在关闭与重开之间被换成别的文件或 reparse point,清理会拒绝操作,不误删替换目标。

它挡的是:**同机其他用户**,以及**沙箱进程**借 daemon 的身份执行命令。
修之前端口文件只有一行明文地址、ACL 里还继承着 `CodexSandboxUsers:(I)(M)`,
于是一个低权限沙箱进程读一下文件就能裸 socket 发一帧,以 daemon 属主身份跑任意命令
(实测 `whoami` 返回属主名),也能发 `{"op":"stop"}` 把别人的 daemon 打停。

两件它**不挡**的事,说清楚免得误解:

- **同一个用户的进程**。那种进程本来就能读你的文件、注入你的进程 —— 在 Windows 上无从
  防起,也不是本项目的威胁模型。**token 不是万能钥匙。**
- **端口文件可被改写**。能写它的进程可以把它指向自己的监听器;ACL 收紧后那也仅限于当前用户,
  与上一条同源。发布窗口内的 reparse point/替换防护针对的是沙箱组或其他账户把路径重定向到
  别的目标:它们无法通过发布句柄的共享锁改名/删除/替换,拿不到受保护 DACL 的 token。

若 `icacls` 收紧失败(权限或本地化问题),或环境里没有 `USERNAME` 因而构造不出授权参数,
daemon 会删除端口文件并**拒绝启动**(`--serve` 退出码 1,错误里点名原因与处置)。
第一次收紧失败时删除的是还没有 token 的空文件;写 token 后的第二次收紧失败也会删除文件,
只有删除本身也失败时才可能残留(错误里点名路径,需要手工删除)。

这也意味着两类环境会从「能用」变成「拒绝启动」:`USERNAME` 缺失的服务账户/计划任务,
以及 `--endpoint` 指向 FAT32 / exFAT / 部分网络共享这类不支持 ACL 的卷。经 client 自动
拉起 daemon 时，若子进程在就绪前退出，client 立即报告退出原因和最多 4 KiB 的 stderr 尾部
（例如缺少 `USERNAME` 或 ACL 收紧失败）。仍在运行但未就绪时，保留 20s 启动等待上限。
启动完成后，自动拉起的 daemon 将 stderr 切换回 `NUL`，不依赖调用方的管道、不落盘。
手动运行 `--serve` 时，stderr 仍写到调用方指定的目的地。

## 嵌套调用

在 winbash 里再调 `winbash` 是**支持**的,行为与真 bash 的嵌套 `bash` 一致:内层是独立进程,
两边的 `cd` 与变量互不影响。

为什么值得专门说一句:daemon 现在并发处理连接,但**会话内严格 FIFO 串行** —— 而这条正在跑
的命令正占着它自己那个会话。内层若去连同一个 daemon、又落到同一个会话,就会排在自己后面:
外层等内层退出、内层等外层让出队列,两边等到 `--timeout`(默认 300 s)才散场 —— 表现是
"卡住五分钟"。所以 ③ 层派生给子进程的环境里带一个 `WINBASH_SESSION` 标记,client 见到它就
改走**本地一次性会话**,不连 daemon。代价是这一次丢掉了常驻的速度(新建 ① 层状态;用到 ② 层
时引擎按需再起,约 350 ms)—— 嵌套不是热路径,这里**正确**优先于快。

附带三条:

- 嵌套里的 `--status` / `--stop` / `--status-json` 会**报错**:它们要看/停的正是"自己所在的那个 daemon"。请从外面执行。
- **嵌套里 `--session` 静默不生效**(已知限制)。这条路走的是本进程内的一次性会话
  (`client.RunTimeout` 的嵌套分支),`Session` 选项在那条路径上**根本没被应用** —— 写
  `--session build` 不报错,但也不会真的落到 build 会话。要分会话就在**非嵌套**的调用里指定。
- **非嵌套调用完全不受影响**,照旧走常驻 daemon。

## 故障排查速查

只做索引:现象 → 去哪节看。细节都在指到的节里,这里不重写(指路用小节名,行号会漂)。

| 现象 | 去哪看 |
|---|---|
| 替换过 `winbash.exe` 之后报「daemon 没有协议版本(它是旧版),与本端(6)不兼容」 | **「升级与协议版本」**:旧 daemon 还活着是正常状态,处置只有一步 `winbash --stop`;`--stop`/`--status`/`--status-json` 刻意不参与版本检查,否则「要停它得先连上它」会死锁 |
| 设了 `WINBASH_SESSION_NAME` 之后 `--stop`/`--status`/`--status-json`(或拉 daemon)出问题 | **「升级与协议版本」的「同类陷阱」**:它只给 `--session` 提供默认值,**不碰** `--serve`/`--stop`/`--status`/`--status-json`/`--fresh`(按值判断导致连 daemon 都起不来的旧 bug 已修;但这个变量只影响「执行脚本」那条路) |
| 嵌套调用(winbash 里再调 winbash)里写 `--session`,不报错但也没落到那个会话 | **「嵌套调用」**:嵌套走本进程一次性会话,`--session` 在那条路径上**静默不生效** —— 要分会话就在非嵌套的调用里指定;`--status`/`--stop`/`--status-json` 在嵌套里则直接报错 |
| 从 winbash 会话里跑 `smoke-gitbash.sh`,以 `2` 退出 | **「开发」**:smoke 刻意拒绝从 winbash 会话启动 —— 那 4 条 daemon 管理断言会齐刷刷假红;请从真 Git Bash 跑(`& 'C:\Program Files\Git\bin\bash.exe' ./smoke-gitbash.sh`) |

## 值保证与输出

- **值保证**:`0xa` → `10`、`STATE: 1` → `Stopped`、`86,488 K` → `86488064`;任何输出**无 ANSI 色码**。
  这些转换实际由 **PowerShell 侧**的 `.ToString()` 完成(数据在源头就是干净的),不是 Go 侧再洗一遍。
  Go 侧保留 pwsh 返回的十进制整数（包括注册表 QWORD）：TSV 不经浮点舍入，`--json` 输出数字而非字符串。
  读取大整数时，下游 JSON 解析器也应使用支持整数精度的类型。
  **ANSI 色码**:`sanitizeCell` / `cellText` 每个单元格都过一遍 `StripANSI`
  —— 目前 pwsh 子进程用 `CREATE_NO_WINDOW`、检测不到终端所以不会上色,但那是环境使然,不是保证。

### 机器读取：TSV 与大整数的明确规则

**给机器/脚本解析时优先用 `--json`**（整次调用输出一个 JSON 数组；`--json-batch` 输出单个版本化文档）。
TSV 是面向人/AI 的固定列视图，不是可逆转义格式：

| 项 | TSV（默认） | JSON（`--json`） |
|---|---|---|
| 行/列边界 | 一行一条记录，Tab 分列；列顺序由命令固定（`--json-batch` 等见对应小节） | 标准 JSON 转义；字符串里的 Tab/换行/控制字符原样可逆 |
| 值里的 Tab / CR / LF | ② 层在渲染前统一替换为**一个空格**（`sanitizeCell`），不保留原始边界 | 保留原值（由 `encoding/json` 转义） |
| ANSI 色码 | 出口前剥离（`StripANSI`） | 字符串值原样保留（不静默改值） |
| 表头/对象键清洗后重名 | 同一批键按原始键排序，后出现者确定性追加 `#2`/`#3`…；取值始终按原始键查，不靠显示名往返 | 键名原样保留，不碰撞 |
| 数组（如多值/二进制） | 各元素先清洗再用一个空格连接，TSV 无法还原边界 | 保持 JSON 结构/类型 |
| 大整数（含注册表 QWORD） | 直接输出十进制字面量，不经浮点舍入 | 输出 JSON **数字**字面量（不是字符串），保持现有类型；可超过 IEEE-754 安全整数 `2^53-1`（如 `18446744073709551615`） |

- 读大整数时，下游 JSON 解析器必须支持整数精度（Go 用 `json.Decoder.UseNumber`，Python 用 `int`，
  JavaScript 需 BigInt/无损解析库）；**不要**先解析成 `float64`/`Number` 再比较或写回。
- 现有 TSV 输出格式**不静默改变**；本版也没有内置「可逆 TSV」模式。需要无损原值请走 `--json`；
  若未来增加可逆 TSV，必须是显式 opt-in 的新接口，不能改变默认 TSV 文本和现有 JSON 类型。
- 回归：`internal/winmgmt/common_test.go` 的 `TestTSVSanitizesWhileJSONPreservesExactValues`、
  `TestRecordIntegerPrecision`、`TestTableOfDisambiguatesSanitizedHeaderCollisions`；
  `output.TSV` 只做原样拼接，不承担清洗。
- **退出码**:`0` 成功 · `1` 一般错误 · `2` 用法错误 · `126` 不可执行 · `127` 命令未找到。
- **不认识的 flag 一律报错退出**,不会静默忽略。

**性能怎么量**:**先说口径 —— 口径决定能不能测出信号**。两种,别混:

| 口径 | 结果 | 什么时候用 |
|---|---|---|
| **PowerShell 直调进程**(`& $exe -c '…'` + `Stopwatch`) | 信号干净。2026-10-17 实测:冷启动(拉起 daemon + 执行)**63 ms**、已热**15 ms**、批量 12 条 **595 ms**(50 ms/条) | 报绝对值用这个 |
| **端到端**(Git Bash 里手测) | 本机**测不出信号** —— 启动一个进程约 700 ms(`cmd.exe` 空转基线),把 winbash 的开销整个淹掉 | 只做相对比较,别报绝对值 |

正因为在 PowerShell 直调口径下测出了信号,开头那对数字(冷 **63 ms** / 热 **15 ms**)已
不再标「早期观察」;**Git Bash 口径仍测不出**,所以别在那个口径下引用绝对值。

**2026-10-31:① 层那对无口径的「20 次 `echo x`:winbash 0.783s vs 真 bash 0.689s」按本口径重测换掉**
(同机:AMD Ryzen 9 8945HX;winbash 侧用独立 `--endpoint` 临时端口文件)。口径:PowerShell
`Process.Start` 直调进程 + `Stopwatch` 计 **spawn→exit** 全程;先单独量一次**冷启动**(daemon 未起,
含拉起),热身(热路径 1 次、bash/cmd 各 2 次)后各连跑 **20 次**:

| 20 次 spawn→exit | 总和 | 均值 | 区间 |
|---|---|---|---|
| winbash `-c 'echo x'`(引擎已热) | 332.5 ms | **16.6 ms/次** | 14.5–22.3 ms |
| 真 Git Bash `bash -c 'echo x'` | 748.2 ms | **37.4 ms/次** | 34.7–45.6 ms |
| 进程基线 `cmd /c exit` | 275.6 ms | **13.8 ms/次** | 12.0–19.4 ms |

冷启动单次 **72.2 ms**;复跑一遍为冷 65.3 / winbash 15.3 / bash 33.3 / 基线 14.1 ms/次,同结论。
绝对值都含 spawn 基线:扣掉它,winbash 热路径只剩约 2 ms 的 IPC 往返(两次复测 1.2–2.8 ms),
真 bash 要付约 19–24 ms 的 msys 进程初始化。**结论随口径翻转**:旧结论「① 层不比真 bash 快」
出自量法失传的数字(0.783/20≈39 ms,恰与真 bash 单次 spawn 同量级 —— 推测两边都量在进程启动
开销里);可信口径下 ① 层热路径**比真 bash 快约 2.2×**,但单次冷调(72 ms)比真 bash 一次
spawn(37 ms)慢,**批量/常驻场景才占优**。

**量并发时不要用 PowerShell 的 `Start-Job`** —— 每个 job 起一个独立的 PowerShell 进程,
量出来全是 job 机制自己的开销:同一件事实测 `Start-Job` 给 **3205 ms**、Go 里直调给
**1077 ms**,差三倍。要并发就用 Go(测试里的并发用例已经够用),别拿 shell 的作业控制当基准。

能复现到微秒的是进程内 benchmark:

```powershell
go test ./internal/shell/ -run '^$' -bench BenchmarkSessionRun -benchtime=200x
```

它量的是 interp 的一次 `Run`。**2026-10-17 实测:纯 `echo` 约 13.9 µs/op、
`echo hello | grep hell` 约 146 µs/op**(AMD Ryzen 9 8945HX,16 核 32 线程,
`-benchtime=200x`)。

这里原先记的是 6.4 µs / 119 µs —— 但那条**没写测在哪台机器上**,而两次数值差约 2×,
于是分不清是版本退化还是换了机器(一次独立评审也量到 12.9 µs / 135 µs,同量级)。
所以从现在起 benchmark 数字必须**连日期与 CPU 一起记**:换机器先重测再比对,
别拿两台机器的数互相印证。

端到端那 20 ms 量级里,绝大部分是**进程创建与 IPC 往返**,不是 winbash 本身。

**① 层在引擎已热口径下比真 bash 快**(2026-10-31 重测,20 次 spawn→exit:winbash **16.6 ms/次** vs
真 `bash -c` **37.4 ms/次**,约 2.2×;省的是真 bash 每次都要付的进程初始化,不是解释器变快。
单次冷调要拉起 daemon,72 ms,比真 bash 一次 spawn 慢 —— 批量场景才占优,口径与明细见「性能怎么量」)。
它的价值仍是**语义可控** —— `ls` 永远是自己的 `ls`,不被 PATH 上重名的 Windows exe 抢走。
省时间的地方在 **② 层**(吃掉 pwsh 的 ~350 ms 冷启动):**3.7 倍**是评估报告的口径
(daemon 冷、逐次摊),而 2026-10-17 在「引擎已热、连跑 5 次」下量到 **20.6×**
(2038 ms → 99 ms)。两个都真,口径不同 —— **别混着引用**,对外说法用「重复调用 ② 层比每次
冷启 pwsh 快一个数量级」。再加上「不用换语法」;① 层那点快主要省在进程初始化,别把卖点押在它上面。

## 已知差异与限制

与真 bash 相比的差异整表、连同测试覆盖档案(哪些差异有测试钉住、哪些只是弱覆盖),
已原样搬到 **[已知差异与限制.md](已知差异与限制.md)**;下面保留会话状态与当前用法限制。

### 可运行的 Bash 兼容清单

兼容范围以 `compat-checklist.json` 为边界，而不是无限追平 Bash。清单用固定夹具目录、显式参数/stdin/cwd，
逐条写明 AI 白名单用途的 `allow` / `deny` / `careful` 与 `same` / `rejected` / `difference`，并强制每条登记
`opt_in` 与 `output_compatible` 两项验收字段（现有默认行为不得静默破坏兼容；新接口是否 opt-in 必须写明）。

```powershell
go test ./internal/shell -run '^TestBashCompatibilityChecklist$' -v
```

- `same`：与真 Git Bash 逐条比较退出码、stdout、stderr；覆盖参数 `$0/$1`、非零退出码/错误输出、stdin/stdout I/O、夹具 cwd 读取。
- `rejected`：winbash 必须在执行前以 `exit 2` 拒绝并给出 stderr 原因（如 `ps aux`、`ls -R`、`cmd &`）。
- `difference`：已文档化的差异（如 `pwd` 返回 Windows 盘符路径），同时断言当前形状与真 Git Bash 不同，防止清单悄悄过期。
- 改动兼容面时同步更新清单和本文件；清单校验是普通 `go test ./...` 的一部分。

### 常见写法对照:哪些不能等价替换

下面这些写法会报用法错(`exit 2`)。winbash 不提供 `--compat`,也不会自动改写命令。
按你要查的内容选替代写法,不要把第二列当成第一列的别名。

| 被拒绝的写法 | 按意图改写 | 不能等价的部分 |
|---|---|---|
| `ps aux`、`ps -ef`、`ps -e` | 列全部进程用 `ps` | 只给 `PID`、`Name`、`MemoryBytes`,没有用户、CPU 占比或完整命令行 |
| `ps -p 1234` | 查单个 PID 用 `ps 1234` | 不接受 PID 列表 |
| `ps -u USER`、`ps -f`、`ps -l` | 内建 `ps` 无对应写法 | `ps USER` 按进程名子串查,不是按用户查;也没有全格式或长格式 |
| `ls -R`、`ls --recursive` | 只要递归文件路径用 `find . -type f` | 不按目录分组,不列目录本身,会遍历点目录 |
| `grep -rn x --include='*.go' .` | 只搜 Go 文件用 `find . -type f -name '*.go' -exec grep -nH -e x {} +` | `-exec` 调外部 grep,不是内建 grep;退出码来自 find,不能据此判断是否匹配 |
| `sys mem --json` | 单次查询用 `winbash --json -c 'sys mem'` | `--json` 作用于整次调用,不能在脚本里只切换某条查询 |

两条 `find` 示例需要 Git for Windows 的 GNU 工具。先用 `which find` 确认命中的不是 Windows 的 `find.exe`。

## 会话级状态与当前限制

**会话级状态**(常驻会话的必然结果,不是 bug):`set -e`、`trap`、**变量**、**函数**都**跨命令持久**。
`bash -c` 每条都是新进程,所以这一点与它不同——一条命令里的 `set -e` 会影响**后续所有命令**。

**检查与清除**:`EXIT` trap 在每次脚本执行结束时触发,不是等到 daemon 停止才触发。
`winbash --status` 在原有输出后给每个已创建的会话追加一行,例如
`shell_session="" busy=false errexit=true trap_exit=true trap_err=false`。
空名是默认会话;`errexit` 对应 `set -e`,另两项表示是否设了非空的 `EXIT` / `ERR` 回调。
查询不执行脚本,也不打印回调内容。`busy=true` 时显示上一条完成的命令留下的状态;
`--fresh` 不改持久状态。要在原会话中清除这三项,执行 `set +e; trap - EXIT; trap - ERR`。

**会话里的 `export PATH` 即时生效**(2026-10-31):命令定位(③ 层)与子进程 / ② 层拿到的
PATH 跟着**重派生**,Git Bash 的 `usr\bin` 恒在最前 —— `xargs` 等「子进程再 exec」的场景
不受影响。两个形式细节:会话 PATH 是 **Windows 形式**(`;` 分隔),拼接新目录写
`export PATH="C:/tools;$PATH"`(冒号形式 `/x:$PATH` 会把第一个真实目录并进坏条目 —— 此时响应里会追加一行点名可疑条目的警告);
`unset PATH` 刻意保守 —— 定位落回进程继承的 PATH,不会变盲。细则见
[已知差异与限制.md](已知差异与限制.md)。

**状态的边界现在是「会话」** —— 并发化之后这件事才被显式写出来:不写 `--session` 就是**默认
会话**,与引入它之前完全一致(变量、`set -e`、`trap`、函数照旧跨命令累积);写了不同的会话名,
它们之间**互相隔离**,而这是并行必须付的代价 —— `shell.Session` 里的 interp runner 本身不
并发安全,一个会话只能有一个执行者。

- **同一会话内**:两条请求同时到就**排队**,严格 FIFO、不乱序。所以「先 `set -e` 或
  先定义函数,再发下一条用它」这类有顺序依赖的写法,靠「同一个会话」就能成立
  (`TestSameSessionKeepsStateAndStaysSerial`;注意 `cd` 例外 —— 它每次都按调用方的 cwd 覆盖回去,见下)。
  **队列有界**:每个会话最多排 **64** 条,满了会以 `exit 1` 明确拒绝并提示「等前面跑完或换一个会话名」
  —— 不静默丢弃,也不无限堆积。
- **不同会话名之间**:真并行。实测 8 条 `sleep 1`(不同会话名)从 **8.246 s** 降到 **1.077 s**
  (2026-10-17,AMD Ryzen 9 8945HX,Go 直接起进程 + 独立 `--endpoint` 口径);
  测试里 3 条(`TestSessionsRunInParallel`)的硬上限是 1.8 s —— 串行会是约 3 s。
- **具名会话上限 16 个**(默认会话不占名额),超了 `exit 1` 明确拒绝,**不回收**最久未用的那条:
  回收等于静默销毁状态,而状态正是这个会话存在的理由(`TestSessionLimitIsRejected`)。
- **只释放一条**：先 `winbash --status` 查名字，确认不再需要后运行 `winbash --forget-session build`。
  成功后该会话的变量、函数、目录、打开的文件描述符和常驻 pwsh 一并释放；同名再用会从头开始。
  它不清空其他会话，不读取 `WINBASH_SESSION_NAME` 作为目标，也不自动回收。空名（默认会话）、重复参数
  或混用其他动作返回 2；会话不存在、仍有运行或排队的请求、嵌套调用、daemon 不在线时返回 1。
  若管理请求超时，先查 `--status` 再决定下一步，不要对可能已重建的同名会话盲目重试。
- 每个会话一个独立 `shell.Session`;② 层的 pwsh 引擎是**按需**启动的,所以只用 ①/③ 层的会话
  不额外占内存,也不付那 ~350 ms。

**需要「每条命令彼此独立」时用 `--fresh`**(别名 `--no-state`):这条命令跑在一个**一次性会话**里,
跑完就丢。隔离是**双向**的 —— 前面的变量 / `set -e` / `trap` / 函数影响不到它,它设的也不会留给后面:

```bash
winbash -c 'set -e; PERSIST=1'          # 默认:会话持久
winbash -c 'echo $PERSIST'              # → 1
winbash --fresh -c 'echo ${PERSIST:-无}' # → 无
winbash --fresh -c 'LEAK=1'
winbash -c 'echo ${LEAK:-无}'            # → 无
```

默认仍然是持久(不破坏既有行为),代价说清楚:`fresh` 会话用到 ② 层时,常驻 pwsh 引擎挂在
Session 上,所以要重新拉起一次(约 350 ms);只用 ①/③ 层没有额外开销。`--fresh` 与
`--serve`/`--stop`/`--status`/`--status-json` 组合是用法错误(`exit 2`),**与 `--session` 同用也一样**:
一个要求「只跑这一条」,一个要求「落到长期具名会话」,语义正交到没法凑一起。都不会静默忽略。

**不持久的两样**,写出来免得拿它们当配置用(实测,两样都与真 `bash -c` 一致,**不是缺陷**):

- **`cd`** —— client 每次把自己的 cwd 随请求带上,daemon 先切过去,于是覆盖掉上一条留下的目录。
  一条命令的 `cd` 不会污染下一条,这正是 `bash -c` 的语义。副作用是**跨调用的 `cd` 不累积**:
  一次调用里 `cd D:\work` 后 `pwd` 是对的,但**下一次**调用的 `pwd` 回到调用方目录。
- **`alias`** —— 非交互式下 `expand_aliases` 本来就没开。真 bash 同样如此:
  `bash -c 'alias gg="echo hit"; gg'` → `gg: command not found`。所以它在这里当不了配置。

**当前限制**:

- **stdin 转发的形态与边界**:`echo x | winbash -c 'cat'` → `x` **已支持**,而且是**流式**的
  (2026-10-16 起:请求头之后跟裸字节流,边读边转、**不缓存到内存**)。因此
  `yes | winbash -c 'head -1'` 这类**上游永不给 EOF** 的管道也能跑,同样不受大小限制。
  剩两条边界:
  1. **交互终端下不读 stdin** —— 判据是它不是字符设备。否则 `winbash -c 'ls'` 这类
     **不读** stdin 的命令会永远挂住(无法从脚本文本判断它读不读)。代价:终端下
     `winbash -c 'cat'` 拿到空输入,而真 bash 会读 tty。
  2. **界靠时间而不靠字节**:流式不缓存,所以没有「stdin 太大」这回事;要防的是
     「一直流个不停」,用 `--timeout`(默认 300 s,同时约束执行与读 stdin)。
     命令**不读** stdin 而上游仍在灌数据时,daemon 在命令返回后立刻回收转发协程 ——
     这一条有回归钉着(见 `smoke-gitbash.sh` 的「流式 stdin」节)。
- **② 层没有命令级 `--json`**:`sys mem --json` 会报"不认识的参数"。JSON 开关在整次调用上:`winbash --json -c 'sys mem'`。
- 不做交互式 REPL,不追求 100% bash 兼容,不做 pwsh 对象管道。

## 开发

```powershell
cd winbash
go build -o winbash.exe ./cmd/winbash
go test ./... -count=1                      # 全量(含与真 Git Bash 的逐条语料对照)
# 端到端冒烟:要从真 Git Bash 里跑,它拿 Git Bash 当对照
& 'C:\Program Files\Git\bin\bash.exe' ./smoke-gitbash.sh

# 延迟报告(默认跳过:数字依赖机器负载)
$env:WINBASH_BENCH=1; go test ./cmd/winbash/ -run Latency -v
```

`go test ./...` 从 **winbash 会话里**跑也是绿的:`cmd/winbash` 与 `internal/daemon` 的
`TestMain` 会把 ③ 层派生的 `WINBASH_SESSION` 摘掉 —— 否则 client 会把每次调用都当成"嵌套",
`--status`/`--stop` 刻意拒绝,3 条 daemon 管理用例必然红(而且看着像产品 bug,不像环境问题)。

`smoke-gitbash.sh` 反过来**不宽容**:开头发现 `WINBASH_SESSION` 就直接以 `2` 退出并说明原因,
因为那 4 条 daemon 管理断言会齐刷刷假红 —— 从 winbash 会话里启动它的人看到的不是"入口错了",
而是"daemon 管理坏了"。另外它用**自己的临时端点**与带 PID 的临时文件
(`go test` 里的 `benchEndpoint` 是同一个理由),所以跑一次 smoke 不会停掉你正在用的 daemon
(会话里的变量、`set -e`、`trap` 都还在),两条 smoke 也能并行跑。

在 GitHub Actions 手动运行 **Windows quality audit** 可下载 `winbash-windows-quality-<提交>`：
`gofmt.txt` 只列 Git 跟踪的 Go 源码里需要格式化的文件（不检查 `third_party/`，不改文件）；
Windows 上的 `go test ./...` 全部成功后，另有 `coverage.out` 和按函数汇总的 `coverage-summary.txt`。
这是 Go 测试进程内的**包级**语句覆盖率，不含测试另行构建并启动的 `winbash.exe` 子进程或 shell smoke。
同一 artifact 还包含**真实子进程覆盖率**：用 `go build -cover -coverpkg=./...` 构建 instrumented exe，
在独立 `GOCOVERDIR` 下运行 `smoke-gitbash.sh`，等 daemon 完全退出后收集，产出
`subprocess-coverage.out`、`subprocess-coverage-summary.txt`、`subprocess-coverage-percent.txt`
及原始 `subprocess-cover/`。两套口径写在 artifact 的 `coverage-scopes.txt` 里，互不替代；
不设覆盖率阈值，也不改变每次 push / PR 的 CI 门禁或发行包。

约束:**唯一直接依赖**是 `mvdan.cc/sh/v3`(实测带入 `golang.org/x/sys`、`golang.org/x/term` 两个间接依赖)。
依赖镜像要设 `GOPROXY=https://goproxy.cn,direct`(`proxy.golang.org` 在本机不通)。
设计文档与实现计划在 `docs/superpowers/` 下。

### Windows 验收分层矩阵

普通 push/PR 的 `ci.yml` 仍只做 Windows x64 原生 vet/test/smoke + ARM64 交叉编译（仅编译，不运行）。
原生 ARM64、OEM CP936/中文路径 Git 探测、PowerShell MSI/MSIX、定向 `-race` 与带 seed 的 shuffled/重复测试
放在独立的 **Windows acceptance matrix** 工作流（`.github/workflows/windows-acceptance.yml`，仅手动/每周定时），
每个 job 把结果和原始日志上传 artifact，并用明确标签区分，普通绿灯不冒充这些实测：

| 验收面 | 运行方式 | 记录标签 |
|---|---|---|
| Windows x64 原生（vet/test/smoke） | `ci.yml` push/PR 门禁 | `RAN`；失败即红 |
| Windows ARM64 | `ci.yml` 只 `go build`；acceptance matrix 的原生 `windows-11-arm` 小套件 | 交叉构建 `COMPILE_ONLY`；原生 job `RAN`（runner 架构不符则明确 `FAIL` 并失败） |
| 定向 race | acceptance matrix：`go test -race ./internal/ipc ./internal/client ./internal/shell`（无 gcc 时记录） | `RAN PASS` 或 `UNVERIFIED (-race 需要 C 编译器)` |
| shuffled + 重复测试 | acceptance matrix：`-shuffle=<seed> -count=5`（核心包）与 `./internal/procjob -count=20` | `RAN PASS` 并保留 `seed` 与日志 |
| OEM CP936 + 中文路径 Git 探测 | acceptance matrix 的 `cp936-oem` job 跑 `smoke-cp936.sh`（PATH 直遍历） | 原生 CP936 `RAN PASS`；非 936 runner 明确 `SKIP/UNVERIFIED`（仍需真机 CP936 验收）；解码样本单独 `RAN PASS` |
| PowerShell MSI / MSIX | acceptance matrix 的 `powershell-channel` 矩阵 job，按实际安装渠道选择并置 PATH 后跑 `internal/pwsh` + `internal/winmgmt` | 安装渠道 `RAN PASS`；未安装渠道 `SKIP/UNVERIFIED`，不拿另一渠道冒充 |
| Linux / macOS | 不适用（依赖 Windows API/服务/Job） | `NOT_APPLICABLE` |

### 发布与供应链检查

- `.github/workflows/release.yml` 只在推送 `v*` tag 时触发：先跑一次 `verify`（`go vet` + 全量 `go test`），
  再构建 amd64/arm64；amd64 额外跑 Git Bash smoke，arm64 为交叉编译（原生运行时验收见上面的 acceptance matrix）。
  打包复用 `package-windows.py`（含 README、中文文档、许可证、SBOM 与版本信息，并连续打包两次比对 `.zip.sha256`），
  发布 job 才拥有 `contents: write`，上传 zip 与 `.zip.sha256`。
- `.github/workflows/security-supply-chain.yml` 在 push main / PR / 手动触发时运行于 `windows-latest`，
  使用固定版本 `govulncheck@v1.11.0` 扫描（项目是 Windows 专用实现，不能放在 Linux runner 上编译），
  并上传模块 SBOM 与构建元数据。

### 验收：中文路径下的 Git Bash 探测

在已使用 OEM CP936 的 Windows 上，从 `winbash/` 的 Git Bash 运行：

```bash
bash ./smoke-cp936.sh
```

脚本先验证固定的 CP936 字节样本，再用中文目录夹具分别验证共享 Git root 探测（PATH 直遍历）驱动的命令搜索和 MSYS 挂载。
后两项在临时的 `工具\Git` 下创建占位文件，只做查找，不执行它们；不修改系统区域设置、控制台代码页或注册表。
两项都会记录 OEM、调用方控制台输出代码页和系统 ACP；ACP 仅供诊断，并不参与猜码。

- **验收通过**要求三项都实际 `PASS`。搜索路径首项必须是临时安装的 `usr\bin`，`/usr/bin`、`/bin` 和安装根映射也必须指向该安装。任一测试失败、未找到或 `SKIP`，脚本均以非零退出。
- 普通 `go test ./...` 在 OEM 不是 936 或已有控制台且其输出代码页不是 936 时会跳过两项实测。仅切换控制台代码页不能代替 OEM CP936。其他 Windows 可单独运行 `go test ./internal/winprobe -run '^TestDecodeProbeOutput$' -count=1 -v`，但这只验证解码样本。
- 如果手边已有装在中文目录的 Git for Windows，可另用 `where.exe git` 与 `reg query HKLM\SOFTWARE\GitForWindows /v InstallPath` 人工对照探测来源；winbash 自身不再调用 `where.exe`，注册表查询用 `RegGetValueW` 且只采信 `REG_SZ`。若是仅当前用户安装，把 `HKLM` 换成 `HKCU`。若标准安装目录先命中，不要把结果算作动态探测验证。
