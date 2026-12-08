package freehand

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	runtimeconfig "github.com/kagent-dev/kagent/go/adk/pkg/config"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

func parse(t *testing.T, agent string) *configv1.ADKConfig {
	t.Helper()
	var cfg configv1.ADKConfig
	if err := runtimeconfig.Unmarshal([]byte(`{"runtime":{},"agent":`+agent+`}`), &cfg); err != nil {
		t.Fatal(err)
	}
	return &cfg
}

func TestPlanTranslatesSupportedModels(t *testing.T) {
	cases := []struct {
		name, model string
		want        Settings
	}{
		{"openai default", `{"model":"gpt-6.1","openai":{}}`,
			Settings{Provider: providerResponses, Model: "gpt-6.1", APIKeyEnv: "OPENAI_API_KEY"}},
		{"openai-compatible endpoint", `{"model":"local","openai":{"base_url":"http://llm.local/v1"}}`,
			Settings{Provider: providerChat, Model: "local", APIBase: "http://llm.local/v1", APIKeyEnv: "OPENAI_API_KEY"}},
		{"explicit responses format", `{"model":"m","openai":{"base_url":"https://gw/v1","api_format":"responses","reasoning_effort":"high"}}`,
			Settings{Provider: providerResponses, Model: "m", APIBase: "https://gw/v1", APIKeyEnv: "OPENAI_API_KEY", ReasoningEffort: "high"}},
		{"anthropic", `{"model":"claude-opus-5-5","anthropic":{}}`,
			Settings{Provider: providerAnthropic, Model: "claude-opus-5-5", APIKeyEnv: "ANTHROPIC_API_KEY"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := NewPlan(parse(t, `{"name":"a","model":`+tc.model+`}`))
			if err != nil {
				t.Fatal(err)
			}
			tc.want.Auth, tc.want.SessionTitles = "api_key", "off"
			if plan.Settings != tc.want {
				t.Fatalf("settings %+v, want %+v", plan.Settings, tc.want)
			}
		})
	}
}

func TestPlanRejectsWhatFreeHandCannotHonor(t *testing.T) {
	cases := map[string]string{
		"no model":       `{"name":"a"}`,
		"gemini":         `{"name":"a","model":{"model":"g","gemini":{}}}`,
		"custom headers": `{"name":"a","model":{"model":"m","openai":{},"headers":{"x":"y"}}}`,
		"sse tools":      `{"name":"a","model":{"model":"m","openai":{}},"sse_tools":[{"params":{"url":"http://mcp"}}]}`,
		"subagents":      `{"name":"a","model":{"model":"m","openai":{}},"remote_agents":[{"name":"r","url":"http://r"}]}`,
		"approval":       `{"name":"a","model":{"model":"m","openai":{}},"http_tools":[{"params":{"url":"http://mcp"},"require_approval":true}]}`,
	}
	for name, agent := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := NewPlan(parse(t, agent)); err == nil {
				t.Fatal("NewPlan accepted it")
			}
		})
	}
}

func TestPlanPassesHTTPToolsAndInstruction(t *testing.T) {
	plan, err := NewPlan(parse(t, `{"name":"a","instruction":"Be careful.","model":{"model":"m","openai":{}},
		"http_tools":[{"params":{"url":"http://kagent-tools:8084/mcp","headers":{"b":"2","a":"1"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := MCPServer{Type: "http", Name: "kagent-0", URL: "http://kagent-tools:8084/mcp",
		Headers: []NameValue{{"a", "1"}, {"b", "2"}}}
	if len(plan.MCPServers) != 1 || plan.MCPServers[0].URL != want.URL || plan.MCPServers[0].Headers[0] != want.Headers[0] {
		t.Fatalf("servers %+v", plan.MCPServers)
	}
	if len(plan.Warnings) != 0 {
		t.Fatalf("unexpected warnings %q", plan.Warnings)
	}
	filtered, err := NewPlan(parse(t, `{"name":"a","model":{"model":"m","openai":{}},
		"http_tools":[{"params":{"url":"http://mcp"},"tools":["k8s_get"]}]}`))
	if err != nil || len(filtered.MCPServers) != 1 || len(filtered.Warnings) != 1 {
		t.Fatalf("tool allowlist: plan %+v, err %v", filtered, err)
	}

	home := t.TempDir()
	if err := plan.WriteHome(home); err != nil {
		t.Fatal(err)
	}
	agents, err := os.ReadFile(filepath.Join(home, "AGENTS.md"))
	if err != nil || string(agents) != "Be careful." {
		t.Fatalf("AGENTS.md %q, %v", agents, err)
	}
	raw, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	if settings["mid_turn_steering"] != false || settings["auth"] != "api_key" {
		t.Fatalf("config.json %s", raw)
	}
	if strings.Contains(string(raw), "Be careful") {
		t.Fatal("instruction leaked into config.json")
	}
}
