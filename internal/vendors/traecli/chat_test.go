package traecli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"freetier2api-plugin/internal/core"
)

func TestBuildArgs(t *testing.T) {
	cfg := Config{
		Command:        "traecli",
		Profile:        "work",
		PermissionMode: "auto",
		Sandbox:        "read-only",
		NoDaemon:       false,
		DisallowedTool: []string{"Bash", "PowerShell"},
		DefaultModel:   "gpt-5.1",
	}
	args := buildArgs(cfg)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-p work", "--permission-mode auto", "-s read-only",
		"--disallowed-tool Bash", "--disallowed-tool PowerShell",
		`-c model="gpt-5.1"`, "acp serve",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args %q missing %q", joined, want)
		}
	}
	if args[len(args)-2] != "acp" || args[len(args)-1] != "serve" {
		t.Errorf("acp serve must be the last subcommand, got %q", args)
	}
}

func TestBuildPromptReuse(t *testing.T) {
	cfg := DefaultConfig()
	payload := []byte(`{"model":"gpt-5.1","messages":[
		{"role":"system","content":"用中文回答"},
		{"role":"user","content":"第一个问题"},
		{"role":"assistant","content":"第一个回答"},
		{"role":"user","content":"第二个问题"}
	]}`)

	text, model, _, err := buildPrompt(payload, cfg, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if model != "gpt-5.1" {
		t.Errorf("model = %q", model)
	}
	for _, want := range []string{"用中文回答", "第一个问题", "第一个回答", "第二个问题", cfg.Preamble} {
		if !strings.Contains(text, want) {
			t.Errorf("full prompt missing %q", want)
		}
	}

	text, _, _, err = buildPrompt(payload, cfg, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "第一个问题") {
		t.Error("reused prompt must not repeat old turns")
	}
	if !strings.Contains(text, "第二个问题") || !strings.Contains(text, "用中文回答") {
		t.Errorf("reused prompt missing last user or system: %q", text)
	}
}

func TestParseModelsJSON(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want []string
	}{
		{"array of strings", `["gpt-5.1","glm-5.2"]`, []string{"cli-gpt-5.1", "cli-glm-5.2"}},
		{"object models", `{"models":[{"id":"gpt-5.1","name":"GPT"},{"model":"glm-5.2"}]}`, []string{"cli-gpt-5.1", "cli-glm-5.2"}},
		{"empty", `{"models":[]}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			models, err := parseModelsJSON([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			if len(models) != len(tc.want) {
				t.Fatalf("got %d models, want %d", len(models), len(tc.want))
			}
			for i, id := range tc.want {
				if models[i].ID != id {
					t.Errorf("models[%d].ID = %q, want %q", i, models[i].ID, id)
				}
			}
		})
	}
}

func TestCredentialMatchAndParse(t *testing.T) {
	if !Match("traecli-cli.json", "", map[string]any{}) {
		t.Error("file name convention must match")
	}
	if !Match("weird.json", "", map[string]any{"vendor": "traecli"}) {
		t.Error("vendor field must match")
	}
	if Match("qoder-u1.json", "", map[string]any{"vendor": "qodercn"}) {
		t.Error("foreign credential must not match")
	}

	cred, err := Parse(StorageJSON(), "traecli-cli.json")
	if err != nil {
		t.Fatal(err)
	}
	if cred.VendorID != VendorID || cred.FileID != "traecli-cli" || cred.TokenValue() != "" {
		t.Errorf("unexpected credential: %+v", cred)
	}
}

func TestStaticModelsUsesConfiguredList(t *testing.T) {
	a := newAdapter(core.Env{})
	a.config.Models = []string{"GLM-5.4", "Auto"}
	models, err := a.StaticModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].ID != "cli-GLM-5.4" || models[1].ID != "cli-Auto" {
		t.Fatalf("unexpected models: %+v", models)
	}
}

func TestNoDefaultPreambleAndUniqueModelPrefix(t *testing.T) {
	if DefaultPreamble != "" {
		t.Fatalf("DefaultPreamble = %q, want empty (must not inject no-tool instructions)", DefaultPreamble)
	}
	info := modelInfo("GLM-5.4")
	if info.ID != "cli-GLM-5.4" {
		t.Errorf("model ID = %q, want cli-GLM-5.4", info.ID)
	}
	if got := strings.TrimPrefix(info.ID, modelIDPrefix); got != "GLM-5.4" {
		t.Errorf("strip prefix = %q, want GLM-5.4", got)
	}
}

func TestParseTraeUsageResult(t *testing.T) {
	u := parseTraeUsageResult(map[string]any{
		"inputTokens":   float64(22158),
		"outputTokens":  float64(29),
		"totalTokens":   float64(22187),
		"thoughtTokens": float64(14),
	})
	if u == nil {
		t.Fatal("usage must not be nil")
	}
	if u["prompt_tokens"] != int64(22158) || u["completion_tokens"] != int64(29) || u["total_tokens"] != int64(22187) {
		t.Fatalf("unexpected usage: %+v", u)
	}
}

func TestParseTraeUsage(t *testing.T) {
	meta := map[string]any{
		"_trae/tokenUsage": map[string]any{
			"last": map[string]any{"inputTokens": float64(12), "outputTokens": float64(34)},
		},
	}
	usage := parseTraeUsage(meta)
	if usage == nil {
		t.Fatal("usage must not be nil")
	}
	encoded, _ := json.Marshal(usage)
	if !strings.Contains(string(encoded), `"total_tokens":46`) {
		t.Errorf("unexpected usage: %s", encoded)
	}
}
