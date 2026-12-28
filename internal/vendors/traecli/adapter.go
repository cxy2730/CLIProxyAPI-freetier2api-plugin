package traecli

// 本文件是 TRAE CLI ACP 桥接供应商的组合入口。
//
// 与直连 TraeCode 网关的 traecn/traeglobal 不同，本供应商不解析/保存 OAuth
// token，而是把对话交给本机已登录的 `traecli acp serve` 子进程执行，
// 从而直接使用用户会员权益和官方 CLI 的登录态。

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"freetier2api-plugin/cpasdk/pluginapi"
	"freetier2api-plugin/internal/core"
)

type adapter struct {
	core.Meta
	env core.Env

	mu     sync.RWMutex
	config Config
	bridge *bridge
}

// Instances 构造 TRAE CLI 桥接实例（单实例）。
func Instances(env core.Env) []core.Vendor {
	return []core.Vendor{newAdapter(env)}
}

func newAdapter(env core.Env) *adapter {
	cfg := DefaultConfig()
	return &adapter{
		Meta:   core.Meta{VendorID: VendorID, VendorName: VendorName, VendorRegion: ""},
		env:    env,
		config: cfg,
		bridge: newBridge(cfg),
	}
}

// Configure 读取 traecli_* 配置并在关键启动参数变化时重建桥接进程。
func (a *adapter) Configure(_ core.Settings, raw map[string]string) {
	next := DefaultConfig()
	next.Configure(raw)

	a.mu.Lock()
	old := a.config
	sameProcess := old.Command == next.Command && old.Profile == next.Profile &&
		old.PermissionMode == next.PermissionMode && old.Sandbox == next.Sandbox &&
		old.WorkDir == next.WorkDir && old.NoDaemon == next.NoDaemon &&
		old.DefaultModel == next.DefaultModel && old.MCPBridge == next.MCPBridge &&
		equalStringSlice(old.DisallowedTool, next.DisallowedTool)
	a.config = next
	currentBridge := a.bridge
	if !sameProcess {
		a.bridge = newBridge(next)
	}
	a.mu.Unlock()

	if !sameProcess && currentBridge != nil {
		currentBridge.reset(nil)
	}
}

func (a *adapter) snapshot() (Config, *bridge) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.config, a.bridge
}

// Match / Parse 委托给虚拟凭证实现。
func (a *adapter) Match(fileName, provider string, raw map[string]any) bool {
	return Match(fileName, provider, raw)
}

func (a *adapter) Parse(raw []byte, fileName string) (*core.Credential, error) {
	return Parse(raw, fileName)
}

// StaticModels 由 models.go 提供。

// Execute 执行一次非流式对话。
func (a *adapter) Execute(ctx context.Context, _ *core.Credential, req *core.ExecuteRequest) (*pluginapi.ExecutorResponse, error) {
	_, br := a.snapshot()
	payload, err := a.execute(ctx, br, req, nil)
	if err != nil {
		return nil, core.ToPluginError(err)
	}
	return &pluginapi.ExecutorResponse{
		Payload: payload,
		Headers: map[string][]string{"Content-Type": {core.ContentTypeJSON}},
	}, nil
}

// ExecuteStream 执行一次流式对话。
func (a *adapter) ExecuteStream(ctx context.Context, _ *core.Credential, req *core.ExecuteRequest, sink core.StreamSink) error {
	_, br := a.snapshot()
	_, err := a.execute(ctx, br, req, sink)
	if err != nil {
		return core.ToPluginError(err)
	}
	return nil
}

func equalStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

var (
	_ core.Vendor         = (*adapter)(nil)
	_ core.Configurable   = (*adapter)(nil)
	_ core.LoginProvider  = (*adapter)(nil)
	_ core.ModelRefresher = (*adapter)(nil)
)

const (
	VendorID   = "traecli"
	VendorName = "TRAE CLI（本地 ACP）"

	DefaultCommand        = "traecli"
	DefaultPermissionMode = "auto"
	DefaultSandbox        = "read-only"
	DefaultTimeout        = 30 * time.Minute
	DefaultSessionTTL     = 30 * time.Minute

	// DefaultPreamble 默认为空：绝不能替调用方注入「不要调用工具」之类的约束。
	//
	// ACP 的 session/prompt 会触发完整 Agent 回合；是否允许工具由 CLI 的
	// 权限/沙箱配置决定（默认 auto + read-only + 禁用 Bash/PowerShell），
	// 而不是由插件在提示词里替用户决定。需要额外约束时可用 traecli_preamble 显式配置。
	DefaultPreamble = ""
)

// Config 是 ACP 桥接的运行期配置（只读快照）。
type Config struct {
	Command        string
	Profile        string
	PermissionMode string
	Sandbox        string
	WorkDir        string
	NoDaemon       bool
	DisallowedTool []string
	Preamble       string
	Models         []string
	DefaultModel   string
	MCPBridge      string
	Timeout        time.Duration
	SessionTTL     time.Duration
}

// DefaultConfig 返回内置默认配置。
func DefaultConfig() Config {
	workDir := filepath.Join(os.TempDir(), "cpa-traecli-acp")
	return Config{
		Command:        DefaultCommand,
		PermissionMode: DefaultPermissionMode,
		Sandbox:        DefaultSandbox,
		WorkDir:        workDir,
		NoDaemon:       false,
		// 禁用 TRAE 自带探索/执行工具，避免 Agent 在大 prompt 下自行扫描工作区
		// 导致回合过长；工具能力统一由 traecli_mcp_bridge 提供。
		DisallowedTool: []string{"Bash", "PowerShell", "Read", "Write", "Edit", "Glob", "Grep"},
		Preamble:       DefaultPreamble,
		Models:         nil,
		Timeout:        DefaultTimeout,
		SessionTTL:     DefaultSessionTTL,
	}
}

// Configure 用原始配置键覆盖默认值。缺失键保持默认，值不合法时忽略并沿用默认。
func (c *Config) Configure(raw map[string]string) {
	cfg := *c
	get := func(key string) string { return strings.TrimSpace(raw[key]) }

	if value := get("traecli_command"); value != "" {
		cfg.Command = value
	}
	if value := get("traecli_profile"); value != "" {
		cfg.Profile = value
	}
	if value := get("traecli_permission_mode"); value != "" {
		cfg.PermissionMode = value
	}
	if value := get("traecli_sandbox"); value != "" {
		cfg.Sandbox = value
	}
	if value := get("traecli_workdir"); value != "" {
		cfg.WorkDir = value
	}
	if value := get("traecli_preamble"); value != "" {
		if strings.EqualFold(value, "none") || strings.EqualFold(value, "off") {
			cfg.Preamble = ""
		} else {
			cfg.Preamble = value
		}
	}
	if value := get("traecli_no_daemon"); value != "" {
		cfg.NoDaemon = parseBool(value, cfg.NoDaemon)
	}
	if value := get("traecli_disallowed_tool"); value != "" {
		cfg.DisallowedTool = splitList(value)
	}
	if value := get("traecli_models"); value != "" {
		cfg.Models = splitList(value)
	}
	if value := get("traecli_default_model"); value != "" {
		cfg.DefaultModel = value
	}
	if value := get("traecli_mcp_bridge"); value != "" {
		cfg.MCPBridge = value
	}
	if value := get("traecli_timeout"); value != "" {
		if timeout, err := time.ParseDuration(value); err == nil && timeout > 0 {
			cfg.Timeout = timeout
		}
	}
	if value := get("traecli_session_ttl"); value != "" {
		if ttl, err := time.ParseDuration(value); err == nil && ttl > 0 {
			cfg.SessionTTL = ttl
		}
	}
	*c = cfg
}

func splitList(value string) []string {
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func parseBool(value string, fallback bool) bool {
	if parsed, err := strconv.ParseBool(value); err == nil {
		return parsed
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "yes", "on", "1":
		return true
	case "no", "off", "0":
		return false
	}
	return fallback
}
