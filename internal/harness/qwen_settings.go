package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode"

	"automagik.si/lmark/internal/tasks"
)

const (
	maxQwenSettingsFileBytes = 4 << 20 // 4 MiB cap for Qwen settings.json and trustedFolders.json reads
	maxQwenEnvFileBytes      = 1 << 20 // 1 MiB cap for Qwen .env reads
)

var (
	qwenEnvVarPattern = regexp.MustCompile(`\$(?:(\w+)|\{([^}]+)\})`)

	// qwenDotEnvLinePattern matches Qwen 0.29.5 bundled dotenv.parse LINE grammar
	// (single/double/backtick quotes including multiline, export prefix, '=' or ': ', and '#' comments).
	qwenDotEnvLinePattern = regexp.MustCompile(`(?m)^[ \t]*(?:export[ \t]+)?([\w.-]+)(?:[ \t]*=[ \t]*?|:[ \t]+)([ \t]*'(?:\\'|[^'])*'|[ \t]*"(?:\\"|[^"])*"|[ \t]*` + "`" + `(?:\\` + "`" + `|[^` + "`" + `])*` + "`" + `|[^#\r\n]+)?[ \t]*(?:#.*)?$`)

	// Protected environment variables that Qwen 0.29.5 never interpolates from settings.json
	// and that must never be sourced from .env files.
	qwenProtectedEnvVars = map[string]bool{
		"SESSION_ID":                          true,
		"QWEN_CODE_SESSION_ID":                true,
		"QWEN_SERVER_TOKEN":                   true,
		"QWEN_DAEMON_TOKEN":                   true,
		"QWEN_CODE_EXTERNAL_TOOL_GUARD_TOKEN": true,
		"QWEN_MANAGED_RUNTIME_BROKER_TOKEN":   true,
		"QWEN_CODE_PRIVATE_ACP_CAPABILITY":    true,
	}

	// Qwen 0.29.5 HOME_ENV_BOOTSTRAP_KEYS resolved in preResolveHomeEnvOverrides.
	qwenHomeEnvBootstrapKeys = []string{
		"QWEN_HOME",
		"QWEN_RUNTIME_DIR",
		"QWEN_CONVERSATIONS_DIR",
		"QWEN_CODE_MCP_APPROVALS_PATH",
		"QWEN_CODE_TRUSTED_FOLDERS_PATH",
	}

	// Qwen 0.29.5 DEFAULT_EXCLUDED_ENV_VARS for non-.qwen project .env files.
	qwenDefaultExcludedEnvVars = []string{"DEBUG", "DEBUG_MODE"}

	// Qwen 0.29.5 INHERITED_LOADER_ENV_KEYS (canonicalized: lowercase, '_' -> '-').
	qwenLoaderEnvKeys = map[string]bool{
		"node-options":               true,
		"bun-options":                true,
		"npm-config-node-options":    true,
		"npm-config-userconfig":      true,
		"npm-config-globalconfig":    true,
		"npm-config-script-shell":    true,
		"npm-config-prefix":          true,
		"node-path":                  true,
		"openssl-conf":               true,
		"node-repl-external-module":  true,
		"npm-config-node-gyp":        true,
		"npm-config-init-module":     true,
		"ld-preload":                 true,
		"ld-audit":                   true,
		"dyld-insert-libraries":      true,
		"bash-env":                   true,
		"zdotdir":                    true,
	}

	// Qwen 0.29.5 PRIVATE_PROVENANCE_ENV_KEYS (lowercased).
	qwenPrivateProvenanceEnvKeys = map[string]bool{
		"qwen_code_conversations_runtime":       true,
		"qwen_code_relaunch_env_provenance":     true,
		"qwen_code_relaunch_supervised":         true,
		"npm_lifecycle_event":                   true,
		"sandbox":                               true,
		"sandbox_enforcement":                   true,
	}

	// Qwen 0.29.5 PROJECT_ENV_HARDCODED_EXCLUSIONS (lowercased): blocked in project .env and settings.env.
	qwenHardcodedProjectEnvExclusions = map[string]bool{
		"qwen_home":                                    true,
		"qwen_runtime_dir":                             true,
		"qwen_conversations_dir":                       true,
		"qwen_agent_execution_backend":                 true,
		"qwen_code_mcp_approvals_path":                 true,
		"qwen_code_hook_approvals_path":                true,
		"qwen_code_trusted_folders_path":               true,
		"qwen_code_system_settings_path":               true,
		"qwen_code_system_defaults_path":               true,
		"qwen_update_base_url":                         true,
		"qwen_code_models_dev_url":                     true,
		"qwen_code_models_dev":                         true,
		"qwen_code_models_dev_refresh":                 true,
		"qwen_code_warnings_file":                      true,
		"qwen_code_serve":                              true,
		"qwen_code_desktop":                            true,
		"qwen_code_managed_runtime":                    true,
		"qwen_code_settings_corrupted_path":            true,
		"qwen_code_settings_was_recovered":             true,
		"qwen_code_memory_project_scope":               true,
		"qwen_code_enable_workflows":                   true,
		"qwen_code_disable_workflows":                  true,
		"qwen_code_enable_lsp":                         true,
		"qwen_code_disable_lsp":                        true,
		"qwen_code_enable_unified_agent_loop":          true,
		"qwen_code_enable_event_bus_agent_loop":        true,
		"qwen_code_workflow_name_only":                 true,
		"qwen_review_prebuild":                         true,
		"qwen_review_automatic":                        true,
		"qwen_review_sandbox":                          true,
		"qwen_review_sandbox_image":                    true,
		"qwen_review_sandbox_backend":                  true,
		"qwen_review_bwrap_ro_paths":                   true,
		"qwen_review_force_hardware":                   true,
		"qwen_review_vm_kernel":                        true,
		"qwen_review_vm_rootfs":                        true,
		"qwen_review_vm_bridge_socket":                 true,
		"qwen_review_vm_pid_file":                      true,
		"qwen_review_provider_vm_driver":               true,
		"qwen_review_provider_vm_endpoint":             true,
		"qwen_review_fcsandbox_template":               true,
		"qwen_review_allow_external_content_container": true,
		"qwen_review_force_hardware_cause":             true,
		"qwen_tls_insecure":                            true,
		"node_tls_reject_unauthorized":                 true,
		"node_extra_ca_certs":                          true,
		"ssl_cert_file":                                true,
		"ssl_cert_dir":                                 true,
		"curl_ca_bundle":                               true,
		"requests_ca_bundle":                           true,
		"git_ssl_cainfo":                               true,
		"git_ssl_capath":                               true,
		"npm_config_cafile":                            true,
		"npm_config_ca":                                true,
		"npm_config_strict_ssl":                        true,
		"npm_config_strict-ssl":                        true,
		"pip_cert":                                     true,
		"curl_home":                                    true,
		"wgetrc":                                       true,
		"pip_config_file":                              true,
		"git_ssh_command":                              true,
		"git_ssh":                                      true,
		"git_exec_path":                                true,
		"git_template_dir":                             true,
		"git_askpass":                                  true,
		"git_proxy_command":                            true,
		"git_editor":                                   true,
		"git_sequence_editor":                          true,
		"git_external_diff":                            true,
		"git_config_global":                            true,
		"git_config_system":                            true,
		"xdg_config_home":                              true,
		"git_config_count":                             true,
		"git_config_parameters":                        true,
		"qwen_sandbox":                                 true,
		"qwen_sandbox_image":                           true,
		"qwen_sandbox_proxy_command":                   true,
		"qwen_sandbox_net":                             true,
		"sandbox":                                      true,
		"sandbox_enforcement":                          true,
		"xdg_cache_home":                               true,
		"tmpdir":                                       true,
		"tmp":                                          true,
		"temp":                                         true,
		"ssh_askpass":                                  true,
		"lessopen":                                     true,
		"lessclose":                                    true,
		"node_gyp_force_python":                        true,
		"npm_config_python":                            true,
		"python":                                       true,
		"pythonstartup":                                true,
		"visual":                                       true,
		"editor":                                       true,
		"npm_config_git":                               true,
		"browser":                                      true,
		"qwen_cli_entry":                               true,
		"qwen_cdp_mcp_command":                         true,
		"qwen_serve_cdp_tunnel_over_ws":                true,
		"qwen_server_token":                            true,
		"qwen_serve_new_file_mode":                     true,
		"qwen_serve_max_workspaces":                    true,
		"qwen_serve_session_attachments_root":          true,
		"qwen_session_pr_watch_events":                 true,
		"qwen_session_pr_watch_wake_dormant":           true,
		"dev":                                          true,
		"qwen_verify_assets_repo":                      true,
		"qwen_verify_assets_branch":                    true,
	}

	qwenGitConfigKeyValuePattern = regexp.MustCompile(`^git_config_(?:key|value)_\d+$`)

	qwenReloadExcludedKeys = map[string]bool{
		"ld_library_path":   true,
		"dyld_library_path": true,
		"env":               true,
		"path":              true,
		"home":              true,
	}

	// Qwen 0.29.5 WORKSPACE_RESTRICTED_ROOT_SETTINGS and WORKSPACE_RESTRICTED_SETTINGS.
	qwenWorkspaceRestrictedRootSettings = map[string]bool{
		"advisorModel":   true,
		"advisorMaxUses": true,
		"pluginConfigs":  true,
		"verifyPr":       true,
	}

	qwenWorkspaceRestrictedSettings = map[string]map[string]bool{
		"general":             {"displayLanguage": true},
		"memory":              {"mem0": true, "agentMaxTurns": true, "agentTimeoutMinutes": true},
		"model":               {"catalogRefresh": true},
		"tools":               {"executionSandbox": true, "workflowsEnabled": true, "lspEnabled": true},
		"security":            {"allowPrivateNetworkHooks": true, "folderTrust": true, "allowedInsecureVoiceBaseUrls": true},
		"goals":               {"modelProposed": true},
		"outboundCorrelation": {"allowDynamicHeaderValues": true},
		"serve":               {"tokenQr": true, "maxSessions": true, "sessionPrWatch": true},
		"ui":                  {"allowedApprovalModes": true},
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
	ID             string `json:"id"`
	Name           string `json:"name"`
	BaseURL        string `json:"baseUrl"`
	EnvKey         string `json:"envKey"`
	WireAPI        string `json:"wireApi"`
	WireAPISet     bool   `json:"-"` // true when wireApi key was explicitly present in JSON
	WireAPIInvalid bool   `json:"-"` // true when wireApi was present as null or non-string
	IsNull         bool   `json:"-"` // true when provider array element was JSON null
	IsNonObject    bool   `json:"-"` // true when provider array element was a non-null primitive or array
}

func decodeOptionalJSONString(raw json.RawMessage) (val string, present bool, validString bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", false, false
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return "", true, false
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", true, false
	}
	return s, true, true
}

// decodeExactJSONObject parses a JSON object into a map keyed by exact case-sensitive
// property names (last duplicate key wins, matching JS JSON.parse). Returns (nil, false)
// when data is empty, null, invalid, or not a JSON object.
func decodeExactJSONObject(data []byte) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, false
	}
	return obj, true
}

// UnmarshalJSON decodes a single modelProviders array element preserving JSON value type
// (null vs non-object primitive/array vs object) and looking up ONLY exact case-sensitive
// camelCase properties (id, name, baseUrl, envKey, wireApi), matching Qwen Code 0.29.5.
func (p *QwenModelProvider) UnmarshalJSON(data []byte) error {
	*p = QwenModelProvider{}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		p.IsNull = true
		return nil
	}
	if trimmed[0] != '{' {
		var discard any
		if err := json.Unmarshal(trimmed, &discard); err != nil {
			return err
		}
		p.IsNonObject = true
		return nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return err
	}
	if rawVal, ok := obj["id"]; ok {
		p.ID, _, _ = decodeOptionalJSONString(rawVal)
	}
	if rawVal, ok := obj["name"]; ok {
		p.Name, _, _ = decodeOptionalJSONString(rawVal)
	}
	if rawVal, ok := obj["baseUrl"]; ok {
		p.BaseURL, _, _ = decodeOptionalJSONString(rawVal)
	}
	if rawVal, ok := obj["envKey"]; ok {
		p.EnvKey, _, _ = decodeOptionalJSONString(rawVal)
	}
	if rawVal, ok := obj["wireApi"]; ok {
		if val, present, okStr := decodeOptionalJSONString(rawVal); present {
			p.WireAPISet = true
			if okStr {
				p.WireAPI = val
			} else {
				p.WireAPIInvalid = true
			}
		}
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
	if trimmed[0] != '{' {
		var discard any
		if err := json.Unmarshal(trimmed, &discard); err != nil {
			return err
		}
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
		*o = nil
		return nil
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
		var rawVal json.RawMessage
		if err := dec.Decode(&rawVal); err != nil {
			return err
		}
		var models []QwenModelProvider
		if bytes.HasPrefix(bytes.TrimSpace(rawVal), []byte("[")) {
			if err := json.Unmarshal(rawVal, &models); err != nil {
				return err
			}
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
// runtime directory resolution, and active endpoint detection, plus the effective
// environment captured during settings loading.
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
		RuntimeOutputDir string   `json:"runtimeOutputDir"`
		ExcludedEnvVars  []string `json:"excludedEnvVars,omitempty"`
	} `json:"advanced"`
	Env map[string]string `json:"env,omitempty"`

	// envOverlay holds Qwen's .env + settings.env fallback values captured by
	// LoadEffectiveQwenSettings (excluding keys that must not be sourced from files).
	// lookupEnv checks live process env first (treating "" as effectively unset except
	// for keepsEmptyHomeEnvValue keys, matching Qwen 0.29.5 loadEnvironment), then envOverlay.
	envOverlay    map[string]string
	envLoaded     bool
	globalQwenDir string

	// WorkspaceLocalConfigRelPaths lists sorted, slash-normalized relative paths strictly
	// inside workspaceDir that were consulted as Qwen settings, dotenv, or trust config files
	// (never including any path outside workspaceDir).
	WorkspaceLocalConfigRelPaths []string `json:"-"`

	// WorkspaceLocalHomeRelDirs lists sorted, slash-normalized workspace-relative Qwen home
	// directories (including "." for workspace root, ".qwen", and any workspace-local QWEN_HOME
	// or workspace-internal symlink target directory) for persistent Git exclusion rules.
	WorkspaceLocalHomeRelDirs []string `json:"-"`

	// WorkspaceDiscoveryErr records any non-ErrNotExist/non-ENOTDIR error encountered while
	// reading workspace-local bootstrap .env files or enumerating workspace-local Qwen config
	// directories so callers fail closed rather than publishing an incomplete snapshot.
	WorkspaceDiscoveryErr error `json:"-"`
}

func (s QwenSettings) lookupEnv(key string) (string, bool) {
	if v, ok := os.LookupEnv(key); ok {
		if v != "" || keepsEmptyHomeEnvValue(key) {
			return v, true
		}
		if s.envLoaded {
			if fv, fok := s.envOverlay[key]; fok {
				return fv, true
			}
		}
		return v, true
	}
	if s.envLoaded {
		if fv, fok := s.envOverlay[key]; fok {
			return fv, true
		}
	}
	return "", false
}

// UnmarshalJSON decodes Qwen settings using exact case-sensitive JSON property names at every
// level (matching JavaScript property access in Qwen Code 0.29.5), supporting both object
// ("model": {"name": "...", "baseUrl": "..."}) and legacy string ("model": "...") forms,
// ordered modelProviders, providerProtocol (preserving explicit null/invalid keys),
// security.auth, security.folderTrust, advanced.runtimeOutputDir, advanced.excludedEnvVars, and env.
func (s *QwenSettings) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = QwenSettings{}
		return nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return err
	}
	*s = QwenSettings{}

	if rawMP, ok := root["modelProviders"]; ok {
		var mp OrderedQwenModelProviders
		if err := json.Unmarshal(rawMP, &mp); err != nil {
			return err
		}
		s.ModelProviders = mp
	}

	if rawPP, ok := root["providerProtocol"]; ok {
		if ppObj, isObj := decodeExactJSONObject(rawPP); isObj && len(ppObj) > 0 {
			s.ProviderProtocol = make(map[string]string, len(ppObj))
			for k, v := range ppObj {
				if str, _, okStr := decodeOptionalJSONString(v); okStr {
					s.ProviderProtocol[k] = str
				} else {
					// Preserve explicit key presence with invalid empty value so resolveProviderProtocol
					// rejects it rather than falling back to built-in providerId.
					s.ProviderProtocol[k] = ""
				}
			}
		}
	}

	if rawSec, ok := root["security"]; ok {
		if secObj, isObj := decodeExactJSONObject(rawSec); isObj {
			if rawAuth, okAuth := secObj["auth"]; okAuth {
				if authObj, isAuthObj := decodeExactJSONObject(rawAuth); isAuthObj {
					if v, exists := authObj["selectedType"]; exists {
						s.Security.Auth.SelectedType, _, _ = decodeOptionalJSONString(v)
					}
					if v, exists := authObj["baseUrl"]; exists {
						s.Security.Auth.BaseURL, _, _ = decodeOptionalJSONString(v)
					}
				}
			}
			if rawFT, okFT := secObj["folderTrust"]; okFT {
				if ftObj, isFTObj := decodeExactJSONObject(rawFT); isFTObj {
					if v, exists := ftObj["enabled"]; exists && len(v) > 0 {
						var enabledVal any
						if json.Unmarshal(v, &enabledVal) == nil {
							s.Security.FolderTrust.Enabled = jsTruthyValue(enabledVal)
						}
					}
				}
			}
		}
	}

	if rawAdv, ok := root["advanced"]; ok {
		if advObj, isObj := decodeExactJSONObject(rawAdv); isObj {
			if v, exists := advObj["runtimeOutputDir"]; exists {
				s.Advanced.RuntimeOutputDir, _, _ = decodeOptionalJSONString(v)
			}
			if v, exists := advObj["excludedEnvVars"]; exists && len(v) > 0 {
				var excl []string
				if json.Unmarshal(v, &excl) == nil {
					s.Advanced.ExcludedEnvVars = excl
				}
			}
		}
	}

	if rawEnv, ok := root["env"]; ok {
		if envObj, isObj := decodeExactJSONObject(rawEnv); isObj && len(envObj) > 0 {
			s.Env = make(map[string]string, len(envObj))
			for k, v := range envObj {
				if str, _, okStr := decodeOptionalJSONString(v); okStr {
					s.Env[k] = str
				}
			}
		}
	}

	if rawModel, ok := root["model"]; ok {
		trimmedModel := bytes.TrimSpace(rawModel)
		if len(trimmedModel) > 0 && !bytes.Equal(trimmedModel, []byte("null")) {
			if modelObj, isObj := decodeExactJSONObject(trimmedModel); isObj {
				if v, exists := modelObj["name"]; exists {
					s.Model.Name, _, _ = decodeOptionalJSONString(v)
				}
				if v, exists := modelObj["baseUrl"]; exists {
					var opt OptionalNullableString
					if err := opt.UnmarshalJSON(v); err == nil {
						s.Model.BaseURL = opt
					}
				}
			} else {
				var mStr string
				if json.Unmarshal(trimmedModel, &mStr) == nil && mStr != "" {
					s.Model.Name = mStr
				}
			}
		}
	}
	return nil
}

// --- Ordered JSON AST & Qwen 0.29.5 customDeepMerge / mergeRecursively ---

type orderedJSONField struct {
	Key string
	Val any
}

type orderedJSONObj struct {
	Fields []orderedJSONField
	index  map[string]int
}

func newOrderedJSONObj() *orderedJSONObj {
	return &orderedJSONObj{index: map[string]int{}}
}

func (o *orderedJSONObj) Get(key string) (any, bool) {
	if o == nil {
		return nil, false
	}
	idx, ok := o.index[key]
	if !ok {
		return nil, false
	}
	return o.Fields[idx].Val, true
}

func (o *orderedJSONObj) Set(key string, val any) {
	if o.index == nil {
		o.index = map[string]int{}
	}
	if idx, ok := o.index[key]; ok {
		o.Fields[idx].Val = val
		return
	}
	o.index[key] = len(o.Fields)
	o.Fields = append(o.Fields, orderedJSONField{Key: key, Val: val})
}

func (o *orderedJSONObj) Delete(key string) {
	if o == nil {
		return
	}
	idx, ok := o.index[key]
	if !ok {
		return
	}
	o.Fields = append(o.Fields[:idx], o.Fields[idx+1:]...)
	o.rebuildIndex()
}

func (o *orderedJSONObj) rebuildIndex() {
	o.index = make(map[string]int, len(o.Fields))
	for i, f := range o.Fields {
		o.index[f.Key] = i
	}
}

// canonicalOrder reorders keys matching ECMA-262 OrdinaryOwnPropertyKeys:
// array-index keys first in ascending uint32 order, then non-index string keys in insertion order.
func (o *orderedJSONObj) canonicalOrder() {
	if o == nil || len(o.Fields) <= 1 {
		return
	}
	type indexedField struct {
		idx   uint32
		field orderedJSONField
	}
	var arrayIdx []indexedField
	var nonIdx []orderedJSONField
	for _, f := range o.Fields {
		if n, isIdx := parseJSArrayIndex(f.Key); isIdx {
			arrayIdx = append(arrayIdx, indexedField{idx: n, field: f})
		} else {
			nonIdx = append(nonIdx, f)
		}
	}
	sort.Slice(arrayIdx, func(i, j int) bool {
		return arrayIdx[i].idx < arrayIdx[j].idx
	})
	ordered := make([]orderedJSONField, 0, len(o.Fields))
	for _, item := range arrayIdx {
		ordered = append(ordered, item.field)
	}
	ordered = append(ordered, nonIdx...)
	o.Fields = ordered
	o.rebuildIndex()
}

func parseOrderedJSONValue(dec *json.Decoder, tok json.Token) (any, error) {
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			obj := newOrderedJSONObj()
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := kt.(string)
				if !ok {
					return nil, fmt.Errorf("expected string key in JSON object")
				}
				vt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				val, err := parseOrderedJSONValue(dec, vt)
				if err != nil {
					return nil, err
				}
				obj.Set(key, val)
			}
			endTok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			if d, ok := endTok.(json.Delim); !ok || d != '}' {
				return nil, fmt.Errorf("expected closing '}' in JSON object")
			}
			obj.canonicalOrder()
			return obj, nil
		case '[':
			arr := make([]any, 0)
			for dec.More() {
				vt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				val, err := parseOrderedJSONValue(dec, vt)
				if err != nil {
					return nil, err
				}
				arr = append(arr, val)
			}
			endTok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			if d, ok := endTok.(json.Delim); !ok || d != ']' {
				return nil, fmt.Errorf("expected closing ']' in JSON array")
			}
			return arr, nil
		default:
			return nil, fmt.Errorf("unexpected JSON delimiter %q", string(t))
		}
	default:
		return t, nil
	}
}

func parseOrderedJSONObject(raw []byte) (*orderedJSONObj, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	val, err := parseOrderedJSONValue(dec, tok)
	if err != nil {
		return nil, err
	}
	// Reject trailing garbage tokens.
	if extra, err := dec.Token(); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("unexpected trailing JSON token %v", extra)
	}
	obj, ok := val.(*orderedJSONObj)
	if !ok {
		return nil, fmt.Errorf("settings file is not a valid JSON object")
	}
	return obj, nil
}

func cloneOrderedJSONValue(v any) any {
	switch x := v.(type) {
	case *orderedJSONObj:
		if x == nil {
			return nil
		}
		cp := newOrderedJSONObj()
		for _, f := range x.Fields {
			cp.Set(f.Key, cloneOrderedJSONValue(f.Val))
		}
		return cp
	case []any:
		cp := make([]any, len(x))
		for i, item := range x {
			cp[i] = cloneOrderedJSONValue(item)
		}
		return cp
	default:
		return v
	}
}

func resolveEnvVarsInOrderedJSONValue(v any, bootEnv, homeEnv map[string]string) any {
	switch x := v.(type) {
	case string:
		return resolveQwenEnvVarsWithEnv(x, bootEnv, homeEnv)
	case *orderedJSONObj:
		if x == nil {
			return nil
		}
		out := newOrderedJSONObj()
		for _, f := range x.Fields {
			out.Set(f.Key, resolveEnvVarsInOrderedJSONValue(f.Val, bootEnv, homeEnv))
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = resolveEnvVarsInOrderedJSONValue(item, bootEnv, homeEnv)
		}
		return out
	default:
		return v
	}
}

func stripWorkspaceRestrictedJSON(ws *orderedJSONObj) *orderedJSONObj {
	if ws == nil {
		return newOrderedJSONObj()
	}
	out := cloneOrderedJSONValue(ws).(*orderedJSONObj)
	for key := range qwenWorkspaceRestrictedRootSettings {
		out.Delete(key)
	}
	for section, keys := range qwenWorkspaceRestrictedSettings {
		secVal, ok := out.Get(section)
		if !ok {
			continue
		}
		secObj, ok := secVal.(*orderedJSONObj)
		if !ok || secObj == nil {
			continue
		}
		for key := range keys {
			secObj.Delete(key)
		}
	}
	return out
}

func qwenMergeStrategyForPath(path []string) string {
	if len(path) == 2 && path[0] == "advanced" && path[1] == "excludedEnvVars" {
		return "union"
	}
	return ""
}

func mergeOrderedJSONRecursively(target, source *orderedJSONObj, path []string) {
	if source == nil {
		return
	}
	for _, f := range source.Fields {
		key := f.Key
		if key == "__proto__" || key == "constructor" || key == "prototype" {
			continue
		}
		newPath := append(append([]string(nil), path...), key)
		srcVal := f.Val
		objVal, hasObj := target.Get(key)
		strategy := qwenMergeStrategyForPath(newPath)

		if hasObj {
			if objArr, ok := objVal.([]any); ok && strategy == "union" {
				var srcArr []any
				if sa, isArr := srcVal.([]any); isArr {
					srcArr = sa
				} else {
					srcArr = []any{srcVal}
				}
				combined := make([]any, 0, len(objArr)+len(srcArr))
				seenStr := map[string]bool{}
				addItem := func(item any) {
					if s, ok := item.(string); ok {
						if seenStr[s] {
							return
						}
						seenStr[s] = true
					}
					combined = append(combined, cloneOrderedJSONValue(item))
				}
				for _, item := range objArr {
					addItem(item)
				}
				for _, item := range srcArr {
					addItem(item)
				}
				target.Set(key, combined)
				continue
			}
		}

		srcObj, srcIsObj := srcVal.(*orderedJSONObj)
		objObj, objIsObj := objVal.(*orderedJSONObj)
		if hasObj && objIsObj && objObj != nil && srcIsObj && srcObj != nil {
			mergeOrderedJSONRecursively(objObj, srcObj, newPath)
		} else if srcIsObj && srcObj != nil {
			child := newOrderedJSONObj()
			mergeOrderedJSONRecursively(child, srcObj, newPath)
			target.Set(key, child)
		} else {
			target.Set(key, cloneOrderedJSONValue(srcVal))
		}
	}
	target.canonicalOrder()
}

func mergeOrderedJSONObjects(sources ...*orderedJSONObj) *orderedJSONObj {
	result := newOrderedJSONObj()
	for _, src := range sources {
		if src != nil {
			mergeOrderedJSONRecursively(result, src, nil)
		}
	}
	return result
}

func writeOrderedJSON(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case *orderedJSONObj:
		if x == nil {
			buf.WriteString("null")
			return nil
		}
		buf.WriteByte('{')
		for i, f := range x.Fields {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, err := json.Marshal(f.Key)
			if err != nil {
				return err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			if err := writeOrderedJSON(buf, f.Val); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
		return nil
	case []any:
		buf.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeOrderedJSON(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
		return nil
	case json.Number:
		buf.WriteString(x.String())
		return nil
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return err
		}
		buf.Write(b)
		return nil
	}
}

func marshalOrderedJSON(obj *orderedJSONObj) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeOrderedJSON(&buf, obj); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// jsTruthyValue matches JavaScript Boolean(v) semantics used by Qwen 0.29.5's
// isFolderTrustEnabled / isWorkspaceTrusted predicates (e.g. interpolated string "true" is truthy).
func jsTruthyValue(v any) bool {
	switch tv := v.(type) {
	case nil:
		return false
	case bool:
		return tv
	case string:
		return tv != ""
	case float64:
		return tv != 0 && !math.IsNaN(tv)
	case json.Number:
		f, err := tv.Float64()
		return err == nil && f != 0 && !math.IsNaN(f)
	case *orderedJSONObj:
		return tv != nil
	case map[string]any, []any:
		return true
	default:
		return false
	}
}

func folderTrustEnabledFromJSON(obj *orderedJSONObj) bool {
	if obj == nil {
		return false
	}
	secVal, ok := obj.Get("security")
	if !ok {
		return false
	}
	secObj, ok := secVal.(*orderedJSONObj)
	if !ok || secObj == nil {
		return false
	}
	ftVal, ok := secObj.Get("folderTrust")
	if !ok {
		return false
	}
	ftObj, ok := ftVal.(*orderedJSONObj)
	if !ok || ftObj == nil {
		return false
	}
	enVal, ok := ftObj.Get("enabled")
	if !ok {
		return false
	}
	return jsTruthyValue(enVal)
}

// --- Path & environment helpers ---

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

func snapshotProcessEnv() map[string]string {
	env := make(map[string]string)
	for _, kv := range os.Environ() {
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			env[kv[:idx]] = kv[idx+1:]
		}
	}
	return env
}

func cloneEnvMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func resolveGlobalQwenDirFromEnv(env map[string]string, cwd string) string {
	if v := strings.TrimSpace(env["QWEN_HOME"]); v != "" {
		return resolveQwenPath(v, cwd)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".qwen")
}

// getQwenSystemSettingsPath matches Qwen 0.29.5 getSystemSettingsPath:
// honors QWEN_CODE_SYSTEM_SETTINGS_PATH from process env, else OS-specific default path.
func getQwenSystemSettingsPath(procEnv map[string]string) string {
	return getQwenSystemSettingsPathWithCWD(procEnv, "")
}

// joinUncleanedPath joins a literal filesystem path (WITHOUT tilde expansion and WITHOUT
// lexically cleaning ".." segments or trimming whitespace) against cwd (or process cwd when
// cwd is empty), matching Qwen 0.29.5's literal file accessors passed directly to Node fs.
func joinUncleanedPath(cwd, raw string) string {
	if raw == "" {
		return ""
	}
	if filepath.IsAbs(raw) {
		return raw
	}
	base := cwd
	if base == "" {
		if wd, err := os.Getwd(); err == nil && wd != "" {
			base = wd
		}
	}
	if base == "" {
		return raw
	}
	if os.IsPathSeparator(base[len(base)-1]) {
		return base + raw
	}
	return base + string(filepath.Separator) + raw
}

// nodePathDirname matches Node.js path.dirname without lexically cleaning ".." segments.
func nodePathDirname(p string) string {
	if p == "" {
		return "."
	}
	volLen := len(filepath.VolumeName(p))
	end := len(p)
	for end > volLen && os.IsPathSeparator(p[end-1]) {
		end--
	}
	if end == volLen {
		if volLen > 0 {
			if len(p) > volLen && os.IsPathSeparator(p[volLen]) {
				return p[:volLen+1]
			}
			return p[:volLen] + "."
		}
		return string(filepath.Separator)
	}
	i := end - 1
	for i >= volLen && !os.IsPathSeparator(p[i]) {
		i--
	}
	if i < volLen {
		if volLen > 0 {
			return p[:volLen]
		}
		return "."
	}
	for i > volLen && os.IsPathSeparator(p[i-1]) {
		i--
	}
	if i == volLen {
		return p[:volLen+1]
	}
	return p[:i]
}

// splitUncleanedParentAndLeaf splits filePath at its final path separator WITHOUT lexically
// cleaning intermediate ".." segments so the OS kernel resolves directory symlinks (e.g.
// symlinkdir/../opts.json) while preserving literal nonempty leaf names (e.g. " ").
func splitUncleanedParentAndLeaf(filePath string) (parentDir, leaf string, ok bool) {
	if filePath == "" {
		return "", "", false
	}
	volLen := len(filepath.VolumeName(filePath))
	sepIdx := -1
	for i := len(filePath) - 1; i >= volLen; i-- {
		if os.IsPathSeparator(filePath[i]) {
			sepIdx = i
			break
		}
	}
	if sepIdx < 0 {
		if volLen > 0 {
			parentDir = filePath[:volLen]
			leaf = filePath[volLen:]
		} else {
			parentDir = "."
			leaf = filePath
		}
	} else {
		parentDir = filePath[:sepIdx]
		leaf = filePath[sepIdx+1:]
		if parentDir == "" {
			parentDir = string(filepath.Separator)
		} else if volLen > 0 && len(parentDir) == volLen {
			parentDir = filePath[:sepIdx+1]
		}
	}
	if leaf == "" || leaf == "." || leaf == ".." {
		return "", "", false
	}
	return parentDir, leaf, true
}

func getQwenSystemSettingsRawPath(procEnv map[string]string) string {
	if configured := procEnv["QWEN_CODE_SYSTEM_SETTINGS_PATH"]; configured != "" {
		return configured
	}
	switch runtime.GOOS {
	case "darwin":
		return "/Library/Application Support/QwenCode/settings.json"
	case "windows":
		return `C:\ProgramData\qwen-code\settings.json`
	default:
		return "/etc/qwen-code/settings.json"
	}
}

func getQwenSystemSettingsPathWithCWD(procEnv map[string]string, cwd string) string {
	return joinUncleanedPath(cwd, getQwenSystemSettingsRawPath(procEnv))
}

// getQwenSystemDefaultsPath matches Qwen 0.29.5 getSystemDefaultsPath:
// honors QWEN_CODE_SYSTEM_DEFAULTS_PATH from process env (non-empty verbatim), else
// path.join(path.dirname(getSystemSettingsPath(env)), "system-defaults.json").
func getQwenSystemDefaultsPath(procEnv map[string]string) string {
	return getQwenSystemDefaultsPathWithCWD(procEnv, "")
}

func getQwenSystemDefaultsPathWithCWD(procEnv map[string]string, cwd string) string {
	if configured := procEnv["QWEN_CODE_SYSTEM_DEFAULTS_PATH"]; configured != "" {
		return joinUncleanedPath(cwd, configured)
	}
	derived := filepath.Join(nodePathDirname(getQwenSystemSettingsRawPath(procEnv)), "system-defaults.json")
	return joinUncleanedPath(cwd, derived)
}

func readBoundedRegularFileAtPath(filePath string, maxBytes int64) ([]byte, error) {
	if filePath == "" {
		return nil, os.ErrNotExist
	}
	p := filePath
	if !filepath.IsAbs(p) {
		p = joinUncleanedPath("", p)
	}
	parentDir, leaf, ok := splitUncleanedParentAndLeaf(p)
	if !ok {
		return nil, fmt.Errorf("file %q is not a regular file", filePath)
	}
	return tasks.ReadBoundedRegularFileLeafInDir(parentDir, leaf, maxBytes)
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
	cwd, _ := os.Getwd()
	return QwenRuntimeDirWithCWD(cwd)
}

// QwenRuntimeDirFromSettings resolves Qwen Code's runtime base directory from an already-loaded
// QwenSettings snapshot without re-reading settings.json from disk.
func QwenRuntimeDirFromSettings(cfg QwenSettings, cwd string) string {
	if v, ok := cfg.lookupEnv("QWEN_RUNTIME_DIR"); ok && strings.TrimSpace(v) != "" {
		return resolveQwenPath(v, cwd)
	}
	if dir := strings.TrimSpace(cfg.Advanced.RuntimeOutputDir); dir != "" {
		return resolveQwenPath(dir, cwd)
	}
	if v, ok := cfg.lookupEnv("QWEN_HOME"); ok && strings.TrimSpace(v) != "" {
		return resolveQwenPath(v, cwd)
	}
	if cfg.envLoaded && cfg.globalQwenDir != "" {
		return cfg.globalQwenDir
	}
	return GlobalQwenDirWithCWD(cwd)
}

// QwenRuntimeDirWithCWD returns Qwen Code's runtime base directory (matching Qwen 0.29.5
// Storage.getRuntimeBaseDir() + Storage.resolvePath(dir, cwd)):
//  1. QWEN_RUNTIME_DIR from process env or loaded home .env (with ~ expansion and relative resolution against cwd)
//  2. effective settings.advanced.runtimeOutputDir (with ~ expansion and relative resolution against cwd)
//  3. effective GlobalQwenDirWithCWD(cwd) (QWEN_HOME resolved against cwd, else ~/.qwen)
func QwenRuntimeDirWithCWD(cwd string) string {
	if v := strings.TrimSpace(os.Getenv("QWEN_RUNTIME_DIR")); v != "" {
		return resolveQwenPath(v, cwd)
	}
	cfg, _ := LoadEffectiveQwenSettings(cwd)
	return QwenRuntimeDirFromSettings(cfg, cwd)
}

// ReadQwenSettings reads and parses Qwen Code's JSONC settings file from QwenSettingsPath().
func ReadQwenSettings() (QwenSettings, error) {
	return ReadQwenSettingsWithCWD("")
}

// parseQwenDotEnv parses a .env file matching Qwen 0.29.5's bundled dotenv.parse:
// ignores blank and '#' comment lines, strips optional leading "export ", supports '=' or ': ',
// handles single-quoted, double-quoted (expanding \n and \r only), and backtick-quoted values
// (including multiline), plus inline '#' comments on unquoted values. Later entries win.
func parseQwenDotEnv(raw []byte) map[string]string {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	out := map[string]string{}
	matches := qwenDotEnvLinePattern.FindAllStringSubmatch(text, -1)
	for _, m := range matches {
		if len(m) < 3 {
			continue
		}
		key := m[1]
		val := strings.TrimSpace(m[2])
		if len(val) >= 2 && (val[0] == '\'' || val[0] == '"' || val[0] == '`') && val[len(val)-1] == val[0] {
			quote := val[0]
			val = val[1 : len(val)-1]
			if quote == '"' {
				val = strings.ReplaceAll(val, `\n`, "\n")
				val = strings.ReplaceAll(val, `\r`, "\r")
			}
		}
		out[key] = val
	}
	return out
}

func keepsEmptyHomeEnvValue(key string) bool {
	return strings.EqualFold(key, "QWEN_CONVERSATIONS_DIR")
}

func isQwenLoaderEnvKey(key string) bool {
	canonical := strings.ReplaceAll(strings.ToLower(key), "_", "-")
	return strings.HasPrefix(canonical, "bash-func-") || qwenLoaderEnvKeys[canonical]
}

func isQwenPrivateProvenanceEnvKey(key string) bool {
	return qwenPrivateProvenanceEnvKeys[strings.ToLower(key)]
}

func isQwenHardcodedProjectEnvExclusion(key string) bool {
	lower := strings.ToLower(key)
	return qwenHardcodedProjectEnvExclusions[lower] || qwenGitConfigKeyValuePattern.MatchString(lower)
}

func isQwenReloadExcludedKey(key string) bool {
	lower := strings.ToLower(key)
	return qwenReloadExcludedKeys[lower] || isQwenHardcodedProjectEnvExclusion(key)
}

// preResolveQwenHomeEnvBootInRoot matches Qwen 0.29.5 preResolveHomeEnvOverrides without mutating
// process env: returns a cloned bootEnv overlaid with bootstrap keys from <globalQwenDir>/.env
// (and ~/.env when QWEN_HOME is unset), following QWEN_HOME redirection once if discovered.
// For any candidate directory inside the pinned workspace root, reads are anchored to root and
// any non-ErrNotExist/non-ENOTDIR error (such as EACCES on a workspace-local .env or an escaping
// workspace symlink) is returned explicitly so callers fail closed.
func preResolveQwenHomeEnvBootInRoot(root *os.Root, absWS, realWS string, procEnv map[string]string) (map[string]string, error) {
	bootEnv := cloneEnvMap(procEnv)
	allSet := true
	for _, key := range qwenHomeEnvBootstrapKeys {
		if bootEnv[key] == "" {
			allSet = false
			break
		}
	}

	readInto := func(dir string) error {
		if strings.TrimSpace(dir) == "" {
			return nil
		}
		var (
			raw []byte
			err error
		)
		if root != nil {
			if rel, inside := workspaceRelFromLexicalPath(dir, absWS, realWS); inside {
				resolvedRel, exists, _, rerr := resolveWorkspaceLocalHomeInRoot(root, absWS, realWS, rel)
				if rerr != nil {
					return rerr
				}
				if !exists || resolvedRel == "" {
					return nil
				}
				dirRoot, closeDir, oerr := openRealDirInRoot(root, resolvedRel)
				if oerr != nil {
					if isPathNotExistOrNotDir(oerr) {
						return nil
					}
					return oerr
				}
				raw, err = readBoundedRegularFileInOpenRoot(dirRoot, ".env", maxQwenEnvFileBytes)
				closeDir()
				if err != nil {
					if isPathNotExistOrNotDir(err) {
						return nil
					}
					return fmt.Errorf("read workspace bootstrap .env in %q: %w", resolvedRel, err)
				}
			} else {
				if allSet {
					return nil
				}
				raw, err = tasks.ReadBoundedRegularFileInDir(dir, ".env", maxQwenEnvFileBytes)
				if err != nil {
					return nil
				}
			}
		} else {
			if allSet {
				return nil
			}
			raw, err = tasks.ReadBoundedRegularFileInDir(dir, ".env", maxQwenEnvFileBytes)
			if err != nil {
				return nil
			}
		}
		if allSet {
			return nil
		}
		parsed := parseQwenDotEnv(raw)
		for _, key := range qwenHomeEnvBootstrapKeys {
			if qwenProtectedEnvVars[strings.ToUpper(key)] {
				continue
			}
			val, ok := parsed[key]
			if !ok {
				continue
			}
			if val == "" && !keepsEmptyHomeEnvValue(key) {
				continue
			}
			if _, exists := bootEnv[key]; !exists {
				bootEnv[key] = val
			}
		}
		return nil
	}

	initialQwenHome := bootEnv["QWEN_HOME"]
	initialQwenDir := resolveGlobalQwenDirFromEnv(bootEnv, absWS)
	if initialQwenDir != "" {
		if err := readInto(initialQwenDir); err != nil {
			return bootEnv, err
		}
		if strings.TrimSpace(initialQwenHome) == "" {
			if parent := filepath.Dir(initialQwenDir); parent != "" && parent != initialQwenDir {
				if err := readInto(parent); err != nil {
					return bootEnv, err
				}
			}
		}
	}

	if discovered := bootEnv["QWEN_HOME"]; discovered != "" && discovered != initialQwenHome {
		discoveredDir := resolveGlobalQwenDirFromEnv(bootEnv, absWS)
		if discoveredDir != "" && discoveredDir != initialQwenDir {
			if err := readInto(discoveredDir); err != nil {
				return bootEnv, err
			}
		}
	}
	return bootEnv, nil
}

func preResolveQwenHomeEnvBoot(procEnv map[string]string, cwd string) map[string]string {
	bootEnv, _ := preResolveQwenHomeEnvBootInRoot(nil, cwd, "", procEnv)
	return bootEnv
}

// loadQwenHomeEnvFallbackInRoot reads fallback environment variables matching Qwen 0.29.5
// getHomeEnvFallbackVars:
//  1. <globalQwenDir>/.env
//  2. Only when QWEN_HOME is unset/empty: <dirname(globalQwenDir)>/.env (~/.env)
//
// First candidate wins for duplicate keys, and keys already set in bootEnv are never overridden.
// Workspace-local .env read errors (other than ErrNotExist/ENOTDIR) are returned explicitly.
func loadQwenHomeEnvFallbackInRoot(root *os.Root, absWS, realWS, globalQwenDir string, bootEnv map[string]string) (map[string]string, error) {
	if strings.TrimSpace(globalQwenDir) == "" {
		return nil, nil
	}
	dirs := []string{globalQwenDir}
	if strings.TrimSpace(bootEnv["QWEN_HOME"]) == "" {
		if parent := filepath.Dir(globalQwenDir); parent != "" && parent != globalQwenDir {
			dirs = append(dirs, parent)
		}
	}
	out := map[string]string{}
	for _, dir := range dirs {
		var (
			raw []byte
			err error
		)
		if root != nil {
			if rel, inside := workspaceRelFromLexicalPath(dir, absWS, realWS); inside {
				resolvedRel, exists, _, rerr := resolveWorkspaceLocalHomeInRoot(root, absWS, realWS, rel)
				if rerr != nil {
					return out, rerr
				}
				if !exists || resolvedRel == "" {
					continue
				}
				dirRoot, closeDir, oerr := openRealDirInRoot(root, resolvedRel)
				if oerr != nil {
					if isPathNotExistOrNotDir(oerr) {
						continue
					}
					return out, oerr
				}
				raw, err = readBoundedRegularFileInOpenRoot(dirRoot, ".env", maxQwenEnvFileBytes)
				closeDir()
				if err != nil {
					if isPathNotExistOrNotDir(err) {
						continue
					}
					return out, fmt.Errorf("read workspace fallback .env in %q: %w", resolvedRel, err)
				}
			} else {
				raw, err = tasks.ReadBoundedRegularFileInDir(dir, ".env", maxQwenEnvFileBytes)
				if err != nil {
					continue
				}
			}
		} else {
			raw, err = tasks.ReadBoundedRegularFileInDir(dir, ".env", maxQwenEnvFileBytes)
			if err != nil {
				continue
			}
		}
		for k, v := range parseQwenDotEnv(raw) {
			if qwenProtectedEnvVars[strings.ToUpper(k)] {
				continue
			}
			if _, exists := out[k]; exists {
				continue
			}
			if _, inBoot := bootEnv[k]; inBoot {
				continue
			}
			out[k] = v
		}
	}
	return out, nil
}

func loadQwenHomeEnvFallback(globalQwenDir string, bootEnv map[string]string) map[string]string {
	out, _ := loadQwenHomeEnvFallbackInRoot(nil, "", "", globalQwenDir, bootEnv)
	return out
}

// resolveQwenEnvVarsWithEnv interpolates $VAR and ${VAR} references in a Qwen settings string
// matching Qwen 0.29.5 resolveEnvVarsInString, skipping protected session/broker/daemon tokens,
// checking homeEnv fallback and bootEnv, and preserving unset placeholders verbatim.
func resolveQwenEnvVarsWithEnv(s string, bootEnv, homeEnv map[string]string) string {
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
		if val, ok := homeEnv[varName]; ok {
			return val
		}
		if val, ok := bootEnv[varName]; ok {
			return val
		}
		return match
	})
}

func resolveQwenEnvVars(s string, homeEnv map[string]string) string {
	return resolveQwenEnvVarsWithEnv(s, snapshotProcessEnv(), homeEnv)
}

func canonicalQwenTrustPath(p, cwd string) string {
	resolved := joinUncleanedPath(cwd, p)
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

type qwenTrustDecision int

const (
	qwenTrustUndecided qwenTrustDecision = iota
	qwenTrustAllowed
	qwenTrustDenied
)

func evalQwenWorkspaceTrustWithEnv(targetDir, trustBaseCWD, globalDir string, folderTrustEnabled bool, env map[string]string) qwenTrustDecision {
	if strings.TrimSpace(targetDir) == "" {
		return qwenTrustUndecided
	}
	if !folderTrustEnabled {
		return qwenTrustAllowed
	}
	baseCWD := strings.TrimSpace(trustBaseCWD)
	if baseCWD == "" {
		baseCWD = targetDir
	}
	var (
		raw []byte
		err error
	)
	if envPath := env["QWEN_CODE_TRUSTED_FOLDERS_PATH"]; envPath != "" {
		tfPath := joinUncleanedPath(baseCWD, envPath)
		if tfPath == "" {
			return qwenTrustUndecided
		}
		raw, err = readBoundedRegularFileAtPath(tfPath, maxQwenSettingsFileBytes)
	} else {
		if globalDir == "" {
			return qwenTrustUndecided
		}
		raw, err = tasks.ReadBoundedRegularFileInDir(globalDir, "trustedFolders.json", maxQwenSettingsFileBytes)
	}
	if err != nil {
		return qwenTrustUndecided
	}
	var rules map[string]string
	if err := json.Unmarshal(sanitizeJSONC(raw), &rules); err != nil {
		return qwenTrustUndecided
	}
	canonWS := canonicalQwenTrustPath(targetDir, "")
	if canonWS == "" {
		return qwenTrustUndecided
	}
	bestLen := -1
	bestMatched := false
	bestTrusted := false
	for rulePath, level := range rules {
		canonRule := canonicalQwenTrustPath(rulePath, baseCWD)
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
	if !bestMatched {
		return qwenTrustUndecided
	}
	if bestTrusted {
		return qwenTrustAllowed
	}
	return qwenTrustDenied
}

func isQwenWorkspaceTrustedWithEnv(workspaceDir, globalDir string, folderTrustEnabled bool, env map[string]string) bool {
	return evalQwenWorkspaceTrustWithEnv(workspaceDir, workspaceDir, globalDir, folderTrustEnabled, env) == qwenTrustAllowed
}

// buildEffectiveQwenEnvOverlay matches Qwen 0.29.5 loadEnvironment / findEnvFiles / parseEnvFiles
// without mutating process env: discovers trusted workspace .env files and user-level home .env
// files, applies bounded regular-file reads and Qwen's security/exclusion rules, then overlays
// settings.env, returning only the file/settings-sourced overlay keys (first source wins).
// Workspace-local .env read errors (other than ErrNotExist/ENOTDIR) are returned explicitly.
func buildEffectiveQwenEnvOverlay(root *os.Root, absWS, realWS string, cfg QwenSettings, workspaceDir, globalQwenDir string, folderTrustEnabled, workspaceTrusted bool, procEnv, bootEnv map[string]string) (map[string]string, []string, error) {
	overlay := map[string]string{}
	for _, key := range qwenHomeEnvBootstrapKeys {
		if val, ok := bootEnv[key]; ok {
			if _, inProc := procEnv[key]; !inProc {
				overlay[key] = val
			}
		}
	}

	homeDir, _ := os.UserHomeDir()
	cleanHomeDir := ""
	if homeDir != "" {
		cleanHomeDir = filepath.Clean(homeDir)
	}
	cleanGlobalDir := ""
	if globalQwenDir != "" {
		cleanGlobalDir = filepath.Clean(globalQwenDir)
	}
	legacyQwenDir := ""
	if cleanHomeDir != "" {
		legacyQwenDir = filepath.Clean(filepath.Join(cleanHomeDir, ".qwen"))
	}

	userLevelPaths := map[string]bool{}
	if cleanHomeDir != "" {
		userLevelPaths[filepath.Clean(filepath.Join(cleanHomeDir, ".env"))] = true
		userLevelPaths[filepath.Clean(filepath.Join(legacyQwenDir, ".env"))] = true
	}
	if cleanGlobalDir != "" {
		userLevelPaths[filepath.Clean(filepath.Join(cleanGlobalDir, ".env"))] = true
	}

	var found []string
	seen := map[string]bool{}
	realStartDir := ""
	if ws := strings.TrimSpace(workspaceDir); ws != "" {
		realStartDir = canonicalQwenTrustPath(ws, "")
	}

	canUseEnvFile := func(filePath string) bool {
		normalized := filepath.Clean(filePath)
		if userLevelPaths[normalized] {
			return true
		}
		if !workspaceTrusted {
			return false
		}
		dirPath := filepath.Dir(normalized)
		wsCandidate := dirPath
		if filepath.Base(dirPath) == ".qwen" {
			wsCandidate = filepath.Dir(dirPath)
		}
		if wsCandidate == realStartDir {
			return true
		}
		// Match Qwen 0.29.5 findEnvFiles: once the starting workspace is trusted,
		// ancestor directories are allowed unless explicitly denied (DO_NOT_TRUST).
		return evalQwenWorkspaceTrustWithEnv(wsCandidate, workspaceDir, globalQwenDir, folderTrustEnabled, bootEnv) != qwenTrustDenied
	}

	pushCandidate := func(filePath string) bool {
		if strings.TrimSpace(filePath) == "" {
			return false
		}
		normalized := filepath.Clean(filePath)
		if seen[normalized] {
			return false
		}
		if _, err := os.Lstat(normalized); err != nil {
			return false
		}
		if !canUseEnvFile(normalized) {
			return false
		}
		seen[normalized] = true
		found = append(found, normalized)
		return true
	}

	pushHomeCandidates := func() {
		if cleanGlobalDir != "" {
			pushCandidate(filepath.Join(cleanGlobalDir, ".env"))
		}
		if legacyQwenDir != "" && cleanGlobalDir != legacyQwenDir {
			pushCandidate(filepath.Join(legacyQwenDir, ".env"))
		}
		if cleanHomeDir != "" {
			pushCandidate(filepath.Join(cleanHomeDir, ".env"))
		}
	}

	realHomeDir := ""
	if cleanHomeDir != "" {
		realHomeDir = canonicalQwenTrustPath(cleanHomeDir, "")
	}

	if realStartDir == "" || (realHomeDir != "" && realStartDir == realHomeDir) {
		pushHomeCandidates()
	} else {
		currentDir := realStartDir
		visitedHome := false
		for {
			if realHomeDir != "" && currentDir == realHomeDir {
				visitedHome = true
				pushHomeCandidates()
				break
			}
			if pushCandidate(filepath.Join(currentDir, ".qwen", ".env")) {
				pushHomeCandidates()
				break
			}
			if pushCandidate(filepath.Join(currentDir, ".env")) {
				pushHomeCandidates()
				break
			}
			parentDir := filepath.Dir(currentDir)
			if parentDir == currentDir || parentDir == "" {
				if !visitedHome {
					pushHomeCandidates()
				}
				break
			}
			currentDir = parentDir
		}
	}

	excludedVars := cfg.Advanced.ExcludedEnvVars
	if excludedVars == nil {
		excludedVars = qwenDefaultExcludedEnvVars
	}

	var localErrs []error
	for _, envPath := range found {
		var (
			raw []byte
			err error
		)
		if root != nil {
			if dirRel, inside := workspaceRelFromLexicalPath(filepath.Dir(envPath), absWS, realWS); inside {
				resolvedRel, exists, _, rerr := resolveWorkspaceLocalHomeInRoot(root, absWS, realWS, dirRel)
				if rerr != nil {
					localErrs = append(localErrs, rerr)
					continue
				}
				if !exists || resolvedRel == "" {
					continue
				}
				dirRoot, closeDir, oerr := openRealDirInRoot(root, resolvedRel)
				if oerr != nil {
					if !isPathNotExistOrNotDir(oerr) {
						localErrs = append(localErrs, oerr)
					}
					continue
				}
				raw, err = readBoundedRegularFileInOpenRoot(dirRoot, filepath.Base(envPath), maxQwenEnvFileBytes)
				closeDir()
				if err != nil {
					if !isPathNotExistOrNotDir(err) {
						localErrs = append(localErrs, fmt.Errorf("read workspace env file %q: %w", joinWorkspaceRel(resolvedRel, filepath.Base(envPath)), err))
					}
					continue
				}
			} else {
				raw, err = tasks.ReadBoundedRegularFileInDir(filepath.Dir(envPath), filepath.Base(envPath), maxQwenEnvFileBytes)
				if err != nil {
					continue
				}
			}
		} else {
			raw, err = tasks.ReadBoundedRegularFileInDir(filepath.Dir(envPath), filepath.Base(envPath), maxQwenEnvFileBytes)
			if err != nil {
				continue
			}
		}
		parsed := parseQwenDotEnv(raw)
		isHomeScoped := userLevelPaths[envPath]
		isQwenScoped := isHomeScoped || filepath.Base(filepath.Dir(envPath)) == ".qwen"
		for key, val := range parsed {
			if qwenProtectedEnvVars[strings.ToUpper(key)] {
				continue
			}
			if isQwenLoaderEnvKey(key) || isQwenPrivateProvenanceEnvKey(key) {
				continue
			}
			if !isHomeScoped && isQwenHardcodedProjectEnvExclusion(key) {
				continue
			}
			if !isQwenScoped && slices.Contains(excludedVars, key) {
				continue
			}
			existing, has := overlay[key]
			isEffectivelyUnset := !has || (existing == "" && !keepsEmptyHomeEnvValue(key))
			if isEffectivelyUnset {
				overlay[key] = val
			}
		}
	}

	for key, val := range cfg.Env {
		if qwenProtectedEnvVars[strings.ToUpper(key)] {
			continue
		}
		if isQwenLoaderEnvKey(key) || isQwenReloadExcludedKey(key) || isQwenHardcodedProjectEnvExclusion(key) {
			continue
		}
		existing, has := overlay[key]
		if !has || existing == "" {
			overlay[key] = val
		}
	}

	return overlay, found, errors.Join(localErrs...)
}

func isPathNotExistOrNotDir(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func isDotEnvFileName(name string) bool {
	return name == ".env" || strings.HasPrefix(name, ".env.")
}

// qwenDirSensitiveJSONFiles lists the exact JSON config and credential files written directly
// inside a Qwen home directory by Qwen Code 0.29.5.
var qwenDirSensitiveJSONFiles = []string{
	"settings.json",
	"trustedFolders.json",
	"oauth_creds.json",
	"mcp-oauth-tokens.json",
	"mcp-oauth-tokens-v2.json",
	"extension-secrets-v1.json",
	"subscription_credentials.json",
	"google_accounts.json",
}

var qwenDirFixedSensitiveFiles = []string{
	"settings.json",
	".env",
	"trustedFolders.json",
	"oauth_creds.json",
	"oauth_creds.lock",
	"mcp-oauth-tokens.json",
	"mcp-oauth-tokens-v2.json",
	"extension-secrets-v1.json",
	"subscription_credentials.json",
	"google_accounts.json",
}

// IsQwenLockDirName reports whether name matches the exact directory-lock naming format used by
// Qwen Code 0.29.5's proper-lockfile wrapper (<sensitive.json>.lock, e.g.
// subscription_credentials.json.lock or settings.json.lock).
func IsQwenLockDirName(name string) bool {
	for _, base := range qwenDirSensitiveJSONFiles {
		if name == base+".lock" {
			return true
		}
	}
	return false
}

// IsQwenSensitiveConfigFileName reports whether name is an exact Qwen Code 0.29.5 config,
// dotenv, credential cache, atomic-write temporary file (<base>.<hex>.tmp or
// <base>.tmp.<pid>.<uuid>), or lock entry (<base>.lock, oauth_creds.lock,
// oauth_creds.lock.stale.<uuid>) under a Qwen home directory. Unrelated same-prefix project
// files (e.g. oauth_creds.md, settings.md, mcp-oauth-tokens.txt, subscription_credentials.js,
// google_accounts.ts) always return false.
func IsQwenSensitiveConfigFileName(name string) bool {
	if name == "" || strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	if isDotEnvFileName(name) {
		return true
	}
	if name == "oauth_creds.lock" {
		return true
	}
	if strings.HasPrefix(name, "oauth_creds.lock.stale.") && len(name) > len("oauth_creds.lock.stale.") {
		return true
	}
	for _, base := range qwenDirSensitiveJSONFiles {
		if name == base || name == base+".lock" {
			return true
		}
		// cacheQwenCredentials: `${filePath}.tmp.${process.pid}.${randomUUID()}`
		if strings.HasPrefix(name, base+".tmp.") && len(name) > len(base+".tmp.") {
			return true
		}
		// atomicWriteFile / atomicWriteFileSync: `${targetPath}.${randomBytes(6).toString("hex")}.tmp`
		if strings.HasPrefix(name, base+".") && strings.HasSuffix(name, ".tmp") && len(name) > len(base)+len("..tmp") {
			return true
		}
	}
	return false
}

// QwenHomeGitExcludePatterns returns the exact gitignore patterns (relative to a Qwen home
// directory) covering every Qwen Code 0.29.5 config, dotenv, credential cache, atomic-write
// temp file, and lock file/directory without matching unrelated same-prefix project files.
func QwenHomeGitExcludePatterns() []string {
	patterns := []string{
		".env",
		".env.*",
		"oauth_creds.lock",
		"oauth_creds.lock.stale.*",
	}
	for _, base := range qwenDirSensitiveJSONFiles {
		patterns = append(patterns,
			base,
			base+".*.tmp",
			base+".tmp.*",
			base+".lock",
			base+".lock/",
		)
	}
	return patterns
}

// WorkspaceQwenConfigDiscovery holds workspace-local Qwen config/credential paths and
// workspace-local Qwen home directories discovered through a single pinned *os.Root handle.
type WorkspaceQwenConfigDiscovery struct {
	RelPaths    []string
	HomeRelDirs []string
}

func joinWorkspaceRel(dirRel, leaf string) string {
	if dirRel == "" || dirRel == "." {
		return leaf
	}
	return dirRel + "/" + leaf
}

func splitOSPathSegments(p string) []string {
	if p == "" {
		return nil
	}
	var segs []string
	start := 0
	for i := 0; i < len(p); i++ {
		if os.IsPathSeparator(p[i]) {
			if i > start {
				segs = append(segs, p[start:i])
			}
			start = i + 1
		}
	}
	if start < len(p) {
		segs = append(segs, p[start:])
	}
	return segs
}

func splitSlashRelSegments(rel string) []string {
	if rel == "" || rel == "." {
		return nil
	}
	raw := strings.Split(rel, "/")
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if s == "" || s == "." {
			continue
		}
		out = append(out, s)
	}
	return out
}

func relWithinCleanBase(candidate, base string) (string, bool) {
	if candidate == "" || base == "" {
		return "", false
	}
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(candidate))
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func workspaceRelFromLexicalPath(candidate, absWS, realWS string) (string, bool) {
	if candidate == "" {
		return "", false
	}
	cleanCand := filepath.Clean(candidate)
	if rel, ok := relWithinCleanBase(cleanCand, absWS); ok {
		return rel, true
	}
	if realWS != "" && realWS != absWS {
		if rel, ok := relWithinCleanBase(cleanCand, realWS); ok {
			return rel, true
		}
	}
	return "", false
}

// resolveWorkspaceBounds computes cleaned absWS and realWS for matching external/absolute
// candidates against the workspace root; all workspace-internal traversal still executes
// strictly through the pinned *os.Root handle.
func resolveWorkspaceBounds(workspaceDir string) (absWS, realWS string) {
	if workspaceDir == "" {
		return "", ""
	}
	abs, err := filepath.Abs(workspaceDir)
	if err != nil || abs == "" {
		abs = filepath.Clean(workspaceDir)
	} else {
		abs = filepath.Clean(abs)
	}
	realPath := abs
	if eval, err := filepath.EvalSymlinks(abs); err == nil && eval != "" {
		realPath = filepath.Clean(eval)
	}
	return abs, realPath
}

func readBoundedRegularFileInOpenRoot(dirRoot *os.Root, leaf string, maxBytes int64) ([]byte, error) {
	if dirRoot == nil {
		return nil, os.ErrNotExist
	}
	if leaf == "" || leaf == "." || leaf == ".." || strings.ContainsAny(leaf, "/\x00") {
		return nil, fmt.Errorf("invalid file leaf %q", leaf)
	}
	fi, err := dirRoot.Lstat(leaf)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("file %q is not a regular file", leaf)
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit (%d bytes)", leaf, maxBytes, fi.Size())
	}
	f, err := dirRoot.Open(leaf)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi2, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi2.Mode().IsRegular() || !os.SameFile(fi, fi2) {
		return nil, fmt.Errorf("file %q changed or is not a regular file", leaf)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d byte limit", leaf, maxBytes)
	}
	return data, nil
}

// openRealDirInRoot steps strictly through verified non-symlink directories beneath root using
// chained *os.Root handles.
func openRealDirInRoot(root *os.Root, rel string) (*os.Root, func(), error) {
	if root == nil {
		return nil, nil, os.ErrNotExist
	}
	segs := splitSlashRelSegments(rel)
	if len(segs) == 0 {
		return root, func() {}, nil
	}
	opened := make([]*os.Root, 0, len(segs))
	closeAll := func() {
		for i := len(opened) - 1; i >= 0; i-- {
			_ = opened[i].Close()
		}
	}
	cur := root
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			closeAll()
			return nil, nil, fmt.Errorf("invalid workspace directory segment %q", seg)
		}
		st, err := cur.Lstat(seg)
		if err != nil {
			closeAll()
			return nil, nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			closeAll()
			return nil, nil, fmt.Errorf("refusing symlink directory component %q", seg)
		}
		if !st.IsDir() {
			closeAll()
			return nil, nil, syscall.ENOTDIR
		}
		next, err := cur.OpenRoot(seg)
		if err != nil {
			closeAll()
			return nil, nil, err
		}
		opened = append(opened, next)
		cur = next
	}
	return cur, closeAll, nil
}

// resolveSymlinkTargetInsideWorkspace resolves a symlink target relative to the symlink's parent
// segments inside the workspace. Returns (targetRel, true) if the target stays strictly within
// the workspace, or ("", false) if it escapes outside the workspace.
func resolveSymlinkTargetInsideWorkspace(parentSegs []string, target, absWS, realWS string) (string, bool) {
	if target == "" {
		return "", false
	}
	if filepath.IsAbs(target) {
		return workspaceRelFromLexicalPath(target, absWS, realWS)
	}
	targetSegs := splitOSPathSegments(target)
	combined := append(append([]string(nil), parentSegs...), targetSegs...)
	var stack []string
	for _, s := range combined {
		switch s {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				return "", false
			}
			stack = stack[:len(stack)-1]
		default:
			stack = append(stack, s)
		}
	}
	if len(stack) == 0 {
		return ".", true
	}
	return strings.Join(stack, "/"), true
}

const maxWorkspaceSymlinkHops = 40

// resolveWorkspaceLocalHomeInRoot walks a lexically workspace-local Qwen home directory (rel,
// either "." or "a/b/c") strictly through the pinned *os.Root workspace handle.
//   - If a component is a symlink resolving strictly inside workDir, both the symlink path
//     (in linkEntries) and the workspace-local target directory (resolvedRel) are returned.
//   - If a symlink escapes outside workDir, loops, or points to a non-directory, an explicit
//     error is returned so callers refuse publication rather than silently dropping or modifying
//     external files.
//   - If a component does not exist yet (ENOENT), exists=false and the intended workspace-local
//     resolvedRel is still returned so persistent Git exclusion rules can be installed ahead of
//     runtime creation.
func resolveWorkspaceLocalHomeInRoot(root *os.Root, absWS, realWS, rel string) (resolvedRel string, exists bool, linkEntries []string, err error) {
	if root == nil {
		return "", false, nil, nil
	}
	curSegs := splitSlashRelSegments(rel)
	linkSeen := map[string]bool{}
	hops := 0

	for {
		if len(curSegs) == 0 {
			return ".", true, linkEntries, nil
		}
		opened := make([]*os.Root, 0, len(curSegs))
		closeAll := func() {
			for i := len(opened) - 1; i >= 0; i-- {
				_ = opened[i].Close()
			}
		}
		cur := root
		restarted := false
		for i := 0; i < len(curSegs); i++ {
			seg := curSegs[i]
			st, lerr := cur.Lstat(seg)
			if lerr != nil {
				closeAll()
				if isPathNotExistOrNotDir(lerr) {
					return strings.Join(curSegs, "/"), false, linkEntries, nil
				}
				return "", false, nil, lerr
			}
			if st.Mode()&os.ModeSymlink != 0 {
				linkRel := strings.Join(curSegs[:i+1], "/")
				if !linkSeen[linkRel] {
					linkSeen[linkRel] = true
					linkEntries = append(linkEntries, linkRel)
				}
				hops++
				if hops > maxWorkspaceSymlinkHops {
					closeAll()
					return "", false, nil, fmt.Errorf("refusing workspace-local Qwen home symlink loop at %q", linkRel)
				}
				target, rerr := cur.Readlink(seg)
				closeAll()
				if rerr != nil {
					return "", false, nil, fmt.Errorf("readlink workspace-local Qwen home %q: %w", linkRel, rerr)
				}
				targetRel, inside := resolveSymlinkTargetInsideWorkspace(curSegs[:i], target, absWS, realWS)
				if !inside {
					return "", false, nil, fmt.Errorf("refusing workspace-local Qwen home symlink %q escaping workspace", linkRel)
				}
				nextSegs := append(splitSlashRelSegments(targetRel), curSegs[i+1:]...)
				curSegs = nextSegs
				restarted = true
				break
			}
			if !st.IsDir() {
				closeAll()
				if len(linkEntries) > 0 {
					return "", false, nil, fmt.Errorf("refusing workspace-local Qwen home symlink %q targeting non-directory %q", linkEntries[0], strings.Join(curSegs[:i+1], "/"))
				}
				return "", false, nil, nil
			}
			if i+1 < len(curSegs) {
				next, oerr := cur.OpenRoot(seg)
				if oerr != nil {
					closeAll()
					if isPathNotExistOrNotDir(oerr) {
						return strings.Join(curSegs, "/"), false, linkEntries, nil
					}
					return "", false, nil, oerr
				}
				opened = append(opened, next)
				cur = next
			}
		}
		if restarted {
			continue
		}
		closeAll()
		return strings.Join(curSegs, "/"), true, linkEntries, nil
	}
}

func resolveExternalParentIntoWorkspace(root *os.Root, realWS, externalParent, leaf string) (string, bool, error) {
	if realWS == "" || externalParent == "" {
		return "", false, nil
	}
	realParent, err := filepath.EvalSymlinks(externalParent)
	if err != nil {
		if isPathNotExistOrNotDir(err) {
			return "", false, nil
		}
		return "", false, nil
	}
	relParent, inside := relWithinCleanBase(realParent, realWS)
	if !inside {
		return "", false, nil
	}
	if root != nil && relParent != "." {
		_, closeDir, oerr := openRealDirInRoot(root, relParent)
		if oerr != nil {
			if isPathNotExistOrNotDir(oerr) {
				return "", false, nil
			}
			return "", false, oerr
		}
		closeDir()
	}
	rel := joinWorkspaceRel(relParent, leaf)
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return "", false, nil
	}
	return rel, true, nil
}

func stripUncleanedWorkspacePrefix(raw, wsBase string) (string, bool) {
	if raw == "" || wsBase == "" {
		return "", false
	}
	cleanBase := filepath.Clean(wsBase)
	if len(raw) <= len(cleanBase) {
		return "", false
	}
	prefix := raw[:len(cleanBase)]
	if runtime.GOOS == "windows" {
		if !strings.EqualFold(filepath.Clean(prefix), cleanBase) {
			return "", false
		}
	} else if prefix != cleanBase {
		return "", false
	}
	if !os.IsPathSeparator(raw[len(cleanBase)]) {
		return "", false
	}
	return raw[len(cleanBase)+1:], true
}

// workspaceLocalLiteralRelFileInRoot resolves a literal file override path (such as
// QWEN_CODE_SYSTEM_SETTINGS_PATH, QWEN_CODE_SYSTEM_DEFAULTS_PATH, or
// QWEN_CODE_TRUSTED_FOLDERS_PATH) using OS-kernel filesystem semantics — NEVER lexically
// collapsing ".." past a missing intermediate directory and NEVER trimming whitespace from
// literal filenames — while anchoring all workspace-internal traversal strictly to root.
func workspaceLocalLiteralRelFileInRoot(root *os.Root, absWS, realWS, rawCandidate string) (string, bool, error) {
	if root == nil || rawCandidate == "" {
		return "", false, nil
	}
	relRaw := rawCandidate
	if filepath.IsAbs(rawCandidate) {
		if stripped, ok := stripUncleanedWorkspacePrefix(rawCandidate, absWS); ok {
			relRaw = stripped
		} else if realWS != "" && realWS != absWS {
			if stripped, ok := stripUncleanedWorkspacePrefix(rawCandidate, realWS); ok {
				relRaw = stripped
			} else {
				parentDir, leaf, ok := splitUncleanedParentAndLeaf(rawCandidate)
				if !ok {
					return "", false, nil
				}
				return resolveExternalParentIntoWorkspace(root, realWS, parentDir, leaf)
			}
		} else {
			parentDir, leaf, ok := splitUncleanedParentAndLeaf(rawCandidate)
			if !ok {
				return "", false, nil
			}
			return resolveExternalParentIntoWorkspace(root, realWS, parentDir, leaf)
		}
	}

	parentPart, leaf, ok := splitUncleanedParentAndLeaf(relRaw)
	if !ok {
		return "", false, nil
	}
	var pending []string
	if parentPart != "." {
		pending = splitOSPathSegments(parentPart)
	}

	var (
		curStack  []string
		openRoots []*os.Root
		hops      int
	)
	closeAll := func() {
		for i := len(openRoots) - 1; i >= 0; i-- {
			_ = openRoots[i].Close()
		}
		openRoots = nil
	}
	defer closeAll()

	curRoot := func() *os.Root {
		if len(openRoots) == 0 {
			return root
		}
		return openRoots[len(openRoots)-1]
	}

	for idx := 0; idx < len(pending); idx++ {
		seg := pending[idx]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(curStack) > 0 {
				curStack = curStack[:len(curStack)-1]
				last := openRoots[len(openRoots)-1]
				openRoots = openRoots[:len(openRoots)-1]
				_ = last.Close()
				continue
			}
			// Stepped above workspace root: hand the remaining external uncleaned path to kernel
			// resolution only to detect whether it re-enters realWS.
			rest := pending[idx:]
			extParent := absWS
			for _, r := range rest {
				extParent = joinUncleanedPath(extParent, r)
			}
			return resolveExternalParentIntoWorkspace(root, realWS, extParent, leaf)
		}

		cr := curRoot()
		st, lerr := cr.Lstat(seg)
		if lerr != nil {
			if isPathNotExistOrNotDir(lerr) {
				return "", false, nil
			}
			return "", false, lerr
		}
		if st.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxWorkspaceSymlinkHops {
				return "", false, fmt.Errorf("refusing symlink loop in workspace literal config path %q", rawCandidate)
			}
			target, rerr := cr.Readlink(seg)
			if rerr != nil {
				return "", false, rerr
			}
			rest := pending[idx+1:]
			targetRel, inside := resolveSymlinkTargetInsideWorkspace(curStack, target, absWS, realWS)
			if !inside {
				var extBase string
				if filepath.IsAbs(target) {
					extBase = target
				} else {
					curHostDir := absWS
					for _, s := range curStack {
						curHostDir = filepath.Join(curHostDir, s)
					}
					extBase = joinUncleanedPath(curHostDir, target)
				}
				for _, r := range rest {
					extBase = joinUncleanedPath(extBase, r)
				}
				return resolveExternalParentIntoWorkspace(root, realWS, extBase, leaf)
			}
			closeAll()
			curStack = nil
			pending = append(splitSlashRelSegments(targetRel), rest...)
			idx = -1
			continue
		}
		if !st.IsDir() {
			return "", false, nil
		}
		next, oerr := cr.OpenRoot(seg)
		if oerr != nil {
			if isPathNotExistOrNotDir(oerr) {
				return "", false, nil
			}
			return "", false, oerr
		}
		curStack = append(curStack, seg)
		openRoots = append(openRoots, next)
	}

	rel := joinWorkspaceRel(strings.Join(curStack, "/"), leaf)
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return "", false, nil
	}
	return rel, true, nil
}

// resolveQwenHomeLexical matches Qwen 0.29.5 Storage.getGlobalQwenDir() + Storage.resolvePath:
// resolves QWEN_HOME lexically against absWS (expanding ~ and resolving relative paths with
// filepath.Clean, matching Node's path.resolve(cwd, dir)), or ~/.qwen when QWEN_HOME is empty.
func resolveQwenHomeLexical(env map[string]string, absWS string) string {
	if v := env["QWEN_HOME"]; v != "" {
		p := v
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
			if absWS != "" {
				return filepath.Clean(filepath.Join(absWS, p))
			}
			if abs, err := filepath.Abs(p); err == nil {
				return filepath.Clean(abs)
			}
		}
		return filepath.Clean(p)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Clean(filepath.Join(home, ".qwen"))
}

func scanSensitiveEntriesInRoot(root *os.Root, relDir string, seen map[string]bool) error {
	dirRoot, closeDir, oerr := openRealDirInRoot(root, relDir)
	if oerr != nil {
		if isPathNotExistOrNotDir(oerr) {
			return nil
		}
		return oerr
	}
	defer closeDir()

	df, ferr := dirRoot.Open(".")
	if ferr != nil {
		if isPathNotExistOrNotDir(ferr) {
			return nil
		}
		return ferr
	}
	entries, rerr := df.ReadDir(-1)
	_ = df.Close()
	if rerr != nil {
		if isPathNotExistOrNotDir(rerr) {
			return nil
		}
		return rerr
	}
	for _, e := range entries {
		if IsQwenSensitiveConfigFileName(e.Name()) {
			seen[joinWorkspaceRel(relDir, e.Name())] = true
		}
	}
	return nil
}

func collectQwenWorkspaceLocalConfigInRoot(root *os.Root, absWS, realWS string, procEnv, bootEnv map[string]string, extraEnvFiles []string) (WorkspaceQwenConfigDiscovery, error) {
	if root == nil {
		return WorkspaceQwenConfigDiscovery{}, nil
	}

	seen := map[string]bool{}
	seenHomes := map[string]bool{}

	addHome := func(relDir string) {
		if relDir == "" {
			relDir = "."
		}
		seenHomes[relDir] = true
	}

	addLiteralFile := func(rawCandidate string) error {
		rel, ok, aerr := workspaceLocalLiteralRelFileInRoot(root, absWS, realWS, rawCandidate)
		if aerr != nil {
			return aerr
		}
		if ok {
			seen[rel] = true
		}
		return nil
	}

	// Default workspace .qwen home (handling workspace-internal symlinks and refusing escapes).
	qwenResolved, qwenExists, qwenLinks, qerr := resolveWorkspaceLocalHomeInRoot(root, absWS, realWS, ".qwen")
	if qerr != nil {
		return WorkspaceQwenConfigDiscovery{}, qerr
	}
	for _, linkRel := range qwenLinks {
		if linkRel != "" && linkRel != "." {
			seen[linkRel] = true
		}
	}
	if qwenResolved != "" {
		addHome(qwenResolved)
		for _, base := range qwenDirFixedSensitiveFiles {
			seen[joinWorkspaceRel(qwenResolved, base)] = true
		}
		if qwenExists {
			if err := scanSensitiveEntriesInRoot(root, qwenResolved, seen); err != nil {
				return WorkspaceQwenConfigDiscovery{}, err
			}
		}
	}
	addHome(".qwen")
	for _, base := range qwenDirFixedSensitiveFiles {
		seen[joinWorkspaceRel(".qwen", base)] = true
	}
	seen[".env"] = true

	// Global Qwen homes (both initial procEnv and bootEnv after .env QWEN_HOME redirection),
	// resolved using Qwen 0.29.5 Storage.resolvePath lexical semantics and classified through
	// the pinned *os.Root workspace handle.
	type envView struct {
		env map[string]string
	}
	seenLexDirs := map[string]bool{}
	for _, view := range []envView{{procEnv}, {bootEnv}} {
		lexDir := resolveQwenHomeLexical(view.env, absWS)
		if lexDir == "" || seenLexDirs[lexDir] {
			continue
		}
		seenLexDirs[lexDir] = true

		relCandidate, inside := workspaceRelFromLexicalPath(lexDir, absWS, realWS)
		if !inside {
			continue
		}
		resolvedRel, exists, linkEntries, rerr := resolveWorkspaceLocalHomeInRoot(root, absWS, realWS, relCandidate)
		if rerr != nil {
			return WorkspaceQwenConfigDiscovery{}, rerr
		}
		for _, linkRel := range linkEntries {
			if linkRel != "" && linkRel != "." {
				seen[linkRel] = true
			}
		}
		if resolvedRel == "" {
			continue
		}
		addHome(resolvedRel)
		for _, base := range qwenDirFixedSensitiveFiles {
			seen[joinWorkspaceRel(resolvedRel, base)] = true
		}
		if exists {
			if err := scanSensitiveEntriesInRoot(root, resolvedRel, seen); err != nil {
				return WorkspaceQwenConfigDiscovery{}, err
			}
		}

		// When QWEN_HOME is unset, Qwen also checks dirname(globalDir)/.env (usually ~/.env);
		// strict containment ensures this is included only if HOME itself is inside workDir.
		if view.env["QWEN_HOME"] == "" && resolvedRel != "." {
			parentRel := path.Dir(resolvedRel)
			if parentRel == "." {
				seen[".env"] = true
			} else if parentRel != "" && parentRel != ".." && !strings.HasPrefix(parentRel, "../") {
				seen[parentRel+"/.env"] = true
			}
		}
	}

	// Explicit system settings, system defaults (including derived sibling), and trusted folders
	// overrides retain OS-kernel filesystem semantics (never lexically collapsing missing dirs).
	sysRaw := getQwenSystemSettingsRawPath(procEnv)
	if err := addLiteralFile(sysRaw); err != nil {
		return WorkspaceQwenConfigDiscovery{}, err
	}
	defRaw := procEnv["QWEN_CODE_SYSTEM_DEFAULTS_PATH"]
	if defRaw == "" {
		defRaw = filepath.Join(nodePathDirname(sysRaw), "system-defaults.json")
	}
	if err := addLiteralFile(defRaw); err != nil {
		return WorkspaceQwenConfigDiscovery{}, err
	}
	if tf := procEnv["QWEN_CODE_TRUSTED_FOLDERS_PATH"]; tf != "" {
		if err := addLiteralFile(tf); err != nil {
			return WorkspaceQwenConfigDiscovery{}, err
		}
	}
	if tf := bootEnv["QWEN_CODE_TRUSTED_FOLDERS_PATH"]; tf != "" {
		if err := addLiteralFile(tf); err != nil {
			return WorkspaceQwenConfigDiscovery{}, err
		}
	}

	for _, envFile := range extraEnvFiles {
		if err := addLiteralFile(envFile); err != nil {
			return WorkspaceQwenConfigDiscovery{}, err
		}
	}

	var disc WorkspaceQwenConfigDiscovery
	if len(seen) > 0 {
		disc.RelPaths = make([]string, 0, len(seen))
		for rel := range seen {
			disc.RelPaths = append(disc.RelPaths, rel)
		}
		sort.Strings(disc.RelPaths)
	}
	if len(seenHomes) > 0 {
		disc.HomeRelDirs = make([]string, 0, len(seenHomes))
		for h := range seenHomes {
			disc.HomeRelDirs = append(disc.HomeRelDirs, h)
		}
		sort.Strings(disc.HomeRelDirs)
	}
	return disc, nil
}

// DiscoverWorkspaceLocalQwenConfigInRoot returns workspace-local Qwen config/credential paths
// and workspace-local Qwen home directories strictly inside the pinned *os.Root workspace
// handle, propagating bootstrap .env read errors, symlink-escape refusals, and directory
// enumeration errors so callers fail closed.
func DiscoverWorkspaceLocalQwenConfigInRoot(root *os.Root, workspaceDir string) (WorkspaceQwenConfigDiscovery, error) {
	if root == nil || workspaceDir == "" {
		return WorkspaceQwenConfigDiscovery{}, nil
	}
	absWS, realWS := resolveWorkspaceBounds(workspaceDir)
	procEnv := snapshotProcessEnv()
	bootEnv, bootErr := preResolveQwenHomeEnvBootInRoot(root, absWS, realWS, procEnv)
	if bootErr != nil {
		return WorkspaceQwenConfigDiscovery{}, bootErr
	}
	return collectQwenWorkspaceLocalConfigInRoot(root, absWS, realWS, procEnv, bootEnv, nil)
}

// DiscoverWorkspaceLocalQwenConfigRelPaths returns sorted, slash-normalized relative paths
// strictly inside workspaceDir corresponding to Qwen settings, dotenv, folder-trust, and
// credential cache files consulted for workspaceDir under the current process environment.
// Discovery is anchored to an os.OpenRoot handle and returns any non-ErrNotExist/non-ENOTDIR
// filesystem error so callers fail closed rather than publishing unscrubbed workspaces.
func DiscoverWorkspaceLocalQwenConfigRelPaths(workspaceDir string) ([]string, error) {
	if workspaceDir == "" {
		return nil, nil
	}
	absWS, _ := resolveWorkspaceBounds(workspaceDir)
	root, err := os.OpenRoot(absWS)
	if err != nil {
		if isPathNotExistOrNotDir(err) {
			return nil, nil
		}
		return nil, err
	}
	defer root.Close()
	disc, err := DiscoverWorkspaceLocalQwenConfigInRoot(root, absWS)
	if err != nil {
		return nil, err
	}
	return disc.RelPaths, nil
}

// QwenWorkspaceLocalConfigRelPaths returns sorted, slash-normalized relative paths strictly
// inside workspaceDir corresponding to Qwen settings, dotenv, folder-trust, and credential
// cache files consulted for workspaceDir under the current process environment. External paths
// outside workspaceDir are never returned.
func QwenWorkspaceLocalConfigRelPaths(workspaceDir string) []string {
	paths, err := DiscoverWorkspaceLocalQwenConfigRelPaths(workspaceDir)
	if err != nil {
		return nil
	}
	return paths
}

func loadSettingsLayerJSON(filePath string) (*orderedJSONObj, bool, error) {
	raw, err := readBoundedRegularFileAtPath(filePath, maxQwenSettingsFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	obj, err := parseOrderedJSONObject(sanitizeJSONC(raw))
	if err != nil {
		return nil, false, err
	}
	return obj, true, nil
}

// LoadEffectiveQwenSettingsInRoot loads Qwen Code's effective settings anchored to a pinned
// *os.Root workspace handle (when root is non-nil), propagating workspace-local bootstrap .env
// and config discovery errors onto QwenSettings.WorkspaceDiscoveryErr so callers fail closed.
func LoadEffectiveQwenSettingsInRoot(root *os.Root, workspaceDir string) (QwenSettings, error) {
	var (
		absWS     string
		realWS    string
		localRoot = root
		closeRoot func()
	)
	ws := strings.TrimSpace(workspaceDir)
	if ws != "" {
		absWS, realWS = resolveWorkspaceBounds(ws)
		if localRoot == nil {
			if r, err := os.OpenRoot(absWS); err == nil {
				localRoot = r
				closeRoot = func() { _ = r.Close() }
			}
		}
	}
	if closeRoot != nil {
		defer closeRoot()
	}

	procEnv := snapshotProcessEnv()
	bootEnv, bootLocalErr := preResolveQwenHomeEnvBootInRoot(localRoot, absWS, realWS, procEnv)
	globalDir := resolveGlobalQwenDirFromEnv(bootEnv, workspaceDir)
	homeEnvFallback, fallbackLocalErr := loadQwenHomeEnvFallbackInRoot(localRoot, absWS, realWS, globalDir, bootEnv)

	systemSettingsPath := getQwenSystemSettingsPathWithCWD(procEnv, workspaceDir)
	systemDefaultsPath := getQwenSystemDefaultsPathWithCWD(procEnv, workspaceDir)
	userSettingsPath := ""
	if globalDir != "" {
		userSettingsPath = filepath.Join(globalDir, "settings.json")
	}

	earlySnap := QwenSettings{
		WorkspaceDiscoveryErr: errors.Join(bootLocalErr, fallbackLocalErr),
	}

	systemObj, hasSystem, err := loadSettingsLayerJSON(systemSettingsPath)
	if err != nil {
		return earlySnap, err
	}
	systemDefaultsObj, hasSystemDefaults, err := loadSettingsLayerJSON(systemDefaultsPath)
	if err != nil {
		return earlySnap, err
	}
	userObj, hasUser, err := loadSettingsLayerJSON(userSettingsPath)
	if err != nil {
		return earlySnap, err
	}

	var wsObj *orderedJSONObj
	hasWS := false
	workspaceActive := false
	if ws != "" {
		canonWS := canonicalQwenTrustPath(ws, "")
		canonHome := ""
		if home, herr := os.UserHomeDir(); herr == nil && home != "" {
			canonHome = canonicalQwenTrustPath(home, "")
		}
		canonGlobal := canonicalQwenTrustPath(globalDir, ws)
		sameAsGlobal := canonWS != "" && canonGlobal != "" && filepath.Clean(filepath.Join(canonWS, ".qwen")) == canonGlobal
		if canonWS != "" && canonWS != canonHome && !sameAsGlobal {
			workspaceActive = true
			raw, rerr := tasks.ReadBoundedRegularFileInDir(ws, ".qwen/settings.json", maxQwenSettingsFileBytes)
			if rerr == nil {
				wsObj, err = parseOrderedJSONObject(sanitizeJSONC(raw))
				if err != nil {
					return earlySnap, err
				}
				hasWS = true
			} else if !errors.Is(rerr, os.ErrNotExist) {
				return earlySnap, rerr
			}
		}
	}

	if systemObj != nil {
		systemObj = resolveEnvVarsInOrderedJSONValue(systemObj, bootEnv, homeEnvFallback).(*orderedJSONObj)
	}
	if systemDefaultsObj != nil {
		systemDefaultsObj = resolveEnvVarsInOrderedJSONValue(systemDefaultsObj, bootEnv, homeEnvFallback).(*orderedJSONObj)
	}
	if userObj != nil {
		userObj = resolveEnvVarsInOrderedJSONValue(userObj, bootEnv, homeEnvFallback).(*orderedJSONObj)
	}
	if wsObj != nil {
		wsObj = resolveEnvVarsInOrderedJSONValue(wsObj, bootEnv, homeEnvFallback).(*orderedJSONObj)
	}

	trustCheckObj := mergeOrderedJSONObjects(systemDefaultsObj, userObj, systemObj)
	folderTrustEnabled := folderTrustEnabledFromJSON(trustCheckObj)

	isTrusted := false
	if ws != "" {
		isTrusted = isQwenWorkspaceTrustedWithEnv(ws, globalDir, folderTrustEnabled, bootEnv)
	}

	var safeWorkspaceObj *orderedJSONObj
	if workspaceActive && isTrusted && wsObj != nil {
		safeWorkspaceObj = stripWorkspaceRestrictedJSON(wsObj)
	} else {
		hasWS = false
	}

	mergedObj := mergeOrderedJSONObjects(systemDefaultsObj, userObj, safeWorkspaceObj, systemObj)

	var effective QwenSettings
	mergedBytes, err := marshalOrderedJSON(mergedObj)
	if err != nil {
		return earlySnap, err
	}
	if err := json.Unmarshal(mergedBytes, &effective); err != nil {
		return earlySnap, err
	}

	var (
		foundEnvFiles   []string
		overlayLocalErr error
	)
	effective.envOverlay, foundEnvFiles, overlayLocalErr = buildEffectiveQwenEnvOverlay(localRoot, absWS, realWS, effective, workspaceDir, globalDir, folderTrustEnabled, isTrusted, procEnv, bootEnv)
	effective.envLoaded = true
	effective.globalQwenDir = globalDir
	disc, discErr := collectQwenWorkspaceLocalConfigInRoot(localRoot, absWS, realWS, procEnv, bootEnv, foundEnvFiles)
	effective.WorkspaceLocalConfigRelPaths = disc.RelPaths
	effective.WorkspaceLocalHomeRelDirs = disc.HomeRelDirs
	effective.WorkspaceDiscoveryErr = errors.Join(bootLocalErr, fallbackLocalErr, overlayLocalErr, discErr)

	if !hasSystem && !hasSystemDefaults && !hasUser && !hasWS {
		return effective, os.ErrNotExist
	}
	return effective, nil
}

// LoadEffectiveQwenSettings loads Qwen Code's effective settings matching Qwen 0.29.5
// readSettingsLayers + isWorkspaceTrusted + mergeSettings + loadEnvironment:
//  1. Bootstraps home .env overrides into a non-mutating environment view.
//  2. Loads all 4 settings layers using bounded nonblocking regular-file reads:
//     systemDefaults, user, workspace, and system (honoring QWEN_CODE_SYSTEM_DEFAULTS_PATH
//     and QWEN_CODE_SYSTEM_SETTINGS_PATH).
//  3. Interpolates $VAR / ${VAR} in each layer with home .env fallback and process env.
//  4. Evaluates folder trust from merged (systemDefaults < user < system) settings.
//  5. Merges systemDefaults < user < (safeWorkspace when trusted, else {}) < system using
//     Qwen's exact recursive merge (preserving explicit "", null, and ECMA-262 key ordering).
//  6. Captures Qwen's effective environment (.env files + settings.env) onto the returned
//     QwenSettings snapshot (even when no settings.json exists and os.ErrNotExist is returned).
func LoadEffectiveQwenSettings(workspaceDir string) (QwenSettings, error) {
	return LoadEffectiveQwenSettingsInRoot(nil, workspaceDir)
}

// ReadQwenSettingsWithCWD loads the effective Qwen Code JSONC settings (system defaults,
// user settings, trusted workspace .qwen/settings.json, and system settings) using bounded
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

// resolveProviderProtocolRaw matches Qwen 0.29.5 resolveProviderProtocol verbatim,
// returning the validated protocol for providerID (including qwen-oauth mappings).
func resolveProviderProtocolRaw(providerID string, providerProtocol map[string]string) string {
	if mapped, ok := providerProtocol[providerID]; ok {
		if !isKnownQwenProtocol(mapped) {
			return ""
		}
		return mapped
	}
	if isKnownQwenProtocol(providerID) {
		return providerID
	}
	return ""
}

// resolveProviderProtocol checks explicit providerProtocol[providerID] FIRST; only if providerID
// is not an explicit key in providerProtocol does it check whether providerID itself is a built-in auth type.
func resolveProviderProtocol(providerID string, providerProtocol map[string]string) string {
	mapped := resolveProviderProtocolRaw(providerID, providerProtocol)
	if mapped == "" {
		return ""
	}
	// Qwen ignores custom providerProtocol mappings to qwen-oauth when providerID != "qwen-oauth".
	if mapped == "qwen-oauth" && providerID != "qwen-oauth" {
		return ""
	}
	return mapped
}

// resolveModelProtocolStrict matches Qwen 0.29.5 resolveModelProtocol:
// returns an error when model is null (mirroring JS TypeError reading model.wireApi) or when
// wireApi is explicitly present with an invalid value or on a non-OpenAI-compatible protocol.
// Non-null non-object primitives/arrays have model.wireApi === undefined in JS and return base.
func resolveModelProtocolStrict(providerID string, model QwenModelProvider, providerProtocol map[string]string) (string, error) {
	base := resolveProviderProtocolRaw(providerID, providerProtocol)
	if base == "" {
		return "", nil
	}
	if model.IsNull {
		return "", fmt.Errorf("null model entry in provider %q", providerID)
	}
	if model.IsNonObject {
		return base, nil
	}
	wireSet := model.WireAPISet || model.WireAPI != ""
	if !wireSet {
		return base, nil
	}
	if model.WireAPIInvalid || (model.WireAPI != "chat-completions" && model.WireAPI != "responses") {
		return "", fmt.Errorf("invalid wireApi for provider %q", providerID)
	}
	if base != "openai" && base != "openai-responses" {
		return "", fmt.Errorf("wireApi is only supported for OpenAI-compatible models (provider %q uses %q)", providerID, base)
	}
	if model.WireAPI == "responses" {
		return "openai-responses", nil
	}
	return "openai", nil
}

// tryResolveModelProtocol matches Qwen 0.29.5 tryResolveModelProtocol / resolveModelProtocol:
//   - If protocol is unknown or model is null, returns "".
//   - If wireApi is omitted (absent), returns protocol.
//   - If wireApi is explicitly present (including "", null, or non-string), it MUST be
//     "chat-completions" or "responses", AND protocol MUST be "openai" or "openai-responses".
//   - Returns "openai-responses" for wireApi=="responses", else "openai".
func tryResolveModelProtocol(providerID string, model QwenModelProvider, providerProtocol map[string]string) string {
	if resolveProviderProtocol(providerID, providerProtocol) == "" {
		return ""
	}
	proto, err := resolveModelProtocolStrict(providerID, model, providerProtocol)
	if err != nil {
		return ""
	}
	return proto
}

// isQwenDiscoveryModelSelectable reports whether a saved or environment model ID is selectable
// under selectedAuth matching Qwen 0.29.5 resolveCliGenerationConfig:
//   - Under openai / openai-responses, strict protocol validation rejects invalid wireApi or
//     null provider entries across modelProviders.
//   - Under non-OpenAI protocols (e.g. anthropic), invalid provider entries are ignored and
//     selection succeeds via env, settings, or default routes.
func isQwenDiscoveryModelSelectable(settings QwenSettings, selectedAuth, modelID string) bool {
	if strings.TrimSpace(modelID) == "" {
		return false
	}
	if selectedAuth == "" {
		selectedAuth = "openai"
	}
	_, err := resolveModelSelectionAuthType(selectedAuth, modelID, false, settings)
	return err == nil
}

func resolveQwenSelectedAuthType(settings QwenSettings) string {
	rawAuthType, _ := settings.lookupEnv("QWEN_AUTH_TYPE")
	authType := strings.TrimSpace(rawAuthType)
	if authType == "" {
		return "openai"
	}
	return authType
}

// CollectQwenProviderModels returns all object models in settings.ModelProviders whose resolved
// protocol equals protocol, skipping null and non-object entries and preserving exact JSON order.
func CollectQwenProviderModels(settings QwenSettings, protocol string) []QwenModelProvider {
	if len(settings.ModelProviders) == 0 {
		return nil
	}
	var out []QwenModelProvider
	for _, named := range settings.ModelProviders {
		for _, m := range named.Models {
			if m.IsNull || m.IsNonObject {
				continue
			}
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

func resolveModelSelectionAuthType(selectedAuthType, resolvedModel string, resolvedFromSettings bool, settings QwenSettings) (string, error) {
	if resolvedModel == "" || (selectedAuthType != "openai" && selectedAuthType != "openai-responses") {
		return selectedAuthType, nil
	}
	type candidate struct {
		model    QwenModelProvider
		authType string
	}
	var candidates []candidate
	for _, named := range settings.ModelProviders {
		providerProto := resolveProviderProtocolRaw(named.ProviderID, settings.ProviderProtocol)
		for _, m := range named.Models {
			protocol, err := resolveModelProtocolStrict(named.ProviderID, m, settings.ProviderProtocol)
			if err != nil {
				return "", err
			}
			if m.IsNull {
				// Even when protocol == "", Qwen 0.29.5 accesses model.id and throws TypeError on null.
				return "", fmt.Errorf("null model entry in provider %q", named.ProviderID)
			}
			if m.IsNonObject {
				continue
			}
			if m.ID != resolvedModel || protocol == "" {
				continue
			}
			wireSet := m.WireAPISet || m.WireAPI != ""
			if protocol == selectedAuthType ||
				((wireSet || providerProto == "openai-responses") &&
					(protocol == "openai" || protocol == "openai-responses")) {
				candidates = append(candidates, candidate{model: m, authType: protocol})
			}
		}
	}
	if len(candidates) == 0 {
		return selectedAuthType, nil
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
			return preferred(exact).authType, nil
		}
	}
	return preferred(candidates).authType, nil
}

// isECMAScriptWhiteSpace matches ECMA-262 §12.2 WhiteSpace and §12.3 LineTerminator
// verbatim (the exact set stripped by JavaScript String.prototype.trim()). It includes
// U+FEFF and all Unicode Space_Separator (Zs) code points, and explicitly excludes U+0085
// (NEL), which Go's unicode.IsSpace treats as whitespace.
func isECMAScriptWhiteSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', '\u00A0', '\u2028', '\u2029', '\uFEFF':
		return true
	}
	return unicode.Is(unicode.Zs, r)
}

// isQwenStringPresent matches Qwen Code 0.29.5's isValuePresent(value) helper
// (typeof value === "string" && value.trim() !== ""), treating exact ECMA-262 whitespace
// (including U+FEFF, excluding U+0085) as blank while allowing callers to preserve the raw
// value (including trailing U+00A0 or U+0085) verbatim.
func isQwenStringPresent(s string) bool {
	for _, r := range s {
		if !isECMAScriptWhiteSpace(r) {
			return true
		}
	}
	return false
}

// ResolveQwenActiveEndpointWithCWD reads effective Qwen settings relative to cwd and resolves the active endpoint.
func ResolveQwenActiveEndpointWithCWD(requestedModel, cwd string) (authType, modelID, baseURL string, hasBaseURL bool) {
	settings, _ := LoadEffectiveQwenSettings(cwd)
	return ResolveQwenActiveEndpoint(requestedModel, settings)
}

// ResolveQwenActiveEndpoint resolves Qwen Code's active authType, modelID, and API baseURL
// matching Qwen 0.29.5 resolveCliGenerationConfig:
//   - selectedAuthType: QWEN_AUTH_TYPE (from effective env), else "openai".
//   - qwen-oauth / qwen-subscription: fixed remote endpoint.
//   - modelID: requestedModel (CLI --model) -> stripRuntimeSnapshotPrefix(settings.model.name) -> auth-specific env vars.
//   - authType: resolveModelSelectionAuthType switches between openai and openai-responses when needed,
//     failing fast without fallback if protocol validation throws on any provider entry.
//   - provider lookup: exact case-sensitive entry.ID == modelID in JSON declaration order,
//     disambiguating duplicates by saved settings.model.baseUrl when model came from settings.
//   - baseURL: matched provider baseUrl -> auth-specific env baseUrl -> settings.security.auth.baseUrl.
func ResolveQwenActiveEndpoint(requestedModel string, settings QwenSettings) (authType, modelID, baseURL string, hasBaseURL bool) {
	selectedAuthType := resolveQwenSelectedAuthType(settings)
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
			if rawVal, ok := settings.lookupEnv(envKey); ok {
				if v := strings.TrimSpace(rawVal); v != "" {
					modelID = v
					break
				}
			}
		}
	}

	authType, err := resolveModelSelectionAuthType(selectedAuthType, modelID, resolvedFromSettings, settings)
	if err != nil {
		return "", "", "", false
	}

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
			if isQwenStringPresent(matched.BaseURL) {
				return authType, modelID, matched.BaseURL, true
			}
		}
	}

	if baseEnv := qwenAuthEnvBaseURLVar(authType); baseEnv != "" {
		if rawVal, ok := settings.lookupEnv(baseEnv); ok {
			if isQwenStringPresent(rawVal) {
				return authType, modelID, rawVal, true
			}
		}
	}

	if isQwenStringPresent(settings.Security.Auth.BaseURL) {
		return authType, modelID, settings.Security.Auth.BaseURL, true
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
