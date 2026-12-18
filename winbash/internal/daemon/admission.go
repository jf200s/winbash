package daemon

import "sync"

const (
	// maxReadConnections 是同时读取请求头的未鉴权连接上限。每个连接在读到完整请求前
	// 已占一个 fd 与 goroutine，达到上限后直接关闭新连接，避免慢连接无限堆积。
	maxReadConnections = 128
	// maxReadFrameBytes 是所有连接正在读 payload 与 JSON 解码期间占用的聚合字节上限。
	// 单帧另有 ipc 的 64 MiB 上限，但多个连接可同时声明大帧，所以还要按总预算准入。
	maxReadFrameBytes = 128 << 20
)

// frameBudget 统计正在读帧/解码的 payload 总字节数，零值不可用，limit<=0 会拒绝所有正数请求。
// nil 接收者视为不限额（只用于测试中未初始化该字段的最小 daemon）。
type frameBudget struct {
	mu    sync.Mutex
	limit int64
	used  int64
}

func (b *frameBudget) acquire(n int64) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n < 0 || n > b.limit-b.used {
		return false
	}
	b.used += n
	return true
}

func (b *frameBudget) release(n int64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used -= n
	if b.used < 0 {
		b.used = 0
	}
}

func (b *frameBudget) inUse() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}
