package codemode

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi/agent"
)

func waitTool(pause bool, d time.Duration) *agent.Tool {
	return &agent.Tool{Name: "wait", Execute: func(ctx context.Context, _ string, _ map[string]any, _ func(agent.ToolResult)) (agent.ToolResult, error) {
		if pause {
			defer PauseTimeout(ctx)()
		}
		select {
		case <-time.After(d):
			return agent.TextResult("waited"), nil
		case <-ctx.Done():
			return agent.ToolResult{}, ctx.Err()
		}
	}}
}

// Time a tool spends waiting on a person is not the script's, but the rest
// of it still is.
func TestPausedTimeIsNotTheScripts(t *testing.T) {
	const timeout = 400 * time.Millisecond
	res, isError := runScript(t, scriptTool([]*agent.Tool{waitTool(true, 2*timeout)}, Options{Timeout: timeout}),
		`return (await tools.wait({})).text`)
	if isError || res.Text() != "waited" {
		t.Errorf("a paused script ended with %q", res.Text())
	}
	res, isError = runScript(t, scriptTool([]*agent.Tool{waitTool(true, timeout/4)}, Options{Timeout: timeout}),
		`await tools.wait({}); for (;;) {}`)
	if !isError || !strings.Contains(res.Text(), "timed out") {
		t.Errorf("a script looping after its pause ended with %q", res.Text())
	}
	res, isError = runScript(t, scriptTool([]*agent.Tool{waitTool(false, time.Minute)}, Options{Timeout: timeout}),
		`return (await tools.wait({})).text`)
	if !isError || !strings.Contains(res.Text(), "timed out") {
		t.Errorf("a script that did not pause ended with %q", res.Text())
	}
}

func TestScriptClock(t *testing.T) {
	ctx, stop := withClock(context.Background(), 30*time.Millisecond)
	defer stop()
	first, second := PauseTimeout(ctx), PauseTimeout(ctx)
	first()
	first() // resuming twice counts once
	time.Sleep(60 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatal("it ran out while a call still held it")
	}
	second()
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	<-child.Done()
	if !errors.Is(child.Err(), context.DeadlineExceeded) {
		t.Errorf("a call's context ended with %v", child.Err())
	}

	parent, abort := context.WithCancel(context.Background())
	ctx, stop = withClock(parent, time.Minute)
	defer stop()
	defer PauseTimeout(ctx)()
	abort()
	<-ctx.Done()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Errorf("an aborted script ended with %v", ctx.Err())
	}
	PauseTimeout(context.Background())() // outside a script: nothing to do
}

// A script whose run was aborted already ends at once, and as aborted.
func TestScriptClockOfAnEndedParent(t *testing.T) {
	parent, abort := context.WithCancel(context.Background())
	abort()
	for range 1000 {
		ctx, stop := withClock(parent, time.Minute)
		<-ctx.Done()
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatalf("it ended with %v", ctx.Err())
		}
		if ctx.(*scriptClock).timer.Stop() {
			t.Fatal("its timer was left going")
		}
		stop()
	}
}
