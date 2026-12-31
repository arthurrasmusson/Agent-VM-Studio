// SPDX-License-Identifier: Apache-2.0

package studio

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LLMPart is one content block inside a multimodal chat message.
type LLMPart struct {
	Type     string `json:"type"` // text | image_url
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

// LLMToolCall is one function call requested by the model.
type LLMToolCall struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

// LLMMessage represents one turn in a multimodal tool-calling conversation.
type LLMMessage struct {
	Role       string        `json:"role"` // system | user | assistant | tool
	Content    string        `json:"content,omitempty"`
	Parts      []LLMPart     `json:"parts,omitempty"`
	ToolCalls  []LLMToolCall `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	Name       string        `json:"name,omitempty"`
}

// LLMToolSpec describes one callable tool in JSON Schema form.
type LLMToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// LLMResponse is the normalized reply from an OpenAI or Anthropic endpoint.
type LLMResponse struct {
	Content   string
	Thinking  string
	ToolCalls []LLMToolCall
	Model     string
	Usage     map[string]any
}

// LLMClient invokes OpenAI-compatible and Anthropic-compatible multimodal chat endpoints.
type LLMClient struct {
	HTTP *http.Client
}

// NewLLMClient creates an LLMClient with a generous default timeout for vision/reasoning models.
func NewLLMClient() *LLMClient {
	return &LLMClient{
		HTTP: &http.Client{Timeout: 5 * time.Minute},
	}
}

// Complete sends messages and tool definitions to the model specified by profile.
func (c *LLMClient) Complete(ctx context.Context, profile ModelProfile, messages []LLMMessage, tools []LLMToolSpec) (LLMResponse, error) {
	if strings.EqualFold(profile.ProviderType, "anthropic") {
		return c.completeAnthropic(ctx, profile, messages, tools)
	}
	return c.completeOpenAI(ctx, profile, messages, tools)
}

func resolveProfileAPIKey(p ModelProfile) string {
	if strings.TrimSpace(p.APIKey) != "" {
		return strings.TrimSpace(p.APIKey)
	}
	if strings.TrimSpace(p.APIKeyEnv) != "" {
		if v := strings.TrimSpace(os.Getenv(p.APIKeyEnv)); v != "" {
			return v
		}
	}
	if prov := openCodeAuthProviderForURL(p.BaseURL, p.ProviderType); prov != "" {
		return readOpenCodeAuthKey(prov)
	}
	return ""
}

func openCodeAuthProviderForURL(baseURL, providerType string) string {
	u := strings.ToLower(baseURL)
	switch {
	case strings.Contains(u, "openrouter.ai"):
		return "openrouter"
	case strings.Contains(u, "anthropic.com") || strings.EqualFold(providerType, "anthropic"):
		return "anthropic"
	case strings.Contains(u, "openai.com"):
		return "openai"
	case strings.Contains(u, "z.ai"):
		return "zai"
	default:
		return ""
	}
}

func readOpenCodeAuthKey(provider string) string {
	home, err := os.UserHomeDir()
	if err != nil || provider == "" {
		return ""
	}
	paths := []string{
		filepath.Join(home, ".local", "share", "opencode", "auth.json"),
		filepath.Join(home, ".config", "opencode", "auth.json"),
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var doc map[string]struct {
			Key    string `json:"key"`
			Access string `json:"access"`
		}
		if json.Unmarshal(raw, &doc) != nil {
			continue
		}
		if entry, ok := doc[provider]; ok {
			if k := strings.TrimSpace(firstNonEmptyStr(entry.Key, entry.Access)); k != "" {
				return k
			}
		}
	}
	return ""
}

func normalizeModelForEndpoint(baseURL, model string) string {
	m := strings.TrimSpace(model)
	if strings.Contains(strings.ToLower(baseURL), "openrouter.ai") {
		m = strings.TrimPrefix(m, "openrouter/")
	}
	return m
}

func (c *LLMClient) httpClient() *http.Client {
	if c != nil && c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

func (c *LLMClient) completeOpenAI(ctx context.Context, profile ModelProfile, messages []LLMMessage, tools []LLMToolSpec) (LLMResponse, error) {
	endpoint := strings.TrimRight(profile.BaseURL, "/") + "/chat/completions"
	body := map[string]any{
		"model":    normalizeModelForEndpoint(profile.BaseURL, profile.Model),
		"messages": encodeOpenAIMessages(messages, profile.Vision),
	}
	if profile.Tools && len(tools) > 0 {
		body["tools"] = encodeOpenAITools(tools)
		body["tool_choice"] = "auto"
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return LLMResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return LLMResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := resolveProfileAPIKey(profile); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return LLMResponse{}, fmt.Errorf("request %s: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return LLMResponse{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return LLMResponse{}, fmt.Errorf("model API HTTP %d (%s): %s", resp.StatusCode, endpoint, truncateStr(string(respBytes), 400))
	}
	return decodeOpenAIResponse(respBytes)
}

func encodeOpenAIMessages(messages []LLMMessage, allowVision bool) []map[string]any {
	out := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		item := map[string]any{"role": m.Role}
		if m.ToolCallID != "" {
			item["tool_call_id"] = m.ToolCallID
		}
		if m.Name != "" {
			item["name"] = m.Name
		}
		item["content"] = encodeOpenAIContent(m, allowVision)
		if len(m.ToolCalls) > 0 {
			item["tool_calls"] = encodeOpenAIToolCalls(m.ToolCalls)
		}
		out = append(out, item)
	}
	return out
}

func encodeOpenAIContent(m LLMMessage, allowVision bool) any {
	if len(m.Parts) == 0 {
		return m.Content
	}
	var parts []map[string]any
	for _, p := range m.Parts {
		if p.Type == "image_url" && p.ImageURL != "" && allowVision {
			parts = append(parts, map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": p.ImageURL},
			})
		} else if p.Text != "" {
			parts = append(parts, map[string]any{"type": "text", "text": p.Text})
		}
	}
	if len(parts) == 0 {
		return m.Content
	}
	return parts
}

func encodeOpenAIToolCalls(tcs []LLMToolCall) []map[string]any {
	out := make([]map[string]any, 0, len(tcs))
	for _, tc := range tcs {
		argBytes, _ := json.Marshal(tc.Arguments)
		out = append(out, map[string]any{
			"id":   tc.ID,
			"type": "function",
			"function": map[string]any{
				"name":      tc.Name,
				"arguments": string(argBytes),
			},
		})
	}
	return out
}

func encodeOpenAITools(tools []LLMToolSpec) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Parameters,
			},
		})
	}
	return out
}

func decodeOpenAIResponse(raw []byte) (LLMResponse, error) {
	var doc struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return LLMResponse{}, fmt.Errorf("decode model response: %w", err)
	}
	if len(doc.Choices) == 0 {
		return LLMResponse{}, fmt.Errorf("model returned no choices")
	}
	msg := doc.Choices[0].Message
	content, thinkTag := splitThinkTags(msg.Content)
	thinking := strings.TrimSpace(strings.Join(nonEmptyList(msg.ReasoningContent, msg.Reasoning, thinkTag), "\n"))
	calls := make([]LLMToolCall, 0, len(msg.ToolCalls))
	for i, tc := range msg.ToolCalls {
		args := map[string]any{}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		id := tc.ID
		if id == "" {
			id = fmt.Sprintf("call_%d", i+1)
		}
		calls = append(calls, LLMToolCall{ID: id, Name: tc.Function.Name, Arguments: args})
	}
	return LLMResponse{
		Content:   strings.TrimSpace(content),
		Thinking:  thinking,
		ToolCalls: calls,
		Model:     doc.Model,
		Usage:     doc.Usage,
	}, nil
}

func (c *LLMClient) completeAnthropic(ctx context.Context, profile ModelProfile, messages []LLMMessage, tools []LLMToolSpec) (LLMResponse, error) {
	endpoint := strings.TrimRight(firstNonEmptyStr(profile.BaseURL, "https://api.anthropic.com"), "/")
	if !strings.HasSuffix(endpoint, "/v1/messages") {
		endpoint += "/v1/messages"
	}
	sysPrompt, anthMsgs := encodeAnthropicMessages(messages)
	body := map[string]any{
		"model":      profile.Model,
		"max_tokens": 4096,
		"messages":   anthMsgs,
	}
	if sysPrompt != "" {
		body["system"] = sysPrompt
	}
	if profile.Tools && len(tools) > 0 {
		body["tools"] = encodeAnthropicTools(tools)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return LLMResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return LLMResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	if key := resolveProfileAPIKey(profile); key != "" {
		req.Header.Set("x-api-key", key)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return LLMResponse{}, fmt.Errorf("request %s: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return LLMResponse{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return LLMResponse{}, fmt.Errorf("anthropic API HTTP %d: %s", resp.StatusCode, truncateStr(string(respBytes), 400))
	}
	return decodeAnthropicResponse(respBytes)
}

func encodeAnthropicMessages(messages []LLMMessage) (string, []map[string]any) {
	var sys []string
	var out []map[string]any
	for _, m := range messages {
		if m.Role == "system" {
			sys = append(sys, m.Content)
			continue
		}
		if m.Role == "tool" {
			out = append(out, map[string]any{
				"role": "user",
				"content": []map[string]any{{
					"type":        "tool_result",
					"tool_use_id": m.ToolCallID,
					"content":     m.Content,
				}},
			})
			continue
		}
		out = append(out, map[string]any{
			"role":    m.Role,
			"content": encodeAnthropicBlocks(m),
		})
	}
	return strings.Join(sys, "\n\n"), out
}

func encodeAnthropicBlocks(m LLMMessage) []map[string]any {
	var blocks []map[string]any
	if m.Content != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
	}
	for _, p := range m.Parts {
		if p.Type == "image_url" && strings.HasPrefix(p.ImageURL, "data:") {
			media, b64 := parseDataURI(p.ImageURL)
			if b64 != "" {
				blocks = append(blocks, map[string]any{
					"type":   "image",
					"source": map[string]any{"type": "base64", "media_type": media, "data": b64},
				})
			}
		} else if p.Text != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
		}
	}
	for _, tc := range m.ToolCalls {
		blocks = append(blocks, map[string]any{
			"type":  "tool_use",
			"id":    tc.ID,
			"name":  tc.Name,
			"input": tc.Arguments,
		})
	}
	return blocks
}

func encodeAnthropicTools(tools []LLMToolSpec) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		out = append(out, map[string]any{
			"name":         t.Name,
			"description":  t.Description,
			"input_schema": t.Parameters,
		})
	}
	return out
}

func decodeAnthropicResponse(raw []byte) (LLMResponse, error) {
	var doc struct {
		Model   string `json:"model"`
		Content []struct {
			Type     string         `json:"type"`
			Text     string         `json:"text"`
			Thinking string         `json:"thinking"`
			ID       string         `json:"id"`
			Name     string         `json:"name"`
			Input    map[string]any `json:"input"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return LLMResponse{}, err
	}
	var texts, thinks []string
	var calls []LLMToolCall
	for _, b := range doc.Content {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "thinking":
			thinks = append(thinks, b.Thinking)
		case "tool_use":
			calls = append(calls, LLMToolCall{ID: b.ID, Name: b.Name, Arguments: b.Input})
		}
	}
	return LLMResponse{
		Content:   strings.TrimSpace(strings.Join(texts, "\n")),
		Thinking:  strings.TrimSpace(strings.Join(thinks, "\n")),
		ToolCalls: calls,
		Model:     doc.Model,
	}, nil
}

func splitThinkTags(s string) (string, string) {
	start := strings.Index(s, "<think>")
	end := strings.Index(s, "</think>")
	if start < 0 || end <= start {
		return s, ""
	}
	thinking := strings.TrimSpace(s[start+len("<think>") : end])
	cleaned := strings.TrimSpace(s[:start] + s[end+len("</think>"):])
	return cleaned, thinking
}

func parseDataURI(uri string) (string, string) {
	trimmed := strings.TrimPrefix(uri, "data:")
	semi := strings.Index(trimmed, ";base64,")
	if semi <= 0 {
		return "image/png", ""
	}
	return trimmed[:semi], trimmed[semi+len(";base64,"):]
}

func nonEmptyList(vals ...string) []string {
	var out []string
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			out = append(out, strings.TrimSpace(v))
		}
	}
	return out
}

func truncateStr(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "...[truncated]"
}
