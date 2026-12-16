package procjob

import (
	"errors"
	"os"
	"sync"
)

type residentJob interface {
	processJob
	alone(*os.Process) (bool, error)
}

// Resident 服务一个串行、一问一答的常驻进程。零值可用。一次只能有一个请求；
// Close 可能与请求并发，单独保护 Job 句柄，不依赖发送方持有的协议锁。
type Resident struct {
	mu     sync.Mutex
	job    residentJob
	closed bool
	nested bool
	armed  bool
}

func (r *Resident) prepare(p *os.Process, create func() (residentJob, error)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return os.ErrClosed
	}
	// 任何失败都必须让本次请求失去终止旧 Job 的资格。
	r.armed = false
	if r.job != nil {
		alone, err := r.job.alone(p)
		if err != nil {
			return err
		}
		if alone {
			r.armed = true
			return nil
		}
		// 不为每次发帧/每个长寿后代多套一层。最多两个自建 Job；当内层
		// 也有遗留进程时本次退回仅终止引擎，后续仍可在它们退出后复用。
		if r.nested {
			return errors.New("引擎 Job 中仍有更早请求的进程")
		}
	}
	j, err := create()
	if err != nil {
		return err
	}
	if err := j.assign(p); err != nil {
		_ = j.close()
		return err
	}
	if r.job != nil {
		// 只把引擎放进新的内层 Job；旧后代留在外层，关闭句柄不杀进程。
		_ = r.job.close()
		r.nested = true
	}
	r.job = j
	r.armed = true
	return nil
}

// Terminate 只用于当前正在执行且已取消的请求。随后必须废弃此引擎。
func (r *Resident) Terminate() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.armed {
		return os.ErrClosed
	}
	r.armed = false
	return r.job.terminate()
}

// Close 正常关闭绝不终止 Job，保留有意独立运行的后代。
func (r *Resident) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	r.armed = false
	if r.job != nil {
		_ = r.job.close()
		r.job = nil
	}
}
