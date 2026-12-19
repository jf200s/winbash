// Package pwsh 管理 ② 层的执行引擎:一个常驻的 pwsh 子进程。
//
// 它存在的唯一理由是「不等待」:pwsh 冷启一次约 350ms,而 ② 层的每条命令(reg/svc/ps/sys)
// 都要经过 PowerShell 才能碰到 Windows 的真实能力。把它常驻下来,一次往返约 1–2ms,
// 与 winbash 自己的 daemon 是同一套思路,只是下移了一层。
//
// 与 pwshx 的关系:协议(4 字节小端长度 + UTF-8 JSON)、-EncodedCommand 启动方式、
// UTF-16LE 编码都在那边验证过,这里沿用。差别只有一处 —— pwshx 用命名管道是因为它的
// client 是独立进程;这里的调用方就是持有子进程的 winbash daemon,直接走 stdin/stdout
// 更短也更不容易出错(命名管道还要处理 \\.\pipe\ 前缀与 ERROR_PIPE_BUSY)。
package pwsh

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"

	_ "embed"

	"winbash/internal/procjob"
)

//go:embed session.ps1
var sessionScript string

const (
	createNoWindow      = 0x08000000
	createNewProcessGrp = 0x00000200

	// startBudget 是「拉起 pwsh 并完成一次握手」的预算。冷启约 350ms,
	// 但在繁忙机器上会明显更长 —— 这里宁可等久一点,也不要误判成启动失败。
	startBudget = 30 * time.Second

	// maxFrameBytes 是响应的上限。超过它说明帧已经失步(例如脚本往主机流写了东西),
	// 必须报错而不是把垃圾当数据交给上层。
	maxFrameBytes = 64 << 20

	// closeBudget 是关闭时等待 pwsh 自行退出的时间,超时就强杀。
	// 走到「等」这一步只可能是 pwsh 正卡在一条长命令里 —— 它那时根本不读 stdin,
	// 所以这个值不需要大:正常关闭是读到 EOF 后立刻 exit 0,百毫秒级。
	closeBudget = 2 * time.Second

	// stderrKeep 是保留多少 stderr 作为排错线索(pwsh 自己没起来时的信息都在这里)。
	stderrKeep = 8 << 10
)

type request struct {
	Op     string `json:"op"`
	Script string `json:"script,omitempty"`
	Cwd    string `json:"cwd,omitempty"`
	// Env 是 KEY=VALUE 列表,由 session.ps1 在脚本**之外**设进引擎进程。
	// 为什么必须是协议字段而不是脚本前导:见 RunInEnv 的注释。
	Env []string `json:"env,omitempty"`
	// Unset 是**裸名字**列表,由 session.ps1 在脚本之外把它们从引擎进程里删掉。
	// 只放「本引擎注入过、而本次快照里已不存在」的名字,见 RunInEnv。
	//
	// 这是**新增的可选字段**:session.ps1 用属性存在性判断读它,字段缺失时
	// 行为与从前逐字相同,所以旧脚本配新 Go 侧、或新脚本配旧 Go 侧都不会失步。
	Unset []string `json:"unset,omitempty"`
}

type meta struct {
	Pid   int   `json:"pid"`
	Calls int   `json:"calls"`
	Ms    int64 `json:"ms"`
}

type response struct {
	OK     bool     `json:"ok"`
	Out    string   `json:"out"`
	Errors []string `json:"errors"`
	Meta   meta     `json:"meta"`
}

// Conn 是一个常驻 pwsh 会话。
//
// 调用面是串行的:Run 内部加锁,因为协议本身就是「一问一答」,
// 两个 goroutine 同时写同一根管道只会让帧交错。
type Conn struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	reader *bufio.Reader
	stderr *tailBuffer
	job    procjob.Resident

	mu    sync.Mutex
	calls int

	// dead 用原子布尔而不是靠 mu:call 在超时路径上要标记失效并断开连接,
	// 而那时它**正持有** mu —— 若 Close 也要 mu,就是自己等自己(死锁)。
	dead atomic.Bool
	once sync.Once

	// injectedMu 护着 injected。单独一把而不是复用 mu:RunInEnv 要跨
	// 「算待删名字 → 发请求 → 记账」三步持有它,而 call 内部自己会拿 mu ——
	// 复用就是自己等自己。
	injectedMu sync.Mutex
	// injected 记着本引擎**曾经通过 env 字段设进进程**的名字。
	// 键是大写名(Windows 环境变量名不区分大小写),值是当初的写法。
	//
	// 只有这里面的名字才允许被删:引擎启动时继承的系统变量不在快照里,
	// 「快照里没有就全删」会把它们误伤。记录随 Conn 生命周期存在 ——
	// 引擎重建就是一个新 Conn,记录自然为空。
	injected map[string]string
}

// Start 拉起常驻 pwsh 并完成一次握手。
//
// 握手(ping)是启动的一部分,不是可选步骤:pwsh 路径写错、ExecutionPolicy 挡住脚本、
// 权限不足 —— 这些失败在 cmd.Start() 时都看不出来,只有真的问一句才知道。
// 让 Start 返回错误,调用方就不必为「一个永远不会回话的引擎」写兜底。
func Start() (*Conn, error) {
	return StartContext(context.Background())
}

// StartContext starts the engine using the caller's deadline for the handshake
// only. Once the handshake succeeds the resident process is detached from ctx;
// a cancelled request must not poison the next request.
func StartContext(parent context.Context) (*Conn, error) {
	if parent == nil {
		parent = context.Background()
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command(findPwsh(),
		"-NoProfile", "-NoLogo", "-NonInteractive",
		"-ExecutionPolicy", "Bypass",
		"-EncodedCommand", base64.StdEncoding.EncodeToString(utf16LE(sessionScript)),
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow | createNewProcessGrp,
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("pwsh: 建立 stdin 管道: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("pwsh: 建立 stdout 管道: %w", err)
	}
	// pwsh 子进程没有窗口,stderr 若直接丢弃,启动失败就是完全静默的。
	// 留最后几 KB 作为线索,出错时附在错误信息里。
	tail := &tailBuffer{limit: stderrKeep}
	cmd.Stderr = tail
	// 独立运行的后代可能继承 stderr；引擎退出后不要无限等待复制协程。
	cmd.WaitDelay = closeBudget / 2

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("pwsh: 启动 %s 失败: %w", cmd.Path, err)
	}

	c := &Conn{
		cmd:    cmd,
		stdin:  stdin,
		reader: bufio.NewReaderSize(stdout, 64<<10),
		stderr: tail,
	}

	handshakeCtx, cancel := context.WithTimeout(parent, startBudget)
	defer cancel()
	if _, err := c.call(handshakeCtx, request{Op: "ping"}); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("pwsh: 握手失败(引擎没能起来): %w%s", err, tail.hint())
	}
	return c, nil
}

// Run 在常驻会话里执行一段脚本,返回它序列化成 JSON 的文本(见 session.ps1)。
//
// 脚本里出现任何 PowerShell 错误(终止性或非终止性)都返回 error ——
// 这是 spec §7 第 1 条要求修掉的坑:PowerShell 的 non-terminating error 默认不改退出码,
// 上层会以为成功了。
func (c *Conn) Run(ctx context.Context, script string) (string, error) {
	return c.RunIn(ctx, "", script)
}

// RunIn 同 Run,但先在引擎里把当前目录切到 cwd。
//
// 为什么要有它(而不是调用方在脚本前面拼一句 Set-Location):引擎是常驻进程,
// 它的 cwd 是**启动那一刻**继承的,会话的 `cd` 发生在那之后。不同步的话
// `cd /tmp; pwsh -c 'New-Item x'` 会把文件静默写进 daemon 的 cwd。
// 而切目录这件事 session.ps1 本来就实现好了(它的错误措辞也更准),调用方拼文本
// 等于重写一遍,还会让「脚本必须以 param(...) 开头」进一步失效。
//
// cwd 为空表示不干预(沿用引擎当前目录)。
func (c *Conn) RunIn(ctx context.Context, cwd, script string) (string, error) {
	return c.RunInEnv(ctx, cwd, nil, script)
}

// RunInEnv 同 RunIn,但先把 env(KEY=VALUE 列表)同步进引擎,再执行脚本。
//
// 为什么要有它(而不是调用方在脚本前面拼一串 SetEnvironmentVariable):与 RunIn
// 对 cwd 的理由对偶 —— 引擎是常驻进程,它的环境是**启动那一刻**继承的,而会话里的
// `export` 发生在那之后。不同步,`export X=1; pwsh -c '$env:X'` 会静默给出空值。
//
// 而拼文本同步另有一个致命代价:PowerShell 要求 `param(...)` 是 scriptblock 的
// **第一条**语句。任何前缀都会让以 param 开头的脚本报
// "The term 'param' is not recognized as a name of a cmdlet..."(实测),
// 而同一个文件用原生 `pwsh -File x.ps1` 完全正常。所以环境必须在脚本**之外**设,
// 也就只能走协议字段。
//
// env 为空表示不干预(沿用引擎已继承的环境):此时既不删除也不动记账。
//
// 快照里**消失**的名字会被显式删掉(`unset X` 之后 ② 层不能再看到旧值),
// 但删除范围严格限于本引擎自己注入过的名字 —— 见 injected 的注释。
func (c *Conn) RunInEnv(ctx context.Context, cwd string, env []string, script string) (string, error) {
	req := request{Op: "run", Script: script, Cwd: cwd, Env: env}
	if env == nil {
		resp, err := c.call(ctx, req)
		if err != nil {
			return "", err
		}
		return resp.Out, nil
	}

	c.injectedMu.Lock()
	defer c.injectedMu.Unlock()
	req.Unset = c.namesToUnset(env)
	resp, err := c.call(ctx, req)
	// 排队取消的请求从未传给引擎，不能把它的变量记成已注入；发出后才取消
	// 则整个引擎已经失效，也无需维护记录。
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		c.recordInjected(env, err == nil)
	}
	if err != nil {
		return "", err
	}
	return resp.Out, nil
}

// envNames 把 KEY=VALUE 列表拆成名字表:键是大写名,值是当初的写法。
//
// 与 session.ps1 同一条规则:按**第一个** = 切,`i <= 0` 的条目(空名,以及
// Windows 上 `=C:` 这类内部项)直接跳过 —— 它们既设不进去,也不该进注入记录,
// 否则下一份快照里「没有它们」时会被当成待删名字。
func envNames(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, kv := range env {
		if i := strings.IndexByte(kv, '='); i > 0 {
			out[strings.ToUpper(kv[:i])] = kv[:i]
		}
	}
	return out
}

// namesToUnset 返回本引擎注入过、而本次快照里已经没有的名字(按当初的写法,已排序)。
//
// 排序是为了让同一份快照得到同一个请求 —— map 的迭代顺序是随机的。
func (c *Conn) namesToUnset(env []string) []string {
	now := envNames(env)
	var out []string
	for key, original := range c.injected {
		if _, stillThere := now[key]; !stillThere {
			out = append(out, original)
		}
	}
	sort.Strings(out)
	return out
}

// recordInjected 在一次带 env 的调用之后更新记账。
//
// 成功时引擎里「我们设过的名字」正好等于本次快照,直接替换。
// 失败时(设置/删除失败、cwd 失败、或脚本自己报错)引擎里的状态**不确定**,
// 取并集最保守:多记一个名字只会让以后多删一次(删一个已不存在的变量是空操作),
// 少记一个则会让它此后再也删不掉 —— 那正是这次要修的形态。
//
// 代价:某个名字若让 .NET **持续**拒绝(SetEnvironmentVariable 抛异常),它会一直
// 留在记录里,此后**每一次**带 env 的调用都会因为那条 unset 失败而报错 —— 这是
// 「宁可响亮失败、不要静默漏删」的取舍(换一个引擎/会话即可恢复)。当前 envNames
// 的 `i > 0` 已排除 .NET 会拒绝的两类名字(空名,以及 `=` 开头的 `=C:` 内部项);
// 将来若放宽那条过滤,必须同时处理这个后果。
func (c *Conn) recordInjected(env []string, ok bool) {
	names := envNames(env)
	if ok {
		c.injected = names
		return
	}
	if c.injected == nil {
		c.injected = make(map[string]string, len(names))
	}
	for key, original := range names {
		c.injected[key] = original
	}
}

// call 发一个请求收一个响应。串行化 + 帧校验都在这里。
func (c *Conn) call(ctx context.Context, req request) (response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.dead.Load() {
		return response{}, errors.New("pwsh: 会话已失效(上一次出错或超时),需要重新启动")
	}

	body, err := json.Marshal(req)
	if err != nil {
		return response{}, fmt.Errorf("pwsh: 编码请求: %w", err)
	}
	// 排队期间已取消：既不要发帧触发脚本副作用，也不该废弃健康的连接。
	if err := ctx.Err(); err != nil {
		return response{}, fmt.Errorf("pwsh: 请求未发送: %w", err)
	}
	// ping 不执行用户脚本。握手时 pwsh 还在初始化，此时分组会把启动期后代
	// 当作上一帧遗留，可能在前两个执行帧之间就耗尽两层 Job。
	ping := req.Op == "ping"
	var jobErr error
	if !ping {
		// 仍在发送执行帧前分组，不能等到脚本已开始派生。
		jobErr = c.job.Prepare(c.cmd.Process)
	}
	// StdinPipe 的 Write 可能在 pwsh 不再读取 stdin 时一直阻塞(例如上一条
	// 脚本卡在 native 子进程里)。直接同步写会让 ctx 的 deadline 永远无法生效，
	// 也会一直占住 mu 使 Close/重建无法推进。writeFrameContext 在取消时关闭
	// 管道，让 os.File 的阻塞写返回；即使底层 writer 不响应 Close，调用方也会
	// 先返回并把连接标记为 dead，而不是继续等待写入完成。
	if err := writeFrameContext(ctx, c.stdin, body); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			c.dead.Store(true)
			if !ping && jobErr == nil {
				jobErr = c.job.Terminate()
			}
			if ping || jobErr != nil {
				if killErr := c.cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
					jobErr = errors.Join(jobErr, fmt.Errorf("直接终止引擎也失败: %w", killErr))
				}
			}
			go func() { _ = c.Close() }()
			if ping {
				return response{}, fmt.Errorf("pwsh: 握手取消: %w", errors.Join(ctx.Err(), jobErr))
			}
			if jobErr != nil {
				return response{}, fmt.Errorf("pwsh: 写请求取消: %w (后代可能仍在运行: %w)", ctx.Err(), jobErr)
			}
			return response{}, fmt.Errorf("pwsh: 写请求取消: %w (未继承当前 Job 的后代可能仍在运行)", ctx.Err())
		}
		c.dead.Store(true)
		return response{}, fmt.Errorf("pwsh: 写请求失败: %w%s", err, c.stderr.hint())
	}

	type frameResult struct {
		body []byte
		err  error
	}
	ch := make(chan frameResult, 1)
	go func() {
		b, err := readFrame(c.reader)
		ch <- frameResult{b, err}
	}()

	select {
	case r := <-ch:
		if r.err != nil {
			c.dead.Store(true)
			return response{}, fmt.Errorf("pwsh: 读响应失败: %w%s", r.err, c.stderr.hint())
		}
		var resp response
		if err := json.Unmarshal(r.body, &resp); err != nil {
			c.dead.Store(true)
			return response{}, fmt.Errorf("pwsh: 响应不是合法 JSON(帧已失步?): %w", err)
		}
		c.calls++
		if !resp.OK {
			return resp, fmt.Errorf("pwsh: %s", strings.Join(resp.Errors, "; "))
		}
		return resp, nil

	case <-ctx.Done():
		// 那一帧还堵在管道里,连接状态已经不干净。标记失效并断开,
		// 而不是留一个可能读到半帧的连接给下一次调用 —— 后者会给出「错但看起来对」的结果。
		// 读 goroutine 会因为管道关闭而返回,不会泄漏。
		//
		// 关闭放在后台:超时已经是调用方在等,再让它同步等 pwsh 退出(最多 closeBudget)
		// 等于把「等待」翻倍。dead 已经置位,后续调用会立刻拿到明确错误。
		c.dead.Store(true)
		if !ping && jobErr == nil {
			jobErr = c.job.Terminate()
		}
		if ping || jobErr != nil {
			if err := c.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				jobErr = errors.Join(jobErr, fmt.Errorf("直接终止引擎也失败: %w", err))
			}
		}
		go func() { _ = c.Close() }()
		if ping {
			return response{}, fmt.Errorf("pwsh: 握手取消: %w", errors.Join(ctx.Err(), jobErr))
		}
		if jobErr != nil {
			return response{}, fmt.Errorf("pwsh: 等待响应取消: %w (后代可能仍在运行: %w)", ctx.Err(), jobErr)
		}
		// 引擎加入 Job 不代表宿主一定让新进程继承它；不能以 Terminate 成功推断整棵树都已退出。
		return response{}, fmt.Errorf("pwsh: 等待响应取消: %w (未继承当前 Job 的后代可能仍在运行)", ctx.Err())
	}
}

// Close 让 pwsh 自行退出;它不从就强杀。
//
// 幂等:call 的超时路径会先 Close,调用方的 cleanup 还会再 Close 一次。
func (c *Conn) Close() error {
	var err error
	c.once.Do(func() {
		c.dead.Store(true)
		defer c.job.Close()

		// 关掉 stdin,session.ps1 读帧读到 EOF 就自己退出 —— 不留僵尸 pwsh。
		_ = c.stdin.Close()

		done := make(chan error, 1)
		go func() { done <- c.cmd.Wait() }()
		select {
		case err = <-done:
			// 引擎已正常退出，只有独立后代还持有输出管道。
			if errors.Is(err, exec.ErrWaitDelay) {
				err = nil
			}
		case <-time.After(closeBudget):
			_ = c.cmd.Process.Kill()
			err = <-done
			err = fmt.Errorf("pwsh: 超时未退出,已强杀: %w", err)
		}
	})
	return err
}

// Pid 返回 pwsh 子进程的 pid(排错与 --status 用)。
func (c *Conn) Pid() int {
	if c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

// Calls 返回这个会话已经执行过多少次请求。
func (c *Conn) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// Dead 报告这个会话是否已经失效。
//
// 失效是**单向**的:一旦帧失步(脚本往主机流写了东西)或读写超时,这个 Conn 就不能再用了
// —— 继续用它只会拿到"错但看起来对"的结果。调用方(② 层的 psEngine)据此决定**重建**
// 而不是接着用:换一个全新进程就能恢复,否则一次直接主机写入会让该 daemon 的
// 所有 ② 层命令永久瘫痪。重建前仍应先 Close,把这个坏进程收干净。
func (c *Conn) Dead() bool { return c.dead.Load() }

func writeFrame(w io.Writer, body []byte) error {
	if len(body) == 0 || len(body) > maxFrameBytes {
		return fmt.Errorf("pwsh: 请求帧长度不合理(%d 字节)", len(body))
	}
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(len(body)))
	if err := writeFull(w, hdr[:]); err != nil {
		return err
	}
	return writeFull(w, body)
}

// writeFrameContext writes one frame without allowing a blocked pipe write to
// outlive the caller's context. Closing an os/exec StdinPipe is the supported
// way to interrupt a writer blocked because the child stopped reading stdin.
// The write itself runs in a buffered goroutine so the cancellation path never
// waits for an arbitrary io.WriteCloser.Close implementation. A caller that
// gets a context error must discard the connection: the frame may have been
// partially (or fully) committed before cancellation won the race.
func writeFrameContext(ctx context.Context, w io.WriteCloser, body []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Closing the pipe from an AfterFunc wakes a blocked Write. stop prevents
	// that close once the frame has completed normally.
	stop := context.AfterFunc(ctx, func() { _ = w.Close() })
	defer stop()

	done := make(chan error, 1)
	go func() { done <- writeFrame(w, body) }()
	select {
	case err := <-done:
		// If cancellation raced with completion, report cancellation so callers
		// never reuse a connection whose request outcome is ambiguous.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// writeFull honors io.Writer's short-write contract. Pipes normally complete
// each write, but a wrapper or test writer may legally return n < len(p), nil;
// dropping the remainder would desynchronize the next PowerShell frame.
func writeFull(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if n < 0 || n > len(p) {
			return fmt.Errorf("pwsh: invalid writer count %d for %d bytes", n, len(p))
		}
		if n > 0 {
			p = p[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func readFrame(r *bufio.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[:])
	if n == 0 || n > maxFrameBytes {
		// 这正是「脚本往主机流写东西」会造成的症状。明确报错,
		// 不要试图把这段字节当 JSON 解析 —— 那只会给出更难查的错误。
		return nil, fmt.Errorf("响应帧长度不合理(%d 字节):帧已失步,通常是 ② 层脚本写了主机流", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// tailBuffer 只保留最后 limit 字节,给排错留线索但不吃内存。
type tailBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf.Write(p)
	if t.buf.Len() > t.limit {
		kept := append([]byte(nil), t.buf.Bytes()[t.buf.Len()-t.limit:]...)
		t.buf.Reset()
		t.buf.Write(kept)
	}
	return len(p), nil
}

// hint 把收集到的 stderr 变成可操作错误信息的一部分。
func (t *tailBuffer) hint() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := strings.TrimSpace(t.buf.String())
	if s == "" {
		return ""
	}
	return "\n         pwsh stderr: " + strings.Join(strings.Split(s, "\n"), " | ")
}

// findPwsh 定位 pwsh.exe。
//
// PATH 优先;不在 PATH 时按候选路径找 —— 本机实测 pwsh 装在
// C:\Users\<用户>\Applications\PowerShell-7\(非标准位置),spec 第 1 节记过这件事:
// 「找不到解释器」是 Windows 上最典型的翻车形态,所以这里多找几处再放弃。
func findPwsh() string {
	if p, ok := FindPwsh(); ok {
		return p
	}
	return "pwsh.exe"
}

// FindPwsh 返回存在的 PowerShell 7 路径。PATH 优先,其次按标准安装候选查找。
// 空环境变量根目录直接跳过,避免相对路径被误判为安装位置。
func FindPwsh() (string, bool) {
	if p, err := exec.LookPath("pwsh.exe"); err == nil {
		return p, true
	}
	var candidates []string
	add := func(root string, parts ...string) {
		if root == "" {
			return
		}
		candidates = append(candidates, filepath.Join(append([]string{root}, parts...)...))
	}
	add(os.Getenv("ProgramFiles"), "PowerShell", "7", "pwsh.exe")
	add(os.Getenv("ProgramFiles"), "PowerShell", "7-preview", "pwsh.exe")
	add(os.Getenv("LOCALAPPDATA"), "Microsoft", "WindowsApps", "pwsh.exe")
	add(os.Getenv("USERPROFILE"), "Applications", "PowerShell-7", "pwsh.exe")
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, true
		}
	}
	return "", false
}

// utf16LE 把脚本转成 -EncodedCommand 要的 UTF-16LE 字节。
func utf16LE(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, len(u)*2)
	for i, r := range u {
		binary.LittleEndian.PutUint16(b[i*2:], r)
	}
	return b
}
