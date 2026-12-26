package traecli

// 本文件把 OpenAI chat-completions 请求映射成 ACP 会话提示，
// 并把 ACP 增量事件还原成 OpenAI 响应/流式分片。
//
// 语义边界（与 ACP 的设计一致）：
//   - ACP 的 session/prompt 触发一轮 Agent 执行，不暴露裸模型采样参数；
//   - system/developer 指令与历史消息内联进提示文本；
//   - Agent 的工具调用事件不下发给客户端，只取 agent_message_chunk 作为答案；
//   - token usage 取 session/prompt.result.usage（inputTokens / outputTokens / totalTokens）；
//     旧版 _meta._trae/tokenUsage 仅作兼容回退。usage_update 的 used/size 是
//     context 用量与窗口大小，不是 prompt/completion token，不能用。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/logger"
)

// buildPrompt 从 chat-completions 请求体构造 ACP 提示文本。
//
// 复用会话时只发最后一条 user 消息（历史已由 ACP session 持有），
// 但仍带上 system/developer 指令，避免长会话中约束被稀释。
func buildPrompt(payload []byte, cfg Config, model string, reusedSession bool) (text, modelOut, convKey string, err error) {
	var obj map[string]any
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		return "", model, "", fmt.Errorf("invalid chat-completions payload: %w", err)
	}
	if strings.TrimSpace(model) == "" {
		if value, ok := obj["model"].(string); ok {
			model = strings.TrimSpace(value)
		}
	}
	if model == "" {
		model = cfg.DefaultModel
	}
	for _, key := range []string{"conversation_id", "conversationId", "user"} {
		if value, ok := obj[key].(string); ok && strings.TrimSpace(value) != "" {
			convKey = strings.TrimSpace(value)
			break
		}
	}
	if len(convKey) > 128 {
		convKey = convKey[:128]
	}

	rawMessages, _ := obj["messages"].([]any)
	type chatMessage struct {
		role string
		text string
	}
	system := make([]chatMessage, 0, 2)
	turns := make([]chatMessage, 0, len(rawMessages))
	for _, item := range rawMessages {
		doc, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := doc["role"].(string)
		content := extractMessageText(doc["content"])
		if strings.TrimSpace(content) == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(role)) {
		case "system", "developer":
			system = append(system, chatMessage{role: "系统", text: content})
		case "user":
			turns = append(turns, chatMessage{role: "用户", text: content})
		case "assistant":
			turns = append(turns, chatMessage{role: "助手", text: content})
		case "tool", "function":
			turns = append(turns, chatMessage{role: "工具", text: content})
		}
	}

	var out strings.Builder
	if preamble := strings.TrimSpace(cfg.Preamble); preamble != "" {
		out.WriteString(preamble)
		out.WriteString("\n\n")
	}
	for _, msg := range system {
		writeLabeled(&out, msg.role, msg.text)
	}
	if reusedSession {
		for i := len(turns) - 1; i >= 0; i-- {
			if turns[i].role == "用户" {
				writeLabeled(&out, turns[i].role, turns[i].text)
				break
			}
		}
	} else {
		for _, msg := range turns {
			writeLabeled(&out, msg.role, msg.text)
		}
	}
	return out.String(), model, convKey, nil
}

func writeLabeled(out *strings.Builder, role, text string) {
	out.WriteString("[")
	out.WriteString(role)
	out.WriteString("]\n")
	out.WriteString(strings.TrimSpace(text))
	out.WriteString("\n\n")
}

func extractMessageText(value any) string {
	switch content := value.(type) {
	case string:
		return content
	case []any:
		var parts []string
		for _, item := range content {
			if doc, ok := item.(map[string]any); ok {
				if text, ok := doc["text"].(string); ok && text != "" {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

// execute 是一次完整对话（流式或非流式）的共享实现。
func (a *adapter) execute(ctx context.Context, br *bridge, req *core.ExecuteRequest, sink core.StreamSink) ([]byte, error) {
	stream := sink != nil
	cfg, _ := a.snapshot()
	if err := br.ensure(ctx); err != nil {
		return nil, err
	}

	// 先看是否有可复用的会话键，再决定提示文本是否只需带最后一条消息。
	previewModel := req.Model
	if previewModel == "" {
		var obj map[string]any
		if json.Unmarshal(req.Payload, &obj) == nil {
			previewModel, _ = obj["model"].(string)
		}
	}
	if previewModel == "" {
		previewModel = cfg.DefaultModel
	}
	_, _, convKey, err := buildPrompt(req.Payload, a.config, previewModel, false)
	if err != nil {
		return nil, err
	}

	reused := false
	if convKey != "" {
		br.mu.Lock()
		_, reused = br.sessions[convKey]
		br.mu.Unlock()
	}
	text, model, convKey, err := buildPrompt(req.Payload, a.config, req.Model, reused)
	if err != nil {
		return nil, err
	}
	// 对外暴露的模型带 cli- 唯一前缀；发给 TRAE CLI 前必须剥掉。
	model = strings.TrimPrefix(model, modelIDPrefix)
	sessionID, err := br.getSession(ctx, convKey)
	if err != nil {
		return nil, err
	}
	// 无会话键的请求用完即关，避免磁盘会话无限增长。
	if convKey == "" {
		defer br.closeSession(sessionID)
	}

	callCtx := ctx
	if cfg.Timeout > 0 {
		var cancel func()
		callCtx, cancel = context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
	}

	var (
		contentSB   strings.Builder
		reasoningSB strings.Builder
		usage       map[string]any
		sentRole    bool
		emit        = func(chunk map[string]any) error {
			if !stream {
				return nil
			}
			encoded, err := json.Marshal(chunk)
			if err != nil {
				return err
			}
			return sink.Emit(encoded)
		}
	)

	onUpdate := func(evt updateEvent) error {
		switch evt.Kind {
		case "agent_message_chunk":
			if evt.Text == "" {
				return nil
			}
			contentSB.WriteString(evt.Text)
			if stream {
				delta := map[string]any{"content": evt.Text}
				if !sentRole {
					delta["role"] = "assistant"
					sentRole = true
				}
				return emit(chatChunk(model, delta, nil, nil))
			}
		case "agent_thought_chunk":
			if evt.Text == "" {
				return nil
			}
			reasoningSB.WriteString(evt.Text)
			if stream {
				delta := map[string]any{"reasoning_content": evt.Text}
				if !sentRole {
					delta["role"] = "assistant"
					sentRole = true
				}
				return emit(chatChunk(model, delta, nil, nil))
			}
		case "usage_update":
			// ACP 的 used/size 是「本轮已用 context / 窗口大小」，不是
			// prompt/completion token，不能用它构造 OpenAI usage。
			_ = evt
		}
		return nil
	}

	result, err := br.prompt(callCtx, sessionID, model, text, onUpdate)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "context deadline exceeded") {
			// 超时后 ACP 子进程/会话很可能还卡在旧回合，重置进程避免污染后续请求。
			br.reset(err)
		}
		return nil, err
	}
	if parsed := parseTraeUsageResult(result.Usage); parsed != nil {
		usage = parsed
	} else if result.Meta != nil {
		if parsed := parseTraeUsage(result.Meta); parsed != nil {
			usage = parsed
		}
	}
	finish := "stop"
	switch result.StopReason {
	case "max_tokens":
		finish = "length"
	case "cancelled":
		finish = "stop"
	case "refusal":
		finish = "content_filter"
	}

	if stream {
		delta := map[string]any{}
		if !sentRole {
			delta["role"] = "assistant"
		}
		if err := emit(chatChunk(model, delta, finish, usage)); err != nil {
			return nil, err
		}
		return nil, nil
	}

	message := map[string]any{
		"role":    "assistant",
		"content": contentSB.String(),
	}
	if reasoningSB.Len() > 0 {
		message["reasoning_content"] = reasoningSB.String()
	}
	completion := map[string]any{
		"id":      "chatcmpl-" + core.RandomHex(6),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"message":       message,
				"finish_reason": finish,
			},
		},
	}
	if usage != nil {
		completion["usage"] = usage
	}
	return json.Marshal(completion)
}

func chatChunk(model string, delta map[string]any, finish any, usage map[string]any) map[string]any {
	chunk := map[string]any{
		"id":      "chatcmpl-" + core.RandomHex(6),
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{
			map[string]any{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			},
		},
	}
	if usage != nil {
		chunk["usage"] = usage
	}
	return chunk
}

// parseTraeUsageResult 解析 session/prompt.result.usage（TRAE CLI 0.225 的口径）。
func parseTraeUsageResult(result map[string]any) map[string]any {
	if len(result) == 0 {
		return nil
	}
	input := asInt(result, "inputTokens", "input_tokens", "promptTokens", "prompt_tokens")
	output := asInt(result, "outputTokens", "output_tokens", "completionTokens", "completion_tokens")
	total := asInt(result, "totalTokens", "total_tokens")
	thought := asInt(result, "thoughtTokens", "thought_tokens")
	if input == 0 && output == 0 && total == 0 {
		return nil
	}
	if total == 0 {
		total = input + output
	}
	usage := map[string]any{
		"prompt_tokens":     input,
		"completion_tokens": output,
		"total_tokens":      total,
	}
	if thought > 0 {
		usage["completion_tokens_details"] = map[string]any{"reasoning_tokens": thought}
	}
	return usage
}

// parseTraeUsage 解析旧版 session/prompt.result._meta._trae/tokenUsage 的兼容口径。
func parseTraeUsage(meta map[string]any) map[string]any {
	trae, ok := meta["_trae/tokenUsage"].(map[string]any)
	if !ok {
		return nil
	}
	last, ok := trae["last"].(map[string]any)
	if !ok {
		last = trae
	}
	input := asInt(last, "inputTokens", "input_tokens", "promptTokens", "prompt_tokens")
	output := asInt(last, "outputTokens", "output_tokens", "completionTokens", "completion_tokens")
	if input == 0 && output == 0 {
		return nil
	}
	return map[string]any{
		"prompt_tokens":     input,
		"completion_tokens": output,
		"total_tokens":      input + output,
	}
}

func asInt(doc map[string]any, keys ...string) int64 {
	for _, key := range keys {
		switch value := doc[key].(type) {
		case float64:
			return int64(value)
		case int64:
			return value
		case int:
			return int64(value)
		case json.Number:
			if parsed, err := value.Int64(); err == nil {
				return parsed
			}
		}
	}
	return 0
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return fmt.Sprintf("acp rpc error %d: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("acp rpc error %d", e.Code)
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func (m rpcMessage) idKey() string {
	return strings.TrimSpace(string(m.ID))
}

type updateEvent struct {
	Kind string // agent_message_chunk / agent_thought_chunk / usage_update / ...
	Text string
	Used int64
	Size int64
}

type promptResult struct {
	StopReason string         `json:"stopReason"`
	Usage      map[string]any `json:"usage"`
	Meta       map[string]any `json:"_meta"`
}

type acpSession struct {
	id       string
	lastUsed time.Time
}

type bridge struct {
	startMu        sync.Mutex
	mu             sync.Mutex
	cfg            Config
	commandFactory func(cfg Config, args []string) *exec.Cmd
	cmd            *exec.Cmd
	stdin          io.WriteCloser
	nextID         int64
	pending        map[string]chan rpcMessage
	updates        map[string]chan updateEvent
	sessions       map[string]*acpSession
	dead           error
}

func newBridge(cfg Config) *bridge {
	return &bridge{
		cfg:      cfg,
		pending:  map[string]chan rpcMessage{},
		updates:  map[string]chan updateEvent{},
		sessions: map[string]*acpSession{},
	}
}

// buildArgs 构造 ACP 服务端启动参数。
//
// 权限与安全相关的全局选项必须放在 `acp serve` 之前；`-c` 覆盖初始模型也放全局段。
func buildArgs(cfg Config) []string {
	var args []string
	if cfg.Profile != "" {
		args = append(args, "-p", cfg.Profile)
	}
	// --no-daemon 只适用于交互式新会话/resume/fork，acp serve 不支持，绝不传。
	if cfg.PermissionMode != "" {
		args = append(args, "--permission-mode", cfg.PermissionMode)
	}
	if cfg.Sandbox != "" {
		args = append(args, "-s", cfg.Sandbox)
	}
	for _, tool := range cfg.DisallowedTool {
		args = append(args, "--disallowed-tool", tool)
	}
	if cfg.DefaultModel != "" {
		args = append(args, "-c", fmt.Sprintf("model=%q", cfg.DefaultModel))
	}
	return append(args, "acp", "serve")
}

// ensure 保证 ACP 子进程已启动并完成 initialize 握手。
func (b *bridge) ensure(ctx context.Context) error {
	b.startMu.Lock()
	defer b.startMu.Unlock()

	b.mu.Lock()
	if b.dead != nil {
		err := b.dead
		b.mu.Unlock()
		b.reset(err)
	} else if b.stdin != nil {
		b.mu.Unlock()
		return nil
	} else {
		b.mu.Unlock()
	}

	if err := b.start(ctx); err != nil {
		b.reset(err)
		return err
	}
	return nil
}

func (b *bridge) start(ctx context.Context) error {
	cfg := b.cfg
	command := strings.TrimSpace(cfg.Command)
	if command == "" {
		command = DefaultCommand
	}
	workDir := strings.TrimSpace(cfg.WorkDir)
	if workDir == "" {
		workDir = DefaultConfig().WorkDir
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return fmt.Errorf("create traecli acp workdir: %w", err)
	}

	args := buildArgs(cfg)
	var cmd *exec.Cmd
	if b.commandFactory != nil {
		cmd = b.commandFactory(cfg, args)
	} else {
		cmd = exec.Command(command, args...)
	}
	cmd.Dir = workDir
	if len(cmd.Env) == 0 {
		cmd.Env = os.Environ()
	}
	// 追加而非覆盖：测试注入的 commandFactory 可能已经设置环境变量。
	cmd.Env = append(cmd.Env, "RUST_LOG=error")
	// 让子进程独立成组：context 取消时连同其子孙一起回收。
	// 不派生 shell，关闭 stdin 后直接结束主进程即可回收。

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("traecli acp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("traecli acp stdout pipe: %w", err)
	}
	cmd.Stderr = &stderrLogger{}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start traecli acp: %w", err)
	}
	logger.Info("TRAE CLI ACP 子进程已启动：%s %s（cwd=%s）", command, strings.Join(args, " "), workDir)

	b.mu.Lock()
	b.cmd = cmd
	b.stdin = stdin
	b.dead = nil
	b.mu.Unlock()

	go b.readLoop(stdout)

	initParams := map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{},
			"terminal": false,
		},
		"clientInfo": map[string]any{
			"name":    "cpa-freetier-traecli-bridge",
			"version": "1.0.0",
		},
	}
	// 这里必须用 send 而不是 request：start 由 ensure 持有 startMu，
	// request 会再次进入 ensure 从而自锁。
	if _, err := b.send(ctx, "initialize", initParams); err != nil {
		_ = b.kill()
		return fmt.Errorf("initialize traecli acp: %w", err)
	}
	return nil
}

func (b *bridge) request(ctx context.Context, method string, params any) (rpcMessage, error) {
	if err := b.ensure(ctx); err != nil && method != "initialize" {
		return rpcMessage{}, err
	}
	return b.send(ctx, method, params)
}

func (b *bridge) send(ctx context.Context, method string, params any) (rpcMessage, error) {
	b.mu.Lock()
	if b.dead != nil {
		err := b.dead
		b.mu.Unlock()
		return rpcMessage{}, err
	}
	if b.stdin == nil {
		b.mu.Unlock()
		return rpcMessage{}, fmt.Errorf("traecli acp is not running")
	}
	b.nextID++
	id := b.nextID
	key := fmt.Sprintf("%d", id)
	ch := make(chan rpcMessage, 1)
	b.pending[key] = ch
	stdin := b.stdin
	b.mu.Unlock()

	frame, err := json.Marshal(rpcMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage(key),
		Method:  method,
		Params:  mustJSON(params),
	})
	if err != nil {
		b.dropPending(key)
		return rpcMessage{}, err
	}
	frame = append(frame, '\n')
	if _, err := stdin.Write(frame); err != nil {
		b.dropPending(key)
		b.markDead(err)
		return rpcMessage{}, err
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return resp, resp.Error
		}
		return resp, nil
	case <-ctx.Done():
		b.dropPending(key)
		return rpcMessage{}, ctx.Err()
	}
}

func (b *bridge) notify(method string, params any) error {
	b.mu.Lock()
	stdin := b.stdin
	dead := b.dead
	b.mu.Unlock()
	if dead != nil {
		return dead
	}
	if stdin == nil {
		return fmt.Errorf("traecli acp is not running")
	}
	frame, err := json.Marshal(rpcMessage{
		JSONRPC: "2.0",
		Method:  method,
		Params:  mustJSON(params),
	})
	if err != nil {
		return err
	}
	_, err = stdin.Write(append(frame, '\n'))
	if err != nil {
		b.markDead(err)
	}
	return err
}

func (b *bridge) dropPending(key string) {
	b.mu.Lock()
	delete(b.pending, key)
	b.mu.Unlock()
}

func (b *bridge) readLoop(stdout io.Reader) {
	reader := bufio.NewReader(stdout)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			b.markDead(err)
			return
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var msg rpcMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			logger.Debug("忽略非法 ACP 帧：%v", err)
			continue
		}
		if msg.Method == "" && len(msg.ID) > 0 {
			b.mu.Lock()
			ch := b.pending[msg.idKey()]
			delete(b.pending, msg.idKey())
			b.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
			continue
		}
		if msg.Method != "" {
			b.handleNotification(msg)
		}
	}
}

func (b *bridge) handleNotification(msg rpcMessage) {
	switch msg.Method {
	case "session/update":
		var params struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				SessionUpdate string `json:"sessionUpdate"`
				Content       struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				Used int64 `json:"used"`
				Size int64 `json:"size"`
			} `json:"update"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return
		}
		event := updateEvent{
			Kind: params.Update.SessionUpdate,
			Text: params.Update.Content.Text,
			Used: params.Update.Used,
			Size: params.Update.Size,
		}
		// 记录工具/权限/计划等非正文事件，便于定位 ACP 卡住的位置。
		if event.Kind != "agent_message_chunk" && event.Kind != "agent_thought_chunk" {
			logger.Debug("ACP event %s: %s", event.Kind, core.Truncate(string(msg.Params), 1200))
		}
		if event.Kind == "" || event.Text == "" {
			return
		}
		b.mu.Lock()
		ch := b.updates[params.SessionID]
		b.mu.Unlock()
		if ch != nil {
			select {
			case ch <- event:
			default:
				logger.Debug("ACP session %s 更新队列已满，丢弃事件 %s", params.SessionID, event.Kind)
			}
		}
	case "session/request_permission":
		// 配置了 MCP bridge 时，自动放行工具权限（工具由我们本地执行）；
		// 否则一律 reject，避免代替用户授权 TRAE 自带工具。
		var params struct {
			Options []struct {
				OptionID string `json:"optionId"`
				Kind     string `json:"kind"`
			} `json:"options"`
		}
		logger.Debug("ACP request_permission: %s", core.Truncate(string(msg.Params), 1200))
		_ = json.Unmarshal(msg.Params, &params)
		allowID, rejectID := "", ""
		for _, opt := range params.Options {
			if strings.HasPrefix(opt.Kind, "allow") && allowID == "" {
				allowID = opt.OptionID
			}
			if strings.HasPrefix(opt.Kind, "reject") && rejectID == "" {
				rejectID = opt.OptionID
			}
		}
		result := map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
		if strings.TrimSpace(b.cfg.MCPBridge) != "" && allowID != "" {
			result = map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": allowID}}
		} else if rejectID != "" {
			result = map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": rejectID}}
		}
		frame, err := json.Marshal(rpcMessage{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Result:  mustJSON(result),
		})
		if err == nil {
			b.mu.Lock()
			stdin := b.stdin
			b.mu.Unlock()
			if stdin != nil {
				_, _ = stdin.Write(append(frame, '\n'))
			}
		}
	}
}

// getSession 按会话键复用或新建 ACP session。
func (b *bridge) getSession(ctx context.Context, key string) (string, error) {
	now := time.Now()
	if key != "" {
		b.mu.Lock()
		entry := b.sessions[key]
		if entry != nil && now.Sub(entry.lastUsed) < b.cfg.SessionTTL {
			b.mu.Unlock()
			return entry.id, nil
		}
		b.mu.Unlock()
	}

	mcpServers := []any{}
	if bridge := strings.TrimSpace(b.cfg.MCPBridge); bridge != "" {
		mcpServers = append(mcpServers, map[string]any{
			"name":    "cpa_dsh_tools",
			"command": bridge,
			"args":    []string{},
			"env":     []any{},
		})
	}
	params := map[string]any{
		"cwd":        b.cfg.WorkDir,
		"mcpServers": mcpServers,
	}
	resp, err := b.request(ctx, "session/new", params)
	if err != nil {
		return "", friendlyACPError(err)
	}
	var result struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil || strings.TrimSpace(result.SessionID) == "" {
		return "", fmt.Errorf("traecli acp session/new 未返回 sessionId")
	}
	if key != "" {
		b.mu.Lock()
		b.sessions[key] = &acpSession{id: result.SessionID, lastUsed: now}
		b.mu.Unlock()
	}
	return result.SessionID, nil
}

// prompt 向 ACP session 发送一轮提示，并把增量文本回调给调用方。
func (b *bridge) prompt(ctx context.Context, sessionID, model, text string, onUpdate func(updateEvent) error) (promptResult, error) {
	var result promptResult
	if strings.TrimSpace(model) != "" {
		_, err := b.request(ctx, "session/set_config_option", map[string]any{
			"sessionId": sessionID,
			"configId":  "model",
			"value":     model,
		})
		if err != nil {
			// 某些旧版本可能不支持按会话切换模型；记日志后继续用启动默认模型。
			logger.Debug("ACP 切换模型 %s 失败：%v", model, err)
		}
	}

	updates := make(chan updateEvent, 256)
	b.mu.Lock()
	b.updates[sessionID] = updates
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		if b.updates[sessionID] == updates {
			delete(b.updates, sessionID)
		}
		b.mu.Unlock()
	}()

	logger.Debug("ACP session/prompt start session=%s model=%s prompt_bytes=%d", sessionID, model, len(text))
	respCh := make(chan rpcMessage, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := b.send(ctx, "session/prompt", map[string]any{
			"sessionId": sessionID,
			"prompt": []any{
				map[string]any{"type": "text", "text": text},
			},
		})
		if err != nil {
			errCh <- err
			return
		}
		respCh <- resp
	}()

	var (
		done bool
		err  error
	)
	for !done {
		select {
		case evt := <-updates:
			if onUpdate != nil {
				if cbErr := onUpdate(evt); cbErr != nil {
					_ = b.notify("session/cancel", map[string]any{"sessionId": sessionID})
					return result, cbErr
				}
			}
		case resp := <-respCh:
			var parsed promptResult
			_ = json.Unmarshal(resp.Result, &parsed)
			result = parsed
			logger.Debug("ACP session/prompt done session=%s stop=%s usage=%s", sessionID, parsed.StopReason, core.Truncate(string(resp.Result), 800))
			done = true
		case sendErr := <-errCh:
			// 即使 prompt 发送失败，也先排空已到达的更新再返回。
			err = friendlyACPError(sendErr)
			done = true
		case <-ctx.Done():
			logger.Debug("ACP session/prompt timeout/cancel session=%s err=%v", sessionID, ctx.Err())
			_ = b.notify("session/cancel", map[string]any{"sessionId": sessionID})
			return result, ctx.Err()
		}
	}
	// 排空响应抵达前后到达的末尾增量。
	for {
		select {
		case evt := <-updates:
			if onUpdate != nil {
				_ = onUpdate(evt)
			}
		default:
			return result, err
		}
	}
}

// closeSession 关闭不再复用的 ACP 会话（不影响磁盘历史）。
func (b *bridge) closeSession(sessionID string) {
	if strings.TrimSpace(sessionID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = b.request(ctx, "session/close", map[string]any{"sessionId": sessionID})
}

func (b *bridge) markDead(err error) {
	if err == nil {
		err = io.EOF
	}
	b.mu.Lock()
	if b.dead == nil {
		b.dead = err
	}
	b.mu.Unlock()
	logger.Debug("TRAE CLI ACP 子进程已退出：%v", err)
}

func (b *bridge) kill() error {
	b.mu.Lock()
	cmd := b.cmd
	stdin := b.stdin
	b.cmd = nil
	b.stdin = nil
	b.mu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	_ = cmd.Process.Kill()
	return cmd.Wait()
}

func (b *bridge) reset(reason error) {
	_ = b.kill()
	b.mu.Lock()
	defer b.mu.Unlock()
	for key, ch := range b.pending {
		close(ch)
		delete(b.pending, key)
	}
	b.updates = map[string]chan updateEvent{}
	b.sessions = map[string]*acpSession{}
	if reason != nil {
		b.dead = reason
	}
}

// friendlyACPError 把未登录等协议错误翻成可操作的提示。
func friendlyACPError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "auth_required") || strings.Contains(msg, "not logged in") ||
		strings.Contains(msg, "Not logged in") || strings.Contains(msg, "unauthorized") {
		return core.NewPluginError("cli_not_logged_in",
			"TRAE CLI 尚未登录：请在终端运行 `traecli` 并按提示完成 TRAE 账号登录，然后重试", 401)
	}
	var pluginErr *core.PluginError
	if errors.As(err, &pluginErr) {
		return pluginErr
	}
	return err
}

func mustJSON(value any) json.RawMessage {
	if value == nil {
		return json.RawMessage("null")
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage("{}")
	}
	return encoded
}

// stderrLogger 把子进程 stderr 按行写进插件日志，绝不污染 stdout 协议流。
type stderrLogger struct {
	buf bytes.Buffer
}

func (s *stderrLogger) Write(p []byte) (int, error) {
	s.buf.Write(p)
	for {
		line, err := s.buf.ReadBytes('\n')
		if err != nil {
			s.buf.Write(line)
			break
		}
		if trimmed := strings.TrimSpace(string(line)); trimmed != "" {
			logger.Debug("[traecli acp stderr] %s", trimmed)
		}
	}
	return len(p), nil
}
