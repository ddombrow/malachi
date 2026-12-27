package coding

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/ai"
	"github.com/ddombrow/malachi/ai/anthropic"
	"github.com/ddombrow/malachi/ai/bedrock"
	"github.com/ddombrow/malachi/ai/google"
	"github.com/ddombrow/malachi/ai/openai"
	"github.com/ddombrow/malachi/sandbox"
)

// ProviderConfig describes one model endpoint. Built-in presets can be
// overridden or extended field-by-field from settings.json.
type ProviderConfig struct {
	Name        string `json:"-"`
	DisplayName string `json:"displayName,omitempty"`
	API         string `json:"api,omitempty"`     // "openai-completions" (default), "anthropic-messages", "google-generative-ai" or "bedrock-converse-stream"
	WireAPI     string `json:"wireApi,omitempty"` // "responses" or "chat-completions"; empty selects automatically
	BaseURL     string `json:"baseUrl,omitempty"`
	// Region is the AWS region of a Bedrock provider whose baseUrl is unset;
	// empty uses AWS_REGION, then AWS_DEFAULT_REGION, then us-east-1.
	Region        string            `json:"region,omitempty"`
	APIKey        string            `json:"apiKey,omitempty"`
	APIKeyEnv     string            `json:"apiKeyEnv,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
	SessionHeader string            `json:"sessionHeader,omitempty"` // header carrying the session id
	// ReportsCost says the endpoint puts each reply's cost in its usage,
	// as OpenCode (its list price) and OpenRouter (its charge) do, so
	// Usage.Cost is filled in. A gateway malachi reads the same way can
	// set it.
	ReportsCost *bool `json:"reportsCost,omitempty"`
	// StallTimeout is how many seconds the provider may send nothing before
	// a call is given up and made again; 0 is no limit. Unset is
	// ai.DefaultStallTimeout, or no limit on this computer, where a model
	// can take that long to read a prompt.
	StallTimeout *int `json:"stallTimeout,omitempty"`
	// ResponsesModels are served over the OpenAI Responses API (/responses)
	// instead of /chat/completions. A model the gateway refuses on chat with
	// "does not support this protocol" is moved there automatically too.
	ResponsesModels []string `json:"responsesModels,omitempty"`
	// GoogleModels are served over Google's Gemini API at GoogleBaseURL,
	// rather than over the provider's own API at BaseURL.
	GoogleModels  []string `json:"googleModels,omitempty"`
	GoogleBaseURL string   `json:"googleBaseUrl,omitempty"`
	// AnthropicModels are served over Anthropic's Messages API at
	// AnthropicBaseURL, rather than over the provider's own API at BaseURL.
	AnthropicModels  []string `json:"anthropicModels,omitempty"`
	AnthropicBaseURL string   `json:"anthropicBaseUrl,omitempty"`
	Models           []string `json:"models,omitempty"`
	DefaultModel     string   `json:"defaultModel,omitempty"`
	VisionModels     []string `json:"visionModels,omitempty"`
	ThinkingFormat   string   `json:"thinkingFormat,omitempty"`
	ThinkingLevels   []string `json:"thinkingLevels,omitempty"`
	DefaultThinking  string   `json:"defaultThinking,omitempty"`
	MaxTokens        int      `json:"maxTokens,omitempty"`
	// ContextWindow is the model's context window in tokens. It is the
	// denominator for the context gauge and the derived tool-output ceiling,
	// so /ctx shows the resulting budget: a wrong value here shows up as a
	// budget that does not match the model.
	ContextWindow int `json:"contextWindow,omitempty"`
	// ContextWindows gives individual models' windows, for providers that
	// serve models of different sizes. An entry wins over what the
	// endpoint's model list reports and over ContextWindow.
	ContextWindows map[string]int `json:"contextWindows,omitempty"`

	// EmbeddingModels and DecisionModels are the provider's models that are
	// not for chat: they turn text into vectors (NewEmbedder) or answer
	// typed questions (NewDecider). A session refuses them, as it does any
	// model the endpoint's list types as embedding or decision.
	EmbeddingModels []string `json:"embeddingModels,omitempty"`
	DecisionModels  []string `json:"decisionModels,omitempty"`
	// EmbeddingsBaseURL serves /embeddings, when that is not BaseURL.
	EmbeddingsBaseURL string `json:"embeddingsBaseUrl,omitempty"`
	// DecisionsBaseURL serves the System One API (/systemone) for decision
	// models. Empty means the provider has none.
	DecisionsBaseURL string `json:"decisionsBaseUrl,omitempty"`
}

// Settings is ~/.malachi/settings.json.
type Settings struct {
	DefaultProvider string `json:"defaultProvider,omitempty"`
	DefaultModel    string `json:"defaultModel,omitempty"`
	ThinkingLevel   string `json:"thinkingLevel,omitempty"`
	// CommandEnvAllowlist names extra parent environment variables passed to
	// model-run commands. Built-in safe variables are allowed separately.
	CommandEnvAllowlist []string `json:"commandEnvAllowlist,omitempty"`
	AppendSystemPrompt  string   `json:"appendSystemPrompt,omitempty"`
	// Skills are more skill directories (or SKILL.md files) to load, after
	// the project's .agents/skills and ~/.agents/skills. Relative paths
	// resolve against the working directory.
	Skills []string `json:"skills,omitempty"`
	Icons  string   `json:"icons,omitempty"` // TUI icon set: "emoji" (default) or "dots"
	// Notify tells the user, through the terminal, when a run ends or the
	// agent asks something while the terminal is not focused, and tells the
	// terminal what the session is doing (OSC 7501); nil means on.
	Notify *bool `json:"notify,omitempty"`
	// BashTimeoutSeconds bounds a command the model gives no timeout for:
	// 0 means the default (600), -1 means no limit.
	BashTimeoutSeconds int    `json:"bashTimeoutSeconds,omitempty"`
	ProjectTrust       string `json:"projectTrust,omitempty"` // "ask" (default), "always", or "never"
	// CodeMode offers the script tool; nil means on.
	CodeMode *bool `json:"codeMode,omitempty"`
	// ExploreInScripts, with code mode on, offers read, grep and glob only
	// through scripts, so the model explores by writing them.
	ExploreInScripts bool `json:"exploreInScripts,omitempty"`
	// StrictCodeMode, with code mode on, offers only the script tool: every
	// other tool, git included, is reached through scripts. It wins over
	// ExploreInScripts.
	StrictCodeMode bool `json:"strictCodeMode,omitempty"`
	// PlanMode starts sessions in plan mode: the agent may investigate, but
	// nothing can change the workspace. See Session.SetPlanMode.
	PlanMode bool `json:"planMode,omitempty"`
	// ScriptModel is the model ("provider/model") a script's llm and agent
	// calls use. Empty means the session's. See Session.SetScriptModel.
	ScriptModel string `json:"scriptModel,omitempty"`
	// ScriptModels are the models ("provider/model") a script's llm and
	// agent calls may name instead of that one. Empty means scripts cannot
	// choose.
	ScriptModels []string `json:"scriptModels,omitempty"`
	// DecisionModel is the decision model ("provider/model") scripts' decide
	// calls ask. Empty means scripts have no decide tool. See
	// Session.SetDecisionModel.
	DecisionModel string `json:"decisionModel,omitempty"`
	// TrimToolOutput replaces old tool output in requests with a marker
	// whenever it passes a ceiling. Off, it is trimmed only by /trim.
	TrimToolOutput bool `json:"trimToolOutput,omitempty"`
	// AutoCompactReserveTokens is the headroom automatic compaction keeps
	// below the context window, for the reply and what follows. 0 means the
	// default: an eighth of the window, at least 16,000 tokens.
	AutoCompactReserveTokens int             `json:"autoCompactReserveTokens,omitempty"`
	Sandbox                  SandboxSettings `json:"sandbox,omitzero"`
	// Limits bound each run in print and RPC modes; flags override them.
	Limits    LimitSettings             `json:"limits,omitzero"`
	Goal      GoalSettings              `json:"goal,omitzero"`
	ACP       ACPSettings               `json:"acp,omitzero"`
	Providers map[string]ProviderConfig `json:"providers,omitempty"`
}

// GoalSettings configure autonomous goal mode (/goal).
type GoalSettings struct {
	// MaxCycles caps continuation cycles before a goal pauses automatically.
	// 0 means DefaultGoalMaxCycles (25).
	MaxCycles int `json:"maxCycles,omitempty"`
	// MaxStalledCycles pauses a goal after this many consecutive cycles with
	// no observable progress. 0 means DefaultGoalMaxStalledCycles (3).
	MaxStalledCycles int `json:"maxStalledCycles,omitempty"`
	// ReviewerModel optionally names a "provider/model" or "model" to judge
	// goal progress in place of the session's active model.
	ReviewerModel string `json:"reviewerModel,omitempty"`
}

// ACPSettings configure the ACP agent mode (-mode acp).
type ACPSettings struct {
	// EditorMCPServers accepts the stdio MCP servers an ACP client passes
	// with a session, under mcp.json's rules. Off, they are ignored.
	EditorMCPServers bool `json:"editorMcpServers,omitempty"`
}

// NotifyEnabled reports whether the TUI may notify the user.
func (s Settings) NotifyEnabled() bool { return s.Notify == nil || *s.Notify }

// CodeModeSetting is the code mode settings give a new session.
func (s Settings) CodeModeSetting() string {
	switch {
	case !s.CodeModeEnabled():
		return CodeModeOff
	case s.StrictCodeMode:
		return CodeModeStrict
	case s.ExploreInScripts:
		return CodeModeExplore
	}
	return CodeModeOn
}

// CodeModeEnabled reports whether the script tool is offered.
func (s *Settings) CodeModeEnabled() bool { return s.CodeMode == nil || *s.CodeMode }

// TrustPolicyOrDefault is the configured policy, defaulting to asking.
func (s *Settings) TrustPolicyOrDefault() TrustPolicy {
	switch TrustPolicy(s.ProjectTrust) {
	case TrustAlways:
		return TrustAlways
	case TrustNever:
		return TrustNever
	default:
		return TrustAsk
	}
}

var standardThinking = []string{"off", "minimal", "low", "medium", "high", "xhigh"}

// defaultContextWindow is deliberately conservative: a provider that accepts
// less than this exists, while one that accepts more just trims later than it
// needs to.
const defaultContextWindow = 128_000

// ContextWindowTokens is the provider's context window, or the default when
// the configuration does not say.
func (pc ProviderConfig) ContextWindowTokens() int {
	if pc.ContextWindow > 0 {
		return pc.ContextWindow
	}
	return defaultContextWindow
}

// BuiltinProviders are presets that work with only an API key.
func BuiltinProviders() map[string]ProviderConfig {
	yes := true // fresh for each call, so no caller can change another's
	return map[string]ProviderConfig{
		"opencode-go": {
			DisplayName: "OpenCode Go",
			API:         openai.API,
			BaseURL:     "https://opencode.ai/zen/go/v1",
			APIKeyEnv:   "OPENCODE_API_KEY",
			// Required by OpenCode Go for routing and prompt caching:
			// https://opencode.ai/docs/go/#where-can-i-use-it
			SessionHeader: "x-opencode-session",
			ReportsCost:   &yes,
			// Served only over /responses, per https://opencode.ai/docs/go/.
			ResponsesModels: []string{
				"gpt-6-luna", "gpt-5.6-luna", "grok-4.7", "grok-4.6",
				"muse-spark-1.3-contributor", "muse-spark-1.2-contributor",
				"muse-ember-1.1", "subq-savant-1.4-free",
			},
			Models: []string{
				"deepseek-v4-flash", "deepseek-v4-pro", "glm-5.1", "glm-5.2", "kimi-k2.6", "kimi-k2.7-code",
				"mimo-v2.5", "mimo-v2.5-pro", "minimax-m2.7", "minimax-m3", "qwen3.6-plus", "qwen3.7-max", "qwen3.7-plus",
				// Native to Google's and Anthropic's APIs (GoogleModels,
				// AnthropicModels).
				"gemini-4-argon", "claude-haiku-5-5",
			},
			DefaultModel: "grok-4.7",
			// OpenCode serves Gemini natively over Google's API and Claude,
			// Qwen and MiniMax models over Anthropic's Messages API.
			GoogleModels:     []string{"gemini-4-argon"},
			GoogleBaseURL:    "https://opencode.ai/inference/go/google/v1beta",
			AnthropicModels:  []string{"claude-haiku-5-5", "minimax-m3", "qwen4-max", "qwen3.8-max", "qwen3.8-flash", "qwen3.7-plus"},
			AnthropicBaseURL: "https://opencode.ai/inference/go/anthropic/v1",
			// Per https://opencode.ai/docs/go/, which serves these from
			// inference/go rather than zen/go.
			EmbeddingModels:   []string{"gemini-embedding-2", "qwen3-embedding-8b", "text-embedding-3-small"},
			EmbeddingsBaseURL: "https://opencode.ai/inference/go/openai/v1",
			DecisionModels:    []string{"gemini-decision-1", "gemini-decision-2", "gpt-6-luna-decision", "jev-1.14"},
			DecisionsBaseURL:  "https://opencode.ai/inference/go/systemone/v1",
			VisionModels: []string{"kimi-k2.6", "kimi-k2.7-code", "mimo-v2.5", "minimax-m3", "qwen3.6-plus", "qwen3.7-plus",
				"grok-4.7", "gpt-6-luna", "gemini-4-argon", "claude-haiku-5-5"},
			ThinkingFormat:  openai.ThinkingOpenAI,
			ThinkingLevels:  standardThinking,
			DefaultThinking: "medium",
		},
		"opencode": {
			// OpenCode Console (formerly Zen): pay-as-you-go from a prepaid
			// balance, on the same OPENCODE_API_KEY as Go.
			// https://opencode.ai/docs/zen/
			DisplayName:   "OpenCode Console",
			API:           openai.API,
			BaseURL:       "https://opencode.ai/inference/openai/v1",
			APIKeyEnv:     "OPENCODE_API_KEY",
			SessionHeader: "x-opencode-session",
			ReportsCost:   &yes,
			// GPT, Grok and Muse are served only over /responses. A newer
			// one missing here moves there on the gateway's refusal.
			ResponsesModels: []string{
				"gpt-6.3-astra", "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-sol", "gpt-6-luna",
				"gpt-5.5", "gpt-5.4-mini", "gpt-5.4-nano", "gpt-5.3-codex",
				"grok-4.7", "grok-build-0.1", "muse-wonder-1.0", "muse-spark-1.3", "muse-ember-1.0",
			},
			// Claude and some Qwen models are listed for Anthropic's API;
			// the gateway serves them on /chat/completions too.
			Models: []string{
				"claude-sonnet-5-5", "claude-opus-5-5", "claude-fable-5-2", "claude-haiku-5-5",
				"deepseek-v4-pro", "deepseek-v4.1-flash", "glm-5.3", "glm-5.3-flash", "kimi-k3", "kimi-k3.1-pro",
				"minimax-m3", "mistral-large-4", "qwen3.8-max", "qwen3.8-flash",
				"gemini-4-neon", "gemini-4-hydrogen", "gemini-3.8-flash",
			},
			DefaultModel:  "claude-sonnet-5-5",
			GoogleModels:  []string{"gemini-4-neon", "gemini-4-hydrogen", "gemini-4-carbon", "gemini-4-argon", "gemini-3.8-flash", "gemini-3.5-flash-lite"},
			GoogleBaseURL: "https://opencode.ai/inference/google/v1beta",
			AnthropicModels: []string{
				"claude-sonnet-5-5", "claude-opus-5-5", "claude-fable-5-2", "claude-haiku-5-5",
				"claude-sonnet-5", "claude-opus-5", "claude-fable-5-1", "claude-fable-5",
				"claude-opus-4-8", "claude-opus-4-7", "claude-opus-4-6", "claude-sonnet-4-6",
				"claude-opus-4-5", "claude-haiku-4-5",
				"qwen3.8-flash", "qwen3.6-plus", "qwen3.5-plus",
			},
			AnthropicBaseURL: "https://opencode.ai/inference/anthropic/v1",
			EmbeddingModels: []string{"text-embedding-3-small", "text-embedding-3-large", "gemini-embedding-2",
				"qwen3-embedding-8b", "voyage-4", "voyage-code-4"},
			DecisionModels:   []string{"jev-1.14", "gemini-decision-1", "gemini-decision-2", "gpt-6-luna-decision"},
			DecisionsBaseURL: "https://opencode.ai/inference/systemone/v1",
			// Every preset but deepseek-v4-pro and glm-5.3; a model the
			// endpoint's list says takes images is taken to as well.
			VisionModels: []string{"claude-sonnet-5-5", "claude-opus-5-5", "claude-fable-5-2", "claude-haiku-5-5",
				"deepseek-v4.1-flash", "glm-5.3-flash", "kimi-k3", "kimi-k3.1-pro", "minimax-m3", "mistral-large-4",
				"qwen3.8-max", "qwen3.8-flash", "gemini-4-neon", "gemini-4-hydrogen", "gemini-4-carbon", "gemini-4-argon",
				"gemini-3.8-flash", "gemini-3.5-flash-lite",
				"gpt-6.3-astra", "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-sol", "gpt-6-luna", "gpt-5.5", "gpt-5.4-mini",
				"gpt-5.4-nano", "gpt-5.3-codex", "grok-4.7", "grok-build-0.1", "muse-wonder-1.0", "muse-spark-1.3", "muse-ember-1.0"},
			ThinkingFormat:  openai.ThinkingOpenAI,
			ThinkingLevels:  standardThinking,
			DefaultThinking: "medium",
		},
		"amazon-bedrock": {
			DisplayName: "Amazon Bedrock",
			API:         bedrock.API,
			// A Bedrock API key: https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys.html
			APIKeyEnv:       "AWS_BEARER_TOKEN_BEDROCK",
			ThinkingLevels:  standardThinking,
			DefaultThinking: "medium",
		},
		"openai": {
			DisplayName:     "OpenAI",
			API:             openai.API,
			BaseURL:         "https://api.openai.com/v1",
			APIKeyEnv:       "OPENAI_API_KEY",
			DefaultModel:    "gpt-5.1",
			ThinkingFormat:  openai.ThinkingOpenAI,
			ThinkingLevels:  standardThinking,
			DefaultThinking: "medium",
		},
		"openrouter": {
			DisplayName:     "OpenRouter",
			API:             openai.API,
			BaseURL:         "https://openrouter.ai/api/v1",
			APIKeyEnv:       "OPENROUTER_API_KEY",
			ReportsCost:     &yes,
			ThinkingFormat:  openai.ThinkingOpenRouter,
			ThinkingLevels:  standardThinking,
			DefaultThinking: "medium",
		},
		"ollama": {
			DisplayName:    "Ollama",
			API:            openai.API,
			BaseURL:        "http://localhost:11434/v1",
			ThinkingFormat: openai.ThinkingOpenAI,
			ThinkingLevels: []string{"off"},
		},
	}
}

// Version is malachi's version, shown by -version and sent in the
// User-Agent. In order of precedence it comes from:
//
//   - the linker, as the Taskfile builds it from git describe:
//     -ldflags "-X github.com/ddombrow/malachi/coding.Version=..."
//   - the Go build info: the module version for go install ...@v0.1.0, or a
//     VCS-derived version for a build inside a checkout;
//   - "dev", when neither is available.
var Version = ""

// UserAgent identifies malachi to providers, as gateways like OpenCode Go
// require a client-specific agent rather than a generic HTTP library name.
var UserAgent string

func init() {
	info, ok := debug.ReadBuildInfo()
	Version = resolveVersion(Version, info, ok)
	UserAgent = "malachi/" + Version
}

// resolveVersion picks the version to report; see Version.
func resolveVersion(stamped string, info *debug.BuildInfo, ok bool) string {
	if stamped != "" {
		return stamped
	}
	// "(devel)" is what Go reports when it knows nothing: a build outside
	// any module version and without VCS information.
	if ok && info != nil && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

// Home returns malachi's state directory: $MALACHI_HOME or ~/.malachi.
func Home() string {
	if h := os.Getenv("MALACHI_HOME"); h != "" {
		return h
	}
	if h, err := os.UserHomeDir(); err == nil {
		return filepath.Join(h, ".malachi")
	}
	return ".malachi"
}

// LoadSettings reads home/settings.json; a missing file yields defaults.
func LoadSettings(home string) (*Settings, error) {
	s := &Settings{}
	data, err := os.ReadFile(filepath.Join(home, "settings.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("settings.json: %w", err)
	}
	return s, nil
}

// SandboxSettings configure the sandbox around commands and file tools. They
// are read only from malachi's home, which the sandbox hides, so a project
// cannot widen its own sandbox.
type SandboxSettings struct {
	Enabled     *bool `json:"enabled,omitempty"` // default true
	Network     *bool `json:"network,omitempty"` // default false
	UnixSockets bool  `json:"unixSockets,omitempty"`
	// GPU lets commands use the graphics processor off screen: its drivers
	// on macOS, its render nodes on Linux. Off by default, since it opens a
	// large part of the kernel.
	GPU bool `json:"gpu,omitempty"`
	// PTY lets commands create pseudo-terminals (script, tmux). On macOS
	// that also opens your other terminal windows to them, so it is off by
	// default. On Linux they get a set of their own instead, at the price
	// of running in a user namespace, where files that are not yours appear
	// owned by nobody; that is why it is off by default there.
	PTY bool `json:"pty,omitempty"`
	// Loopback gives commands, with the network off, a loopback interface,
	// for test suites and dev servers. On Linux it is their own, and on
	// unless set to false: a test that cannot reach its own server on
	// localhost is a surprise, and the loopback reaches nothing else. On
	// macOS it is the host's, reaching every local service, so it takes
	// true to have it. Set to true, malachi also says where it cannot be
	// had, or what it opens. See sandbox.Policy.
	Loopback *bool `json:"loopback,omitempty"`
	// Services are system services commands may reach beyond the built-in
	// ones, by exact name (macOS; nothing on Linux). Each acts outside
	// the sandbox for a command, so list only what a tool you use needs.
	Services      []string `json:"services,omitempty"`
	WritableRoots []string `json:"writableRoots,omitempty"`
	ReadableRoots []string `json:"readableRoots,omitempty"`
	HiddenPaths   []string `json:"hiddenPaths,omitempty"`
	// UnhiddenPaths make default hidden paths readable again, for a build
	// that needs one (Maven's settings.xml for a private repository). They
	// cannot unhide malachi's home or an entry of HiddenPaths.
	UnhiddenPaths []string `json:"unhiddenPaths,omitempty"`
	// ReadAnywhere lets commands and file tools read your whole home
	// directory, hidden paths aside, instead of only the project and the
	// readable roots.
	ReadAnywhere bool `json:"readAnywhere,omitempty"`
	// FetchHosts limits the fetch tool to these hosts ("*.example.com" for
	// subdomains); empty allows any public host while the network is on.
	FetchHosts []string `json:"fetchHosts,omitempty"`
	// VM runs shell commands and background jobs in a Linux VM of the
	// session's own (libkrun's, on macOS and Linux), which sees only
	// the project and the roots granted here or this session. VMImage is
	// the image it is made from; the default has bash and git and no
	// compilers. Experimental.
	VM      bool   `json:"vm,omitempty"`
	VMImage string `json:"vmImage,omitempty"`
	// VMInPlace has the VM work on the project itself rather than a clone:
	// nothing is synced or held, and the repository's git directories are
	// read-only in the VM. For a project that is already a throwaway copy
	// (a worktree an orchestrator owns, commits in and checks itself).
	VMInPlace bool `json:"vmInPlace,omitempty"`
	// VMReview holds every change the session makes in VM mode until you
	// apply it (/review switches it for a session). VMHeldPaths add to the
	// paths whose changes always wait for you (DefaultHeldPaths); outside
	// VM mode, changes to them are reported (projectwatch.go).
	VMReview    bool     `json:"vmReview,omitempty"`
	VMHeldPaths []string `json:"vmHeldPaths,omitempty"`
	// VMSetup are commands run as root, with the network, on VMImage to
	// make the image the VM runs, once: the toolchains your projects need
	// ("apt-get update && apt-get install -y golang"). VMVolumes are
	// folders, relative to the project, that get a disk of the VM's own,
	// kept between sessions, besides those found (node_modules and its
	// kin). VMProjects sets these, and the image, for one project, by its
	// path.
	VMSetup    []string                     `json:"vmSetup,omitempty"`
	VMVolumes  []string                     `json:"vmVolumes,omitempty"`
	VMProjects map[string]VMProjectSettings `json:"vmProjects,omitempty"`
	// Credentials are headers the VM's proxy adds to requests for you, so
	// commands there use them without holding them (CredentialSetting).
	Credentials []CredentialSetting `json:"credentials,omitempty"`
}

// SandboxConfig is the sandbox these settings describe for a project in cwd,
// with malachi's home hidden. Paths may start with ~.
func (s *Settings) SandboxConfig(cwd, home string) sandbox.Config {
	sb := s.Sandbox
	expand := func(paths []string) []string {
		var out []string
		for _, p := range paths {
			out = append(out, resolvePath(cwd, p))
		}
		return out
	}
	// malachi's own cache holds the script interpreter compiled to machine
	// code, which malachi loads and runs. It sits in the user's cache
	// directory, parts of which commands may write, so it is
	// hidden like malachi's home: a command that could replace it would be
	// running code in malachi itself.
	hidden := expand(sb.HiddenPaths)
	if dir, err := os.UserCacheDir(); err == nil {
		hidden = append(hidden, filepath.Join(dir, "malachi"))
	}
	return sandbox.Config{
		Disabled:      sb.Enabled != nil && !*sb.Enabled,
		NoNet:         sb.Network == nil || !*sb.Network, // off unless asked for
		Loopback:      sb.Loopback == nil || *sb.Loopback,
		LoopbackAsked: sb.Loopback != nil && *sb.Loopback,
		UnixSockets:   sb.UnixSockets,
		GPU:           sb.GPU,
		PTY:           sb.PTY,
		Services:      sb.Services,
		Cwd:           cwd,
		Home:          home,
		Writable:      expand(sb.WritableRoots),
		Readable:      expand(sb.ReadableRoots),
		Hidden:        hidden,
		Unhidden:      expand(sb.UnhiddenPaths),
		ReadAnywhere:  sb.ReadAnywhere,
		VM:            sb.VM,
		VMImage:       sb.VMImage,
		VMInPlace:     sb.VMInPlace,
	}
}

// ToolOptions turns settings into options for the coding tools.
func (s *Settings) ToolOptions() ToolOptions {
	o := ToolOptions{HideEnv: DotEnvKeys(), AllowEnv: slices.Clone(s.CommandEnvAllowlist), FetchHosts: slices.Clone(s.Sandbox.FetchHosts)}
	for _, pc := range s.ProviderConfigs() {
		if pc.APIKeyEnv != "" {
			o.HideEnv = append(o.HideEnv, pc.APIKeyEnv)
		}
		o.HideEnv = append(o.HideEnv, referencedEnvNames(pc.APIKey)...)
	}
	for _, c := range s.Sandbox.Credentials { // the proxy holds them, commands do not
		o.HideEnv = append(o.HideEnv, referencedEnvNames(c.Value)...)
	}
	switch {
	case s.BashTimeoutSeconds < 0:
		o.BashTimeout = -1
	case s.BashTimeoutSeconds > 0:
		o.BashTimeout = time.Duration(s.BashTimeoutSeconds) * time.Second
	}
	return o
}

// referencedEnvNames returns variables expanded in a configured API key, so
// an API key written as "$TOKEN" does not become visible to shell commands.
func referencedEnvNames(s string) []string {
	var names []string
	seen := map[string]bool{}
	os.Expand(s, func(name string) string {
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
		return ""
	})
	return names
}

// ProviderConfigs merges settings over the built-in presets.
func (s *Settings) ProviderConfigs() map[string]ProviderConfig {
	out := BuiltinProviders()
	for name, o := range s.Providers {
		base := out[name]
		mergeProvider(&base, o)
		if base.API == "" {
			base.API = openai.API
		}
		out[name] = base
	}
	for name, pc := range out {
		pc.Name = name
		out[name] = pc
	}
	return out
}

func mergeProvider(dst *ProviderConfig, o ProviderConfig) {
	set := func(d *string, v string) {
		if v != "" {
			*d = v
		}
	}
	set(&dst.DisplayName, o.DisplayName)
	set(&dst.API, o.API)
	set(&dst.WireAPI, o.WireAPI)
	set(&dst.BaseURL, o.BaseURL)
	set(&dst.APIKey, o.APIKey)
	set(&dst.APIKeyEnv, o.APIKeyEnv)
	set(&dst.SessionHeader, o.SessionHeader)
	if o.ReportsCost != nil {
		dst.ReportsCost = o.ReportsCost
	}
	if o.StallTimeout != nil {
		dst.StallTimeout = o.StallTimeout
	}
	set(&dst.DefaultModel, o.DefaultModel)
	set(&dst.ThinkingFormat, o.ThinkingFormat)
	set(&dst.DefaultThinking, o.DefaultThinking)
	set(&dst.Region, o.Region)
	set(&dst.GoogleBaseURL, o.GoogleBaseURL)
	if o.GoogleModels != nil {
		dst.GoogleModels = o.GoogleModels
	}
	set(&dst.AnthropicBaseURL, o.AnthropicBaseURL)
	if o.AnthropicModels != nil {
		dst.AnthropicModels = o.AnthropicModels
	}
	set(&dst.EmbeddingsBaseURL, o.EmbeddingsBaseURL)
	set(&dst.DecisionsBaseURL, o.DecisionsBaseURL)
	if o.EmbeddingModels != nil {
		dst.EmbeddingModels = o.EmbeddingModels
	}
	if o.DecisionModels != nil {
		dst.DecisionModels = o.DecisionModels
	}
	if o.Models != nil {
		dst.Models = o.Models
	}
	if o.VisionModels != nil {
		dst.VisionModels = o.VisionModels
	}
	if o.ResponsesModels != nil {
		dst.ResponsesModels = o.ResponsesModels
	}
	if o.ThinkingLevels != nil {
		dst.ThinkingLevels = o.ThinkingLevels
	}
	if o.Headers != nil {
		if dst.Headers == nil {
			dst.Headers = map[string]string{}
		}
		maps.Copy(dst.Headers, o.Headers)
	}
	if o.MaxTokens != 0 {
		dst.MaxTokens = o.MaxTokens
	}
	if o.ContextWindow != 0 {
		dst.ContextWindow = o.ContextWindow
	}
	if o.ContextWindows != nil {
		windows := maps.Clone(dst.ContextWindows)
		if windows == nil {
			windows = map[string]int{}
		}
		maps.Copy(windows, o.ContextWindows)
		dst.ContextWindows = windows
	}
}

// ResolveModel turns a user reference into (provider, model). Accepted forms:
// "provider/model", "model" (searched across provider model lists, default
// provider first), "provider/" or "" (provider/default model).
func (s *Settings) ResolveModel(ref string) (ProviderConfig, string, error) {
	providers := s.ProviderConfigs()
	defProvider := s.DefaultProvider
	if defProvider == "" {
		defProvider = "opencode-go"
	}
	if ref == "" {
		ref = s.DefaultModel
		if ref != "" && !strings.Contains(ref, "/") {
			ref = defProvider + "/" + ref
		}
	}
	if ref == "" {
		ref = defProvider + "/"
	}

	if name, model, ok := strings.Cut(ref, "/"); ok {
		if pc, found := providers[name]; found {
			if model == "" {
				model = pc.DefaultModel
			}
			if model == "" {
				return pc, "", fmt.Errorf("provider %s has no default model; use --model %s/<model>", name, name)
			}
			return pc, model, nil
		}
		// Not a provider prefix: the model id itself may contain '/', as on
		// OpenRouter.
	}

	names := slices.Sorted(maps.Keys(providers))
	sort.SliceStable(names, func(i, j int) bool { return names[i] == defProvider && names[j] != defProvider })
	for _, name := range names {
		pc := providers[name]
		if slices.Contains(pc.Models, ref) || slices.Contains(pc.EmbeddingModels, ref) || slices.Contains(pc.DecisionModels, ref) {
			return pc, ref, nil
		}
	}
	return providers[defProvider], ref, nil
}

// ResolveAPIKey returns the configured key, reading the env var when set.
func (pc ProviderConfig) ResolveAPIKey() (string, error) {
	if pc.APIKey != "" {
		return os.ExpandEnv(pc.APIKey), nil
	}
	if pc.APIKeyEnv == "" {
		return "", nil // local endpoints
	}
	if k := os.Getenv(pc.APIKeyEnv); k != "" {
		return k, nil
	}
	return "", &MissingKeyError{Env: pc.APIKeyEnv, Provider: pc.Name}
}

// MissingKeyError is a provider's API key not being set. A program that
// keeps its own secrets can tell it apart with errors.As and say where its
// keys go.
type MissingKeyError struct {
	Env      string // the variable that holds the key, such as OPENCODE_API_KEY
	Provider string
}

func (e *MissingKeyError) Error() string {
	return fmt.Sprintf("%s is not set (needed for provider %s); export it or add it to %s",
		e.Env, e.Provider, filepath.Join(Home(), ".env"))
}

// NewProvider builds the runtime provider for pc and model.
func (pc ProviderConfig) NewProvider(model string) (agent.Provider, error) {
	if err := pc.checkChat(model); err != nil {
		return nil, err
	}
	key, err := pc.ResolveAPIKey()
	if err != nil {
		return nil, err
	}
	if slices.Contains(pc.GoogleModels, model) {
		if pc.GoogleBaseURL == "" {
			return nil, fmt.Errorf("provider %s lists %s in googleModels but sets no googleBaseUrl", pc.Name, model)
		}
		return pc.googleProvider(pc.GoogleBaseURL, key, model), nil
	}
	if slices.Contains(pc.AnthropicModels, model) {
		if pc.AnthropicBaseURL == "" {
			return nil, fmt.Errorf("provider %s lists %s in anthropicModels but sets no anthropicBaseUrl", pc.Name, model)
		}
		return pc.anthropicProvider(pc.AnthropicBaseURL, key, model), nil
	}
	if pc.WireAPI == "" {
		switch pc.recommendedAPI(model) {
		case "generate-content", "interactions":
			// The list also offers generate-content at the same base URL
			// for Gemini, the protocol the Google client speaks.
			if pc.GoogleBaseURL != "" {
				return pc.googleProvider(pc.GoogleBaseURL, key, model), nil
			}
		case "messages":
			if pc.AnthropicBaseURL != "" {
				return pc.anthropicProvider(pc.AnthropicBaseURL, key, model), nil
			}
		}
	}
	switch pc.API {
	case anthropic.API:
		return pc.anthropicProvider(pc.BaseURL, key, model), nil
	case google.API:
		return pc.googleProvider(pc.BaseURL, key, model), nil
	case bedrock.API:
		return bedrock.New(bedrock.Config{
			Name:      pc.Name,
			BaseURL:   pc.BedrockBaseURL(),
			APIKey:    key,
			Headers:   pc.Headers,
			UserAgent: UserAgent,
			MaxTokens: pc.MaxTokens,
			// Claude and Nova take images; other models, when listed.
			HTTPClient: pc.httpClient(pc.BedrockBaseURL()),
			SupportsImages: slices.Contains(pc.VisionModels, model) ||
				strings.Contains(model, "anthropic.claude") || strings.Contains(model, "amazon.nova"),
		}), nil
	case "", openai.API:
		if pc.WireAPI != "" && pc.WireAPI != openai.WireAPIResponses && pc.WireAPI != openai.WireAPIChatCompletions {
			return nil, fmt.Errorf("provider %s: unsupported wireApi %q (want %q or %q)", pc.Name, pc.WireAPI, openai.WireAPIResponses, openai.WireAPIChatCompletions)
		}
		return openai.New(openai.Config{
			Name:            pc.Name,
			BaseURL:         pc.BaseURL,
			APIKey:          key,
			Headers:         pc.Headers,
			SessionHeader:   pc.SessionHeader,
			ResponsesModels: pc.ResponsesModels,
			UsesResponses:   pc.usesResponses,
			UserAgent:       UserAgent,
			WireAPI:         pc.WireAPI,
			ThinkingFormat:  pc.ThinkingFormat,
			MaxTokens:       pc.MaxTokens,
			TakesImages:     func() bool { return pc.TakesImages(model) },
			HTTPClient:      pc.httpClient(pc.BaseURL),
		}), nil
	}
	return nil, fmt.Errorf("provider %s: unsupported api %q", pc.Name, pc.API)
}

// httpClient is the client for calls to baseURL, with the provider's stall
// timeout.
func (pc ProviderConfig) httpClient(baseURL string) *http.Client {
	stall := time.Duration(0)
	switch {
	case pc.StallTimeout != nil && *pc.StallTimeout > 0:
		stall = time.Duration(*pc.StallTimeout) * time.Second
	case pc.StallTimeout != nil || isLoopbackURL(baseURL):
		stall = -1
	}
	return ai.NewHTTPClient(stall)
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return strings.EqualFold(u.Hostname(), "localhost") || ip != nil && ip.IsLoopback()
}

// BedrockBaseURL is a Bedrock provider's runtime endpoint: its baseUrl, else
// the one for its region.
func (pc ProviderConfig) BedrockBaseURL() string {
	if pc.BaseURL != "" {
		return pc.BaseURL
	}
	region := pc.Region
	for _, env := range []string{"AWS_REGION", "AWS_DEFAULT_REGION"} {
		if region == "" {
			region = os.Getenv(env)
		}
	}
	if region == "" {
		region = "us-east-1"
	}
	return bedrock.BaseURL(region)
}

func (pc ProviderConfig) googleProvider(baseURL, key, model string) agent.Provider {
	return google.New(google.Config{
		Name:          pc.Name,
		BaseURL:       baseURL,
		APIKey:        key,
		Headers:       pc.Headers,
		SessionHeader: pc.SessionHeader,
		UserAgent:     UserAgent,
		MaxTokens:     pc.MaxTokens,
		TakesImages:   func() bool { return pc.TakesImages(model) },
		HTTPClient:    pc.httpClient(baseURL),
	})
}

func (pc ProviderConfig) anthropicProvider(baseURL, key, model string) agent.Provider {
	return anthropic.New(anthropic.Config{
		Name:          pc.Name,
		BaseURL:       baseURL,
		APIKey:        key,
		Headers:       pc.Headers,
		SessionHeader: pc.SessionHeader,
		UserAgent:     UserAgent,
		MaxTokens:     pc.MaxTokens,
		TakesImages:   func() bool { return pc.TakesImages(model) },
		HTTPClient:    pc.httpClient(baseURL),
	})
}

// ModelAPI reports the wire API name pc uses for chat model, taking per-model
// lists, wireApi and the endpoint's recommended_api into account.
func (pc ProviderConfig) ModelAPI(model string) string {
	switch {
	case slices.Contains(pc.GoogleModels, model):
		return google.API
	case slices.Contains(pc.AnthropicModels, model):
		return anthropic.API
	}
	if pc.WireAPI == "" {
		switch pc.recommendedAPI(model) {
		case "generate-content", "interactions":
			if pc.GoogleBaseURL != "" {
				return google.API
			}
		case "messages":
			if pc.AnthropicBaseURL != "" {
				return anthropic.API
			}
		}
	}
	if pc.API != "" && pc.API != openai.API {
		return pc.API
	}
	if pc.WireAPI == openai.WireAPIResponses || (pc.WireAPI == "" && (slices.Contains(pc.ResponsesModels, model) || pc.usesResponses(model))) {
		return openai.ResponsesAPI
	}
	return openai.API
}

// ValidThinking normalizes a requested level against what the provider
// supports, falling back to its default.
func (pc ProviderConfig) ValidThinking(level string) string {
	if level != "" && (len(pc.ThinkingLevels) == 0 || slices.Contains(pc.ThinkingLevels, level)) {
		return level
	}
	if pc.DefaultThinking != "" {
		return pc.DefaultThinking
	}
	return "off"
}
