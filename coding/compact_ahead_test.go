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

	p = fake.New(tooLong, tooLong, tooLong, tooLong, tooLong, tooLong, tooLong)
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
		head, changed, read := splitFileRecords("handover" + files + record + newerMessagesNote)
		if head != "handover" || len(changed) != 0 || (files == "") != (len(read) == 0) || len(read) > 1 {
			t.Errorf("split: %q %q %q", head, changed, read)
		}
	}

	s, err := Open(Options{Cwd: t.TempDir(), Home: t.TempDir(), Settings: testSettings(1_000_000), Model: "test/m", Provider: fake.New(fake.Text(goodSummary)), Sandbox: "off"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	seedHistory(t, s, longTranscript(100))
	if _, err := s.jobs.start(s.cwd, ToolOptions{}, s.sandboxPolicy(), "sleep 60", "waiting"); err != nil {
		t.Fatal(err)
	}
	res, err := s.Summarize(context.Background(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Summary, "sleep 60 (waiting)") {
		t.Fatalf("the running job is missing:\n%s", res.Summary)
	}
}

// prepared is a session, below the threshold, whose last run left summary
// prepared.
func prepared(t *testing.T, main []fake.Script, summaries ...fake.Script) (*Session, splitProvider, *events) {
	t.Helper()
	s, p := backgroundSession(t, RunLimits{}, append([]fake.Script{callGlob("c0"), fake.Text("ready")}, main...), summaries)
	setRoom(t, s, 5_000)
	ev := watch(t, s)
	submit(t, s, "prepare")
	ev.settled()
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.summary == nil || s.summary.due {
		t.Fatalf("the fixture must leave a summary prepared: %+v", s.summary)
	}
	return s, p, ev
}

// Aborting while idle stops a summary being prepared, which was never shown,
// so it says nothing about the next one that is needed.
func TestAbortedPreparationDoesNotHoldTheNextSummary(t *testing.T) {
	var s *Session
	unfinished, started, _ := gate(goodSummary)
	late := func(ctx context.Context, req agent.Request, b *ai.Builder) {
		summaryDone(t, s)
		callGlob("c2")(ctx, req, b)
	}
	s, p, ev := prepared(t, []fake.Script{callGlob("c1"), late, fake.Text("done")}, unfinished, fake.Text(goodSummary))
	await(t, "the summary to start", started)
	s.Abort()
	setRoom(t, s, -2_000)
	submit(t, s, "work")
	if end := ev.compactionEnd(); end.Result == nil {
		t.Fatalf("end: %+v", end)
	}
	ev.settled()
	if !startsWithSummary(p.main.Requests[4].Messages) {
		t.Fatal("the summary was not written between the run's turns")
	}
}

// A prepared summary that does not shrink the conversation enough is
// followed by another before the run settles.
func TestPreparedSummaryMayNotBeEnough(t *testing.T) {
	var threshold int
	long := func(ctx context.Context, req agent.Request, b *ai.Builder) {
		// More than the threshold by itself, and within the window with the rest.
		fake.Text(strings.Repeat("text", threshold))(ctx, req, b)
	}
	second, started, release := gate(goodSummary)
	s, _, ev := prepared(t, []fake.Script{long}, fake.Text(goodSummary), second)
	summaryDone(t, s)
	s.estimateContext()
	threshold = int(s.ContextStats().EstimatedPrompt) + 5_000
	s.mu.Lock()
	s.provider.ContextWindow = 2 * threshold
	s.mu.Unlock()
	if err := s.SetAutoCompactReserve(threshold); err != nil {
		t.Fatal(err)
	}
	s.runMu.Lock()
	s.summary.start = threshold // still prepared for this window
	s.runMu.Unlock()
	submit(t, s, "work")
	if end := ev.compactionEnd(); end.Result == nil {
		t.Fatalf("end: %+v", end)
	}
	await(t, "another summary to start", started)
	close(release)
	if end := ev.compactionEnd(); end.Result == nil {
		t.Fatalf("second end: %+v", end)
	}
}

func TestPreparedSummaryIsEnoughAsTheRunSettles(t *testing.T) {
	var s *Session
	last := func(ctx context.Context, req agent.Request, b *ai.Builder) {
		setRoom(t, s, -2_000)
		fake.Text("done")(ctx, req, b)
	}
	s, p, ev := prepared(t, []fake.Script{last}, fake.Text(goodSummary), fake.Text(goodSummary))
	summaryDone(t, s)
	submit(t, s, "work")
	if end := ev.compactionEnd(); end.Result == nil {
		t.Fatalf("end: %+v", end)
	}
	ev.settled()
	summaryDone(t, s)
	if n := len(p.summary.Requests); n != 1 {
		t.Fatalf("%d summaries, want the prepared one", n)
	}
}

func TestWaitingRunLeavesAPreparedSummaryBelowTheThreshold(t *testing.T) {
	s, _, ev := prepared(t, []fake.Script{fake.Text("done")}, fake.Text(goodSummary))
	summaryDone(t, s)
	if err := s.Prompt(context.Background(), "short"); err != nil {
		t.Fatal(err)
	}
	if got := compactions(ev); len(got) != 0 {
		t.Fatalf("reported: %+v", got)
	}
	if startsWithSummary(s.Harness.Messages()) || s.summary == nil {
		t.Fatal("the summary should still be waiting")
	}
}

func TestPreparedSummaryIsDroppedWhenTheWindowGrows(t *testing.T) {
	for _, grown := range []bool{false, true} {
		s, p, ev := prepared(t, []fake.Script{fake.Text("one"), callGlob("c1"), fake.Text("two")}, fake.Text(goodSummary), fake.Text(goodSummary))
		summaryDone(t, s)
		if grown {
			setRoom(t, s, 200_000)
		}
		submit(t, s, "one")
		ev.settled()
		s.runMu.Lock()
		kept := s.summary != nil
		s.runMu.Unlock()
		if kept == grown {
			t.Errorf("window grown %v: kept %v", grown, kept)
		}
		if !grown {
			// Below where it started, but for no reason of the window's.
			s.runMu.Lock()
			s.summary.start = 1 << 30
			s.runMu.Unlock()
			setRoom(t, s, 200_000)
		} else {
			setRoom(t, s, 5_000)
		}
		submit(t, s, "two")
		ev.settled()
		summaryDone(t, s)
		s.runMu.Lock()
		if s.summary == nil {
			t.Errorf("window grown %v: no summary is prepared at the end", grown)
		}
		s.runMu.Unlock()
		if n, want := len(p.summary.Requests), map[bool]int{false: 1, true: 2}[grown]; n != want {
			t.Errorf("window grown %v: %d summaries, want %d", grown, n, want)
		}
		if got := compactions(ev); len(got) != 0 {
			t.Errorf("window grown %v: reported %+v", grown, got)
		}
	}
}

func TestClippingAlwaysShortens(t *testing.T) {
	for n := maxClippedEntryBytes + 1; n < maxClippedEntryBytes+40; n++ {
		in := []summarizerEntry{{"user", strings.Repeat("é", n/2) + strings.Repeat("x", n%2)}}
		if out, _ := shrinkEntries(in, n+entryOverhead-1); len(out[0].text) >= n || out[0].role != "user" {
			t.Fatalf("%d bytes became %d", n, len(out[0].text))
		}
	}
}

// With nothing left to leave out, a request that is still too long fails: a
// summary of an omission note must not replace the conversation.
func TestSummaryOfNothingIsRefused(t *testing.T) {
	p := fake.New(tooLong, fake.Text(goodSummary))
	s := newTestSession(t, 1_000_000, p)
	var msgs []agent.Message
	for i := range 15 {
		ask := "go"
		if i == 4 { // the last one summarized, and nearly all there is
			ask = strings.Repeat("x", 1_900)
		}
		msgs = append(msgs, agent.NewUserText(ask), assistantText("ok"))
	}
	seedHistory(t, s, msgs)
	if _, err := s.Summarize(context.Background(), "", nil); err == nil {
		t.Fatal("a summary of nothing was accepted")
	}
	if len(p.Requests) != 1 {
		t.Fatalf("%d requests", len(p.Requests))
	}
}

// One huge message, once clipped, takes the request far below several of the
// shares; each retry must still send less than the last.
func TestEachShortenedRequestIsSmaller(t *testing.T) {
	p := fake.New(tooLong, tooLong, tooLong, tooLong, tooLong, tooLong, tooLong)
	s := newTestSession(t, 1_000_000, p)
	msgs := longTranscript(30)
	msgs[0] = agent.NewUserText(strings.Repeat("x", 2_000_000))
	seedHistory(t, s, msgs)
	if _, err := s.Summarize(context.Background(), "", nil); err == nil {
		t.Fatal("every request was rejected")
	}
	if len(p.Requests) != 1+len(summaryShrinkShares) {
		t.Fatalf("%d requests", len(p.Requests))
	}
	last := 1 << 30
	for i, r := range p.Requests {
		n := len(agent.MessageText(r.Messages[0]))
		if n >= last {
			t.Errorf("request %d has %d bytes, after one of %d", i, n, last)
		}
		last = n
	}
}
