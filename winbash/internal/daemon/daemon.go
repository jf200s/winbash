// Package daemon 是 winbash 的常驻服务端。
//
// 传输层用 TCP loopback 而不是命名管道：Go 标准库没有 CreateNamedPipe 封装，
// 而项目只允许一个直接依赖(mvdan/sh)。127.0.0.1 仅本机可达，对本机开发工具可接受。
//
// 但「仅本机可达」不等于「只有你连得上」—— 同机**其他用户**与沙箱进程同样连得上。
// 所以端口文件是两行(地址 + 随机 token),每个请求都要带对 token(见 ipc.Request.Token)。
package daemon

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"winbash/internal/client"
	"winbash/internal/ipc"
	"winbash/internal/pwsh"
	"winbash/internal/scriptbatch"
	"winbash/internal/shell"
)

const createNoWindow = 0x08000000 // CREATE_NO_WINDOW

const (
	// maxSessions 是**具名会话**数上限。默认会话不占这个名额(理由见 pickSession)。
	// 超了拒绝,不回收最久未用的 —— 回收等于静默销毁状态,而状态正是这条会话存在的理由。
	maxSessions = 16
	// stopGrace 是 --stop 给「正在跑的请求」的宽限。到点仍在跑的会被取消。
	stopGrace = 5 * time.Second
)

// DefaultReadTimeout 是一条连接**读完请求**的预算,可由 Serve 覆盖。
//
// 为什么必须有:ipc.ReadMessage 会一直等对方把帧发完。一个只连上、一个字节都不发的
// 连接会一直挂着(以前它还会把整个 daemon 卡住 —— 那时 handle 是同步串行调用的,
// 后续每条命令都排在它后面,实测要等到 client 自己的超时(默认 300s)才散场)。
// 现在连接各自一个 goroutine,所以它只拖住自己;预算仍然要有,否则一条这样的连接
// 会让 daemon 白占一个 goroutine 与一个 fd,直到对端消失。
//
// 为什么是 5s 这么"紧":这是 loopback,合法请求在连上之后**立刻**就发出来了(微秒级)。
// 实测用 30s 时,一个静默连接仍能让 daemon 沉默半分钟 —— 机制对,但代价还是太高。
// 5s 对任何真实客户端都远远够用,同时把"被一个坏连接拖住"的上限压到可接受。
const DefaultReadTimeout = 5 * time.Second

// job 是一次排队等某个会话执行的请求。
type job struct {
	req      ipc.Request
	conn     net.Conn
	deadline time.Time // 收齐请求帧时就固定,会话初始化和排队不能重置它。零值表示不限时。
}

// 排队时只存截止时间,不启动计时器。真正执行时再派生可被 --stop 取消的 ctx。
func (j job) executionContext(parent context.Context) (context.Context, context.CancelFunc) {
	if j.deadline.IsZero() {
		return context.WithCancel(parent)
	}
	return context.WithDeadline(parent, j.deadline)
}

func checkDeadline(deadline time.Time) error {
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return fmt.Errorf("请求在执行前超时（含会话初始化和排队时间），脚本未执行")
	}
	return nil
}

// sessionEntry 是一个具名会话:一个独立 Session + 一条队列 + 一个 worker。
//
// 为什么不只用一把 mutex:mutex **不保证 FIFO**,同一会话里 `X=1` 与 `echo $X`
// 一旦乱序就是静默的状态损坏。队列 + 单 worker 天然严格 FIFO 且串行。
type sessionEntry struct {
	name     string
	sess     *shell.Session
	jobs     chan job
	lastUsed time.Time

	// workerDone 在 worker 真的退出后关闭 —— 关 Session 之前要等它,
	// 否则会与一次正在执行的 Run 撞上(见 closeSessions)。
	workerDone chan struct{}
	// retire 只在显式释放空闲会话时关闭。inFlight 和 stopped 与投递共用 daemon.mu。
	// 不能只看 busy 和 len(jobs):worker 已经取走、尚未标 busy 时二者都为零。
	retire   chan struct{}
	inFlight int

	// busy 表示这条会话此刻有一个 job 在跑(受 daemon.mu 保护)。
	busy bool
	// snapDir / snapPwsh / snapOptions 是上一次 job 结束时的状态快照。
	// 为什么要快照:--status 不再排队,它会与 job **并发**执行,而 shell.Session 明确
	// 不并发安全(见 Session 的注释)—— busy 时直接读 Dir()/EngineStatus() 就是数据竞争。
	snapDir     string
	snapPwsh    shell.EngineSnapshot
	snapOptions shell.OptionState

	// stopped 表示该会话已禁止新投递,worker 正在或已经退出(受 daemon.mu 保护)。
	//
	// 它与 jobs 的 send 必须在**同一个临界区**里判断 —— 这正是 submit 存在的理由:
	// 若先判后发,worker 可能在两者之间退出并排空,于是 job 落进一个没有接收者的
	// 缓冲队列,那条连接就只能等 client 自己的超时(默认 300s)。
	stopped bool
}

// daemon 持有全部跨连接状态。
type daemon struct {
	ln       *net.TCPListener
	addr     string // Accept 前存下来,shutdown 里还要用它写 removeIfOwned
	token    string
	endpoint string
	idle     time.Duration
	started  time.Time // 启动时刻,空闲退出的起点

	mu       sync.Mutex
	sessions map[string]*sessionEntry // key 是会话名,空串 = 默认会话
	running  int                      // 已投递、尚未跑完的 job 数(受 mu 保护)
	// stopping 表示会话表已被摘空,不再接受任何新 job(受 mu 保护)。
	// pickSession 建会话与 takeSessions 摘表都在 mu 下,所以它对"建会话窗口"是密不透风的。
	stopping bool
	// lastUsed 是**任意**请求(含 --status / --stop)到达的时刻,空闲退出看它。
	// 为什么不用「每条会话的 lastUsed」:那样只靠 --status 探活的客户端保不住 daemon
	// —— 旧实现把 idle 挂在 Accept 的 deadline 上,任何连接都会重置它,那才是原本的语义。
	lastUsed time.Time

	// 单独摘下的会话也必须在进程退出前收尾。Add 与 takeSessions 置 stopping 共用 mu。
	retiring sync.WaitGroup
	stopOnce sync.Once
	done     chan struct{} // shutdown 开始时关闭
	stopCtx  context.Context
	stopStop context.CancelFunc

	// stopAcceptOnce 保证「关监听 + 删端口文件」只做一次(幂等)。
	stopAcceptOnce sync.Once
	// shutdownDone 在 runShutdown **全部收尾完成**后关闭。
	//
	// Serve 在 Accept 报错时要等它:main 一看到 Serve 返回就 return、进程随即退出,
	// 若那时会话还没关完,后台清理会被进程退出打断,② 层的 pwsh 变成孤儿进程。
	shutdownDone chan struct{}

	// 只预热一份、只交给一个会话。nil 保持惰性启动。
	standby *pwsh.WarmSlot

	// readSlots 限制同时读请求头的未鉴权连接数；frameBudget 限制所有连接
	// 正在读 payload 与 JSON 解码期间占用的聚合字节数，防止慢连接/大帧堆积内存与 fd。
	readSlots   chan struct{}
	frameBudget *frameBudget
}

// Serve 在 endpoint(端口文件路径)上启动服务并阻塞,直到被 --stop 或空闲超时结束。
//
// readTimeout 是单条连接读请求的预算(<=0 用 DefaultReadTimeout)。
//
// 退出时(两种情况都算)必须删除端口文件 —— 否则下次 client 会读到陈旧端口、
// 连上一个不存在的地址。
func Serve(endpoint string, idleTimeout, readTimeout time.Duration) error {
	return ServeWithOptions(endpoint, idleTimeout, readTimeout, Options{})
}

// Options 的零值与 Serve 相同。
type Options struct {
	Ready       func() error // 内部初始化与 ACL 完成、发布地址/token 之前调用；失败拒绝启动并清理未发布文件
	PrewarmPwsh bool
}

// ServeWithOptions 的预热不影响监听；端口、权限或启动钩子失败时不会创建 pwsh。
func ServeWithOptions(endpoint string, idleTimeout, readTimeout time.Duration, opts Options) error {
	if readTimeout <= 0 {
		readTimeout = DefaultReadTimeout
	}
	if err := checkEndpointPath(endpoint); err != nil {
		return fmt.Errorf("daemon: 端口文件 %s: %w", endpoint, err)
	}
	// 手动 --serve 与自动拉起共用启动锁。锁从检查旧端点覆盖到发布完成，
	// 不覆盖 Accept 循环；返回错误时也要放锁。
	unlock, err := client.LockForServe(endpoint)
	if err != nil {
		return fmt.Errorf("daemon: 端口文件 %s: %w", endpoint, err)
	}
	release := sync.OnceFunc(unlock)
	defer release()

	token, err := newToken()
	if err != nil {
		return fmt.Errorf("daemon: 生成 token: %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()

	// 端口文件两行:地址 + token。写在一起是因为它们必须同时生效 ——
	// 只发一个地址,就是修之前那个「任意本机进程都能借 daemon 身份执行命令」的洞。
	//
	// 创建/收紧/写入全程持有同一个句柄（endpointFile）:
	//   - CreateFileW(FILE_FLAG_OPEN_REPARSE_POINT) + GetFileInformationByHandle
	//     拒绝 reparse point（符号链接/junction）与目录，不再跟随它们；
	//   - 共享模式只有 FILE_SHARE_READ（不含 WRITE/DELETE）: 收紧 ACL、Ready、
	//     写 token 期间路径不能被改名/删除/替换，按路径调用的 icacls 只能落在
	//     已打开的这个文件上；Ready 回调/测试仍可用 os.ReadFile 读空文件；
	//   - token 写入、fsync 与失败清理都走同一句柄，不按路径重开/删除；
	//     清理用 FileDispositionInfo 标记删除，不会误删路径上的替换目标。
	//
	// 收紧失败(含拿不到 USERNAME、构造不出 icacls 授权参数)时拒绝启动:
	// 那样启动的 daemon 会把 token 暴露给同机其他账户,不如不跑。
	ef, err := openEndpointFile(endpoint)
	if err != nil {
		return fmt.Errorf("daemon: 创建端口文件失败: %s: %w", endpoint, err)
	}
	defer ef.close()
	if err := restrictEndpointFile(endpoint); err != nil {
		if rmErr := ef.remove(); rmErr != nil {
			return fmt.Errorf("daemon: %w; 删除刚创建的端口文件也失败(%v),文件仍在 %s,daemon 拒绝启动", err, rmErr, endpoint)
		}
		return fmt.Errorf("daemon: %w; 已删除刚创建的端口文件 %s,daemon 拒绝启动", err, endpoint)
	}

	// 先完成内部初始化，再调用 Ready 钩子；Ready 失败或延迟时端口文件仍为空，
	// 外部看不到地址与 token。只有 Ready 成功后才发布内容。
	stopCtx, stopStop := context.WithCancel(context.Background())
	now := time.Now()
	d := &daemon{
		ln:       ln.(*net.TCPListener),
		addr:     ln.Addr().String(),
		token:    token,
		endpoint: endpoint,
		idle:     idleTimeout,
		started:  now,
		lastUsed: now, // 空闲起点是启动时刻,不是零值(零值会让它一启动就"已空闲")
		sessions: make(map[string]*sessionEntry),
		done:     make(chan struct{}),
		stopCtx:  stopCtx,
		stopStop: stopStop,

		shutdownDone: make(chan struct{}),

		readSlots:   make(chan struct{}, maxReadConnections),
		frameBudget: &frameBudget{limit: maxReadFrameBytes},
	}
	// 兜底清理。正常关停(shutdown/watchdog)会先把会话表摘空并逐条等 worker 退出,
	// 这里就是空操作;真正兜住的是「Accept 因非关停原因报错」那条路径 —— 那时
	// d.done 可能还没关,worker 还在 select 里,所以这里**必须先关 done**,
	// 否则它们永远不会退出(goroutine 泄漏),而下面的兜底关会话也因为等不到
	// worker 而只能跳过。
	//
	// 会话持有 ② 层的常驻 pwsh 与 ① 层的状态,退出时一定要收干净 ——
	// 否则每重启一次 daemon 就留下一个 pwsh 进程。
	defer func() {
		d.stopOnce.Do(func() {
			close(d.done)
			d.stopAccepting()
		})
		// 给 worker 一点时间看到 done 并退出(它们是异步的)。
		d.closeSessions(d.takeSessions(), 2*time.Second)
		stopStop()
	}()

	if opts.Ready != nil {
		if err := opts.Ready(); err != nil {
			if rmErr := ef.removeEmpty(); rmErr != nil {
				return fmt.Errorf("daemon: 启动就绪回调失败: %w; 清理未发布端口文件也失败: %v", err, rmErr)
			}
			return fmt.Errorf("daemon: 启动就绪回调失败: %w", err)
		}
	}

	if err := ef.verifyPath(); err != nil {
		if rmErr := ef.remove(); rmErr != nil {
			return fmt.Errorf("daemon: 发布前核对端口文件失败: %w; 清理端口文件也失败: %v", err, rmErr)
		}
		return fmt.Errorf("daemon: 发布前核对端口文件失败: %w; 已清理本实例端口文件并拒绝启动", err)
	}
	if err := ef.writeAndSync(ipc.EndpointContent(ln.Addr().String(), token)); err != nil {
		if rmErr := ef.remove(); rmErr != nil {
			return fmt.Errorf("daemon: %w; 删除未发布的端口文件也失败(%v),文件仍在 %s,daemon 拒绝启动", err, rmErr, endpoint)
		}
		return fmt.Errorf("daemon: %w; 已删除未发布的端口文件 %s,daemon 拒绝启动", err, endpoint)
	}
	if err := ef.verifyPath(); err != nil {
		if rmErr := ef.remove(); rmErr != nil {
			return fmt.Errorf("daemon: 发布期间端口文件被替换或变成 reparse point: %w; 清理本实例端口文件也失败: %v", err, rmErr)
		}
		return fmt.Errorf("daemon: 发布期间端口文件被替换或变成 reparse point: %w; 已删除本实例端口文件并拒绝启动", err)
	}
	// 兼容既有契约:写 token 后再收紧一次（仍是同一个被锁定路径，无法被替换）。
	if err := restrictEndpointFile(endpoint); err != nil {
		if rmErr := ef.remove(); rmErr != nil {
			return fmt.Errorf("daemon: %w; 删除端口文件也失败(%v),文件仍在 %s 且含 token,请手工删除;daemon 拒绝启动", err, rmErr, endpoint)
		}
		return fmt.Errorf("daemon: %w; 已删除含 token 的端口文件 %s,daemon 拒绝启动", err, endpoint)
	}
	if err := ef.close(); err != nil {
		return fmt.Errorf("daemon: 关闭端口文件失败: %w; 请检查 %s 的 ACL 与占用情况", err, endpoint)
	}

	release()
	if opts.PrewarmPwsh {
		d.standby = pwsh.NewWarmSlot()
		defer d.standby.Close() // 包括 --idle、--stop 和 Accept 出错；已交给会话的由会话收。
	}
	go d.watchdog()

	for {
		// 不再在 Accept 上设 idle deadline:并发之后 Accept 返回不代表「空闲」——
		// 一条长命令正在某个会话里跑的时候,Accept 照样在等新连接。空闲判定搬进
		// watchdog(见那里),它看的是「有没有 job 在跑 + 每条会话有多久没被人用过」。
		conn, err := d.ln.Accept()
		if err != nil {
			// --stop 与空闲退出都是先关监听再走这里,所以 d.done 已关闭时那不是故障,
			// 是**要求**我们退出。这个判断不能省:直接 return err 会让 main 把一次
			// 正常的 --stop 打印成 daemon 崩溃。
			//
			// pwshx 上踩过的 bug 正是"只设了标志、外层循环又重建监听",
			// 导致 --stop 静默失效 —— 所以这里绝不回到循环顶部。
			select {
			case <-d.done:
				// 等清理收尾完成再返回:main 一看到 Serve 返回就退进程,
				// 早走会让 closeSessions 被打断、留下孤儿 pwsh。
				<-d.shutdownDone
				return nil
			default:
			}
			return err
		}

		// 每条连接一个 goroutine:并发是这条分支的核心目的(不同会话之间并行)。
		// 同一会话内部仍然严格串行 —— 由该会话自己的队列 + worker 保证(见 sessionEntry)。
		// 未鉴权连接先占 readSlots 槽位，名额已满时直接关闭，避免慢连接无限堆积 fd/goroutine。
		select {
		case d.readSlots <- struct{}{}:
			go func() {
				defer func() { <-d.readSlots }()
				d.handleConn(conn, readTimeout)
			}()
		default:
			closeConnGracefully(conn)
		}
	}
}

// watchdog 代替原来的 Accept deadline 做空闲退出。
//
// 不能用「Accept 超时」当空闲判据:Accept 的等待与新连接数无关,而一个正在跑的
// 长命令期间可能完全没有新连接 —— 旧逻辑会把一个正忙的 daemon 判成空闲。
//
// 判据是「没有 job 在跑 + 距**最后一次任何请求**已过 idle」。用 daemon 级的
// d.lastUsed 而不是逐会话的 lastUsed:旧语义里任何连接都会重置 Accept 的 deadline,
// 所以「每 10 分钟 --status 探活一次」能保住 daemon。只看会话的话,--status 不经过
// 会话队列、不刷新任何会话,daemon 会在 idle 到点时自退 —— 那是相对旧行为的回归。
func (d *daemon) watchdog() {
	if d.idle <= 0 {
		return
	}
	tick := d.idle / 10
	if tick < time.Second {
		tick = time.Second
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-d.done:
			return
		case <-t.C:
			d.mu.Lock()
			busy := d.running > 0
			idle := time.Since(d.lastUsed) >= d.idle
			d.mu.Unlock()
			if !busy && idle {
				d.shutdown(0)
				return
			}
		}
	}
}

// shutdown 请求 daemon 退出。幂等,且立刻返回 —— 关停本身在后台做。
//
// 为什么必须异步:--stop 的那条连接要先读到确定答复(见 handleConn),它绝不能等
// 自己触发的关停做完再返回,否则 client 会在等答复时被自己的 shutdown 撞上。
func (d *daemon) shutdown(grace time.Duration) {
	d.stopOnce.Do(func() {
		// 关 done 要在**最前面**:handleConn 的投递、serveSession 的 select、
		// watchdog 的循环都以它为准。
		close(d.done)
		// 立刻关监听 + 删端口文件,而不是等到清理末尾 —— 这一步决定的是
		// 「外部还看不看得见这个 daemon」:
		//   --stop 先关它再回 OK,于是 client 拿到 OK 后紧接着的 --status 必然失败;
		//   原先把它排在会话清理之后,那之间有一个窗口(最长等于 grace + 一个
		//   Session.Close 的耗时),窗口里 --status 仍能成功 —— 测试
		//   TestStatusThenStopThenStatusFails 挂在这儿。
		d.stopAccepting()
		go d.runShutdown(grace)
	})
}

// stopAccepting 让 daemon 立刻从外部"消失":关监听 + 删端口文件。幂等。
//
// 顺序上必须在回 OK 之前(见 shutdown 的注释);它只影响**新**连接,
// 已经 Accept 的连接(包括正在回 OK 的这一条)不受影响。
func (d *daemon) stopAccepting() {
	d.stopAcceptOnce.Do(func() {
		_ = d.ln.Close()
		// 紧接着来的 client 若读到还在的端口文件,就会连上一个**正在退出**的监听 ——
		// 实测表现为 "An existing connection was forcibly closed by the remote host"。
		// 删掉它,后来的 client 就会去拉一个新 daemon(那才是它想要的)。
		removeIfOwnedInstance(d.endpoint, d.addr, d.token)
	})
}

func (d *daemon) runShutdown(grace time.Duration) {
	defer close(d.shutdownDone)

	// grace > 0 时给正在跑的请求一点时间自己收尾(--stop 的正常语义:让你手上这条
	// 命令能给出结果,而不是被拦腰砍断)。到点还在跑的一律取消 —— 无限循环不能
	// 让 --stop 变成"停不下来"。
	if grace > 0 {
		deadline := time.Now().Add(grace)
		for time.Now().Before(deadline) {
			d.mu.Lock()
			n := d.running
			d.mu.Unlock()
			if n == 0 {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	// 取消所有在跑的 job(它们的 ctx 从 stopCtx 派生)。
	d.stopStop()

	// 摘走会话表:从此 pickSession 只能报「正在退出」,不会再有新 job 进来。
	entries := d.takeSessions()

	// 给 worker 一点时间从 select 里退出来并把队列里剩下的请求答复掉
	// (见 serveSession:它有 d.done 分支,退出前会把排队中的请求明确拒掉)。
	time.Sleep(100 * time.Millisecond)

	// 关 Session 不持锁:Close 会杀 ② 层的 pwsh,可能慢,也可能因为 handler 正在用
	// 它而等一会儿 —— 持锁做这件事会把 --status 一起卡死。
	wait := grace
	if wait < time.Second {
		// 至少留一点时间等 worker 退出:与一次正在执行的 Run 并发地 Close 会话是
		// 数据竞争(shell.Session 不并发安全),而这里通常几毫秒就等到。
		wait = time.Second
	}
	d.closeSessions(entries, wait)
}

// takeSessions 把会话表摘空并返回一份副本。
//
// 摘走(而不是只读)是关键:关停路径有两条(shutdown 与 Serve 的 defer),谁先摘到
// 谁负责关 —— 于是同一个 Session 绝不会被两次 Close(那会与它内部对 engine 的
// 赋值形成数据竞争),摘不到的那条路径就什么都不做。
func (d *daemon) takeSessions() []*sessionEntry {
	d.mu.Lock()
	// 置 stopping:pickSession 从此拒绝建新会话。
	// 少了这一步会漏:pickSession 与这里都在 mu 下,但若只在"摘表"时清空 map,
	// 一个正在 pickSession 里建会话的请求会在摘表之后把新 entry 塞回一张已空的表
	// —— 它逃过这次清理,只能等 Serve defer 的零预算兜底(那条路径压根不等 worker)。
	d.stopping = true
	entries := make([]*sessionEntry, 0, len(d.sessions))
	for name, e := range d.sessions {
		entries = append(entries, e)
		delete(d.sessions, name)
	}
	d.mu.Unlock()
	d.retiring.Wait() // stopping 已置位,不会再有新的 Add。
	return entries
}

// closeSessions 关闭一批 Session,但**只关那些 worker 已经退出的**。
//
// 为什么必须等:worker 正在 Run 的时候去 Close 会话,就是与它对 interp.Runner /
// engine 的字段读写并发 —— 而 shell.Session 明确不并发安全。这不只是"理论上的
// 数据竞争":EngineStatus() 里 `s.engine.Pid()` 在 engine 被并发置 nil 之后就是
// nil 解引用,会 panic。
//
// 等不到怎么办:**就不关**。让那个 Session 随进程一起消失。这是刻意的取舍 ——
// 关停路径之后进程马上就退了,OS 会收掉 pwsh 子进程;而"抢着关"换来的是
// 一次真实的 panic 或数据竞争,那代价大得多。早先的实现"budget 到点就强行 Close"
// 与它自己的注释(上面这段)自相矛盾。
func (d *daemon) closeSessions(entries []*sessionEntry, budget time.Duration) {
	deadline := time.Now().Add(budget)
	skipped := 0
	for _, e := range entries {
		if !d.waitWorker(e, deadline) {
			skipped++
			continue
		}
		_ = e.sess.Close()
	}
	if skipped > 0 {
		// 不静默:告诉使用者有几条会话是"随进程一起消失"的(避免误以为是泄漏 bug)。
		fmt.Fprintf(os.Stderr, "daemon: %d 个会话的 worker 未在预算内退出,跳过主动关闭(随进程回收)\n", skipped)
	}
}

// waitWorker 等一个会话的 worker 退出,返回它是否真的退出了。
func (d *daemon) waitWorker(e *sessionEntry, deadline time.Time) bool {
	for {
		select {
		case <-e.workerDone:
			return true
		default:
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// handleConn 处理一条连接:读请求 → 鉴权 → op 分派 → 投递到会话队列。
//
// 脚本执行在会话 worker 里(见 runJob)。单独释放只等目标会话清理,期间不持全局锁。
// 所以一条卡住的连接、一条长命令都不再能拖住别人。
func (d *daemon) handleConn(conn net.Conn, readTimeout time.Duration) {
	// 先挂上读预算再去读请求:没有它,一个只连不说活的连接会白占一个 goroutine
	// 与一个 fd,直到对端消失(见 DefaultReadTimeout)。
	if readTimeout > 0 {
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
	}
	n, err := ipc.ReadFrameHeader(conn)
	if err != nil {
		closeConnGracefully(conn)
		return
	}
	// 分配 payload 前先占聚合帧预算；请求体在读取与 JSON 解码期间都计入，
	// 解码完成（成功或失败）后释放。
	if !d.frameBudget.acquire(int64(n)) {
		closeConnGracefully(conn)
		return
	}
	body, err := ipc.ReadFramePayload(conn, n)
	if err != nil {
		d.frameBudget.release(int64(n))
		closeConnGracefully(conn)
		return
	}
	received := time.Now()
	// 请求已经读完,撤掉读预算:执行期间我们不从这条连接读东西,留着一个过期的
	// deadline 只会在以后改成"边跑边读"时咬人。
	_ = conn.SetReadDeadline(time.Time{})

	req, err := ipc.DecodeRequest(body)
	d.frameBudget.release(int64(n))
	if err != nil {
		// 单个连接的坏帧不该打死整个 daemon,也不该让这条连接永远挂着。
		closeConnGracefully(conn)
		return
	}

	// 鉴权放在 op 分派**之前**:stop / status 同样是能力,不能让外人用
	// (实测裸 socket 发 {"op":"stop"} 就能把别人的 daemon 打停)。
	if !tokenOK(req.Token, d.token) {
		_ = writeResponse(conn, ipc.Response{
			OK:   false,
			Auth: true,
			Errors: []string{"daemon: 鉴权失败。token 随端口文件一起生成,只有本用户的 winbash client 读得到它;" +
				"若你确是本用户,重跑一次命令即可(会连上新 daemon)"},
			Exit: 1,
		})
		closeConnGracefully(conn)
		return
	}

	if err := ipc.ValidateSessionName(req.Session); err != nil {
		_ = writeResponse(conn, ipc.Response{
			OK:     false,
			Errors: []string{"daemon: " + err.Error()},
			Exit:   2,
		})
		closeConnGracefully(conn)
		return
	}

	if req.BatchCompression != "" && req.Op != ipc.OpScriptBatchEnvelope {
		_ = writeResponse(conn, ipc.Response{Exit: 2, Errors: []string{"daemon: batch compression 仅支持 --batch-envelope"}})
		closeConnGracefully(conn)
		return
	}

	// op 分派先做,而且**不经会话队列** —— 否则 --status/--stop 会被一条长命令
	// 饿死(以前靠 client 侧 5s 上限扛着,并发后应该真的不排队)。
	switch req.Op {
	case "stop":
		// **先关停、再回 OK**,顺序不能反:shutdown 里第一件事就是关监听 +
		// 删端口文件,于是 client 拿到 OK 时 daemon 已经"消失"了。反过来做会留
		// 一个窗口,窗口里紧接着的 `--status` 仍能连上 —— 实测就是这么挂的
		// (TestStatusThenStopThenStatusFails)。
		//
		// 三步都是非阻塞的:shutdown 起 goroutine 去做清理,回 OK 与关连接都立刻完成。
		// 正在跑的命令由 runShutdown 给 stopGrace 宽限,不会因为这条 --stop 被砍断。
		d.shutdown(stopGrace)
		_ = writeResponse(conn, ipc.Response{OK: true, Exit: 0})
		closeConnGracefully(conn)
		return

	case "forget-session":
		resp := ipc.Response{OK: true, Out: []byte(req.Session)}
		if err := d.forgetSession(req.Session); err != nil {
			resp = ipc.Response{Exit: 1, Errors: []string{"daemon: " + err.Error()}}
		}
		_ = writeResponse(conn, resp)
		closeConnGracefully(conn)
		return

	case "status":
		_ = writeResponse(conn, ipc.Response{OK: true, Out: []byte(d.statusText(conn))})
		closeConnGracefully(conn)
		return

	case "status-json":
		out, err := d.statusJSON(conn)
		if err != nil {
			_ = writeResponse(conn, ipc.Response{Exit: 1, Errors: []string{"daemon: " + err.Error()}})
		} else {
			_ = writeResponse(conn, ipc.Response{OK: true, Out: out})
		}
		closeConnGracefully(conn)
		return

	case "":
		// 空 op = 执行脚本,本次调用的主路径。显式写出来(而不是靠 switch 落空)
		// 是为了让下面那个 default 能真的把「不认识的 op」拦住 ——
		// 原先没有 default,op="restart" 这类值会静默落到执行路径上(实测过)。

	case ipc.OpScriptBatch, ipc.OpScriptBatchEnvelope:
		if req.BatchCompression != "" && req.BatchCompression != scriptbatch.CompressionZlib {
			_ = writeResponse(conn, ipc.Response{Exit: 2, Errors: []string{"daemon: 不支持的 batch compression " + req.BatchCompression}})
			closeConnGracefully(conn)
			return
		}
		if req.JSON || len(req.Args) != 0 || req.StdinLen != 0 || (req.StdinMode != "" && req.StdinMode != ipc.StdinNone) {
			_ = writeResponse(conn, ipc.Response{Exit: 2, Errors: []string{"daemon: --batch 不接受 --json、位置参数或脚本 stdin"}})
			closeConnGracefully(conn)
			return
		}

	case ipc.OpJSONBatch:
		// 与普通执行请求一样鉴权、验版本、进会话队列，不能借这里绕过 FIFO。
		if len(req.Args) > 0 || req.Cwd != "" || req.StrictCwd || (req.StdinMode != "" && req.StdinMode != ipc.StdinNone) {
			_ = writeResponse(conn, ipc.Response{Exit: 2, Errors: []string{"daemon: --json-batch 不接受位置参数、切目录、--strict-cwd 或 stdin"}})
			closeConnGracefully(conn)
			return
		}

	default:
		_ = writeResponse(conn, ipc.Response{
			OK: false,
			Errors: []string{fmt.Sprintf("daemon: 不认识的 op %q\n"+
				"怎么办: 两端的 winbash.exe 版本可能不一致;运行 `winbash --stop` 后重试", req.Op)},
			Exit: 2,
		})
		closeConnGracefully(conn)
		return
	}

	// 协议版本只对**执行脚本**这条路检查,并且刻意放在 op 分派之后。
	//
	// 两个理由,缺一个都会咬人:
	//  1. 必须放行 stop —— 否则新版 client 无法停掉旧 daemon,而停掉它正是版本不匹配
	//     时的推荐处置,于是陷入「要停它得先连上它」的死锁。
	//  2. 只有执行脚本这条路的语义会随版本漂移(比如 stdin 的有无),stop/status 的
	//     语义是稳定的。
	// what 必须是 "client":req 是**对端(client)**发来的,req.Proto 就是它的版本。
	// 修之前这里写的是 "daemon",于是一个旧 client 连上新 daemon 时,错误会说
	// 「daemon 的协议版本是 3」—— 而 3 是那个旧 client 的,新 daemon 是 4。
	// 两个数字全指错了对象,照着报错排查只会更糊涂。
	if err := ipc.CheckProto("client", req.Proto); err != nil {
		_ = writeResponse(conn, ipc.Response{
			OK:     false,
			Errors: []string{"daemon: " + err.Error()},
			Exit:   1,
		})
		closeConnGracefully(conn)
		return
	}

	j := job{req: req, conn: conn}
	if req.TimeoutMS > 0 {
		j.deadline = received.Add(time.Duration(req.TimeoutMS) * time.Millisecond)
	}
	// 空串就是默认会话,与引入 --session 之前完全等价。
	e, err := d.pickSession(req.Session, j.deadline)
	if err != nil {
		_ = writeResponse(conn, ipc.Response{
			OK:     false,
			Errors: []string{"daemon: " + err.Error()},
			Exit:   1,
		})
		closeConnGracefully(conn)
		return
	}

	// 投递到该会话的队列。
	//
	// 必须走 submit(而不是裸 select + send):投递与"这条会话还在不在收"要在**同一个
	// 临界区**里判断,否则 worker 可能在那两步之间退出并排空,于是 job 落进一个没有
	// 接收者的缓冲队列 —— 那条连接再也拿不到响应,只能等 client 自己的超时。
	if err := d.submit(e, j); err != nil {
		_ = writeResponse(conn, ipc.Response{
			OK:     false,
			Errors: []string{"daemon: " + err.Error()},
			Exit:   1,
		})
		closeConnGracefully(conn)
	}
}

// submit 把一条 job 投进会话队列,并把它计入 d.running。
//
// 三个要点,每个都对着一个实际会踩到的坑:
//
//  1. **判断与 send 在同一把锁里**。先判后发的话,worker 可以在两者之间退出并排空,
//     那条 job 就永远没有接收者(连接只能等 client 超时)。
//  2. **send 用非阻塞的 select/default**。队列满(64)时持锁阻塞会死锁:worker 正卡在
//     一条长命令里,而它结束时要回来拿这把锁更新 running。
//     满了就给调用方一个明确错误 —— 拒绝比静默堆积好。
//  3. **running 在投递时就 +1**,而不是等 runJob 开始。否则「已投递、还没开始」的 job
//     不在计数里,--stop 的宽限会以为没人在跑而立刻取消它们(它们连一次执行都没有过)。
func (d *daemon) submit(e *sessionEntry, j job) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.stopping {
		return fmt.Errorf("daemon 正在退出")
	}
	if e.stopped {
		return fmt.Errorf("会话 %q 已停止接收请求(会话已释放或 daemon 正在退出)", e.name)
	}
	if err := checkDeadline(j.deadline); err != nil {
		return err
	}
	select {
	case e.jobs <- j:
		d.running++
		e.lastUsed = time.Now()
		e.inFlight++
		return nil
	default:
		return fmt.Errorf("会话 %q 的队列已满(每个会话最多排 64 条)。\n"+
			"怎么办: 等前面的命令跑完,或者改用另一个会话名并发", e.name)
	}
}

// pickSession 取(没有就建)一条具名会话。
//
// 加锁做两件事:查表/建表,以及刷新 lastUsed。
//
// NewSession 放在**锁外**做:它虽然不派生进程,但要 getcwd、构造搜索路径、建 runner
// 与六个 handler。在锁里做会把这代价压到所有连接上(包括 --status 与其他会话的记账)。
// 代价是可能白建一份(别人抢先建了) —— 那种情况下面把它 Close 掉,它还没跑过任何
// 命令、也没起 ② 层引擎,Close 是几微秒的事。
func (d *daemon) pickSession(name string, deadline time.Time) (*sessionEntry, error) {
	// 先快速看一眼:已有就直接用,不必白建。
	d.mu.Lock()
	if d.stopping {
		d.mu.Unlock()
		return nil, fmt.Errorf("daemon 正在退出")
	}
	if err := checkDeadline(deadline); err != nil {
		d.mu.Unlock()
		return nil, err
	}
	if e, ok := d.sessions[name]; ok {
		e.lastUsed = time.Now()
		d.lastUsed = time.Now()
		d.mu.Unlock()
		return e, nil
	}
	d.mu.Unlock()

	// 锁外建。建完再抢锁:期间可能有人建了同名会话,也可能 daemon 开始关停。
	sess := shell.NewSessionWithStandby(d.standby)
	sess.SetOutputLimit(maxCollectedOutput)
	e := &sessionEntry{
		name: name,
		sess: sess,
		// 队列容量 64:满了由 submit 明确拒绝(不静默丢弃,也不持锁阻塞)。
		jobs:       make(chan job, 64),
		lastUsed:   time.Now(),
		workerDone: make(chan struct{}),
		retire:     make(chan struct{}),
		// 建会话这一刻没有任何 job 在跑,是安全读 Session 字段的时机之一。
		snapDir:     sess.Dir(),
		snapPwsh:    sess.EngineSnapshot(),
		snapOptions: sess.OptionState(),
	}

	d.mu.Lock()
	if d.stopping {
		d.mu.Unlock()
		_ = sess.Close()
		return nil, fmt.Errorf("daemon 正在退出")
	}
	// 建会话时可能要探测 Git Bash。预算耗尽就丢弃,不要白占一个具名会话槽。
	if err := checkDeadline(deadline); err != nil {
		d.mu.Unlock()
		_ = sess.Close()
		return nil, err
	}
	if existing, ok := d.sessions[name]; ok {
		existing.lastUsed = time.Now()
		d.mu.Unlock()
		_ = sess.Close() // 白建的那份,还没用过
		return existing, nil
	}

	// 到上限就拒绝,不回收最久未用的那条:回收等于**静默销毁状态**,而状态正是
	// 这条会话存在的理由。宁可让使用者看到一条明确的错误。
	//
	// 只数**具名**会话:默认会话(空名)不计入。理由是它不是一个"并行工作流",
	// 而是所有不指定会话名的调用共享的那一个,而且它总存在 —— 计入的话使用者会
	// 莫名少一个槽(写 16 个会话名却只能开 15 个),错误信息里的数字也就对不上。
	if name != "" {
		named := 0
		for k := range d.sessions {
			if k != "" {
				named++
			}
		}
		if named >= maxSessions {
			d.mu.Unlock()
			_ = sess.Close()
			return nil, fmt.Errorf("具名会话数已达上限 %d(每个会话一个独立 shell 会话,"+
				"用到 ② 层时还会各持一个常驻 pwsh)。\n怎么办: 用 `winbash --status` 查看并复用已有会话名,"+
				"或用 `winbash --forget-session <名>` 释放空闲会话;仅在要清空所有会话时使用 `winbash --stop`", maxSessions)
		}
	}

	d.sessions[name] = e
	d.lastUsed = time.Now()
	d.mu.Unlock()
	go d.serveSession(e)
	return e, nil
}

// serveSession 是会话的 worker:严格 FIFO、逐条执行。
//
// 为什么不用一把 mutex 串行整条会话:mutex 不保证先来先服务,同一会话里
// `X=1` 与 `echo $X` 一旦乱序就是静默的状态损坏(见 sessionEntry)。
//
// 退出条件是 d.done 或单独释放的 e.retire(队列**不**会 close):关闭一个还有人在投递的 channel 会 panic
// —— "select 里有 done 分支"挡不住这一点,两个 case 同时就绪时运行时会随机选,
// 选中 send 分支就是 send on closed channel。所以关停改用 done 通知 + stopped 标志。
//
// 退出分两步(顺序不能反):先在锁内把自己标成 stopped(从此 submit 一律拒绝),
// 再排空队列。若反过来,排空期间新 job 还能进来,排空就永远追不上。
func (d *daemon) serveSession(e *sessionEntry) {
	defer close(e.workerDone)
	for {
		select {
		case <-e.retire:
			// 释放前已在锁内禁止新投递,且没有尚未完成的 job。
			return
		case <-d.done:
			d.stopAcceptingJobs(e)
			d.rejectQueued(e)
			return
		case j := <-e.jobs:
			// 这里再判一次 done:两个 case 同时就绪时 Go 随机选,选中 jobs 分支
			// 就说明我们在关停期间还要再跑一条 —— 那不划算(--stop 已经开始了),
			// 直接拒掉更符合"正在退出"的承诺。
			select {
			case <-d.done:
				d.stopAcceptingJobs(e)
				d.rejectQueued(e)
				// 把手里这条也拒掉 —— 它还没开始跑,不该被算成"执行过"。
				d.rejectJob(e, j)
				return
			default:
			}
			d.runJob(e, j)
		}
	}
}

// stopAcceptingJobs 在锁内把会话标成 stopped:从此 submit 一律拒绝。
func (d *daemon) stopAcceptingJobs(e *sessionEntry) {
	d.mu.Lock()
	e.stopped = true
	d.mu.Unlock()
}

// rejectJob 把一条还没开始跑的 job 答复成「正在退出」。
//
// 它不该计入 running(从没执行过),由这里减回去 —— 与 submit 里的 +1 配对。
func (d *daemon) rejectJob(e *sessionEntry, j job) {
	d.mu.Lock()
	d.running--
	e.inFlight--
	d.mu.Unlock()

	_ = writeResponse(j.conn, ipc.Response{
		OK:     false,
		Errors: []string{"daemon: daemon 正在退出"},
		Exit:   1,
	})
	closeConnGracefully(j.conn)
}

// rejectQueued 把队列里剩下的请求逐个答复成「正在退出」。
func (d *daemon) rejectQueued(e *sessionEntry) {
	for {
		select {
		case j := <-e.jobs:
			d.rejectJob(e, j)
		default:
			return
		}
	}
}

// runJob 在一个会话里执行一条请求。同一会话的 runJob 之间严格串行(单 worker)。
func (d *daemon) runJob(e *sessionEntry, j job) {
	conn := j.conn
	req := j.req

	d.mu.Lock()
	// running 的 +1 在 submit 里做(投递即计入,否则"已投递未开始"的 job 不在
	// 计数里,--stop 的宽限会以为没人在跑而立刻取消它们)。这里只标记 busy。
	e.busy = true
	e.lastUsed = time.Now()
	d.lastUsed = time.Now()
	d.mu.Unlock()
	defer func() {
		// 快照在锁外取(它可能碰到 ② 层连接的内部锁),但必须在这个 goroutine 里取:
		// 同会话只有一个 worker,此刻没有任何人正用这条 Session —— 这是唯一能安全读
		// 它字段的时刻。取完再进锁写回 entry,给 --status 用(见 statusText)。
		options := e.sess.OptionState()
		dir, pwshSnap := e.sess.Dir(), e.sess.EngineSnapshot()
		d.mu.Lock()
		d.running--
		e.inFlight--
		e.busy = false
		e.lastUsed = time.Now()
		// **d.lastUsed 也要在收工时刷一次**,这一点不能省:
		// 空闲判据(watchdog)看的是 daemon 级的 d.lastUsed,而它原先只在
		// pickSession / statusText 里更新 —— 于是一条跑得比 idle 还长的命令,
		// 一结束就被判成"已经空闲了整整一个 idle",watchdog 下一个 tick 立刻
		// 把 daemon 关掉。实测:idle=2s + `sleep 5`,命令结束后 1.2s 端口文件就没了;
		// 而 idle=2s + `echo` 同条件仍存活。真实后果是任何超过 30 分钟的
		// `go test` / 构建跑完之后,常驻 daemon 立刻消失、白丢一次冷启。
		d.lastUsed = time.Now()
		e.snapDir, e.snapPwsh = dir, pwshSnap
		e.snapOptions = options
		d.mu.Unlock()
	}()

	// 失败路径的公共出口:写一条确定答复再优雅关连接(文案由调用方给全)。
	fail := func(exit int, msg string) {
		_ = writeResponse(conn, ipc.Response{
			OK:     false,
			Errors: []string{msg},
			Exit:   exit,
		})
		closeConnGracefully(conn)
	}

	// 到期的 job 仍走上面的统一收尾,与 submit 的 running++ 一一配对。
	// 直接比截止时间,不依赖定时器回调是否已经调度到。
	expired := func() bool {
		if err := checkDeadline(j.deadline); err != nil {
			fail(1, "daemon: "+err.Error())
			return true
		}
		return false
	}
	if expired() {
		return
	}
	ctx, cancel := j.executionContext(d.stopCtx)
	defer cancel()

	// 即使不是官方 client 发来的请求，也要在 cd 或执行首条脚本前检查整个批次。
	var scripts []string
	if req.Op == ipc.OpScriptBatch || req.Op == ipc.OpScriptBatchEnvelope {
		var err error
		scripts, err = scriptbatch.Parse(req.Script)
		if err != nil {
			fail(2, "daemon: "+err.Error())
			return
		}
	}

	// note 收集"不影响主流程、但使用者必须知道"的错误行。
	var note []string

	// fresh 请求跑在**一次性会话**里:新建一个,runJob 返回时 Close 掉。长驻的
	// e.sess 一格都不动 —— 所以它既不受先前命令影响,也不把影响留给后面的命令
	// (语义与代价见 ipc.Request.Fresh)。Close 是必须的:② 层的常驻 pwsh 引擎挂在
	// Session 上,漏掉 Close 就漏一个进程。
	//
	// 注意它**仍然排在这条会话的队列里**(runJob 本来就是被 worker 串行调用的):
	// `--fresh` 的串行语义与引入会话池之前完全一致,默认行为零变化。
	execSess := e.sess
	if req.Fresh {
		execSess = shell.NewSessionWithStandby(d.standby)
		execSess.SetOutputLimit(maxCollectedOutput)
		defer func() { _ = execSess.Close() }()
		if expired() {
			return
		}
	}

	// 目录相同就跳过 cd,为什么安全:归一化(Windows 大小写不敏感 + 分隔符统一)相等时,
	// `cd 目标` 是语义无操作 —— 目录不变,PWD 也在每次 Run 开头按 r.Dir 重设
	// (mvdan interp/api.go 的 Runner.Run),唯一可观察的差别是 OLDPWD 不再被这条
	// 仪式性的 cd 改写成"当前目录"。比较**只会判成不同、不会判错成相同**:
	// 拿不准的形状(POSIX 形式、相对路径、短名与长名混写)归一化后必不相等,
	// 一律照旧走完整 cd 路径 —— 这里只会少做、不会做错。
	if req.StrictCwd {
		if req.Cwd == "" || !filepath.IsAbs(req.Cwd) {
			fail(1, fmt.Sprintf("daemon: --strict-cwd 需要绝对工作目录 %q，脚本未执行", req.Cwd))
			return
		}
		// 严格模式不信任字符串比较快路径：即使与上一次路径同名，也要重新验证
		// 目录仍存在、可进入（排队期间目录可能被删除或替换）。ChangeDir 只做
		// 文件系统访问检查与状态同步，不执行用户 cd 函数或 trap。
		if err := execSess.ChangeDir(ctx, req.Cwd); err != nil {
			fail(1, fmt.Sprintf("daemon: --strict-cwd 无法进入工作目录 %s: %v；脚本未执行", req.Cwd, err))
			return
		}
		if expired() {
			return
		}
	} else if req.Cwd != "" && !sameDir(req.Cwd, execSess.Dir()) {
		// client 传来 cwd 时走 Runner.ChangeDir。不能再把请求拼成
		// `cd <quoted>` 脚本:那会执行用户会话里的 cd 函数/别名并触发 EXIT
		// trap,还可能被函数静默吞掉。失败**不致命**(继续在旧目录执行),但
		// 绝不能静默,所以把错误行带回去。
		if err := execSess.ChangeDir(ctx, req.Cwd); err != nil {
			note = append(note, err.Error())
			note = append(note, fmt.Sprintf("client: 无法切换到 %s,已在原目录 %s 下执行", req.Cwd, execSess.Dir()))
		}
		if expired() {
			return
		}
	}

	// stdin 现在是**流式**的:请求头帧之后紧跟裸字节流。
	//
	// 必须在 Run **之前**就接好管道 —— 否则命令先跑起来读不到数据,脚本可能立刻
	// 退出,把后面的字节全丢掉(而且看着是成功的)。
	var stopStdin func()
	switch req.StdinMode {
	case "", ipc.StdinNone:
		// 本次没有 stdin:session 保持空输入(立即 EOF),与真 `bash -c 'cat'` 一致。
	case ipc.StdinStream:
		// 长度模式(StdinLen >= 0)**协议预留、当前未实现**:client 拿不到 os.Stdin
		// 的长度(要读到 EOF 才知道),所以没有任何合法来源会发 >=0 —— 那条 CopyN
		// 分支因此**没有调用方、没有测试**。收到就报错,而不是走一条没人验过的路:
		// 「协议里写了」不能变成「假装支持」,那正是本项目的底线要防的形态。
		// 真要做长度模式(例:文件重定向可直接 f.Stat())时,连同 client 侧发送与
		// 测试一起加,并把 ipc.ProtoVersion 升一位。
		if req.StdinLen != ipc.StdinUntilEOF {
			fail(2, fmt.Sprintf("daemon: 不支持的 stdin_len %d(当前只支持 %d = 读到 EOF)\n"+
				"怎么办: 两端的 winbash.exe 版本可能不一致;运行 `winbash --stop` 后重试",
				req.StdinLen, ipc.StdinUntilEOF))
			return
		}
		s, err := startStdinStream(execSess, conn)
		if err != nil {
			fail(1, "daemon: 接不通 stdin: "+err.Error())
			return
		}
		stopStdin = s
	default:
		// 不认识的 mode 报错,不当成「没有 stdin」—— 那会静默丢掉输入。
		fail(2, fmt.Sprintf("daemon: 不认识的 stdin_mode %q\n"+
			"怎么办: 两端的 winbash.exe 版本可能不一致;运行 `winbash --stop` 后重试", req.StdinMode))
		return
	}

	// req.Args 按参数传进来绑 $0/$1…(bash 对 `-c 's' name a` 与脚本文件都是同一
	// 绑法,见 shell.RunArgs)。旧 daemon 不认识这个字段 —— 那正是 ProtoVersion 升到 5
	// 后 CheckProto 会响亮拒绝的错配,不会走到这里静默丢参数。
	var out string
	var exit int
	var errs []string
	if req.Op == ipc.OpJSONBatch {
		out, exit, errs = execSess.RunJSONBatch(ctx, req.Script)
	} else if req.Op == ipc.OpScriptBatch || req.Op == ipc.OpScriptBatchEnvelope {
		if req.Op == ipc.OpScriptBatchEnvelope {
			out, exit, errs = scriptbatch.RunEnvelope(ctx, scripts, execSess.Run)
		} else {
			out, exit, errs = scriptbatch.Run(ctx, scripts, execSess.Run)
		}
	} else {
		out, exit, errs = execSess.RunArgs(ctx, req.Script, req.Args, req.JSON)
	}

	// Run 一返回就回收喂入 goroutine。**顺序不能改**:Run 内部的 defer 已经关掉
	// 读端并换回 /dev/null,但那支 goroutine 可能还卡在 conn.Read 上 ——
	// 关读端/关写端都叫不醒一个正阻塞在网络读上的 goroutine。
	if stopStdin != nil {
		stopStdin()
	}

	resp := ipc.Response{
		OK:     exit == 0,
		Out:    []byte(out),
		Errors: append(note, errs...),
		Exit:   exit,
	}
	if req.BatchCompression != "" && req.Op == ipc.OpScriptBatchEnvelope {
		if compressed, ok, err := scriptbatch.CompressEnvelope(resp.Out, req.BatchCompression); err != nil {
			resp.OK = false
			if resp.Exit == 0 {
				resp.Exit = 1
			}
			resp.Errors = append(resp.Errors, "daemon: batch compression failed: "+err.Error())
		} else if ok {
			resp.ContentEncoding = req.BatchCompression
			resp.UncompressedBytes = len(resp.Out)
			resp.Out = compressed
		}
	}
	_ = writeResponse(conn, resp)
	closeConnGracefully(conn)
}

// statusText 组装 --status 的输出。
//
// 前三行(pid= / cwd= / addr=)与默认会话的 pwsh= 行必须**保持原样**,client 与测试
// 直接按它们取值;会话池的明细一律追加在后面,且不改动已有行的位置。
func (d *daemon) statusText(conn net.Conn) string {
	d.mu.Lock()
	defer d.mu.Unlock()

	// --status 本身也算一次"有人在用这个 daemon",要刷新空闲计时。
	// 否则「每 10 分钟 --status 探活」保不住 daemon —— 旧语义里任何连接都会重置
	// Accept 的 idle deadline,这是相对旧行为的回归(见 watchdog 的注释)。
	// 注意它**不**刷新任何会话的 lastUsed:那会让一个没人用的会话永远"活着"。
	d.lastUsed = time.Now()

	// cwd 用默认会话的目录(它跟着 cd 变)。默认会话还没建起来时(还没有任何一条
	// 命令落到它)报 daemon 进程自己的 cwd —— 不编一个值,也不为了打印去建会话:
	// --status 必须零副作用。
	cwd, pwshSnap := entryStatusLocked(d.sessions[""])
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	var b strings.Builder
	fmt.Fprintf(&b, "pid=%d\n", os.Getpid())
	fmt.Fprintf(&b, "cwd=%s\n", cwd)
	fmt.Fprintf(&b, "addr=%s\n", conn.LocalAddr())
	fmt.Fprintf(&b, "%s\n", pwshSnap)
	fmt.Fprintf(&b, "sessions=%d running=%d\n", len(d.sessions), d.running)

	d.writeEngineStatus(&b)

	// 非默认会话的明细:名字 + pwsh 状态 + 空闲秒数。排序后输出,便于对比与测试。
	names := make([]string, 0, len(d.sessions))
	for name := range d.sessions {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if name == "" {
			continue // 默认会话已经在上面那几行了
		}
		e := d.sessions[name]
		_, st := entryStatusLocked(e)
		fmt.Fprintf(&b, "session=%s %s idle=%ds\n", e.name, st, int(time.Since(e.lastUsed).Seconds()))
	}
	// 在旧行之后追加。只读 worker 留下的快照,不执行会触发 EXIT 的探测脚本。
	for _, name := range names {
		e := d.sessions[name]
		s := e.snapOptions
		fmt.Fprintf(&b, "shell_session=%q busy=%t errexit=%t trap_exit=%t trap_err=%t\n",
			name, e.busy, s.Errexit, s.TrapExit, s.TrapErr)
	}
	return b.String()
}

// 已持 d.mu。只读上次完成的结构化快照，不能为查状态等待握手或正在执行的命令。
// warm 表示至少有一个可用引擎，并不意味着不同会话可以共享它。
func (d *daemon) writeEngineStatus(b *strings.Builder) {
	state, prewarmPID := d.engineStatusFieldsLocked()
	fmt.Fprintf(b, "engine=%s\n", state)
	if prewarmPID != nil {
		fmt.Fprintf(b, "prewarm_pid=%d\n", *prewarmPID)
	}
}

// engineStatusFieldsLocked is the structured source of truth shared by the
// human status renderer and status-json. The caller must hold d.mu.
func (d *daemon) engineStatusFieldsLocked() (state string, prewarmPID *int) {
	st := d.standby.Status()
	state = "cold"
	failed := st.State == pwsh.WarmFailed
	switch st.State {
	case pwsh.WarmReady:
		state = "warm"
		pid := st.PID
		prewarmPID = &pid
	case pwsh.WarmStarting:
		state = "warming"
	}
	for _, e := range d.sessions {
		switch e.snapPwsh.State {
		case shell.EngineRunning:
			state = "warm"
		case shell.EngineUnavailable:
			failed = true
		}
	}
	if state != "warm" && state != "warming" && failed {
		state = "failed"
	}
	return state, prewarmPID
}

// entryStatusLocked 返回一条会话的 (cwd, 结构化 pwsh 状态)。调用方必须持 d.mu。
//
// e 为 nil(会话还没建起来)时给空 cwd 与 not-started。
// 会话正忙时**读快照**:此时 Session 正被 worker 使用,直接读它的字段是数据竞争
// (shell.Session 明确不并发安全),而 --status 现在是一个并发路径,不再排队。
func entryStatusLocked(e *sessionEntry) (dir string, pwsh shell.EngineSnapshot) {
	if e == nil {
		return "", shell.EngineSnapshot{}
	}
	if e.busy {
		return e.snapDir, e.snapPwsh
	}
	// 不忙 = 没有 worker 正在用它,此时读是安全的,而且拿到的是最新值。
	return e.sess.Dir(), e.sess.EngineSnapshot()
}

// closeConnGracefully 优雅关闭一条连接。
//
// 先发 FIN(CloseWrite),把接收方向留到对端读完响应为止。直接 Close 会让还没读完的
// client 收到 RST —— 实测 `winbash --stop` 因此偶发地报
// "An existing connection was forcibly closed by the remote host"。
// client 通常立刻关闭,所以这里的等待是零成本;真等不到也有 250ms 上限。
//
// 一条连接只该调一次:每条连接的所有权是明确的(要么在 op 路径,要么在 job 路径,
// 两者互斥 —— job 路径的连接一投递就交给 worker 了)。
func closeConnGracefully(conn net.Conn) {
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
		_ = conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		_, _ = io.Copy(io.Discard, conn)
	}
	conn.Close()
}

// startStdinStream 把连接上的 stdin 字节流接到 session 的管道上,返回 stop。
//
// 并发结构(单条连接内):建管道 → 起 goroutine 边读连接边写管道 → **立刻返回**,
// 让调用方去跑 Run。必须并发,不能「先读完 stdin 再 Run」—— 那会结构性死锁:
// client 在等响应、不会关连接,而 io.Copy 读不到 EOF 就永远不往下走;且一旦数据
// 超过 os.Pipe 的内核 buffer(64KB),写端会阻塞在一个没有读者的管道上。
//
// stop 在 Run 返回之后被调用,做三件事:设 deadline 唤醒可能卡在 conn.Read 的
// goroutine → 等它真的退出 → 清掉 deadline(免得影响随后的写响应与下一个请求)。
//
// 只读到对端 FIN 为止(StdinLen=StdinUntilEOF):按长度读的形态**没有实现**,
// 校验在 runJob 里,理由见那里。
func startStdinStream(sess *shell.Session, conn net.Conn) (stop func(), err error) {
	pw, err := sess.StdinPipe()
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(pw, conn)
		// 必须关写端:脚本在等 EOF,不关它 Read 就永不返回。
		//
		// 拿到的错误**不上报**。这里最常见的两种都不是故障:
		//   - io.Copy 读到 conn 的 EOF:正常收尾。
		//   - 读端已被 closeStdin 关掉 → Windows 下写返回 Errno(232)
		//     (ERROR_NO_DATA, "The pipe is being closed"),这是「读端已关」的
		//     正常信号,Go 标准库自己也把它当可忽略(os/pipe_test.go 硬断言;
		//     exec_windows.go 同样豁免 232)。报上去就是给每条不读 stdin 的命令
		//     喷一行假错。
		_ = pw.Close()
	}()
	return func() {
		// 唤醒可能阻塞在 conn.Read 上的 io.Copy。关读端/写端都叫不醒网络读,
		// 只有 deadline 或关连接能 —— 这里选 deadline,因为连接随后还要写响应。
		_ = conn.SetReadDeadline(time.Now())
		<-done
		_ = conn.SetReadDeadline(time.Time{})
	}, nil
}

// writeBudget 是单次响应写的上限。
//
// 写也要有上限:客户端发完合法请求却不读响应时,daemon 会卡在 write 上直到 TCP
// 超时 —— 以前 handle 是串行的,一条这样的连接就拖住后面所有命令(与 P0-2 同类)。
// 现在它只拖住自己,但代价只有一行,仍然留着。它需要先持有 token(同用户),
// 所以只算加固项。
const writeBudget = 10 * time.Second

// maxCollectedOutput 限制一次普通或 --json-batch 请求收集的原始输出字节数。
// 40 MiB 原始字节经 Response.Out 的 base64 编码后约 53 MiB，为 JSON 包装与
// 错误行留出余量；编码后的最终响应仍按协议帧上限校验。
const maxCollectedOutput = 40 << 20

func writeResponse(conn net.Conn, resp ipc.Response) error {
	return writeResponseLimit(conn, resp, ipc.MaxMessageBytes)
}

func writeResponseLimit(conn net.Conn, resp ipc.Response, limit int) error {
	// 无差别盖章:client 识别「连上的是旧 daemon」靠的就是这个字段为 0。
	// 放在唯一出口而不是各个调用点,免得将来新增一条 return 忘了盖。
	resp.Proto = ipc.ProtoVersion
	b, err := ipc.EncodeResponse(resp)
	if err != nil {
		return err
	}
	if len(b) > limit {
		b, err = ipc.EncodeResponse(oversizedResponse(resp))
		if err != nil {
			return err
		}
		if len(b) > limit {
			return fmt.Errorf("daemon: 过大响应提示仍超过单帧上限 %d", limit)
		}
	}
	_ = conn.SetWriteDeadline(time.Now().Add(writeBudget))
	return ipc.WriteMessage(conn, b)
}

func oversizedResponse(orig ipc.Response) ipc.Response {
	exit := orig.Exit
	if exit == 0 {
		exit = 1
	}
	return ipc.Response{
		Proto: ipc.ProtoVersion,
		OK:    false,
		Exit:  exit,
		Errors: []string{
			"结果过大：编码后的响应超过协议单帧上限；脚本可能已经执行并产生副作用，结果未交付，不要自动重试",
		},
	}
}

// newToken 生成一个 128 位随机 token(hex 编码,32 字符)。
//
// 用 crypto/rand 而不是 math/rand:后者可预测,而 token 是这里唯一的鉴权凭据。
func newToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// tokenOK 用常数时间比较,避免把 token 的长度/前缀经由响应时间泄漏出去。
//
// want 为空时一律拒绝:那种 daemon 等于没有鉴权,宁可全拒也不要悄悄放行。
func tokenOK(got, want string) bool {
	if want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// restrictEndpointFile 把端口文件的权限收到只有当前用户,失败时返回 error。
//
// 为什么必须做:os.WriteFile 的 0o600 在 Windows 上**不起作用**(Go 只处理只读位),
// 实测文件的 ACL 里带着 `CodexSandboxUsers:(I)(M)` 这类条目 —— 低权限的沙箱进程因此
// 读得到地址与 token,那样修了 token 也等于白修。
//
// 用 icacls 而不是 Go 的 API:设 DACL 要走 golang.org/x/sys/windows,而它现在是
// **间接**依赖,提成直接依赖就破坏「唯一直接依赖 mvdan/sh」这条约束。icacls 是系统
// 自带的,代价是它可能因本地化或权限失败 —— 那种情况现在**拒绝启动**(见 Serve):
// 收紧不了 ACL 就意味着 token 可能被同机低权限进程读到,比起"带着暴露窗口继续跑",
// 让调用方看到一条点名原因的错误更符合本项目「不静默做错事」的底线。
//
// 按路径调用的替换窗口由调用方持有的发布句柄封住（见 endpoint_windows.go）:
// 句柄共享模式不含 WRITE/DELETE，收紧 ACL 到写 token/fsync 期间路径无法被
// 写入/改名/删除/替换；Serve 调用本函数时必须保持该句柄打开。
func restrictEndpointFile(endpoint string) error {
	user := os.Getenv("USERNAME")
	if user == "" {
		return fmt.Errorf("无法收紧端口文件权限: 环境变量 USERNAME 为空,构造不出 icacls 授权参数;" +
			"请在设置了 USERNAME 的环境里启动 daemon(必要时手工设置该变量)")
	}
	// /inheritance:r 去掉从父目录继承来的 ACE(沙箱组的权限正是这么来的),
	// /grant:r 只给当前用户读写删。
	//
	// **为什么 D(DELETE)不能少**:这个端口文件是 daemon 自己建的,而收权限之后
	// 能删它的就只有 ACL 里带 D 的那个人。只给 (R,W) 时,`--stop` 之后 daemon 连
	// 自己写的文件都删不掉,残留文件继续把该 endpoint 指向一个已经不存在的地址 ——
	// 之后每次调用都"连不上、删不掉、又信任同一个死地址",该 endpoint 永久不可用
	// (实测:`icacls f /grant:r user:(R,W)` 后 rm 报 Permission denied,
	// 改成 `(R,W,D)` 立刻能删)。加 D 不会把文件暴露给别的账户,只是把
	// "删掉自己留下的东西"这个能力还给当前用户。
	cmd := exec.Command("icacls", endpoint, "/inheritance:r", "/grant:r", user+":(R,W,D)")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("无法收紧端口文件权限(icacls 失败: %v): %s;"+
			"请确认当前用户能执行 icacls、端口文件所在目录可写,然后重试",
			err, strings.TrimSpace(string(out)))
	}
	return nil
}

// sameDir 判断两个目录是不是同一个 —— 只用于「能不能跳过 cd」的比较,不碰文件系统。
//
// 归一化规则:先 Clean(吃掉 `.`、`..` 与结尾分隔符),再把分隔符统一成 `/`
// (client 传来的 cwd 与会话的 Dir 可能是 `\`、`/` 混写),最后按 Windows 的
// 习惯忽略大小写。刻意**不**做短名展开或真实路径解析:那要付系统调用的钱,
// 而判错的方向也是安全的 —— 把相同的判成不同只是照旧多执行一次 cd,
// 把不同的判成相同才会错,而两条不同的真实路径在这里不可能折算成同一个字符串
// (Windows 同一目录下不允许只有大小写之差的两项)。
func sameDir(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

// removeUnpublishedEndpoint 清理 Ready 失败时仍为空的端口文件（独立安全入口）。
// 只有确认内容为空才删：若文件已被别的实例写入内容，宁可保留也不误删。
func removeUnpublishedEndpoint(endpoint string) error {
	return removeEmptyEndpointPath(endpoint)
}

// removeIfOwned 保留只按地址判断的入口；生产路径用 removeIfOwnedInstance，
// 按地址 + token（每次启动随机生成，即实例代际）确认仍是同一代才删除。
func removeIfOwned(endpoint, mine string) {
	removeIfOwnedInstance(endpoint, mine, "")
}

func removeIfOwnedInstance(endpoint, mineAddr, mineToken string) {
	b, err := os.ReadFile(endpoint)
	if err != nil {
		// 读不到就判断不了"这是不是自己的",于是不敢删 —— 这一步是对的,但不能**无声**。
		//
		// NotExist 是正常情形(别人已经清掉了,要的就是这个结果),不必说话。
		// 其余情形(ACL 被改坏、文件被别的进程以不共享读的方式占着)意味着这个
		// endpoint 从此可能指向一个死地址,而使用者只会在下次调用时看到一句
		// "连接失败" —— 那时已经无从知道该去看哪个文件了。
		//
		// 这不是假想:实测给端口文件 deny (D) 之后,连 os.ReadFile 都会 Access denied。
		if !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "winbash: 警告: 读不到端口文件 %s(%v);"+
				"无法判断它是否属于本 daemon,因此没有删除 —— 若之后的调用连不上,"+
				"请手动检查或删除它\n", endpoint, err)
		}
		return
	}
	// 端口文件是两行(地址 + token);只删与本实例完全一致(地址与 token 都相同)
	// 的文件，避免同一地址被新实例复用时旧实例退出/清理误删新一代的端点。
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	curAddr := strings.TrimSpace(lines[0])
	curToken := ""
	if len(lines) > 1 {
		curToken = strings.TrimSpace(lines[1])
	}
	if curAddr == mineAddr && (mineToken == "" || curToken == mineToken) {
		// 删除失败必须**报出来**,不能 `_ = os.Remove(...)`。
		//
		// 理由:这个文件是我们自己建的,删不掉意味着这个 endpoint 从此指向一个
		// 已经不存在的地址 —— 正是「自定义 --endpoint 永久不可用」那个缺陷的起点。
		// 吞掉错误时,`--stop` 看起来成功、使用者手上却留着一个毒化的端口文件,
		// 下一个调用只会得到一句"连接失败",无从知道该去删哪个文件。
		// 本项目「不静默做错事」的底线在这里就体现为这一行警告:
		// `--serve` 前台运行时它直接落在使用者的终端上。
		//
		// NotExist 不算失败:别人(或另一个 daemon)已经清掉了,目的本来就达到了。
		if err := os.Remove(endpoint); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "winbash: 警告: 删不掉端口文件 %s(%v);"+
				"它仍然指向本 daemon 已不在的地址,之后的调用可能连不上 —— "+
				"请手动删除它(必要时先 `icacls %s /grant:r <用户>:(R,W,D)`)\n",
				endpoint, err, endpoint)
		}
	}
}

type statusJSONReport struct {
	Schema           int                 `json:"schema"`
	Protocol         int                 `json:"protocol"`
	PID              int                 `json:"pid"`
	Cwd              string              `json:"cwd"`
	Addr             string              `json:"addr"`
	Engine           string              `json:"engine"`
	PrewarmPID       *int                `json:"prewarm_pid,omitempty"`
	Sessions         int                 `json:"sessions"`
	Running          int                 `json:"running"`
	Dependencies     []map[string]string `json:"dependencies"`
	NativeValidation map[string]string   `json:"native_validation"`
}

func (d *daemon) statusJSON(conn net.Conn) ([]byte, error) {
	// Build this report from the same locked snapshots as statusText, rather than
	// parsing the human-readable output.  The text format is deliberately a
	// compatibility interface and is not an internal serialization: values such
	// as session names, paths, and diagnostics can contain spaces or future
	// punctuation without silently changing the JSON contract.
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastUsed = time.Now()
	cwd, _ := entryStatusLocked(d.sessions[""])
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	engine, prewarmPID := d.engineStatusFieldsLocked()
	r := statusJSONReport{
		Schema: 1, Protocol: ipc.ProtoVersion, PID: os.Getpid(), Cwd: cwd,
		Addr: conn.LocalAddr().String(), Engine: engine, PrewarmPID: prewarmPID,
		Sessions: len(d.sessions), Running: d.running,
		Dependencies: []map[string]string{
			{"name": "Git for Windows", "status": "runtime_unverified"},
			{"name": "PowerShell 7", "status": "runtime_unverified"},
		},
		NativeValidation: map[string]string{
			"acceptance": "runtime_unverified", "note": "status-json does not replace native acceptance artifacts",
		},
	}
	return json.Marshal(r)
}
