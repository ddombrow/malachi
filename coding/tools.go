// Package coding turns the portable agent into a coding agent: local file
// and shell tools, system prompt assembly, configuration, and on-disk
// sessions. It is the Go counterpart of tau_coding.
package coding

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ddombrow/malachi/agent"
)

// CodingTools returns the built-in read, grep, glob, bash, fetch, edit, and
// write tools rooted at cwd. grep and glob come before bash so the system prompt
// steers the model toward structured search over shelling out.
func CodingTools(cwd string, opts ToolOptions) []*agent.Tool {
	tools := []*agent.Tool{
		NewReadTool(cwd, opts),
		NewGrepTool(cwd, opts),
		NewGlobTool(cwd, opts),
		NewBashTool(cwd, opts),
		NewFetchTool(opts),
		NewEditTool(cwd, opts),
		NewWriteTool(cwd, opts),
	}
	if opts.jobs != nil {
		tools = append(tools, NewJobsTool(opts.jobs))
	}
	return tools
}

// BuiltinToolNames are the built-in tools Options.Tools may name. git is
// offered only through scripts, in a repository, llm and agent only through scripts, as is decide where
// Settings.DecisionModel is set, and
// question only through scripts, when somebody answers.
var BuiltinToolNames = []string{"read", "grep", "glob", "bash", "fetch", "edit", "write", "jobs", "git", llmToolName, agentToolName, decideToolName, questionToolName}

// offeredTools keeps the tools names lists; nil keeps them all.
func offeredTools(tools []*agent.Tool, names []string) ([]*agent.Tool, error) {
	if names == nil {
		return tools, nil
	}
	for _, n := range names {
		if !slices.Contains(BuiltinToolNames, n) {
			return nil, fmt.Errorf("unknown built-in tool %q (known: %s)", n, strings.Join(BuiltinToolNames, ", "))
		}
	}
	return slices.DeleteFunc(slices.Clone(tools), func(t *agent.Tool) bool { return !slices.Contains(names, t.Name) }), nil
}
