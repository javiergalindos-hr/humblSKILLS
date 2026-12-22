// Package claudecode wraps the `claude` CLI (Claude Code headless mode).
//
// The CLI is invoked as:
//
//	claude -p "<prompt>" --output-format stream-json --verbose \
//	       --permission-mode acceptEdits <isolation flags>
//
// The harness stages the skill and input files under <scratch>/skill/ and
// <scratch>/inputs/ before invocation, and `cmd.Dir` is set to <scratch>.
// The agent follows the prompt's relative paths (./skill, ./inputs,
// ./out-*.md) from there. Output files are collected by clitool's
// collectScratchOutputs after exit, so we do not need CLI flags to
// designate a skill or output dir.
//
// --permission-mode acceptEdits is required for headless -p runs; the
// default mode asks for per-tool approval which blocks indefinitely.
//
// Runs are isolated from the machine they run on: no MCP servers, no user
// settings, CLAUDE.md or installed skills, and only the file and shell tools.
// Otherwise a run could reach live systems through the user's MCP servers,
// and the no_skill arm could load the installed copy of the skill under test.
// The staged ./skill directory is unaffected: the agent reads it as files.
//
// Users can customize via CLAUDE_CODE_EXTRA_ARGS (space-separated) in
// their profile for experimentation without editing this file.
package claudecode

import (
	"os"
	"strings"

	"github.com/jjfantini/humblSKILLS/cli/v2/internal/eval/runner"
	"github.com/jjfantini/humblSKILLS/cli/v2/internal/eval/runner/clitool"
)

// evalTools is the tool surface every eval session gets.
const evalTools = "Bash,Read,Write,Edit,Glob,Grep"

// isolationArgs cut the session off from user-level configuration.
var isolationArgs = []string{
	"--strict-mcp-config",
	"--setting-sources", "project",
	"--disable-slash-commands",
	"--no-session-persistence",
	"--tools", evalTools,
	"--allowedTools", evalTools,
}

// New returns a claudecode runner.
func New() *clitool.Runner {
	d := clitool.Driver{
		Name:         "claudecode",
		Binary:       "claude",
		VersionArgs:  []string{"--version"},
		DefaultModel: "claude-opus-4-7",
		Args: func(req runner.Request, scratchDir, promptPath string) []string {
			args := []string{
				"-p", req.Prompt,
				"--output-format", "stream-json",
				"--verbose",
				"--permission-mode", "acceptEdits",
			}
			args = append(args, isolationArgs...)
			if req.Model != "" {
				args = append(args, "--model", req.Model)
			}
			if extra := os.Getenv("CLAUDE_CODE_EXTRA_ARGS"); extra != "" {
				args = append(args, strings.Fields(extra)...)
			}
			return args
		},
		ParseEvent: parseEvent,
	}
	return clitool.New(d)
}

// parseEvent recognizes the subset of Claude Code stream-json events we
// care about: tool_use blocks inside assistant messages, and the final
// result event with cumulative usage and cost.
//
// Usage is read from the result event only. Assistant messages repeat their
// own usage on every content block, so adding those up would double count.
func parseEvent(line []byte) clitool.Event {
	m, err := clitool.ParseJSONEvent(line)
	if err != nil || m == nil {
		return clitool.Event{}
	}
	var ev clitool.Event
	switch t, _ := m["type"].(string); t {
	case "tool_use":
		ev.ToolName, _ = m["name"].(string)
	case "assistant":
		msg, _ := m["message"].(map[string]any)
		blocks, _ := msg["content"].([]any)
		for _, b := range blocks {
			block, _ := b.(map[string]any)
			if bt, _ := block["type"].(string); bt != "tool_use" {
				continue
			}
			if name, _ := block["name"].(string); name != "" {
				ev.ToolNames = append(ev.ToolNames, name)
			}
		}
	case "result":
		if usage, ok := m["usage"].(map[string]any); ok {
			// input_tokens is only the uncached remainder. With prompt
			// caching nearly all input is in the two cache fields.
			ev.CacheReadTokensDelta = intField(usage, "cache_read_input_tokens")
			ev.CacheCreationTokensDelta = intField(usage, "cache_creation_input_tokens")
			ev.PromptTokensDelta = intField(usage, "input_tokens") +
				ev.CacheReadTokensDelta + ev.CacheCreationTokensDelta
			ev.CompletionTokensDelta = intField(usage, "output_tokens")
		}
		if cost, ok := m["total_cost_usd"].(float64); ok {
			ev.CostUSDDelta = cost
		}
	}
	return ev
}

func intField(m map[string]any, key string) int {
	v, ok := m[key]
	if !ok {
		return 0
	}
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	}
	return 0
}
