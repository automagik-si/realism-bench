package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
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

// preResolveQwenHomeEnvBoot matches Qwen 0.29.5 preResolveHomeEnvOverrides without mutating
// process env: returns a cloned bootEnv overlaid with bootstrap keys from <globalQwenDir>/.env
// (and ~/.env when QWEN_HOME is unset), following QWEN_HOME redirection once if discovered.
func preResolveQwenHomeEnvBoot(procEnv map[string]string, cwd string) map[string]string {
	bootEnv := cloneEnvMap(procEnv)
	allSet := true
	for _, key := range qwenHomeEnvBootstrapKeys {
		if bootEnv[key] == "" {
			allSet = false
			break
		}
	}
	if allSet {
		return bootEnv
	}

	readInto := func(dir string) {
		if strings.TrimSpace(dir) == "" {
			return
		}
		raw, err := tasks.ReadBoundedRegularFileInDir(dir, ".env", maxQwenEnvFileBytes)
		if err != nil {
			return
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
	}

	initialQwenHome := bootEnv["QWEN_HOME"]
	initialQwenDir := resolveGlobalQwenDirFromEnv(bootEnv, cwd)
	if initialQwenDir != "" {
		readInto(initialQwenDir)
		if strings.TrimSpace(initialQwenHome) == "" {
			if parent := filepath.Dir(initialQwenDir); parent != "" && parent != initialQwenDir {
				readInto(parent)
			}
		}
	}

	if discovered := bootEnv["QWEN_HOME"]; discovered != "" && discovered != initialQwenHome {
		discoveredDir := resolveGlobalQwenDirFromEnv(bootEnv, cwd)
		if discoveredDir != "" && discoveredDir != initialQwenDir {
			readInto(discoveredDir)
		}
	}
	return bootEnv
}

// loadQwenHomeEnvFallback reads fallback environment variables matching Qwen 0.29.5
// getHomeEnvFallbackVars:
//  1. <globalQwenDir>/.env
//  2. Only when QWEN_HOME is unset/empty: <dirname(globalQwenDir)>/.env (~/.env)
//
// First candidate wins for duplicate keys, and keys already set in bootEnv are never overridden.
func loadQwenHomeEnvFallback(globalQwenDir string, bootEnv map[string]string) map[string]string {
	if strings.TrimSpace(globalQwenDir) == "" {
		return nil
	}
	dirs := []string{globalQwenDir}
	if strings.TrimSpace(bootEnv["QWEN_HOME"]) == "" {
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
func buildEffectiveQwenEnvOverlay(cfg QwenSettings, workspaceDir, globalQwenDir string, folderTrustEnabled, workspaceTrusted bool, procEnv, bootEnv map[string]string) (map[string]string, []string) {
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

	for _, envPath := range found {
		raw, err := tasks.ReadBoundedRegularFileInDir(filepath.Dir(envPath), filepath.Base(envPath), maxQwenEnvFileBytes)
		if err != nil {
			continue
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

	return overlay, found
}

func isPathNotExistOrNotDir(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func isDotEnvFileName(name string) bool {
	return name == ".env" || strings.HasPrefix(name, ".env.")
}

var qwenDirFixedSensitiveFiles = []string{
	"settings.json",
	".env",
	"trustedFolders.json",
	"oauth_creds.json",
	"oauth_creds.lock",
	"mcp-oauth-tokens.json",
	"subscription_credentials.json",
	"google_accounts.json",
}

// IsQwenSensitiveConfigFileName reports whether name is a Qwen config, dotenv, or credential
// cache file (including atomic-write temp and lock variants) under a Qwen directory.
func IsQwenSensitiveConfigFileName(name string) bool {
	if isDotEnvFileName(name) {
		return true
	}
	switch name {
	case "settings.json", "trustedFolders.json",
		"oauth_creds.json", "oauth_creds.lock",
		"mcp-oauth-tokens.json", "subscription_credentials.json",
		"google_accounts.json":
		return true
	}
	for _, prefix := range []string{
		"settings.json.",
		"trustedFolders.json.",
		"oauth_creds.",
		"mcp-oauth-tokens.",
		"subscription_credentials.",
		"google_accounts.",
	} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func isPotentiallyInsideWorkspace(realWS, absWS, rawCandidate string) bool {
	if rawCandidate == "" {
		return false
	}
	if !filepath.IsAbs(rawCandidate) {
		return true
	}
	cleanRaw := filepath.Clean(rawCandidate)
	if pathWithinOrEqual(cleanRaw, realWS) || pathWithinOrEqual(cleanRaw, filepath.Clean(absWS)) {
		return true
	}
	return false
}

func stripTrailingPathSeps(p string) string {
	volLen := len(filepath.VolumeName(p))
	end := len(p)
	for end > volLen+1 && os.IsPathSeparator(p[end-1]) {
		end--
	}
	if end > volLen && volLen == 0 && end > 1 && os.IsPathSeparator(p[end-1]) {
		end--
	}
	return p[:end]
}

func joinWorkspaceRel(dirRel, leaf string) string {
	if dirRel == "" || dirRel == "." {
		return leaf
	}
	return dirRel + "/" + leaf
}

// workspaceLocalRelFilePathStrict resolves candidate against realWorkDir using kernel-faithful
// EvalSymlinks on the uncleaned parent directory — NEVER lexically collapsing ".." past a
// missing intermediate directory and NEVER trimming whitespace from literal filenames.
// Non-ErrNotExist/non-ENOTDIR errors (e.g. EACCES) inside the workspace are returned explicitly.
func workspaceLocalRelFilePathStrict(realWorkDir, absWS, rawCandidate, candidate string) (string, bool, error) {
	if realWorkDir == "" || candidate == "" {
		return "", false, nil
	}
	p := candidate
	if !filepath.IsAbs(p) {
		p = joinUncleanedPath(absWS, p)
	}
	parentDir, leaf, ok := splitUncleanedParentAndLeaf(p)
	if !ok {
		return "", false, nil
	}
	realParent, err := filepath.EvalSymlinks(parentDir)
	if err != nil {
		if isPathNotExistOrNotDir(err) {
			return "", false, nil
		}
		if isPotentiallyInsideWorkspace(realWorkDir, absWS, rawCandidate) {
			return "", false, err
		}
		return "", false, nil
	}
	realParent = filepath.Clean(realParent)
	if !pathWithinOrEqual(realParent, realWorkDir) {
		return "", false, nil
	}
	relParent, err := filepath.Rel(realWorkDir, realParent)
	if err != nil {
		return "", false, nil
	}
	if relParent == ".." || strings.HasPrefix(relParent, ".."+string(filepath.Separator)) || filepath.IsAbs(relParent) {
		return "", false, nil
	}
	var rel string
	if relParent == "." {
		rel = leaf
	} else {
		rel = filepath.ToSlash(relParent) + "/" + leaf
	}
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return "", false, nil
	}
	return rel, true, nil
}

func expandRawQwenHomeDir(env map[string]string, absWS string) (rawPath string, fromEnv bool) {
	if v := env["QWEN_HOME"]; v != "" {
		if v == "~" {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				return home, true
			}
			return "", true
		}
		if strings.HasPrefix(v, "~/") || strings.HasPrefix(v, `~\`) {
			home, err := os.UserHomeDir()
			if err != nil || home == "" {
				return "", true
			}
			rest := v[2:]
			if runtime.GOOS != "windows" {
				rest = strings.ReplaceAll(rest, `\`, "/")
			}
			return joinUncleanedPath(home, rest), true
		}
		return joinUncleanedPath(absWS, v), true
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false
	}
	return filepath.Join(home, ".qwen"), false
}

// resolveWorkspaceLocalDir resolves a candidate directory (such as QWEN_HOME) strictly inside
// or equal to realWorkDir without ever lexically collapsing ".." past a missing intermediate
// directory. It anchors leaf inspection to the pinned os.Root handle for workDir.
func resolveWorkspaceLocalDir(realWorkDir, absWS string, root *os.Root, rawCandidate, joinedPath string) (rel string, exists bool, isSymlink bool, ok bool, err error) {
	if realWorkDir == "" || joinedPath == "" {
		return "", false, false, false, nil
	}
	trimmed := stripTrailingPathSeps(joinedPath)
	if trimmed == "" {
		return "", false, false, false, nil
	}
	parentDir, leaf, splitOK := splitUncleanedParentAndLeaf(trimmed)
	if !splitOK {
		realTarget, eerr := filepath.EvalSymlinks(trimmed)
		if eerr != nil {
			if isPathNotExistOrNotDir(eerr) {
				return "", false, false, false, nil
			}
			if isPotentiallyInsideWorkspace(realWorkDir, absWS, rawCandidate) {
				return "", false, false, false, eerr
			}
			return "", false, false, false, nil
		}
		realTarget = filepath.Clean(realTarget)
		if !pathWithinOrEqual(realTarget, realWorkDir) {
			return "", false, false, false, nil
		}
		r, rerr := filepath.Rel(realWorkDir, realTarget)
		if rerr != nil {
			return "", false, false, false, nil
		}
		return filepath.ToSlash(r), true, false, true, nil
	}

	realParent, eerr := filepath.EvalSymlinks(parentDir)
	if eerr != nil {
		if isPathNotExistOrNotDir(eerr) {
			return "", false, false, false, nil
		}
		if isPotentiallyInsideWorkspace(realWorkDir, absWS, rawCandidate) {
			return "", false, false, false, eerr
		}
		return "", false, false, false, nil
	}
	realParent = filepath.Clean(realParent)
	if !pathWithinOrEqual(realParent, realWorkDir) {
		// Candidate may refer to workDir itself (so parentDir is dirname(workDir)).
		if realTarget, terr := filepath.EvalSymlinks(joinUncleanedPath(realParent, leaf)); terr == nil && filepath.Clean(realTarget) == realWorkDir {
			return ".", true, false, true, nil
		}
		return "", false, false, false, nil
	}
	relParent, rerr := filepath.Rel(realWorkDir, realParent)
	if rerr != nil || relParent == ".." || strings.HasPrefix(relParent, ".."+string(filepath.Separator)) || filepath.IsAbs(relParent) {
		return "", false, false, false, nil
	}
	if relParent == "." {
		rel = leaf
	} else {
		rel = filepath.ToSlash(relParent) + "/" + leaf
	}
	if rel == "" || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return "", false, false, false, nil
	}

	st, lerr := root.Lstat(rel)
	if lerr != nil {
		if isPathNotExistOrNotDir(lerr) {
			// Final leaf directory does not exist yet, but its real parent exists inside workDir.
			return rel, false, false, true, nil
		}
		return "", false, false, false, lerr
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return rel, true, true, true, nil
	}
	if st.IsDir() {
		return rel, true, false, true, nil
	}
	return "", false, false, false, nil
}

func collectQwenWorkspaceLocalConfigRelPaths(workspaceDir string, procEnv, bootEnv map[string]string, extraEnvFiles []string) ([]string, error) {
	if workspaceDir == "" {
		return nil, nil
	}
	absWS, err := filepath.Abs(workspaceDir)
	if err != nil || absWS == "" {
		absWS = filepath.Clean(workspaceDir)
	}
	root, err := os.OpenRoot(absWS)
	if err != nil {
		if isPathNotExistOrNotDir(err) {
			return nil, nil
		}
		return nil, err
	}
	defer root.Close()

	realWS, err := filepath.EvalSymlinks(absWS)
	if err != nil {
		if isPathNotExistOrNotDir(err) {
			return nil, nil
		}
		return nil, err
	}
	realWS = filepath.Clean(realWS)

	seen := map[string]bool{}
	addFile := func(rawCandidate, candidate string) error {
		rel, ok, aerr := workspaceLocalRelFilePathStrict(realWS, absWS, rawCandidate, candidate)
		if aerr != nil {
			return aerr
		}
		if ok {
			seen[rel] = true
		}
		return nil
	}

	// Default workspace config & credential files.
	for _, base := range qwenDirFixedSensitiveFiles {
		seen[joinWorkspaceRel(".qwen", base)] = true
	}
	seen[".env"] = true

	// Scan existing sensitive files inside default .qwen/ via pinned os.Root handle.
	if qst, lerr := root.Lstat(".qwen"); lerr == nil && qst.IsDir() && qst.Mode()&os.ModeSymlink == 0 {
		qRoot, oerr := root.OpenRoot(".qwen")
		if oerr != nil {
			if !isPathNotExistOrNotDir(oerr) {
				return nil, oerr
			}
		} else {
			qf, ferr := qRoot.Open(".")
			if ferr != nil {
				_ = qRoot.Close()
				if !isPathNotExistOrNotDir(ferr) {
					return nil, ferr
				}
			} else {
				qEntries, rerr := qf.ReadDir(-1)
				_ = qf.Close()
				_ = qRoot.Close()
				if rerr != nil {
					if !isPathNotExistOrNotDir(rerr) {
						return nil, rerr
					}
				} else {
					for _, e := range qEntries {
						if IsQwenSensitiveConfigFileName(e.Name()) {
							seen[joinWorkspaceRel(".qwen", e.Name())] = true
						}
					}
				}
			}
		}
	} else if lerr != nil && !isPathNotExistOrNotDir(lerr) {
		return nil, lerr
	}

	// Global Qwen dirs (both initial procEnv and bootEnv after .env QWEN_HOME redirection).
	type envView struct {
		env map[string]string
	}
	seenRawDirs := map[string]bool{}
	for _, view := range []envView{{procEnv}, {bootEnv}} {
		joinedGDir, fromEnv := expandRawQwenHomeDir(view.env, absWS)
		if joinedGDir == "" || seenRawDirs[joinedGDir] {
			continue
		}
		seenRawDirs[joinedGDir] = true
		rawCandidate := joinedGDir
		if fromEnv {
			rawCandidate = view.env["QWEN_HOME"]
		}

		relDir, exists, isSymlink, ok, derr := resolveWorkspaceLocalDir(realWS, absWS, root, rawCandidate, joinedGDir)
		if derr != nil {
			return nil, derr
		}
		if !ok {
			continue
		}
		// If gDir itself is a symlink strictly inside realWS, record ONLY the symlink entry
		// itself (never descending into or modifying an external symlink target).
		if isSymlink {
			if relDir != "" && relDir != "." {
				seen[relDir] = true
			}
			continue
		}
		for _, base := range qwenDirFixedSensitiveFiles {
			seen[joinWorkspaceRel(relDir, base)] = true
		}

		// Scan existing sensitive files (.env.*, oauth_creds.*, mcp-oauth-tokens.*,
		// subscription_credentials.*, google_accounts.*, etc.) strictly through os.Root,
		// propagating any non-ENOENT/non-ENOTDIR enumeration error!
		if exists {
			var (
				dirRoot      *os.Root
				closeDirRoot bool
			)
			if relDir == "." {
				dirRoot = root
			} else {
				dr, oerr := root.OpenRoot(relDir)
				if oerr != nil {
					if !isPathNotExistOrNotDir(oerr) {
						return nil, oerr
					}
					continue
				}
				dirRoot = dr
				closeDirRoot = true
			}
			df, ferr := dirRoot.Open(".")
			if ferr != nil {
				if closeDirRoot {
					_ = dirRoot.Close()
				}
				if !isPathNotExistOrNotDir(ferr) {
					return nil, ferr
				}
				continue
			}
			entries, rerr := df.ReadDir(-1)
			_ = df.Close()
			if closeDirRoot {
				_ = dirRoot.Close()
			}
			if rerr != nil {
				if !isPathNotExistOrNotDir(rerr) {
					return nil, rerr
				}
				continue
			}
			for _, e := range entries {
				if IsQwenSensitiveConfigFileName(e.Name()) {
					seen[joinWorkspaceRel(relDir, e.Name())] = true
				}
			}
		}

		// When QWEN_HOME is unset, Qwen also checks dirname(globalDir)/.env (usually ~/.env);
		// strict containment ensures this is included only if HOME itself is inside workDir.
		if view.env["QWEN_HOME"] == "" && relDir != "." {
			parentRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(relDir)))
			if parentRel == "." {
				seen[".env"] = true
			} else if parentRel != "" && parentRel != ".." && !strings.HasPrefix(parentRel, "../") {
				seen[parentRel+"/.env"] = true
			}
		}
	}

	// Explicit system settings, system defaults (including derived sibling), and trusted folders overrides.
	sysRaw := getQwenSystemSettingsRawPath(procEnv)
	if err := addFile(sysRaw, getQwenSystemSettingsPathWithCWD(procEnv, absWS)); err != nil {
		return nil, err
	}
	defRaw := procEnv["QWEN_CODE_SYSTEM_DEFAULTS_PATH"]
	if defRaw == "" {
		defRaw = filepath.Join(nodePathDirname(sysRaw), "system-defaults.json")
	}
	if err := addFile(defRaw, getQwenSystemDefaultsPathWithCWD(procEnv, absWS)); err != nil {
		return nil, err
	}
	if tf := procEnv["QWEN_CODE_TRUSTED_FOLDERS_PATH"]; tf != "" {
		if err := addFile(tf, joinUncleanedPath(absWS, tf)); err != nil {
			return nil, err
		}
	}
	if tf := bootEnv["QWEN_CODE_TRUSTED_FOLDERS_PATH"]; tf != "" {
		if err := addFile(tf, joinUncleanedPath(absWS, tf)); err != nil {
			return nil, err
		}
	}

	for _, envFile := range extraEnvFiles {
		if err := addFile(envFile, envFile); err != nil {
			return nil, err
		}
	}

	if len(seen) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(seen))
	for rel := range seen {
		out = append(out, rel)
	}
	sort.Strings(out)
	return out, nil
}

// DiscoverWorkspaceLocalQwenConfigRelPaths returns sorted, slash-normalized relative paths
// strictly inside workspaceDir corresponding to Qwen settings, dotenv, folder-trust, and
// credential cache files consulted for workspaceDir under the current process environment.
// Discovery is anchored to an os.OpenRoot handle and returns any non-ErrNotExist/non-ENOTDIR
// filesystem error so callers fail closed rather than publishing unscrubbed workspaces.
func DiscoverWorkspaceLocalQwenConfigRelPaths(workspaceDir string) ([]string, error) {
	procEnv := snapshotProcessEnv()
	bootEnv := preResolveQwenHomeEnvBoot(procEnv, workspaceDir)
	return collectQwenWorkspaceLocalConfigRelPaths(workspaceDir, procEnv, bootEnv, nil)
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
	procEnv := snapshotProcessEnv()
	bootEnv := preResolveQwenHomeEnvBoot(procEnv, workspaceDir)
	globalDir := resolveGlobalQwenDirFromEnv(bootEnv, workspaceDir)
	homeEnvFallback := loadQwenHomeEnvFallback(globalDir, bootEnv)

	systemSettingsPath := getQwenSystemSettingsPathWithCWD(procEnv, workspaceDir)
	systemDefaultsPath := getQwenSystemDefaultsPathWithCWD(procEnv, workspaceDir)
	userSettingsPath := ""
	if globalDir != "" {
		userSettingsPath = filepath.Join(globalDir, "settings.json")
	}

	systemObj, hasSystem, err := loadSettingsLayerJSON(systemSettingsPath)
	if err != nil {
		return QwenSettings{}, err
	}
	systemDefaultsObj, hasSystemDefaults, err := loadSettingsLayerJSON(systemDefaultsPath)
	if err != nil {
		return QwenSettings{}, err
	}
	userObj, hasUser, err := loadSettingsLayerJSON(userSettingsPath)
	if err != nil {
		return QwenSettings{}, err
	}

	var wsObj *orderedJSONObj
	hasWS := false
	ws := strings.TrimSpace(workspaceDir)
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
					return QwenSettings{}, err
				}
				hasWS = true
			} else if !errors.Is(rerr, os.ErrNotExist) {
				return QwenSettings{}, rerr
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
		return QwenSettings{}, err
	}
	if err := json.Unmarshal(mergedBytes, &effective); err != nil {
		return QwenSettings{}, err
	}

	var foundEnvFiles []string
	effective.envOverlay, foundEnvFiles = buildEffectiveQwenEnvOverlay(effective, workspaceDir, globalDir, folderTrustEnabled, isTrusted, procEnv, bootEnv)
	effective.envLoaded = true
	effective.globalQwenDir = globalDir
	if localPaths, lerr := collectQwenWorkspaceLocalConfigRelPaths(workspaceDir, procEnv, bootEnv, foundEnvFiles); lerr == nil {
		effective.WorkspaceLocalConfigRelPaths = localPaths
	}

	if !hasSystem && !hasSystemDefaults && !hasUser && !hasWS {
		return effective, os.ErrNotExist
	}
	return effective, nil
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
