package trae

// 本文件实现 Trae 家族（Trae 国内版 / Trae 国际版）的对话转发：
// 请求体改写、IDE 请求头装配与 SSE 事件转换。
//
// 协议基线：TraeCode CN 桌面端 llm_raw_chat（与 Trae2api-cn 参考实现对齐），
// 两个实例共享同一套协议实现，差异由 Config/profile 描述：
//   - 国内版（traecn）：raw_chat_function=chat_v3，IDE 版本 3.3.104
//   - 国际版（traeglobal）：与国内版同协议，仅域名与 client_id 不同；
//     国际版无签到活动，额度走独立的 v1 端点（见 tasks.go 的 Config.QuotaPath）。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"math/big"
	"net/url"
	"sync"
	"freetier2api-plugin/internal/logger"
)

// ---- 端点与实例 profile ----

type Region string

const (
	RegionCN     Region = "cn"
	RegionGlobal Region = "global"

	VendorIDCN       = "traecn"
	VendorNameCN     = "Trae 国内版"
	VendorIDGlobal   = "traeglobal"
	VendorNameGlobal = "Trae 国际版"

	HostChatCN    = "https://trae-api-cn.mchost.guru"
	HostAuthCN    = "https://api.trae.cn"
	HostConsoleCN = "https://www.trae.cn"
	ClientIDCN    = "en1oxy7wnw8j9n"
	// 国内版 IDE 版本号。上游按构建号（X-Ide-Version-Code）下发不同模型目录：
	// 20260806 起才有 deepseek-v4.1-flash，更早的构建号会被降级成旧清单。
	// 这两个值可用 <实例ID>_ide_version / <实例ID>_ide_version_code 覆盖（见 adapter.Configure），
	// 例如 traecn_ide_version_code；两条产品线版本体系不同，必须按实例配置。
	IDEVersionCN = "3.3.104"
	// IDEVersionCodeCN 是国内版 IDE 的构建号，与 X-Ide-Version-Code 一起下发。
	IDEVersionCodeCN = "20260922"

	// 国际版（新加坡）
	HostChatGlobal       = "https://coresg-normal.trae.ai"
	HostAuthGlobal       = "https://growsg-normal.trae.ai"
	HostConsoleGlobal    = "https://www.trae.ai"
	ClientIDGlobal       = "ono9krqynydwx5"
	IDEVersionGlobal     = "3.3.67"
	IDEVersionCodeGlobal = "20260401"

	// DeviceBrandCN 是国内版上报的设备型号。
	DeviceBrandCN = "83DG"

	// 公共端点路径（两个实例共用）
	EpChat          = "/api/ide/v2/llm_raw_chat"
	EpModels        = "/api/ide/v1/get_detail_param"
	EpExchange      = "/cloudide/api/v3/trae/oauth/ExchangeToken"
	EpUserInfo      = "/cloudide/api/v3/trae/GetUserInfo"
	EpCheckinStatus = "/trae/api/v2/ug/checkin_credits/status"
	EpCheckinClaim  = "/trae/api/v2/ug/checkin_credits/claim"
	EpEntUsage      = "/trae/api/v2/pay/ide_user_ent_usage"
	// EpEntUsageGlobal 是国际版额度端点：路径版本与国内版不同（v1），
	// 打在鉴权域（growsg-normal）而不是对话域。
	EpEntUsageGlobal = "/trae/api/v1/pay/ide_user_ent_usage"

	AppID = "6eefa01c-1036-4c7e-9ca5-d891f63bfcd8"
)

// Config 是一个 Trae 实例的完整 profile。
type Config struct {
	VendorID   string
	VendorName string
	Region     Region

	ChatHost    string
	AuthHost    string
	RefreshHost string
	CheckinHost string
	QuotaHost   string
	// QuotaPath 是额度端点路径：两个区域版本不同（国内 v2 / 国际 v1）。
	QuotaPath   string
	ConsoleHost string

	ClientID       string
	IDEVersion     string
	IDEVersionCode string
	Function       string
	DefaultModel   string
	AppID          string
	// DeviceBrand 只用于模型目录请求（get_detail_param 要求带设备型号）。
	DeviceBrand string
}

// ConfigFor 返回国内/国际版默认配置（保留给协议层测试使用）。
func ConfigFor(r Region) Config {
	if r == RegionGlobal {
		return Config{
			VendorID:       VendorIDGlobal,
			VendorName:     VendorNameGlobal,
			Region:         RegionGlobal,
			ChatHost:       HostChatGlobal,
			AuthHost:       HostAuthGlobal,
			RefreshHost:    HostAuthGlobal,
			CheckinHost:    "", // 国际版无签到活动（上游无此端点）
			QuotaHost:      HostAuthGlobal,
			QuotaPath:      EpEntUsageGlobal,
			ConsoleHost:    HostConsoleGlobal,
			ClientID:       ClientIDGlobal,
			IDEVersion:     IDEVersionGlobal,
			IDEVersionCode: IDEVersionCodeGlobal,
			Function:       "chat_v3",
			DefaultModel:   "glm-5.2",
			AppID:          AppID,
			DeviceBrand:    "PC",
		}
	}
	return Config{
		VendorID:       VendorIDCN,
		VendorName:     VendorNameCN,
		Region:         RegionCN,
		ChatHost:       HostChatCN,
		AuthHost:       HostAuthCN,
		RefreshHost:    HostAuthCN,
		CheckinHost:    HostAuthCN,
		QuotaHost:      HostAuthCN,
		QuotaPath:      EpEntUsage,
		ConsoleHost:    HostConsoleCN,
		ClientID:       ClientIDCN,
		IDEVersion:     IDEVersionCN,
		IDEVersionCode: IDEVersionCodeCN,
		Function:       "chat_v3",
		DefaultModel:   "glm-5.2",
		AppID:          AppID,
		DeviceBrand:    DeviceBrandCN,
	}
}

// ConfigForVendor 返回某个供应商实例的 profile。
func ConfigForVendor(vendorID string) (Config, bool) {
	switch vendorID {
	case VendorIDCN:
		return ConfigFor(RegionCN), true
	case VendorIDGlobal:
		return ConfigFor(RegionGlobal), true
	default:
		return Config{}, false
	}
}

// AllConfigs 返回两个实例的 profile，顺序与历史注册顺序一致。
func AllConfigs() []Config {
	return []Config{ConfigFor(RegionCN), ConfigFor(RegionGlobal)}
}

func (c Config) clientUA() string { return "Trae/" + c.IDEVersion }

func (c Config) supportsCheckin() bool { return c.Region == RegionCN }

func configForCredential(cred *Credential) Config {
	if cred == nil {
		return ConfigFor(RegionCN)
	}
	if cfg, okConfig := ConfigForVendor(cred.Vendor); okConfig {
		return cfg
	}
	return ConfigFor(cred.Region)
}

// ---- 对话转发 ----

type ChatRequest struct {
	Credential *Credential
	Profile    Config
	Body       []byte
	Stream     bool
	// catalog 是实例级模型目录缓存；nil 表示不缓存（测试与一次性调用）。
	catalog *catalogCache
}

type StreamChunkHandler func(chunk []byte) error

// ApplyTraeHeaders 装配 TraeCode IDE 请求头。
//
// 头集合与 Trae2api-cn 的 build_traecode_headers 一致：模型/函数绑定除请求体
// 外还要在 X-App-Function / X-Ide-Function 上双写，缺一个都可能被网关拒绝。
func ApplyTraeHeaders(req *http.Request, cred *Credential, cfg Config, stream bool) {
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("Connection", "keep-alive")

	at := cred.AccessToken
	req.Header.Set("Authorization", "Cloud-IDE-JWT "+at)
	req.Header.Set("X-Cloudide-Token", at)
	req.Header.Set("X-Ide-Token", at)
	if cred.UID != "" {
		req.Header.Set("X-Uid", cred.UID)
	}
	req.Header.Set("X-App-Id", cfg.AppID)
	req.Header.Set("X-App-Version", "default")
	req.Header.Set("X-App-Version-Code", cfg.IDEVersionCode)
	req.Header.Set("X-Ide-Version", cfg.IDEVersion)
	req.Header.Set("X-Ide-Version-Code", cfg.IDEVersionCode)
	req.Header.Set("X-Ide-Version-Type", "stable")
	req.Header.Set("X-App-Function", cfg.Function)
	req.Header.Set("X-Ide-Function", cfg.Function)
	req.Header.Set("X-Request-Id", newUUID())
	req.Header.Set("X-Custom-Trace-Id", core.RandomHex(16))
	req.Header.Set("X-Device-Type", "windows")
	req.Header.Set("Request-Traffic-Type", "prod")
	req.Header.Set("User-Agent", cfg.clientUA())
	if cred.MachineID != "" {
		req.Header.Set("X-Machine-Id", cred.MachineID)
	}
	if cred.DeviceID != "" {
		req.Header.Set("X-Device-Id", cred.DeviceID)
	}
}

// requestModelName 从 OpenAI 请求体里取出模型名（缺省用 profile 默认值）。
func requestModelName(src []byte, cfg Config) string {
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		return cfg.DefaultModel
	}
	if model, ok := obj["model"].(string); ok && strings.TrimSpace(model) != "" {
		return strings.TrimSpace(model)
	}
	return cfg.DefaultModel
}

// PrepareBody 把 OpenAI 风格请求体改写为 TraeCode llm_raw_chat 请求体。
//
// 关键差异（相对旧版 llm_utils_chat 路径）：
//   - model_name 必须是上游 wire id（目录 model_detail_list 里的精确值），
//     config_name 是目录里的配置名，两者都由 catalogCache.resolve 解析；
//   - raw_chat_function 同时进请求体与请求头；
//   - conversation_id / session_id 每次请求新生成。
func PrepareBody(src []byte, cfg Config, resolved ResolvedModel) ([]byte, string, error) {
	var obj map[string]any
	if err := json.Unmarshal(src, &obj); err != nil {
		return src, resolved.ConfigName, err
	}

	sessionID := newUUID()
	obj["config_name"] = resolved.ConfigName
	obj["model_name"] = resolved.WireName
	obj["conversation_id"] = sessionID
	obj["session_id"] = sessionID
	obj["stream"] = true
	obj["raw_chat_function"] = cfg.Function
	obj["config_source"] = 1
	delete(obj, "model")
	delete(obj, "function")
	if _, hasMaxTokens := obj["max_tokens"]; !hasMaxTokens {
		if maxCompletionTokens, hasAlias := obj["max_completion_tokens"]; hasAlias {
			obj["max_tokens"] = maxCompletionTokens
		}
	}
	delete(obj, "max_completion_tokens")

	// 归一化 tools 数组：OpenAI 风格的 [{type: "function", function: {...}}] 转为 Trae 扁平格式 [{name: "...", parameters: {...}}]
	if rawTools, ok := obj["tools"].([]any); ok && len(rawTools) > 0 {
		normalized := make([]any, 0, len(rawTools))
		for _, item := range rawTools {
			toolMap, isMap := item.(map[string]any)
			if !isMap {
				continue
			}
			// 如果包含嵌套的 function 对象，将其属性提升到顶层并丢弃 type 包装
			if fnObj, hasFn := toolMap["function"].(map[string]any); hasFn && fnObj != nil {
				flatTool := make(map[string]any, len(fnObj)+len(toolMap))
				// 复制其他可能存在的辅助字段（如 strict 等）
				for k, v := range toolMap {
					if k != "type" && k != "function" {
						flatTool[k] = v
					}
				}
				// 覆盖 function 内部的核心字段（name, description, parameters）
				for k, v := range fnObj {
					flatTool[k] = v
				}
				normalized = append(normalized, flatTool)
			} else {
				// 已经为扁平格式，直接保留
				normalized = append(normalized, toolMap)
			}
		}
		obj["tools"] = normalized
	}

	if msgs, ok := obj["messages"].([]any); ok {
		for _, mi := range msgs {
			m, ok := mi.(map[string]any)
			if !ok {
				continue
			}
			// TraeCode 的 ChatMessageData 用 content 块数组；字符串内容包一层。
			content, present := m["content"]
			if present {
				if s, ok := content.(string); ok {
					m["content"] = []any{map[string]any{"type": "text", "text": s}}
				}
			}
		}
	}

	data, err := json.Marshal(obj)
	return data, resolved.ConfigName, err
}

// Chat 执行一次非流式对话（内部仍走上游 SSE，聚合后返回 OpenAI 结构）。
func Chat(ctx context.Context, baseURL string, req ChatRequest) ([]byte, error) {
	respBody, model, errDo := doTraeRequest(ctx, baseURL, req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() { _ = respBody.Close() }()
	toolText := newToolText(req.Body, model)

	var (
		contentSB   strings.Builder
		reasoningSB strings.Builder
		usage       map[string]any
		finish      = "stop"
		completed   bool
	)

	scanner := bufio.NewScanner(respBody)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var currentEvent string

	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event:") {
			currentEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			completed = true
			break
		}
		if data == "" {
			continue
		}

		var payload map[string]any
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			continue
		}

		switch currentEvent {
		case "output":
			if calls, _ := payload["tool_calls"].([]any); len(calls) > 0 {
				toolText = nil
			}
			if r, ok := payload["response"].(string); ok {
				contentSB.WriteString(r)
			}
			if rc, ok := payload["reasoning_content"].(string); ok {
				reasoningSB.WriteString(rc)
			}
		case "token_usage":
			usage = mapUsage(payload)
		case "error":
			code, _ := payload["code"].(float64)
			msg, _ := payload["message"].(string)
			return nil, fmt.Errorf("trae upstream error: code=%.0f msg=%s", code, msg)
		case "done":
			completed = true
			if fr, ok := payload["finish_reason"].(string); ok && fr != "" {
				finish = fr
			}
		}
	}

	message := map[string]any{
		"role":              "assistant",
		"content":           contentSB.String(),
		"reasoning_content": reasoningSB.String(),
	}
	if completed && scanner.Err() == nil && finish == "stop" {
		if _, calls := toolText.recover(contentSB.String()); len(calls) > 0 {
			message["content"] = nil
			message["tool_calls"] = openAIToolCalls(calls, false)
			finish = "tool_calls"
		}
	}
	out := map[string]any{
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
		out["usage"] = usage
	}

	return json.Marshal(out)
}

// ChatStream 执行一次流式对话，把上游 SSE 增量转换成 OpenAI chunk。
func ChatStream(ctx context.Context, baseURL string, req ChatRequest, onChunk StreamChunkHandler) error {
	respBody, model, errDo := doTraeRequest(ctx, baseURL, req)
	if errDo != nil {
		return errDo
	}
	defer func() { _ = respBody.Close() }()
	toolText := newToolText(req.Body, model)

	scanner := bufio.NewScanner(respBody)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var currentEvent string
	chunkID := "chatcmpl-" + core.RandomHex(6)
	created := time.Now().Unix()

	emit := func(delta map[string]any, finishReason any) error {
		chunk := map[string]any{
			"id":      chunkID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []any{
				map[string]any{
					"index":         0,
					"delta":         delta,
					"finish_reason": finishReason,
				},
			},
		}
		rawChunk, errMarshal := json.Marshal(chunk)
		if errMarshal != nil {
			return errMarshal
		}
		return onChunk(rawChunk)
	}
	emitFinish := func(reason string) error {
		text := ""
		var calls []textToolCall
		if reason == "" || reason == "stop" {
			text, calls = toolText.finish()
		} else {
			text = toolText.passthrough()
		}
		if len(calls) > 0 {
			if errEmit := emit(map[string]any{"tool_calls": openAIToolCalls(calls, true)}, nil); errEmit != nil {
				return errEmit
			}
			return emit(map[string]any{}, "tool_calls")
		}
		if text != "" {
			if errEmit := emit(map[string]any{"content": text}, nil); errEmit != nil {
				return errEmit
			}
		}
		return emit(map[string]any{}, "stop")
	}

	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event:") {
			currentEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			if toolText != nil {
				return emitFinish("")
			}
			return nil
		}
		// 上游流若在 UTF-8 字符中间被截断（连接中断/网络重传损坏），
		// json.Unmarshal 会把坏字节替换成 U+FFFD（�），客户端看到乱码。
		// 宁可丢弃这一行增量，也不输出 �。
		if !utf8.ValidString(data) {
			continue
		}

		var payload map[string]any
		if err := json.Unmarshal([]byte(data), &payload); err != nil {
			continue
		}

		switch currentEvent {
		case "output":
			resp, _ := payload["response"].(string)
			reasoning, _ := payload["reasoning_content"].(string)
			// Trae 上游对推理模型（deepseek-v4.1-flash 等）把正文也放进
			// reasoning_content，只有尾部一小段进 response；只认 content 的
			// 客户端（如 DSH）在字段分离时正文被埋、字段切换渲染错乱。
			// 统一并入 content，保持上游顺序（思考在前、正文在后）。
			delta := map[string]any{}
			content := reasoning + resp
			if toolText != nil {
				if calls, _ := payload["tool_calls"].([]any); len(calls) > 0 {
					content = toolText.passthrough() + content
					toolText = nil
				} else {
					// Do not mix thought text into a candidate from response.
					content = toolText.push(resp)
					if reasoning != "" {
						delta["reasoning_content"] = reasoning
					}
				}
			}
			if content != "" {
				delta["content"] = content
			}
			if len(delta) > 0 {
				if errEmit := emit(delta, nil); errEmit != nil {
					return errEmit
				}
			}
		case "token_usage":
			// usage 随最后一个 chunk 之后单独投递（OpenAI 流式惯例）。
			chunk := map[string]any{
				"id":      chunkID,
				"object":  "chat.completion.chunk",
				"created": created,
				"model":   model,
				"choices": []any{},
				"usage":   mapUsage(payload),
			}
			rawChunk, errMarshal := json.Marshal(chunk)
			if errMarshal != nil {
				return errMarshal
			}
			if errEmit := onChunk(rawChunk); errEmit != nil {
				return errEmit
			}
		case "error":
			code, _ := payload["code"].(float64)
			msg, _ := payload["message"].(string)
			return fmt.Errorf("trae stream error: code=%.0f msg=%s", code, msg)
		case "done":
			reason, _ := payload["finish_reason"].(string)
			return emitFinish(reason)
		}
	}

	if errScan := scanner.Err(); errScan != nil {
		return errScan
	}
	// No terminal event: forward buffered text, but don't execute a partial call.
	if text := toolText.passthrough(); text != "" {
		return emit(map[string]any{"content": text}, nil)
	}
	return nil
}

// mapUsage 把上游 token_usage 事件映射成 OpenAI usage 结构。
func mapUsage(payload map[string]any) map[string]any {
	usage := map[string]any{}
	for src, dst := range map[string]string{
		"prompt_tokens":     "prompt_tokens",
		"completion_tokens": "completion_tokens",
		"total_tokens":      "total_tokens",
	} {
		if v, ok := payload[src]; ok {
			usage[dst] = v
		}
	}
	if v, ok := payload["reasoning_tokens"]; ok {
		usage["completion_tokens_details"] = map[string]any{"reasoning_tokens": v}
	}
	return usage
}

// doTraeRequest 发起 llm_raw_chat 请求；v2 端点不可用时回退 v1。
func doTraeRequest(ctx context.Context, baseURL string, req ChatRequest) (io.ReadCloser, string, error) {
	if req.Credential == nil {
		return nil, "", fmt.Errorf("trae credential is nil")
	}

	cfg := req.Profile
	if cfg.VendorID == "" {
		cfg = configForCredential(req.Credential)
	}

	resolved, errResolve := req.catalog.resolve(ctx, requestModelName(req.Body, cfg), cfg, req.Credential)
	if errResolve != nil {
		return nil, "", errResolve
	}

	body, model, errPrep := PrepareBody(req.Body, cfg, resolved)
	if errPrep != nil {
		return nil, "", errPrep
	}

	targetHost := strings.TrimRight(baseURL, "/")
	if targetHost == "" {
		targetHost = cfg.ChatHost
	}

	resp, errDo := doRawChat(ctx, targetHost+EpChat, body, req.Credential, cfg)
	if errDo != nil {
		return nil, "", fmt.Errorf("trae chat request failed: %w", errDo)
	}
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		return nil, "", Classify(resp.StatusCode, string(raw))
	}
	return resp.Body, model, nil
}

// doRawChat 发起 llm_raw_chat 请求。
//
// 上游该端点只讲 SSE（请求体 stream 恒为 true），因此统一走宿主流式桥逐事件
// 投递；非流式 Chat 由调用方聚合同一份 SSE。
func doRawChat(ctx context.Context, url string, body []byte, cred *Credential, cfg Config) (*http.Response, error) {
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if errReq != nil {
		return nil, errReq
	}
	ApplyTraeHeaders(httpReq, cred, cfg, true)

	return hostbridge.StreamClient(ctx, 0).Do(httpReq)
}

// newUUID 生成随机 UUID v4 字符串（conversation_id / session_id 用）。
func newUUID() string {
	b := make([]byte, 16)
	if _, errHex := hex.Decode(b, []byte(core.RandomHex(16))); errHex != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

const maxToolTextBytes = 64 * 1024

type textToolCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// Trae DeepSeek may return an invocation as assistant text. Recover only a
// complete response for a tool offered by the client, never surrounding prose.
type toolText struct {
	names   map[string]string
	pending string
	direct  bool
}

func newToolText(body []byte, model string) *toolText {
	if !strings.Contains(strings.ToLower(model), "deepseek") {
		return nil
	}
	type functionSpec struct {
		Name       string `json:"name"`
		Parameters struct {
			Properties map[string]struct {
				Type string `json:"type"`
			} `json:"properties"`
		} `json:"parameters"`
	}
	type toolSpec struct {
		Type string `json:"type"`
		functionSpec
		Function functionSpec `json:"function"`
	}
	var req struct {
		Tools          []toolSpec      `json:"tools"`
		Choice         json.RawMessage `json:"tool_choice"`
		ResponseFormat struct {
			Type string `json:"type"`
		} `json:"response_format"`
	}
	if json.Unmarshal(body, &req) != nil || (req.ResponseFormat.Type != "" && req.ResponseFormat.Type != "text") {
		return nil
	}
	var forced string
	switch string(req.Choice) {
	case "", "null", "\"auto\"", "\"required\"":
	default:
		var choice toolSpec
		if json.Unmarshal(req.Choice, &choice) != nil || choice.Type != "function" {
			return nil
		}
		forced = core.FirstNonEmpty(choice.Function.Name, choice.Name)
		if forced == "" {
			return nil
		}
	}
	names := map[string]string{}
	for _, tool := range req.Tools {
		fn := tool.functionSpec
		if tool.Function.Name != "" {
			fn = tool.Function
		}
		if (tool.Type != "" && tool.Type != "function") || fn.Name == "" || (forced != "" && forced != fn.Name) {
			continue
		}
		names[fn.Name] = ""
		if len(fn.Parameters.Properties) == 1 {
			for name, property := range fn.Parameters.Properties {
				if property.Type == "string" {
					names[fn.Name] = name
				}
			}
		}
	}
	if len(names) == 0 {
		return nil
	}
	return &toolText{names: names}
}

func (p *toolText) push(text string) string {
	if p == nil || p.direct {
		return text
	}
	p.pending += text
	trimmed := strings.TrimSpace(p.pending)
	if len(p.pending) <= maxToolTextBytes && (trimmed == "" || strings.HasPrefix(trimmed, "{") ||
		strings.HasPrefix(trimmed, "<｜") || strings.HasPrefix(trimmed, "<|") || trimmed == "<" ||
		strings.HasPrefix(trimmed, "```") || strings.HasPrefix("```", trimmed) || p.possiblePositionalCall(trimmed)) {
		return ""
	}
	return p.passthrough()
}

func (p *toolText) possiblePositionalCall(text string) bool {
	for name, parameter := range p.names {
		if parameter != "" && (strings.HasPrefix(text, name+"(") || strings.HasPrefix(name+"(", text)) {
			return true
		}
	}
	return false
}

func (p *toolText) passthrough() string {
	if p == nil {
		return ""
	}
	text := p.pending
	p.pending, p.direct = "", true
	return text
}

func (p *toolText) finish() (string, []textToolCall) {
	if p == nil {
		return "", nil
	}
	return p.recover(p.passthrough())
}

func (p *toolText) recover(text string) (string, []textToolCall) {
	if p == nil || len(text) > maxToolTextBytes {
		return text, nil
	}
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "<") {
		calls := decodeDSML(trimmed)
		for _, call := range calls {
			if _, ok := p.names[call.Name]; !ok {
				return text, nil
			}
		}
		if len(calls) > 0 {
			return "", calls
		}
		return text, nil
	}
	if body, ok := strings.CutPrefix(trimmed, "```json\n"); ok {
		if body, ok := strings.CutSuffix(body, "\n```"); ok {
			trimmed = strings.TrimSpace(body)
		}
	}
	var call textToolCall
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if json.Valid([]byte(trimmed)) && dec.Decode(&call) == nil {
		if _, ok := p.names[call.Name]; ok && normalizeArguments(&call) {
			return "", []textToolCall{call}
		}
	}
	if name, rest, ok := strings.Cut(trimmed, "("); ok && p.names[name] != "" {
		if arg, closed := strings.CutSuffix(rest, ")"); closed && strings.HasPrefix(strings.TrimSpace(arg), "\"") {
			var value string
			if json.Unmarshal([]byte(arg), &value) == nil {
				args, _ := json.Marshal(map[string]string{p.names[name]: value})
				return "", []textToolCall{{Name: name, Arguments: args}}
			}
		}
	}
	return text, nil
}

func normalizeArguments(call *textToolCall) bool {
	raw := bytes.TrimSpace(call.Arguments)
	if len(raw) > 0 && raw[0] == '"' {
		var encoded string
		if json.Unmarshal(raw, &encoded) != nil {
			return false
		}
		raw = bytes.TrimSpace([]byte(encoded))
	}
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) {
		return false
	}
	call.Arguments = raw
	return true
}

const dsmlToken = `[｜|]{1,2}DSML[｜|]{1,2}\s*`

var (
	dsmlBlock  = regexp.MustCompile(`(?s)^<` + dsmlToken + `(function_calls|tool_calls|calls)>(.*)</` + dsmlToken + `(function_calls|tool_calls|calls)>$`)
	dsmlInvoke = regexp.MustCompile(`(?s)^<` + dsmlToken + `invoke\s+name="([^"]+)">(.*?)</` + dsmlToken + `invoke>`)
	dsmlParam  = regexp.MustCompile(`(?s)^<` + dsmlToken + `parameter\s+name="([^"]+)"\s+string="(true|false)">(.*?)</` + dsmlToken + `parameter>`)
)

func decodeDSML(text string) []textToolCall {
	block := dsmlBlock.FindStringSubmatch(text)
	if block == nil || block[1] != block[3] {
		return nil
	}
	var calls []textToolCall
	for text = strings.TrimSpace(block[2]); text != ""; {
		invoke := dsmlInvoke.FindStringSubmatch(text)
		if invoke == nil {
			return nil
		}
		args := map[string]json.RawMessage{}
		for params := strings.TrimSpace(invoke[2]); params != ""; {
			param := dsmlParam.FindStringSubmatch(params)
			if param == nil || args[param[1]] != nil {
				return nil
			}
			value := json.RawMessage(strings.TrimSpace(param[3]))
			if param[2] == "true" {
				value, _ = json.Marshal(param[3])
			}
			if !json.Valid(value) {
				return nil
			}
			args[param[1]] = value
			params = strings.TrimSpace(params[len(param[0]):])
		}
		raw, err := json.Marshal(args)
		if err != nil {
			return nil
		}
		calls = append(calls, textToolCall{Name: invoke[1], Arguments: raw})
		text = strings.TrimSpace(text[len(invoke[0]):])
	}
	return calls
}

func openAIToolCalls(calls []textToolCall, stream bool) []map[string]any {
	out := make([]map[string]any, 0, len(calls))
	for i, call := range calls {
		item := map[string]any{
			"id": "call_" + core.RandomHex(12), "type": "function",
			"function": map[string]string{"name": call.Name, "arguments": string(call.Arguments)},
		}
		if stream {
			item["index"] = i
		}
		out = append(out, item)
	}
	return out
}

// ---- Trae Agent 任务通道回退（agent-v3 / create_agent_task） ----
// 本文件实现 Trae CN 官方客户端同款 Agent 任务通道（/api/agent/v3/create_agent_task）。
//
// 背景：Trae CN 对部分账号在辅助对话接口（llm_raw_chat / llm_utils_chat）上施加
// ABNORMAL_ACCOUNT_LIMIT（业务码 4011），但官方客户端走的 Agent 任务通道并不限流。
// 协议要点（对齐 opencode-trae-auth agentv3 与官方客户端抓包）：
//   - body 用客户端 BASE_KEY 前 8 字节与随机 8 字节 pin XOR 派生的 AES-256-GCM 加密，
//     X-Requested-At 秒时间戳作 AAD，发送 base64(nonce‖ciphertext‖tag)；
//   - 版本头 3.4.44 / 20261222（body ide_version 同步），聊天用 15 位 deviceId + 64 位 hex machineId；
//   - 必须同时携带 X-Helios 与 X-Medusa（上游 12-26 风控门，缺一个回 403 code=4011 U002）；
//   - available_tool_list 补足 16 槽，mcp_tool_name 为 map，config_name/model_name 用基础名（去 -max/__dev/__max）。


const (
	agentV3ChatHost = "https://api5-normal.mchost.guru"
	agentV3ChatPath = "/api/agent/v3/create_agent_task"
	agentV3Ver      = "3.4.44"
	agentV3VerCode  = "20261222"
	agentV3BaseKey  = "6195f24ca4d430f8a4833de7db8dac37d148a084e7464a351ffa68585c16b955"
)

var errAgentV3Skip = errors.New("trae agent-v3 不支持当前输入形态")

var agentV3PrefState = struct {
	sync.Mutex
	m map[string]time.Time
}{m: make(map[string]time.Time)}

func agentV3IsPreferred(key string) bool {
	if key == "" {
		return false
	}
	agentV3PrefState.Lock()
	defer agentV3PrefState.Unlock()
	exp, ok := agentV3PrefState.m[key]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(agentV3PrefState.m, key)
		return false
	}
	return true
}

func agentV3SetPreferred(key string, on bool) {
	if key == "" {
		return
	}
	agentV3PrefState.Lock()
	defer agentV3PrefState.Unlock()
	if !on {
		delete(agentV3PrefState.m, key)
		return
	}
	agentV3PrefState.m[key] = time.Now().Add(time.Hour)
}

func isTraeChannelRefused(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "4011") || strings.Contains(s, "access_rejected") ||
		strings.Contains(s, "rate limit") || strings.Contains(s, "1005")
}

// agentV3UserID 取上游真实用户 ID（JWT data.id 最可靠，回退剥 vendor 前缀的 UID）。
func agentV3UserID(cred *Credential) string {
	parts := strings.Split(cred.AccessToken, ".")
	if len(parts) >= 2 {
		b, err := base64.RawURLEncoding.DecodeString(parts[1] + strings.Repeat("=", (4-len(parts[1])%4)%4))
		if err == nil {
			var p struct {
				Data struct {
					ID any `json:"id"`
				} `json:"data"`
			}
			if json.Unmarshal(b, &p) == nil {
				switch v := p.Data.ID.(type) {
				case string:
					if v != "" {
						return v
					}
				case float64:
					return fmt.Sprintf("%.0f", v)
				}
			}
		}
	}
	return bareUserID(cred.UID, VendorIDCN)
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isHexLen(s string, n int) bool {
	if len(s) != n {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// agentV3ChatDevice 对齐官方聊天设备形态（15 位数字 + 64 位 hex）。
func agentV3ChatDevice(cred *Credential, uid string) (string, string) {
	rawDev := strings.TrimSpace(cred.DeviceID)
	dev := rawDev
	if !(len(dev) == 15 && isAllDigits(dev)) {
		sum := sha256.Sum256([]byte("trae-cn-device\x00" + rawDev + "\x00" + uid))
		h := hex.EncodeToString(sum[:])
		n, ok := new(big.Int).SetString(h[:30], 16)
		if !ok {
			n = big.NewInt(1)
		}
		m := new(big.Int).Mod(n, big.NewInt(900000000000000))
		dev = new(big.Int).Add(m, big.NewInt(100000000000000)).String()
	}
	mid := strings.TrimSpace(cred.MachineID)
	if !isHexLen(mid, 64) {
		mid = fmt.Sprintf("%x", sha256.Sum256([]byte("trae-cn-machine\x00"+mid+"\x00"+uid)))
	}
	return dev, mid
}

// sealAgentV3 用 AES-256-GCM 封包：key 前 8 字节 XOR pin，AAD 为秒时间戳字符串。
func sealAgentV3(plain []byte) (bodyB64, pinHex, atStr string, err error) {
	key, err := hex.DecodeString(agentV3BaseKey)
	if err != nil {
		return "", "", "", err
	}
	salt := make([]byte, 8)
	nonce := make([]byte, 12)
	if _, err = io.ReadFull(rand.Reader, salt); err != nil {
		return "", "", "", err
	}
	if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
		return "", "", "", err
	}
	for i := 0; i < 8; i++ {
		key[i] ^= salt[i]
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", "", "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", "", "", err
	}
	atStr = fmt.Sprintf("%d", time.Now().Unix())
	sealed := gcm.Seal(nil, nonce, plain, []byte(atStr)) // ct‖tag
	out := append(append([]byte(nil), nonce...), sealed...)
	return base64.StdEncoding.EncodeToString(out), hex.EncodeToString(salt), atStr, nil
}

func agentV3TextOfPart(p any) string {
	switch v := p.(type) {
	case string:
		return v
	case map[string]any:
		t, _ := v["type"].(string)
		if t == "text" || t == "input_text" || t == "output_text" || t == "" {
			if s, ok := v["text"].(string); ok {
				return s
			}
			if s, ok := v["content"].(string); ok {
				return s
			}
		}
	}
	return ""
}

func agentV3ContentText(c any) string {
	if c == nil {
		return ""
	}
	if s, ok := c.(string); ok {
		return s
	}
	if list, ok := c.([]any); ok {
		var parts []string
		for _, p := range list {
			if s := agentV3TextOfPart(p); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	}
	return ""
}

func agentV3HasImage(m map[string]any) bool {
	list, ok := m["content"].([]any)
	if !ok {
		return false
	}
	for _, p := range list {
		if mp, ok := p.(map[string]any); ok {
			t, _ := mp["type"].(string)
			if t == "image_url" || t == "image" || t == "input_image" || mp["image_url"] != nil {
				return true
			}
		}
	}
	return false
}

// agentV3Flatten 把 OpenAI 消息列表展平为单个 prompt 与系统规则文本。
func agentV3Flatten(obj map[string]any) (prompt, system string, err error) {
	msgs, _ := obj["messages"].([]any)
	if len(msgs) == 0 {
		return "", "", errAgentV3Skip
	}
	toolNames := map[string]string{}
	for _, mi := range msgs {
		if m, ok := mi.(map[string]any); ok {
			for _, tc := range agentV3MapSlice(m["tool_calls"]) {
				fn, _ := tc["function"].(map[string]any)
				id := fmt.Sprint(tc["id"])
				name, _ := fn["name"].(string)
				if id != "" && name != "" {
					toolNames[id] = name
				}
			}
		}
	}
	var blocks, systems []string
	for _, mi := range msgs {
		m, ok := mi.(map[string]any)
		if !ok {
			continue
		}
		if agentV3HasImage(m) {
			return "", "", errAgentV3Skip
		}
		role := strings.ToLower(strings.TrimSpace(fmt.Sprint(m["role"])))
		text := agentV3ContentText(m["content"])
		switch role {
		case "system", "developer":
			if text != "" {
				systems = append(systems, text)
			}
		case "assistant":
			out := "Assistant: " + text
			if text == "" {
				out = "Assistant:"
			}
			for _, tc := range agentV3MapSlice(m["tool_calls"]) {
				fn, _ := tc["function"].(map[string]any)
				name := fmt.Sprint(fn["name"])
				args := fn["arguments"]
				if mArgs, ok := args.(map[string]any); ok {
					raw, _ := json.Marshal(mArgs)
					args = string(raw)
				}
				out += fmt.Sprintf("\n[Assistant called tool %s (call_id=%s) with arguments: %v]", name, fmt.Sprint(tc["id"]), args)
			}
			blocks = append(blocks, out)
		case "tool", "function":
			id := fmt.Sprint(m["tool_call_id"])
			name := strings.TrimSpace(fmt.Sprint(m["name"]))
			if name == "<nil>" || name == "" {
				name = toolNames[id]
			}
			suffix := ""
			if name != "" {
				suffix = ", name=" + name
			}
			blocks = append(blocks, fmt.Sprintf("Tool result (call_id=%s%s):\n%s", id, suffix, text))
		default:
			blocks = append(blocks, fmt.Sprintf("%s: %s", role, text))
		}
	}
	if len(blocks) == 0 {
		return "", "", errAgentV3Skip
	}
	return strings.Join(blocks, "\n\n"), strings.Join(systems, "\n\n"), nil
}

func agentV3MapSlice(v any) []map[string]any {
	var out []map[string]any
	if list, ok := v.([]any); ok {
		for _, it := range list {
			if m, ok := it.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

func agentV3Tools(obj map[string]any) (mcpList []any, mcpNames map[string][]string, note string, slots []string) {
	choice := obj["tool_choice"]
	if s, ok := choice.(string); ok && s == "none" {
		return []any{}, map[string][]string{}, "", agentV3Slots(nil)
	}
	only := ""
	if s, ok := choice.(string); ok && s != "auto" && s != "required" && s != "any" && s != "" {
		only = s
	} else if cm, ok := choice.(map[string]any); ok {
		if fn, ok := cm["function"].(map[string]any); ok {
			only, _ = fn["name"].(string)
		} else if n, ok := cm["name"].(string); ok {
			only = n
		}
	}
	var tools []map[string]any
	var names []string
	seen := map[string]bool{}
	for _, t := range agentV3MapSlice(obj["tools"]) {
		fn := t
		if inner, ok := t["function"].(map[string]any); ok {
			fn = inner
		}
		name, _ := fn["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" || seen[name] || (only != "" && name != only) {
			continue
		}
		seen[name] = true
		desc, _ := fn["description"].(string)
		schema := fn["parameters"]
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		var schemaStr string
		if s, ok := schema.(string); ok {
			schemaStr = s
		} else {
			raw, _ := json.Marshal(schema)
			schemaStr = string(raw)
		}
		tools = append(tools, map[string]any{
			"name": name, "full_label": "client_" + name, "description": desc, "input_schema": schemaStr,
		})
		names = append(names, name)
	}
	if len(tools) > 0 {
		mcpList = []any{map[string]any{
			"server_name": "client", "defer_loading_server_name": "client", "tools": tools,
		}}
		mcpNames = map[string][]string{"client": names}
		note = fmt.Sprintf("Available tools: %s.\nOnly these can be run in this conversation. Call one through run_mcp, with server_name \"client\" and tool_name exactly as written here. A call to any other name fails, even if an earlier turn made one.", strings.Join(names, ", "))
	} else {
		mcpList = []any{}
		mcpNames = map[string][]string{}
	}
	return mcpList, mcpNames, note, agentV3Slots(names)
}

func agentV3Slots(names []string) []string {
	out := make([]string, 16)
	for i := 0; i < 16; i++ {
		if i < len(names) && names[i] != "" {
			out[i] = names[i]
		} else {
			out[i] = fmt.Sprintf("__trae_client_tool_slot_%d", i)
		}
	}
	return out
}

func agentV3Variables(uid, devID, model, prompt, system string) map[string]any {
	now := time.Now().In(time.FixedZone("Asia/Shanghai", 8*3600))
	date := now.Format("2006-01-02")
	days := []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
	stamp := now.Format("20060102") + " 00:00:00, " + days[int(now.Weekday())]
	uniq := devID
	if uniq == "" {
		uniq = uid
	}
	var sysAny any
	if system != "" {
		sysAny = system
	}
	return map[string]any{
		"agent_name": "Agent", "agent_type": "solo_agent", "is_solo_mode": true, "is_in_chat_mode": false, "is_in_plan_v2": true,
		"finish_tool_name": "finish", "response_can_be_text": true, "native_function_call": true, "is_auto_mode": false,
		"powered_by": model, "date": date, "current_time": stamp, "user_timezone": "Asia/Shanghai",
		"workspace_folder": "", "workspace_folders": "", "workspace_rule": "", "global_rule": "", "left_turns": nil,
		"enable_multi_agent_reader": false, "sub_agents": nil, "parent_agent_instruction": nil, "user_auto_run_prompt": nil,
		"custom_agent_prompt": sysAny, "system_type": "Windows", "locale": "zh-cn", "language_settings": "zh-cn",
		"environment_context": "", "os_version": "Windows 11 Pro", "available_commands": nil, "actived_environments": "",
		"supported_environments": "", "init_env_enabled": "true", "has_terminal_info": true, "max_terminals_count": 5,
		"available_terminals_count": 0,
		"available_terminals":       "<available_terminal>\nNo available terminals. Running command will automatically create a new terminal.\n</available_terminal>",
		"terminal_shell_type":       "powershell7+", "memory_info": nil, "project_chat_memory_folder": "", "chat_memory_folder": "",
		"project_id_for_chat_memory": "", "enable_chat_memory_with_history": false, "enable_todo_list": true, "empty_todo_list": true,
		"current_filename": "", "brand": "Trae", "hash_workspace": false, "hash_code": 0, "hash_file": 0, "hash_folder": 0,
		"is_command": false, "identifier": "", "is_inline_chat": false, "badge_clickable": true, "workspace_path": "", "file_path": nil,
		"is_workspace_folder_changed": false, "is_worktree": false, "home_dir": "", "unique_user_id": uniq,
		"workspace_id": "", "user_data_dir": "", "skills_dir": nil, "vm_session_base_dir": nil, "work_dir": nil, "upload_dir": nil,
		"design_libraries_dir": nil, "enable_terminal_tool": nil, "enable_plan_mode": nil, "language": "", "raw_input": prompt,
		"input": prompt, "doc_type": "", "sandbox_mode_enabled": "true", "sandbox_filesystem_config": "", "sandbox_network_config": nil,
		"ralph_loop_context": nil, "is_scheduled_task": nil,
	}
}

func buildAgentV3Body(ctx context.Context, cred *Credential, cfg Config, rawBody []byte, catalog *catalogCache) ([]byte, string, error) {
	modelName := requestModelName(rawBody, cfg)
	baseModel := modelName
	if catalog != nil {
		resolved, err := catalog.resolve(ctx, modelName, cfg, cred)
		if err != nil {
			return nil, "", err
		}
		baseModel = resolved.ConfigName
	}
	baseModel = strings.TrimPrefix(baseModel, cfg.VendorID+"-")
	baseModel = strings.TrimSuffix(baseModel, "-max")
	baseModel = strings.TrimSuffix(baseModel, "__max")
	baseModel = strings.TrimSuffix(baseModel, "__dev")

	var obj map[string]any
	if err := json.Unmarshal(rawBody, &obj); err != nil {
		return nil, "", err
	}
	prompt, system, err := agentV3Flatten(obj)
	if err != nil {
		return nil, "", err
	}
	mcpList, mcpNames, note, slots := agentV3Tools(obj)
	fullPrompt := prompt
	if note != "" {
		fullPrompt = prompt + "\n\n" + note
	}
	queryJSON, _ := json.Marshal([]any{map[string]any{"type": "text", "data": map[string]any{"content": fullPrompt}}})
	uid := agentV3UserID(cred)
	devID, _ := agentV3ChatDevice(cred, uid)
	varsJSON, _ := json.Marshal(agentV3Variables(uid, devID, baseModel, fullPrompt, system))
	var rawRules []any
	if system != "" {
		rawRules = []any{map[string]any{"file_path": "SYSTEM_INSTRUCTIONS.md", "content": system, "rule_type": "always_apply"}}
	} else {
		rawRules = []any{}
	}

	body := map[string]any{
		"agent_id": nil, "tunnel_id": nil, "is_custom_model": false, "provider": "",
		"conversation_id": newUUID(), "session_id": core.RandomHex(12),
		"user_id": uid, "device_id": devID,
		"ide_version": agentV3Ver, "plugin_channel": "stable_cn",
		"agent_type": "solo_agent", "function": "solo_agent", "config_name": baseModel, "model_name": baseModel, "config_source": 1,
		"agent_version": "v3", "mode_type": 2, "is_solo_mode": true, "session_type": "side_chat", "permission_profile_id": "auto_approval",
		"extra":    map[string]any{"auth_token": cred.AccessToken, "user_scope": "marscode"},
		"query":    string(queryJSON),
		"user_input": map[string]any{
			"id": core.RandomHex(12),
			"messages": []any{map[string]any{"type": "text", "text_content": fullPrompt}},
			"query":    string(queryJSON),
		},
		"history_id_list": []any{}, "missing_history": nil, "available_tool_list": slots,
		"mcp_tool_list": mcpList, "mcp_tool_name": mcpNames,
		"render_context": map[string]any{"variables": string(varsJSON), "references": map[string]any{}},
		"request_seq": 1, "queue_id": nil, "custom_agent_list": []any{}, "custom_subagent_info": map[string]any{},
		"extra_config": map[string]any{
			"disable_parallel_agent": true, "enable_todo_list": true, "enable_core_memory": false,
			"enable_ask_user_question_tool_user_config": true, "enable_init_command_user_config": false,
			"enable_chat_memory_user_config": false, "enable_cloud_memory_client_config": false,
			"disable_exit_plan_mode_tool": true, "visible_session_ids": nil, "hooks_configured": false,
		},
		"skill_list": []any{}, "skill_list_changed": false, "access_type": 0, "is_remote_req": false, "mcp_folder_base_path": "",
		"enable_decouple_model_extra_config": true, "history_message_limit": 600,
		"raw_rules": rawRules,
	}
	raw, err := json.Marshal(body)
	return raw, baseModel, err
}

func agentV3Headers(cred *Credential, devID, mach64, pin, at string) map[string]string {
	uid := agentV3UserID(cred)
	trace := core.RandomHex(16)
	span := core.RandomHex(8)
	return map[string]string{
		"Content-Type":           "application/json",
		"Accept":                 "text/event-stream",
		"User-Agent":             "TraeClient/TTNet",
		"Authorization":          "Cloud-IDE-JWT " + cred.AccessToken,
		"X-Cloudide-Token":       cred.AccessToken,
		"X-Ide-Token":            cred.AccessToken,
		"X-Uid":                  uid,
		"X-App-Id":               "6eefa01c-1036-4c7e-9ca5-d891f63bfcd8",
		"App-Version":            agentV3Ver,
		"X-App-Version":          agentV3Ver,
		"X-Ide-Version":          agentV3Ver,
		"X-Ide-Version-Code":     agentV3VerCode,
		"X-App-Version-Code":     agentV3VerCode,
		"X-Ide-Version-Type":     "stable",
		"X-Plugin-Channel":       "stable_cn",
		"Package-Type":           "stable_cn",
		"X-Device-Id":            devID,
		"X-Machine-Id":           mach64,
		"X-Device-Type":          "windows",
		"X-Device-Cpu":           "Intel",
		"X-OS-Version":           "Windows 11 Pro",
		"X-Device-Brand":         url.PathEscape("ASUS TUF Gaming A15 FA507RM_FA507RM"),
		"Request-Traffic-Type":   "prod",
		"X-User-Region":          "CN",
		"X-Harness":              "1",
		"X-Bridge-Transport":     "aha",
		"X-Agent-Host-Type":      "0",
		"X-Lgw-Req-Sdk-Type":     "3",
		"X-Custom-Trace-Id":      trace,
		"Traceparent":            "00-" + trace + "-" + span + "-01",
		"X-Flow-Traceparent":     "04-" + trace + "-" + span + "-01",
		"X-Request-Id":           "req_" + newUUID(),
		"X-Trae-Request-Id":      newUUID(),
		"X-Request-Pin":          pin,
		"X-Requested-At":         at,
		"X-Requested-At-Ms":      fmt.Sprintf("%d", time.Now().UnixMilli()),
		"X-Helios":               "1:abc:def",
		"X-Medusa":               "mabc",
	}
}

func mergeAgentV3Args(pieces []any) map[string]any {
	type st struct {
		s   string
		raw any
		str bool
	}
	keys := map[string]*st{}
	var order []string
	for _, p := range pieces {
		var o map[string]any
		switch v := p.(type) {
		case map[string]any:
			o = v
		case string:
			if json.Unmarshal([]byte(v), &o) != nil {
				continue
			}
		default:
			continue
		}
		for k, val := range o {
			s := keys[k]
			if s == nil {
				s = &st{}
				keys[k] = s
				order = append(order, k)
			}
			if vs, ok := val.(string); ok {
				if vs == "" {
					continue
				}
				s.str = true
				if s.s != "" && strings.HasPrefix(vs, s.s) {
					s.s = vs
				} else {
					s.s = s.s + vs
				}
			} else {
				s.raw = val
			}
		}
	}
	_ = order
	out := map[string]any{}
	for k, s := range keys {
		if s.str {
			out[k] = s.s
		} else if s.raw != nil {
			out[k] = s.raw
		}
	}
	return out
}

type agentV3ToolAcc struct {
	id     string
	name   string
	pieces []any
}

type agentV3CallOut struct {
	ID        string
	Name      string
	Arguments string
}

func agentV3FinishMap(fr string) string {
	switch strings.ToLower(strings.TrimSpace(fr)) {
	case "end_turn", "stop":
		return "stop"
	case "tool_use", "tool_calls":
		return "tool_calls"
	case "max_tokens", "length":
		return "length"
	case "content_filter":
		return "content_filter"
	}
	return ""
}

// agentV3Execute 跑 Agent 任务通道；onChunk 为 nil 时返回非流式 OpenAI JSON，
// 非 nil 时按 OpenAI chat.completion.chunk 逐块回调。outEmitted 记录已投递的流块数供上层决定是否安全回退。
func agentV3Execute(ctx context.Context, cred *Credential, cfg Config, rawBody []byte, catalog *catalogCache, onChunk StreamChunkHandler, outEmitted *int) ([]byte, error) {
	if cfg.Region != RegionCN || cred == nil || cred.AccessToken == "" {
		return nil, errAgentV3Skip
	}
	plain, model, err := buildAgentV3Body(ctx, cred, cfg, rawBody, catalog)
	if err != nil {
		return nil, err
	}
	sealedBody, pin, at, err := sealAgentV3(plain)
	if err != nil {
		return nil, err
	}
	uid := agentV3UserID(cred)
	devID, mach64 := agentV3ChatDevice(cred, uid)
	headers := agentV3Headers(cred, devID, mach64, pin, at)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, agentV3ChatHost+agentV3ChatPath, bytes.NewReader([]byte(sealedBody)))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}

	resp, err := hostbridge.StreamClient(ctx, 0).Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("trae agent-v3 request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return nil, fmt.Errorf("trae agent-v3 upstream status=%d msg=%s", resp.StatusCode, core.Truncate(string(raw), 256))
	}

	chunkID := "chatcmpl-" + core.RandomHex(6)
	created := time.Now().Unix()
	emit := func(delta map[string]any, finish any) error {
		if onChunk == nil {
			return nil
		}
		chunk := map[string]any{
			"id": chunkID, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		}
		raw, errM := json.Marshal(chunk)
		if errM != nil {
			return errM
		}
		if errE := onChunk(raw); errE != nil {
			return errE
		}
		if outEmitted != nil {
			*outEmitted++
		}
		return nil
	}

	var (
		contentSB, reasonSB strings.Builder
		calls               = map[string]*agentV3ToolAcc{}
		callOrder           []string
		usage               map[string]any
		finish              = "stop"
		done                bool
		accCalls            []agentV3CallOut
	)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var evName string
	var dataLines []string

	flushEvent := func() error {
		if len(dataLines) == 0 {
			evName = ""
			return nil
		}
		data := strings.TrimSpace(strings.Join(dataLines, "\n"))
		ev := evName
		evName = ""
		dataLines = dataLines[:0]
		if data == "" || data == "[DONE]" {
			return nil
		}
		var d map[string]any
		if err := json.Unmarshal([]byte(data), &d); err != nil {
			return nil
		}
		if ev == "error" || (ev == "" && d["code"] != nil && d["thought"] == nil && d["content"] == nil && d["response"] == nil) {
			msg := core.FirstNonEmpty(fmt.Sprint(d["message"]), fmt.Sprint(d["msg"]))
			code := fmt.Sprint(d["code"])
			return fmt.Errorf("trae agent-v3 stream error: code=%s msg=%s", code, msg)
		}
		switch ev {
		case "thought", "output", "message":
			delta := map[string]any{}
			if rc, ok := d["reasoning_content"].(string); ok && rc != "" {
				reasonSB.WriteString(rc)
				if onChunk != nil {
					delta["reasoning_content"] = rc
				}
			}
			var txt string
			if ev == "thought" {
				txt, _ = d["thought"].(string)
			} else {
				if r, ok := d["response"].(string); ok {
					txt = r
				} else {
					txt, _ = d["content"].(string)
				}
			}
			if txt != "" {
				contentSB.WriteString(txt)
				if onChunk != nil {
					delta["content"] = txt
				}
			}
			if len(delta) > 0 {
				return emit(delta, nil)
			}
		case "tool_call":
			id := strings.TrimSpace(fmt.Sprint(firstNonNil(d["toolcall_id"], d["tool_call_id"], d["toolCallId"], "")))
			if id == "<nil>" {
				id = ""
			}
			name := strings.TrimSpace(fmt.Sprint(firstNonNil(d["tool_name"], d["name"], "")))
			if name == "<nil>" {
				name = ""
			}
			if id == "" && name == "" {
				return nil
			}
			key := id
			if key == "" {
				key = "name:" + name
			}
			c := calls[key]
			if c == nil {
				if id == "" {
					id = "call_" + core.RandomHex(6)
				}
				c = &agentV3ToolAcc{id: id}
				calls[key] = c
				callOrder = append(callOrder, key)
			}
			if id != "" {
				c.id = id
			}
			if name != "" {
				c.name = name
			}
			args := firstNonNil(d["arguments"], d["args"])
			if args != nil && args != "" {
				c.pieces = append(c.pieces, args)
			}
		case "token_usage":
			if u, ok := d["usage"].(map[string]any); ok {
				usage = mapUsage(u)
			} else {
				usage = mapUsage(d)
			}
		case "turn_completion", "done", "chat_done":
			done = true
			if fr, ok := d["finish_reason"].(string); ok {
				if f := agentV3FinishMap(fr); f != "" {
					finish = f
				}
			} else if sr, ok := d["stop_reason"].(string); ok {
				if f := agentV3FinishMap(sr); f != "" {
					finish = f
				}
			}
		}
		return nil
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if err := flushEvent(); err != nil {
				return nil, err
			}
			continue
		}
		if strings.HasPrefix(line, "event:") {
			evName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := flushEvent(); err != nil {
		return nil, err
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !done {
		return nil, errors.New("trae agent-v3 响应在 turn_completion 前结束")
	}

	// 汇总 run_mcp 解包后的工具调用；上游也可能把 MCP 工具直接以 client_<name> 原生工具返回
	declaredSet := map[string]bool{}
	var rawObj map[string]any
	if json.Unmarshal(rawBody, &rawObj) == nil {
		for _, t := range agentV3MapSlice(rawObj["tools"]) {
			fn := t
			if inner, ok := t["function"].(map[string]any); ok {
				fn = inner
			}
			if n, ok := fn["name"].(string); ok && n != "" {
				declaredSet[n] = true
			}
		}
	}
	stripClientPrefix := func(n string) string {
		if strings.HasPrefix(n, "client_") {
			inner := strings.TrimPrefix(n, "client_")
			if declaredSet[inner] || len(declaredSet) == 0 {
				return inner
			}
		}
		return n
	}
	for _, key := range callOrder {
		c := calls[key]
		name, args := stripClientPrefix(c.name), mergeAgentV3Args(c.pieces)
		if name == "run_mcp" {
			inner := strings.TrimSpace(fmt.Sprint(firstNonNil(args["tool_name"], args["name"], "")))
			if inner != "" && inner != "<nil>" {
				name = inner
			}
			innerArgs := firstNonNil(args["args"], args["arguments"])
			if m, ok := innerArgs.(map[string]any); ok {
				args = m
			} else if s, ok := innerArgs.(string); ok && s != "" {
				var m2 map[string]any
				if json.Unmarshal([]byte(s), &m2) == nil {
					args = m2
				}
			}
		}
		name = stripClientPrefix(name)
		if name == "" {
			continue
		}
		rawArgs, _ := json.Marshal(args)
		accCalls = append(accCalls, agentV3CallOut{ID: c.id, Name: name, Arguments: string(rawArgs)})
	}

	if len(accCalls) > 0 && finish != "length" {
		finish = "tool_calls"
	}

	toolCallsJSON := make([]any, 0, len(accCalls))
	for i, c := range accCalls {
		toolCallsJSON = append(toolCallsJSON, map[string]any{
			"index": i, "id": c.ID, "type": "function",
			"function": map[string]any{"name": c.Name, "arguments": c.Arguments},
		})
	}

	if onChunk == nil {
		if contentSB.Len() == 0 && len(accCalls) == 0 {
			return nil, errors.New("trae agent-v3 未返回内容")
		}
		message := map[string]any{"role": "assistant", "content": contentSB.String(), "reasoning_content": reasonSB.String()}
		if len(accCalls) > 0 {
			message["tool_calls"] = toolCallsJSON
		}
		out := map[string]any{
			"id": chunkID, "object": "chat.completion", "created": created, "model": model,
			"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
		}
		if usage != nil {
			out["usage"] = usage
		}
		return json.Marshal(out)
	}

	// 流式：发出工具调用、finish 与 usage
	if len(accCalls) > 0 {
		if err := emit(map[string]any{"tool_calls": toolCallsJSON}, nil); err != nil {
			return nil, err
		}
	}
	if err := emit(map[string]any{}, finish); err != nil {
		return nil, err
	}
	if usage != nil {
		chunk := map[string]any{
			"id": chunkID, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []any{}, "usage": usage,
		}
		raw, _ := json.Marshal(chunk)
		if err := onChunk(raw); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func firstNonNil(vals ...any) any {
	for _, v := range vals {
		if v != nil {
			if s, ok := v.(string); ok && s == "" {
				continue
			}
			return v
		}
	}
	return nil
}

// agentV3PreferredKey 按账号隔离 agent-v3 优先缓存。
func agentV3PreferredKey(cred *Credential) string {
	if cred == nil {
		return ""
	}
	return cred.UID + "|" + cred.DeviceID
}

// 日志辅助（供 adapter 记录回退命中情况）
func logAgentV3Fallback(reason string) {
	logger.Info("trae：llm_raw_chat 被拒/限流（%s），切换 Agent 任务通道 create_agent_task", core.Truncate(reason, 80))
}
