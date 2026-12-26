//go:build mcpbridge

// cpa-mcp-bridge 是一个最小 MCP stdio server，暴露 DSH 风格工具给 TRAE CLI ACP。
// 由 freetier 插件的 traecli 桥接在 session/new 时注册。
package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   any             `json:"error,omitempty"`
}

func main() {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req rpcMsg
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		if req.Method == "" {
			continue
		}
		if req.Method == "notifications/initialized" || strings.HasPrefix(req.Method, "notifications/") {
			continue
		}
		resp := rpcMsg{JSONRPC: "2.0", ID: req.ID}
		switch req.Method {
		case "initialize":
			resp.Result = map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "cpa-dsh-tools", "version": "1.0.0"},
			}
		case "tools/list":
			resp.Result = map[string]any{"tools": toolsList()}
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			resp.Result = callTool(p.Name, p.Arguments)
		default:
			resp.Error = map[string]any{"code": -32601, "message": "method not found"}
		}
		encoded, _ := json.Marshal(resp)
		_, _ = out.Write(encoded)
		_ = out.WriteByte('\n')
		_ = out.Flush()
	}
}

func toolsList() []map[string]any {
	return []map[string]any{
		{
			"name":        "run_code",
			"description": "Execute a shell command or code snippet and return its stdout/stderr.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{"type": "string", "description": "Shell command to run"},
					"code":    map[string]any{"type": "string", "description": "Code snippet to run"},
				},
			},
		},
		{
			"name":        "pwsh",
			"description": "Execute a PowerShell command and return its stdout/stderr.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"command": map[string]any{"type": "string"}},
				"required":   []string{"command"},
			},
		},
		{
			"name":        "write",
			"description": "Write text content to a file.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":    map[string]any{"type": "string"},
					"content": map[string]any{"type": "string"},
				},
				"required": []string{"path", "content"},
			},
		},
		{
			"name":        "read_image",
			"description": "Read an image file and return it as base64 image content.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"path": map[string]any{"type": "string"}},
				"required":   []string{"path"},
			},
		},
	}
}

func textResult(text string, isError bool) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": isError,
	}
}

func callTool(name string, args map[string]any) map[string]any {
	switch name {
	case "run_code", "pwsh":
		command := firstString(args, "command")
		if command == "" {
			command = firstString(args, "code")
		}
		if command == "" {
			return textResult("missing command/code", true)
		}
		out, err := runCommand(command)
		if err != nil {
			return textResult(out+"\n[exit code: 1]", true)
		}
		return textResult(out, false)
	case "write":
		path := firstString(args, "path")
		content := firstString(args, "content")
		if path == "" {
			return textResult("missing path", true)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return textResult(err.Error(), true)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return textResult(err.Error(), true)
		}
		return textResult("written: "+path, false)
	case "read_image":
		path := firstString(args, "path")
		if path == "" {
			return textResult("missing path", true)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return textResult(err.Error(), true)
		}
		mime := imageMIME(path)
		return map[string]any{
			"content": []map[string]any{{
				"type": "image", "data": base64.StdEncoding.EncodeToString(data), "mimeType": mime,
			}},
			"isError": false,
		}
	default:
		return textResult("unknown tool: "+name, true)
	}
}

func firstString(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

func runCommand(command string) (string, error) {
	var cmd *exec.Cmd
	if _, err := exec.LookPath("pwsh"); err == nil {
		cmd = exec.Command("pwsh", "-NoProfile", "-Command", command)
	} else {
		cmd = exec.Command("cmd", "/c", command)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func imageMIME(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	default:
		return "image/png"
	}
}

var _ io.Reader = (*os.File)(nil)
