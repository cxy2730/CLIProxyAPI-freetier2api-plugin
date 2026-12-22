package traecli

// 本文件实现「虚拟凭证」：ACP 桥接复用本机 TRAE CLI 的登录态，
// 凭证文件里不放任何 token，只作为宿主选择账号的路由标记。

import (
	"encoding/json"
	"fmt"
	"strings"

	"freetier2api-plugin/internal/core"
)

// CredentialFileName 是控制台「添加账号」生成的固定凭证文件名。
const CredentialFileName = "traecli-cli.json"

// Credential 是本供应商的归一化凭证（无敏感材料）。
type Credential struct {
	Vendor string `json:"vendor,omitempty"`
	Label  string `json:"label,omitempty"`
}

// Match 判断凭证是否属于本供应商。
//
// 判定偏严：只认 vendor 字段显式声明 traecli，或文件名前缀 traecli-。
func Match(fileName, provider string, raw map[string]any) bool {
	if declared, ok := raw["vendor"].(string); ok && strings.EqualFold(strings.TrimSpace(declared), VendorID) {
		return true
	}
	base := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(fileName), ".json"))
	return strings.HasPrefix(base, VendorID+"-")
}

// Parse 解析虚拟凭证。空 token 是刻意的：登录态在 ~/.trae/cli 里。
func Parse(raw []byte, fileName string) (*core.Credential, error) {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode traecli credential json: %w", err)
	}
	label := "TRAE CLI（本机登录态）"
	if value, ok := payload["label"].(string); ok && strings.TrimSpace(value) != "" {
		label = strings.TrimSpace(value)
	}
	return &core.Credential{
		VendorID: VendorID,
		Label:    label,
		FileID:   core.FileIDFromFileName(fileName),
		AuthMode: "cli",
		Raw:      payload,
		Native:   &Credential{Vendor: VendorID, Label: label},
	}, nil
}

// StorageJSON 生成写盘用的虚拟凭证。
func StorageJSON() []byte {
	payload, _ := json.MarshalIndent(map[string]any{
		"type":   core.ProviderKey,
		"vendor": VendorID,
		"cli":    true,
		"label":  "TRAE CLI（本机登录态）",
	}, "", "  ")
	return payload
}
