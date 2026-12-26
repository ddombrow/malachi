package coding

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/fake"
)

// setRoom sets the context window so that the conversation is room tokens
// below the compaction threshold, or past it when room is negative.
func setRoom(t *testing.T, s *Session, room int) {
	t.Helper()
	s.estimateContext()
	window := int(s.ContextStats().EstimatedPrompt) + contextReserveTokens + room
	s.mu.Lock()
	s.provider.ContextWindow = window
	s.mu.Unlock()
	if _, _, due := s.NeedsCompaction(); due != (room < 0) {
		t.Fatalf("room %d: due is %v", room, due)
	}
}

// compactions are the compaction events received so far.
func compactions(ev *events) (out []any) {
	for {
		select {
		case v := <-ev.ch:
			switch v.(type) {
			case CompactionStartEvent, CompactionProgressEvent, CompactionEndEvent, StreamRetryEvent:
				out = append(out, v)
			}
		default:
			return out
		}
	}
}

func TestSummaryIsPreparedAheadAndPlacedWhenDue(t *testing.T) {
	var s *Session
	var ev *events
	main := []fake.Script{
		callGlob("c1"),
		func(ctx context.Context, req agent.Request, b *ai.Builder) {
			summaryDone(t, s)
			callGlob("c2")(ctx, req, b)
		},
		func(ctx context.Context, req agent.Request, b *ai.Builder) {
			if startsWithSummary(req.Messages) {
				t.Error("placed before it was needed")
			}
			if got := compactions(ev); len(got) != 0 {
				t.Errorf("reported before it was needed: %+v", got)
			}
			if s.State().Summarizing {
				t.Error("State shows a summary that is not needed")
			}
			setRoom(t, s, -2_000)
			callGlob("c3")(ctx, req, b)
		},
		fake.Text("done"),
	}
	s, p := backgroundSession(t, RunLimits{}, main, []fake.Script{fake.Text(goodSummary)})
	setRoom(t, s, 5_000)
	ev = watch(t, s)
	submit(t, s, "work")
	ev.next("compaction_start", func(v any) bool { _, ok := v.(CompactionStartEvent); return ok })
	if end := ev.compactionEnd(); end.Result == nil || !end.Background {
		t.Fatalf("end: %+v", end)
	}
	ev.settled()
	if !startsWithSummary(p.main.Requests[3].Messages) {
		t.Fatal("the turn after the threshold did not use the summary")
	}
	if n := len(p.summary.Requests); n != 1 {
		t.Fatalf("%d summaries, want 1", n)
	}
	checkResumes(t, s)
}

func TestSummaryIsNotPreparedTooEarlyOrForRunsThatWait(t *testing.T) {
	script := func() []fake.Script { return []fake.Script{callGlob("c1"), fake.Text("done")} }
	s, p := backgroundSession(t, RunLimits{}, script(), nil)
	setRoom(t, s, 200_000)
	ev := watch(t, s)
	submit(t, s, "work")
	ev.settled()
	if len(p.summary.Requests) != 0 {
		t.Error("prepared far from the threshold")
	}

	s, p = backgroundSession(t, RunLimits{}, script(), nil)
	setRoom(t, s, 5_000)
	if err := s.Prompt(context.Background(), "work"); err != nil {
		t.Fatal(err)
	}
	if len(p.summary.Requests) != 0 {
		t.Error("prepared for a run that waits for its summary")
	}
}

// A failure while preparing is silent and not repeated; the summary is
// written again once it is needed.
func TestFailedPreparationIsSilent(t *testing.T) {
	var s *Session
	var p splitProvider
	var ev *events
	again := func(id string) fake.Script {
		return func(ctx context.Context, req agent.Request, b *ai.Builder) {
			summaryDone(t, s)
			callGlob(id)(ctx, req, b)
		}
	}
	main := []fake.Script{callGlob("c1"), again("c2"), again("c3"),
		func(ctx context.Context, req agent.Request, b *ai.Builder) {
			summaryDone(t, s)
			if got := compactions(ev); len(got) != 0 {
				t.Errorf("reported: %+v", got)
			}
			if n := len(p.summary.Requests); n != 1 {
				t.Errorf("prepared %d times", n)
			}
			setRoom(t, s, -2_000)
			fake.Text("done")(ctx, req, b)
		}}
	empty := func(_ context.Context, _ agent.Request, b *ai.Builder) { b.Done(agent.StopStop) }
	s, p = backgroundSession(t, RunLimits{}, main, []fake.Script{empty, fake.Text(goodSummary)})
	setRoom(t, s, 5_000)
	ev = watch(t, s)
	submit(t, s, "work")
	if end := ev.compactionEnd(); end.Result == nil {
		t.Fatalf("end: %+v", end)
	}
	if n := len(p.summary.Requests); n != 2 {
		t.Fatalf("%d summaries tried, want 2", n)
	}
}

// Nor is a retry of the call reported.
func TestRetryWhilePreparingIsSilent(t *testing.T) {
	dies := func(_ context.Context, _ agent.Request, b *ai.Builder) {
		b.Error(agent.StopError, "HTTP 503: unavailable")
	}
	s, p := backgroundSession(t, RunLimits{}, []fake.Script{callGlob("c1"), fake.Text("done")}, []fake.Script{dies, fake.Text(goodSummary)})
	s.hooks = &runHooks{retryDelay: func(int) time.Duration { return 0 }}
	setRoom(t, s, 5_000)
	ev := watch(t, s)
	submit(t, s, "work")
	ev.settled()
	summaryDone(t, s)
	if got := compactions(ev); len(got) != 0 {
		t.Errorf("reported: %+v", got)
	}
	if n := len(p.summary.Requests); n != 2 {
		t.Fatalf("%d summary requests, want a retry", n)
	}
}

// A request rejected for its size waits for a summary being prepared, which
// is reported from then on.
func TestOverflowUsesAPreparedSummary(t *testing.T) {
	var s *Session
	reject := func(_ context.Context, _ agent.Request, b *ai.Builder) {
		summaryDone(t, s)
		b.Error(agent.StopError, contextLimitError)
	}
	s, p := backgroundSession(t, RunLimits{}, []fake.Script{callGlob("c1"), reject, fake.Text("done")}, []fake.Script{fake.Text(goodSummary)})
	setRoom(t, s, 5_000)
	ev := watch(t, s)
	submit(t, s, "work")
	ev.next("compaction_start", func(v any) bool { _, ok := v.(CompactionStartEvent); return ok })
	if end := ev.compactionEnd(); end.Result == nil || !end.Background {
		t.Fatalf("end: %+v", end)
	}
	ev.settled()
	if n := len(p.summary.Requests); n != 1 || !startsWithSummary(p.main.Requests[2].Messages) {
		t.Fatalf("%d summaries; the retried request should carry the prepared one", n)
	}
}

func TestAbortKeepsAPreparedSummaryOnlyOnceWritten(t *testing.T) {
	for _, written := range []bool{false, true} {
		summary, started, release := gate(goodSummary)
		s, _ := backgroundSession(t, RunLimits{}, []fake.Script{callGlob("c1"), fake.Text("done")}, []fake.Script{summary})
		setRoom(t, s, 5_000)
		ev := watch(t, s)
		submit(t, s, "work")
		ev.settled()
		await(t, "the summary to start", started)
		if written {
			close(release)
			summaryDone(t, s)
		}
		s.Abort()
		s.runMu.Lock()
		kept := s.summary != nil
		s.runMu.Unlock()
		if kept != written {
			t.Errorf("written %v: kept %v", written, kept)
		}
		if got := compactions(ev); len(got) != 0 {
			t.Errorf("written %v: reported %+v", written, got)
		}
	}
}

func TestSummaryStart(t *testing.T) {
	for threshold, want := range map[int]int{875_000: 815_000, 112_000: 112_000 - 112_000/3, 0: 0} {
		if got := summaryStart(threshold); got != want {
			t.Errorf("summaryStart(%d) = %d, want %d", threshold, got, want)
		}
	}
}

func tooLong(_ context.Context, _ agent.Request, b *ai.Builder) {
	b.Error(agent.StopError, "prompt is too long: 250000 tokens > 200000 maximum")
}

func TestTooLongSummaryRequestIsShortened(t *testing.T) {
	p := fake.New(tooLong, tooLong, fake.Text(goodSummary))
	s := newTestSession(t, 1_000_000, p)
	seedHistory(t, s, longTranscript(100))
	res, err := s.Summarize(context.Background(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var sizes []int
	for _, r := range p.Requests {
		sizes = append(sizes, len(agent.MessageText(r.Messages[0])))
	}
	if len(sizes) != 3 || sizes[1] >= sizes[0]*3/4 || sizes[2] >= sizes[1] {
		t.Fatalf("request sizes %v", sizes)
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "too long to summarize whole") {
		t.Fatalf("warnings: %q", res.Warnings)
	}

	p = fake.New(tooLong, tooLong, tooLong, tooLong, tooLong)
	s = newTestSession(t, 1_000_000, p)
	seedHistory(t, s, longTranscript(100))
	if _, err := s.Summarize(context.Background(), "", nil); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("error: %v", err)
	}
	if len(p.Requests) != 1+len(summaryShrinkShares) {
		t.Fatalf("%d requests", len(p.Requests))
	}
}

func TestShrinkEntries(t *testing.T) {
	big := strings.Repeat("x", 10_000)
	in := []summarizerEntry{{"user", "ask one"}, {"assistant", big}, {"tool", "ran"}, {"user", "ask two"}, {"assistant", "end"}}
	if out, cut := shrinkEntries(in, 1<<20); cut != 0 || len(out) != len(in) {
		t.Errorf("changed what fits: %d, %v", cut, out)
	}
	out, cut := shrinkEntries(in, 3_000)
	if cut != 1 || len(out) != 5 || len(out[1].text) > maxClippedEntryBytes+50 {
		t.Errorf("clipping: cut %d, %d entries", cut, len(out))
	}
	out, cut = shrinkEntries(in, 120)
	if cut != 2 || out[0].role != "note" || out[1].text != "ask one" || out[len(out)-1].text != "end" {
		t.Errorf("leaving out: cut %d, %v", cut, out)
	}
	if in[1].text != big {
		t.Error("the input was changed")
	}
}

func TestSummaryListsRunningJobs(t *testing.T) {
	jobs := []JobState{
		{ID: 1, Command: "npm run\n  dev", Description: "dev server", Status: JobRunning},
		{ID: 2, Command: "make", Status: JobExited},
	}
	record := renderJobRecord(jobs)
	if !strings.HasSuffix(record, "\n- job 1: npm run dev (dev server)") || strings.Contains(record, "make") {
		t.Fatalf("record: %q", record)
	}
	if renderJobRecord(jobs[1:]) != "" {
		t.Error("a record with nothing running")
	}
	for _, files := range []string{"", renderFileRecord(filesReadHeading, []string{"a.go"})} {
		head, changed, read := splitFileRecords("handover" + files + record)
		if head != "handover" || len(changed) != 0 || (files == "") != (len(read) == 0) || len(read) > 1 {
			t.Errorf("split: %q %q %q", head, changed, read)
		}
	}

	s := newTestSession(t, 1_000_000, fake.New(fake.Text(goodSummary)))
	seedHistory(t, s, longTranscript(100))
	if _, err := s.jobs.start(s.cwd, ToolOptions{}, s.sandboxPolicy(), "sleep 60", "waiting"); err != nil {
		t.Skipf("no job could be started here: %v", err)
	}
	res, err := s.Summarize(context.Background(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Summary, "sleep 60 (waiting)") {
		t.Fatalf("the running job is missing:\n%s", res.Summary)
	}
}
