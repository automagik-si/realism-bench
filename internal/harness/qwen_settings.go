package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// QwenModelProvider describes a single model provider entry in Qwen Code's settings.json.
type QwenModelProvider struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	BaseURL string `json:"baseUrl"`
	EnvKey  string `json:"envKey"`
	WireAPI string `json:"wireApi"`
}

// UnmarshalJSON accepts both camelCase (baseUrl/envKey/wireApi) and snake_case (base_url/env_key/wire_api) fields.
func (p *QwenModelProvider) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		BaseURL      string `json:"baseUrl"`
		BaseURLSnake string `json:"base_url"`
		EnvKey       string `json:"envKey"`
		EnvKeySnake  string `json:"env_key"`
		WireAPI      string `json:"wireApi"`
		WireAPISnake string `json:"wire_api"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.ID = raw.ID
	p.Name = raw.Name
	p.BaseURL = raw.BaseURL
	if strings.TrimSpace(p.BaseURL) == "" {
		p.BaseURL = raw.BaseURLSnake
	}
	p.EnvKey = raw.EnvKey
	if strings.TrimSpace(p.EnvKey) == "" {
		p.EnvKey = raw.EnvKeySnake
	}
	p.WireAPI = raw.WireAPI
	if strings.TrimSpace(p.WireAPI) == "" {
		p.WireAPI = raw.WireAPISnake
	}
	return nil
}

// QwenSettings holds the subset of Qwen Code settings.json used for model discovery,
// runtime directory resolution, and active endpoint detection.
type QwenSettings struct {
	ModelProviders   map[string][]QwenModelProvider `json:"modelProviders"`
	ProviderProtocol map[string]string              `json:"providerProtocol"`
	Model            struct {
		Name string `json:"name"`
	} `json:"model"`
	Security struct {
		Auth struct {
			SelectedType string `json:"selectedType"`
			BaseURL      string `json:"baseUrl"`
		} `json:"auth"`
	} `json:"security"`
	Advanced struct {
		RuntimeOutputDir string `json:"runtimeOutputDir"`
	} `json:"advanced"`
}

// UnmarshalJSON supports both object ("model": {"name": "..."}) and legacy string ("model": "...") forms,
// as well as providerProtocol, security.auth, and advanced.runtimeOutputDir.
func (s *QwenSettings) UnmarshalJSON(data []byte) error {
	var raw struct {
		ModelProviders   map[string][]QwenModelProvider `json:"modelProviders"`
		ProviderProtocol map[string]string              `json:"providerProtocol"`
		Model            json.RawMessage                `json:"model"`
		Security         struct {
			Auth struct {
				SelectedType string `json:"selectedType"`
				BaseURL      string `json:"baseUrl"`
				BaseURLSnake string `json:"base_url"`
			} `json:"auth"`
		} `json:"security"`
		Advanced struct {
			RuntimeOutputDir string `json:"runtimeOutputDir"`
		} `json:"advanced"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	s.ModelProviders = raw.ModelProviders
	s.ProviderProtocol = raw.ProviderProtocol
	s.Security.Auth.SelectedType = raw.Security.Auth.SelectedType
	s.Security.Auth.BaseURL = raw.Security.Auth.BaseURL
	if strings.TrimSpace(s.Security.Auth.BaseURL) == "" {
		s.Security.Auth.BaseURL = raw.Security.Auth.BaseURLSnake
	}
	s.Advanced.RuntimeOutputDir = raw.Advanced.RuntimeOutputDir
	if len(raw.Model) > 0 {
		var mObj struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(raw.Model, &mObj) == nil && mObj.Name != "" {
			s.Model.Name = mObj.Name
		} else {
			var mStr string
			if json.Unmarshal(raw.Model, &mStr) == nil && mStr != "" {
				s.Model.Name = mStr
			}
		}
	}
	return nil
}

// GlobalQwenDir returns Qwen Code's global configuration directory: QWEN_HOME if set, else ~/.qwen.
func GlobalQwenDir() string {
	if v := strings.TrimSpace(os.Getenv("QWEN_HOME")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".qwen")
}

// QwenSettingsPath returns the path to Qwen Code's settings.json: QWEN_SETTINGS_PATH if set,
// else <GlobalQwenDir()>/settings.json.
func QwenSettingsPath() string {
	if v := strings.TrimSpace(os.Getenv("QWEN_SETTINGS_PATH")); v != "" {
		return v
	}
	dir := GlobalQwenDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "settings.json")
}

// QwenRuntimeDir returns Qwen Code's runtime base directory (matching Qwen 0.29.5
// Storage.getRuntimeBaseDir()):
//  1. QWEN_RUNTIME_DIR env var
//  2. settings.advanced.runtimeOutputDir (with leading ~/ expanded to $HOME)
//  3. GlobalQwenDir() (QWEN_HOME, else ~/.qwen)
func QwenRuntimeDir() string {
	if v := strings.TrimSpace(os.Getenv("QWEN_RUNTIME_DIR")); v != "" {
		return v
	}
	if cfg, err := ReadQwenSettings(); err == nil {
		if dir := strings.TrimSpace(cfg.Advanced.RuntimeOutputDir); dir != "" {
			return expandLeadingTilde(dir)
		}
	}
	return GlobalQwenDir()
}

func expandLeadingTilde(p string) string {
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return home
		}
		return p
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// ReadQwenSettings reads and parses Qwen Code's JSONC settings file from QwenSettingsPath(),
// tolerating UTF-8 BOM, // and /* */ comments, and trailing commas.
func ReadQwenSettings() (QwenSettings, error) {
	settingsPath := QwenSettingsPath()
	if settingsPath == "" {
		return QwenSettings{}, os.ErrNotExist
	}
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		return QwenSettings{}, err
	}
	cleaned := sanitizeJSONC(raw)
	var cfg QwenSettings
	if err := json.Unmarshal(cleaned, &cfg); err != nil {
		return QwenSettings{}, err
	}
	return cfg, nil
}

func isKnownQwenProtocol(p string) bool {
	switch p {
	case "openai", "openai-responses", "anthropic", "gemini", "vertex-ai", "qwen-oauth", "qwen-subscription":
		return true
	default:
		return false
	}
}

func resolveProviderProtocol(providerID string, providerProtocol map[string]string) string {
	if isKnownQwenProtocol(providerID) {
		return providerID
	}
	if mapped, ok := providerProtocol[providerID]; ok {
		mapped = strings.TrimSpace(mapped)
		if !isKnownQwenProtocol(mapped) {
			return ""
		}
		// Qwen ignores custom providerProtocol mappings to qwen-oauth.
		if mapped == "qwen-oauth" {
			return ""
		}
		return mapped
	}
	return ""
}

func tryResolveModelProtocol(providerID string, model QwenModelProvider, providerProtocol map[string]string) string {
	base := resolveProviderProtocol(providerID, providerProtocol)
	if base == "openai" && strings.TrimSpace(model.WireAPI) == "responses" {
		return "openai-responses"
	}
	return base
}

// CollectQwenProviderModels returns all models in settings.ModelProviders whose resolved protocol
// equals protocol, iterating provider keys in deterministic sorted order.
func CollectQwenProviderModels(settings QwenSettings, protocol string) []QwenModelProvider {
	if len(settings.ModelProviders) == 0 {
		return nil
	}
	providerIDs := make([]string, 0, len(settings.ModelProviders))
	for pid := range settings.ModelProviders {
		providerIDs = append(providerIDs, pid)
	}
	sort.Strings(providerIDs)

	var out []QwenModelProvider
	for _, pid := range providerIDs {
		for _, m := range settings.ModelProviders[pid] {
			if tryResolveModelProtocol(pid, m, settings.ProviderProtocol) == protocol {
				out = append(out, m)
			}
		}
	}
	return out
}

func qwenAuthEnvModelVars(authType string) []string {
	switch authType {
	case "openai", "openai-responses":
		return []string{"OPENAI_MODEL", "QWEN_MODEL"}
	case "anthropic":
		return []string{"ANTHROPIC_MODEL"}
	case "gemini":
		return []string{"GEMINI_MODEL"}
	case "vertex-ai":
		return []string{"GOOGLE_MODEL"}
	default:
		return nil
	}
}

func qwenAuthEnvBaseURLVar(authType string) string {
	switch authType {
	case "openai", "openai-responses":
		return "OPENAI_BASE_URL"
	case "anthropic":
		return "ANTHROPIC_BASE_URL"
	default:
		return ""
	}
}

// ResolveQwenActiveEndpoint resolves Qwen Code's active authType, modelID, and API baseURL
// matching Qwen 0.29.5 resolveModelConfig + AUTH_ENV_MAPPINGS precedence:
//   - authType: QWEN_AUTH_TYPE, else "openai".
//   - qwen-oauth / qwen-subscription: fixed remote endpoint.
//   - modelID: requestedModel (CLI --model) -> auth-specific env var -> settings.model.name.
//   - provider lookup: exact case-sensitive entry.ID == modelID across CollectQwenProviderModels(settings, authType).
//   - baseURL: matched provider baseUrl -> auth-specific env baseUrl -> settings.security.auth.baseUrl.
func ResolveQwenActiveEndpoint(requestedModel string, settings QwenSettings) (authType, modelID, baseURL string, hasBaseURL bool) {
	authType = strings.TrimSpace(os.Getenv("QWEN_AUTH_TYPE"))
	if authType == "" {
		authType = "openai"
	}
	reqModel := strings.TrimSpace(requestedModel)
	if authType == "qwen-subscription" || authType == "qwen-oauth" {
		return authType, reqModel, "https://qwen.aliyun.com", true
	}

	modelID = reqModel
	if modelID == "" {
		for _, envKey := range qwenAuthEnvModelVars(authType) {
			if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
				modelID = v
				break
			}
		}
	}
	if modelID == "" {
		modelID = strings.TrimSpace(settings.Model.Name)
	}

	if modelID != "" {
		for _, entry := range CollectQwenProviderModels(settings, authType) {
			if entry.ID == modelID {
				if u := strings.TrimSpace(entry.BaseURL); u != "" {
					return authType, modelID, u, true
				}
				break
			}
		}
	}

	if baseEnv := qwenAuthEnvBaseURLVar(authType); baseEnv != "" {
		if u := strings.TrimSpace(os.Getenv(baseEnv)); u != "" {
			return authType, modelID, u, true
		}
	}

	if u := strings.TrimSpace(settings.Security.Auth.BaseURL); u != "" {
		return authType, modelID, u, true
	}
	return authType, modelID, "", false
}

// sanitizeJSONC strips a leading UTF-8 BOM, single-line // and block /* */ comments outside JSON
// string literals, and trailing commas before } or ] outside JSON string literals.
func sanitizeJSONC(raw []byte) []byte {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})

	// Pass 1: strip // and /* */ comments outside JSON strings.
	noComments := make([]byte, 0, len(raw))
	inString := false
	escaped := false
	for i := 0; i < len(raw); {
		c := raw[i]
		if inString {
			noComments = append(noComments, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			i++
			continue
		}
		if c == '"' {
			inString = true
			noComments = append(noComments, c)
			i++
			continue
		}
		if c == '/' && i+1 < len(raw) {
			if raw[i+1] == '/' {
				i += 2
				for i < len(raw) && raw[i] != '\n' {
					i++
				}
				continue
			}
			if raw[i+1] == '*' {
				i += 2
				for i+1 < len(raw) && !(raw[i] == '*' && raw[i+1] == '/') {
					i++
				}
				if i+1 < len(raw) {
					i += 2
				} else {
					i = len(raw)
				}
				noComments = append(noComments, ' ')
				continue
			}
		}
		noComments = append(noComments, c)
		i++
	}

	// Pass 2: strip trailing commas before } or ] outside JSON strings.
	out := make([]byte, 0, len(noComments))
	inString = false
	escaped = false
	for i := 0; i < len(noComments); i++ {
		c := noComments[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(noComments) && (noComments[j] == ' ' || noComments[j] == '\t' || noComments[j] == '\r' || noComments[j] == '\n') {
				j++
			}
			if j < len(noComments) && (noComments[j] == '}' || noComments[j] == ']') {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}
