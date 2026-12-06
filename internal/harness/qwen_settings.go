package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"automagik.si/lmark/internal/tasks"
)

const maxQwenSettingsFileBytes = 4 << 20 // 4 MiB cap for Qwen settings.json reads

var qwenEnvVarPattern = regexp.MustCompile(`\$(?:(\w+)|\{([^}]+)\})`)

// OptionalNullableString distinguishes an omitted JSON property (Set=false),
// an explicit JSON null (Set=true, Null=true), and an explicit JSON string (Set=true, Null=false).
type OptionalNullableString struct {
	Set   bool
	Null  bool
	Value string
}

// UnmarshalJSON records presence, explicit null, or string value.
func (o *OptionalNullableString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	o.Set = true
	if bytes.Equal(trimmed, []byte("null")) {
		o.Null = true
		o.Value = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return err
	}
	o.Null = false
	o.Value = s
	return nil
}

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

// NamedQwenProvider pairs a provider key from settings.modelProviders with its models
// while preserving exact JSON declaration order.
type NamedQwenProvider struct {
	ProviderID string
	Models     []QwenModelProvider
}

// OrderedQwenModelProviders preserves the exact JSON object declaration order of settings.modelProviders.
type OrderedQwenModelProviders []NamedQwenProvider

// parseJSArrayIndex reports whether key is a canonical ECMA-262 array index
// (non-negative decimal integer < 2^32 - 1 with no leading zeros).
func parseJSArrayIndex(key string) (uint32, bool) {
	if len(key) == 0 {
		return 0, false
	}
	if key == "0" {
		return 0, true
	}
	if key[0] < '1' || key[0] > '9' {
		return 0, false
	}
	for i := 1; i < len(key); i++ {
		if key[i] < '0' || key[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(key, 10, 32)
	if err != nil || v == math.MaxUint32 {
		return 0, false
	}
	return uint32(v), true
}

// UnmarshalJSON reads settings.modelProviders token-by-token and orders keys matching
// JavaScript Object.entries (ECMA-262 OrdinaryOwnPropertyKeys): array-index keys first in
// ascending uint32 order, followed by non-index string keys in exact JSON insertion order.
func (o *OrderedQwenModelProviders) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*o = nil
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return fmt.Errorf("modelProviders must be a JSON object")
	}
	var out OrderedQwenModelProviders
	idxByKey := map[string]int{}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := keyTok.(string)
		if !ok {
			return fmt.Errorf("expected string key in modelProviders")
		}
		var models []QwenModelProvider
		if err := dec.Decode(&models); err != nil {
			return err
		}
		if idx, exists := idxByKey[key]; exists {
			out[idx].Models = models
		} else {
			idxByKey[key] = len(out)
			out = append(out, NamedQwenProvider{
				ProviderID: key,
				Models:     models,
			})
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	type indexedProvider struct {
		idx   uint32
		entry NamedQwenProvider
	}
	var arrayIdx []indexedProvider
	var nonIdx OrderedQwenModelProviders
	for _, entry := range out {
		if n, isIdx := parseJSArrayIndex(entry.ProviderID); isIdx {
			arrayIdx = append(arrayIdx, indexedProvider{idx: n, entry: entry})
		} else {
			nonIdx = append(nonIdx, entry)
		}
	}
	sort.Slice(arrayIdx, func(i, j int) bool {
		return arrayIdx[i].idx < arrayIdx[j].idx
	})
	ordered := make(OrderedQwenModelProviders, 0, len(out))
	for _, item := range arrayIdx {
		ordered = append(ordered, item.entry)
	}
	ordered = append(ordered, nonIdx...)
	*o = ordered
	return nil
}

// QwenSettings holds the subset of Qwen Code settings.json used for model discovery,
// runtime directory resolution, and active endpoint detection.
type QwenSettings struct {
	ModelProviders   OrderedQwenModelProviders `json:"modelProviders"`
	ProviderProtocol map[string]string         `json:"providerProtocol"`
	Model            struct {
		Name    string                 `json:"name"`
		BaseURL OptionalNullableString `json:"baseUrl,omitempty"`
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

// UnmarshalJSON supports both object ("model": {"name": "...", "baseUrl": "..."}) and legacy string
// ("model": "...") forms, ordered modelProviders, providerProtocol, security.auth, and advanced.runtimeOutputDir.
func (s *QwenSettings) UnmarshalJSON(data []byte) error {
	var raw struct {
		ModelProviders   OrderedQwenModelProviders `json:"modelProviders"`
		ProviderProtocol map[string]string         `json:"providerProtocol"`
		Model            json.RawMessage           `json:"model"`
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
			Name         string                 `json:"name"`
			BaseURL      OptionalNullableString `json:"baseUrl"`
			BaseURLSnake OptionalNullableString `json:"base_url"`
		}
		if json.Unmarshal(raw.Model, &mObj) == nil {
			s.Model.Name = mObj.Name
			if mObj.BaseURL.Set {
				s.Model.BaseURL = mObj.BaseURL
			} else if mObj.BaseURLSnake.Set {
				s.Model.BaseURL = mObj.BaseURLSnake
			}
		} else {
			var mStr string
			if json.Unmarshal(raw.Model, &mStr) == nil && mStr != "" {
				s.Model.Name = mStr
			}
		}
	}
	return nil
}

// resolveQwenPath matches Qwen 0.29.5 Storage.resolvePath(dir, cwd):
// expands leading "~", "~/", or "~\" against os.UserHomeDir() (splitting nested "/" and "\"
// separators), and resolves relative paths against cwd (or process cwd when cwd is empty).
func resolveQwenPath(dir, cwd string) string {
	p := strings.TrimSpace(dir)
	if p == "" {
		return ""
	}
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			p = home
		}
	} else if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			parts := strings.FieldsFunc(p[2:], func(r rune) bool { return r == '/' || r == '\\' })
			p = filepath.Join(append([]string{home}, parts...)...)
		}
	}
	if !filepath.IsAbs(p) {
		if c := strings.TrimSpace(cwd); c != "" {
			return filepath.Clean(filepath.Join(c, p))
		}
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
	}
	return filepath.Clean(p)
}

// GlobalQwenDir returns Qwen Code's global configuration directory: QWEN_HOME if set, else ~/.qwen.
func GlobalQwenDir() string {
	return GlobalQwenDirWithCWD("")
}

// GlobalQwenDirWithCWD resolves QWEN_HOME (expanding ~ and resolving relative paths against cwd),
// falling back to ~/.qwen.
func GlobalQwenDirWithCWD(cwd string) string {
	if v := strings.TrimSpace(os.Getenv("QWEN_HOME")); v != "" {
		return resolveQwenPath(v, cwd)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".qwen")
}

// QwenSettingsPath returns Qwen Code's settings.json path: <GlobalQwenDir()>/settings.json.
func QwenSettingsPath() string {
	return QwenSettingsPathWithCWD("")
}

// QwenSettingsPathWithCWD returns Qwen Code's settings.json path relative to cwd:
// <GlobalQwenDirWithCWD(cwd)>/settings.json.
func QwenSettingsPathWithCWD(cwd string) string {
	dir := GlobalQwenDirWithCWD(cwd)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "settings.json")
}

// QwenRuntimeDir returns Qwen Code's runtime base directory using the current working directory.
func QwenRuntimeDir() string {
	return QwenRuntimeDirWithCWD("")
}

// QwenRuntimeDirWithCWD returns Qwen Code's runtime base directory (matching Qwen 0.29.5
// Storage.getRuntimeBaseDir() + Storage.resolvePath(dir, cwd)):
//  1. QWEN_RUNTIME_DIR env var (with ~ expansion and relative resolution against cwd)
//  2. settings.advanced.runtimeOutputDir (with ~ expansion and relative resolution against cwd)
//  3. GlobalQwenDirWithCWD(cwd) (QWEN_HOME resolved against cwd, else ~/.qwen)
func QwenRuntimeDirWithCWD(cwd string) string {
	if v := strings.TrimSpace(os.Getenv("QWEN_RUNTIME_DIR")); v != "" {
		return resolveQwenPath(v, cwd)
	}
	if cfg, err := ReadQwenSettingsWithCWD(cwd); err == nil {
		if dir := strings.TrimSpace(cfg.Advanced.RuntimeOutputDir); dir != "" {
			return resolveQwenPath(dir, cwd)
		}
	}
	return GlobalQwenDirWithCWD(cwd)
}

// ReadQwenSettings reads and parses Qwen Code's JSONC settings file from QwenSettingsPath().
func ReadQwenSettings() (QwenSettings, error) {
	return ReadQwenSettingsWithCWD("")
}

// resolveQwenEnvVars interpolates $VAR and ${VAR} references in a Qwen settings string
// matching Qwen 0.29.5 resolveEnvVarsInString, skipping SESSION_ID / QWEN_CODE_SESSION_ID
// and preserving unset placeholders verbatim.
func resolveQwenEnvVars(s string) string {
	if !strings.Contains(s, "$") {
		return s
	}
	return qwenEnvVarPattern.ReplaceAllStringFunc(s, func(match string) string {
		sub := qwenEnvVarPattern.FindStringSubmatch(match)
		varName := sub[1]
		if varName == "" {
			varName = sub[2]
		}
		upper := strings.ToUpper(varName)
		if upper == "SESSION_ID" || upper == "QWEN_CODE_SESSION_ID" {
			return match
		}
		if val, ok := os.LookupEnv(varName); ok {
			return val
		}
		return match
	})
}

func applyQwenEnvVars(cfg *QwenSettings) {
	cfg.Model.Name = resolveQwenEnvVars(cfg.Model.Name)
	if cfg.Model.BaseURL.Set && !cfg.Model.BaseURL.Null {
		cfg.Model.BaseURL.Value = resolveQwenEnvVars(cfg.Model.BaseURL.Value)
	}
	cfg.Security.Auth.SelectedType = resolveQwenEnvVars(cfg.Security.Auth.SelectedType)
	cfg.Security.Auth.BaseURL = resolveQwenEnvVars(cfg.Security.Auth.BaseURL)
	cfg.Advanced.RuntimeOutputDir = resolveQwenEnvVars(cfg.Advanced.RuntimeOutputDir)
	for k, v := range cfg.ProviderProtocol {
		cfg.ProviderProtocol[k] = resolveQwenEnvVars(v)
	}
	for i := range cfg.ModelProviders {
		for j := range cfg.ModelProviders[i].Models {
			m := &cfg.ModelProviders[i].Models[j]
			m.ID = resolveQwenEnvVars(m.ID)
			m.Name = resolveQwenEnvVars(m.Name)
			m.BaseURL = resolveQwenEnvVars(m.BaseURL)
			m.EnvKey = resolveQwenEnvVars(m.EnvKey)
			m.WireAPI = resolveQwenEnvVars(m.WireAPI)
		}
	}
}

// ReadQwenSettingsWithCWD reads and parses Qwen Code's JSONC settings file from
// QwenSettingsPathWithCWD(cwd) using a bounded nonblocking regular-file read, tolerating
// UTF-8 BOM, // and /* */ comments, trailing commas, and $VAR/${VAR} env interpolation.
func ReadQwenSettingsWithCWD(cwd string) (QwenSettings, error) {
	dir := GlobalQwenDirWithCWD(cwd)
	if dir == "" {
		return QwenSettings{}, os.ErrNotExist
	}
	raw, err := tasks.ReadBoundedRegularFileInDir(dir, "settings.json", maxQwenSettingsFileBytes)
	if err != nil {
		return QwenSettings{}, err
	}
	cleaned := sanitizeJSONC(raw)
	var cfg QwenSettings
	if err := json.Unmarshal(cleaned, &cfg); err != nil {
		return QwenSettings{}, err
	}
	applyQwenEnvVars(&cfg)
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

// resolveProviderProtocol checks explicit providerProtocol[providerID] FIRST; only if providerID
// is not an explicit key in providerProtocol does it check whether providerID itself is a built-in auth type.
func resolveProviderProtocol(providerID string, providerProtocol map[string]string) string {
	if mapped, ok := providerProtocol[providerID]; ok {
		mapped = strings.TrimSpace(mapped)
		if !isKnownQwenProtocol(mapped) {
			return ""
		}
		// Qwen ignores custom providerProtocol mappings to qwen-oauth when providerID != "qwen-oauth".
		if mapped == "qwen-oauth" && providerID != "qwen-oauth" {
			return ""
		}
		return mapped
	}
	if isKnownQwenProtocol(providerID) {
		return providerID
	}
	return ""
}

func tryResolveModelProtocol(providerID string, model QwenModelProvider, providerProtocol map[string]string) string {
	base := resolveProviderProtocol(providerID, providerProtocol)
	wire := strings.TrimSpace(model.WireAPI)
	if base == "openai" && wire == "responses" {
		return "openai-responses"
	}
	if base == "openai-responses" && wire == "chat-completions" {
		return "openai"
	}
	return base
}

// CollectQwenProviderModels returns all models in settings.ModelProviders whose resolved protocol
// equals protocol, preserving exact JSON declaration order.
func CollectQwenProviderModels(settings QwenSettings, protocol string) []QwenModelProvider {
	if len(settings.ModelProviders) == 0 {
		return nil
	}
	var out []QwenModelProvider
	for _, named := range settings.ModelProviders {
		for _, m := range named.Models {
			if tryResolveModelProtocol(named.ProviderID, m, settings.ProviderProtocol) == protocol {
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

// stripRuntimeSnapshotPrefix strips repeated "$runtime|<...>\|" prefixes used by Qwen Code
// runtime model snapshots.
func stripRuntimeSnapshotPrefix(name string) string {
	s := strings.TrimSpace(name)
	const prefix = "$runtime|"
	for strings.HasPrefix(s, prefix) {
		rest := s[len(prefix):]
		sep := strings.IndexByte(rest, '|')
		if sep < 0 {
			break
		}
		s = rest[sep+1:]
	}
	return strings.TrimSpace(s)
}

func resolveModelSelectionAuthType(selectedAuthType, resolvedModel string, resolvedFromSettings bool, settings QwenSettings) string {
	if resolvedModel == "" || (selectedAuthType != "openai" && selectedAuthType != "openai-responses") {
		return selectedAuthType
	}
	type candidate struct {
		model    QwenModelProvider
		authType string
	}
	var candidates []candidate
	for _, named := range settings.ModelProviders {
		providerProto := resolveProviderProtocol(named.ProviderID, settings.ProviderProtocol)
		for _, m := range named.Models {
			if m.ID != resolvedModel {
				continue
			}
			protocol := tryResolveModelProtocol(named.ProviderID, m, settings.ProviderProtocol)
			if protocol == selectedAuthType ||
				((strings.TrimSpace(m.WireAPI) != "" || providerProto == "openai-responses") &&
					(protocol == "openai" || protocol == "openai-responses")) {
				candidates = append(candidates, candidate{model: m, authType: protocol})
			}
		}
	}
	if len(candidates) == 0 {
		return selectedAuthType
	}
	preferred := func(entries []candidate) candidate {
		for _, e := range entries {
			if e.authType == selectedAuthType {
				return e
			}
		}
		return entries[0]
	}
	if resolvedFromSettings && settings.Model.BaseURL.Set {
		wantEmpty := settings.Model.BaseURL.Null || settings.Model.BaseURL.Value == ""
		var exact []candidate
		for _, c := range candidates {
			if (c.model.BaseURL == "") == wantEmpty && c.model.BaseURL == settings.Model.BaseURL.Value {
				exact = append(exact, c)
			}
		}
		if len(exact) > 0 {
			return preferred(exact).authType
		}
	}
	return preferred(candidates).authType
}

// ResolveQwenActiveEndpointWithCWD reads Qwen settings relative to cwd and resolves the active endpoint.
func ResolveQwenActiveEndpointWithCWD(requestedModel, cwd string) (authType, modelID, baseURL string, hasBaseURL bool) {
	settings, _ := ReadQwenSettingsWithCWD(cwd)
	return ResolveQwenActiveEndpoint(requestedModel, settings)
}

// ResolveQwenActiveEndpoint resolves Qwen Code's active authType, modelID, and API baseURL
// matching Qwen 0.29.5 resolveCliGenerationConfig:
//   - selectedAuthType: QWEN_AUTH_TYPE, else "openai".
//   - qwen-oauth / qwen-subscription: fixed remote endpoint.
//   - modelID: requestedModel (CLI --model) -> stripRuntimeSnapshotPrefix(settings.model.name) -> auth-specific env vars.
//   - authType: resolveModelSelectionAuthType switches between openai and openai-responses when needed.
//   - provider lookup: exact case-sensitive entry.ID == modelID in JSON declaration order,
//     disambiguating duplicates by saved settings.model.baseUrl when model came from settings.
//   - baseURL: matched provider baseUrl -> auth-specific env baseUrl -> settings.security.auth.baseUrl.
func ResolveQwenActiveEndpoint(requestedModel string, settings QwenSettings) (authType, modelID, baseURL string, hasBaseURL bool) {
	selectedAuthType := strings.TrimSpace(os.Getenv("QWEN_AUTH_TYPE"))
	if selectedAuthType == "" {
		selectedAuthType = "openai"
	}
	reqModel := strings.TrimSpace(requestedModel)
	if selectedAuthType == "qwen-subscription" || selectedAuthType == "qwen-oauth" {
		return selectedAuthType, reqModel, "https://qwen.aliyun.com", true
	}

	resolvedFromSettings := false
	modelID = reqModel
	if modelID == "" {
		if saved := stripRuntimeSnapshotPrefix(settings.Model.Name); saved != "" {
			modelID = saved
			resolvedFromSettings = true
		}
	}
	if modelID == "" {
		for _, envKey := range qwenAuthEnvModelVars(selectedAuthType) {
			if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
				modelID = v
				break
			}
		}
	}

	authType = resolveModelSelectionAuthType(selectedAuthType, modelID, resolvedFromSettings, settings)

	if modelID != "" {
		providers := CollectQwenProviderModels(settings, authType)
		var matched *QwenModelProvider
		if resolvedFromSettings && settings.Model.BaseURL.Set && authType != "qwen-subscription" {
			if !settings.Model.BaseURL.Null && settings.Model.BaseURL.Value != "" {
				for i := range providers {
					if providers[i].ID == modelID && providers[i].BaseURL == settings.Model.BaseURL.Value {
						matched = &providers[i]
						break
					}
				}
			} else {
				for i := range providers {
					if providers[i].ID == modelID && providers[i].BaseURL == "" {
						matched = &providers[i]
						break
					}
				}
			}
		}
		if matched == nil {
			for i := range providers {
				if providers[i].ID == modelID {
					matched = &providers[i]
					break
				}
			}
		}
		if matched != nil {
			if u := strings.TrimSpace(matched.BaseURL); u != "" {
				return authType, modelID, u, true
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
