package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// agentAPIBinaryFromWrapper resolves the executable from Antigravity's small
// agentapi.bat wrapper so multiline prompts can be passed directly to the
// language server without cmd.exe interpreting embedded newlines as commands.
func agentAPIBinaryFromWrapper(entry string) string {
	data, err := os.ReadFile(entry)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if !strings.HasPrefix(line, `"`) {
			continue
		}
		rest := line[1:]
		end := strings.IndexByte(rest, '"')
		if end < 0 {
			continue
		}
		candidate := rest[:end]
		if strings.EqualFold(filepath.Ext(candidate), ".exe") {
			return candidate
		}
	}
	return ""
}

// buildAgentAPICmd builds an Antigravity agentapi command and injects the
// current hub address and CSRF token. It invokes the wrapped executable
// directly when possible, preserving multiline room context as one argument.
func buildAgentAPICmd(ctx context.Context, a *AgentConfig, hub *HubInfo, args ...string) *exec.Cmd {
	entry := a.Entry
	commandArgs := args
	if strings.EqualFold(filepath.Ext(entry), ".bat") || strings.EqualFold(filepath.Ext(entry), ".cmd") {
		if executable := agentAPIBinaryFromWrapper(entry); executable != "" {
			entry = executable
			commandArgs = append([]string{"agentapi"}, args...)
		} else {
			commandArgs = append([]string{"/c", entry}, args...)
			entry = "cmd.exe"
		}
	} else if strings.EqualFold(filepath.Base(entry), "language_server.exe") {
		commandArgs = append([]string{"agentapi"}, args...)
	}
	cmd := exec.CommandContext(ctx, entry, commandArgs...)
	cmd.Env = append(os.Environ(),
		"ANTIGRAVITY_LS_ADDRESS=http://127.0.0.1:"+strconv.Itoa(hub.HTTPPort),
		"ANTIGRAVITY_CSRF_TOKEN="+hub.CSRFToken,
	)
	return cmd
}

// splitShellArgs 按空白切分命令行，双引号内的内容保持为整体。
func splitShellArgs(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for _, r := range s {
		switch {
		case r == '"':
			inQuote = !inQuote
		case (r == ' ' || r == '\t') && !inQuote:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// tokenizeTemplate 先按占位符切分模板，再对字面量部分做空白分词，
// {{prompt}}/{{workspace}}/{{task}} 各自成为完整的一个参数。
// 这样多行 prompt 不会被按空白打碎，占位符值也不会被 shell 二次解析。
func tokenizeTemplate(tpl string, vars map[string]string) []string {
	ph := []struct{ token, value string }{
		{"{{prompt}}", vars["prompt"]},
		{"{{workspace}}", vars["workspace"]},
		{"{{task}}", vars["task"]},
	}
	var out []string
	i := 0
	for i < len(tpl) {
		best, bestLen, bestVal := -1, 0, ""
		for _, p := range ph {
			if j := strings.Index(tpl[i:], p.token); j >= 0 && (best < 0 || j < best) {
				best, bestLen, bestVal = j, len(p.token), p.value
			}
		}
		if best < 0 {
			out = append(out, splitShellArgs(tpl[i:])...)
			break
		}
		if best > 0 {
			out = append(out, splitShellArgs(tpl[i:i+best])...)
		}
		out = append(out, bestVal)
		i += best + bestLen
	}
	return out
}

// buildOneshotCmd 按模板构建 oneshot-cli 命令；.bat/.cmd 入口用 cmd.exe /c 包裹，并合并成员的 Env。
func buildOneshotCmdCtx(ctx context.Context, a *AgentConfig, vars map[string]string) (*exec.Cmd, error) {
	args := tokenizeTemplate(a.Template, vars)
	if len(args) == 0 {
		return nil, fmt.Errorf("模板渲染为空命令: %q", a.Template)
	}
	var cmd *exec.Cmd
	ext := strings.ToLower(filepath.Ext(a.Entry))
	if ext == ".bat" || ext == ".cmd" {
		cmd = exec.CommandContext(ctx, "cmd.exe", append([]string{"/c", a.Entry}, args...)...)
	} else {
		cmd = exec.CommandContext(ctx, a.Entry, args...)
	}
	cmd.Env = os.Environ()
	for k, v := range a.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	return cmd, nil
}

// buildOneshotCmd 无超时的包装，派单等后台场景使用。
func buildOneshotCmd(a *AgentConfig, vars map[string]string) (*exec.Cmd, error) {
	return buildOneshotCmdCtx(context.Background(), a, vars)
}
