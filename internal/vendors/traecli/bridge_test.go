package traecli

// 本文件用「测试二进制自启动」的方式模拟 traecli acp serve，
// 在不依赖真实登录态的情况下验证 JSON-RPC 握手、会话、流式增量与错误分类。

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"freetier2api-plugin/internal/core"
)

func TestACPBridgeEndToEnd(t *testing.T) {
	bridge := newBridge(DefaultConfig())
	bridge.commandFactory = func(_ Config, _ []string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFakeACPHelper$")
		cmd.Env = append(os.Environ(), "FAKE_ACP_HELPER=1")
		return cmd
	}
	defer bridge.reset(nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sessionID, err := bridge.getSession(ctx, "conv-1")
	if err != nil {
		t.Fatalf("getSession: %v", err)
	}
	if sessionID != "sess-1" {
		t.Fatalf("session = %q, want sess-1", sessionID)
	}

	var chunks []string
	result, err := bridge.prompt(ctx, sessionID, "gpt-5.1", "你好", func(evt updateEvent) error {
		chunks = append(chunks, evt.Text)
		return nil
	})
	if err != nil {
		t.Fatalf("prompt: %v", err)
	}
	if got := strings.Join(chunks, ""); got != "你好，世界" {
		t.Errorf("chunks = %q, want 你好，世界", got)
	}
	if result.StopReason != "end_turn" {
		t.Errorf("stopReason = %q", result.StopReason)
	}
	if result.Meta == nil {
		t.Error("missing _meta from prompt result")
	}
}

func TestFakeACPHelper(t *testing.T) {
	if os.Getenv("FAKE_ACP_HELPER") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	write := func(msg rpcMessage) {
		encoded, _ := json.Marshal(msg)
		_, _ = out.Write(encoded)
		_ = out.WriteByte('\n')
		_ = out.Flush()
	}
	for scanner.Scan() {
		var msg rpcMessage
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			continue
		}
		resp := rpcMessage{JSONRPC: "2.0", ID: msg.ID}
		switch msg.Method {
		case "initialize":
			resp.Result = mustJSON(map[string]any{"protocolVersion": 1})
		case "session/new":
			resp.Result = mustJSON(map[string]any{"sessionId": "sess-1"})
		case "session/set_config_option":
			resp.Result = mustJSON(map[string]any{})
		case "session/prompt":
			write(rpcMessage{
				JSONRPC: "2.0",
				Method:  "session/update",
				Params: mustJSON(map[string]any{
					"sessionId": "sess-1",
					"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "你好，"}},
				}),
			})
			write(rpcMessage{
				JSONRPC: "2.0",
				Method:  "session/update",
				Params: mustJSON(map[string]any{
					"sessionId": "sess-1",
					"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "世界"}},
				}),
			})
			resp.Result = mustJSON(map[string]any{
				"stopReason": "end_turn",
				"_meta": map[string]any{
					"_trae/tokenUsage": map[string]any{
						"last": map[string]any{"inputTokens": 10, "outputTokens": 5},
					},
				},
			})
		case "session/close":
			resp.Result = mustJSON(map[string]any{})
		default:
			resp.Result = mustJSON(map[string]any{})
		}
		write(resp)
	}
	os.Exit(0)
}

func fakeCommandFactory(_ Config, _ []string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestFakeACPHelper$")
	cmd.Env = append(os.Environ(), "FAKE_ACP_HELPER=1")
	return cmd
}

func TestAdapterExecute(t *testing.T) {
	a := newAdapter(core.Env{})
	a.bridge.commandFactory = fakeCommandFactory
	defer a.bridge.reset(nil)

	payload := []byte(`{"model":"gpt-5.1","messages":[{"role":"user","content":"你好"}]}`)
	resp, err := a.Execute(context.Background(), nil, &core.ExecuteRequest{
		Model:   "gpt-5.1",
		Payload: payload,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var doc struct {
		Object  string `json:"object"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(resp.Payload, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Object != "chat.completion" || len(doc.Choices) != 1 {
		t.Fatalf("unexpected response: %s", resp.Payload)
	}
	if doc.Choices[0].Message.Content != "你好，世界" {
		t.Errorf("content = %q", doc.Choices[0].Message.Content)
	}
}

type collectingSink struct {
	chunks []string
}

func (s *collectingSink) Emit(payload []byte) error {
	s.chunks = append(s.chunks, string(payload))
	return nil
}
func (s *collectingSink) Close(_ string) error { return nil }

func TestAdapterExecuteStream(t *testing.T) {
	a := newAdapter(core.Env{})
	a.bridge.commandFactory = fakeCommandFactory
	defer a.bridge.reset(nil)

	payload := []byte(`{"model":"gpt-5.1","messages":[{"role":"user","content":"你好"}]}`)
	sink := &collectingSink{}
	if err := a.ExecuteStream(context.Background(), nil, &core.ExecuteRequest{
		Model:   "gpt-5.1",
		Payload: payload,
		Stream:  true,
	}, sink); err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	joined := strings.Join(sink.chunks, "")
	if !strings.Contains(joined, `"content":"你好，"`) || !strings.Contains(joined, `"content":"世界"`) {
		t.Errorf("stream chunks missing content: %s", joined)
	}
	if !strings.Contains(joined, `"finish_reason":"stop"`) {
		t.Errorf("stream chunks missing finish_reason: %s", joined)
	}
}
