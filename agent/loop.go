package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// BeforeToolCall may block a tool call; a non-empty reason is reported to
// the model as the error result.
type BeforeToolCall func(ctx context.Context, call *ToolCall) (block bool, reason string)

// AfterToolCall may rewrite a tool's result before it enters the transcript.
type AfterToolCall func(ctx context.Context, call *ToolCall, result ToolResult, isError bool) (ToolResult, bool)

// LoopConfig is everything one run of the provider/tool loop needs.
type LoopConfig struct {
	Provider      Provider
	Model         string
	System        string
	Tools         []*Tool
	ThinkingLevel string
	SessionID     string
	MaxTurns      int // 0 means unlimited
	// AnswerOnLastTurn sends the last turn MaxTurns allows with
	// ToolChoiceNone, so the run ends with an answer built from what the
	// model has gathered instead of a max_turns error. If the provider calls
	// tools anyway, they run and the run stops with max_turns as usual.
	AnswerOnLastTurn bool
	MaxParallel      int // 0 means unlimited
	// Budget, when set, is asked before every turn's provider call, after
	// MaxTurns: it may stop the run there or send the call without tools.
	// It is how a caller bounds work that spans several runs of the loop.
	Budget func() BudgetDecision

	// GetSteeringMessages is polled before every turn after the first; its
	// messages are injected before the next provider call.
	GetSteeringMessages func() []Message
	// GetFollowUpMessages is polled when the agent would otherwise stop.
	GetFollowUpMessages func() []Message

	// History, when set, is asked before every turn's provider call for a
	// transcript to continue from in place of the loop's own, such as one
	// whose beginning a summary has replaced. It must hold every message
	// announced so far that it does not stand in for. Nil keeps the loop's.
	History func() []Message

	BeforeToolCall BeforeToolCall
	AfterToolCall  AfterToolCall
	PrepareRequest RequestPreparer

	// RecoverOverflow may rebuild a request whose provider call failed because
	// the model ran out of context, typically by compacting history first.
	// Returning true retries the call exactly once with the returned request.
	// history is the canonical transcript to continue from, which recovery
	// replaces whenever it compacted; the loop keeps its own copy otherwise
	// and would otherwise carry on from the pre-compaction one.
	//
	// It is called only for an errored attempt and only while the run is not
	// already cancelled, so a cancelled run is never revived here.
	RecoverOverflow func(ctx context.Context, req Request, failed *AssistantMessage) (retry Request, history []Message, ok bool)

	// RetryStream decides whether to send a failed call's request again,
	// waiting first as long as it sees fit. failed is every reply of this
	// call that it was asked about, the latest last. A failed reply stays in
	// the transcript, where WithoutRetried leaves it out of later requests;
	// its tool calls never run. A retry is not a turn: neither MaxTurns nor Budget sees it.
	//
	// Like RecoverOverflow, which is asked first, it is called only for an
	// errored attempt and only while the run is not cancelled.
	RetryStream func(ctx context.Context, failed []*AssistantMessage) bool
}

// BudgetDecision is what LoopConfig.Budget says about the next provider call.
type BudgetDecision struct {
	// Stop, when non-empty, ends the run before the call with an error
	// message saying it, marked DiagnosticRunLimit. No provider is called.
	Stop string
	// AnswerOnly sends the call with ToolChoiceNone, so the model answers
	// with what it has. If it calls tools anyway, they run.
	AnswerOnly bool
	// Note, when non-empty, is added to the transcript as a user message
	// before the call: why this turn is different, such as being the last.
	// Without it, a model whose history ends in tool results may have
	// nothing to say on a turn without tools, and reply with nothing.
	Note string
}

// Run executes the provider/tool loop and reports progress through emit,
// which is called synchronously in order. history is the transcript so far
// (not modified); prompts are new messages to append before the first call.
//
// Every message added to the transcript is announced with a MessageEndEvent,
// so history + all MessageEnd messages == the new transcript. Run returns
// the new messages in order.
//
// Port of tau_agent/loop.py run_agent_loop.
func Run(ctx context.Context, cfg LoopConfig, history []Message, prompts []Message, emit func(Event)) []Message {
	messages := append(append([]Message(nil), history...), prompts...)
	newMessages := append([]Message(nil), prompts...)
	add := func(m Message) {
		messages = append(messages, m)
		newMessages = append(newMessages, m)
		emit(&MessageStartEvent{Message: m})
		emit(&MessageEndEvent{Message: m})
	}
	finish := func() []Message {
		emit(&AgentEndEvent{Messages: newMessages})
		return newMessages
	}

	emit(&AgentStartEvent{})
	emit(&TurnStartEvent{})
	for _, p := range prompts {
		emit(&MessageStartEvent{Message: p})
		emit(&MessageEndEvent{Message: p})
	}

	if cfg.MaxTurns < 0 {
		e := errorMessage(cfg.Model, "max_turns must be at least 1")
		add(e)
		emit(&TurnEndEvent{Message: e})
		return finish()
	}

	toolsByName := make(map[string]*Tool, len(cfg.Tools))
	for _, t := range cfg.Tools {
		toolsByName[t.Name] = t
	}
	poll := func(f func() []Message) []Message {
		if f == nil {
			return nil
		}
		return f()
	}

	turn := 1
	firstTurn := true
	pending := poll(cfg.GetSteeringMessages)
	for {
		hasMoreTools := true
		for hasMoreTools || len(pending) > 0 {
			if !firstTurn {
				emit(&TurnStartEvent{})
			}
			firstTurn = false

			for _, m := range pending {
				add(m)
			}
			pending = nil

			if cfg.MaxTurns > 0 && turn > cfg.MaxTurns {
				e := errorMessage(cfg.Model, fmt.Sprintf("Agent stopped after max_turns=%d", cfg.MaxTurns))
				e.Diagnostics = []Diagnostic{{Type: DiagnosticMaxTurns, Timestamp: e.Timestamp}}
				add(e)
				emit(&TurnEndEvent{Message: e})
				return finish()
			}

			var budget BudgetDecision
			if cfg.Budget != nil {
				budget = cfg.Budget()
			}
			if budget.Stop != "" {
				e := errorMessage(cfg.Model, budget.Stop)
				e.Diagnostics = []Diagnostic{{Type: DiagnosticRunLimit, Timestamp: e.Timestamp}}
				add(e)
				emit(&TurnEndEvent{Message: e})
				return finish()
			}
			if budget.Note != "" {
				add(NewUserText(budget.Note))
			}
			if cfg.History != nil {
				if history := cfg.History(); history != nil {
					messages = history
				}
			}

			req := Request{
				Model:         cfg.Model,
				System:        cfg.System,
				Messages:      ProviderContext(messages),
				Tools:         cfg.Tools,
				ThinkingLevel: cfg.ThinkingLevel,
				SessionID:     cfg.SessionID,
			}
			if budget.AnswerOnly || cfg.AnswerOnLastTurn && cfg.MaxTurns > 0 && turn == cfg.MaxTurns {
				req.ToolChoice = ToolChoiceNone
			}
			if cfg.PrepareRequest != nil {
				req = cfg.PrepareRequest(req)
			}
			assistant := streamAssistant(ctx, cfg, req, emit)
			// A failed attempt was emitted and persisted like any other
			// message, so it stays in the transcript when the call is retried.
			recovered := false
			var failed []*AssistantMessage
			for assistant.StopReason == StopError && ctx.Err() == nil {
				// Overflow recovery retries once, and only when it asks to: it
				// decides whether the failure was the context running out.
				if cfg.RecoverOverflow != nil && !recovered {
					if retry, history, ok := cfg.RecoverOverflow(ctx, req, assistant); ok {
						recovered = true
						// The history it returns already has the failed attempt.
						req, messages = retry, history
						newMessages = append(newMessages, assistant)
						assistant = streamAssistant(ctx, cfg, req, emit)
						continue
					}
				}
				failed = append(failed, assistant)
				if cfg.RetryStream == nil || !cfg.RetryStream(ctx, slices.Clip(failed)) {
					break
				}
				messages = append(messages, assistant)
				newMessages = append(newMessages, assistant)
				assistant = streamAssistant(ctx, cfg, req, emit)
			}
			messages = append(messages, assistant)
			newMessages = append(newMessages, assistant)
			if assistant.StopReason == StopError || assistant.StopReason == StopAborted {
				emit(&TurnEndEvent{Message: assistant})
				return finish()
			}

			calls := assistant.ToolCalls()
			results, terminate := executeToolCalls(ctx, cfg, calls, toolsByName, emit)
			// A turn whose every result asks to terminate is the run's last
			// call to the model; queued messages still go out.
			hasMoreTools = len(calls) > 0 && !terminate
			for _, r := range results {
				messages = append(messages, r)
				newMessages = append(newMessages, r)
			}
			emit(&TurnEndEvent{Message: assistant, ToolResults: results})

			// Cancellation during tools: every call has a result, so the
			// transcript is consistent. Stop instead of calling the provider
			// with a dead context.
			if ctx.Err() != nil {
				return finish()
			}
			turn++
			pending = poll(cfg.GetSteeringMessages)
		}

		if followUps := poll(cfg.GetFollowUpMessages); len(followUps) > 0 {
			pending = followUps
			continue
		}
		break
	}
	return finish()
}

// WithoutRetried returns messages without the failed replies whose call was
// retried: those directly followed by another reply. What such a reply had
// written when it died, the next one replaces.
func WithoutRetried(messages []Message) []Message {
	drop := -1
	for i, m := range messages {
		if a, ok := m.(*AssistantMessage); ok && a.StopReason == StopError && i+1 < len(messages) {
			if _, retried := messages[i+1].(*AssistantMessage); retried {
				drop = i
				break
			}
		}
	}
	if drop < 0 {
		return messages
	}
	out := make([]Message, 0, len(messages)-1)
	out = append(out, messages[:drop]...)
	for i := drop + 1; i < len(messages); i++ {
		m := messages[i]
		if a, ok := m.(*AssistantMessage); ok && a.StopReason == StopError && i+1 < len(messages) {
			if _, retried := messages[i+1].(*AssistantMessage); retried {
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// ProviderContext returns the replayable transcript: failed replies that
// were retried and empty failed/aborted assistant turns are dropped
// (providers reject empty assistant messages) and tool call/result pairing
// is repaired.
func ProviderContext(messages []Message) []Message {
	drop := -1
	for i, m := range messages {
		if a, ok := m.(*AssistantMessage); ok {
			if a.StopReason == StopError && i+1 < len(messages) {
				if _, retried := messages[i+1].(*AssistantMessage); retried {
					drop = i
					break
				}
			}
			if len(a.Content) == 0 && (a.StopReason == StopError || a.StopReason == StopAborted) {
				drop = i
				break
			}
		}
	}
	if drop < 0 {
		return RepairToolHistory(messages)
	}
	out := make([]Message, 0, len(messages)-1)
	out = append(out, messages[:drop]...)
	for i := drop + 1; i < len(messages); i++ {
		m := messages[i]
		if a, ok := m.(*AssistantMessage); ok {
			if a.StopReason == StopError && i+1 < len(messages) {
				if _, retried := messages[i+1].(*AssistantMessage); retried {
					continue
				}
			}
			if len(a.Content) == 0 && (a.StopReason == StopError || a.StopReason == StopAborted) {
				continue
			}
		}
		out = append(out, m)
	}
	return RepairToolHistory(out)
}

// streamAssistant consumes one provider stream, translating it into message
// lifecycle events, and returns the final assistant message.
func streamAssistant(ctx context.Context, cfg LoopConfig, req Request, emit func(Event)) *AssistantMessage {
	var (
		final        *AssistantMessage
		started      bool
		begin        = time.Now()
		consumerTime time.Duration
		firstOutput  *time.Duration
	)
	timing := func() *ResponseTiming {
		t := &ResponseTiming{TotalDurationMs: (time.Since(begin) - consumerTime).Milliseconds()}
		if firstOutput != nil {
			ms := firstOutput.Milliseconds()
			t.TimeToFirstOutputMs = &ms
		}
		return t
	}

	for ev := range cfg.Provider.Stream(ctx, req) {
		if firstOutput == nil && isOutputEvent(ev) {
			d := time.Since(begin) - consumerTime
			firstOutput = &d
		}
		handled := time.Now()
		switch e := ev.(type) {
		case *AssistantStart:
			started = true
			emit(&MessageStartEvent{Message: e.Partial})
		case *AssistantDone:
			final = e.Message
		case *AssistantError:
			final = e.Error
		default:
			emit(&MessageUpdateEvent{Message: partialOf(ev), AssistantMessageEvent: ev})
		}
		consumerTime += time.Since(handled)
		if final != nil {
			break
		}
	}

	if final == nil {
		reason, text := StopError, "Provider produced no assistant message"
		if ctx.Err() != nil {
			reason, text = StopAborted, "Operation aborted"
		}
		final = NewAssistantMessage(cfg.Model)
		final.StopReason, final.ErrorMessage = reason, text
	}
	final.Timing = timing()
	if !started {
		emit(&MessageStartEvent{Message: final})
	}
	emit(&MessageEndEvent{Message: final})
	return final
}

func isOutputEvent(e AssistantEvent) bool {
	switch e.(type) {
	case *TextDelta, *ThinkingDelta, *ToolCallStart, *ToolCallDelta, *ToolCallEnd:
		return true
	}
	return false
}

func partialOf(e AssistantEvent) *AssistantMessage {
	switch v := e.(type) {
	case *AssistantStart:
		return v.Partial
	case *TextStart:
		return v.Partial
	case *TextDelta:
		return v.Partial
	case *TextEnd:
		return v.Partial
	case *ThinkingStart:
		return v.Partial
	case *ThinkingDelta:
		return v.Partial
	case *ThinkingEnd:
		return v.Partial
	case *ToolCallStart:
		return v.Partial
	case *ToolCallDelta:
		return v.Partial
	case *ToolCallEnd:
		return v.Partial
	}
	return nil
}

type preparedTool struct {
	tool    *Tool
	blocked bool
	reason  string
}

type toolOutcome struct {
	result  ToolResult
	isError bool
}

// executeToolCalls runs the turn's tool calls, grouping consecutive Parallel
// calls to run concurrently while treating non-parallel calls as barriers.
// executeToolCalls runs a turn's calls. terminate reports that every
// result, as AfterToolCall left it, set Terminate.
func executeToolCalls(ctx context.Context, cfg LoopConfig, calls []*ToolCall, tools map[string]*Tool, emit func(Event)) (results []*ToolResultMessage, terminate bool) {
	if len(calls) == 0 {
		return nil, false
	}
	terminate = true
	isParallel := func(c *ToolCall) bool {
		t := tools[c.Name]
		return t != nil && t.Parallel
	}
	results = make([]*ToolResultMessage, 0, len(calls))
	for i := 0; i < len(calls); {
		if !isParallel(calls[i]) {
			r, t := executeToolGroup(ctx, cfg, calls[i:i+1], tools, emit)
			results, terminate = append(results, r...), terminate && t
			i++
			continue
		}
		j := i + 1
		for j < len(calls) && isParallel(calls[j]) {
			j++
		}
		r, t := executeToolGroup(ctx, cfg, calls[i:j], tools, emit)
		results, terminate = append(results, r...), terminate && t
		i = j
	}
	return results, terminate
}

func executeToolGroup(ctx context.Context, cfg LoopConfig, group []*ToolCall, tools map[string]*Tool, emit func(Event)) ([]*ToolResultMessage, bool) {
	prep := make([]preparedTool, len(group))
	for i, c := range group {
		prep[i] = beginTool(ctx, cfg, c, tools, emit)
	}

	out := make([]toolOutcome, len(group))
	if len(group) == 1 {
		out[0] = runPrepared(ctx, prep[0], group[0], emit)
	} else {
		var (
			wg  sync.WaitGroup
			mu  sync.Mutex
			sem chan struct{}
		)
		if cfg.MaxParallel > 0 {
			sem = make(chan struct{}, cfg.MaxParallel)
		}
		safeEmit := func(e Event) {
			mu.Lock()
			defer mu.Unlock()
			emit(e)
		}
		for i, c := range group {
			p := prep[i]
			wg.Go(func() {
				if sem != nil {
					sem <- struct{}{}
					defer func() { <-sem }()
				}
				out[i] = runPrepared(ctx, p, c, safeEmit)
			})
		}
		wg.Wait()
	}

	results := make([]*ToolResultMessage, len(group))
	terminate := true
	for i, c := range group {
		var t bool
		results[i], t = finishTool(ctx, cfg, c, out[i], emit)
		terminate = terminate && t
	}
	return results, terminate
}

func beginTool(ctx context.Context, cfg LoopConfig, call *ToolCall, tools map[string]*Tool, emit func(Event)) preparedTool {
	emit(&ToolExecutionStartEvent{ToolCallID: call.ID, ToolName: call.Name, Args: call.Arguments})
	var blocked bool
	var reason string
	if cfg.BeforeToolCall != nil {
		blocked, reason = cfg.BeforeToolCall(ctx, call)
	}
	return preparedTool{tool: tools[call.Name], blocked: blocked, reason: reason}
}

func runPrepared(ctx context.Context, prep preparedTool, call *ToolCall, emit func(Event)) toolOutcome {
	switch {
	case prep.blocked:
		reason := prep.reason
		if reason == "" {
			reason = "Tool execution was blocked"
		}
		return toolOutcome{result: TextResult(reason), isError: true}
	case ctx.Err() != nil:
		return toolOutcome{result: TextResult("Operation aborted"), isError: true}
	case prep.tool == nil:
		return toolOutcome{result: TextResult(fmt.Sprintf("Tool %s not found", call.Name)), isError: true}
	default:
		onUpdate := func(partial ToolResult) {
			emit(&ToolExecutionUpdateEvent{ToolCallID: call.ID, ToolName: call.Name, Args: call.Arguments, PartialResult: partial})
		}
		result, isError := ExecuteTool(ctx, prep.tool, call, onUpdate)
		return toolOutcome{result: result, isError: isError}
	}
}

func finishTool(ctx context.Context, cfg LoopConfig, call *ToolCall, out toolOutcome, emit func(Event)) (*ToolResultMessage, bool) {
	result, isError := out.result, out.isError
	if cfg.AfterToolCall != nil {
		result, isError = cfg.AfterToolCall(ctx, call, result, isError)
	}
	emit(&ToolExecutionEndEvent{ToolCallID: call.ID, ToolName: call.Name, Result: result, IsError: isError})

	msg := &ToolResultMessage{
		ToolCallID:     call.ID,
		ToolName:       call.Name,
		Content:        result.Content,
		Details:        result.Details,
		AddedToolNames: result.AddedToolNames,
		IsError:        isError,
		Timestamp:      NowMillis(),
	}
	emit(&MessageStartEvent{Message: msg})
	emit(&MessageEndEvent{Message: msg})
	return msg, result.Terminate != nil && *result.Terminate
}

// ExecuteTool runs one call of tool, converting errors and panics into error
// results: tools are an isolation boundary. A failure carrying its own
// result (ResultError) keeps it, even when ctx was cancelled; any other
// error under a cancelled ctx reads "Operation aborted".
func ExecuteTool(ctx context.Context, tool *Tool, call *ToolCall, onUpdate func(ToolResult)) (result ToolResult, isError bool) {
	defer func() {
		if r := recover(); r != nil {
			result, isError = TextResult(fmt.Sprintf("tool %s panicked: %v", tool.Name, r)), true
		}
	}()
	res, err := tool.Execute(ctx, call.ID, call.Arguments, onUpdate)
	if err != nil {
		var re *ResultError
		switch {
		case errors.As(err, &re):
			return re.Result, true
		case ctx.Err() != nil:
			return TextResult("Operation aborted"), true
		}
		return TextResult(err.Error()), true
	}
	return res, false
}

func errorMessage(model, text string) *AssistantMessage {
	m := NewAssistantMessage(model)
	m.StopReason = StopError
	m.ErrorMessage = text
	return m
}
