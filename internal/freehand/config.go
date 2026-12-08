// Package freehand runs the FreeHand agent harness behind kagent's private A2A runtime contract.
package freehand

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

// FreeHand provider names, from src/freehand/runtime/providers.py.
const (
	providerResponses = "openai-responses"
	providerChat      = "openai-chat"
	providerAnthropic = "anthropic"
)

// Settings is FreeHand's $FREEHAND_HOME/config.json, limited to the keys this harness owns.
type Settings struct {
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	APIBase   string `json:"api_base,omitempty"`
	APIKeyEnv string `json:"api_key_env"`
	// Auth is always api_key: kagent's egress gateway replaces the placeholder key in flight.
	Auth string `json:"auth"`
	// MidTurnSteering stays false so Responses calls use HTTPS, which the egress gateway rewrites,
	// instead of a WebSocket upgrade.
	MidTurnSteering bool `json:"mid_turn_steering"`
	// UnboundedConnectionRetries stays false so an egress denial fails the turn instead of waiting forever.
	UnboundedConnectionRetries bool `json:"unbounded_connection_retries"`
	// SessionTitles is "off": nobody sees the titles, and each one costs a model call.
	SessionTitles   string `json:"session_titles"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// MCPServer is an ACP v1 Streamable HTTP MCP server, passed to FreeHand in session/new and session/load.
type MCPServer struct {
	Type    string      `json:"type"`
	Name    string      `json:"name"`
	URL     string      `json:"url"`
	Headers []NameValue `json:"headers"`
}

type NameValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Plan is everything the harness derives from the compiled ADKConfig.
type Plan struct {
	Settings    Settings
	Instruction string
	MCPServers  []MCPServer
	// Warnings name configuration FreeHand honors only partially, for the operator's log.
	Warnings []string
}

// NewPlan translates the compiled agent configuration. It rejects anything FreeHand cannot honor
// rather than dropping it, so a misconfigured Agent fails at startup instead of misbehaving later.
func NewPlan(cfg *configv1.ADKConfig) (Plan, error) {
	agent := cfg.GetAgent()
	if agent == nil {
		return Plan{}, fmt.Errorf("compiled configuration has no agent")
	}
	settings, err := modelSettings(agent.GetModel())
	if err != nil {
		return Plan{}, err
	}
	switch {
	case len(agent.GetSseTools()) > 0:
		return Plan{}, fmt.Errorf("FreeHand supports only Streamable HTTP MCP servers; remove the SSE tool servers")
	case len(agent.GetStdioTools()) > 0:
		return Plan{}, fmt.Errorf("FreeHand harness does not run stdio MCP servers; remove the stdio tool servers")
	case len(agent.GetRemoteAgents()) > 0 || len(agent.GetSubAgents()) > 0:
		return Plan{}, fmt.Errorf("FreeHand harness does not support subagents")
	case agent.GetOutput() != nil:
		return Plan{}, fmt.Errorf("FreeHand harness does not support structured output")
	}
	plan := Plan{Settings: settings, Instruction: agent.GetInstruction()}
	for i, tool := range agent.GetHttpTools() {
		params := tool.GetParams()
		if tool.GetRequireApproval() {
			return Plan{}, fmt.Errorf("FreeHand cannot pause for approval; remove requireApproval from MCP server %s", params.GetUrl())
		}
		if len(tool.GetTools()) > 0 {
			// The MCPToolBinding API allows a harness that cannot filter tools to expose the whole server with a warning.
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("FreeHand cannot limit MCP tools; every tool on %s is available, not only %v", params.GetUrl(), tool.GetTools()))
		}
		plan.MCPServers = append(plan.MCPServers, MCPServer{
			Type: "http", Name: fmt.Sprintf("kagent-%d", i), URL: params.GetUrl(), Headers: sortedHeaders(params.GetHeaders()),
		})
	}
	return plan, nil
}

func modelSettings(model *configv1.ADKModelConfig) (Settings, error) {
	if model == nil {
		return Settings{}, fmt.Errorf("FreeHand harness requires a model: set spec.modelConfig on the AgentTemplate")
	}
	if model.GetModel() == "" {
		return Settings{}, fmt.Errorf("model name is required")
	}
	if len(model.GetHeaders()) > 0 {
		return Settings{}, fmt.Errorf("FreeHand does not send custom model headers; remove defaultHeaders from the ModelConfig")
	}
	settings := Settings{Model: model.GetModel(), Auth: "api_key", SessionTitles: "off"}
	switch provider := model.GetProvider().(type) {
	case *configv1.ADKModelConfig_Openai:
		openai := provider.Openai
		settings.APIBase, settings.APIKeyEnv = openai.GetBaseUrl(), "OPENAI_API_KEY"
		settings.ReasoningEffort = openai.GetReasoningEffort()
		switch openai.GetApiFormat() {
		case "responses":
			settings.Provider = providerResponses
		case "chatCompletions":
			settings.Provider = providerChat
		default:
			// FreeHand's Responses client targets OpenAI itself; other OpenAI-compatible endpoints speak Chat Completions.
			settings.Provider = providerResponses
			if settings.APIBase != "" {
				settings.Provider = providerChat
			}
		}
	case *configv1.ADKModelConfig_Anthropic:
		settings.Provider, settings.APIKeyEnv = providerAnthropic, "ANTHROPIC_API_KEY"
		settings.APIBase = provider.Anthropic.GetBaseUrl()
	default:
		return Settings{}, fmt.Errorf("FreeHand harness supports OpenAI and Anthropic ModelConfigs, not %T", provider)
	}
	return settings, nil
}

func sortedHeaders(headers map[string]string) []NameValue {
	out := make([]NameValue, 0, len(headers))
	for name, value := range headers {
		out = append(out, NameValue{Name: name, Value: value})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// WriteHome writes FreeHand's settings and the agent instruction into home. FreeHand gives
// $FREEHAND_HOME/AGENTS.md to the model at the start of every session.
func (p Plan) WriteHome(home string) error {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	settings, err := json.MarshalIndent(p.Settings, "", "  ")
	if err != nil {
		return err
	}
	if err := replaceFile(filepath.Join(home, "config.json"), settings); err != nil {
		return err
	}
	agents := filepath.Join(home, "AGENTS.md")
	if p.Instruction == "" {
		if err := os.Remove(agents); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return replaceFile(agents, []byte(p.Instruction))
}

func replaceFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
