package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/tailscale/hujson"
)

type Model struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`
	Endpoint         string    `json:"-"`             // Runtime endpoint advertised by model discovery.
	ContextWindow    int       `json:"contextWindow"` // Maximum context tokens, if known.
	DiscoveredWindow bool      `json:"-"`
	Timeout          int       `json:"timeout"` // Subagent budget in milliseconds.
	Cost             ModelCost `json:"cost"`
}

type ModelCost struct {
	Input       float64  `json:"input"` // USD per million tokens.
	Output      float64  `json:"output"`
	CachedInput *float64 `json:"cachedInput,omitempty"`
	Configured  bool     `json:"-"`
}

// Explicit zero rates (e.g. local inference) differ from missing prices.
func (c *ModelCost) UnmarshalJSON(data []byte) error {
	var rates struct {
		Input       *float64 `json:"input"`
		Output      *float64 `json:"output"`
		CachedInput *float64 `json:"cachedInput"`
	}
	if err := json.Unmarshal(data, &rates); err != nil {
		return err
	}
	*c = ModelCost{}
	if rates.Input == nil || rates.Output == nil {
		return nil
	}
	if *rates.Input < 0 || *rates.Output < 0 || (rates.CachedInput != nil && *rates.CachedInput < 0) {
		return fmt.Errorf("model token costs cannot be negative")
	}
	*c = ModelCost{Input: *rates.Input, Output: *rates.Output, CachedInput: rates.CachedInput, Configured: true}
	return nil
}

var ErrMissingAPIKey = errors.New("OPENAI_API_KEY is not set")

type Provider struct {
	Name    string `json:"name"`
	NPM     string `json:"npm"`
	Options struct {
		BaseURL string            `json:"baseURL"`
		Timeout int               `json:"timeout"`
		APIKey  string            `json:"apiKey"`
		Headers map[string]string `json:"headers"`
	} `json:"options"`
	Models map[string]Model `json:"models"`
}

// Config contains model settings only; runtime services are owned by the application.
type Config struct {
	APIKey    string
	Model     string
	BaseURL   string
	Headers   map[string]string
	Provider  string
	ModelKey  string
	Providers map[string]Provider
}

// Load reads provider settings using the same config discovery as MCP.
func Load(explicit, selection string) (Config, error) {
	legacySelection := selection
	loadDotEnv(".env")
	path, err := FindFile(explicit)
	if err != nil {
		return Config{}, err
	}
	var root struct {
		Model     string              `json:"model"`
		Providers map[string]Provider `json:"provider"`
	}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return Config{}, err
		}
		data, err = hujson.Standardize(data)
		if err != nil {
			return Config{}, fmt.Errorf("parse %s: %w", path, err)
		}
		if err := json.Unmarshal(data, &root); err != nil {
			return Config{}, fmt.Errorf("config %s: %w", path, err)
		}
	}
	cfg := Config{Providers: root.Providers}
	if selection == "" {
		selection = root.Model
	}
	if strings.HasPrefix(selection, "github-copilot/") {
		cfg = cfg.WithCopilot()
	}
	if provider, ok := cfg.Providers["github-copilot"]; ok && len(provider.Models) == 0 {
		provider.Models = map[string]Model{"gpt-4.1": {Name: "GPT-4.1"}, "gpt-5-mini": {Name: "GPT-5 mini"}}
		cfg.Providers["github-copilot"] = provider
	}
	if len(cfg.Providers) != 0 {
		for id, provider := range cfg.Providers {
			if strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
				return Config{}, fmt.Errorf("provider ID must be nonempty and contain no slash")
			}
			for model := range provider.Models {
				if strings.TrimSpace(model) == "" {
					return Config{}, fmt.Errorf("provider %s: model ID is empty", id)
				}
			}
		}
		if selection == "" {
			models := cfg.ModelChoices()
			if len(models) != 1 {
				return Config{}, fmt.Errorf("set model to provider/model in the config or use -model provider/model")
			}
			selection = models[0]
		}
		return cfg.SelectModel(selection)
	}
	// Preserve the original environment-only configuration and full endpoint URL.
	selection = legacySelection
	cfg.APIKey, cfg.Model, cfg.BaseURL = os.Getenv("OPENAI_API_KEY"), os.Getenv("OPENAI_MODEL"), os.Getenv("OPENAI_BASE_URL")
	if cfg.APIKey == "" {
		return Config{}, ErrMissingAPIKey
	}
	if selection != "" {
		cfg.Model = selection
	}
	if cfg.Model == "" {
		cfg.Model = "gpt-4o-mini"
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.openai.com/v1/chat/completions"
	}
	return cfg, nil
}

// SelectModel resolves a selection without mutating the original configuration.
func (cfg Config) SelectModel(selection string) (Config, error) {
	if strings.HasPrefix(selection, "github-copilot/") {
		cfg = cfg.WithCopilot()
	}
	if len(cfg.Providers) == 0 {
		cfg.Model = selection
		return cfg, nil
	}
	providerID, modelID := cfg.Provider, selection
	// Split only the provider prefix; model IDs may themselves contain slashes.
	if before, after, qualified := strings.Cut(selection, "/"); qualified {
		if _, known := cfg.Providers[before]; known {
			providerID, modelID = before, after
		} else if _, local := cfg.Providers[providerID].Models[selection]; !local {
			return cfg, fmt.Errorf("unknown provider %q", before)
		}
	}
	provider, ok := cfg.Providers[providerID]
	if !ok {
		return cfg, fmt.Errorf("unknown provider; use provider/model from the provider section")
	}
	model, ok := provider.Models[modelID]
	if !ok && providerID != "github-copilot" {
		return cfg, fmt.Errorf("provider %s: unknown model %q", providerID, modelID)
	}
	if strings.TrimSpace(modelID) == "" {
		return cfg, fmt.Errorf("provider %s: model ID is empty", providerID)
	}
	// Hanoi implements the OpenAI Chat Completions protocol, not AI SDK adapters.
	if provider.NPM != "" && provider.NPM != "@ai-sdk/openai-compatible" && provider.NPM != "@ai-sdk/openai" && !(providerID == "github-copilot" && provider.NPM == "@ai-sdk/github-copilot") {
		return cfg, fmt.Errorf("provider %s: unsupported adapter; use an OpenAI-compatible provider", providerID)
	}
	baseURL, err := ExpandEnv(provider.Options.BaseURL)
	if err != nil {
		return cfg, fmt.Errorf("provider %s baseURL: %w", providerID, err)
	}
	if baseURL == "" && providerID == "openai" {
		baseURL = "https://api.openai.com/v1"
	}
	if baseURL == "" && providerID == "github-copilot" {
		baseURL = "https://api.githubcopilot.com"
	}
	endpoint, err := chatEndpoint(baseURL)
	if err != nil {
		return cfg, fmt.Errorf("provider %s: %w", providerID, err)
	}
	key, err := ExpandEnv(provider.Options.APIKey)
	if err != nil {
		return cfg, fmt.Errorf("provider %s apiKey: %w", providerID, err)
	}
	if providerID == "openai" && provider.Options.APIKey == "" {
		key = os.Getenv("OPENAI_API_KEY")
	}
	headers := make(map[string]string, len(provider.Options.Headers))
	for name, value := range provider.Options.Headers {
		expanded, err := ExpandEnv(value)
		if err != nil {
			return cfg, fmt.Errorf("provider %s headers: %w", providerID, err)
		}
		headers[name] = expanded
	}
	if model.ID != "" {
		cfg.Model = model.ID
	} else {
		cfg.Model = modelID
	}
	if providerID == "github-copilot" && copilotResponses(cfg.Model) && !strings.HasSuffix(strings.TrimRight(baseURL, "/"), "/chat/completions") {
		u, _ := url.Parse(endpoint)
		u.Path = strings.TrimSuffix(u.Path, "/chat/completions")
		if !strings.HasSuffix(u.Path, "/responses") {
			u.Path += "/responses"
		}
		endpoint = u.String()
	}
	base, _ := url.Parse(baseURL)
	explicitEndpoint := strings.HasSuffix(strings.TrimRight(base.Path, "/"), "/chat/completions") || strings.HasSuffix(strings.TrimRight(base.Path, "/"), "/responses")
	if providerID == "github-copilot" && model.Endpoint != "" && !explicitEndpoint {
		u, _ := url.Parse(endpoint)
		u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/chat/completions"), "/responses") + model.Endpoint
		endpoint = u.String()
	}
	cfg.Provider, cfg.ModelKey = providerID, modelID
	cfg.APIKey, cfg.BaseURL, cfg.Headers = key, endpoint, headers
	return cfg, nil
}

// WithCopilot adds the built-in provider without changing an existing catalog.
func (cfg Config) WithCopilot() Config {
	if _, ok := cfg.Providers["github-copilot"]; ok {
		return cfg
	}
	providers := make(map[string]Provider, len(cfg.Providers)+1)
	for id, provider := range cfg.Providers {
		providers[id] = provider
	}
	providers["github-copilot"] = Provider{Name: "GitHub Copilot", Models: map[string]Model{"gpt-4.1": {Name: "GPT-4.1"}, "gpt-5-mini": {Name: "GPT-5 mini"}}}
	cfg.Providers = providers
	return cfg
}

// copilotResponses follows Copilot's model routing when no endpoint is specified.
func copilotResponses(model string) bool {
	if strings.HasPrefix(model, "grok-") || strings.HasPrefix(model, "mai-code-") {
		return true
	}
	if !strings.HasPrefix(model, "gpt-") || strings.HasPrefix(model, "gpt-5-mini") {
		return false
	}
	major := strings.SplitN(strings.TrimPrefix(model, "gpt-"), ".", 2)[0]
	major = strings.SplitN(major, "-", 2)[0]
	n, _ := strconv.Atoi(major)
	return n >= 5
}

func chatEndpoint(baseURL string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return "", fmt.Errorf("baseURL must be an http:// or https:// URL without userinfo or fragment")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(u.Path, "/chat/completions") && !strings.HasSuffix(u.Path, "/responses") {
		u.Path += "/chat/completions"
	}
	return u.String(), nil
}

// ModelReference returns the configured provider/model alias for display.
func (cfg Config) ModelReference() string {
	if cfg.Provider != "" {
		return cfg.Provider + "/" + cfg.ModelKey
	}
	return cfg.Model
}

// SelectedModel returns metadata for the active model; legacy env-only models
// have no catalog metadata.
func (cfg Config) SelectedModel() Model {
	return cfg.Providers[cfg.Provider].Models[cfg.ModelKey]
}

// ModelChoices returns configured provider/model references in sorted order.
func (cfg Config) ModelChoices() []string {
	var choices []string
	for provider, entry := range cfg.Providers {
		for model := range entry.Models {
			choices = append(choices, provider+"/"+model)
		}
	}
	sort.Strings(choices)
	return choices
}
