package traecli

// 本文件实现「一键添加」虚拟账号：不需要 OAuth，直接复用本机 traecli 登录态。
//
// 控制台仍按标准 LoginProvider 流程展示「添加账号」入口；点开后只需要确认
// 本机已运行 `traecli login`，轮询立即产出一条不含 token 的虚拟凭证。

import (
	"context"
	"time"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
)

const loginURL = "https://www.trae.cn/"

// LoginStart 发起一次虚拟登录会话。
func (a *adapter) LoginStart(_ context.Context, _ map[string]any) (*pluginapi.AuthLoginStartResponse, error) {
	if a.env.Logins == nil {
		return nil, core.NewPluginError("login_unavailable", "登录会话表不可用", 500)
	}
	state := "traecli_" + core.RandomHex(10)
	a.env.Logins.Register(VendorID, state, 10*time.Minute, 0, nil)
	return &pluginapi.AuthLoginStartResponse{
		Provider:  core.ProviderKey,
		URL:       loginURL,
		State:     state,
		ExpiresAt: time.Now().Add(10 * time.Minute),
		Metadata: map[string]any{
			core.VendorKey: VendorID,
			"message":      "请确认本机已通过 traecli 登录；点击完成添加本地 ACP 账号",
		},
	}, nil
}

// LoginPoll 立即返回虚拟凭证。
func (a *adapter) LoginPoll(_ context.Context, state string) (*pluginapi.AuthLoginPollResponse, error) {
	if a.env.Logins == nil {
		return nil, core.NewPluginError("login_unavailable", "登录会话表不可用", 500)
	}
	_, pollState := a.env.Logins.Poll(state)
	switch pollState {
	case core.PollMissing:
		return nil, core.NewPluginError("session_not_found", "登录会话不存在或已过期，请重新发起", 404)
	case core.PollThrottled:
		return &pluginapi.AuthLoginPollResponse{Status: pluginapi.AuthLoginStatusPending}, nil
	}
	a.env.Logins.Delete(state)
	return &pluginapi.AuthLoginPollResponse{
		Status:  pluginapi.AuthLoginStatusSuccess,
		Message: "已添加 TRAE CLI 本地账号（使用 ~/.trae/cli 中的登录态）",
		Auth: pluginapi.AuthData{
			Provider:    core.ProviderKey,
			ID:          "traecli-cli",
			FileName:    CredentialFileName,
			Label:       "TRAE CLI（本机登录态）",
			StorageJSON: StorageJSON(),
			Metadata: map[string]any{
				core.VendorKey: VendorID,
				"auth_mode":    "cli",
			},
			Attributes: map[string]string{
				core.VendorKey: VendorID,
				"auth_mode":    "cli",
			},
			NextRefreshAfter: time.Now().Add(24 * time.Hour),
		},
	}, nil
}
