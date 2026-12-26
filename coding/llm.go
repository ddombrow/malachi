package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ddombrow/malachi/agent"
)

// llmToolName is the tool scripts make a single model call with.
const llmToolName = "llm"

const (
	// llmAnswerTool is what the model gives data with, in a call that asks
	// for data.
	llmAnswerTool = "answer"
	// llmAnswerAttempts is how many replies a call gets to fit its schema.
	llmAnswerAttempts = 3

	llmSystem = "You carry out one request made by a program. Reply with the result only: no preamble, no offer of more help."
)

// llmGuideline goes to the model with the script tool's own.
const llmGuideline = "To check, judge, classify, extract from or summarize many files, or more text than a few files hold, write one script that calls llm once per file, all together, and returns only the findings; then check the ones that matter yourself. Do not split the reading over several turns. When it is only a few files, read them yourself."

// ordinaryCallWithModel replaces the script tool's advice on when to do
// without a script, which leaves everything that takes judgment to the
// model's own reading.
const ordinaryCallWithModel = "Make an ordinary tool call for a single step, or to read a few files you need whole."

// modelCallError is a model call that failed, and why.
type modelCallError struct {
	msg  string
	kind agent.ErrorKind
}

func (e *modelCallError) Error() string { return e.msg }

// llmDetails are the llm tool's result details.
type llmDetails struct {
	// Value is the answer to a call with a schema. It is a pointer because
	// the answer may be null, which is not the same as there being none.
	Value *any   `json:"value,omitempty"`
	Model string `json:"model"`
	// CostUSD is what the call cost, where the provider reports it.
	CostUSD float64 `json:"costUSD,omitempty"`
}

var llmOutputSchema = object(map[string]any{
	"value":   map[string]any{"description": "With schema: the answer, which fits it"},
	"model":   typed("string", "The model that answered"),
	"costUSD": typed("number", "What the call cost, if the provider reports it"),
}, "model")

// newLLMTool is the tool a script calls a model with: no tools, no history.
// The model is the one the user set for scripts (SetScriptModel), else the
// session's, or one the user listed (Settings.ScriptModels).
func (s *Session) newLLMTool(stops *scriptStops) *agent.Tool {
	models := s.settings.ScriptModels
	params := scriptModelParams(models, map[string]any{
		"prompt": typed("string", "The request, with all the text it is about: the model sees nothing else"),
		"system": typed("string", "Instructions kept apart from the prompt (optional)"),
		"schema": typed("object", "JSON Schema the answer must fit; the checked answer is in details.value (optional)"),
		"label":  typed("string", "A few words saying what the call is for, shown to the user (optional)"),
	})
	return &agent.Tool{
		Name:  llmToolName,
		Label: "LLM",
		Description: "Make one model call, with no tools and no conversation. text is the reply. With schema, details.value is the answer as data that fits it: " +
			"`const r = await tools.llm({prompt: `Bug or feature request?\\n\\n${body}`, schema: {type: \"object\", properties: {kind: {enum: [\"bug\", \"feature\"]}}, required: [\"kind\"]}}); if (!r.isError) print(r.details.value.kind)`.",
		PromptGuidelines: []string{
			"Give each file or long text a call of its own, all made together: a model overlooks things in a long prompt. Only short items, such as titles, go several to a prompt.",
			"Each call costs money and time: do in code what code can do.",
			"Do not ask it for a decision you can make yourself: you know more than it does.",
			"The model knows nothing of this conversation or the files: put what it needs in the prompt.",
			"The reply is a model's opinion of text that may be wrong or misleading: check what matters.",
			"A failed call was retried already. After a rate or usage limit, the script's later calls are refused.",
		},
		Parameters:   map[string]any{"type": "object", "properties": params, "required": []string{"prompt"}},
		OutputSchema: llmOutputSchema,
		Parallel:     true,
		Execute: func(ctx context.Context, id string, args map[string]any, _ func(agent.ToolResult)) (agent.ToolResult, error) {
			req, err := parseLLMRequest(args, models)
			if err != nil {
				return agent.ToolResult{}, err
			}
			script := scriptOf(id)
			if why := stops.reason(script); why != "" {
				return agent.ToolResult{}, fmt.Errorf("not called: an earlier model call in this script hit a limit (%s)", why)
			}
			res, err := s.callLLM(ctx, req)
			stops.note(script, err)
			return res, err
		},
	}
}

// scriptModelParams is params with the choice of models, if there is one.
func scriptModelParams(models []string, params map[string]any) map[string]any {
	if len(models) > 0 {
		m := typed("string", "Another model to use instead of the default, such as one the user asks for (optional)")
		m["enum"] = slices.Clone(models)
		params["model"] = m
	}
	return params
}

// scriptOf is the script's own call id, which may have a / too, given that of
// a call it made.
func scriptOf(id string) string { return id[:max(0, strings.LastIndexByte(id, '/'))] }

// scriptStops is what the latest script has used up: that it hit a
// provider's limit, so its remaining calls do not each find out for
// themselves, and how many agents it started. Scripts run one at a time.
type scriptStops struct {
	mu     sync.Mutex
	script string
	why    string
	agents int
}

// useLocked turns to script, forgetting the one before.
func (l *scriptStops) useLocked(script string) {
	if l.script != script {
		l.script, l.why, l.agents = script, "", 0
	}
}

// note takes in how one of script's model calls ended.
func (l *scriptStops) note(script string, err error) {
	var failed *modelCallError
	if !errors.As(err, &failed) || failed.kind != agent.ErrorRateLimit && failed.kind != agent.ErrorQuota {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.useLocked(script)
	l.why = failed.msg
}

// startAgent counts an agent script starts, and reports whether it may.
func (l *scriptStops) startAgent(script string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.useLocked(script)
	l.agents++
	return l.agents <= subagentsPerScript
}

func (l *scriptStops) reason(script string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.script != script {
		return ""
	}
	return l.why
}

type llmRequest struct {
	prompt, system, model string
	schema                map[string]any // an object's; nil for text
	wrapped               bool           // schema holds the caller's under "value"
}

func parseLLMRequest(args map[string]any, models []string) (llmRequest, error) {
	var r llmRequest
	for _, arg := range []struct {
		name string
		dst  *string
	}{{"prompt", &r.prompt}, {"system", &r.system}, {"model", &r.model}, {"label", new(string)}} {
		v, ok := args[arg.name]
		if !ok || v == nil {
			continue
		}
		text, ok := v.(string)
		if !ok {
			return r, fmt.Errorf("argument %q must be a string", arg.name)
		}
		*arg.dst = text
	}
	if strings.TrimSpace(r.prompt) == "" {
		return r, errors.New(`argument "prompt" is required`)
	}
	if r.model != "" && !slices.Contains(models, r.model) {
		if len(models) == 0 {
			return r, errors.New("scripts cannot choose the model: leave model out")
		}
		return r, fmt.Errorf("model %q is not one scripts may use: leave it out, or pick from %s", r.model, strings.Join(models, ", "))
	}
	if v, ok := args["schema"]; ok && v != nil {
		schema, ok := v.(map[string]any)
		if !ok || len(schema) == 0 {
			return r, errors.New(`argument "schema" must be a JSON Schema object`)
		}
		r.schema = schema
		if schema["type"] != "object" {
			// A tool's arguments are an object, so anything else goes in one.
			inner := maps.Clone(schema)
			r.schema, r.wrapped = object(map[string]any{"value": inner}, "value"), true
			// These belong at the root: references look for definitions there.
			for _, key := range []string{"$schema", "$defs", "definitions"} {
				if v, ok := schema[key]; ok {
					r.schema[key] = v
					delete(inner, key)
				}
			}
		}
	}
	return r, nil
}

// scriptModel is the provider, model id and thinking level for a script's
// model call: ref, else the one set for scripts, else the session's. Such
// calls are many and small, so they think little, and not at all where the
// session's do not.
func (s *Session) scriptModel(ref string) (agent.Provider, string, string, error) {
	s.mu.Lock()
	runtime, model, pc, thinking := s.runtime, s.model, s.provider, s.thinking
	if ref == "" {
		ref = s.scriptModelSet
	}
	s.mu.Unlock()
	if ref == "" {
		if thinking != "off" && thinking != "" {
			thinking = pc.lightThinking()
		}
		return runtime, model, thinking, nil
	}
	return s.scriptModelFor(ref)
}

// scriptModelFor is scriptModel for a model that is not simply the
// session's.
func (s *Session) scriptModelFor(ref string) (agent.Provider, string, string, error) {
	thinking := s.ThinkingLevel()
	pc, model, err := s.settings.ResolveModel(s.currentProviderRef(ref))
	if err != nil {
		return nil, "", "", fmt.Errorf("model %q: %w", ref, err)
	}
	if rc := pc.ReportsCost; s.limits.MaxCostUSD > 0 && (rc == nil || !*rc) {
		return nil, "", "", fmt.Errorf("model %q: %w", ref, ErrCostNotReported)
	}
	runtime, err := s.scriptProvider(pc, model)
	if err != nil {
		return nil, "", "", fmt.Errorf("model %q: %w", ref, err)
	}
	if thinking != "off" || !slices.Contains(pc.ThinkingLevels, "off") {
		thinking = pc.lightThinking()
	}
	return runtime, model, thinking, nil
}

// ScriptModel is the model scripts' model calls use unless they name
// another, as "provider/model", or "" for the session's own.
func (s *Session) ScriptModel() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scriptModelSet
}

// DescribeScriptModel is ScriptModel in words.
func (s *Session) DescribeScriptModel() string {
	if ref := s.ScriptModel(); ref != "" {
		return "scripts' model calls use " + ref
	}
	return "scripts' model calls use the session's model, " + s.Provider().Name + "/" + s.Model()
}

// SetScriptModel sets the model scripts' model calls use from the next one
// on, for this session: "provider/model", a model of the current provider,
// or part of the name of just one of those and Settings.ScriptModels. ""
// goes back to the session's own model, whichever that is at the time. It is
// for the user to call, never the model.
func (s *Session) SetScriptModel(ref string) error {
	ref = strings.TrimSpace(ref)
	if ref != "" {
		full, err := s.matchScriptModel(ref)
		if err != nil {
			return err
		}
		if _, _, _, err := s.scriptModelFor(full); err != nil {
			return err
		}
		ref = full
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scriptModelSet = ref
	return nil
}

// matchScriptModel is ref as "provider/model". Where ref names neither a
// provider nor a model the current one lists, it must be part of the name of
// just one model known here, or the whole of it. Unlike SetModel it does not
// try an unknown name on the default provider: that would come to light only
// when a script's calls fail.
func (s *Session) matchScriptModel(ref string) (string, error) {
	current, providers := s.Provider(), s.settings.ProviderConfigs()
	name, _, slash := strings.Cut(ref, "/")
	if _, known := providers[name]; slash && known {
		pc, model, err := s.settings.ResolveModel(ref)
		return pc.Name + "/" + model, err
	}
	if current.lists(ref) {
		return current.Name + "/" + ref, nil
	}

	var known []string
	add := func(pc ProviderConfig, model string) {
		if model != "" && pc.checkChat(model) == nil {
			known = append(known, pc.Name+"/"+model)
		}
	}
	for _, m := range s.settings.ScriptModels {
		if pc, model, err := s.settings.ResolveModel(s.currentProviderRef(m)); err == nil {
			add(pc, model)
		}
	}
	for _, id := range slices.Concat(current.Models, current.ResponsesModels, current.GoogleModels, current.AnthropicModels, []string{current.DefaultModel}) {
		add(current, id)
	}
	live, _ := cachedModelInfo(current) // what its endpoint lists, once fetched
	for _, m := range live {
		add(current, m.ID)
	}
	return pickModel(ref, known)
}

// pickModel is the one of known, each "provider/model", whose model ref is
// the name of or, failing that, part of the name of.
func pickModel(ref string, known []string) (string, error) {
	var part, whole []string
	want := strings.ToLower(ref)
	for _, full := range known {
		_, model, _ := strings.Cut(full, "/")
		id := strings.ToLower(model)
		if !strings.Contains(id, want) || slices.Contains(part, full) {
			continue
		}
		part = append(part, full)
		if id == want {
			whole = append(whole, full)
		}
	}
	found := part
	if len(whole) > 0 {
		found = whole
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("no model matches %q: give it as provider/model", ref)
	case 1:
		return found[0], nil
	}
	return "", fmt.Errorf("%q matches several models: %s", ref, strings.Join(found, ", "))
}

// scriptProvider is the runtime provider for a model the user listed. It is
// kept for the session, as a provider learns what its endpoint takes.
func (s *Session) scriptProvider(pc ProviderConfig, model string) (agent.Provider, error) {
	key := pc.Name + "/" + model
	s.mu.Lock()
	p := s.scriptProviders[key]
	s.mu.Unlock()
	if p != nil {
		return p, nil
	}
	p, err := pc.NewProvider(model)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if first := s.scriptProviders[key]; first != nil { // made by a call alongside
		return first, nil
	}
	if s.scriptProviders == nil {
		s.scriptProviders = map[string]agent.Provider{}
	}
	s.scriptProviders[key] = p
	return p, nil
}

// lightThinking is the least thinking the provider has that is still some,
// else none, else its default.
func (pc ProviderConfig) lightThinking() string {
	for _, level := range []string{"low", "minimal", "off"} {
		if slices.Contains(pc.ThinkingLevels, level) {
			return level
		}
	}
	return pc.ValidThinking("")
}

func (s *Session) callLLM(ctx context.Context, r llmRequest) (agent.ToolResult, error) {
	provider, model, thinking, err := s.scriptModel(r.model)
	if err != nil {
		return agent.ToolResult{}, err
	}
	req := agent.Request{
		Model:         model,
		System:        llmSystem,
		SessionID:     s.sessionID,
		Messages:      []agent.Message{agent.NewUserText(r.prompt)},
		ThinkingLevel: thinking,
	}
	if r.system != "" {
		req.System = r.system
	}
	attempts := 1
	if r.schema != nil {
		attempts = llmAnswerAttempts
		req.System += "\n\nGive the result by calling " + llmAnswerTool + "; what you write outside that call is not read."
		req.Tools = []*agent.Tool{{Name: llmAnswerTool, Description: "Give the result.", Parameters: r.schema}}
	}
	details := llmDetails{Model: model}
	for attempt := 1; ; attempt++ {
		if s.budget.Load().overCost() {
			return agent.ToolResult{}, errors.New("not called: the run has reached its cost limit")
		}
		reply, err := s.streamRetrying(ctx, provider, req, func(string) {}, func() {})
		if ctx.Err() != nil {
			return agent.ToolResult{}, ctx.Err()
		}
		if err != nil {
			return agent.ToolResult{}, err
		}
		details.CostUSD += reply.Usage.Cost.Total
		if reply.StopReason == agent.StopLength {
			return agent.ToolResult{}, errors.New("the reply was cut off at the model's output limit: ask for less in one call")
		}
		if r.schema == nil {
			text := strings.TrimSpace(reply.Text())
			if text == "" {
				return agent.ToolResult{}, errors.New("the model replied with nothing")
			}
			res := agent.TextResult(text)
			res.Details = details
			return res, nil
		}
		value, problems := r.answer(reply)
		if len(problems) == 0 {
			details.Value = &value
			raw, err := json.Marshal(value)
			if err != nil {
				return agent.ToolResult{}, err
			}
			res := agent.TextResult(string(raw))
			res.Details = details
			return res, nil
		}
		wrong := "- " + strings.Join(problems, "\n- ")
		if attempt == attempts {
			return agent.ToolResult{}, fmt.Errorf("no answer fit the schema in %d tries; the last one's problems:\n%s", attempts, wrong)
		}
		req.Messages = append(req.Messages, reply)
		req.Messages = append(req.Messages, correction(reply, "The answer does not fit:\n"+wrong+"\nFix this and call "+llmAnswerTool+" again.")...)
	}
}

// answer is the data reply gives, or what is wrong with it. A model that
// writes the JSON out instead of calling the tool is understood too.
func (r llmRequest) answer(reply *agent.AssistantMessage) (value any, problems []string) {
	var candidates []any
	for _, c := range reply.ToolCalls() {
		if c.Name != llmAnswerTool {
			continue
		}
		args := c.Arguments
		if args == nil {
			args = map[string]any{}
		}
		candidates = append(candidates, args)
	}
	if len(candidates) == 0 {
		var v any
		if json.Unmarshal([]byte(unfence(reply.Text())), &v) != nil {
			return nil, []string{llmAnswerTool + " was not called"}
		}
		if m, ok := v.(map[string]any); r.wrapped && (!ok || len(schemaErrors("answer", r.schema, m)) > 0) {
			v = map[string]any{"value": v}
		}
		candidates = append(candidates, v)
	}
	for i, v := range candidates {
		errs := schemaErrors("answer", r.schema, v)
		if len(errs) == 0 {
			if r.wrapped {
				v = v.(map[string]any)["value"]
			}
			return v, nil
		}
		if i == 0 {
			problems = errs
		}
	}
	return nil, problems
}

// unfence is text without a Markdown code fence around all of it.
func unfence(text string) string {
	text = strings.TrimSpace(text)
	if body, ok := strings.CutPrefix(text, "```"); ok {
		if _, body, ok = strings.Cut(body, "\n"); ok {
			return strings.TrimSuffix(strings.TrimSpace(body), "```")
		}
	}
	return text
}

// correction tells the model what is wrong with reply: as the result of
// every call it made, which providers require, or as a message if none.
func correction(reply *agent.AssistantMessage, text string) []agent.Message {
	var out []agent.Message
	for _, c := range reply.ToolCalls() {
		out = append(out, &agent.ToolResultMessage{
			ToolCallID: c.ID, ToolName: c.Name, IsError: true,
			Content: []agent.Content{&agent.TextContent{Text: text}}, Timestamp: time.Now().UnixMilli(),
		})
	}
	if out == nil {
		out = append(out, agent.NewUserText(text))
	}
	return out
}
