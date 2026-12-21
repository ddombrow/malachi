package coding

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ddombrow/malachi/agent"
	"github.com/ddombrow/malachi/codemode"
	"github.com/ddombrow/malachi/sandbox"
)

// bashUpdateInterval is how often running output is pushed as a partial result.
const bashUpdateInterval = 500 * time.Millisecond

const (
	// DefaultBashTimeout bounds a command the model gave no timeout for, so a
	// command that never exits cannot hold the session forever.
	DefaultBashTimeout = 10 * time.Minute
	// MaxSpillBytes caps the full-output file a truncated command leaves
	// behind; output past it is counted, not kept.
	MaxSpillBytes = 64 << 20
	// tailBytesKept is how much of the end of the output stays in memory for
	// display: twice the display limit, so the shown tail never starts at a
	// line the ring cut in half.
	tailBytesKept = 2 * MaxOutputBytes
	// MaxScriptOutputBytes is how much of a command's output a script gets
	// in details.output: far more than the model is shown, since a script is
	// there to filter it. Longer output keeps its start and end, half each.
	MaxScriptOutputBytes = 1 << 20
)

// ToolOptions configure the coding tools. The zero value means defaults.
type ToolOptions struct {
	// BashTimeout applies when the model gives no timeout. Zero means
	// DefaultBashTimeout; negative means none (an explicit choice).
	BashTimeout time.Duration
	// SpillDir receives the full output of truncated commands. It is created
	// on first use; empty means the system temp directory.
	SpillDir string
	// HideEnv names variables commands must not inherit: malachi's own API
	// keys, whether from its .env or named by a provider's apiKeyEnv.
	HideEnv []string
	// AllowEnv adds names to the small default environment passed to commands.
	AllowEnv []string
	// FetchHosts, when set, are the only hosts fetch may reach: names, or
	// "*.example.com" for subdomains.
	FetchHosts []string
	// Sandbox returns the policy in force; it is a function so the user can
	// change the policy mid-session. Nil means no sandbox.
	Sandbox func() sandbox.Policy

	// planTemp, when set, returns the temp directory commands get as TMPDIR,
	// TMP and TEMP while it returns one (plan mode's). "" leaves them as they
	// are.
	planTemp func() string

	// jobs keeps the background jobs bash starts; nil, bash runs commands
	// in the foreground only and there is no jobs tool.
	jobs *jobManager
}

// policy returns the sandbox policy in force.
func (o ToolOptions) policy() sandbox.Policy {
	if o.Sandbox == nil {
		return sandbox.Policy{}
	}
	return o.Sandbox()
}

// env is the environment a command gets: the minimal one with allow added,
// and, while plan mode is on, the temp and cache directories pointing into
// plan mode's temp directory (planEnv).
func (o ToolOptions) env(allow []string) []string {
	env := commandEnv(allow, o.HideEnv)
	tmp := ""
	if o.planTemp != nil {
		tmp = o.planTemp()
	}
	if tmp == "" {
		return env
	}
	moved := planEnv(tmp)
	env = slices.DeleteFunc(env, func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.ContainsFunc(moved, func(m string) bool { return strings.HasPrefix(m, strings.ToUpper(name)+"=") })
	})
	return append(env, moved...)
}

// planEnv moves what commands write outside the workspace into plan mode's
// temp directory tmp, the only place they can write: the temp directory,
// and the caches tools write as they work, which plan mode's sandbox does
// not leave writable. Without them a verifier's go test failed (Go could
// not write its build cache, and said "package testing is not in std").
// XDG_CACHE_HOME moves the user cache directory on Linux (Go, uv, pip and
// more follow it); GOCACHE moves Go's where XDG does not reach (macOS);
// PYTHONPYCACHEPREFIX gives Python's bytecode somewhere to go besides the
// read-only project.
func planEnv(tmp string) []string {
	cache := filepath.Join(tmp, "cache")
	return []string{
		"TMPDIR=" + tmp, "TMP=" + tmp, "TEMP=" + tmp,
		"XDG_CACHE_HOME=" + cache,
		"GOCACHE=" + filepath.Join(cache, "go-build"),
		"PYTHONPYCACHEPREFIX=" + filepath.Join(cache, "pycache"),
	}
}

// script returns a command running script in dir with env under pol: in
// the session's VM in VM mode, otherwise as command would. release must be
// called once it has ended.
func (o ToolOptions) script(ctx context.Context, pol sandbox.Policy, dir string, env []string, script string) (cmd *exec.Cmd, release func(), err error) {
	if o.jobs != nil {
		return o.jobs.script(ctx, pol, dir, env, script)
	}
	if pol.VM {
		return nil, nil, errors.New("commands run in a VM only in a session")
	}
	if cmd, err = sandbox.Command(ctx, pol, shellPath(), "-c", script); err != nil {
		return nil, nil, err
	}
	prepareHostCommand(cmd, dir, env)
	return cmd, func() {}, nil
}

// command returns a command confined by pol, in the namespace the session's
// commands share where there is one.
func (o ToolOptions) command(ctx context.Context, pol sandbox.Policy, name string, args ...string) (*exec.Cmd, error) {
	if o.jobs != nil {
		return o.jobs.command(ctx, pol, name, args...)
	}
	return sandbox.Command(ctx, pol, name, args...)
}

var defaultCommandEnv = []string{
	"PATH", "HOME", "TMPDIR", "TMP", "TEMP",
	"LANG", "LC_ALL", "LC_CTYPE", "TERM", "COLORTERM", "NO_COLOR",
	"USER", "LOGNAME", "SHELL",
}

// commandEnv passes only explicitly allowed names. Hidden names always win,
// including when they are also present in the configured allowlist.
func commandEnv(allow, hide []string) []string {
	allowed := make(map[string]bool, len(defaultCommandEnv)+len(allow))
	for _, name := range defaultCommandEnv {
		allowed[strings.ToUpper(name)] = true
	}
	for _, name := range allow {
		allowed[strings.ToUpper(name)] = true
	}
	hidden := make(map[string]bool, len(hide))
	for _, name := range hide {
		hidden[strings.ToUpper(name)] = true
	}
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		key := strings.ToUpper(name)
		if allowed[key] && !hidden[key] {
			env = append(env, kv)
		}
	}
	return append(env, "PAGER=cat", "GIT_PAGER=cat", "TERM=dumb")
}

// EnvironmentFor builds a filtered environment for an auxiliary process. It
// uses only the supplied allowlist, not settings' extra build variables.
func (o ToolOptions) EnvironmentFor(allow []string) []string {
	return commandEnv(allow, o.HideEnv)
}

func (o ToolOptions) bashTimeout() time.Duration {
	if o.BashTimeout == 0 {
		return DefaultBashTimeout
	}
	return o.BashTimeout
}

// outputSink collects a command's output with bounded memory. While the
// output fits the display limits it is kept whole; past them, a spill file
// receives everything (up to MaxSpillBytes) and memory keeps only the last
// tailBytesKept bytes plus counts.
type outputSink struct {
	dir       string // where the spill file goes; "" for the temp dir
	mu        sync.Mutex
	pending   []byte // all output, until the spill file exists
	tail      []byte // last tailBytesKept bytes, once spilling
	total     int64  // bytes written
	newlines  int64
	lastByte  byte
	spill     *os.File
	spillPath string
	spilled   int64 // bytes in the spill file
	dropped   int64 // bytes past MaxSpillBytes, counted only
	spillErr  error
}

func (o *outputSink) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.total += int64(len(p))
	o.newlines += int64(bytes.Count(p, []byte{'\n'}))
	if len(p) > 0 {
		o.lastByte = p[len(p)-1]
	}
	if o.spill == nil && o.spillErr == nil {
		o.pending = append(o.pending, p...)
		if len(o.pending) <= MaxOutputBytes && o.lines() <= MaxOutputLines {
			return len(p), nil
		}
		// Past the display limits: the full output now goes to a file.
		f, err := createSpill(o.dir)
		if err != nil {
			o.spillErr = err
		} else {
			o.spill, o.spillPath = f, f.Name()
			o.writeSpill(o.pending)
		}
		o.keepTail(o.pending)
		o.pending = nil
		return len(p), nil
	}
	o.writeSpill(p)
	o.keepTail(p)
	return len(p), nil
}

func createSpill(dir string) (*os.File, error) {
	return createSpillNamed(dir, "malachi-bash-*.log")
}

// createSpillNamed creates a spill file in dir (the temp directory if
// empty) from pattern, as os.CreateTemp does.
func createSpillNamed(dir, pattern string) (*os.File, error) {
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	return os.CreateTemp(dir, pattern)
}

func (o *outputSink) writeSpill(p []byte) {
	if o.spill == nil {
		return
	}
	room := MaxSpillBytes - o.spilled
	if int64(len(p)) > room {
		o.dropped += int64(len(p)) - max(room, 0)
		p = p[:max(room, 0)]
	}
	n, _ := o.spill.Write(p)
	o.spilled += int64(n)
}

func (o *outputSink) keepTail(p []byte) {
	o.tail = append(o.tail, p...)
	if extra := len(o.tail) - tailBytesKept; extra > 0 {
		// Reuse the front of the slice rather than growing forever.
		o.tail = append(o.tail[:0], o.tail[extra:]...)
	}
}

// lines counts lines the way splitLinesForCounting does: a final newline
// does not start another line.
func (o *outputSink) lines() int64 {
	n := o.newlines
	if o.total > 0 && o.lastByte != '\n' {
		n++
	}
	return n
}

// snapshot returns the output to display: all of it while it fits, else the
// kept tail.
func (o *outputSink) snapshot() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.spill == nil && o.spillErr == nil {
		return string(o.pending)
	}
	return string(o.tail)
}

func (o *outputSink) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.spill != nil {
		_ = o.spill.Close()
	}
}

func shellPath() string {
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	return "/bin/sh"
}

// NewBashTool returns the bash tool running commands in cwd.
func NewBashTool(cwd string, opts ToolOptions) *agent.Tool {
	description := fmt.Sprintf("Execute a bash command in the current working directory. Returns stdout and stderr. "+
		"Output is truncated to last %d lines or %dKB (whichever is hit first). If truncated, "+
		"full output is saved to a temp file. Optionally provide a timeout in seconds.",
		MaxOutputLines, MaxOutputBytes/1024)
	properties := map[string]any{
		"command": map[string]any{"type": "string", "description": "Bash command to execute"},
		"description": map[string]any{
			"type":        "string",
			"description": "Brief present-participle summary of the command's purpose, such as 'Running tests' or 'Validating and committing changes'",
		},
		"timeout": map[string]any{"type": "number", "description": "Timeout in seconds (optional; long-running commands are stopped after a default limit otherwise)"},
	}
	if opts.jobs != nil {
		description += " Set background to start a command that does not exit, such as a server or a watcher, as a job: " +
			"bash returns at once with the job's id, and the jobs tool reads its output and stops it."
		properties["background"] = map[string]any{"type": "boolean", "description": "Run as a background job and return at once (for servers and watchers)"}
	}
	return &agent.Tool{
		Name:          "bash",
		OutputSchema:  bashOutputSchema(),
		Label:         "Bash",
		Description:   description,
		PromptSnippet: "Execute bash commands (ls, grep, find, etc.)",
		PromptGuidelines: []string{
			"When using bash, include a brief present-participle description of the command's purpose (for example, 'Running tests').",
		},
		Parameters: map[string]any{
			"type":       "object",
			"properties": properties,
			"required":   []string{"command", "description"},
		},
		Execute: func(ctx context.Context, _ string, args map[string]any, onUpdate func(agent.ToolResult)) (agent.ToolResult, error) {
			return executeBash(ctx, cwd, opts, args, onUpdate)
		},
	}
}

func executeBash(ctx context.Context, cwd string, opts ToolOptions, args map[string]any, onUpdate func(agent.ToolResult)) (agent.ToolResult, error) {
	command, err := strArg(args, "command")
	if err != nil {
		return agent.ToolResult{}, err
	}
	timeout, hasTimeout, err := optNumber(args, "timeout")
	if err != nil {
		return agent.ToolResult{}, err
	}
	if hasTimeout && timeout <= 0 {
		return agent.ToolResult{}, fmt.Errorf("timeout must be greater than 0")
	}
	background, _, err := optBool(args, "background")
	if err != nil {
		return agent.ToolResult{}, err
	}
	if background {
		return startJob(ctx, cwd, opts, command, args)
	}
	if ctx.Err() != nil {
		return agent.ToolResult{}, fmt.Errorf("Command cancelled")
	}

	limit, defaulted := time.Duration(0), false
	switch {
	case hasTimeout:
		limit = time.Duration(timeout * float64(time.Second))
	case opts.bashTimeout() > 0:
		limit, defaulted = opts.bashTimeout(), true
	}
	runCtx := ctx
	if limit > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}

	pol := opts.policy()
	cmd, release, err := opts.script(runCtx, pol, cwd, opts.env(opts.AllowEnv), command)
	if err != nil {
		return agent.ToolResult{}, fmt.Errorf("%v. Commands cannot run until that is fixed or the user changes the sandbox (-sandbox on or off)", err)
	}
	defer release()
	out := &outputSink{dir: opts.SpillDir}
	defer out.close()
	cmd.Stdin = nil // /dev/null: keep interactive programs off our terminal
	cmd.Stdout = out
	cmd.Stderr = out

	start := time.Now()
	err = cmd.Start()
	sandbox.Started(cmd)
	if err != nil {
		return agent.ToolResult{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	// Push live output from this goroutine so updates never race the loop.
	ticker := time.NewTicker(bashUpdateInterval)
	defer ticker.Stop()
	var waitErr error
	var lastTotal int64
wait:
	for {
		select {
		case waitErr = <-done:
			break wait
		case <-ticker.C:
			out.mu.Lock()
			total := out.total
			out.mu.Unlock()
			if total != lastTotal {
				lastTotal = total
				onUpdate(agent.TextResult(TruncateTail(out.snapshot(), MaxOutputLines, MaxOutputBytes).Content))
			}
		}
	}
	out.close()

	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}
	timedOut := limit > 0 && errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancelled := ctx.Err() != nil

	out.mu.Lock()
	spilling := out.spill != nil || out.spillErr != nil
	totalBytes, totalLines := out.total, out.lines()
	spillPath, spilled, dropped := out.spillPath, out.spilled, out.dropped
	out.mu.Unlock()

	t := TruncateTail(out.snapshot(), MaxOutputLines, MaxOutputBytes)
	if spilling {
		// The display came from the kept tail; the totals are the real ones.
		t.Truncated = true
		t.TotalLines, t.TotalBytes = int(totalLines), int(totalBytes)
		if t.TruncatedBy == "" {
			t.TruncatedBy = "bytes"
		}
	}
	text := t.Content
	if text == "" {
		text = "(no output)"
	}
	fullPath := ""
	if t.Truncated {
		fullPath = spillPath
		where := "Full output: " + spillPath
		switch {
		case spillPath == "":
			where = "Full output could not be saved"
		case dropped > 0:
			where = fmt.Sprintf("First %s of %s saved to: %s", FormatSize(int(spilled)), FormatSize(int(totalBytes)), spillPath)
		}
		startLine, endLine := t.TotalLines-t.OutputLines+1, t.TotalLines
		switch {
		case t.LastLinePartial:
			text += fmt.Sprintf("\n\n[Showing last %s of line %d. %s]", FormatSize(t.OutputBytes), endLine, where)
		case t.TruncatedBy == "lines":
			text += fmt.Sprintf("\n\n[Showing lines %d-%d of %d. %s]", startLine, endLine, t.TotalLines, where)
		default:
			text += fmt.Sprintf("\n\n[Showing lines %d-%d of %d (%s limit). %s]", startLine, endLine, t.TotalLines, FormatSize(MaxOutputBytes), where)
		}
	}

	status := ""
	switch {
	case timedOut && defaulted:
		status = fmt.Sprintf("Command timed out after %g seconds (the default limit; pass timeout for longer)", limit.Seconds())
	case timedOut:
		status = fmt.Sprintf("Command timed out after %g seconds", timeout)
	case cancelled:
		status = "Command cancelled"
	case exitCode != 0:
		status = fmt.Sprintf("Command exited with code %d", exitCode)
		if exitCode == -1 && waitErr != nil {
			status = "Command failed: " + waitErr.Error()
		}
	}
	if status != "" {
		text = strings.TrimRight(text, "\n") + "\n\n" + status
	}
	denial := ""
	if exitCode != 0 && !cancelled && !timedOut {
		var hint string
		denial, hint = failureHint(pol, command, out.snapshot())
		if hint != "" {
			text += "\n" + hint
		}
	}

	details := map[string]any{
		"command":          command,
		"exit_code":        exitCode,
		"timed_out":        timedOut,
		"cancelled":        cancelled,
		"duration_seconds": time.Since(start).Round(time.Millisecond).Seconds(),
		"truncation":       t,
		"full_output_path": fullPath,
		"output_bytes":     totalBytes,
		"dropped_bytes":    dropped,
		"sandbox_denial":   denial,
	}
	if codemode.InScript(ctx) {
		details["output"], details["output_truncated"] = scriptOutput(out)
	}
	return agent.ToolResult{Content: []agent.Content{&agent.TextContent{Text: text}}, Details: details}, nil
}

// scriptOutput is a finished command's output as a script gets it: whole up
// to MaxScriptOutputBytes, else its first and last halves around a marker.
// cut reports whether anything was left out. The start comes from the spill
// file and the end from the spill file or, past what the file holds, the
// tail kept in memory.
func scriptOutput(o *outputSink) (output string, cut bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.spill == nil && o.spillErr == nil {
		return string(o.pending), false
	}
	half := MaxScriptOutputBytes / 2
	var head, tail []byte
	if o.spillPath != "" {
		if f, err := os.Open(o.spillPath); err == nil {
			defer f.Close()
			if o.dropped == 0 && o.spilled <= MaxScriptOutputBytes {
				if all, err := io.ReadAll(f); err == nil && int64(len(all)) == o.total {
					return string(all), false
				}
			}
			head = make([]byte, half)
			n, _ := f.ReadAt(head, 0)
			head = head[:n]
			if o.dropped == 0 {
				tail = make([]byte, half)
				n, _ := f.ReadAt(tail, max(0, o.spilled-int64(half)))
				tail = tail[:n]
			}
		}
	}
	if tail == nil {
		tail = o.tail
	}
	head, tail = runeCut(head, false), runeCut(tail, true)
	omitted := o.total - int64(len(head)) - int64(len(tail))
	if omitted <= 0 {
		return string(head) + string(tail[min(len(tail), int(-omitted)):]), false
	}
	where := "the start of it is in full_output_path"
	if o.dropped == 0 && o.spillPath != "" {
		where = "the whole of it is in full_output_path"
	}
	return fmt.Sprintf("%s\n[… %s of output omitted; %s …]\n%s", head, FormatSize(int(omitted)), where, tail), true
}

// runeCut trims a partial UTF-8 character from the end of b, or from its
// start when b is a tail.
func runeCut(b []byte, isTail bool) []byte {
	if isTail {
		i := 0
		for i < len(b) && i < utf8.UTFMax && !utf8.RuneStart(b[i]) {
			i++
		}
		return b[i:]
	}
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			break
		}
	}
	return b
}

// denialSigns are what a command prints when the sandbox refused it: EPERM
// for file writes, hidden paths and (with the network off) sockets, and the
// helper's own message when it could not start the command. They are matched
// case-insensitively: Go programs print "operation not permitted".
var denialSigns = []string{"operation not permitted", "permission denied", "read-only file system", "malachi sandbox:"}

// networkDenialSigns are how a failed name lookup reads with the network
// off: the sandbox blocks DNS, so that is where a network command fails.
var networkDenialSigns = []string{
	"could not resolve host", "temporary failure in name resolution", "nodename nor servname provided",
	"name or service not known", "no such host", "network is unreachable",
}

// sandboxDenial returns the first output line that looks like the sandbox
// refusing the command, or "" if none does or the sandbox is off.
func sandboxDenial(p sandbox.Policy, output string) string {
	if !p.Enabled {
		return ""
	}
	signs := denialSigns
	if !p.Network {
		signs = append(slices.Clone(denialSigns), networkDenialSigns...)
	}
	for line := range strings.Lines(output) {
		lower := strings.ToLower(line)
		if slices.ContainsFunc(signs, func(s string) bool { return strings.Contains(lower, s) }) {
			return clipLine(strings.TrimSpace(line), MaxGrepLineWidth)
		}
	}
	return ""
}

// nestedSandboxSign is what macOS prints when a command tries to start a
// sandbox of its own (`swift build` does, for package manifests): Seatbelt
// sandboxes do not nest.
const nestedSandboxSign = "sandbox_apply: Operation not permitted"

const nestedSandboxHint = "[The command tried to start its own sandbox, which cannot be done inside malachi's on macOS." +
	" If the tool has an option to skip its own sandbox (`swift build --disable-sandbox`," +
	" `xcodebuild -IDEPackageSupportDisableManifestSandbox=YES`), use it: malachi's sandbox still confines the command.]"

// npxHint explains npx failing to install a package. npm takes the refusal
// for a cache left root-owned and says to run sudo chown, which is wrong.
const npxHint = "[This is the sandbox: commands cannot write ~/.npm/_npx, where npx keeps the packages it installs to run again." +
	" Ignore npm's advice about root-owned files and chown. Put the packages in the temp directory instead:" +
	" `npm_config_cache=\"$TMPDIR/npm\" npx ...`.]"

// npxPath is npx's directory, or something in it, ending a line: npm names
// the directory itself when it could not make it.
var npxPath = regexp.MustCompile(`/_npx(/|$)`)

// npxDenial returns the line in which npm says it could not write its npx
// directory, or "".
func npxDenial(p sandbox.Policy, output string) string {
	if !p.Enabled || p.VM || !strings.Contains(output, "EPERM") && !strings.Contains(output, "EACCES") {
		return ""
	}
	for line := range strings.Lines(output) {
		if strings.HasPrefix(line, "npm ") && strings.Contains(line, " path ") && npxPath.MatchString(strings.TrimSpace(line)) {
			return clipLine(strings.TrimSpace(line), MaxGrepLineWidth)
		}
	}
	return ""
}

// serviceCommands are macOS tools that only ask another program to act:
// LaunchServices, the pasteboard, AppleEvents, the keychain daemon. The
// sandbox closes those services, and the tools then fail with errors that
// say nothing of it ("No application knows how to open URL"), or silently.
var serviceCommands = []string{"open", "pbcopy", "pbpaste", "osascript", "security"}

// commandSeparators end one simple command in a shell line.
var commandSeparators = regexp.MustCompile(`[;|&()\n]+`)

// serviceCommand returns the first of serviceCommands that command runs, or
// "" if none or the sandbox does not close services here. It reads only the
// word each simple command starts with, so an argument named "open" does
// not count.
func serviceCommand(p sandbox.Policy, goos, command string) string {
	if !p.Enabled || goos != "darwin" {
		return ""
	}
	for _, simple := range commandSeparators.Split(command, -1) {
		for _, word := range strings.Fields(simple) {
			if strings.Contains(word, "=") && !strings.HasPrefix(word, "=") {
				continue // VAR=value before the command
			}
			if name := path.Base(word); slices.Contains(serviceCommands, name) {
				return name
			}
			break
		}
	}
	return ""
}

// serviceHint explains a failed command that needed a closed service.
func serviceHint(tool string) string {
	return "[This is probably the sandbox: on macOS, sandboxed commands cannot ask other programs to act for them, so `" + tool +
		"` cannot work here: no opening apps, files or URLs, no clipboard, no AppleScript, no keychain." +
		" If the task needs it, ask the user to do it; do not try to work around the sandbox.]"
}

// failureHint explains a failed command whose output looks like the sandbox
// refused it, returning the line that gave it away and the hint, or two
// empty strings.
func failureHint(p sandbox.Policy, command, output string) (denial, hint string) {
	if denial = npxDenial(p, output); denial != "" {
		return denial, npxHint
	}
	denial = sandboxDenial(p, output)
	switch {
	case strings.Contains(denial, nestedSandboxSign):
		return denial, nestedSandboxHint
	case denial != "":
		return denial, sandboxHint(p)
	}
	if tool := serviceCommand(p, runtime.GOOS, command); tool != "" {
		return tool + ": system services are closed to sandboxed commands", serviceHint(tool)
	}
	return "", ""
}

// sandboxHint explains a failure that looks like a sandbox denial, so the
// model asks instead of retrying or working around it.
func sandboxHint(p sandbox.Policy) string {
	if p.VM {
		network := " The network is on, but only over HTTP and HTTPS through the proxy HTTP_PROXY and HTTPS_PROXY name, to the hosts the user allows; " +
			"there is no DNS or other connection, and the proxy's refusals say why."
		if !p.Network {
			network = " The network is off but for the VM's own loopback: commands can serve on a port and reach each other's servers, nothing else."
		}
		return "[This may be the VM: commands run in a Linux VM that sees only the project and the directories the user allowed, " +
			"and has its own tools, caches and home directory." + network +
			" If the task needs more access or another toolchain, ask the user; do not try to work around it.]"
	}
	network := ""
	if !p.Network {
		switch {
		case sandbox.LoopbackInForce(p) && runtime.GOOS == "darwin":
			network = " The network is off but for localhost: commands can serve on a port and connect to local services, nothing beyond."
		case sandbox.LoopbackInForce(p):
			network = " The network is off but for a private loopback: commands can serve on a port and connect to each other's servers, nothing else, not even the host's localhost."
		case runtime.GOOS == "darwin":
			network = " The network is off: commands can neither connect nor listen on a port, not even on localhost." +
				" A server needs the user to turn on the loopback setting (-loopback on) or the network."
		case sandbox.LoopbackMissing(p) != nil:
			network = " The network is off, and the loopback commands would have instead cannot be set up on this system (" +
				sandbox.LoopbackMissing(p).Error() + "), so they can neither connect nor listen on a port, not even on localhost. Tell the user."
		default:
			network = " The network is off: commands can neither connect nor listen on a port, not even on localhost."
		}
	}
	reads := "cannot read credentials or malachi's own files"
	if len(p.Private) > 0 {
		reads = "inside the user's home directory can read only the project, toolchains and directories the user allowed"
	}
	return "[This may be the sandbox: commands can write only in the project, temp and build-cache directories, and " + reads + "." +
		network + " If the task needs more access, ask the user; do not try to work around the sandbox.]"
}

// startJob starts command as a background job and returns its id, with
// whatever it printed in its first moment.
func startJob(ctx context.Context, cwd string, opts ToolOptions, command string, args map[string]any) (agent.ToolResult, error) {
	if opts.jobs == nil {
		return agent.ToolResult{}, errors.New("background jobs are not available here")
	}
	if ctx.Err() != nil {
		return agent.ToolResult{}, fmt.Errorf("Command cancelled")
	}
	description, _, _ := optStr(args, "description")
	j, err := opts.jobs.start(cwd, opts, opts.policy(), command, description)
	if err != nil {
		return agent.ToolResult{}, err
	}
	// A command that fails at once (a typo, a port in use) says so in its
	// first moment, and is better reported now than found later.
	out, dropped := j.read(ctx, jobStartWait)
	if !j.running() {
		r := jobResult(j, out, dropped)
		r.Content = []agent.Content{&agent.TextContent{Text: fmt.Sprintf("Job %d ended at once (%s).\n\n%s", j.id, j.status(), r.Text())}}
		return r, nil
	}
	r := jobResult(j, out, dropped)
	r.Content = []agent.Content{&agent.TextContent{Text: fmt.Sprintf("Started job %d. Read its output with jobs action=output id=%d, and stop it with action=stop.\n\n%s", j.id, j.id, r.Text())}}
	return r, nil
}

// jobStartWait is how long starting a job waits for its first output.
const jobStartWait = 500 * time.Millisecond
