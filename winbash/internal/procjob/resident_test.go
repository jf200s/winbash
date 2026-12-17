package procjob

import (
	"errors"
	"os"
	"sync"
	"testing"
)

type fakeResidentJob struct {
	assignErr, queryErr      error
	hasOthers                bool
	members                  map[uintptr]bool
	assigned, killed, closed int
}

func (j *fakeResidentJob) assign(*os.Process) error        { j.assigned++; return j.assignErr }
func (j *fakeResidentJob) alone(*os.Process) (bool, error) { return !j.hasOthers, j.queryErr }
func (j *fakeResidentJob) terminate() error                { j.killed++; return nil }
func (j *fakeResidentJob) close() error                    { j.closed++; return nil }

func (j *fakeResidentJob) contains(h uintptr) (bool, error) { return j.members[h], j.queryErr }

func TestResidentMembershipUsesCancellationTarget(t *testing.T) {
	const engine, old, current = 1, 2, 3
	for _, inherits := range []bool{false, true} {
		var r Resident
		outer := &fakeResidentJob{hasOthers: true, members: map[uintptr]bool{engine: true, old: true}}
		inner := &fakeResidentJob{members: map[uintptr]bool{engine: true, current: inherits}}
		for _, j := range []*fakeResidentJob{outer, inner} {
			if err := r.prepare(nil, func() (residentJob, error) { return j, nil }); err != nil {
				t.Fatal(err)
			}
		}
		for h, want := range map[uintptr]bool{engine: true, old: false, current: inherits} {
			if got, err := r.Contains(h); err != nil || got != want {
				t.Fatalf("继承=%v, 句柄=%d: 属于本次 Job=%v, err=%v", inherits, h, got, err)
			}
		}
		inner.queryErr = os.ErrPermission
		if _, err := r.Contains(current); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("查询失败不能当作未继承: %v", err)
		}
		if err := r.Terminate(); err != nil || outer.killed != 0 || inner.killed != 1 {
			t.Fatalf("无论后代是否继承，都只能终止内层: %v, outer=%+v, inner=%+v", err, outer, inner)
		}
		if _, err := r.Contains(engine); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("已解除的 Job 不再是取消目标: %v", err)
		}
		r.Close()
	}
}

func TestResidentJobBoundedReuse(t *testing.T) {
	var r Resident
	var jobs [2]fakeResidentJob
	created := 0
	create := func() (residentJob, error) {
		if created == len(jobs) {
			t.Fatal("不能继续嵌套")
		}
		created++
		return &jobs[created-1], nil
	}
	for range 1000 {
		if err := r.prepare(nil, create); err != nil {
			t.Fatal(err)
		}
	}
	if created != 1 {
		t.Fatalf("重复创建了 %d 个 Job", created)
	}
	jobs[0].hasOthers = true
	if err := r.prepare(nil, create); err != nil {
		t.Fatal(err)
	}
	if created != 2 || jobs[0].closed != 1 {
		t.Fatalf("没有隔离之前的后代: %+v", jobs)
	}
	jobs[1].hasOthers = true
	for range 1000 {
		if err := r.prepare(nil, create); err == nil || r.Terminate() == nil {
			t.Fatal("内层尚有其他进程，取消不能终止已有 Job")
		}
	}
	jobs[1].hasOthers = false
	if err := r.prepare(nil, create); err != nil {
		t.Fatal(err)
	}
	if err := r.Terminate(); err != nil {
		t.Fatal(err)
	}
	r.Close()
	r.Close()
	if jobs[0].killed != 0 || jobs[1].killed != 1 || jobs[1].closed != 1 || jobs[1].assigned != 1 {
		t.Fatalf("只应终止内层且每个 Job 只关闭一次: %+v", jobs)
	}
}

func TestResidentJobFailuresDisarmOldJob(t *testing.T) {
	for _, mode := range []string{"query", "create", "assign"} {
		t.Run(mode, func(t *testing.T) {
			var r Resident
			first := &fakeResidentJob{hasOthers: true}
			if err := r.prepare(nil, func() (residentJob, error) { return first, nil }); err != nil {
				t.Fatal(err)
			}
			if mode == "query" {
				first.queryErr = os.ErrPermission
			}
			second := &fakeResidentJob{assignErr: os.ErrPermission}
			err := r.prepare(nil, func() (residentJob, error) {
				if mode == "query" {
					t.Fatal("查询失败不应继续嵌套")
				}
				if mode == "create" {
					return nil, os.ErrPermission
				}
				return second, nil
			})
			if _, e := r.Contains(1); !errors.Is(e, os.ErrClosed) {
				t.Fatalf("降级时不能把原 Job 当成本次取消目标: %v", e)
			}
			if !errors.Is(err, os.ErrPermission) || r.Terminate() == nil {
				t.Fatalf("应当降级: %v", err)
			}
			r.Close()
			if first.killed != 0 || first.closed != 1 || second.killed != 0 || (mode == "assign" && second.closed != 1) {
				t.Fatalf("误杀或泄漏: first=%+v second=%+v", first, second)
			}
		})
	}
}

func TestResidentCloseDuringRequest(t *testing.T) {
	for range 100 {
		var r Resident
		j := &fakeResidentJob{}
		create := func() (residentJob, error) { return j, nil }
		if err := r.prepare(nil, create); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Go(r.Close)
		wg.Go(func() { _ = r.Terminate() })
		wg.Wait()
		if r.prepare(nil, create) == nil || j.assigned != 1 || j.closed != 1 || j.killed > 1 {
			t.Fatalf("关闭后应当不可复用: %+v", j)
		}
	}
}
