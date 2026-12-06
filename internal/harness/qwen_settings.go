package harness

import (
	"bytes"
	"encoding/json"
	"errors"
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

const (
	maxQwenSettingsFileBytes = 4 << 20 // 4 MiB cap for Qwen settings.json and trustedFolders.json reads
	maxQwenEnvFileBytes      = 1 << 20 // 1 MiB cap for Qwen home .env fallback reads
)

var (
	qwenEnvVarPattern = regexp.MustCompile(`\$(?:(\w+)|\{([^}]+)\})`)
	// Protected environment variables that Qwen 0.29.5 never interpolates from settings.json.
	qwenProtectedEnvVars = map[string]bool{
		"SESSION_ID":                          true,
		"QWEN_CODE_SESSION_ID":                true,
		"QWEN_SERVER_TOKEN":                   true,
		"QWEN_DAEMON_TOKEN":                   true,
		"QWEN_CODE_EXTERNAL_TOOL_GUARD_TOKEN": true,
		"QWEN_MANAGED_RUNTIME_BROKER_TOKEN":   true,
		"QWEN_CODE_PRIVATE_ACP_CAPABILITY":    true,
	}
)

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

// orderQwenModelProviders orders providers matching JavaScript Object.entries (ECMA-262
// OrdinaryOwnPropertyKeys): array-index keys first in ascending uint32 order, followed by
// non-index string keys in insertion order.
func orderQwenModelProviders(in OrderedQwenModelProviders) OrderedQwenModelProviders {
	if len(in) == 0 {
		return nil
	}
	type indexedProvider struct {
		idx   uint32
		entry NamedQwenProvider
	}
	var arrayIdx []indexedProvider
	var nonIdx OrderedQwenModelProviders
	for _, entry := range in {
		if n, isIdx := parseJSArrayIndex(entry.ProviderID); isIdx {
			arrayIdx = append(arrayIdx, indexedProvider{idx: n, entry: entry})
		} else {
			nonIdx = append(nonIdx, entry)
		}
	}
	sort.Slice(arrayIdx, func(i, j int) bool {
		return arrayIdx[i].idx < arrayIdx[j].idx
	})
	ordered := make(OrderedQwenModelProviders, 0, len(in))
	for _, item := range arrayIdx {
		ordered = append(ordered, item.entry)
	}
	ordered = append(ordered, nonIdx...)
	return ordered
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
	*o = orderQwenModelProviders(out)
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
		FolderTrust struct {
			Enabled bool `json:"enabled"`
		} `json:"folderTrust"`
	} `json:"security"`
	Advanced struct {
		RuntimeOutputDir string `json:"runtimeOutputDir"`
	} `json:"advanced"`
}

// UnmarshalJSON supports both object ("model": {"name": "...", "baseUrl": "..."}) and legacy string
// ("model": "...") forms, ordered modelProviders, providerProtocol, security.auth,
// security.folderTrust, and advanced.runtimeOutputDir.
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
			FolderTrust struct {
				Enabled bool `json:"enabled"`
			} `json:"folderTrust"`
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
	s.Security.FolderTrust.Enabled = raw.Security.FolderTrust.Enabled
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

// QwenRuntimeDirFromSettings resolves Qwen Code's runtime base directory from an already-loaded
// QwenSettings snapshot without re-reading settings.json from disk.
func QwenRuntimeDirFromSettings(cfg QwenSettings, cwd string) string {
	if v := strings.TrimSpace(os.Getenv("QWEN_RUNTIME_DIR")); v != "" {
		return resolveQwenPath(v, cwd)
	}
	if dir := strings.TrimSpace(cfg.Advanced.RuntimeOutputDir); dir != "" {
		return resolveQwenPath(dir, cwd)
	}
	return GlobalQwenDirWithCWD(cwd)
}

// QwenRuntimeDirWithCWD returns Qwen Code's runtime base directory (matching Qwen 0.29.5
// Storage.getRuntimeBaseDir() + Storage.resolvePath(dir, cwd)):
//  1. QWEN_RUNTIME_DIR env var (with ~ expansion and relative resolution against cwd)
//  2. effective settings.advanced.runtimeOutputDir (with ~ expansion and relative resolution against cwd)
//  3. GlobalQwenDirWithCWD(cwd) (QWEN_HOME resolved against cwd, else ~/.qwen)
func QwenRuntimeDirWithCWD(cwd string) string {
	if v := strings.TrimSpace(os.Getenv("QWEN_RUNTIME_DIR")); v != "" {
		return resolveQwenPath(v, cwd)
	}
	if cfg, err := LoadEffectiveQwenSettings(cwd); err == nil {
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

// parseQwenDotEnv parses a .env file's KEY=VALUE entries, ignoring blank and '#' comment lines,
// stripping optional leading "export ", handling single/double-quoted values and unquoted inline
// '#' comments. Later lines in the same file override earlier lines.
func parseQwenDotEnv(raw []byte) map[string]string {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	out := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") || strings.HasPrefix(line, "export\t") {
			line = strings.TrimSpace(line[len("export"):])
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if key == "" {
			continue
		}
		valRaw := strings.TrimSpace(line[eq+1:])
		var val string
		if len(valRaw) > 0 && valRaw[0] == '"' {
			var b strings.Builder
			escaped := false
			for i := 1; i < len(valRaw); i++ {
				ch := valRaw[i]
				if escaped {
					switch ch {
					case 'n':
						b.WriteByte('\n')
					case 'r':
						b.WriteByte('\r')
					case 't':
						b.WriteByte('\t')
					case '"', '\\':
						b.WriteByte(ch)
					default:
						b.WriteByte('\\')
						b.WriteByte(ch)
					}
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
				if ch == '"' {
					break
				}
				b.WriteByte(ch)
			}
			val = b.String()
		} else if len(valRaw) > 0 && valRaw[0] == '\'' {
			rest := valRaw[1:]
			if end := strings.IndexByte(rest, '\''); end >= 0 {
				val = rest[:end]
			} else {
				val = rest
			}
		} else {
			if hash := strings.IndexByte(valRaw, '#'); hash >= 0 {
				valRaw = valRaw[:hash]
			}
			val = strings.TrimSpace(valRaw)
		}
		out[key] = val
	}
	return out
}

// loadQwenHomeEnvFallback reads fallback environment variables matching Qwen 0.29.5
// getHomeEnvFallbackVars:
//  1. <globalQwenDir>/.env
//  2. Only when QWEN_HOME is unset/empty: <dirname(globalQwenDir)>/.env (~/.env)
//
// First candidate wins for duplicate keys, and keys already set in the process environment
// are never overridden.
func loadQwenHomeEnvFallback(globalQwenDir string) map[string]string {
	if strings.TrimSpace(globalQwenDir) == "" {
		return nil
	}
	dirs := []string{globalQwenDir}
	if strings.TrimSpace(os.Getenv("QWEN_HOME")) == "" {
		if parent := filepath.Dir(globalQwenDir); parent != "" && parent != globalQwenDir {
			dirs = append(dirs, parent)
		}
	}
	out := map[string]string{}
	for _, dir := range dirs {
		raw, err := tasks.ReadBoundedRegularFileInDir(dir, ".env", maxQwenEnvFileBytes)
		if err != nil {
			continue
		}
		for k, v := range parseQwenDotEnv(raw) {
			if _, exists := out[k]; exists {
				continue
			}
			if _, inProc := os.LookupEnv(k); inProc {
				continue
			}
			out[k] = v
		}
	}
	return out
}

// resolveQwenEnvVars interpolates $VAR and ${VAR} references in a Qwen settings string
// matching Qwen 0.29.5 resolveEnvVarsInString, skipping protected session/broker/daemon tokens,
// checking process env first then homeEnv fallback, and preserving unset placeholders verbatim.
func resolveQwenEnvVars(s string, homeEnv map[string]string) string {
	if !strings.Contains(s, "$") {
		return s
	}
	return qwenEnvVarPattern.ReplaceAllStringFunc(s, func(match string) string {
		sub := qwenEnvVarPattern.FindStringSubmatch(match)
		varName := sub[1]
		if varName == "" {
			varName = sub[2]
		}
		if qwenProtectedEnvVars[strings.ToUpper(varName)] {
			return match
		}
		if val, ok := os.LookupEnv(varName); ok {
			return val
		}
		if val, ok := homeEnv[varName]; ok {
			return val
		}
		return match
	})
}

func applyQwenEnvVars(cfg *QwenSettings, homeEnv map[string]string) {
	cfg.Model.Name = resolveQwenEnvVars(cfg.Model.Name, homeEnv)
	if cfg.Model.BaseURL.Set && !cfg.Model.BaseURL.Null {
		cfg.Model.BaseURL.Value = resolveQwenEnvVars(cfg.Model.BaseURL.Value, homeEnv)
	}
	cfg.Security.Auth.SelectedType = resolveQwenEnvVars(cfg.Security.Auth.SelectedType, homeEnv)
	cfg.Security.Auth.BaseURL = resolveQwenEnvVars(cfg.Security.Auth.BaseURL, homeEnv)
	cfg.Advanced.RuntimeOutputDir = resolveQwenEnvVars(cfg.Advanced.RuntimeOutputDir, homeEnv)
	for k, v := range cfg.ProviderProtocol {
		cfg.ProviderProtocol[k] = resolveQwenEnvVars(v, homeEnv)
	}
	for i := range cfg.ModelProviders {
		for j := range cfg.ModelProviders[i].Models {
			m := &cfg.ModelProviders[i].Models[j]
			m.ID = resolveQwenEnvVars(m.ID, homeEnv)
			m.Name = resolveQwenEnvVars(m.Name, homeEnv)
			m.BaseURL = resolveQwenEnvVars(m.BaseURL, homeEnv)
			m.EnvKey = resolveQwenEnvVars(m.EnvKey, homeEnv)
			m.WireAPI = resolveQwenEnvVars(m.WireAPI, homeEnv)
		}
	}
}

func canonicalQwenTrustPath(p, cwd string) string {
	resolved := resolveQwenPath(p, cwd)
	if resolved == "" {
		return ""
	}
	if eval, err := filepath.EvalSymlinks(resolved); err == nil && eval != "" {
		return filepath.Clean(eval)
	}
	return filepath.Clean(resolved)
}

func pathWithinOrEqual(target, prefix string) bool {
	if target == "" || prefix == "" {
		return false
	}
	rel, err := filepath.Rel(prefix, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func isQwenWorkspaceTrusted(workspaceDir, globalDir string, userSettings QwenSettings) bool {
	if strings.TrimSpace(workspaceDir) == "" {
		return false
	}
	if !userSettings.Security.FolderTrust.Enabled {
		return true
	}
	var (
		raw []byte
		err error
	)
	if envPath := strings.TrimSpace(os.Getenv("QWEN_CODE_TRUSTED_FOLDERS_PATH")); envPath != "" {
		tfPath := resolveQwenPath(envPath, workspaceDir)
		if tfPath == "" {
			return false
		}
		raw, err = tasks.ReadBoundedRegularFileInDir(filepath.Dir(tfPath), filepath.Base(tfPath), maxQwenSettingsFileBytes)
	} else {
		if globalDir == "" {
			return false
		}
		raw, err = tasks.ReadBoundedRegularFileInDir(globalDir, "trustedFolders.json", maxQwenSettingsFileBytes)
	}
	if err != nil {
		return false
	}
	var rules map[string]string
	if err := json.Unmarshal(sanitizeJSONC(raw), &rules); err != nil {
		return false
	}
	canonWS := canonicalQwenTrustPath(workspaceDir, "")
	if canonWS == "" {
		return false
	}
	bestLen := -1
	bestMatched := false
	bestTrusted := false
	for rulePath, level := range rules {
		canonRule := canonicalQwenTrustPath(rulePath, workspaceDir)
		if canonRule == "" {
			continue
		}
		var (
			prefix  string
			trusted bool
		)
		switch strings.TrimSpace(level) {
		case "TRUST_FOLDER":
			prefix = canonRule
			trusted = true
		case "TRUST_PARENT":
			parent := filepath.Dir(canonRule)
			if eval, err := filepath.EvalSymlinks(parent); err == nil && eval != "" {
				parent = filepath.Clean(eval)
			}
			prefix = filepath.Clean(parent)
			trusted = true
		case "DO_NOT_TRUST":
			prefix = canonRule
			trusted = false
		default:
			continue
		}
		if !pathWithinOrEqual(canonWS, prefix) {
			continue
		}
		if len(prefix) > bestLen {
			bestLen = len(prefix)
			bestMatched = true
			bestTrusted = trusted
		} else if len(prefix) == bestLen {
			// DO_NOT_TRUST wins ties at identical specificity.
			if !trusted {
				bestTrusted = false
			}
		}
	}
	return bestMatched && bestTrusted
}

func mergeQwenSettings(userCfg, wsCfg QwenSettings) QwenSettings {
	merged := userCfg
	if wsCfg.Model.Name != "" {
		merged.Model.Name = wsCfg.Model.Name
	}
	if wsCfg.Model.BaseURL.Set {
		merged.Model.BaseURL = wsCfg.Model.BaseURL
	}
	if wsCfg.Security.Auth.SelectedType != "" {
		merged.Security.Auth.SelectedType = wsCfg.Security.Auth.SelectedType
	}
	if wsCfg.Security.Auth.BaseURL != "" {
		merged.Security.Auth.BaseURL = wsCfg.Security.Auth.BaseURL
	}
	if wsCfg.Advanced.RuntimeOutputDir != "" {
		merged.Advanced.RuntimeOutputDir = wsCfg.Advanced.RuntimeOutputDir
	}
	if len(userCfg.ProviderProtocol) > 0 || len(wsCfg.ProviderProtocol) > 0 {
		pp := make(map[string]string, len(userCfg.ProviderProtocol)+len(wsCfg.ProviderProtocol))
		for k, v := range userCfg.ProviderProtocol {
			pp[k] = v
		}
		for k, v := range wsCfg.ProviderProtocol {
			pp[k] = v
		}
		merged.ProviderProtocol = pp
	}
	if len(userCfg.ModelProviders) > 0 || len(wsCfg.ModelProviders) > 0 {
		combined := make(OrderedQwenModelProviders, 0, len(userCfg.ModelProviders)+len(wsCfg.ModelProviders))
		idxByKey := make(map[string]int, len(userCfg.ModelProviders)+len(wsCfg.ModelProviders))
		for _, entry := range userCfg.ModelProviders {
			idxByKey[entry.ProviderID] = len(combined)
			modelsCopy := append([]QwenModelProvider(nil), entry.Models...)
			combined = append(combined, NamedQwenProvider{
				ProviderID: entry.ProviderID,
				Models:     modelsCopy,
			})
		}
		for _, entry := range wsCfg.ModelProviders {
			modelsCopy := append([]QwenModelProvider(nil), entry.Models...)
			if idx, exists := idxByKey[entry.ProviderID]; exists {
				combined[idx].Models = modelsCopy
			} else {
				idxByKey[entry.ProviderID] = len(combined)
				combined = append(combined, NamedQwenProvider{
					ProviderID: entry.ProviderID,
					Models:     modelsCopy,
				})
			}
		}
		merged.ModelProviders = orderQwenModelProviders(combined)
	}
	return merged
}

// LoadEffectiveQwenSettings loads Qwen Code's effective settings matching Qwen 0.29.5
// readSettingsLayers + isWorkspaceTrusted + mergeSettings: reads global user settings from
// <GlobalQwenDirWithCWD(workspaceDir)>/settings.json, applies home .env fallback and process
// env interpolation, and when workspaceDir is trusted (and distinct from the home directory),
// merges <workspaceDir>/.qwen/settings.json over the user layer.
func LoadEffectiveQwenSettings(workspaceDir string) (QwenSettings, error) {
	globalDir := GlobalQwenDirWithCWD(workspaceDir)
	homeEnv := loadQwenHomeEnvFallback(globalDir)

	var userCfg QwenSettings
	hasUser := false
	if globalDir != "" {
		raw, err := tasks.ReadBoundedRegularFileInDir(globalDir, "settings.json", maxQwenSettingsFileBytes)
		if err == nil {
			if err := json.Unmarshal(sanitizeJSONC(raw), &userCfg); err != nil {
				return QwenSettings{}, err
			}
			applyQwenEnvVars(&userCfg, homeEnv)
			hasUser = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return QwenSettings{}, err
		}
	}

	effective := userCfg
	hasWS := false
	if ws := strings.TrimSpace(workspaceDir); ws != "" {
		canonWS := canonicalQwenTrustPath(ws, "")
		canonHome := ""
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			canonHome = canonicalQwenTrustPath(home, "")
		}
		canonGlobal := canonicalQwenTrustPath(globalDir, ws)
		sameAsGlobal := canonWS != "" && canonGlobal != "" && filepath.Clean(filepath.Join(canonWS, ".qwen")) == canonGlobal
		if canonWS != "" && canonWS != canonHome && !sameAsGlobal && isQwenWorkspaceTrusted(ws, globalDir, userCfg) {
			raw, err := tasks.ReadBoundedRegularFileInDir(ws, ".qwen/settings.json", maxQwenSettingsFileBytes)
			if err == nil {
				var wsCfg QwenSettings
				if err := json.Unmarshal(sanitizeJSONC(raw), &wsCfg); err != nil {
					return QwenSettings{}, err
				}
				applyQwenEnvVars(&wsCfg, homeEnv)
				effective = mergeQwenSettings(userCfg, wsCfg)
				hasWS = true
			} else if !errors.Is(err, os.ErrNotExist) {
				return QwenSettings{}, err
			}
		}
	}

	if !hasUser && !hasWS {
		return QwenSettings{}, os.ErrNotExist
	}
	return effective, nil
}

// ReadQwenSettingsWithCWD loads the effective Qwen Code JSONC settings (global user settings
// merged with trusted workspace .qwen/settings.json when cwd is provided) using bounded
// nonblocking regular-file reads, tolerating UTF-8 BOM, // and /* */ comments, trailing commas,
// and $VAR/${VAR} env interpolation.
func ReadQwenSettingsWithCWD(cwd string) (QwenSettings, error) {
	return LoadEffectiveQwenSettings(cwd)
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
	if model.WireAPI != "" && model.WireAPI != "chat-completions" && model.WireAPI != "responses" {
		return ""
	}
	base := resolveProviderProtocol(providerID, providerProtocol)
	if base == "" {
		return ""
	}
	if base == "openai" && model.WireAPI == "responses" {
		return "openai-responses"
	}
	if base == "openai-responses" && model.WireAPI == "chat-completions" {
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
			if protocol == "" {
				continue
			}
			if protocol == selectedAuthType ||
				((m.WireAPI != "" || providerProto == "openai-responses") &&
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

// ResolveQwenActiveEndpointWithCWD reads effective Qwen settings relative to cwd and resolves the active endpoint.
func ResolveQwenActiveEndpointWithCWD(requestedModel, cwd string) (authType, modelID, baseURL string, hasBaseURL bool) {
	settings, _ := LoadEffectiveQwenSettings(cwd)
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
		if resolvedFromSettings && settings.Model.BaseURL.Set && !settings.Model.BaseURL.Null && settings.Model.BaseURL.Value != "" && authType != "qwen-subscription" {
			for i := range providers {
				if providers[i].ID == modelID && providers[i].BaseURL == settings.Model.BaseURL.Value {
					matched = &providers[i]
					break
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
