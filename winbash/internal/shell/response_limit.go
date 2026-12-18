package shell

import (
	"fmt"
	"io"
	"sync/atomic"
)

// outputBudget caps bytes collected for one response. Writes past the limit are
// discarded instead of growing buffers; the response becomes an explicit error.
type outputBudget struct {
	limit    int64
	used     atomic.Int64
	overflow atomic.Bool
}

func newOutputBudget(limit int) *outputBudget {
	if limit <= 0 {
		return nil
	}
	return &outputBudget{limit: int64(limit)}
}

func (b *outputBudget) wrap(dst io.Writer) io.Writer {
	return &budgetWriter{budget: b, dst: dst}
}

type budgetWriter struct {
	budget *outputBudget
	dst    io.Writer
}

func (w *budgetWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		used := w.budget.used.Load()
		if used >= w.budget.limit {
			w.budget.overflow.Store(true)
			return len(p), nil
		}
		take := int64(len(p))
		if used+take > w.budget.limit {
			take = w.budget.limit - used
		}
		if !w.budget.used.CompareAndSwap(used, used+take) {
			continue
		}
		if _, err := w.dst.Write(p[:take]); err != nil {
			return 0, err
		}
		if int(take) < len(p) {
			w.budget.overflow.Store(true)
		}
		return len(p), nil
	}
}

func outputLimitMessage(limit int) string {
	return fmt.Sprintf("结果过大：输出超过收集上限 %d 字节，响应无法完整交付；脚本可能已经执行并产生副作用，结果未交付，不要自动重试", limit)
}
