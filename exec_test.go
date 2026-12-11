package agenttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func sleeper(name string, d time.Duration, opts ...Option) Tool {
	return New(name, "", func(ctx context.Context, _ NoArgs) (string, error) {
		select {
		case <-time.After(d):
			return name, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}, opts...)
}

func TestExecuteParallelCompletionOrder(t *testing.T) {
	jobs := []Job{
		{Tool: sleeper("slow", 60*time.Millisecond), Call: Call{ID: "1"}},
		{Tool: sleeper("fast", 1*time.Millisecond), Call: Call{ID: "2"}},
	}
	var order []int
	for ev := range (Executor{}).Execute(context.Background(), jobs) {
		if ev.Final {
			order = append(order, ev.Index)
		}
	}
	if len(order) != 2 || order[0] != 1 {
		t.Errorf("completion order = %v, want fast first", order)
	}
	results, errs := (Executor{}).Results(context.Background(), jobs)
	if results[0].Output.Text != "slow" || results[1].Output.Text != "fast" || errs[0] != nil || errs[1] != nil {
		t.Errorf("results = %+v errs = %v", results, errs)
	}
}

func TestExecuteBoundedAndSequential(t *testing.T) {
	var running, peak atomic.Int32
	track := func(name string, opts ...Option) Tool {
		return New(name, "", func(ctx context.Context, _ NoArgs) (string, error) {
			n := running.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			running.Add(-1)
			return name, nil
		}, opts...)
	}
	cases := []struct {
		name     string
		exec     Executor
		jobs     []Job
		wantPeak int32
	}{
		{"default limit", Executor{}, []Job{{Tool: track("a")}, {Tool: track("b")}, {Tool: track("c")}}, 3},
		{"limit two", Executor{MaxParallel: 2}, []Job{{Tool: track("a")}, {Tool: track("b")}, {Tool: track("c")}, {Tool: track("d")}}, 2},
		{"executor sequential", Executor{Sequential: true}, []Job{{Tool: track("a")}, {Tool: track("b")}, {Tool: track("c")}}, 1},
		{"one sequential tool", Executor{}, []Job{{Tool: track("a")}, {Tool: track("b", WithSequential())}, {Tool: track("c")}}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			peak.Store(0)
			var order []int
			for ev := range tc.exec.Execute(context.Background(), tc.jobs) {
				if ev.Final {
					order = append(order, ev.Index)
				}
			}
			if tc.wantPeak == 1 && !sort.IntsAreSorted(order) {
				t.Errorf("sequential batch completed out of order: %v", order)
			}
			if tc.wantPeak == 1 && peak.Load() != 1 {
				t.Errorf("peak = %d, want 1", peak.Load())
			}
			if tc.wantPeak > 1 && peak.Load() > tc.wantPeak {
				t.Errorf("peak = %d, want at most %d", peak.Load(), tc.wantPeak)
			}
		})
	}
}

func TestExecuteProgressAndPanic(t *testing.T) {
	progress := New("progress", "", func(ctx context.Context, _ NoArgs) (string, error) {
		Progress(ctx, Text("1"))
		Progress(ctx, Text("2"))
		return "done", nil
	})
	panics := New("panics", "", func(context.Context, NoArgs) (string, error) { panic("oh no") })
	var mu sync.Mutex
	var chained []string
	jobs := []Job{
		{Tool: progress, Call: Call{ID: "p", OnUpdate: func(r Result) {
			mu.Lock()
			chained = append(chained, r.Output.Text)
			mu.Unlock()
		}}},
		{Tool: panics, Call: Call{ID: "x"}},
		{Tool: nil, Call: Call{ID: "missing"}},
	}
	var updates []string
	finals := map[int]Event{}
	for ev := range (Executor{Sequential: true}).Execute(context.Background(), jobs) {
		if ev.Final {
			finals[ev.Index] = ev
		} else {
			updates = append(updates, ev.Result.Output.Text)
		}
	}
	if strings.Join(updates, ",") != "1,2" || strings.Join(chained, ",") != "1,2" {
		t.Errorf("updates = %v chained = %v", updates, chained)
	}
	if finals[0].Result.Output.Text != "done" {
		t.Errorf("progress result = %+v", finals[0])
	}
	var pe *PanicError
	if !errors.As(finals[1].Err, &pe) {
		t.Fatalf("panic err = %T %v, want *PanicError", finals[1].Err, finals[1].Err)
	}
	if pe.Tool != "panics" || pe.Value != "oh no" || len(pe.Stack) == 0 {
		t.Errorf("panic error = %+v", pe)
	}
	// The model sees one line; the stack stays behind the type.
	if msg := finals[1].Err.Error(); msg != `tool "panics" panicked: oh no` || strings.Contains(msg, "goroutine") {
		t.Errorf("panic message = %q", msg)
	}
	if finals[2].Err == nil || !strings.Contains(finals[2].Err.Error(), "no tool") {
		t.Errorf("missing tool err = %v", finals[2].Err)
	}
}

func TestExecuteBreakCancels(t *testing.T) {
	jobs := []Job{
		{Tool: sleeper("a", time.Millisecond)},
		{Tool: sleeper("b", time.Second)},
		{Tool: sleeper("c", time.Second)},
	}
	start := time.Now()
	for ev := range (Executor{}).Execute(context.Background(), jobs) {
		if ev.Final {
			break
		}
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Error("break did not cancel running tools")
	}
}

func TestExecuteContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, errs := (Executor{Sequential: true}).Results(ctx, []Job{{Tool: sleeper("a", time.Second)}, {Tool: sleeper("b", time.Second)}})
	for i, err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("errs[%d] = %v", i, err)
		}
	}
	if results, _ := (Executor{}).Results(context.Background(), nil); len(results) != 0 {
		t.Error("empty batch")
	}
}

func TestExecuteLateProgressIsDropped(t *testing.T) {
	// A tool that keeps reporting progress from its own goroutine after
	// it returned, as a remote tool's asynchronous notifications can.
	release := make(chan struct{})
	late := NewFunc("late", "", nil, func(ctx context.Context, c Call) (Result, error) {
		go func() {
			<-release
			for i := 0; i < 3; i++ {
				c.Update(Text("late"))
			}
		}()
		return Text("done"), nil
	})
	var updates int
	for ev := range (Executor{}).Execute(context.Background(), []Job{{Tool: late, Call: Call{ID: "1"}}}) {
		if !ev.Final {
			updates++
		}
	}
	close(release)
	time.Sleep(20 * time.Millisecond)
	if updates != 0 {
		t.Errorf("updates = %d", updates)
	}
}

// TestExecuteRecorderReachesTheTool covers the durable-record seam from
// the executor's side: the recorder is installed for every job, it runs
// while the tool is still in Execute, which is the case a tool killed
// mid-call has to survive, and it can name the call it writes for.
func TestExecuteRecorderReachesTheTool(t *testing.T) {
	type written struct {
		callID string
		ns     string
		data   string
	}
	var mu sync.Mutex
	var got []written
	recorded := make(chan struct{})
	proceed := make(chan struct{})

	recording := New("recording", "", func(ctx context.Context, _ NoArgs) (string, error) {
		if err := WriteRecord(ctx, handle{PGID: 4242}); err != nil {
			return "", err
		}
		<-proceed // the record is durable before the call can end
		return "done", nil
	})
	plain := NewFunc("plain", "", nil, func(ctx context.Context, c Call) (Result, error) {
		if _, ok := CallFrom(ctx); !ok {
			return Result{}, errors.New("no call on the context")
		}
		return Text("plain"), nil
	})

	exec := Executor{Recorder: func(ctx context.Context, rec *Record) error {
		call, _ := CallFrom(ctx)
		mu.Lock()
		got = append(got, written{callID: call.ID, ns: rec.NS, data: string(rec.Data)})
		mu.Unlock()
		close(recorded)
		return nil
	}}
	jobs := []Job{
		{Tool: recording, Call: Call{ID: "call_1"}},
		{Tool: plain, Call: Call{ID: "call_2"}},
	}
	done := make(chan []Result, 1)
	go func() {
		results, errs := exec.Results(context.Background(), jobs)
		for i, err := range errs {
			if err != nil {
				t.Errorf("errs[%d] = %v", i, err)
			}
		}
		done <- results
	}()
	select {
	case <-recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("nothing recorded while the tool ran")
	}
	close(proceed)
	results := <-done
	if results[0].Output.Text != "done" || results[1].Output.Text != "plain" {
		t.Errorf("results = %+v", results)
	}
	want := written{callID: "call_1", ns: "shell:process-group", data: `{"pgid":4242}`}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != want {
		t.Fatalf("records = %+v, want [%+v]", got, want)
	}
}

// TestExecuteKeepsAnInstalledRecorder: an executor with no recorder of
// its own leaves the caller's on the context.
func TestExecuteKeepsAnInstalledRecorder(t *testing.T) {
	var calls atomic.Int64
	ctx := ContextWithRecorder(context.Background(), func(context.Context, *Record) error {
		calls.Add(1)
		return nil
	})
	tool := New("t", "", func(ctx context.Context, _ NoArgs) (string, error) {
		return "ok", WriteRecord(ctx, handle{PGID: 1})
	})
	if _, errs := (Executor{}).Results(ctx, []Job{{Tool: tool, Call: Call{ID: "c"}}}); errs[0] != nil {
		t.Fatalf("err = %v", errs[0])
	}
	if calls.Load() != 1 {
		t.Errorf("recorder calls = %d, want 1", calls.Load())
	}
}

// TestExecuteResourceChains is the shape a persistent shell needs: two
// calls of the shell never overlap and keep the model's order, while
// the reads beside them run together. The reads prove their
// parallelism by meeting at a barrier rather than by a clock.
func TestExecuteResourceChains(t *testing.T) {
	const reads = 3
	var arrived atomic.Int32
	barrier := make(chan struct{})
	read := New("read", "", func(ctx context.Context, _ NoArgs) (string, error) {
		if arrived.Add(1) == reads {
			close(barrier)
		}
		select {
		case <-barrier:
			return "read", nil
		case <-time.After(5 * time.Second):
			return "", errors.New("reads did not run together")
		}
	})

	var mu sync.Mutex
	var log []string
	var inShell int
	shell := func(name string) Tool {
		return New(name, "", func(ctx context.Context, _ NoArgs) (string, error) {
			mu.Lock()
			inShell++
			overlap := inShell > 1
			log = append(log, name)
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			inShell--
			mu.Unlock()
			if overlap {
				return "", errors.New("two calls in the shell at once")
			}
			return name, nil
		}, WithResource("shell:session"))
	}

	jobs := []Job{
		{Tool: shell("cd_a"), Call: Call{ID: "1"}},
		{Tool: read, Call: Call{ID: "2"}},
		{Tool: shell("cd_b"), Call: Call{ID: "3"}},
		{Tool: read, Call: Call{ID: "4"}},
		{Tool: read, Call: Call{ID: "5"}},
	}
	results, errs := (Executor{}).Results(context.Background(), jobs)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("errs[%d] = %v", i, err)
		}
	}
	if results[0].Output.Text != "cd_a" || results[2].Output.Text != "cd_b" {
		t.Errorf("results = %+v", results)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(log, ",") != "cd_a,cd_b" {
		t.Errorf("shell order = %v, want the model's order", log)
	}
}

// TestExecuteResourceGrouping covers which jobs share a chain, without
// running them: two tools naming one resource share it, a sequential
// tool takes the batch whatever it names, and a tool that names nothing
// is a chain of its own.
func TestExecuteResourceGrouping(t *testing.T) {
	plain := New("plain", "", func(context.Context, NoArgs) (string, error) { return "", nil })
	shell := New("shell", "", func(context.Context, NoArgs) (string, error) { return "", nil }, WithResource("shell:session"))
	restart := NewFunc("restart", "", nil, func(context.Context, Call) (Result, error) { return Result{}, nil }, WithResource("shell:session"))
	other := New("other", "", func(context.Context, NoArgs) (string, error) { return "", nil }, WithResource("container:47"))
	both := New("both", "", func(context.Context, NoArgs) (string, error) { return "", nil }, WithSequential(), WithResource("shell:session"))

	cases := []struct {
		name  string
		tools []Tool
		limit int
		want  [][]int
	}{
		{"no resources", []Tool{plain, plain, plain}, 8, [][]int{{0}, {1}, {2}}},
		{"one resource twice", []Tool{shell, plain, shell}, 8, [][]int{{0, 2}, {1}}},
		{"two tools, one resource", []Tool{shell, restart, other}, 8, [][]int{{0, 1}, {2}}},
		{"a serial batch ignores resources", []Tool{shell, plain, shell}, 1, [][]int{{0, 1, 2}}},
		{"sequential beats resource", []Tool{both, plain}, 1, [][]int{{0, 1}}},
		{"a nil tool has no resource", []Tool{nil, shell}, 8, [][]int{{0}, {1}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jobs := make([]Job, len(tc.tools))
			for i, tl := range tc.tools {
				jobs[i] = Job{Tool: tl}
			}
			got := chainsOf(jobs, tc.limit)
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("chains = %v, want %v", got, tc.want)
			}
		})
	}
	if res := ResourceOf(both); res != "" {
		t.Errorf("ResourceOf(a sequential tool) = %q, want the empty string", res)
	}
	if res := ResourceOf(shell); res != "shell:session" {
		t.Errorf("ResourceOf = %q", res)
	}
}

// TestChains pins the chains an executor reports for a batch, under
// each setting that makes a batch serial, since a harness reads them to
// know which job a given one follows (#66).
func TestChains(t *testing.T) {
	plain := New("plain", "", func(context.Context, NoArgs) (string, error) { return "", nil })
	shell := New("shell", "", func(context.Context, NoArgs) (string, error) { return "", nil }, WithResource("shell:session"))
	other := New("other", "", func(context.Context, NoArgs) (string, error) { return "", nil }, WithResource("container:47"))
	serial := New("serial", "", func(context.Context, NoArgs) (string, error) { return "", nil }, WithSequential())
	mixed := []Tool{shell, plain, shell, other, nil, shell, other}

	cases := []struct {
		name  string
		exec  Executor
		tools []Tool
		want  [][]int
	}{
		{"parallel by default", Executor{}, mixed, [][]int{{0, 2, 5}, {1}, {3, 6}, {4}}},
		{"a bound above one keeps the chains", Executor{MaxParallel: 2}, mixed, [][]int{{0, 2, 5}, {1}, {3, 6}, {4}}},
		{"Sequential is one chain", Executor{Sequential: true}, mixed, [][]int{{0, 1, 2, 3, 4, 5, 6}}},
		{"a bound of one is one chain", Executor{MaxParallel: 1}, mixed, [][]int{{0, 1, 2, 3, 4, 5, 6}}},
		{"a sequential tool is one chain", Executor{}, []Tool{shell, serial, plain}, [][]int{{0, 1, 2}}},
		{"no resources", Executor{}, []Tool{plain, plain}, [][]int{{0}, {1}}},
		{"no jobs", Executor{}, nil, nil},
		{"no jobs, serial", Executor{Sequential: true}, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jobs := make([]Job, len(tc.tools))
			for i, tl := range tc.tools {
				jobs[i] = Job{Tool: tl}
			}
			got := tc.exec.Chains(jobs)
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("Chains = %v, want %v", got, tc.want)
			}
			seen := make([]bool, len(jobs))
			for _, chain := range got {
				for _, i := range chain {
					if seen[i] {
						t.Errorf("job %d is in two chains: %v", i, got)
					}
					seen[i] = true
				}
			}
			for i, ok := range seen {
				if !ok {
					t.Errorf("job %d is in no chain: %v", i, got)
				}
			}
		})
	}
}

// TestExecuteRunsTheChainsItReports checks Execute against Chains: in
// every chain each job is handed to its tool after the job before it has
// returned, under each setting, so a harness that waits on the
// predecessor Chains names waits on the job the executor ran first. The
// executor hands the next job over once the consumer has taken the
// previous one's final event, not once the consumer has acted on it, so
// the tool's return is the mark and not the yield.
func TestExecuteRunsTheChainsItReports(t *testing.T) {
	for _, exec := range []Executor{{}, {MaxParallel: 2}, {MaxParallel: 1}, {Sequential: true}} {
		t.Run(fmt.Sprintf("%+v", exec), func(t *testing.T) {
			var clock atomic.Int64
			started := make([]int64, 7)
			finished := make([]int64, 7)
			tool := func(name string, opts ...Option) Tool {
				return NewFunc(name, "", nil, func(ctx context.Context, call Call) (Result, error) {
					time.Sleep(2 * time.Millisecond)
					i, _ := strconv.Atoi(call.ID)
					atomic.StoreInt64(&finished[i-1], clock.Add(1))
					return Text(name), nil
				}, opts...)
			}
			jobs := []Job{
				{Tool: tool("cd", WithResource("shell:session")), Call: Call{ID: "1"}},
				{Tool: tool("read"), Call: Call{ID: "2"}},
				{Tool: tool("ls", WithResource("shell:session")), Call: Call{ID: "3"}},
				{Tool: tool("exec", WithResource("container:47")), Call: Call{ID: "4"}},
				{Tool: tool("read"), Call: Call{ID: "5"}},
				{Tool: tool("make", WithResource("shell:session")), Call: Call{ID: "6"}},
				{Tool: tool("stop", WithResource("container:47")), Call: Call{ID: "7"}},
			}
			exec.OnStart = func(ctx context.Context, job Job) error {
				i, _ := strconv.Atoi(job.Call.ID)
				atomic.StoreInt64(&started[i-1], clock.Add(1))
				return nil
			}
			_, errs := exec.Results(context.Background(), jobs)
			for i, err := range errs {
				if err != nil {
					t.Errorf("job %d: %v", i, err)
				}
			}
			for _, chain := range exec.Chains(jobs) {
				for k := 1; k < len(chain); k++ {
					prev, i := chain[k-1], chain[k]
					if started[i] < finished[prev] {
						t.Errorf("job %d started at %d, before job %d, its predecessor in %v, returned at %d", i, started[i], prev, chain, finished[prev])
					}
				}
			}
		})
	}
}

// TestExecuteOnStartMarksTheHandover pins that OnStart fires when a job
// is handed to its tool and not when the batch is: in a serial batch
// whose first job blocks, only the first job has started when the batch
// is cut, and the other two complete with the cancellation.
func TestExecuteOnStartMarksTheHandover(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan string, 3)
	blocker := New("blocker", "", func(ctx context.Context, _ NoArgs) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	jobs := []Job{
		{Tool: blocker, Call: Call{ID: "a"}},
		{Tool: sleeper("b", 0), Call: Call{ID: "b"}},
		{Tool: sleeper("c", 0), Call: Call{ID: "c"}},
	}
	exec := Executor{Sequential: true, OnStart: func(ctx context.Context, job Job) error {
		call, ok := CallFrom(ctx)
		if !ok || call.ID != job.Call.ID {
			t.Errorf("OnStart: call on ctx = %+v, %v; want job %q", call, ok, job.Call.ID)
		}
		started <- job.Call.ID
		if job.Call.ID == "a" {
			cancel()
		}
		return nil
	}}
	_, errs := exec.Results(ctx, jobs)
	close(started)
	var ids []string
	for id := range started {
		ids = append(ids, id)
	}
	if strings.Join(ids, ",") != "a" {
		t.Errorf("started = %v, want only the job that was handed over", ids)
	}
	for i, err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("job %d: err = %v, want the cancellation", i, err)
		}
	}
}

// TestExecuteOnStartRespectsTheBound pins the pigeonhole: with twelve
// blocking jobs under a bound of eight, exactly eight have started
// while the rest wait, so a recorder that writes a dispatch from
// OnStart never claims a call that provably has not reached its tool.
func TestExecuteOnStartRespectsTheBound(t *testing.T) {
	release := make(chan struct{})
	var started atomic.Int32
	block := New("block", "", func(ctx context.Context, _ NoArgs) (string, error) {
		select {
		case <-release:
			return "ok", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	jobs := make([]Job, 12)
	for i := range jobs {
		jobs[i] = Job{Tool: block, Call: Call{ID: fmt.Sprint(i)}}
	}
	exec := Executor{MaxParallel: 8, OnStart: func(context.Context, Job) error { started.Add(1); return nil }}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, errs := exec.Results(context.Background(), jobs)
		for i, err := range errs {
			if err != nil {
				t.Errorf("job %d: %v", i, err)
			}
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for started.Load() < 8 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if n := started.Load(); n != 8 {
		t.Errorf("started = %d while the bound is 8", n)
	}
	close(release)
	<-done
	if n := started.Load(); n != 12 {
		t.Errorf("started = %d after release, want every job", n)
	}
}

// OnStart is not called for a job the cancellation reaches first.
func TestExecuteOnStartSkipsCancelledJobs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var n atomic.Int32
	exec := Executor{OnStart: func(context.Context, Job) error { n.Add(1); return nil }}
	_, errs := exec.Results(ctx, []Job{{Tool: sleeper("x", 0), Call: Call{ID: "x"}}})
	if n.Load() != 0 || !errors.Is(errs[0], context.Canceled) {
		t.Errorf("started %d, err %v; want none and the cancellation", n.Load(), errs[0])
	}
}

// An OnStart that fails stops the job: the tool never runs and the job
// completes with the harness's error, so a dispatch that could not be
// made durable is not followed by a side effect. A panic there is the
// harness's, not a PanicError blamed on the tool.
func TestExecuteOnStartRefusesTheJob(t *testing.T) {
	var ran atomic.Int32
	tool := New("t", "", func(context.Context, NoArgs) (string, error) { ran.Add(1); return "ran", nil })
	jobs := []Job{{Tool: tool, Call: Call{ID: "x"}}}

	refused := errors.New("disk full")
	_, errs := (Executor{OnStart: func(context.Context, Job) error { return refused }}).Results(context.Background(), jobs)
	if !errors.Is(errs[0], refused) || ran.Load() != 0 {
		t.Errorf("err = %v, ran = %d; want the refusal and no run", errs[0], ran.Load())
	}

	_, errs = (Executor{OnStart: func(context.Context, Job) error { panic("harness bug") }}).Results(context.Background(), jobs)
	var pe *PanicError
	if errs[0] == nil || errors.As(errs[0], &pe) || !strings.Contains(errs[0].Error(), "OnStart") || ran.Load() != 0 {
		t.Errorf("err = %v, ran = %d; want an OnStart error that is not the tool's panic", errs[0], ran.Load())
	}
}

// sendArgs are the arguments of a tool that reaches one of several
// conversations, and conversationOf names the one a call touches, as a
// [CallResource] does: nothing for a call that names no conversation
// and for arguments it cannot read.
type sendArgs struct {
	To   string `json:"to"`
	Text string `json:"text"`
}

func conversationOf(raw json.RawMessage) string {
	var a sendArgs
	if json.Unmarshal(raw, &a) != nil || a.To == "" {
		return ""
	}
	return "conversation:" + a.To
}

// TestExecuteCallResourceGrouping pins the chains of a batch whose
// tools name the state each call touches: the name is the call's, a
// call that names none has the tool's resource, the names are one set
// with [Resource]'s, and a serial batch ignores them as it does those.
func TestExecuteCallResourceGrouping(t *testing.T) {
	run := func(context.Context, sendArgs) (string, error) { return "", nil }
	send := New("send", "", run, WithCallResource(conversationOf))
	tell := NewFunc("tell", "", nil, func(context.Context, Call) (Result, error) { return Result{}, nil }, WithCallResource(conversationOf))
	fixed := New("fixed", "", run, WithResource("conversation:a"))
	shell := New("shell", "", run, WithResource("shell:session"))
	both := New("both", "", run, WithResource("shell:session"), WithCallResource(conversationOf))
	serial := New("serial", "", run, WithSequential(), WithResource("shell:session"), WithCallResource(conversationOf))
	barrier := New("barrier", "", run, WithBarrier(), WithResource("shell:session"), WithCallResource(conversationOf))
	wrapper := Wrap(send, send.Execute)
	follower := Follow(func() Tool { return send })
	embedded := struct{ Tool }{send}

	type call struct {
		tool Tool
		args string
	}
	a, b, nothing, unreadable := `{"to":"a"}`, `{"to":"b"}`, `{}`, `{"to":`
	cases := []struct {
		name  string
		exec  Executor
		calls []call
		want  [][]int
	}{
		{"one tool, two states", Executor{}, []call{{send, a}, {send, b}, {send, a}}, [][]int{{0, 2}, {1}}},
		{"a call that names nothing is a chain of its own", Executor{}, []call{{send, a}, {send, nothing}, {send, nothing}, {send, a}}, [][]int{{0, 3}, {1}, {2}}},
		{"arguments it cannot read name nothing", Executor{}, []call{{send, a}, {send, unreadable}, {send, a}}, [][]int{{0, 2}, {1}}},
		{"two tools, one state", Executor{}, []call{{send, a}, {tell, a}, {tell, b}}, [][]int{{0, 1}, {2}}},
		{"a call's state and a tool's resource are one set of names", Executor{}, []call{{send, a}, {fixed, nothing}, {send, b}}, [][]int{{0, 1}, {2}}},
		{"a call that names nothing has the tool's resource", Executor{}, []call{{both, nothing}, {shell, nothing}, {both, a}, {send, a}}, [][]int{{0, 1}, {2, 3}}},
		{"through Wrap and Follow", Executor{}, []call{{wrapper, a}, {follower, b}, {send, a}, {send, b}}, [][]int{{0, 2}, {1, 3}}},
		{"an embedding drops it", Executor{}, []call{{embedded, a}, {send, a}}, [][]int{{0}, {1}}},
		{"a bound above one keeps the chains", Executor{MaxParallel: 2}, []call{{send, a}, {send, b}, {send, a}}, [][]int{{0, 2}, {1}}},
		{"Sequential is one chain", Executor{Sequential: true}, []call{{send, a}, {send, b}, {send, a}}, [][]int{{0, 1, 2}}},
		{"a bound of one is one chain", Executor{MaxParallel: 1}, []call{{send, a}, {send, b}, {send, a}}, [][]int{{0, 1, 2}}},
		{"a sequential tool is one chain", Executor{}, []call{{send, a}, {serial, b}, {send, a}}, [][]int{{0, 1, 2}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jobs := make([]Job, len(tc.calls))
			for i, c := range tc.calls {
				jobs[i] = Job{Tool: c.tool, Call: Call{ID: fmt.Sprint(i), Args: json.RawMessage(c.args)}}
			}
			if got := tc.exec.Chains(jobs); fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("chains = %v, want %v", got, tc.want)
			}
		})
	}

	reads := []struct {
		name string
		tool Tool
		args string
		want string
	}{
		{"the call's state", send, a, "conversation:a"},
		{"a call that names nothing", send, nothing, ""},
		{"arguments it cannot read", send, unreadable, ""},
		{"no arguments at all", send, "", ""},
		{"the call's state over the tool's resource", both, a, "conversation:a"},
		{"the tool's resource for a call that names nothing", both, nothing, "shell:session"},
		{"a tool with a resource alone", shell, a, "shell:session"},
		{"a sequential tool", serial, a, ""},
		{"a sequential tool, a call that names nothing", serial, nothing, ""},
		{"a barrier", barrier, a, ""},
		{"a barrier, a call that names nothing", barrier, nothing, ""},
		{"through Wrap", wrapper, a, "conversation:a"},
		{"through Follow", follower, a, "conversation:a"},
		{"an embedding", embedded, a, ""},
	}
	for _, tc := range reads {
		if got := ResourceOfCall(tc.tool, json.RawMessage(tc.args)); got != tc.want {
			t.Errorf("ResourceOfCall(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestExecuteCallResourceChains runs such a batch: the calls for one
// conversation run one after the other in the model's order, and a call
// for another conversation runs alongside them rather than behind them.
func TestExecuteCallResourceChains(t *testing.T) {
	var mu sync.Mutex
	got := map[string][]string{}
	running := map[string]int{}
	bRunning := make(chan struct{})
	aDone := make(chan struct{})
	// wait fails a call rather than hanging the test when what it waits
	// for never comes, which is what an executor that put the two
	// conversations in one chain would bring about. The bound decides
	// nothing under an executor that is right.
	wait := func(ch <-chan struct{}, what string) error {
		select {
		case <-ch:
			return nil
		case <-time.After(10 * time.Second):
			return errors.New(what + " never happened")
		}
	}
	send := New("send", "", func(_ context.Context, a sendArgs) (string, error) {
		mu.Lock()
		running[a.To]++
		if running[a.To] > 1 {
			t.Errorf("two calls for %s ran at once", a.To)
		}
		mu.Unlock()
		switch {
		case a.To == "b":
			// b's call is held until a's last call has ended, so it
			// overlaps the whole of a's chain.
			close(bRunning)
			if err := wait(aDone, "the last call for a ending"); err != nil {
				return "", err
			}
		case a.Text == "one":
			// a's first call ends only once b's is running, so b's
			// was not queued behind a's chain.
			if err := wait(bRunning, "the call for b starting"); err != nil {
				return "", err
			}
		}
		mu.Lock()
		got[a.To] = append(got[a.To], a.Text)
		running[a.To]--
		mu.Unlock()
		if a.Text == "three" {
			close(aDone)
		}
		return "", nil
	}, WithCallResource(conversationOf))
	call := func(to, text string) Job {
		return Job{Tool: send, Call: Call{ID: to + text, Args: json.RawMessage(`{"to":"` + to + `","text":"` + text + `"}`)}}
	}
	_, errs := Executor{}.Results(context.Background(), []Job{call("a", "one"), call("b", "x"), call("a", "two"), call("a", "three")})
	for i, err := range errs {
		if err != nil {
			t.Errorf("job %d: %v", i, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if s := strings.Join(got["a"], " "); s != "one two three" {
		t.Errorf("the calls for a ran as %q, want the model's order", s)
	}
	if s := strings.Join(got["b"], " "); s != "x" {
		t.Errorf("the call for b ran as %q, want it once", s)
	}
}
