package coding

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
)

func openGoalSession(t *testing.T, opts Options) *Session {
	t.Helper()
	if opts.Cwd == "" {
		opts.Cwd = t.TempDir()
	}
	if opts.Home == "" {
		opts.Home = t.TempDir()
	}
	if opts.Settings == nil {
		opts.Settings = &Settings{}
	}
	s, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestGoalContinueThenComplete(t *testing.T) {
	var seenSystems []string
	var mu sync.Mutex
	recordSystem := func(inner fake.Script) fake.Script {
		return func(ctx context.Context, req agent.Request, b *ai.Builder) {
			mu.Lock()
			seenSystems = append(seenSystems, req.System)
			mu.Unlock()
			inner(ctx, req, b)
		}
	}

	p := fake.New(
		// Turn 1: agent runs glob, then stops prematurely.
		recordSystem(fake.ToolCalls("", fake.Call{ID: "c1", Name: "glob", Args: map[string]any{"pattern": "*"}})),
		recordSystem(fake.Text("I looked at the files.")),
		// Reviewer #1: demands continuation.
		fake.Text(`{"verdict":"continue","reason":"No edit or verification yet.","nextStep":"Run glob again and confirm all files."}`),
		// Turn 2: agent runs glob with different pattern, then finishes.
		recordSystem(fake.ToolCalls("", fake.Call{ID: "c2", Name: "glob", Args: map[string]any{"pattern": "*.go"}})),
		recordSystem(fake.Text("Verified all files.")),
		// Reviewer #2: accepts completion.
		fake.Text(`{"verdict":"complete","reason":"Observed file check and verification."}`),
	)

	s := openGoalSession(t, Options{
		Provider:  p,
		NoSession: true,
		Goal:      "Inspect the project and verify Go files",
	})

	var events []any
	var evMu sync.Mutex
	s.Subscribe(func(e any) {
		evMu.Lock()
		events = append(events, e)
		evMu.Unlock()
	})

	if err := s.Prompt(context.Background(), "Start inspecting"); err != nil {
		t.Fatal(err)
	}
	s.Flush()

	g := s.Goal()
	if g.Status != GoalCompleted {
		t.Fatalf("goal status = %q, want %q (state: %+v)", g.Status, GoalCompleted, g)
	}
	if g.Cycles != 1 {
		t.Fatalf("goal cycles = %d, want 1", g.Cycles)
	}
	if g.LastVerdict != "complete" || !strings.Contains(g.Reason, "verification") {
		t.Fatalf("unexpected goal summary: %+v", g)
	}

	mu.Lock()
	if len(seenSystems) == 0 || !strings.Contains(seenSystems[0], "<session_goal>") {
		t.Fatalf("first agent request lacked <session_goal>")
	}
	mu.Unlock()

	// After completion, the system prompt no longer advertises an active goal.
	if strings.Contains(s.Harness.Config().System, "<session_goal>") {
		t.Fatal("completed goal was not removed from system prompt")
	}

	var starts, ends, changes int
	evMu.Lock()
	for _, e := range events {
		switch e.(type) {
		case GoalReviewStartEvent:
			starts++
		case GoalReviewEndEvent:
			ends++
		case GoalChangedEvent:
			changes++
		}
	}
	evMu.Unlock()
	if starts != 2 || ends != 2 || changes < 2 {
		t.Fatalf("events: starts=%d ends=%d changes=%d", starts, ends, changes)
	}
}

func TestGoalBlocked(t *testing.T) {
	p := fake.New(
		fake.Text("Cannot reach API without token."),
		fake.Text(`{"verdict":"blocked","reason":"API_TOKEN secret is not configured"}`),
	)
	s := openGoalSession(t, Options{
		Provider:  p,
		NoSession: true,
		Goal:      "Deploy to staging",
	})
	if err := s.Prompt(context.Background(), "Deploy now"); err != nil {
		t.Fatal(err)
	}
	g := s.Goal()
	if g.Status != GoalBlocked {
		t.Fatalf("status = %q, want blocked", g.Status)
	}
	if !strings.Contains(g.Reason, "API_TOKEN") {
		t.Fatalf("reason = %q", g.Reason)
	}
}

func TestGoalMaxCyclesPausesAndResumeExtends(t *testing.T) {
	p := fake.New(
		// Initial turn + tool
		fake.ToolCalls("", fake.Call{ID: "c1", Name: "glob", Args: map[string]any{"pattern": "a*"}}),
		fake.Text("step 1"),
		// Review 1 -> continue (cycle 1/1)
		fake.Text(`{"verdict":"continue","reason":"need step 2","nextStep":"do step 2"}`),
		// Cycle 1 turn + tool
		fake.ToolCalls("", fake.Call{ID: "c2", Name: "glob", Args: map[string]any{"pattern": "b*"}}),
		fake.Text("step 2"),
		// Review 2 -> continue, but maxCycles=1 reached -> pauses!
		fake.Text(`{"verdict":"continue","reason":"still need step 3","nextStep":"do step 3"}`),
		// After ResumeGoal: turn + tool + review -> complete!
		fake.ToolCalls("", fake.Call{ID: "c3", Name: "glob", Args: map[string]any{"pattern": "c*"}}),
		fake.Text("step 3 done"),
		fake.Text(`{"verdict":"complete","reason":"all 3 steps verified"}`),
	)
	s := openGoalSession(t, Options{
		Provider:      p,
		NoSession:     true,
		Goal:          "finish 3 steps",
		GoalMaxCycles: 1,
	})
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	s.Flush() // drain the first run's AgentSettledEvent before subscribing
	g := s.Goal()
	if g.Status != GoalPaused || g.Cycles != 1 || !strings.Contains(g.Reason, "max continuation cycles (1)") {
		t.Fatalf("after cap: %+v", g)
	}

	settled := make(chan struct{}, 1)
	s.Subscribe(func(e any) {
		if _, ok := e.(AgentSettledEvent); ok {
			select {
			case settled <- struct{}{}:
			default:
			}
		}
	})
	if err := s.ResumeGoal(context.Background()); err != nil {
		t.Fatalf("ResumeGoal: %v", err)
	}
	<-settled
	s.Flush()

	g = s.Goal()
	if g.Status != GoalCompleted {
		t.Fatalf("after resume: %+v", g)
	}
	if g.MaxCycles <= 1 {
		t.Fatalf("expected MaxCycles to extend past 1, got %d", g.MaxCycles)
	}
}

func TestGoalStallAutoPauses(t *testing.T) {
	p := fake.New(
		fake.Text("talking 0"),
		fake.Text(`{"verdict":"continue","reason":"run tools","nextStep":"run glob"}`),
		fake.Text("talking 1 without tools"),
		fake.Text(`{"verdict":"continue","reason":"still no tools","nextStep":"run glob"}`),
		fake.Text("talking 2 without tools"),
	)
	s := openGoalSession(t, Options{
		Provider:  p,
		NoSession: true,
		Settings:  &Settings{Goal: GoalSettings{MaxStalledCycles: 2}},
		Goal:      "run checks",
	})
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	s.Flush() // drain the first run's AgentSettledEvent before subscribing
	g := s.Goal()
	if g.Status != GoalPaused || !strings.Contains(g.Reason, "no observable progress") {
		t.Fatalf("expected stall auto-pause, got %+v", g)
	}
}

func TestGoalAbortPauses(t *testing.T) {
	started := make(chan struct{})
	p := fake.New(func(ctx context.Context, _ agent.Request, b *ai.Builder) {
		close(started)
		<-ctx.Done()
	})
	s := openGoalSession(t, Options{
		Provider:  p,
		NoSession: true,
		Goal:      "long task",
	})
	settled := make(chan struct{}, 1)
	s.Subscribe(func(e any) {
		if _, ok := e.(AgentSettledEvent); ok {
			select {
			case settled <- struct{}{}:
			default:
			}
		}
	})
	if err := s.Submit(context.Background(), "start", ""); err != nil {
		t.Fatal(err)
	}
	<-started
	s.Abort()
	<-settled
	s.Flush()

	g := s.Goal()
	if g.Status != GoalPaused || !strings.Contains(g.Reason, "aborted") {
		t.Fatalf("expected paused after abort, got %+v", g)
	}
}

func TestGoalRunLimitPauses(t *testing.T) {
	p := fake.New(
		fake.ToolCalls("", fake.Call{ID: "c1", Name: "glob", Args: map[string]any{"pattern": "*"}}),
		fake.Text("partial answer on last turn"),
	)
	s := openGoalSession(t, Options{
		Provider:  p,
		NoSession: true,
		Limits:    RunLimits{MaxTurns: 1},
		Goal:      "big refactor",
	})
	if err := s.Prompt(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	g := s.Goal()
	if g.Status != GoalPaused || !strings.Contains(g.Reason, "turn limit") {
		t.Fatalf("expected paused at turn limit, got %+v", g)
	}
}

func TestGoalPersistenceAcrossResume(t *testing.T) {
	cwd, home := t.TempDir(), t.TempDir()
	p := fake.New(
		fake.Text("blocked for now"),
		fake.Text(`{"verdict":"blocked","reason":"need database password"}`),
	)
	s, err := Open(Options{Cwd: cwd, Home: home, Settings: &Settings{}, Provider: p})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetGoal("run migration", GoalOptions{MaxCycles: 7}); err != nil {
		t.Fatal(err)
	}
	if err := s.Prompt(context.Background(), "migrate"); err != nil {
		t.Fatal(err)
	}
	path := s.Path()
	s.Close()

	s2, err := Open(Options{Cwd: cwd, Home: home, Settings: &Settings{}, Provider: fake.New(), Resume: path})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	g := s2.Goal()
	if g.Objective != "run migration" || g.Status != GoalBlocked || g.MaxCycles != 7 || !strings.Contains(g.Reason, "database password") {
		t.Fatalf("resumed goal = %+v", g)
	}
}

func TestGoalVerdictRetryOnMalformedJSON(t *testing.T) {
	p := fake.New(
		fake.Text("all done"),
		fake.Text("I think it looks good!"),
		fake.Text("```json\n{\"verdict\":\"complete\",\"reason\":\"verified on retry\"}\n```"),
	)
	s := openGoalSession(t, Options{
		Provider:  p,
		NoSession: true,
		Goal:      "answer question",
	})
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	s.Flush() // drain the first run's AgentSettledEvent before subscribing
	g := s.Goal()
	if g.Status != GoalCompleted || g.Reason != "verified on retry" {
		t.Fatalf("expected complete after JSON retry, got %+v", g)
	}
}

func TestParseGoalCommand(t *testing.T) {
	cases := []struct {
		arg        string
		wantAction string
		wantObj    string
		wantMax    int
		wantErr    bool
	}{
		{"", "status", "", 0, false},
		{"status", "status", "", 0, false},
		{"STATUS", "status", "", 0, false},
		{"status page needs dark mode", "set", "status page needs dark mode", 0, false},
		{"pause", "pause", "", 0, false},
		{"RESUME", "resume", "", 0, false},
		{"clear", "clear", "", 0, false},
		{"pause the worker and fix tests", "set", "pause the worker and fix tests", 0, false},
		{"--max-cycles 10 fix lint", "set", "fix lint", 10, false},
		{"--max-cycles=5 ship it", "set", "ship it", 5, false},
		{"--max-cycles 0 bad", "", "", 0, true},
		{"--max-cycles 5", "", "", 0, true},
	}
	for _, tc := range cases {
		act, obj, opts, err := ParseGoalCommand(tc.arg)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseGoalCommand(%q): err=%v wantErr=%v", tc.arg, err, tc.wantErr)
			continue
		}
		if err == nil && (act != tc.wantAction || obj != tc.wantObj || opts.MaxCycles != tc.wantMax) {
			t.Errorf("ParseGoalCommand(%q) = (%q, %q, %d), want (%q, %q, %d)",
				tc.arg, act, obj, opts.MaxCycles, tc.wantAction, tc.wantObj, tc.wantMax)
		}
	}
}

func TestGoalReviewIncludesEditPatchAndWriteContent(t *testing.T) {
	cwd := t.TempDir()
	var reviewPrompt string
	p := fake.New(
		fake.ToolCalls("", fake.Call{
			ID: "w1", Name: "write",
			Args: map[string]any{"path": "hello.txt", "content": "alpha\nbeta\n"},
		}),
		fake.ToolCalls("", fake.Call{
			ID: "e1", Name: "edit",
			Args: map[string]any{
				"path":  "hello.txt",
				"edits": []any{map[string]any{"oldText": "beta", "newText": "gamma"}},
			},
		}),
		fake.Text("Created and updated hello.txt."),
		func(_ context.Context, req agent.Request, b *ai.Builder) {
			reviewPrompt = agent.MessageText(req.Messages[0])
			b.Text(`{"verdict":"complete","reason":"verified write and edit patch"}`)
			b.Done(agent.StopStop)
		},
	)
	s := openGoalSession(t, Options{
		Cwd:       cwd,
		Provider:  p,
		NoSession: true,
		Goal:      "Create hello.txt and change beta to gamma",
	})
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if s.Goal().Status != GoalCompleted {
		t.Fatalf("status = %q, want completed", s.Goal().Status)
	}
	for _, want := range []string{"written content:", "alpha", "patch:", "-beta", "+gamma"} {
		if !strings.Contains(reviewPrompt, want) {
			t.Errorf("reviewer prompt missing %q:\n%s", want, reviewPrompt)
		}
	}
}

func TestGoalDistinctEditsDoNotFalseStall(t *testing.T) {
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "counter.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	editStep := func(id, oldText, newText string) fake.Script {
		return fake.ToolCalls("", fake.Call{
			ID: id, Name: "edit",
			Args: map[string]any{
				"path":  "counter.txt",
				"edits": []any{map[string]any{"oldText": oldText, "newText": newText}},
			},
		})
	}
	p := fake.New(
		editStep("e1", "v1", "v2"),
		fake.Text("bumped to v2"),
		fake.Text(`{"verdict":"continue","reason":"need v3","nextStep":"bump to v3"}`),
		editStep("e2", "v2", "v3"),
		fake.Text("bumped to v3"),
		fake.Text(`{"verdict":"continue","reason":"need v4","nextStep":"bump to v4"}`),
		editStep("e3", "v3", "v4"),
		fake.Text("bumped to v4"),
		fake.Text(`{"verdict":"complete","reason":"reached v4"}`),
	)
	s := openGoalSession(t, Options{
		Cwd:       cwd,
		Provider:  p,
		NoSession: true,
		Settings:  &Settings{Goal: GoalSettings{MaxStalledCycles: 2}},
		Goal:      "Bump counter.txt from v1 to v4",
	})
	if err := s.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if g := s.Goal(); g.Status != GoalCompleted || g.Cycles != 2 {
		t.Fatalf("expected completion without false stall, got %+v", g)
	}
}

func TestGoalPauseDuringReviewNotOverwritten(t *testing.T) {
	reviewStarted := make(chan struct{})
	releaseReview := make(chan struct{})
	p := fake.New(
		fake.Text("done"),
		func(_ context.Context, _ agent.Request, b *ai.Builder) {
			close(reviewStarted)
			<-releaseReview
			b.Text(`{"verdict":"complete","reason":"looks done"}`)
			b.Done(agent.StopStop)
		},
	)
	s := openGoalSession(t, Options{
		Provider:  p,
		NoSession: true,
		Goal:      "task",
	})
	done := make(chan error, 1)
	go func() {
		done <- s.Prompt(context.Background(), "go")
	}()
	<-reviewStarted
	if _, err := s.PauseGoal("user paused during review"); err != nil {
		t.Fatalf("PauseGoal: %v", err)
	}
	close(releaseReview)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	g := s.Goal()
	if g.Status != GoalPaused || g.Reason != "user paused during review" {
		t.Fatalf("paused state was overwritten by review verdict: %+v", g)
	}
}

func TestGoalClearDuringReviewDoesNotContinue(t *testing.T) {
	reviewStarted := make(chan struct{})
	releaseReview := make(chan struct{})
	continued := false
	p := fake.New(
		fake.Text("step 1"),
		func(_ context.Context, _ agent.Request, b *ai.Builder) {
			close(reviewStarted)
			<-releaseReview
			b.Text(`{"verdict":"continue","reason":"more work","nextStep":"do step 2"}`)
			b.Done(agent.StopStop)
		},
		func(_ context.Context, _ agent.Request, b *ai.Builder) {
			continued = true
			b.Text("unexpected continuation")
			b.Done(agent.StopStop)
		},
	)
	s := openGoalSession(t, Options{
		Provider:  p,
		NoSession: true,
		Goal:      "task",
	})
	done := make(chan error, 1)
	go func() {
		done <- s.Prompt(context.Background(), "go")
	}()
	<-reviewStarted
	if _, err := s.ClearGoal(); err != nil {
		t.Fatalf("ClearGoal: %v", err)
	}
	close(releaseReview)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s.Goal().Exists() {
		t.Fatalf("cleared goal was revived: %+v", s.Goal())
	}
	if continued {
		t.Fatal("continuation ran after goal was cleared during review")
	}
}

func TestGoalPauseDuringCompactionSkipsContinuation(t *testing.T) {
	compactStarted := make(chan struct{})
	releaseCompact := make(chan struct{})
	continued := false
	validSummary := "## Goal\nFinish the task.\n\n## Constraints & Preferences\nKeep tests green.\n\n## Progress\nInitial exploration completed with question-0 through question-14.\n\n## Key Decisions\nNone yet.\n\n## Next Steps\nContinue carefully.\n\n## Critical Context\nWorking directory ready."
	p := fake.New(
		// Agent turn 1
		fake.Text("step 1 done"),
		// Reviewer returns continue -> triggers auto-compaction because of seeded history
		fake.Text(`{"verdict":"continue","reason":"need step 2","nextStep":"run step 2"}`),
		// Compaction summarizer blocks so we can pause mid-compaction
		func(_ context.Context, _ agent.Request, b *ai.Builder) {
			close(compactStarted)
			<-releaseCompact
			b.Text(validSummary)
			b.Done(agent.StopStop)
		},
		// Must NOT be called if pause during compaction stops the continuation
		func(_ context.Context, _ agent.Request, b *ai.Builder) {
			continued = true
			b.Text("unexpected continuation after pause")
			b.Done(agent.StopStop)
		},
	)
	s := openGoalSession(t, Options{
		Provider:  p,
		NoSession: true,
		Settings: &Settings{
			DefaultProvider: "fake",
			DefaultModel:    "fake",
			Providers: map[string]ProviderConfig{
				"fake": {ContextWindow: 32_000, Models: []string{"fake"}},
			},
		},
		Goal: "finish long task",
	})
	// Seed enough history to cross the auto-compaction threshold for the 32k window.
	var history []agent.Message
	for i := 0; i < 15; i++ {
		a := agent.NewAssistantMessage("fake")
		a.Content = []agent.Content{&agent.TextContent{Text: strings.Repeat("y", 4000)}}
		history = append(history, agent.NewUserText(fmt.Sprintf("question-%d-", i)+strings.Repeat("x", 4000)), a)
	}
	s.Harness.ReplaceMessages(history)

	done := make(chan error, 1)
	go func() {
		done <- s.Prompt(context.Background(), "go")
	}()
	<-compactStarted
	if _, err := s.PauseGoal("paused during compaction"); err != nil {
		t.Fatalf("PauseGoal: %v", err)
	}
	close(releaseCompact)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if continued {
		t.Fatal("continuation prompt was sent even though goal was paused during compaction")
	}
	if g := s.Goal(); g.Status != GoalPaused || g.Reason != "paused during compaction" {
		t.Fatalf("unexpected goal state: %+v", g)
	}
	for _, m := range s.Harness.Messages() {
		if u, ok := m.(*agent.UserMessage); ok && strings.Contains(u.Content.String(), "[Goal review") {
			t.Fatalf("stale continuation message entered transcript: %q", u.Content.String())
		}
	}
}

func TestGoalPersistenceOrderMatchesMemoryUnderConcurrentPauseClear(t *testing.T) {
	for i := 0; i < 10; i++ {
		cwd, home := t.TempDir(), t.TempDir()
		reviewReady := make(chan struct{})
		p := fake.New(
			fake.Text("done"),
			func(_ context.Context, _ agent.Request, b *ai.Builder) {
				close(reviewReady)
				b.Text(`{"verdict":"complete","reason":"verified"}`)
				b.Done(agent.StopStop)
			},
		)
		s, err := Open(Options{Cwd: cwd, Home: home, Settings: &Settings{}, Provider: p, Goal: "finish task"})
		if err != nil {
			t.Fatal(err)
		}
		var lastEvent GoalState
		var evMu sync.Mutex
		s.Subscribe(func(e any) {
			if gc, ok := e.(GoalChangedEvent); ok {
				evMu.Lock()
				lastEvent = gc.State
				evMu.Unlock()
			}
		})
		done := make(chan error, 1)
		go func() {
			done <- s.Prompt(context.Background(), "go")
		}()
		<-reviewReady
		if i%2 == 0 {
			_, _ = s.PauseGoal("concurrent pause")
		} else {
			_, _ = s.ClearGoal()
		}
		if err := <-done; err != nil {
			s.Close()
			t.Fatal(err)
		}
		s.Flush()
		mem := s.Goal()
		path := s.Path()
		s.Close()

		evMu.Lock()
		ev := lastEvent
		evMu.Unlock()
		if ev != mem {
			t.Fatalf("iter %d: last emitted GoalChangedEvent %+v != memory %+v", i, ev, mem)
		}

		s2, err := Open(Options{Cwd: cwd, Home: home, Settings: &Settings{}, Provider: fake.New(), Resume: path})
		if err != nil {
			t.Fatal(err)
		}
		replayed := s2.Goal()
		s2.Close()
		if replayed != mem {
			t.Fatalf("iter %d: replayed session file goal %+v != memory %+v", i, replayed, mem)
		}
	}
}

func TestGoalZeroGenerationNeverPausesNewGoal(t *testing.T) {
	s := openGoalSession(t, Options{
		Provider:  fake.New(fake.Text("hello")),
		NoSession: true,
	})
	if _, err := s.SetGoal("keep running", GoalOptions{}); err != nil {
		t.Fatal(err)
	}
	if s.pauseGoalIfGen(0, "stale run abort") {
		t.Fatal("pauseGoalIfGen(0, ...) must be a no-op and never pause an active goal")
	}
	if g := s.Goal(); !g.Active() {
		t.Fatalf("goal was paused by generation 0: %+v", g)
	}

	// Also verify an ordinary run whose parent context is cancelled right after
	// settling never pauses a goal set immediately afterwards.
	s2 := openGoalSession(t, Options{
		Provider:  fake.New(fake.Text("plain reply")),
		NoSession: true,
	})
	ctx, cancel := context.WithCancel(context.Background())
	if err := s2.Prompt(ctx, "plain prompt"); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := s2.SetGoal("new goal after plain run", GoalOptions{}); err != nil {
		t.Fatal(err)
	}
	if g := s2.Goal(); !g.Active() {
		t.Fatalf("new goal not active: %+v", g)
	}
}

func TestGoalReviewUsesVMCloneDiffNotHost(t *testing.T) {
	realDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(realDir, "app.txt"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "host_only.txt"), []byte("host-before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := newWorkspace(realDir, nil, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(w.dir) })

	// Modify app.txt in the VM clone (simulating unsynced mid-run VM edits),
	// and modify host_only.txt on the host (simulating unrelated host changes).
	if err := os.WriteFile(filepath.Join(w.clone, "app.txt"), []byte("vm-clone-change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "host_only.txt"), []byte("unrelated-host-change\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := openGoalSession(t, Options{
		Cwd:       realDir,
		Provider:  fake.New(),
		NoSession: true,
		Goal:      "Update app.txt in VM",
	})
	s.work = w
	t.Cleanup(func() { s.work = nil })

	prompt := s.buildGoalReviewPrompt(context.Background(), s.Goal())
	if !strings.Contains(prompt, "Current VM workspace diff") {
		t.Fatalf("missing VM workspace diff section:\n%s", prompt)
	}
	if !strings.Contains(prompt, "+vm-clone-change") {
		t.Fatalf("VM clone edit missing from review prompt:\n%s", prompt)
	}
	if strings.Contains(prompt, "unrelated-host-change") {
		t.Fatalf("unrelated host edit leaked into VM review prompt:\n%s", prompt)
	}

	// Cancelled context aborts cloneDiff and reviewGoal immediately.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := w.cloneDiff(cancelledCtx, 4000); got.Patch != "" || got.Truncated || len(got.Unreadable) != 0 {
		t.Fatalf("cloneDiff with cancelled context = %+v, want empty", got)
	}
	if _, err := s.reviewGoal(cancelledCtx, s.Goal()); err == nil {
		t.Fatal("reviewGoal with cancelled context succeeded, want error")
	}

	// Truncation is surfaced explicitly instead of silently cutting off changes.
	if got := w.cloneDiff(context.Background(), 20); !got.Truncated {
		t.Fatalf("cloneDiff with small cap did not mark Truncated: %+v", got)
	}

	// Unreadable files/directories in the VM clone are surfaced in the review
	// prompt so the reviewer never mistakes missing evidence for completeness.
	if os.Geteuid() != 0 {
		secretPath := filepath.Join(w.clone, "unreadable.txt")
		if err := os.WriteFile(secretPath, []byte("changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(secretPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(secretPath, 0o644) })

		unreadableDir := filepath.Join(w.clone, "locked_dir")
		if err := os.Mkdir(unreadableDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unreadableDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadableDir, 0o700) })

		p2 := s.buildGoalReviewPrompt(context.Background(), s.Goal())
		if !strings.Contains(p2, "could not be walked or read") {
			t.Fatalf("review prompt omitted unreadable warning:\n%s", p2)
		}
		if !strings.Contains(p2, "unreadable.txt") || !strings.Contains(p2, "locked_dir") {
			t.Fatalf("review prompt omitted unreadable paths:\n%s", p2)
		}
	}
}

func TestGoalLateAbortBeforeSettlePausesGoal(t *testing.T) {
	// Verify that endRunIfIdle with deferAbortForGoal=true refuses to settle
	// when ctx is cancelled or timed out, without consuming the budget report,
	// allowing the caller to pause the goal before RunLimitReachedEvent and
	// AgentSettledEvent are emitted.
	s := openGoalSession(t, Options{
		Provider:  fake.New(fake.Text("hi")),
		NoSession: true,
		Limits:    RunLimits{Timeout: 1},
		Goal:      "active task",
	})
	var sawLimit, sawSettled bool
	s.Subscribe(func(e any) {
		switch e.(type) {
		case RunLimitReachedEvent:
			sawLimit = true
		case AgentSettledEvent:
			sawSettled = true
		}
	})
	s.runMu.Lock()
	runCtx := s.startRunLocked(context.Background())
	s.runMu.Unlock()
	<-runCtx.Done() // wait for the 1ns run timeout to expire

	if s.endRunIfIdle(runCtx, false, true) {
		t.Fatal("endRunIfIdle settled a timed-out run instead of deferring for goal pause")
	}
	s.Flush()
	if sawLimit || sawSettled {
		t.Fatalf("deferred endRunIfIdle emitted events prematurely: limit=%v settled=%v", sawLimit, sawSettled)
	}
	_, gen := s.goalSnapshot()
	if !s.pauseGoalIfGen(gen, "paused: reached "+s.budget.Load().limitReason(runCtx)) {
		t.Fatal("pauseGoalIfGen did not pause the active goal")
	}
	if !s.endRunIfIdle(runCtx, true, false) {
		t.Fatal("forced endRunIfIdle failed to settle")
	}
	s.Flush()
	if !sawLimit || !sawSettled {
		t.Fatalf("forced endRunIfIdle did not emit limit/settled: limit=%v settled=%v", sawLimit, sawSettled)
	}
	if g := s.Goal(); g.Status != GoalPaused || !strings.Contains(g.Reason, "time limit") {
		t.Fatalf("goal after timeout settle = %+v", g)
	}

	// Simulate Abort() acquiring runMu before endRunIfIdle while runCancel()
	// has not executed yet (s.runAborted == true, ctx.Err() == nil):
	// endRunIfIdle must still refuse to settle and cancel ctx so the caller
	// pauses the active goal.
	s2 := openGoalSession(t, Options{
		Provider:  fake.New(fake.Text("hi")),
		NoSession: true,
		Goal:      "abort race task",
	})
	s2.runMu.Lock()
	runCtx2 := s2.startRunLocked(context.Background())
	s2.runAborted = true
	s2.runMu.Unlock()

	if s2.endRunIfIdle(runCtx2, false, true) {
		t.Fatal("endRunIfIdle settled despite runAborted being set under runMu")
	}
	if runCtx2.Err() == nil {
		t.Fatal("endRunIfIdle did not propagate runAborted cancellation to runCtx")
	}
	_, gen2 := s2.goalSnapshot()
	if !s2.pauseGoalIfGen(gen2, "paused: run aborted") {
		t.Fatal("pauseGoalIfGen did not pause goal after deferred abort")
	}
	if !s2.endRunIfIdle(runCtx2, true, false) {
		t.Fatal("forced endRunIfIdle failed after deferred abort")
	}
	if g := s2.Goal(); g.Status != GoalPaused {
		t.Fatalf("goal status after deferred abort = %+v", g)
	}

	// Abort while a long Timeout is still armed must disarm the timer cleanly
	// without deadlocking when endRunIfIdle runs afterward.
	s3 := openGoalSession(t, Options{
		Provider:  fake.New(fake.Text("hi")),
		NoSession: true,
		Limits:    RunLimits{Timeout: 10 * time.Minute},
		Goal:      "abort with timeout armed",
	})
	s3.runMu.Lock()
	runCtx3 := s3.startRunLocked(context.Background())
	s3.runMu.Unlock()
	s3.Abort()
	if s3.endRunIfIdle(runCtx3, false, true) {
		t.Fatal("endRunIfIdle settled after Abort")
	}
	if !s3.endRunIfIdle(runCtx3, true, false) {
		t.Fatal("forced endRunIfIdle failed after Abort with armed timeout")
	}

	// Forced cleanup (force=true, deferAbortForGoal=true) must ALSO honor
	// runAborted set under runMu before runCancel() executes, so deferred
	// cleanup pauses the goal before settling.
	s4 := openGoalSession(t, Options{
		Provider:  fake.New(fake.Text("hi")),
		NoSession: true,
		Goal:      "forced cleanup abort race",
	})
	s4.runMu.Lock()
	runCtx4 := s4.startRunLocked(context.Background())
	s4.runAborted = true
	s4.runMu.Unlock()

	if !s4.isRunAborted(runCtx4) {
		t.Fatal("isRunAborted missed runAborted flag before runCancel executed")
	}
	if s4.endRunIfIdle(runCtx4, true, true) {
		t.Fatal("forced endRunIfIdle with deferAbortForGoal=true settled without pausing goal")
	}
	if runCtx4.Err() == nil {
		t.Fatal("forced endRunIfIdle did not cancel runCtx for runAborted")
	}
	_, gen4 := s4.goalSnapshot()
	if !s4.pauseGoalIfGen(gen4, "paused: run aborted") {
		t.Fatal("pauseGoalIfGen did not pause goal during forced cleanup")
	}
	if !s4.endRunIfIdle(runCtx4, true, false) {
		t.Fatal("forced endRunIfIdle failed after pausing goal")
	}
	if g := s4.Goal(); g.Status != GoalPaused || g.Reason != "paused: run aborted" {
		t.Fatalf("goal after forced cleanup abort = %+v", g)
	}

	// End-to-end deferred cleanup inside Session.run when Abort() has set
	// runAborted under runMu but has not executed runCancel() yet.
	var s5 *Session
	s5 = openGoalSession(t, Options{
		Provider: fake.New(func(_ context.Context, _ agent.Request, b *ai.Builder) {
			// Simulate Abort() setting runAborted just before runCancel() runs.
			s5.runMu.Lock()
			s5.runAborted = true
			s5.runMu.Unlock()
			b.Text("partial")
			b.Done(agent.StopStop)
		}),
		NoSession: true,
		Goal:      "e2e deferred abort cleanup",
	})
	var evOrder []string
	s5.Subscribe(func(e any) {
		switch ev := e.(type) {
		case GoalChangedEvent:
			if ev.State.Status == GoalPaused {
				evOrder = append(evOrder, "goal_paused")
			}
		case AgentSettledEvent:
			evOrder = append(evOrder, "agent_settled")
		}
	})
	if err := s5.Prompt(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	s5.Flush()
	if g := s5.Goal(); g.Status != GoalPaused || g.Reason != "paused: run aborted" {
		t.Fatalf("e2e goal after runAborted-before-runCancel = %+v", g)
	}
	if len(evOrder) != 2 || evOrder[0] != "goal_paused" || evOrder[1] != "agent_settled" {
		t.Fatalf("event order = %v, want [goal_paused agent_settled]", evOrder)
	}
}

func TestGoalPromptHandoffSynchronizedWithPauseClear(t *testing.T) {
	// If PauseGoal or ClearGoal runs before promptForGoal acquires goalOpMu,
	// promptForGoal must not inject or persist any message.
	s := openGoalSession(t, Options{
		Provider:  fake.New(fake.Text("should not run")),
		NoSession: true,
	})
	started, err := s.stepGoal(goalEvStart{objective: "task", maxCycles: 5})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PauseGoal("paused first"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.promptForGoal(context.Background(), goalEvBeginInitialPrompt{gen: started.gen}, "[Goal review] stale"); ok {
		t.Fatal("promptForGoal sent a prompt after PauseGoal")
	}
	if len(s.Harness.Messages()) != 0 {
		t.Fatalf("unexpected messages after refused handoff: %d", len(s.Harness.Messages()))
	}

	// If promptForGoal wins goalOpMu, it releases goalOpMu before the provider
	// stream blocks so PauseGoal does not deadlock while the turn is running.
	providerEntered := make(chan struct{})
	releaseProvider := make(chan struct{})
	s2 := openGoalSession(t, Options{
		Provider: fake.New(func(_ context.Context, _ agent.Request, b *ai.Builder) {
			close(providerEntered)
			<-releaseProvider
			b.Text("turn reply")
			b.Done(agent.StopStop)
		}),
		NoSession: true,
	})
	started2, err := s2.stepGoal(goalEvStart{objective: "task 2", maxCycles: 5})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() {
		_, ok := s2.promptForGoal(context.Background(), goalEvBeginInitialPrompt{gen: started2.gen}, "start task 2")
		done <- ok
	}()
	<-providerEntered
	if _, err := s2.PauseGoal("paused mid-turn"); err != nil {
		t.Fatalf("PauseGoal blocked or failed mid-turn: %v", err)
	}
	close(releaseProvider)
	if !<-done {
		t.Fatal("promptForGoal returned false after winning handoff")
	}
	if g := s2.Goal(); g.Status != GoalPaused {
		t.Fatalf("goal status = %q, want paused", g.Status)
	}
}
