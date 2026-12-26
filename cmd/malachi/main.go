// Command malachi is a terminal coding agent.
//
//	malachi                      interactive TUI
//	malachi -p "fix the tests"   print mode: run one prompt and exit
//	echo "..." | malachi -p      prompt from stdin
//	malachi -exec -- make check  run a command under the sandbox, no model
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/ddombrow/malachi/acp"
	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/coding"
	"github.com/ddombrow/malachi/rpc"
	"github.com/ddombrow/malachi/sandbox"
	"github.com/ddombrow/malachi/tui"
)

func main() {
	// A sandboxed command on Linux starts as this binary in helper mode; it
	// must confine itself before anything else runs.
	sandbox.MaybeRunHelper()
	if err := sandbox.ProtectProcess(); err != nil {
		fmt.Fprintln(os.Stderr, "malachi: cannot protect process environment from child commands:", err)
		os.Exit(1)
	}
	os.Exit(recoverAndRun(run))
}

// recoverAndRun turns a panic anywhere outside the TUI's own handler into a
// logged crash and a non-zero exit, instead of a trace that scrolls away.
func recoverAndRun(fn func() int) (code int) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		path := coding.NewDiagnostics(coding.Home()).LogPanic("main", r, debug.Stack())
		fmt.Fprintf(os.Stderr, "malachi: internal error (logged to %s): %v\n", path, r)
		code = 1
	}()
	return fn()
}

func run() int {
	var (
		printMode   = flag.Bool("p", false, "print mode: run the prompt non-interactively and exit")
		model       = flag.String("model", "", `model as "provider/model" or "model" (default from settings, else opencode-go/grok-4.7)`)
		thinking    = flag.String("thinking", "", "thinking level: off, minimal, low, medium, high, xhigh")
		cont        = flag.Bool("c", false, "continue the most recent session in this directory")
		resume      = flag.String("resume", "", "resume a session by file path or name prefix")
		noSession   = flag.Bool("no-session", false, "do not save the session to disk")
		mode        = flag.String("mode", "text", `"text" or "json" (one Pi-compatible event per line) for -p output, "rpc" to run headless: JSON commands on stdin, responses and events on stdout, or "acp" to serve an editor such as Zed over the Agent Client Protocol`)
		cwd         = flag.String("cwd", "", "working directory (default: current directory)")
		listModels  = flag.Bool("list-models", false, "list the models the provider currently serves and exit (with -model-type: every keyed provider's)")
		modelType   = flag.String("model-type", "", `with -list-models: "chat", "embedding" or "decision": list the models of that type that every provider whose key is set serves, as provider/model`)
		listSess    = flag.Bool("list-sessions", false, "list the sessions -resume and -c can pick in the working directory (or -cwd), newest first, and exit")
		version     = flag.Bool("version", false, "print the version and exit")
		trustFlag   = flag.String("trust", "", `project trust for this run: "yes" to load this directory's instruction files, "no" to withhold them`)
		networkSet  = flag.String("network", "", `"on" or "off": commands' network access in the sandbox for this run (default from settings: off)`)
		loopbackSet = flag.String("loopback", "", `"on" or "off": loopback access for sandboxed commands with the network off (default from settings: on; on macOS only when asked for, and shared with local services)`)
		codeModeSet = flag.String("code-mode", "", `"off", "on", "explore" (read, grep and glob only through scripts) or "strict" (only the script tool is offered; every other tool runs in scripts): the code mode sessions open in (default from settings: on)`)
		sandboxSet  = flag.String("sandbox", "", `"on", "off", "vm" or "vm-in-place" for this run (default from settings: on). Off lets commands and file tools reach everything you can; vm runs shell commands in a Linux VM that sees only a clone of the project (macOS and Linux, experimental); vm-in-place has the VM work on the project itself, its git directories read-only`)
		maxTurns    = flag.Int("max-turns", 0, "with -p or -mode rpc: stop each run after this many model turns, the last sent without tools so the model answers (default from settings' limits; 0: none)")
		maxTools    = flag.Int("max-tool-calls", 0, "with -p or -mode rpc: refuse tool calls past this many in a run, then give the model one turn to answer (default from settings' limits; 0: none)")
		maxCost     = flag.Float64("max-cost", 0, "with -p or -mode rpc: stop a run once the cost its provider reports reaches this many USD; a provider that reports no cost is refused (default from settings' limits; 0: none)")
		timeout     = flag.Duration("timeout", 0, "with -p or -mode rpc: stop a run after this long, such as 10m (default from settings' limits; 0: none). With -exec, -embed or -decide: stop the command or call after this long")
		roleFile    = flag.String("role", "", "a file whose text opens the system prompt in place of the coding assistant's; the tools, instruction files and guidelines still follow it")
		toolList    = flag.String("tools", "", `comma-separated built-in tools to offer: read, grep, glob, bash, fetch, edit, write, jobs, git, llm, agent, decide, question (default: all; "" for none). Code mode's script tool and MCP servers' tools are decided as usual (see -no-mcp), and a script can call only the tools offered`)
		noMCP       = flag.Bool("no-mcp", false, "start no MCP servers (mcp.json is not read), so the tools offered are only the built-in ones")
		answerFile  = flag.String("answer-schema", "", `with -p: a JSON Schema file (an object schema) for the run's result; the agent answers through a tool, and the answer, which fits the schema, is printed on stdout as JSON. The file may instead hold {"schema": ..., "tool": ..., "description": ...}`)
		goalText    = flag.String("goal", "", "autonomous goal objective: keep working until a reviewer confirms completion (or blocked/paused/limit). With -p, uses the prompt if given else the goal itself (exit 5 if blocked or paused); in TUI, sets and starts the goal")
		goalCycles  = flag.Int("goal-max-cycles", 0, "with -goal: max autonomous continuation cycles before pausing (default from settings, else 25)")
	)
	var readable, envNames, vmSetup stringList
	execMode := flag.Bool("exec", false, "run the command after -- under malachi's sandbox, without a model, and exit with its status (122: it succeeded in a VM, but changes were held; 124: timed out, 125: could not run it, 126: could not start it, 128+n: killed by signal n, 130: interrupted). It gets a private TMPDIR; the shared temp directories are read-only to it. With -sandbox vm it runs in a VM on a clone of the project, whose changes come back as a session's do. Takes -cwd, -sandbox (on or vm), -network, -loopback, -readable, -env and -timeout (default 10m)")
	embedMode := flag.Bool("embed", false, "print an embedding model's vectors (-model) for each argument, or for stdin as one text, as JSON: RPC's embed reply. Takes -model, -dimensions and -timeout (default 2m)")
	dimensions := flag.Int("dimensions", 0, "with -embed: shorten the vectors to this many dimensions, on models that support it")
	decideMode := flag.Bool("decide", false, "print a decision model's answers (-model) to -questions' questions about the state given as arguments or on stdin (sent as JSON when it is a JSON object or array), as JSON: RPC's decide reply. Takes -model, -questions and -timeout (default 2m)")
	questionsFile := flag.String("questions", "", `with -decide: a JSON file of named questions, such as {"ui": {"type": "yesNo", "instructions": "Does it change the UI?"}}; types are yesNo, choice (with options) and score (with levels)`)
	flag.Var(&readable, "readable", "with -exec: a directory the command may read besides the default ones; repeatable")
	flag.Var(&envNames, "env", "with -exec: an environment variable to pass to the command besides the default ones (API keys never pass); repeatable")
	flag.BoolVar(cont, "continue", false, "same as -c")
	vmReset := flag.Bool("vm-reset", false, "remove the volumes -sandbox vm keeps for this directory's project (its build folders and the VM's home, with their caches), or for -vm-volume-key's key, so the next session starts afresh, and exit")
	vmKey := flag.String("vm-volume-key", "", "in VM mode, keep the VM's volumes (build folders, its home) under this name instead of the project's path: an orchestrator's slot, say, so work in different directories shares warm volumes and work in parallel does not share any")
	execJSON := flag.Bool("json", false, "with -exec: print one JSON object on stdout when the command ends, holding its exit status, its stdout and stderr (up to 1 MiB each) and what malachi says, instead of passing the output through")
	vmImage := flag.String("vm-image", "", "in VM mode, the image the VM boots, in place of the one settings name (vmImage, vmProjects)")
	flag.Var(&vmSetup, "vm-setup", "in VM mode, a command run as root, with the network, on the image to make the one the VM boots, after the setup settings name (vmSetup, vmProjects); repeatable, in order")
	vmSeed := flag.String("vm-volume-seed", "", "in VM mode, start a volume that does not exist yet as a copy of the same volume of this key, if that one exists and no VM is using it (a copy-on-write copy on APFS, btrfs and XFS)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: malachi [flags] [prompt]\n\n")
		flag.PrintDefaults()
	}
	positional := parseInterspersed(os.Args[1:])
	vmOpts := coding.VMOptions{VolumeKey: *vmKey, VolumeSeed: *vmSeed, Image: *vmImage, Setup: vmSetup}
	if *version {
		fmt.Println("malachi", coding.Version)
		return 0
	}
	// Before anything that acts on another flag, or needs .env to load.
	if *listSess {
		others := otherFlags("list-sessions", "cwd")
		if len(positional) > 0 {
			others = append(others, "a prompt")
		}
		if len(others) > 0 {
			fmt.Fprintf(os.Stderr, "malachi: -list-sessions lists sessions and takes only -cwd, not %s\n", strings.Join(others, ", "))
			return 2
		}
		return listSessionsRun(*cwd)
	}
	if *vmReset {
		dir := *cwd
		if dir == "" {
			dir, _ = os.Getwd()
		}
		removed, err := coding.ResetVMVolumes(coding.Home(), dir, *vmKey)
		for _, name := range removed {
			fmt.Println("removed", name)
		}
		if len(removed) == 0 && err == nil {
			if *vmKey != "" {
				fmt.Println("no VM volumes are kept for this key")
			} else {
				fmt.Println("no VM volumes are kept for this project")
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "malachi:", err)
			return 1
		}
		return 0
	}
	switch *mode {
	case "text", "json", "rpc", "acp":
	default:
		fmt.Fprintf(os.Stderr, "malachi: unknown -mode %q (want text, json, rpc or acp)\n", *mode)
		return 2
	}

	// Secrets such as OPENCODE_API_KEY may live in ~/.malachi/.env.
	if err := coding.LoadDotEnv(filepath.Join(coding.Home(), ".env")); err != nil {
		fmt.Fprintln(os.Stderr, "malachi:", err)
		return 1
	}

	if *execMode {
		if agentOnly := otherFlags("exec", "cwd", "sandbox", "network", "loopback", "readable", "env", "timeout", "json", "vm-image", "vm-setup", "vm-volume-key", "vm-volume-seed"); len(agentOnly) > 0 {
			fmt.Fprintf(os.Stderr, "malachi: -exec runs a command, not an agent: it takes only -cwd, -sandbox, -network, -loopback, -readable, -env, -timeout, -json and the -vm- flags, not %s\n", strings.Join(agentOnly, ", "))
			return exitExecCannotRun
		}
		return execRun(execOptions{
			cwd: *cwd, sandbox: *sandboxSet, network: *networkSet, loopback: *loopbackSet,
			readable: readable, env: envNames, timeout: *timeout,
			vm: vmOpts, json: *execJSON,
		}, positional)
	}
	if *execJSON {
		fmt.Fprintln(os.Stderr, "malachi: -json is for -exec; for JSON events from -p, use -mode json")
		return 2
	}
	if *embedMode && *decideMode {
		fmt.Fprintln(os.Stderr, "malachi: -embed and -decide each call one model: pick one")
		return 2
	}
	if *embedMode || *decideMode {
		name, allowed := "-embed", []string{"embed", "model", "dimensions", "timeout"}
		if *decideMode {
			name, allowed = "-decide", []string{"decide", "model", "questions", "timeout"}
		}
		if other := otherFlags(allowed...); len(other) > 0 {
			fmt.Fprintf(os.Stderr, "malachi: %s calls one model, not an agent: it takes only %s, not %s\n",
				name, "-"+strings.Join(allowed[1:], ", -"), strings.Join(other, ", "))
			return 2
		}
		settings, err := coding.LoadSettings(coding.Home())
		if err != nil {
			fmt.Fprintln(os.Stderr, "malachi:", err)
			return 1
		}
		o := typedOptions{model: *model, dimensions: *dimensions, questions: *questionsFile, timeout: *timeout, stdin: os.Stdin, stdout: os.Stdout}
		if *decideMode {
			return decideRun(settings, o, positional)
		}
		return embedRun(settings, o, positional)
	}
	if *dimensions != 0 || *questionsFile != "" {
		fmt.Fprintln(os.Stderr, "malachi: -dimensions applies with -embed, -questions with -decide")
		return 2
	}
	if len(readable) > 0 || len(envNames) > 0 {
		fmt.Fprintln(os.Stderr, "malachi: -readable and -env apply with -exec")
		return 2
	}
	if *modelType != "" {
		if !*listModels {
			fmt.Fprintln(os.Stderr, "malachi: -model-type applies with -list-models")
			return 2
		}
		if err := coding.CheckModelTypes([]string{*modelType}); err != nil {
			fmt.Fprintln(os.Stderr, "malachi:", err)
			return 2
		}
	}

	if *mode == "acp" {
		// The editor opens sessions, each in its own directory; nothing is
		// opened here, and stdout carries only the protocol.
		if *printMode || *cont || *resume != "" || *noSession || *goalText != "" || *goalCycles != 0 || len(positional) > 0 {
			fmt.Fprintln(os.Stderr, "malachi: -mode acp takes no prompt, -p, -c, -resume, -no-session or -goal: the editor opens and resumes sessions")
			return 2
		}
		role, tools, err := roleAndTools(*roleFile, *toolList)
		if err != nil {
			fmt.Fprintln(os.Stderr, "malachi:", err)
			return 2
		}
		return acpRun(coding.Options{
			Role:          role,
			Tools:         tools,
			NoMCP:         *noMCP,
			Model:         *model,
			ThinkingLevel: *thinking,
			Trust:         *trustFlag,
			Sandbox:       *sandboxSet,
			Network:       *networkSet,
			Loopback:      *loopbackSet,
			CodeMode:      *codeModeSet,
			VM:            vmOpts,
		})
	}

	// Limits bound headless runs: settings' limits, then the flags given.
	headless := *printMode || *mode == "rpc"
	settings, err := coding.LoadSettings(coding.Home())
	if err != nil {
		fmt.Fprintln(os.Stderr, "malachi:", err)
		return 1
	}
	var limits coding.RunLimits
	if headless {
		limits = settings.Limits.RunLimits()
	}
	limitFlag := false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "max-turns":
			limits.MaxTurns = *maxTurns
		case "max-tool-calls":
			limits.MaxToolCalls = *maxTools
		case "max-cost":
			limits.MaxCostUSD = *maxCost
		case "timeout":
			limits.Timeout = *timeout
		default:
			return
		}
		limitFlag = true
	})
	if limitFlag && !headless {
		fmt.Fprintln(os.Stderr, "malachi: -max-turns, -max-tool-calls, -max-cost and -timeout apply with -p or -mode rpc")
		return 2
	}

	role, tools, err := roleAndTools(*roleFile, *toolList)
	if err != nil {
		fmt.Fprintln(os.Stderr, "malachi:", err)
		return 2
	}
	var answer *coding.AnswerSpec
	if *answerFile != "" {
		if !*printMode {
			fmt.Fprintln(os.Stderr, "malachi: -answer-schema applies with -p; in RPC mode a prompt carries its own answer")
			return 2
		}
		if answer, err = loadAnswerSpec(*answerFile); err != nil {
			fmt.Fprintln(os.Stderr, "malachi:", err)
			return 2
		}
	}

	if *mode == "rpc" && (*goalText != "" || *goalCycles != 0) {
		fmt.Fprintln(os.Stderr, "malachi: -goal and -goal-max-cycles do not apply with -mode rpc; use the set_goal RPC command (with start: true) instead")
		return 2
	}
	if *goalCycles < 0 {
		fmt.Fprintln(os.Stderr, "malachi: -goal-max-cycles cannot be negative")
		return 2
	}
	if *goalCycles > 0 && strings.TrimSpace(*goalText) == "" {
		fmt.Fprintln(os.Stderr, "malachi: -goal-max-cycles applies with -goal")
		return 2
	}

	s, err := coding.Open(coding.Options{
		Settings:      settings,
		Limits:        limits,
		Goal:          *goalText,
		GoalMaxCycles: *goalCycles,
		Cwd:           *cwd,
		Model:         *model,
		ThinkingLevel: *thinking,
		Continue:      *cont,
		Resume:        *resume,
		NoSession:     *noSession,
		Trust:         *trustFlag,
		Sandbox:       *sandboxSet,
		Network:       *networkSet,
		Loopback:      *loopbackSet,
		CodeMode:      *codeModeSet,
		VM:            vmOpts,
		Role:          role,
		Tools:         tools,
		NoMCP:         *noMCP,
		// The TUI's user answers questions, an RPC client says whether it
		// does (set_questions), and with -p nobody can.
		Questions:  !headless,
		Unattended: *printMode,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "malachi:", err)
		return 1
	}
	defer s.Close()

	if notice := s.RecoveryNotice(); notice != "" && (*printMode || *mode == "rpc") {
		// The TUI says it in its transcript; stderr is outside the RPC stream.
		fmt.Fprintln(os.Stderr, notice)
	}

	if *mode == "rpc" {
		return rpcRun(s)
	}

	if *printMode {
		// Print mode cannot ask a question, so a withheld project file is
		// stated here. Failing quietly would look like the agent ignoring
		// AGENTS.md. The TUI announces it in its own banner instead.
		if notice := s.TrustState().TrustNotice(); notice != "" {
			fmt.Fprintln(os.Stderr, notice)
			fmt.Fprintln(os.Stderr, "  pass -trust yes to load them, or set projectTrust in settings.json")
		}
		if notice := s.Sandbox().Notice(); notice != "" {
			fmt.Fprintln(os.Stderr, notice)
		}
		if l := s.Limits(); l.MaxCostUSD > 0 && !*listModels {
			if rc := s.Provider().ReportsCost; rc == nil || !*rc {
				fmt.Fprintln(os.Stderr, "malachi:", coding.ErrCostNotReported)
				return 2
			}
		}
	}

	if *listModels {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if *modelType != "" {
			for _, m := range s.AvailableModels(ctx, *modelType) {
				fmt.Println(m.Ref())
			}
			return 0
		}
		ids, err := s.Models(ctx)
		if err != nil {
			fmt.Fprintln(os.Stderr, "malachi: live model list unavailable, showing built-in list:", err)
		}
		for _, id := range ids {
			fmt.Println(id)
		}
		return 0
	}

	prompt := strings.Join(positional, " ")
	if *printMode {
		if prompt == "" && strings.TrimSpace(*goalText) != "" {
			prompt = strings.TrimSpace(*goalText)
		}
		if prompt == "" {
			data, err := io.ReadAll(os.Stdin)
			if err != nil {
				fmt.Fprintln(os.Stderr, "malachi:", err)
				return 1
			}
			prompt = strings.TrimSpace(string(data))
		}
		if prompt == "" {
			fmt.Fprintln(os.Stderr, "malachi: -p needs a prompt argument, -goal, or stdin")
			return 2
		}
		return printRun(s, prompt, *mode, answer)
	}
	if prompt == "" && strings.TrimSpace(*goalText) != "" {
		prompt = strings.TrimSpace(*goalText)
	}

	if err := tui.Run(s, prompt); err != nil {
		fmt.Fprintln(os.Stderr, "malachi:", err)
		return 1
	}
	return 0
}

// roleAndTools reads -role's file and splits -tools. Tools is nil (all)
// unless -tools was given; given empty, it offers no built-in tool.
func roleAndTools(roleFile, toolList string) (role string, tools []string, err error) {
	if roleFile != "" {
		data, err := os.ReadFile(roleFile)
		if err != nil {
			return "", nil, fmt.Errorf("-role: %w", err)
		}
		if role = strings.TrimSpace(string(data)); role == "" {
			return "", nil, fmt.Errorf("-role: %s is empty", roleFile)
		}
	}
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "tools" {
			tools = []string{}
		}
	})
	for _, name := range strings.Split(toolList, ",") {
		if name = strings.TrimSpace(name); name != "" {
			tools = append(tools, name)
		}
	}
	return role, tools, nil
}

// loadAnswerSpec reads -answer-schema's file: a JSON Schema, whose
// description, if any, describes the answer tool, or an AnswerSpec as JSON
// ({"schema", "tool", "description"}).
func loadAnswerSpec(path string) (*coding.AnswerSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("%s: not a JSON object", path)
	}
	if _, isSpec := obj["schema"].(map[string]any); isSpec && obj["type"] == nil {
		var spec struct {
			Schema      map[string]any `json:"schema"`
			Tool        string         `json:"tool"`
			Description string         `json:"description"`
		}
		if err := json.Unmarshal(data, &spec); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		return &coding.AnswerSpec{Schema: spec.Schema, Tool: spec.Tool, Description: spec.Description}, nil
	}
	desc, _ := obj["description"].(string)
	return &coding.AnswerSpec{Schema: obj, Description: desc}, nil
}

// printRun streams assistant text to stdout and tool activity to stderr.
// With an answer spec, stdout holds only the answer, as JSON (in text
// mode; JSON mode has it as an answer event), and the agent's text goes to
// stderr.
func printRun(s *coding.Session, prompt, mode string, answer *coding.AnswerSpec) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var last *agent.AssistantMessage
	var limit *coding.RunLimitReachedEvent
	var answered *coding.AnswerEvent
	text := io.Writer(os.Stdout)
	if answer != nil {
		text = os.Stderr
	}
	var encMu sync.Mutex // the run's events and the session's share stdout
	enc := json.NewEncoder(os.Stdout)
	encode := func(v any) {
		encMu.Lock()
		defer encMu.Unlock()
		_ = enc.Encode(v)
	}
	s.Subscribe(func(e any) {
		if gc, ok := e.(coding.GitHooksChangedEvent); ok {
			fmt.Fprintln(os.Stderr, gc.Notice())
		}
		if pf, ok := e.(coding.ProjectFilesChangedEvent); ok {
			fmt.Fprintln(os.Stderr, pf.Notice())
		}
		// Held changes wait for /apply, which print mode has not: only the
		// session's last word, naming the clone kept with them, is shown.
		if ws, ok := e.(coding.WorkspaceSyncedEvent); ok && ws.Kept != "" {
			fmt.Fprintln(os.Stderr, "malachi:", ws.Notice())
		}
		if vn, ok := e.(coding.VMNoticeEvent); ok {
			fmt.Fprintln(os.Stderr, "malachi: VM:", vn.Text)
		}
		if rl, ok := e.(coding.RunLimitReachedEvent); ok {
			limit = &rl
			fmt.Fprintln(os.Stderr, "malachi:", rl.Notice())
			if mode == "json" {
				encode(rl)
			}
		}
		if sr, ok := e.(coding.StreamRetryEvent); ok {
			if mode == "json" {
				encode(sr)
			} else {
				fmt.Fprintf(os.Stderr, "malachi: %s: %s\n", sr.Error, sr.Notice())
			}
		}
		if ae, ok := e.(coding.AnswerEvent); ok {
			answered = &ae
			if mode == "json" {
				encode(ae)
			}
		}
		if gc, ok := e.(coding.GoalChangedEvent); ok {
			if mode == "json" {
				encode(gc)
			}
		}
		if grs, ok := e.(coding.GoalReviewStartEvent); ok {
			if mode == "json" {
				encode(grs)
			} else if grs.MaxCycles > 0 {
				fmt.Fprintf(os.Stderr, "malachi: reviewing goal (cycle %d/%d)…\n", grs.Cycle, grs.MaxCycles)
			} else {
				fmt.Fprintf(os.Stderr, "malachi: reviewing goal (cycle %d)…\n", grs.Cycle)
			}
		}
		if gre, ok := e.(coding.GoalReviewEndEvent); ok {
			if mode == "json" {
				encode(gre)
			} else if line := goalReviewNotice(gre); line != "" {
				fmt.Fprintln(os.Stderr, line)
			}
		}
		if line := compactionNotice(e); line != "" {
			fmt.Fprintln(os.Stderr, line)
		}
	})
	s.Harness.Subscribe(func(e agent.Event) {
		if end, ok := e.(*agent.MessageEndEvent); ok {
			if a, ok := end.Message.(*agent.AssistantMessage); ok {
				last = a
			}
		}
		if mode == "json" {
			encode(e)
			return
		}
		switch ev := e.(type) {
		case *agent.MessageUpdateEvent:
			if d, ok := ev.AssistantMessageEvent.(*agent.TextDelta); ok {
				fmt.Fprint(text, d.Delta)
			}
		case *agent.MessageEndEvent:
			if a, ok := ev.Message.(*agent.AssistantMessage); ok && a.Text() != "" {
				fmt.Fprintln(text)
			}
		case *agent.ToolExecutionStartEvent:
			fmt.Fprintf(os.Stderr, "→ %s\n", coding.SummarizeToolCall(ev.ToolName, ev.Args))
		case *agent.ToolExecutionEndEvent:
			if ev.IsError {
				fmt.Fprintf(os.Stderr, "  ✗ %s\n", firstLine(ev.Result.Text()))
			}
		}
	})

	if err := s.PromptRun(ctx, prompt, coding.RunOptions{Answer: answer}); err != nil {
		fmt.Fprintln(os.Stderr, "malachi:", err)
		return 1
	}
	s.Flush() // the session's last events: a compaction's end, a git hooks warning, the answer
	if err := s.PersistError(); err != nil {
		fmt.Fprintln(os.Stderr, "malachi:", err)
	}
	// Asked for an answer, the status says whether there is one, whatever
	// else happened: a limit reached on the way is said on stderr, and so
	// is why there is none.
	if answer != nil {
		switch {
		case answered != nil && answered.Answer != nil:
			if mode != "json" {
				fmt.Println(string(answered.Answer))
			}
			return 0
		case answered != nil:
			fmt.Fprintln(os.Stderr, "malachi:", answered.Error)
		default:
			fmt.Fprintln(os.Stderr, "malachi: no answer")
		}
		return exitNoAnswer
	}
	if limit != nil {
		return exitLimit // said on stderr as it happened
	}
	if last != nil && (last.StopReason == agent.StopError || last.StopReason == agent.StopAborted) {
		fmt.Fprintf(os.Stderr, "malachi: %s: %s\n", last.StopReason, last.ErrorMessage)
		return 1
	}
	if g := s.Goal(); g.Exists() && (g.Status == coding.GoalBlocked || g.Status == coding.GoalPaused) {
		return exitGoalIncomplete
	}
	return 0
}

// exitLimit is print mode's exit status for a run stopped or cut short at
// one of its limits: the work may be unfinished, but nothing failed.
const exitLimit = 3

// exitNoAnswer is print mode's exit status for a run that was asked for an
// answer (-answer-schema) and settled without one, for whatever reason: a
// limit, an error, an agent that would not give one. With an answer the
// status is 0, even when a limit was reached.
const exitNoAnswer = 4

// exitGoalIncomplete is print mode's exit status when a -goal run settled
// without completing (blocked, stalled, reviewer error, or max cycles reached).
const exitGoalIncomplete = 5

func goalReviewNotice(ev coding.GoalReviewEndEvent) string {
	switch ev.Verdict {
	case "complete":
		if ev.Reason != "" {
			return "malachi: goal complete: " + ev.Reason
		}
		return "malachi: goal complete"
	case "blocked":
		if ev.Reason != "" {
			return "malachi: goal blocked: " + ev.Reason
		}
		return "malachi: goal blocked"
	case "paused":
		if ev.Reason != "" {
			return "malachi: goal paused: " + ev.Reason
		}
		return "malachi: goal paused"
	case "aborted":
		return "malachi: goal review aborted"
	case "error":
		if ev.ErrorMessage != "" {
			return "malachi: goal review error: " + ev.ErrorMessage
		}
		return "malachi: goal review error"
	case "continue":
		msg := fmt.Sprintf("malachi: goal review (%d", ev.Cycle)
		if ev.MaxCycles > 0 {
			msg += fmt.Sprintf("/%d", ev.MaxCycles)
		}
		msg += "): continuing"
		if ev.Reason != "" {
			msg += " — " + ev.Reason
		}
		return msg
	}
	return ""
}

// compactionNotice is what print mode says on stderr about an automatic
// compaction, which Prompt runs after a turn that leaves the conversation
// past the threshold, or to rescue a request the provider rejected for size.
// There is no status line to show it on, so its start and end are a line
// each. Anything else is "".
func compactionNotice(e any) string {
	switch ev := e.(type) {
	case coding.CompactionStartEvent:
		switch ev.Reason {
		case coding.CompactionThreshold:
			if ev.Background {
				return "malachi: compacting the conversation in the background"
			}
			return "malachi: compacting the conversation for the next turn"
		case coding.CompactionOverflow:
			return "malachi: the provider rejected the request for size; compacting to retry"
		}
	case coding.CompactionEndEvent:
		switch {
		case ev.Reason == coding.CompactionManual:
		case ev.Aborted:
			return "malachi: compaction cancelled; the conversation is unchanged"
		case ev.ErrorMessage != "":
			return "malachi: compaction failed; the conversation is unchanged: " + ev.ErrorMessage
		case ev.Result != nil:
			line := fmt.Sprintf("malachi: compacted %d messages into a summary, kept %d", ev.Result.Replaced, ev.Result.Kept)
			for _, w := range ev.Result.Warnings {
				line += "\nmalachi: warning: " + w
			}
			return line
		}
	}
	return ""
}

// rpcRun serves the session headless until stdin closes. Project trust is
// reported in get_state and answered with set_trust, so nothing is printed:
// stdout belongs to the protocol.
func rpcRun(s *coding.Session) int {
	sv := rpc.New(s, os.Stdin, os.Stdout)
	sv.Stderr = os.Stderr
	err := sv.Run(context.Background())
	// new_session and switch_session replace the session; the one opened
	// here is closed by run's defer, the last one here.
	if last := sv.Session(); last != s {
		last.Close()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "malachi:", err)
		return 1
	}
	return 0
}

func acpRun(opts coding.Options) int {
	sv := acp.New(acp.Options{Session: opts}, os.Stdin, os.Stdout)
	if err := sv.Run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "malachi:", err)
		return 1
	}
	return 0
}

// parseInterspersed parses flags that appear before, between, or after
// positional arguments (the standard flag package stops at the first
// positional). Everything after "--" is positional.
func parseInterspersed(args []string) []string {
	var positional []string
	for {
		_ = flag.CommandLine.Parse(args) // ExitOnError: exits on bad flags
		rest := flag.Args()
		if len(rest) == 0 {
			return positional
		}
		if consumed := len(args) - len(rest); consumed > 0 && args[consumed-1] == "--" {
			return append(positional, rest...)
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}
