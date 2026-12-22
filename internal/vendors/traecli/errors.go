package traecli

// 本文件提供错误分类与额度能力的最小实现。
//
// ACP 桥接没有自己的额度接口：额度来自本机 TRAE CLI 账号的会员权益，
// 插件无法也不应猜测剩余量，因此 Quota 如实返回空响应（页面显示「--」）。

import (
	"context"
	"strings"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
)

// Classify 把 ACP 错误归类成宿主可识别的结构化错误。
func Classify(err error) error {
	if err == nil {
		return nil
	}
	message := err.Error()
	switch {
	case strings.Contains(message, "auth_required"),
		strings.Contains(message, "Not logged in"),
		strings.Contains(message, "not logged in"):
		return core.NewPluginError("cli_not_logged_in",
			"TRAE CLI 尚未登录：请在终端运行 `traecli` 完成登录后重试", 401)
	case strings.Contains(message, "session busy"),
		strings.Contains(message, "already in progress"):
		return core.NewPluginError("cli_busy",
			"TRAE CLI 当前会话仍在执行上一轮请求，请稍后重试", 429)
	case strings.Contains(message, "context deadline exceeded"):
		return core.NewPluginError("cli_timeout",
			"TRAE CLI 响应超时，请检查网络或增大 traecli_timeout", 504)
	default:
		return core.ToPluginError(err)
	}
}

// Quota 返回空额度响应：本供应商不提供额度查询。
func (a *adapter) Quota(_ context.Context, _ *core.Credential) (*pluginapi.QuotaFetchResponse, error) {
	return &pluginapi.QuotaFetchResponse{}, nil
}

var _ core.QuotaProvider = (*adapter)(nil)
