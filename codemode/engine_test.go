package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"
)

var (
	sharedEngine *Engine
	engineOnce   sync.Once
	engineErr    error
)

func engine(t *testing.T) *Engine {
	t.Helper()
	engineOnce.Do(func() { sharedEngine, engineErr = NewEngine(context.Background(), "") })
	if engineErr != nil {
		t.Fatal(engineErr)
	}
	return sharedEngine
}

// each is a Start that answers every call with fn, all at once.
func each(fn func(context.Context, Call) Result) Start {
	return func(ctx context.Context, calls []Call, done func(int, Result)) {
		for _, c := range calls {
			go func() { done(c.ID, fn(ctx, c)) }()
		}
	}
}

// echo answers every call with its name and arguments.
var echo = each(func(_ context.Context, c Call) Result {
	return Result{Text: c.Name + " " + string(c.Args)}
})

func run(t *testing.T, code string, start Start) Outcome {
	t.Helper()
	if start == nil {
		start = echo
	}
	out, err := engine(t).Run(context.Background(), Script{Code: code}, start)
	if err != nil {
		t.Fatalf("run: %v (outcome %+v)", err, out)
	}
	return out
}

func TestReturnsAndPrints(t *testing.T) {
	out := run(t, `print("hello", 1, {a: [1, 2]}); console.log("again"); return {ok: true, n: 2 ** 10};`, nil)
	if out.Error != "" {
		t.Fatal(out.Error)
	}
	if out.Output != "hello 1 {\n  \"a\": [\n    1,\n    2\n  ]\n}\nagain\n" {
		t.Errorf("output %q", out.Output)
	}
	if out.Result != "{\n  \"ok\": true,\n  \"n\": 1024\n}" {
		t.Errorf("result %q", out.Result)
	}
	if out := run(t, `return "plain"`, nil); out.Result != "plain" {
		t.Errorf("string result %q", out.Result)
	}
	if out := run(t, `const x = 1;`, nil); out.Result != "" || out.Error != "" {
		t.Errorf("no return: %+v", out)
	}
}

// Calls made together reach the host as one batch and may run concurrently;
// awaiting one at a time makes one batch each.
func TestPromiseAllBatchesCalls(t *testing.T) {
	var batches [][]string
	var inFlight, peak atomic.Int32
	answer := each(func(_ context.Context, c Call) Result {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		return Result{Text: c.Name}
	})
	start := func(ctx context.Context, calls []Call, done func(int, Result)) {
		names := make([]string, len(calls))
		for i, c := range calls {
			names[i] = c.Name
		}
		batches = append(batches, names)
		answer(ctx, calls, done)
	}
	out := run(t, `
		const [a, b, c] = await Promise.all([tools.read({path: "a"}), tools.grep({pattern: "x"}), tools.glob({})]);
		const d = await tools.read({path: "d"});
		return [a.text, b.text, c.text, d.text].join(",");`, start)
	if out.Error != "" {
		t.Fatal(out.Error)
	}
	if out.Result != "read,grep,glob,read" {
		t.Errorf("result %q", out.Result)
	}
	if len(batches) != 2 || len(batches[0]) != 3 || len(batches[1]) != 1 {
		t.Errorf("batches %v, want three calls then one", batches)
	}
	if peak.Load() != 3 {
		t.Errorf("peak concurrency %d, want 3", peak.Load())
	}
	if out.Calls != 4 || out.Batches != 2 {
		t.Errorf("calls %d batches %d", out.Calls, out.Batches)
	}
}

// A script goes on with each result as it comes, so an item whose first call
// is quick is not held up by one whose first call is slow.
func TestEachResultArrivesAsItIsReady(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	followed := make(chan struct{})
	start := each(func(ctx context.Context, c Call) Result {
		switch c.Name {
		case "slow": // until the quick one's next step has begun
			select {
			case <-followed:
			case <-ctx.Done():
			}
		case "next":
			if string(c.Args) == `"quick"` {
				close(followed)
			}
		}
		return Result{Text: c.Name}
	})
	out, err := engine(t).Run(ctx, Script{Code: `
		const order = [];
		await Promise.all(["slow", "quick"].map(async (n) => {
			const r = await tools[n]();
			await tools.next(n);
			order.push(n, Object.keys(r).join());
		}));
		return order.join(" ");`}, start)
	if err != nil || out.Result != "quick text,isError slow text,isError" {
		t.Errorf("result %q, error %q, %v", out.Result, out.Error, err)
	}
	if out.Calls != 4 || out.Batches != 3 {
		t.Errorf("calls %d batches %d", out.Calls, out.Batches)
	}
}

// Calls a script did not wait for are done before Run returns, however the
// script ended.
func TestRunWaitsForEveryCall(t *testing.T) {
	for _, end := range []string{`return "over"`, `throw new Error("over")`} {
		var done atomic.Int32
		start := each(func(_ context.Context, c Call) Result {
			if c.Name == "slow" {
				time.Sleep(50 * time.Millisecond)
			}
			done.Add(1)
			return Result{}
		})
		out := run(t, `await Promise.race([tools.slow(), tools.quick(), tools.slow()]); `+end, start)
		if done.Load() != 3 || !strings.Contains(out.Result+out.Error, "over") {
			t.Errorf("%s: %d calls done, outcome %+v", end, done.Load(), out)
		}
	}
}

func TestToolResultsAndArguments(t *testing.T) {
	var got []Call
	start := func(_ context.Context, calls []Call, done func(int, Result)) {
		got = append(got, calls...)
		done(calls[0].ID, Result{Text: "nope", IsError: true, Details: map[string]any{"code": 2}})
	}
	out := run(t, `const r = await tools.bash({command: "false", timeout: 5}); return [r.isError, r.text, r.details.code];`, start)
	if out.Result != "[\n  true,\n  \"nope\",\n  2\n]" {
		t.Errorf("result %q (error %q)", out.Result, out.Error)
	}
	var args map[string]any
	if len(got) != 1 || got[0].Name != "bash" || json.Unmarshal(got[0].Args, &args) != nil || args["command"] != "false" {
		t.Errorf("calls %+v", got)
	}
	if out := run(t, `return (await tools.ls()).text`, nil); out.Result != "ls {}" {
		t.Errorf("call without arguments sent %q", out.Result)
	}
}

func TestScriptErrors(t *testing.T) {
	for _, c := range []struct{ name, code, want string }{
		{"throw", `throw new Error("boom")`, "Error: boom"},
		{"syntax", `return (`, "SyntaxError"},
		{"reject", `await Promise.reject(new TypeError("bad"))`, "TypeError: bad"},
		{"stuck", `await new Promise(() => {})`, "nothing will settle"},
		{"line numbers", "\n\nnull.x", "script.js:3"},
	} {
		out := run(t, c.code, nil)
		if !strings.Contains(out.Error, c.want) {
			t.Errorf("%s: error %q, want %q", c.name, out.Error, c.want)
		}
	}
}

// The guest has no I/O of its own: no quickjs-libc modules, no Node or
// browser globals.
func TestNoAmbientIO(t *testing.T) {
	out := run(t, `return ["std", "os", "require", "process", "fetch", "XMLHttpRequest", "setTimeout", "__cm_batch", "__cm_print", "scriptArgs"]
		.filter(n => typeof globalThis[n] !== "undefined")`, nil)
	if out.Result != "[]" {
		t.Errorf("ambient globals present: %s (error %q)", out.Result, out.Error)
	}
	out = run(t, `try { await import("qjs:std"); return "imported" } catch (e) { return "refused" }`, nil)
	if out.Result != "refused" {
		t.Errorf("module import: %q %q", out.Result, out.Error)
	}
	// A clock is the one thing it has.
	out = run(t, `return Date.now() > 1.7e12`, nil)
	if out.Result != "true" {
		t.Errorf("clock: %q %q", out.Result, out.Error)
	}
}

// The module imports the four host functions and a few WASI calls, nothing
// else; and the WASI it gets has no files, variables or arguments.
func TestImports(t *testing.T) {
	ctx := context.Background()
	rt := wazero.NewRuntime(ctx)
	defer rt.Close(ctx)
	m, err := rt.CompileModule(ctx, quickjsWasm)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range m.ImportedFunctions() {
		module, name, _ := f.Import()
		switch module {
		case "malachi":
			switch name {
			case "batch", "take", "output", "interrupted":
			default:
				t.Errorf("unexpected host import %s", name)
			}
		case "wasi_snapshot_preview1":
			// Writing to stdout and stderr (discarded) and the clock. A
			// rebuild that reaches for files, the environment or sockets
			// fails here.
			switch name {
			case "fd_write", "fd_seek", "fd_close", "fd_fdstat_get", "clock_time_get":
			default:
				t.Errorf("unexpected WASI import %s", name)
			}
		default:
			t.Errorf("unexpected import %s.%s", module, name)
		}
	}
	if len(m.ImportedMemories()) != 0 {
		t.Error("module imports memory")
	}
}

func TestRunawayLoopIsStopped(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := engine(t).Run(ctx, Script{Code: `for (;;) {}`}, echo)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v to stop", d)
	}
	// The engine still works afterwards.
	if out := run(t, `return 1 + 1`, nil); out.Result != "2" {
		t.Errorf("after interrupt: %+v", out)
	}
}

// Cancelling while tools run stops the script too.
func TestCancelDuringBatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	start := each(func(ctx context.Context, _ Call) Result {
		cancel()
		<-ctx.Done()
		return Result{}
	})
	_, err := engine(t).Run(ctx, Script{Code: `await tools.slow(); for (;;) {}`}, start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
}

func TestMemoryLimit(t *testing.T) {
	out, err := engine(t).Run(context.Background(), Script{Code: `const a = []; for (;;) a.push("x".repeat(1 << 16) + a.length);`, Limits: Limits{Memory: 32 << 20}}, echo)
	if err != nil {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(out.Error, "out of memory") {
		t.Errorf("error %q, want out of memory", out.Error)
	}
}

func TestCallLimit(t *testing.T) {
	out, err := engine(t).Run(context.Background(), Script{Code: `for (let i = 0; ; i++) await tools.read({i});`, Limits: Limits{Calls: 5}}, echo)
	if err != nil {
		t.Fatal(err)
	}
	if out.Calls != 5 || !strings.Contains(out.Error, "tool call limit") {
		t.Errorf("calls %d error %q", out.Calls, out.Error)
	}
}

func TestOutputLimit(t *testing.T) {
	out, err := engine(t).Run(context.Background(), Script{Code: `for (let i = 0; i < 100; i++) print("0123456789");`, Limits: Limits{Output: 25}}, echo)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Output) != 25 || out.OutputDropped != 100*11-25 {
		t.Errorf("output %d bytes, dropped %d", len(out.Output), out.OutputDropped)
	}
}

// Scripts share nothing: globals set by one are gone in the next.
func TestScriptsAreIsolated(t *testing.T) {
	run(t, `globalThis.leak = 42`, nil)
	if out := run(t, `return typeof leak`, nil); out.Result != "undefined" {
		t.Errorf("global survived: %q", out.Result)
	}
}

func TestConcurrentScripts(t *testing.T) {
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			out, err := engine(t).Run(context.Background(), Script{Code: `const r = await tools.id({}); return r.text`}, echo)
			if err != nil || out.Result != "id {}" {
				t.Errorf("script %d: %v %+v", i, err, out)
			}
		})
	}
	wg.Wait()
}

func TestToolCatalog(t *testing.T) {
	sc := Script{
		Code: `return [ALL_TOOLS.length, describeTool("grep").parameters.type, searchTools("search contents").map(t => t.name),
			describeTool("nope") === undefined, Object.isFrozen(ALL_TOOLS[0])]`,
		Tools: []ToolInfo{
			{Name: "read", Description: "Read file contents"},
			{Name: "grep", Description: "Search file contents by regular expression", Parameters: map[string]any{"type": "object"}},
			{Name: "glob", Description: "Find files by name pattern"},
		},
	}
	out, err := engine(t).Run(context.Background(), sc, echo)
	if err != nil {
		t.Fatal(err)
	}
	var got []any
	if err := json.Unmarshal([]byte(out.Result), &got); err != nil {
		t.Fatalf("result %q error %q", out.Result, out.Error)
	}
	want := `[3,"object",["grep","read"],true,true]`
	if b, _ := json.Marshal(got); string(b) != want {
		t.Errorf("got %s, want %s", b, want)
	}
}
