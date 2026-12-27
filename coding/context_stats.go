package coding

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/ddombrow/malachi/agent"
)

// Context measurement.
//
// Compaction's ceiling used to be a fixed byte count, on the assumption that
// bytes convert to tokens at some fixed rate. They do not: JSON and source code
// are denser than prose, and the rate differs per model. Rather than guess,
// this samples what the provider actually reported for each request and
// derives the conversion factor from the deltas between consecutive requests,
// where the change is dominated by the tool output that was just added.
//
// The numbers exist to answer two questions: how much of the context window
// tool output occupies, and whether the ceiling is ever the binding
// constraint. They are reported by /ctx and appended to the diagnostics log.

const (
	// ctxSampleRing is how many requests are kept for the delta measurement.
	// Old samples only matter for the ratio, and the ratio converges fast.
	ctxSampleRing = 64
	// minRatioDeltaBytes is the smallest change in tool output worth using
	// for a ratio sample. Below it the delta in tokens is dominated by the
	// user's prompt and the assistant's own reply.
	minRatioDeltaBytes = 8 * 1024
	// fallbackCharsPerToken is only used to show a share before anything has
	// been measured, and is never used to make a decision.
	fallbackCharsPerToken = 3.5
)

// ctxSample is one request as the provider saw it and as we measured it.
type ctxSample struct {
	PromptTokens int64
	ToolBytes    int
	Trimmed      bool
}

// ContextStats reports the measured shape of a session's context. Every field
// is observed; nothing here is estimated from a character count except
// ToolShare, and only until a real ratio exists.
type ContextStats struct {
	Samples int // requests measured
	// PromptTokens is what the provider read for the last request, cache
	// included. Input alone undercounts, and the cached prefix is most of a
	// normal session.
	PromptTokens int64
	PeakPrompt   int64   // highest prompt size seen
	ToolBytes    int     // tool-result bytes carried by the last request
	Trimmed      bool    // whether the last request trimmed tool output
	Trims        uint64  // passes so far
	Ratio        float64 // measured tokens per byte of tool output; 0 until known
	Ratios       int     // how many deltas the ratio is based on
	LimitErrors  int     // requests rejected for exceeding the context window
	// EstimatedPrompt sizes the conversation as it stands, without a request
	// having been sent. A resumed session knows it is already large before the
	// provider has confirmed anything, and a blank gauge until the first reply
	// hides exactly the situation the gauge exists to warn about. It is held
	// apart from PromptTokens so an estimate can never be read as a
	// measurement.
	EstimatedPrompt   int64
	EstimatedToolByte int
	// Window is the context window the session is configured against, filled
	// in by the session so a readout can catch it being wrong.
	Window int
	// Stale is set when a compaction replaced the conversation the last
	// measurement describes. Until the provider measures again, the estimate
	// is the honest figure: the measurement is of a conversation that no
	// longer exists.
	Stale bool
}

// EffectivePrompt is the context figure to show: what the provider charged for
// once it has said, and the local estimate before that.
func (c ContextStats) EffectivePrompt() int64 {
	if c.Samples > 0 && !c.Stale {
		return c.PromptTokens
	}
	return c.EstimatedPrompt
}

// PromptEstimated reports that EffectivePrompt is a local estimate, so a
// readout can say so rather than implying the provider agreed.
func (c ContextStats) PromptEstimated() bool {
	return (c.Samples == 0 || c.Stale) && c.EstimatedPrompt > 0
}

// ToolTokens is the tool output in the last request, converted with the
// measured ratio. Before anything has been measured it falls back to a
// documented guess, which ContextLine flags as unmeasured.
func (c ContextStats) ToolTokens() int64 {
	if c.Ratio > 0 {
		return int64(float64(c.ToolBytes) * c.Ratio)
	}
	return int64(float64(c.ToolBytes) / fallbackCharsPerToken)
}

// ToolShare is the fraction of the last request that was tool output. It is
// derived here rather than carried as a field, so it cannot go stale against
// the two numbers it comes from.
func (c ContextStats) ToolShare() float64 {
	if c.PromptTokens <= 0 {
		return 0
	}
	return float64(c.ToolTokens()) / float64(c.PromptTokens)
}

type ctxSampler struct {
	mu      sync.Mutex
	ring    []ctxSample
	stats   ContextStats
	lastSeq uint64 // trim Seq already accounted for
	// last is the reply the last measurement came with, and lastFixed the
	// size of the system prompt and tool definitions its request carried.
	last      *agent.AssistantMessage
	lastFixed int
}

func newCtxSampler() *ctxSampler { return &ctxSampler{ring: make([]ctxSample, 0, ctxSampleRing)} }

// observe folds one finished assistant message into the measurement. It runs
// synchronously from the harness dispatch, before the next request is
// prepared, so the preparer's tool bytes belong to the request the usage
// describes.
func (sm *ctxSampler) observe(m *agent.AssistantMessage, toolBytes int, trimSeq uint64, fixed int) {
	if m.Usage.PromptTokens() <= 0 {
		return // providers that report no usage give us nothing to measure
	}
	trimmed := trimSeq > sm.lastSeq
	sm.lastSeq = trimSeq

	sm.mu.Lock()
	defer sm.mu.Unlock()

	prompt := m.Usage.PromptTokens()
	sm.ring = append(sm.ring, ctxSample{PromptTokens: prompt, ToolBytes: toolBytes, Trimmed: trimmed})
	if len(sm.ring) > ctxSampleRing {
		sm.ring = sm.ring[len(sm.ring)-ctxSampleRing:]
	}

	sm.last, sm.lastFixed = m, fixed
	sm.stats.Samples++
	sm.stats.Stale = false
	sm.stats.PromptTokens = prompt
	sm.stats.ToolBytes = toolBytes
	sm.stats.Trimmed = trimmed
	sm.stats.Trims = trimSeq
	if prompt > sm.stats.PeakPrompt {
		sm.stats.PeakPrompt = prompt
	}
	if isContextLimit(m) {
		sm.stats.LimitErrors++
	}

	ratios := make([]float64, 0, len(sm.ring))
	for i := 1; i < len(sm.ring); i++ {
		dBytes := sm.ring[i].ToolBytes - sm.ring[i-1].ToolBytes
		dTokens := sm.ring[i].PromptTokens - sm.ring[i-1].PromptTokens
		if dBytes < minRatioDeltaBytes || dTokens <= 0 {
			continue
		}
		ratios = append(ratios, float64(dTokens)/float64(dBytes))
	}
	if len(ratios) > 0 {
		sort.Float64s(ratios)
		sm.stats.Ratio = ratios[len(ratios)/2] // median: one odd request should not move it
		sm.stats.Ratios = len(ratios)
	}
}

// estimate records a locally sized request. It never touches Samples or any
// measured field, so the first real usage replaces it rather than averaging
// with it.
func (sm *ctxSampler) estimate(prompt, toolBytes int64) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.stats.EstimatedPrompt, sm.stats.EstimatedToolByte = prompt, int(toolBytes)
}

// compacted marks the last measurement as describing a conversation that a
// compaction has since replaced.
func (sm *ctxSampler) compacted() {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.stats.Stale = sm.stats.Samples > 0
}

// modelChanged marks the last measurement as another model's: it counts
// tokens its own way, and may be sent images and reasoning the last was not.
// The ratio goes too, being the last model's.
func (sm *ctxSampler) modelChanged() {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.stats.Stale = sm.stats.Samples > 0
	sm.stats.Ratio, sm.stats.Ratios = 0, 0
	sm.ring = sm.ring[:0]
}

// measured is the last measurement's reply and the size of its request's
// system prompt and tool definitions; nil when there is none, or it no longer
// describes the conversation.
func (sm *ctxSampler) measured() (last *agent.AssistantMessage, fixed int) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.stats.Stale {
		return nil, 0
	}
	return sm.last, sm.lastFixed
}

func (sm *ctxSampler) get() ContextStats {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.stats
}

// estimatedContextLine is the readout before anything has been sent. A resumed
// session has a size whether or not the provider has confirmed one, and the
// estimate is labelled as an estimate on every line so it is never mistaken
// for a measurement.
func estimatedContextLine(model string, c ContextStats) string {
	var b strings.Builder
	fmt.Fprintf(&b, "context: %s\n  last request   none sent yet in this session", model)
	fmt.Fprintf(&b, "\n  estimated      ≈ %s of context, %s of it tool output",
		tokenCount(c.EstimatedPrompt), byteCount(c.EstimatedToolByte))
	if c.EstimatedToolByte > 0 {
		share := 0.0
		if c.EstimatedPrompt > 0 {
			share = float64(c.EstimatedToolByte) / float64(c.EstimatedPrompt)
		}
		fmt.Fprintf(&b, " (%.0f%%)", share*100)
	}
	if c.Ratio > 0 {
		fmt.Fprintf(&b, "\n  conversion     %.2f tokens per byte, the measured rate",
			c.Ratio)
	} else {
		fmt.Fprintf(&b, "\n  conversion     %.1f chars per token, a guess until a request has been measured",
			fallbackCharsPerToken)
	}
	if c.Window > 0 && c.EstimatedPrompt > int64(c.Window) {
		fmt.Fprintf(&b, "\n  window         ESTIMATED AT %s OF A %s WINDOW — compact before sending",
			tokenCount(c.EstimatedPrompt), tokenCount(int64(c.Window)))
	}
	fmt.Fprintf(&b, "\n  requests       0 measured")
	return b.String()
}

// isContextLimit reports whether a failed assistant message is the provider
// rejecting the request for size.
func isContextLimit(m *agent.AssistantMessage) bool {
	return agent.Classify(m) == agent.ErrorContextLimit
}

// contextReserveTokens is headroom kept for the next response and for the
// provider's own framing; tau reserves the same amount.
const contextReserveTokens = 16_000

// minToolBudgetTokens is the floor on how much tool output is always left
// visible. Below this, trimming costs more detail than the space saves.
const minToolBudgetTokens = 8_000

// toolOutputBudgetBytes derives the ceiling on context-visible tool output from
// what the provider actually reports, rather than from a fixed byte count.
//
// Everything except tool output — system prompt, tool definitions, the
// conversation — is already known as tokens, because the provider
// counted it. What is left of the window after that, and after a reserve for
// the reply, is what tool output may have. It is converted to bytes with the
// measured ratio so the ceiling tracks the model's real density.
//
// It returns defaultToolResultBudget when there is nothing to measure yet: an
// unmeasured session should keep the old behaviour rather than a guess.
func toolOutputBudgetBytes(window int, inputTokens int, toolTokens int, ratio float64) int {
	if window <= 0 || inputTokens <= 0 || ratio <= 0 {
		return defaultToolResultBudget
	}
	other := inputTokens - toolTokens
	free := window - contextReserveTokens - other
	if free < minToolBudgetTokens {
		return defaultToolResultBudget
	}
	// The derived allowance may grow with the context window, but never above
	// the default ceiling: keeping old tool output around costs tokens on every
	// subsequent request even when the model has plenty of context left.
	budget := int(float64(free) / ratio)
	return min(max(budget, 1), defaultToolResultBudget)
}

// exceedsConfiguredWindow reports whether the provider accepted a request
// larger than the configured window, which can only mean contextWindow is set
// too low: the request succeeded. This is the only reliable way to learn a
// model's real window, since no API reports it.
func exceedsConfiguredWindow(c ContextStats) bool {
	if c.Window <= 0 || c.Samples == 0 {
		return false
	}
	return c.PeakPrompt > int64(c.Window)
}

// ContextLine renders the measurement for /ctx in the TUI's plain style.
func ContextLine(model string, c ContextStats) string {
	if c.Samples == 0 || c.Stale {
		if !c.PromptEstimated() {
			return "no usage reported yet — this provider does not send token counts"
		}
		return estimatedContextLine(model, c)
	}
	var b strings.Builder
	peak := ""
	if c.PeakPrompt > c.PromptTokens {
		peak = fmt.Sprintf(" (peak %s)", tokenCount(c.PeakPrompt))
	}
	fmt.Fprintf(&b, "context: %s\n  last request   %s%s", model, tokenCount(c.PromptTokens), peak)
	fmt.Fprintf(&b, "\n  tool output    %s ≈ %s (%.0f%% of the request)",
		byteCount(c.ToolBytes), tokenCount(c.ToolTokens()), c.ToolShare()*100)
	// What is left is the system prompt, the tool definitions and the
	// conversation. Nothing trims the conversation, which is why /trim can
	// report nothing to do while the request is enormous.
	fmt.Fprintf(&b, "\n  everything else %s (system prompt, tool definitions, conversation)",
		tokenCount(c.PromptTokens-c.ToolTokens()))
	if c.Ratio > 0 {
		fmt.Fprintf(&b, "\n  measured       %.2f tokens per byte of tool output (%d deltas)",
			c.Ratio, c.Ratios)
	} else {
		fmt.Fprintf(&b, "\n  measured       not yet — need %s of tool output between two requests",
			byteCount(minRatioDeltaBytes))
	}
	trims := "none"
	if c.Trims > 0 {
		trims = fmt.Sprintf("%d passes", c.Trims)
		if c.Trimmed {
			trims += " (the last request was one)"
		}
	}
	fmt.Fprintf(&b, "\n  trims          %s", trims)
	fmt.Fprintf(&b, "\n  limit errors   %d", c.LimitErrors)
	fmt.Fprintf(&b, "\n  requests       %d measured", c.Samples)
	if exceedsConfiguredWindow(c) {
		fmt.Fprintf(&b, "\n  window         CONFIGURED AT %s BUT %s WAS ACCEPTED — set contextWindow",
			tokenCount(int64(c.Window)), tokenCount(c.PeakPrompt))
	}
	return b.String()
}

func tokenCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

func byteCount(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f kB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// fixedBytes is what every request carries besides messages.
func fixedBytes(system string, tools []*agent.Tool) int {
	return len(system) + toolDefinitionBytes(tools)
}

// toolDefinitionBytes is the size of the tool definitions as a request
// carries them. agent.Tool itself cannot be marshalled (Execute is a func),
// so this encodes the part that goes on the wire: name, description and
// parameter schema, in the function envelope the provider sends.
func toolDefinitionBytes(tools []*agent.Tool) int {
	n := 0
	for _, t := range tools {
		raw, err := json.Marshal(map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Parameters,
			},
		})
		if err == nil {
			n += len(raw)
		}
	}
	return n
}

// estimatePromptTokens sizes a request that has not been sent. Everything the
// wire would carry is counted — system prompt, tool definitions, conversation —
// and converted with the measured tokens-per-byte once one exists, falling back
// to a documented guess before that.
//
// It is close to the accounting the provider uses on the measured side: the
// request as JSON, not the visible text, less what is not charged for (see
// sizeOf). Guessing from rendered characters
// would systematically undercount, because escaped quotes and tool-result
// framing are most of what makes a large tool result large.
func estimatePromptTokens(system string, tools []*agent.Tool, messages []agent.Message, ratio float64) (prompt int64, toolBytes int64) {
	var sizes messageSizes
	return sizes.estimate(fixedBytes(system, tools), messages, ratio)
}

// imageBytes is what an image counts for: it costs by its dimensions, some
// 1,600 tokens at most, however long its encoding is.
const imageBytes = int(1600 * fallbackCharsPerToken)

// sizeOf measures the part of m a provider charges for: its role and content
// as JSON. The rest is malachi's own record of it (usage, timing, a result's
// details), and a signature is opaque data that stands for reasoning of which
// little or nothing is charged again, though it runs to kilobytes.
func sizeOf(m agent.Message) (size messageSize, ok bool) {
	extra := 0
	slim := func(content []agent.Content) []agent.Content {
		out := make([]agent.Content, 0, len(content))
		for _, c := range content {
			switch v := c.(type) {
			case *agent.TextContent:
				out = append(out, &agent.TextContent{Text: v.Text})
			case *agent.ThinkingContent:
				if v.Thinking != "" {
					out = append(out, &agent.ThinkingContent{Thinking: v.Thinking})
				}
			case *agent.ToolCall:
				call := *v
				call.ThoughtSignature = ""
				out = append(out, &call)
			case *agent.ImageContent:
				extra += imageBytes
			default:
				out = append(out, c)
			}
		}
		return out
	}
	var charged any = m
	switch v := m.(type) {
	case *agent.AssistantMessage:
		charged = map[string]any{"role": "assistant", "content": slim(v.Content)}
	case *agent.ToolResultMessage:
		charged = map[string]any{"role": "tool", "id": v.ToolCallID, "content": slim(v.Content)}
		size.tool = true
	case *agent.UserMessage:
		if v.Content.Blocks != nil {
			charged = map[string]any{"role": "user", "content": slim(v.Content.Blocks)}
		}
	}
	raw, err := json.Marshal(charged)
	if err != nil {
		return size, false
	}
	size.bytes = len(raw) + extra
	return size, true
}

// since sizes the next request from the provider's count of the last one:
// that, the reply to it, and an estimate of what came after. last is that
// reply, and grown how many bytes the system prompt and tools have gained
// since its request. ok is false when last is not in messages, or when more
// is taken off for what is gone than the provider counted for all of it.
func (c *messageSizes) since(last *agent.AssistantMessage, grown int, messages []agent.Message, ratio float64) (prompt int64, ok bool) {
	at := len(messages) - 1
	for ; at >= 0; at-- {
		if m, is := messages[at].(*agent.AssistantMessage); is && m == last {
			break
		}
	}
	if at < 0 {
		return 0, false
	}
	if ratio <= 0 {
		ratio = 1 / fallbackCharsPerToken
	}
	bytes := grown
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range messages[at+1:] {
		size, ok := c.sizes[m]
		if !ok {
			size, _ = sizeOf(m)
		}
		bytes += size.bytes
	}
	prompt = last.Usage.PromptTokens() + last.Usage.Output + int64(float64(bytes)*ratio)
	return prompt, prompt > 0
}

// messageSizes remembers how many bytes each message takes as JSON. Messages
// are immutable once they are in the transcript, so a size measured once stays
// right; a session estimates its context every turn, and without this it
// marshals the whole transcript each time for the sake of the few messages
// added since. The cache follows the transcript: a message no longer passed in
// (a compaction replaced it) is forgotten.
type messageSizes struct {
	mu         sync.Mutex
	sizes      map[agent.Message]messageSize
	lastPrefix []agent.Message
	lastTotal  int
	lastTool   int
}

// messageSizesSlack is how far the cache may run ahead of the transcript before
// it is rebuilt: enough that small transcripts never rebuild.
const messageSizesSlack = 64

type messageSize struct {
	bytes int
	tool  bool
}

// estimate is estimatePromptTokens with the message sizes cached, given
// fixedBytes of the system prompt and tools.
func (c *messageSizes) estimate(fixed int, messages []agent.Message, ratio float64) (prompt int64, toolBytes int64) {
	total, tool := c.measure(messages)
	total += fixed
	perToken := ratio
	if perToken <= 0 {
		perToken = 1 / fallbackCharsPerToken
	}
	return int64(float64(total) * perToken), int64(float64(tool) * perToken)
}

// measure totals the JSON bytes of messages, and of the tool results among
// them, marshalling only those not already measured. For the usual append-only
// transcript, a linear prefix check avoids per-message map lookups. The map is
// rebuilt from the live messages only once it holds well more than they need,
// so a normal turn allocates nothing.
func (c *messageSizes) measure(messages []agent.Message) (total, tool int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sizes == nil {
		c.sizes = make(map[agent.Message]messageSize, len(messages))
	}
	// Fast path: when messages extends the previous prefix (or matches it
	// exactly), reuse the running totals and only measure the new tail.
	if len(c.lastPrefix) > 0 && len(messages) >= len(c.lastPrefix) {
		same := true
		for i, prev := range c.lastPrefix {
			if !sameMessage(prev, messages[i]) {
				same = false
				break
			}
		}
		if same {
			total, tool = c.lastTotal, c.lastTool
			if len(messages) > len(c.lastPrefix) {
				for _, m := range messages[len(c.lastPrefix):] {
					sz, ok := c.sizes[m]
					if !ok {
						sz, ok = sizeOf(m)
						if !ok {
							continue
						}
						c.sizes[m] = sz
					}
					total += sz.bytes
					if sz.tool {
						tool += sz.bytes
					}
				}
				c.lastPrefix = append(c.lastPrefix, messages[len(c.lastPrefix):]...)
				c.lastTotal, c.lastTool = total, tool
			}
			return total, tool
		}
	}
	for _, m := range messages {
		sz, ok := c.sizes[m]
		if !ok {
			sz, ok = sizeOf(m)
			if !ok {
				continue
			}
			c.sizes[m] = sz
		}
		total += sz.bytes
		if sz.tool {
			tool += sz.bytes
		}
	}
	if len(c.sizes) > 2*len(messages)+messageSizesSlack {
		live := make(map[agent.Message]messageSize, len(messages))
		for _, m := range messages {
			if sz, ok := c.sizes[m]; ok {
				live[m] = sz
			}
		}
		c.sizes = live
	}
	c.lastPrefix = append(c.lastPrefix[:0], messages...)
	c.lastTotal, c.lastTool = total, tool
	return total, tool
}
