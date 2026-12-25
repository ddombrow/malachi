package coding

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ddombrow/malachi/ai/fake"
)

// holdChange claims the session for a setter, as a setter does while it
// changes the session, and returns the release. It sets the runMu-guarded
// flag directly, so the check does not depend on how a builder names its
// helpers.
func holdChange(s *Session) func() {
	s.runMu.Lock()
	s.changing = true
	s.runMu.Unlock()
	return func() {
		s.runMu.Lock()
		s.changing = false
		s.runMu.Unlock()
	}
}

// requireReleased fails if a setter left the claim set.
func requireReleased(t *testing.T, s *Session, what string) {
	t.Helper()
	s.runMu.Lock()
	changing := s.changing
	s.runMu.Unlock()
	if changing {
		t.Fatalf("%s left the setter claim held", what)
	}
}

// Criterion 1: while a setter holds the claim on an idle session, no run and
// no compaction starts, whatever the streaming behaviour.
func TestRunAndCompactionRefusedWhileSetterChanges(t *testing.T) {
	p := fake.New(fake.Text("should not run"))
	s := openRunSession(t, p)
	s.Harness.ReplaceMessages(longConversation(15))
	release := holdChange(s)
	defer release()

	ctx := context.Background()
	if err := s.Submit(ctx, "hi", ""); !errors.Is(err, ErrBusy) {
		t.Errorf("Submit: %v, want ErrBusy", err)
	}
	if err := s.Submit(ctx, "hi", BehaviorSteer); !errors.Is(err, ErrBusy) {
		t.Errorf("Submit steer: %v, want ErrBusy", err)
	}
	if err := s.Submit(ctx, "hi", BehaviorFollowUp); !errors.Is(err, ErrBusy) {
		t.Errorf("Submit follow-up: %v, want ErrBusy", err)
	}
	if err := s.Prompt(ctx, "hi"); !errors.Is(err, ErrBusy) {
		t.Errorf("Prompt: %v, want ErrBusy", err)
	}
	if _, err := s.Compact(ctx, ""); !errors.Is(err, ErrBusy) {
		t.Errorf("Compact: %v, want ErrBusy", err)
	}
	if st := s.State(); st.Running || st.Compacting || st.HeldPrompt != "" {
		t.Errorf("state while a setter changes: %+v", st)
	}
	if n := p.Calls(); n != 0 {
		t.Errorf("the provider was called %d times", n)
	}
}

// Criterion 2: while the claim is held, the other setters refuse without
// changing anything; an invalid code mode is still a validation error.
func TestSettersRefusedWhileSetterChanges(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "test") // so SetModel gets as far as its claim
	s := openRunSession(t, fake.New())
	planBefore, codeBefore, modelBefore := s.PlanMode(), s.CodeMode().Mode, s.Model()
	release := holdChange(s)
	defer release()

	if err := s.SetPlanMode(true); !errors.Is(err, ErrBusy) {
		t.Errorf("SetPlanMode: %v, want ErrBusy", err)
	}
	if err := s.SetCodeMode(CodeModeOn); !errors.Is(err, ErrBusy) {
		t.Errorf("SetCodeMode: %v, want ErrBusy", err)
	}
	if _, err := s.CycleCodeMode(); !errors.Is(err, ErrBusy) {
		t.Errorf("CycleCodeMode: %v, want ErrBusy", err)
	}
	if err := s.SetModel("glm-5.2"); !errors.Is(err, ErrBusy) {
		t.Errorf("SetModel: %v, want ErrBusy", err)
	}
	if err := s.SetQuestions(true); !errors.Is(err, ErrBusy) || s.Questions() {
		t.Errorf("SetQuestions: %v, want ErrBusy and no change", err)
	}
	if _, err := s.Reopen(""); !errors.Is(err, ErrBusy) {
		t.Errorf("Reopen: %v, want ErrBusy", err)
	}
	if err := s.SetCodeMode("invalid"); err == nil || errors.Is(err, ErrBusy) {
		t.Errorf("SetCodeMode(invalid) while changing: %v, want a validation error", err)
	}
	if s.PlanMode() != planBefore || s.CodeMode().Mode != codeBefore || s.Model() != modelBefore {
		t.Errorf("a refused setter changed the session: plan %v code %q model %q",
			s.PlanMode(), s.CodeMode().Mode, s.Model())
	}
}

// Criterion 3: while a run or a compaction is in progress, the setters refuse
// and leave plan mode, code mode and model as they were.
func TestSettersRefusedWhileRunOrCompactionActive(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "")
	checkRefused := func(what string, s *Session) {
		t.Helper()
		plan, code, model := s.PlanMode(), s.CodeMode().Mode, s.Model()
		if err := s.SetPlanMode(true); !errors.Is(err, ErrBusy) {
			t.Errorf("%s: SetPlanMode: %v, want ErrBusy", what, err)
		}
		if err := s.SetCodeMode(CodeModeExplore); !errors.Is(err, ErrBusy) {
			t.Errorf("%s: SetCodeMode: %v, want ErrBusy", what, err)
		}
		if _, err := s.CycleCodeMode(); !errors.Is(err, ErrBusy) {
			t.Errorf("%s: CycleCodeMode: %v, want ErrBusy", what, err)
		}
		if err := s.SetModel("glm-5.2"); !errors.Is(err, ErrBusy) {
			t.Errorf("%s: SetModel: %v, want ErrBusy", what, err)
		}
		if err := s.SetQuestions(true); !errors.Is(err, ErrBusy) || s.Questions() {
			t.Errorf("%s: SetQuestions: %v, want ErrBusy and no change", what, err)
		}
		if _, err := s.Reopen(""); !errors.Is(err, ErrBusy) {
			t.Errorf("%s: Reopen: %v, want ErrBusy", what, err)
		}
		if s.PlanMode() != plan || s.CodeMode().Mode != code || s.Model() != model {
			t.Errorf("%s: a refused setter changed the session", what)
		}
	}

	// During a run.
	release := make(chan struct{})
	s := openRunSession(t, fake.New(blockingReply(release, "done")))
	ev := watch(t, s)
	if err := s.Submit(context.Background(), "go", ""); err != nil {
		t.Fatal(err)
	}
	checkRefused("during a run", s)
	close(release)
	ev.settled()

	// During a compaction.
	release2 := make(chan struct{})
	s2 := openRunSession(t, fake.New(blockingReply(release2, goodSummary)))
	s2.Harness.ReplaceMessages(longConversation(15))
	ev2 := watch(t, s2)
	done := make(chan error, 1)
	go func() { _, err := s2.Compact(context.Background(), ""); done <- err }()
	ev2.next("compaction_start", func(v any) bool { _, ok := v.(CompactionStartEvent); return ok })
	checkRefused("during a compaction", s2)
	close(release2)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Criterion 4: the claim is released on success and on failure, so a later
// run or setter is not refused.
func TestSetterClaimReleasedOnSuccessAndFailure(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	p := fake.New(fake.Text("a"), fake.Text("b"), fake.Text("c"), fake.Text("d"), fake.Text("e"))
	s := openRunSession(t, p)
	ctx := context.Background()

	// A no-op: plan mode is already off.
	if err := s.SetPlanMode(false); err != nil {
		t.Fatalf("no-op SetPlanMode: %v", err)
	}
	requireReleased(t, s, "a no-op SetPlanMode")
	if err := s.Prompt(ctx, "one"); err != nil {
		t.Fatalf("Prompt after no-op SetPlanMode: %v", err)
	}
	if err := s.SetPlanMode(true); err != nil {
		t.Fatalf("SetPlanMode(true): %v", err)
	}
	requireReleased(t, s, "SetPlanMode(true)")
	if err := s.Prompt(ctx, "two"); err != nil {
		t.Fatalf("Prompt after SetPlanMode(true): %v", err)
	}
	if _, err := s.CycleCodeMode(); err != nil {
		t.Fatalf("CycleCodeMode: %v", err)
	}
	requireReleased(t, s, "CycleCodeMode")
	if err := s.Prompt(ctx, "three"); err != nil {
		t.Fatalf("Prompt after CycleCodeMode: %v", err)
	}
	if err := s.SetCodeMode(CodeModeOff); err != nil {
		t.Fatalf("SetCodeMode: %v", err)
	}
	requireReleased(t, s, "SetCodeMode")
	for range 2 { // the second changes nothing
		if err := s.SetQuestions(true); err != nil {
			t.Fatalf("SetQuestions: %v", err)
		}
		requireReleased(t, s, "SetQuestions")
	}
	if err := s.Prompt(ctx, "four"); err != nil {
		t.Fatalf("Prompt after SetCodeMode: %v", err)
	}

	// A model switch that fails for want of a key.
	if err := s.SetModel("openai/gpt-5.1"); err == nil {
		t.Fatal("SetModel without a key succeeded")
	}
	requireReleased(t, s, "a failing SetModel")
	if err := s.SetCodeMode(CodeModeOn); err != nil {
		t.Fatalf("setter after failing SetModel: %v", err)
	}

	// A reopen that fails on a bad resume id leaves the session usable.
	if _, err := s.Reopen("no-such-session-id"); err == nil {
		t.Fatal("Reopen with a bad resume id succeeded")
	}
	requireReleased(t, s, "a failing Reopen")
	if err := s.SetPlanMode(true); err != nil {
		t.Fatalf("setter after failing Reopen: %v", err)
	}
	if err := s.Prompt(ctx, "five"); err != nil {
		t.Fatalf("Prompt after failing Reopen: %v", err)
	}
}

// Criterion 4, the successful model switch: the claim is released.
func TestSetModelReleasesClaimOnSuccess(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "test")
	s := openRunSession(t, fake.New(fake.Text("a")))
	if err := s.SetModel("glm-5.2"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	requireReleased(t, s, "a successful SetModel")
	if err := s.SetPlanMode(true); err != nil {
		t.Fatalf("setter after SetModel: %v", err)
	}
}

// Criterion 5: concurrent runs, compactions and setters, under the race
// detector, neither panic nor deadlock, and every request carries a tool set
// and system prompt from one consistent (plan mode, code mode) state.
func TestConcurrentSettersAndRunsSeeConsistentState(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	var scripts []fake.Script
	for range 1000 {
		scripts = append(scripts, fake.Text("ok"))
	}
	p := fake.New(scripts...)
	s := openRunSession(t, p)
	ctx := context.Background()

	var wg sync.WaitGroup
	fail := make(chan string, 1000)
	// Refusals with ErrBusy or ErrStreaming are the rule working; anything
	// else is a bug.
	unexpected := func(what string, err error) {
		if err != nil && !errors.Is(err, ErrBusy) && !errors.Is(err, ErrStreaming) {
			select {
			case fail <- what + ": " + err.Error():
			default:
			}
		}
	}
	const rounds = 200
	wg.Add(6)
	go func() {
		defer wg.Done()
		for range rounds {
			unexpected("Submit", s.Submit(ctx, "go", ""))
		}
	}()
	go func() {
		defer wg.Done()
		// Refusals return at once, so every attempt can land while a setter
		// holds the session, leaving no request to check. Keep going until
		// one run has gone through; the setters stop after their rounds.
		ran := false
		for i := 0; i < rounds || !ran; i++ {
			err := s.Prompt(ctx, "go")
			ran = ran || err == nil
			unexpected("Prompt", err)
		}
	}()
	go func() {
		defer wg.Done()
		for range rounds {
			_, _ = s.Compact(ctx, "") // refused or nothing to fold: both fine
		}
	}()
	go func() {
		defer wg.Done()
		for i := range rounds {
			unexpected("SetPlanMode", s.SetPlanMode(i%2 == 0))
		}
	}()
	go func() {
		defer wg.Done()
		for range rounds {
			_, err := s.CycleCodeMode()
			unexpected("CycleCodeMode", err)
		}
	}()
	go func() {
		defer wg.Done()
		for i := range rounds {
			unexpected("SetCodeMode", s.SetCodeMode(CodeModes()[i%len(CodeModes())]))
			// Fails for want of a key, and changes nothing.
			_ = s.SetModel("openai/gpt-5.1")
		}
	}()

	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(60 * time.Second):
		t.Fatal("deadlock: the concurrent calls did not finish")
	}
	select {
	case msg := <-fail:
		t.Fatalf("unexpected error: %s", msg)
	default:
	}

	// Let the work the calls started finish before reading the requests.
	deadline := time.Now().Add(30 * time.Second)
	for {
		st := s.State()
		if !st.Running && !st.Compacting && st.HeldPrompt == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("work did not settle: %+v", st)
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.Flush()

	runs := 0
	for i, req := range p.Requests {
		if req.System == summarizationSystem {
			continue // a compaction's own request carries no tools
		}
		runs++
		names := planNames(req)
		// Plan mode takes write and edit out of the tools and says so in the
		// prompt; the two must agree. Strict code mode offers no tool but
		// script directly, so there write and edit must be absent whatever
		// plan mode is.
		plan := planNotice(req.System)
		hasWriteEdit := slices.Contains(names, "write") || slices.Contains(names, "edit")
		if strings.Contains(req.System, strictGuidelines[0]) {
			if hasWriteEdit {
				t.Errorf("request %d: strict code mode offers write/edit directly: %v", i, names)
			}
		} else if plan == hasWriteEdit {
			t.Errorf("request %d: plan notice %v but write/edit offered %v", i, plan, hasWriteEdit)
		}
		// Code mode decides the script tool and the direct read tools:
		// off has read, grep and glob and no script; explore has script and
		// no direct read; on has read and script. Anything else is a
		// half-applied mode.
		hasScript := slices.Contains(names, "script")
		hasRead := slices.Contains(names, "read")
		switch {
		case hasScript && !hasRead:
			// explore
			if slices.Contains(names, "grep") || slices.Contains(names, "glob") {
				t.Errorf("request %d: explore mode offers grep/glob directly: %v", i, names)
			}
		case !hasScript && hasRead:
			// off
			if !slices.Contains(names, "grep") || !slices.Contains(names, "glob") {
				t.Errorf("request %d: off mode lacks grep/glob: %v", i, names)
			}
		case hasScript && hasRead:
			// on
		default:
			t.Errorf("request %d: neither read nor script offered: %v", i, names)
		}
	}
	if runs == 0 {
		t.Fatal("no run reached the provider")
	}
}
