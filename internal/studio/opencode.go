// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func (ae *AgentEngine) runOpenCode(ctx context.Context, run *ActiveRun, req PromptRequest) (string, error) {
	ocBin, err := exec.LookPath("opencode")
	if err != nil {
		return "", fmt.Errorf("opencode CLI not found in PATH; install opencode or switch mode to computer-use")
	}
	argv := buildOpenCodeArgv(req, ae.resolveOpenCodeModel(req.ModelID))
	cmd := exec.CommandContext(ctx, ocBin, argv...)
	cmd.Env = buildOpenCodeEnv()

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start opencode: %w", err)
	}

	msg, _ := ae.Store.AppendMessage(Message{
		SessionID: req.SessionID,
		Role:      "assistant",
		Content:   "",
		Meta:      map[string]any{"engine": "opencode"},
	})
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var textBuf, thinkBuf strings.Builder
	var toolCalls []ToolCallRecord

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		parseOpenCodeEvent(line, &textBuf, &thinkBuf, &toolCalls)
		msg.Content = strings.TrimSpace(textBuf.String())
		msg.Thinking = strings.TrimSpace(thinkBuf.String())
		msg.ToolCalls = toolCalls
		_ = ae.Store.UpdateMessage(msg)
		ae.Hub.Publish(Event{Type: "session.message", SessionID: req.SessionID, Data: msg})
	}
	if err := cmd.Wait(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return msg.Content, fmt.Errorf("opencode exited: %s: %w", truncateStr(detail, 300), err)
		}
		return msg.Content, err
	}
	return msg.Content, nil
}

func (ae *AgentEngine) resolveOpenCodeModel(modelID string) string {
	if strings.HasPrefix(modelID, "opencode:") {
		parts := strings.SplitN(strings.TrimPrefix(modelID, "opencode:"), ":", 2)
		if len(parts) == 2 {
			return parts[0] + "/" + parts[1]
		}
	}
	if p, err := ae.Store.ResolveModel(modelID); err == nil {
		if strings.Contains(strings.ToLower(p.BaseURL), "openrouter.ai") {
			return "openrouter/" + normalizeModelForEndpoint(p.BaseURL, p.Model)
		}
	}
	return ""
}

func buildOpenCodeArgv(req PromptRequest, model string) []string {
	argv := []string{"run", "--format", "json", "--thinking"}
	if model != "" {
		argv = append(argv, "--model", model)
	}
	if req.OpenCodeAttach != "" {
		argv = append(argv, "--attach", req.OpenCodeAttach)
	}
	prompt := req.Prompt
	if len(req.Targets) > 0 {
		prompt = fmt.Sprintf("[NOCA Studio active VM targets: %s. Use the noca-studio MCP tools (vm_screenshot, vm_click, vm_type, vm_key, vm_exec, vm_read_file, vm_write_file, vm_list) to inspect and control these VMs.]\n\n%s",
			strings.Join(req.Targets, ", "), req.Prompt)
	}
	argv = append(argv, prompt)
	return argv
}

func buildOpenCodeEnv() []string {
	env := os.Environ()
	exe, err := os.Executable()
	if err != nil {
		return env
	}
	cleanExe := filepath.Clean(exe)
	mcpCmd := []string{cleanExe, "mcp"}
	if filepath.Base(cleanExe) == "noca" {
		mcpCmd = []string{cleanExe, "studio", "mcp"}
	}
	mcpCfg := map[string]any{
		"mcp": map[string]any{
			"noca-studio": map[string]any{
				"type":    "local",
				"command": mcpCmd,
				"enabled": true,
			},
		},
	}
	if raw, err := json.Marshal(mcpCfg); err == nil {
		env = append(env, "OPENCODE_CONFIG_CONTENT="+string(raw))
	}
	return env
}

func parseOpenCodeEvent(line string, textBuf, thinkBuf *strings.Builder, calls *[]ToolCallRecord) {
	var ev map[string]any
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		textBuf.WriteString(line + "\n")
		return
	}
	evType, _ := ev["type"].(string)
	part, _ := ev["part"].(map[string]any)
	switch evType {
	case "text":
		if t := firstNonEmptyStr(strArg(part, "text", ""), strArg(ev, "text", "")); t != "" {
			textBuf.WriteString(t)
		}
	case "reasoning":
		if t := firstNonEmptyStr(strArg(part, "text", ""), strArg(ev, "text", "")); t != "" {
			thinkBuf.WriteString(t)
		}
	case "tool_use":
		if part != nil {
			*calls = append(*calls, decodeOpenCodeToolPart(part))
		}
	case "error":
		if errObj, _ := ev["error"].(map[string]any); errObj != nil {
			textBuf.WriteString("\n[opencode error] " + strArg(errObj, "message", line) + "\n")
		}
	}
}

func decodeOpenCodeToolPart(part map[string]any) ToolCallRecord {
	state, _ := part["state"].(map[string]any)
	input, _ := state["input"].(map[string]any)
	status := firstNonEmptyStr(strArg(state, "status", ""), "ok")
	if status == "completed" {
		status = "ok"
	}
	return ToolCallRecord{
		ID:     strArg(part, "callID", strArg(part, "id", "")),
		Name:   strArg(part, "tool", "tool"),
		Args:   input,
		Result: truncateStr(strArg(state, "output", ""), 8000),
		Error:  strArg(state, "error", ""),
		Status: status,
		VM:     strArg(input, "vm", ""),
	}
}
