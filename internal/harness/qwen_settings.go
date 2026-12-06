package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// QwenModelProvider describes a single model provider entry in Qwen Code's settings.json.
type QwenModelProvider struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	BaseURL string `json:"baseUrl"`
	EnvKey  string `json:"envKey"`
}

// UnmarshalJSON accepts both camelCase (baseUrl/envKey) and snake_case (base_url/env_key) fields.
func (p *QwenModelProvider) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		BaseURL      string `json:"baseUrl"`
		BaseURLSnake string `json:"base_url"`
		EnvKey       string `json:"envKey"`
		EnvKeySnake  string `json:"env_key"`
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
	return nil
}

// QwenSettings holds the subset of Qwen Code settings.json used for model discovery and endpoint detection.
type QwenSettings struct {
	ModelProviders map[string][]QwenModelProvider `json:"modelProviders"`
	Model          struct {
		Name string `json:"name"`
	} `json:"model"`
}

// UnmarshalJSON supports both object ("model": {"name": "..."}) and legacy string ("model": "...") forms.
func (s *QwenSettings) UnmarshalJSON(data []byte) error {
	var raw struct {
		ModelProviders map[string][]QwenModelProvider `json:"modelProviders"`
		Model          json.RawMessage                `json:"model"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	s.ModelProviders = raw.ModelProviders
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

// ReadQwenSettings reads and parses Qwen Code's JSONC settings file from QWEN_SETTINGS_PATH
// (if set) or ~/.qwen/settings.json, tolerating UTF-8 BOM, // and /* */ comments, and trailing commas.
func ReadQwenSettings() (QwenSettings, error) {
	settingsPath := strings.TrimSpace(os.Getenv("QWEN_SETTINGS_PATH"))
	if settingsPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return QwenSettings{}, err
		}
		settingsPath = filepath.Join(home, ".qwen", "settings.json")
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
