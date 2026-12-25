package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/coding"
)

// modelListTimeout bounds the network call behind get_available_models.
const modelListTimeout = 15 * time.Second

// typedCallTimeout bounds an embed or decide call.
const typedCallTimeout = 2 * time.Minute

// dispatch runs one command. Commands that wait on the network or a model
// (compact, get_available_models) answer from a goroutine, so abort and
// get_state stay responsive while they run.
func (sv *Server) dispatch(id any, typ string, cmd map[string]any) {
	s := sv.Session()
	switch typ {
	case "prompt", "steer", "follow_up":
		sv.submit(s, id, typ, cmd)
	case "abort":
		s.Abort()
		sv.ok(id, typ, nil)
	case "get_state":
		sv.ok(id, typ, stateOf(s))
	case "get_messages":
		msgs := s.Harness.Messages()
		if msgs == nil {
			msgs = []agent.Message{}
		}
		sv.ok(id, typ, map[string]any{"messages": msgs})
	case "get_last_assistant_text":
		var text *string
		msgs := s.Harness.Messages()
		for i := len(msgs) - 1; i >= 0; i-- {
			if a, ok := msgs[i].(*agent.AssistantMessage); ok {
				t := a.Text()
				text = &t
				break
			}
		}
		sv.ok(id, typ, map[string]any{"text": text})
	case "get_answer":
		// A malachi extension, like get_last_assistant_text: the answer the
		// latest run gave (see prompt's answer), or null.
		var answer any
		if raw, ok := s.Answer(); ok {
			answer = raw
		}
		sv.ok(id, typ, map[string]any{"tool": s.AnswerTool(), "answer": answer})
	case "embed":
		// A malachi extension: an embedding model's vectors for texts,
		// outside any run.
		sv.background(func() {
			data, err := embedOf(sv.ctx, s, cmd)
			sv.reply(id, typ, data, err)
		})
	case "exec":
		// A malachi extension: a command run for the client, not the
		// model, where the session's commands run (its VM, in VM mode),
		// and kept out of the conversation.
		command, err := requiredString(cmd, "command")
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		var timeout time.Duration
		if v, ok := cmd["timeout"]; ok && v != nil {
			// The decoder keeps numbers as json.Number.
			n, _ := v.(json.Number)
			secs, err := n.Float64()
			if err != nil || secs <= 0 {
				sv.fail(id, typ, "timeout must be a positive number of seconds")
				return
			}
			timeout = time.Duration(secs * float64(time.Second))
		}
		run, err := s.StartExec(sv.ctx, command, timeout)
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		sv.background(func() {
			res, err := run()
			s.Flush() // what the command left is reported before its result
			sv.reply(id, typ, res, err)
		})
	case "decide":
		// A malachi extension: a decision model's answers to typed
		// questions about a state, outside any run.
		sv.background(func() {
			data, err := decideOf(sv.ctx, s, cmd)
			sv.reply(id, typ, data, err)
		})
	case "get_available_models":
		// A malachi extension: types asks for embedding and decision
		// models too, each entry then saying its type.
		types, err := modelTypesOf(cmd)
		if err != nil {
			sv.fail(id, typ, err.Error())
			break
		}
		sv.background(func() { sv.ok(id, typ, map[string]any{"models": availableModels(sv.ctx, s, types...)}) })
	case "set_model":
		sv.setModel(s, id, typ, cmd)
	case "get_available_thinking_levels":
		levels := s.Provider().ThinkingLevels
		if levels == nil {
			levels = []string{}
		}
		sv.ok(id, typ, map[string]any{"levels": levels})
	case "set_thinking_level":
		level, err := requiredString(cmd, "level")
		if err == nil {
			err = s.SetThinkingLevel(level)
		}
		s.Flush() // thinking_level_changed before the response
		sv.reply(id, typ, nil, err)
	case "get_available_code_modes":
		// A malachi extension, like set_code_mode: the modes to offer in a
		// picker, in the order ctrl+x cycles them.
		sv.ok(id, typ, map[string]any{"modes": coding.CodeModes()})
	case "set_code_mode":
		// The user switching code mode for this session: the tools offered
		// and the prompt's advice change from the next request.
		mode, err := requiredString(cmd, "mode")
		if err == nil {
			err = s.SetCodeMode(mode)
		}
		s.Flush() // code_mode_changed before the response
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		sv.ok(id, typ, codeModeOf(s.CodeMode()))
	case "set_plan_mode":
		// A malachi extension, like set_code_mode: plan mode for this session.
		on, ok := cmd["enabled"].(bool)
		if !ok {
			sv.fail(id, typ, "enabled must be a boolean")
			return
		}
		err := s.SetPlanMode(on)
		s.Flush() // plan_mode_changed before the response
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		sv.ok(id, typ, map[string]any{"planMode": s.PlanMode()})
	case "set_questions":
		// A malachi extension: the client says it answers the agent's
		// questions, so scripts get the tool that asks them.
		on, ok := cmd["enabled"].(bool)
		if !ok {
			sv.fail(id, typ, "enabled must be a boolean")
			return
		}
		if err := s.SetQuestions(on); err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		sv.ok(id, typ, map[string]any{"questions": s.Questions()})
	case "answer_question":
		// A malachi extension: settles a question event.
		err := answerQuestion(s, cmd)
		s.Flush() // question_closed before the response
		sv.reply(id, typ, nil, err)
	case "get_goal":
		// A malachi extension: the session's persistent autonomous goal, or null.
		sv.ok(id, typ, map[string]any{"goal": goalOf(s.Goal())})
	case "set_goal":
		sv.setGoal(s, id, typ, cmd)
	case "pause_goal":
		reason, err := optionalString(cmd, "reason")
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		g, err := s.PauseGoal(reason)
		s.Flush() // goal_changed before the response
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		sv.ok(id, typ, map[string]any{"goal": goalOf(g)})
	case "resume_goal":
		sv.wmu.Lock()
		if err := s.ResumeGoal(sv.ctx); err != nil {
			sv.failLocked(id, typ, err.Error())
			sv.wmu.Unlock()
			return
		}
		sv.okLocked(id, typ, map[string]any{"goal": goalOf(s.Goal())})
		sv.wmu.Unlock()
	case "clear_goal":
		g, err := s.ClearGoal()
		s.Flush() // goal_changed before the response
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		sv.ok(id, typ, map[string]any{"goal": goalOf(g)})
	case "compact":
		instructions, err := optionalString(cmd, "customInstructions")
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		sv.background(func() {
			res, err := s.Compact(sv.ctx, instructions)
			// The compaction's events describe the work this response reports,
			// so they go first. Events are delivered asynchronously; without
			// this the response could overtake compaction_start.
			s.Flush()
			sv.reply(id, typ, res, err)
		})
	case "set_auto_compaction":
		enabled, ok := cmd["enabled"].(bool)
		if !ok {
			sv.fail(id, typ, "enabled must be a boolean")
			return
		}
		s.SetAutoCompaction(enabled)
		sv.ok(id, typ, nil)
	case "set_auto_compact_reserve":
		// A malachi extension, like set_network: the room automatic compaction
		// keeps for the reply, for this session. restoreDefault takes the
		// settings' value back instead of tokens. Answers with what is in force.
		if restore, _ := cmd["restoreDefault"].(bool); restore {
			s.ResetAutoCompactReserve()
		} else {
			// The decoder keeps numbers as json.Number; a missing or
			// fractional value fails Int64 and is refused the same way.
			n, _ := cmd["tokens"].(json.Number)
			tokens, err := n.Int64()
			if err != nil || tokens < 0 {
				sv.fail(id, typ, "tokens must be a non-negative whole number, or restoreDefault must be true")
				return
			}
			if err := s.SetAutoCompactReserve(int(tokens)); err != nil {
				sv.fail(id, typ, err.Error())
				return
			}
		}
		sv.ok(id, typ, autoCompactOf(s))
	case "new_session":
		sv.reopen(s, id, typ, "")
	case "switch_session":
		ref, _ := cmd["sessionPath"].(string)
		if ref == "" {
			ref, _ = cmd["sessionId"].(string)
		}
		if ref == "" {
			sv.fail(id, typ, "switch_session requires sessionPath")
			return
		}
		sv.reopen(s, id, typ, ref)
	case "get_session_stats":
		sv.ok(id, typ, statsOf(s))
	case "set_trust":
		sv.setTrust(s, id, typ, cmd)
	case "set_network":
		// A malachi extension: the user switching sandboxed commands'
		// network access for this session. Answers with the sandbox state.
		on, ok := cmd["enabled"].(bool)
		if !ok {
			sv.fail(id, typ, "enabled must be a boolean")
			return
		}
		if err := s.SetNetwork(on); err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		sv.ok(id, typ, sandboxOf(s.Sandbox()))
	case "get_workspace":
		// A malachi extension: in VM mode, the clone of the project the
		// session works on, and the changes from it held for the user.
		st, ok := s.Workspace()
		if !ok {
			sv.fail(id, typ, "no clone of the project: that is VM mode (-sandbox vm)")
			return
		}
		sv.ok(id, typ, st)
	case "get_held_diff":
		// A malachi extension: the diffs of the changes held at paths, or
		// of all of them and the held commits without paths.
		paths, ok := stringList(cmd, "paths")
		if !ok {
			sv.fail(id, typ, "paths must be an array of strings")
			return
		}
		d, err := s.HeldDiff(paths)
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		sv.ok(id, typ, d)
	case "apply_changes", "discard_changes":
		// Malachi extensions: settle held changes at paths, or all of them
		// without paths. Answers with the workspace as it is then.
		paths, ok := stringList(cmd, "paths")
		if !ok {
			sv.fail(id, typ, "paths must be an array of strings")
			return
		}
		resolve := s.ApplyChanges
		if typ == "discard_changes" {
			resolve = s.DiscardChanges
		}
		if _, err := resolve(paths); err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		st, _ := s.Workspace()
		sv.ok(id, typ, st)
	case "set_review":
		on, ok := cmd["enabled"].(bool)
		if !ok {
			sv.fail(id, typ, "enabled must be a boolean")
			return
		}
		if err := s.SetReview(on); err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		st, _ := s.Workspace()
		sv.ok(id, typ, st)
	case "add_writable_root":
		path, err := requiredString(cmd, "path")
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		root, err := s.AddWritableRoot(path)
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		sv.ok(id, typ, map[string]any{"path": root, "sandbox": sandboxOf(s.Sandbox())})
	case "add_readable_root":
		// A malachi extension, like add_writable_root: the user letting
		// model-run tools read a directory in their home for this session.
		path, err := requiredString(cmd, "path")
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		root, err := s.AddReadableRoot(path)
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		sv.ok(id, typ, map[string]any{"path": root, "sandbox": sandboxOf(s.Sandbox())})
	case "mcp_restart":
		// A malachi extension: the user restarting an MCP server now,
		// whatever its backoff. Answers with the servers' state once it has
		// started or failed.
		name, err := requiredString(cmd, "name")
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		sv.background(func() {
			if err := s.RestartMCP(context.Background(), name); err != nil {
				sv.fail(id, typ, err.Error())
				return
			}
			sv.ok(id, typ, mcpOf(s.MCPState()))
		})
	default:
		sv.fail(id, typ, "Unknown command: "+typ)
	}
}

func (sv *Server) background(f func()) {
	sv.bg.Add(1)
	go func() {
		defer sv.bg.Done()
		f()
	}()
}

func (sv *Server) reply(id any, typ string, data any, err error) {
	if err != nil {
		sv.fail(id, typ, err.Error())
		return
	}
	sv.ok(id, typ, data)
}

// submit handles prompt, steer and follow_up. The write lock is held across
// Submit and the response, so the response precedes every event of the work
// it started.
func (sv *Server) submit(s *coding.Session, id any, typ string, cmd map[string]any) {
	message, err := requiredString(cmd, "message")
	if err != nil {
		sv.fail(id, typ, err.Error())
		return
	}
	behavior := ""
	switch typ {
	case "steer":
		behavior = coding.BehaviorSteer
	case "follow_up":
		behavior = coding.BehaviorFollowUp
	}
	if v, ok := cmd["streamingBehavior"]; ok && v != nil {
		switch v {
		case "steer":
			behavior = coding.BehaviorSteer
		case "followUp":
			behavior = coding.BehaviorFollowUp
		default:
			sv.fail(id, typ, "streamingBehavior must be 'steer' or 'followUp'")
			return
		}
	}

	// A malachi extension: answer asks the run this prompt starts for its
	// result as data (coding.RunOptions.Answer). The run's answer event
	// carries it, or says why there is none.
	var opts coding.RunOptions
	if v, ok := cmd["answer"]; ok && v != nil {
		spec, err := answerSpecOf(v)
		if err != nil {
			sv.fail(id, typ, err.Error())
			return
		}
		opts.Answer = spec
	}

	sv.wmu.Lock()
	defer sv.wmu.Unlock()
	if err := s.SubmitRun(sv.ctx, message, behavior, opts); err != nil {
		if errors.Is(err, coding.ErrStreaming) {
			// tau's wording, which clients may show as is.
			err = errors.New("Agent is already streaming; set streamingBehavior to steer or followUp")
		}
		sv.failLocked(id, typ, err.Error())
		return
	}
	sv.okLocked(id, typ, nil)
}

// answerSpecOf reads a prompt's answer: {"schema": {...}, "tool"?,
// "description"?}.
func answerSpecOf(v any) (*coding.AnswerSpec, error) {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("answer must be an object with a schema")
	}
	for k := range obj {
		if k != "schema" && k != "tool" && k != "description" {
			return nil, fmt.Errorf("answer: unknown field %q (want schema, tool, description)", k)
		}
	}
	// The decoder keeps numbers as json.Number; the schema's checks want
	// them as JSON numbers decode by default.
	raw, err := json.Marshal(obj["schema"])
	if err != nil {
		return nil, fmt.Errorf("answer.schema: %w", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil || schema == nil {
		return nil, errors.New("answer.schema must be a JSON Schema object")
	}
	tool, err := optionalString(obj, "tool")
	if err != nil {
		return nil, fmt.Errorf("answer.%w", err)
	}
	desc, err := optionalString(obj, "description")
	if err != nil {
		return nil, fmt.Errorf("answer.%w", err)
	}
	return &coding.AnswerSpec{Schema: schema, Tool: tool, Description: desc}, nil
}

// setGoal sets the session's persistent goal, optionally starting a run for it.
// When start is true, the write lock is held across StartGoal and the response
// so the response precedes the run's events, just as submit does.
func (sv *Server) setGoal(s *coding.Session, id any, typ string, cmd map[string]any) {
	objective, err := requiredString(cmd, "objective")
	if err != nil {
		sv.fail(id, typ, err.Error())
		return
	}
	var opts coding.GoalOptions
	if v, ok := cmd["maxCycles"]; ok && v != nil {
		n, ok := v.(json.Number)
		if !ok {
			sv.fail(id, typ, "maxCycles must be a non-negative integer")
			return
		}
		mc, err := n.Int64()
		if err != nil || mc < 0 {
			sv.fail(id, typ, "maxCycles must be a non-negative integer")
			return
		}
		opts.MaxCycles = int(mc)
	}
	start := false
	if v, ok := cmd["start"]; ok && v != nil {
		b, ok := v.(bool)
		if !ok {
			sv.fail(id, typ, "start must be a boolean")
			return
		}
		start = b
	}
	if start {
		sv.wmu.Lock()
		defer sv.wmu.Unlock()
		if err := s.StartGoal(sv.ctx, objective, opts); err != nil {
			sv.failLocked(id, typ, err.Error())
			return
		}
		sv.okLocked(id, typ, map[string]any{"goal": goalOf(s.Goal())})
		return
	}
	g, err := s.SetGoal(objective, opts)
	s.Flush() // goal_changed before the response
	if err != nil {
		sv.fail(id, typ, err.Error())
		return
	}
	sv.ok(id, typ, map[string]any{"goal": goalOf(g)})
}

// setModel switches model. An explicit provider must exist: malachi's model
// references would otherwise read "unknown/model" as a model id on the
// default provider, silently switching somewhere else.
func (sv *Server) setModel(s *coding.Session, id any, typ string, cmd map[string]any) {
	modelID, err := requiredString(cmd, "modelId")
	if err != nil {
		sv.fail(id, typ, err.Error())
		return
	}
	provider := s.Provider().Name
	if v, ok := cmd["provider"]; ok {
		p, ok := v.(string)
		if !ok {
			sv.fail(id, typ, "provider must be a string")
			return
		}
		provider = p
	}
	if _, known := s.Settings().ProviderConfigs()[provider]; !known {
		sv.fail(id, typ, "Unknown provider: "+provider)
		return
	}
	if err := s.SetModel(provider + "/" + modelID); err != nil {
		sv.fail(id, typ, err.Error())
		return
	}
	s.Flush() // a thinking_level_changed the switch caused goes first
	sv.ok(id, typ, modelOf(s.Provider(), s.Model()))
}

// reopen replaces the session (new_session, switch_session) and moves the
// event stream to the new one.
func (sv *Server) reopen(s *coding.Session, id any, typ, resume string) {
	next, err := s.Reopen(resume)
	if err != nil {
		sv.fail(id, typ, err.Error())
		return
	}
	if n := next.RecoveryNotice(); n != "" && sv.Stderr != nil {
		fmt.Fprintln(sv.Stderr, n)
	}
	// Events still queued on the old session are delivered before the switch.
	s.Flush()
	sv.detach()
	sv.attach(next)
	sv.ok(id, typ, map[string]any{"cancelled": false})
}

// setTrust is a malachi extension: it answers the question a withheld
// AGENTS.md raises, the way /trust does in the TUI. decision is "trusted" or
// "untrusted"; remember saves it for this directory; scope "parent" saves
// trust for the parent directory instead.
func (sv *Server) setTrust(s *coding.Session, id any, typ string, cmd map[string]any) {
	decision, err := requiredString(cmd, "decision")
	if err != nil {
		sv.fail(id, typ, err.Error())
		return
	}
	remember, _ := cmd["remember"].(bool)
	scope, _ := cmd["scope"].(string)
	switch {
	case scope == "parent":
		if decision != string(coding.TrustTrusted) {
			err = errors.New("only trust can be shared with a parent")
		} else {
			err = s.TrustParent(true)
		}
	case scope != "":
		err = fmt.Errorf("unknown scope %q (want \"parent\")", scope)
	case decision == string(coding.TrustTrusted) || decision == string(coding.TrustUntrusted):
		err = s.Trust(coding.TrustDecision(decision), remember)
	default:
		err = fmt.Errorf("decision must be %q or %q", coding.TrustTrusted, coding.TrustUntrusted)
	}
	if err != nil {
		sv.fail(id, typ, err.Error())
		return
	}
	sv.ok(id, typ, trustOf(s.TrustState()))
}

// answerQuestion runs an answer_question command: questionId, and answers
// (an array of strings per question) or dismiss.
func answerQuestion(s *coding.Session, cmd map[string]any) error {
	id, err := requiredString(cmd, "questionId")
	if err != nil {
		return err
	}
	if v, ok := cmd["dismiss"]; ok {
		if v != true {
			return errors.New("dismiss must be true when given")
		}
		if _, both := cmd["answers"]; both {
			return errors.New("give answers or dismiss, not both")
		}
		return s.DismissQuestion(id)
	}
	malformed := errors.New("answers must be an array with an array of strings for each question")
	list, ok := cmd["answers"].([]any)
	if !ok {
		return malformed
	}
	answers := make([][]string, len(list))
	for i, v := range list {
		one, ok := v.([]any)
		if !ok {
			return malformed
		}
		for _, a := range one {
			text, ok := a.(string)
			if !ok {
				return malformed
			}
			answers[i] = append(answers[i], text)
		}
	}
	return s.AnswerQuestion(id, answers)
}

// embedOf runs an embed command: model ("provider/model"), input (a text
// or an array of texts) and dimensions (optional).
func embedOf(ctx context.Context, s *coding.Session, cmd map[string]any) (*coding.EmbedReply, error) {
	model, err := requiredString(cmd, "model")
	if err != nil {
		return nil, err
	}
	var input []string
	switch v := cmd["input"].(type) {
	case string:
		input = []string{v}
	case []any:
		for i, t := range v {
			text, ok := t.(string)
			if !ok {
				return nil, fmt.Errorf("input[%d] must be a string", i)
			}
			input = append(input, text)
		}
	default:
		return nil, errors.New("input must be a string or an array of strings")
	}
	dims := 0
	if v, ok := cmd["dimensions"]; ok && v != nil {
		n, ok := v.(json.Number)
		d, err := n.Int64()
		if !ok || err != nil || d <= 0 {
			return nil, errors.New("dimensions must be a positive integer")
		}
		dims = int(d)
	}
	ctx, cancel := context.WithTimeout(ctx, typedCallTimeout)
	defer cancel()
	return s.Embed(ctx, model, input, dims)
}

// decideOf runs a decide command: model, state (a text or any JSON value)
// and questions (see coding.ParseQuestions).
func decideOf(ctx context.Context, s *coding.Session, cmd map[string]any) (*coding.DecideReply, error) {
	model, err := requiredString(cmd, "model")
	if err != nil {
		return nil, err
	}
	state, ok := cmd["state"]
	if !ok || state == nil {
		return nil, errors.New("state is required: the text or JSON value to judge")
	}
	raw, err := json.Marshal(cmd["questions"])
	if err != nil {
		return nil, err
	}
	questions, err := coding.ParseQuestions(raw)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, typedCallTimeout)
	defer cancel()
	return s.Decide(ctx, model, state, questions)
}

// availableModels lists the models of the given types (chat when none is
// given) that the current provider and every other provider with a usable
// key serve, as Session.AvailableModels does, under one timeout. Each entry
// says its type only when types were asked for, so the reply keeps tau's
// shape otherwise.
func availableModels(ctx context.Context, s *coding.Session, types ...string) []modelWire {
	lctx, cancel := context.WithTimeout(ctx, modelListTimeout)
	defer cancel()
	out := []modelWire{}
	for _, m := range s.AvailableModels(lctx, types...) {
		w := modelOf(m.Provider, m.ID)
		if len(types) > 0 {
			w.Type = m.Type
		}
		switch m.Type {
		case "embedding":
			w.API = "openai-embeddings"
		case "decision":
			w.API = "systemone"
		}
		if m.Type != "chat" {
			// Neither holds a conversation: no context window to fill,
			// no reply to bound, no thinking.
			w.BaseURL = m.BaseURL()
			w.Reasoning = false
			w.Input = []string{"text"}
			w.ContextWindow, w.MaxTokens = 0, 0
		}
		out = append(out, w)
	}
	return out
}

// modelTypesOf reads get_available_models' types: absent, or a non-empty
// array of chat, embedding and decision.
func modelTypesOf(cmd map[string]any) ([]string, error) {
	v, ok := cmd["types"]
	if !ok || v == nil {
		return nil, nil
	}
	errTypes := errors.New("types must be a non-empty array of model types: chat, embedding, decision")
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		return nil, errTypes
	}
	var types []string
	for _, t := range list {
		str, ok := t.(string)
		if !ok {
			return nil, errTypes
		}
		if !slices.Contains(types, str) {
			types = append(types, str)
		}
	}
	return types, coding.CheckModelTypes(types)
}

func requiredString(cmd map[string]any, key string) (string, error) {
	v, ok := cmd[key].(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	return v, nil
}

func optionalString(cmd map[string]any, key string) (string, error) {
	v, ok := cmd[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	return s, nil
}

// stringList reads cmd[key], an optional array of non-empty strings; ok is
// false when it is something else.
func stringList(cmd map[string]any, key string) (list []string, ok bool) {
	raw, present := cmd[key]
	if !present {
		return nil, true
	}
	items, isList := raw.([]any)
	if !isList {
		return nil, false
	}
	for _, p := range items {
		str, isStr := p.(string)
		if !isStr || str == "" {
			return nil, false
		}
		list = append(list, str)
	}
	return list, true
}
