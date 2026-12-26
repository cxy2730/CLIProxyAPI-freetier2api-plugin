package traecli

// 本文件提供 TRAE CLI 的账号可用模型目录。
//
// 与项目其它供应商一致：模型清单来自上游动态探测，不展示本地编造的模型。
// 探测方式是调用 `traecli models --json`（复用本机登录态）；未登录或探测失败
// 时如实返回空清单，避免把不可用模型注册到 /v1/models。
// 可用 traecli_models 配置在无法探测时给出兜底清单。

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
)

const modelProbeTimeout = 15 * time.Second

// modelIDPrefix 给 traecli 暴露的模型加唯一前缀，避免裸名（如 glm-5.4）
// 与其它渠道的同名模型路由冲突——ACP 桥接不支持把工具调用回传给客户端，
// 绝不能抢占 Agent 正在使用的裸模型名。发给 CLI 前会剥掉这个前缀。
const modelIDPrefix = "cli-"

// StaticModels 返回当前账号可见的模型列表。
func (a *adapter) StaticModels(ctx context.Context) ([]pluginapi.ModelInfo, error) {
	// 显式配置的静态清单优先：不启动子进程，避免模型注册耗时导致
	// CPA 报 "model registration ... superseded during computation" 并丢弃绑定。
	if len(a.config.Models) > 0 {
		out := make([]pluginapi.ModelInfo, 0, len(a.config.Models))
		for _, id := range a.config.Models {
			out = append(out, modelInfo(id))
		}
		return out, nil
	}
	models, err := a.probeModels(ctx)
	if err == nil && len(models) > 0 {
		return models, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, nil
}

// RefreshModels 实现 core.ModelRefresher：显式刷新时直接打一次 CLI。
func (a *adapter) RefreshModels(ctx context.Context) ([]pluginapi.ModelInfo, error) {
	return a.StaticModels(ctx)
}

func (a *adapter) probeModels(ctx context.Context) ([]pluginapi.ModelInfo, error) {
	command := strings.TrimSpace(a.config.Command)
	if command == "" {
		command = DefaultCommand
	}
	probeCtx, cancel := context.WithTimeout(ctx, modelProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, command, "models", "--json")
	if a.config.Profile != "" {
		cmd.Args = append(cmd.Args, "-p", a.config.Profile)
	}
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("traecli models --json failed: %w", err)
	}
	return parseModelsJSON(raw)
}

func parseModelsJSON(raw []byte) ([]pluginapi.ModelInfo, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, nil
	}
	var items []any
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, err
		}
	} else {
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, err
		}
		for _, key := range []string{"models", "data", "items", "list"} {
			if array, ok := obj[key].([]any); ok {
				items = array
				break
			}
		}
	}

	out := make([]pluginapi.ModelInfo, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		var id, display string
		switch value := item.(type) {
		case string:
			id = strings.TrimSpace(value)
			display = id
		case map[string]any:
			for _, key := range []string{"id", "model", "model_id", "modelId", "name"} {
				if text, ok := value[key].(string); ok && strings.TrimSpace(text) != "" {
					id = strings.TrimSpace(text)
					break
				}
			}
			for _, key := range []string{"display_name", "displayName", "label", "name"} {
				if text, ok := value[key].(string); ok && strings.TrimSpace(text) != "" {
					display = strings.TrimSpace(text)
					break
				}
			}
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		info := modelInfo(id)
		if display != "" {
			info.DisplayName = modelIDPrefix + display
		}
		out = append(out, info)
	}
	return out, nil
}

func modelInfo(id string) pluginapi.ModelInfo {
	exposed := modelIDPrefix + id
	return pluginapi.ModelInfo{
		ID:          exposed,
		Object:      "model",
		Name:        exposed,
		DisplayName: exposed,
		OwnedBy:     VendorID,
		Type:        "chat",
		Description: "由本机 TRAE CLI（ACP）提供（工具调用不走此通道）",
	}
}

var _ core.ModelRefresher = (*adapter)(nil)
