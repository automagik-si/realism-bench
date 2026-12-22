package harness

import (
	"bufio"
	"bytes"
	"debug/elf"
	"encoding/binary"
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
	"unicode/utf16"
	"unicode/utf8"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

const (
	maxQwenSettingsFileBytes = 4 << 20 // 4 MiB cap for Qwen settings.json and trustedFolders.json reads
	maxQwenEnvFileBytes      = 1 << 20 // 1 MiB cap for Qwen .env reads
)

var (
	qwenEnvVarPattern = regexp.MustCompile(`\$(?:(\w+)|\{([^}]+)\})`)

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
		"qwen_code_private_conversations_runtime":   true,
		"qwen_code_private_relaunch_env_provenance": true,
		"qwen_code_relaunch_supervised":             true,
		"qwen_code_npm_runtime_context":             true,
		"sandbox":                                   true,
		"sandbox_enforcement":                       true,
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
		"qwen_code_memory_extract_noop_skip_turns":     true,
		"qwen_code_private_conversations_runtime":      true,
		"qwen_code_private_relaunch_env_provenance":    true,
		"qwen_code_relaunch_supervised":                true,
		"qwen_code_npm_runtime_context":                true,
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
		RuntimeOutputDir       string   `json:"runtimeOutputDir"`
		ExcludedEnvVars        []string `json:"excludedEnvVars,omitempty"`
		excludedEnvVarsString  string
		excludedEnvVarsInvalid bool
	} `json:"advanced"`
	Env      map[string]string `json:"env,omitempty"`
	envOrder []string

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

	// LoadErr records any non-ENOENT error encountered while loading or validating Qwen's
	// operator settings layers (systemDefaults, user, system) or decoding merged settings.
	// When non-nil, callers must NOT attribute an active local/remote endpoint from this snapshot.
	LoadErr error `json:"-"`

	// BlockingIOErr records any named pipe (FIFO) detected on a Qwen config or trust path
	// (including symlinks resolving to a FIFO). When non-nil, runners MUST refuse to launch
	// native Qwen because Qwen's synchronous reader would block indefinitely waiting for a writer.
	BlockingIOErr error `json:"-"`

	// NonExecLauncher is true when static launcher inspection proves the active Qwen launcher
	// terminates before executing Qwen (e.g. Node --version/--input-type, loader --verify/--list,
	// or rejected option spellings).
	NonExecLauncher bool `json:"-"`

	// Counterfactual glibc-vs-musl evaluation state (populated only for opaque runnable Linux
	// launchers when settings contain ${...=...} references).
	primaryBranchLoadErr error         `json:"-"`
	altBranch            *QwenSettings `json:"-"`
}

func (s QwenSettings) lookupEnv(key string) (string, bool) {
	if v, found := os.LookupEnv(key); found {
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
						dec := json.NewDecoder(bytes.NewReader(v))
						dec.UseNumber()
						var enabledVal any
						if dec.Decode(&enabledVal) == nil {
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
				var rawItems []json.RawMessage
				if json.Unmarshal(v, &rawItems) == nil && rawItems != nil {
					excl := make([]string, 0, len(rawItems))
					for _, item := range rawItems {
						if str, _, okStr := decodeOptionalJSONString(item); okStr {
							excl = append(excl, str)
						}
					}
					s.Advanced.ExcludedEnvVars = excl
					s.Advanced.excludedEnvVarsString = ""
					s.Advanced.excludedEnvVarsInvalid = false
				} else if str, _, okStr := decodeOptionalJSONString(v); okStr && str != "" {
					s.Advanced.ExcludedEnvVars = nil
					s.Advanced.excludedEnvVarsString = str
					s.Advanced.excludedEnvVarsInvalid = false
				} else {
					s.Advanced.ExcludedEnvVars = nil
					s.Advanced.excludedEnvVarsString = ""
					dec := json.NewDecoder(bytes.NewReader(v))
					dec.UseNumber()
					var rawVal any
					s.Advanced.excludedEnvVarsInvalid = dec.Decode(&rawVal) == nil && jsTruthyValue(rawVal)
				}
			}
		}
	}

	if rawEnv, ok := root["env"]; ok {
		if envObj, err := parseOrderedJSONObject(rawEnv); err == nil && len(envObj.Fields) > 0 {
			s.Env = make(map[string]string, len(envObj.Fields))
			s.envOrder = make([]string, 0, len(envObj.Fields))
			for _, f := range envObj.Fields {
				if str, okStr := f.Val.(string); okStr {
					s.Env[f.Key] = str
					s.envOrder = append(s.envOrder, f.Key)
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

func resolveEnvVarsInOrderedJSONValue(v any, bootEnv, homeEnv map[string]string, getMode func() qwenProcessEnvEqualsMode) any {
	switch x := v.(type) {
	case string:
		return resolveQwenEnvVarsWithEnvAndMode(x, bootEnv, homeEnv, getMode)
	case *orderedJSONObj:
		if x == nil {
			return nil
		}
		out := newOrderedJSONObj()
		for _, f := range x.Fields {
			out.Set(f.Key, resolveEnvVarsInOrderedJSONValue(f.Val, bootEnv, homeEnv, getMode))
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = resolveEnvVarsInOrderedJSONValue(item, bootEnv, homeEnv, getMode)
		}
		return out
	default:
		return v
	}
}

func orderedJSONValueHasEqualsEnvRef(v any) bool {
	switch x := v.(type) {
	case string:
		if !strings.Contains(x, "${") {
			return false
		}
		for _, sub := range qwenEnvVarPattern.FindAllStringSubmatch(x, -1) {
			if sub[2] != "" {
				if eq := strings.IndexByte(truncateAtNUL(sub[2]), '='); eq > 0 {
					return true
				}
			}
		}
		return false
	case *orderedJSONObj:
		if x == nil {
			return false
		}
		for _, f := range x.Fields {
			if orderedJSONValueHasEqualsEnvRef(f.Val) {
				return true
			}
		}
		return false
	case []any:
		for _, item := range x {
			if orderedJSONValueHasEqualsEnvRef(item) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func orderedJSONLayersHaveEqualsEnvRef(layers ...*orderedJSONObj) bool {
	for _, layer := range layers {
		if orderedJSONValueHasEqualsEnvRef(layer) {
			return true
		}
	}
	return false
}

func mergeSortedUniqueStrings(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range b {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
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
		f, ok := jsonNumericValue(tv)
		return ok && f != 0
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

// --- Qwen 0.29.5 in-memory settings migrations (V1ToV2Migration + V5ToV4Migration) ---

type qwenMigrationMapping struct {
	v1Key  string
	v2Path string
}

// Exact V1_TO_V2_MIGRATION_MAP from Qwen Code v0.29.5 (chunk-LMUSSYJH.js).
var qwenV1ToV2MigrationEntries = []qwenMigrationMapping{
	{"accessibility", "ui.accessibility"},
	{"allowedTools", "tools.allowed"},
	{"allowMCPServers", "mcp.allowed"},
	{"autoAccept", "tools.autoAccept"},
	{"autoConfigureMaxOldSpaceSize", "advanced.autoConfigureMemory"},
	{"bugCommand", "advanced.bugCommand"},
	{"chatCompression", "model.chatCompression"},
	{"checkpointing", "general.checkpointing"},
	{"coreTools", "tools.core"},
	{"contextFileName", "context.fileName"},
	{"customThemes", "ui.customThemes"},
	{"customWittyPhrases", "ui.customWittyPhrases"},
	{"debugKeystrokeLogging", "general.debugKeystrokeLogging"},
	{"dnsResolutionOrder", "advanced.dnsResolutionOrder"},
	{"enforcedAuthType", "security.auth.enforcedType"},
	{"excludeTools", "tools.exclude"},
	{"excludeMCPServers", "mcp.excluded"},
	{"excludedProjectEnvVars", "advanced.excludedEnvVars"},
	{"extensions", "extensions"},
	{"fileFiltering", "context.fileFiltering"},
	{"folderTrustFeature", "security.folderTrust.featureEnabled"},
	{"folderTrust", "security.folderTrust.enabled"},
	{"hasSeenIdeIntegrationNudge", "ide.hasSeenNudge"},
	{"hideWindowTitle", "ui.hideWindowTitle"},
	{"showStatusInTitle", "ui.showStatusInTitle"},
	{"hideTips", "ui.hideTips"},
	{"showLineNumbers", "ui.showLineNumbers"},
	{"showCitations", "ui.showCitations"},
	{"ideMode", "ide.enabled"},
	{"includeDirectories", "context.includeDirectories"},
	{"loadMemoryFromIncludeDirectories", "context.loadFromIncludeDirectories"},
	{"maxSessionTurns", "model.maxSessionTurns"},
	{"mcpServers", "mcpServers"},
	{"mcpServerCommand", "mcp.serverCommand"},
	{"memoryImportFormat", "context.importFormat"},
	{"model", "model.name"},
	{"preferredEditor", "general.preferredEditor"},
	{"sandbox", "tools.sandbox"},
	{"selectedAuthType", "security.auth.selectedType"},
	{"shouldUseNodePtyShell", "tools.shell.enableInteractiveShell"},
	{"shellPager", "tools.shell.pager"},
	{"shellShowColor", "tools.shell.showColor"},
	{"skipNextSpeakerCheck", "model.skipNextSpeakerCheck"},
	{"telemetry", "telemetry"},
	{"theme", "ui.theme"},
	{"toolDiscoveryCommand", "tools.discoveryCommand"},
	{"toolCallCommand", "tools.callCommand"},
	{"usageStatisticsEnabled", "privacy.usageStatisticsEnabled"},
	{"useExternalAuth", "security.auth.useExternal"},
	{"useRipgrep", "tools.useRipgrep"},
	{"vimMode", "general.vimMode"},
	{"enableWelcomeBack", "ui.enableWelcomeBack"},
	{"approvalMode", "tools.approvalMode"},
	{"sessionTokenLimit", "model.sessionTokenLimit"},
	{"contentGenerator", "model.generationConfig"},
	{"skipLoopDetection", "model.skipLoopDetection"},
	{"skipStartupContext", "model.skipStartupContext"},
	{"enableOpenAILogging", "model.enableOpenAILogging"},
	{"tavilyApiKey", "advanced.tavilyApiKey"},
}

// Exact V1_TO_V2_PRESERVE_DISABLE_MAP from Qwen Code v0.29.5 (chunk-LMUSSYJH.js).
var qwenV1ToV2PreserveDisableEntries = []qwenMigrationMapping{
	{"disableAutoUpdate", "general.disableAutoUpdate"},
	{"disableUpdateNag", "general.disableUpdateNag"},
	{"disableLoadingPhrases", "ui.accessibility.disableLoadingPhrases"},
	{"disableFuzzySearch", "context.fileFiltering.disableFuzzySearch"},
	{"disableCacheControl", "model.generationConfig.disableCacheControl"},
}

// Exact V2_CONTAINER_KEYS from Qwen Code v0.29.5 (chunk-LMUSSYJH.js).
var qwenV2ContainerKeys = map[string]bool{
	"ui":         true,
	"tools":      true,
	"mcp":        true,
	"advanced":   true,
	"model":      true,
	"general":    true,
	"context":    true,
	"security":   true,
	"ide":        true,
	"privacy":    true,
	"telemetry":  true,
	"extensions": true,
}

// Exact CONSOLIDATED_DISABLE_KEYS from Qwen Code v0.29.5 (chunk-LMUSSYJH.js).
var qwenConsolidatedDisableKeys = map[string]bool{
	"disableAutoUpdate": true,
	"disableUpdateNag":  true,
}

// Exact V1_INDICATOR_KEYS from Qwen Code v0.29.5 (chunk-LMUSSYJH.js).
var qwenV1IndicatorKeys = []string{
	"theme",
	"model",
	"autoAccept",
	"hideTips",
	"vimMode",
	"checkpointing",
	"accessibility",
	"allowedTools",
	"allowMCPServers",
	"autoConfigureMaxOldSpaceSize",
	"bugCommand",
	"chatCompression",
	"coreTools",
	"contextFileName",
	"customThemes",
	"customWittyPhrases",
	"debugKeystrokeLogging",
	"dnsResolutionOrder",
	"enforcedAuthType",
	"excludeTools",
	"excludeMCPServers",
	"excludedProjectEnvVars",
	"fileFiltering",
	"folderTrustFeature",
	"folderTrust",
	"hasSeenIdeIntegrationNudge",
	"hideWindowTitle",
	"showStatusInTitle",
	"showLineNumbers",
	"showCitations",
	"ideMode",
	"includeDirectories",
	"loadMemoryFromIncludeDirectories",
	"maxSessionTurns",
	"mcpServerCommand",
	"memoryImportFormat",
	"preferredEditor",
	"sandbox",
	"selectedAuthType",
	"shouldUseNodePtyShell",
	"shellPager",
	"shellShowColor",
	"skipNextSpeakerCheck",
	"toolDiscoveryCommand",
	"toolCallCommand",
	"usageStatisticsEnabled",
	"useExternalAuth",
	"useRipgrep",
	"enableWelcomeBack",
	"approvalMode",
	"sessionTokenLimit",
	"contentGenerator",
	"skipLoopDetection",
	"skipStartupContext",
	"enableOpenAILogging",
	"tavilyApiKey",
	"disableAutoUpdate",
	"disableUpdateNag",
	"disableLoadingPhrases",
	"disableFuzzySearch",
	"disableCacheControl",
}

var qwenV1ToV2PathLookup = func() map[string]string {
	m := make(map[string]string, len(qwenV1ToV2MigrationEntries)+len(qwenV1ToV2PreserveDisableEntries))
	for _, e := range qwenV1ToV2MigrationEntries {
		m[e.v1Key] = e.v2Path
	}
	for _, e := range qwenV1ToV2PreserveDisableEntries {
		if _, exists := m[e.v1Key]; !exists {
			m[e.v1Key] = e.v2Path
		}
	}
	return m
}()

func isOrderedJSONPlainObject(v any) bool {
	o, ok := v.(*orderedJSONObj)
	return ok && o != nil
}

func jsonNumericValue(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return 0, false
		}
		if math.IsNaN(f) {
			return 0, false
		}
		return f, true
	case float64:
		if math.IsNaN(x) {
			return 0, false
		}
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

func isUnsafeJSONPathSegment(seg string) bool {
	return seg == "__proto__" || seg == "constructor" || seg == "prototype"
}

func getOrderedJSONNestedProperty(obj *orderedJSONObj, dottedPath string) (any, bool) {
	if obj == nil || dottedPath == "" {
		return nil, false
	}
	keys := strings.Split(dottedPath, ".")
	current := obj
	for i, key := range keys {
		if key == "" {
			return nil, false
		}
		val, exists := current.Get(key)
		if !exists {
			return nil, false
		}
		if i == len(keys)-1 {
			return val, true
		}
		nextObj, ok := val.(*orderedJSONObj)
		if !ok || nextObj == nil {
			return nil, false
		}
		current = nextObj
	}
	return nil, false
}

func deleteOrderedJSONNestedPropertySafe(obj *orderedJSONObj, dottedPath string) {
	if obj == nil || dottedPath == "" {
		return
	}
	keys := strings.Split(dottedPath, ".")
	for _, k := range keys {
		if isUnsafeJSONPathSegment(k) {
			return
		}
	}
	lastKey := keys[len(keys)-1]
	if lastKey == "" {
		return
	}
	current := obj
	for _, key := range keys[:len(keys)-1] {
		nextVal, exists := current.Get(key)
		if !exists {
			return
		}
		nextObj, ok := nextVal.(*orderedJSONObj)
		if !ok || nextObj == nil {
			return
		}
		current = nextObj
	}
	current.Delete(lastKey)
}

func setOrderedJSONNestedPropertySafe(obj *orderedJSONObj, dottedPath string, value any) {
	if obj == nil || dottedPath == "" {
		return
	}
	keys := strings.Split(dottedPath, ".")
	for _, k := range keys {
		if isUnsafeJSONPathSegment(k) {
			return
		}
	}
	lastKey := keys[len(keys)-1]
	if lastKey == "" {
		return
	}
	current := obj
	for _, key := range keys[:len(keys)-1] {
		nextVal, exists := current.Get(key)
		if !exists {
			child := newOrderedJSONObj()
			current.Set(key, child)
			current = child
			continue
		}
		nextObj, ok := nextVal.(*orderedJSONObj)
		if !ok || nextObj == nil {
			return
		}
		current = nextObj
	}
	current.Set(lastKey, value)
}

// shouldMigrateQwenV1ToV2 mirrors Qwen 0.29.5 V1ToV2Migration.shouldMigrate (chunk-IH52ZLCU.js).
func shouldMigrateQwenV1ToV2(obj *orderedJSONObj) bool {
	if obj == nil {
		return false
	}
	if verVal, ok := obj.Get("$version"); ok {
		if verNum, isNum := jsonNumericValue(verVal); isNum && verNum >= 2 {
			return false
		}
	}
	for _, key := range qwenV1IndicatorKeys {
		val, exists := obj.Get(key)
		if !exists {
			continue
		}
		if isOrderedJSONPlainObject(val) {
			continue
		}
		return true
	}
	return false
}

// migrateQwenV1ToV2 mirrors Qwen 0.29.5 V1ToV2Migration.migrate (chunk-IH52ZLCU.js).
func migrateQwenV1ToV2(source *orderedJSONObj) *orderedJSONObj {
	result := newOrderedJSONObj()
	processedKeys := map[string]bool{}

	for _, entry := range qwenV1ToV2MigrationEntries {
		val, exists := source.Get(entry.v1Key)
		if !exists {
			continue
		}
		if qwenV2ContainerKeys[entry.v1Key] && isOrderedJSONPlainObject(val) {
			result.Set(entry.v1Key, cloneOrderedJSONValue(val))
			processedKeys[entry.v1Key] = true
			continue
		}
		if valObj, isObj := val.(*orderedJSONObj); isObj && valObj != nil && strings.HasPrefix(entry.v2Path, entry.v1Key+".") {
			for _, nf := range valObj.Fields {
				setOrderedJSONNestedPropertySafe(result, entry.v2Path+"."+nf.Key, cloneOrderedJSONValue(nf.Val))
			}
		} else {
			setOrderedJSONNestedPropertySafe(result, entry.v2Path, cloneOrderedJSONValue(val))
		}
		processedKeys[entry.v1Key] = true
	}

	for _, entry := range qwenV1ToV2PreserveDisableEntries {
		val, exists := source.Get(entry.v1Key)
		if !exists {
			continue
		}
		if qwenConsolidatedDisableKeys[entry.v1Key] {
			b, isBool := val.(bool)
			setOrderedJSONNestedPropertySafe(result, entry.v2Path, isBool && b)
		} else if b, isBool := val.(bool); isBool {
			setOrderedJSONNestedPropertySafe(result, entry.v2Path, b)
		}
		processedKeys[entry.v1Key] = true
	}

	if mcpVal, exists := source.Get("mcpServers"); exists {
		result.Set("mcpServers", cloneOrderedJSONValue(mcpVal))
		processedKeys["mcpServers"] = true
	}

	for _, f := range source.Fields {
		if processedKeys[f.Key] {
			continue
		}
		prefix := f.Key + "."
		isParentOfMigratedPath := false
		for pk := range processedKeys {
			if v2Path, ok := qwenV1ToV2PathLookup[pk]; ok && strings.HasPrefix(v2Path, prefix) {
				isParentOfMigratedPath = true
				break
			}
		}
		if isParentOfMigratedPath {
			if existingObj, isObj := f.Val.(*orderedJSONObj); isObj && existingObj != nil {
				for _, nf := range existingObj.Fields {
					fullNestedPath := f.Key + "." + nf.Key
					wasProcessed := false
					for pk := range processedKeys {
						if v2Path, ok := qwenV1ToV2PathLookup[pk]; ok && v2Path == fullNestedPath {
							wasProcessed = true
							break
						}
					}
					if !wasProcessed {
						setOrderedJSONNestedPropertySafe(result, fullNestedPath, cloneOrderedJSONValue(nf.Val))
					}
				}
			} else {
				result.Set(f.Key, cloneOrderedJSONValue(f.Val))
			}
		} else {
			result.Set(f.Key, cloneOrderedJSONValue(f.Val))
		}
	}

	result.Set("$version", json.Number("2"))
	result.canonicalOrder()
	return result
}

// Qwen 0.29.5 V2_TO_V3_BOOLEAN_MAP and CONSOLIDATED_V2_PATHS (chunk-IH52ZLCU.js).
var qwenV2ToV3ConsolidatedPaths = []struct {
	newPath  string
	oldPaths []string
}{
	{
		newPath:  "general.enableAutoUpdate",
		oldPaths: []string{"general.disableAutoUpdate", "general.disableUpdateNag"},
	},
}

var qwenV2ToV3BooleanEntries = []struct {
	oldPath string
	newPath string
}{
	{"general.disableAutoUpdate", "general.enableAutoUpdate"},
	{"general.disableUpdateNag", "general.enableAutoUpdate"},
	{"ui.accessibility.disableLoadingPhrases", "ui.accessibility.enableLoadingPhrases"},
	{"context.fileFiltering.disableFuzzySearch", "context.fileFiltering.enableFuzzySearch"},
	{"model.generationConfig.disableCacheControl", "model.generationConfig.enableCacheControl"},
}

func normalizeQwenDisableValue(val any, present bool) (isPresent bool, isValid bool, boolVal bool) {
	if !present {
		return false, false, false
	}
	switch x := val.(type) {
	case bool:
		return true, true, x
	case string:
		switch strings.ToLower(trimECMAScriptSpace(x)) {
		case "true":
			return true, true, true
		case "false":
			return true, true, false
		}
	}
	return true, false, false
}

// shouldMigrateQwenV2ToV3 mirrors Qwen 0.29.5 V2ToV3Migration.shouldMigrate (chunk-IH52ZLCU.js).
func shouldMigrateQwenV2ToV3(obj *orderedJSONObj) bool {
	if obj == nil {
		return false
	}
	verVal, hasVer := obj.Get("$version")
	if !hasVer {
		return false
	}
	verNum, isNum := jsonNumericValue(verVal)
	return isNum && verNum == 2
}

// migrateQwenV2ToV3 mirrors Qwen 0.29.5 V2ToV3Migration.migrate (chunk-IH52ZLCU.js).
func migrateQwenV2ToV3(source *orderedJSONObj) *orderedJSONObj {
	result := cloneOrderedJSONValue(source).(*orderedJSONObj)
	processedPaths := map[string]bool{}

	for _, entry := range qwenV2ToV3ConsolidatedPaths {
		hasAnyDisable := false
		hasAnyBooleanValue := false
		for _, oldPath := range entry.oldPaths {
			oldVal, exists := getOrderedJSONNestedProperty(result, oldPath)
			isPresent, isValid, boolVal := normalizeQwenDisableValue(oldVal, exists)
			if !isPresent {
				continue
			}
			deleteOrderedJSONNestedPropertySafe(result, oldPath)
			processedPaths[oldPath] = true
			if isValid {
				hasAnyBooleanValue = true
				if boolVal {
					hasAnyDisable = true
				}
			}
		}
		if hasAnyBooleanValue {
			setOrderedJSONNestedPropertySafe(result, entry.newPath, !hasAnyDisable)
		}
	}

	for _, entry := range qwenV2ToV3BooleanEntries {
		if processedPaths[entry.oldPath] {
			continue
		}
		oldVal, exists := getOrderedJSONNestedProperty(result, entry.oldPath)
		isPresent, isValid, boolVal := normalizeQwenDisableValue(oldVal, exists)
		if !isPresent {
			continue
		}
		deleteOrderedJSONNestedPropertySafe(result, entry.oldPath)
		if isValid {
			setOrderedJSONNestedPropertySafe(result, entry.newPath, !boolVal)
		}
	}

	result.Set("$version", json.Number("3"))
	result.canonicalOrder()
	return result
}

const qwenGitCoAuthorPath = "general.gitCoAuthor"

func newQwenGitCoAuthorObj(commit, pr bool) *orderedJSONObj {
	o := newOrderedJSONObj()
	o.Set("commit", commit)
	o.Set("pr", pr)
	return o
}

// shouldMigrateQwenV3ToV4 mirrors Qwen 0.29.5 V3ToV4Migration.shouldMigrate (chunk-IH52ZLCU.js).
func shouldMigrateQwenV3ToV4(obj *orderedJSONObj) bool {
	if obj == nil {
		return false
	}
	if verVal, hasVer := obj.Get("$version"); hasVer {
		verNum, isNum := jsonNumericValue(verVal)
		return isNum && verNum == 3
	}
	val, exists := getOrderedJSONNestedProperty(obj, qwenGitCoAuthorPath)
	if !exists {
		return false
	}
	return !isOrderedJSONPlainObject(val)
}

// migrateQwenV3ToV4 mirrors Qwen 0.29.5 V3ToV4Migration.migrate (chunk-IH52ZLCU.js).
func migrateQwenV3ToV4(source *orderedJSONObj) *orderedJSONObj {
	result := cloneOrderedJSONValue(source).(*orderedJSONObj)
	if val, exists := getOrderedJSONNestedProperty(result, qwenGitCoAuthorPath); exists {
		switch x := val.(type) {
		case bool:
			setOrderedJSONNestedPropertySafe(result, qwenGitCoAuthorPath, newQwenGitCoAuthorObj(x, x))
		case string:
			switch strings.ToLower(trimECMAScriptSpace(x)) {
			case "true", "yes", "on", "1", "enabled":
				setOrderedJSONNestedPropertySafe(result, qwenGitCoAuthorPath, newQwenGitCoAuthorObj(true, true))
			case "false", "no", "off", "0", "disabled", "":
				setOrderedJSONNestedPropertySafe(result, qwenGitCoAuthorPath, newQwenGitCoAuthorObj(false, false))
			default:
				setOrderedJSONNestedPropertySafe(result, qwenGitCoAuthorPath, newQwenGitCoAuthorObj(false, false))
			}
		default:
			if !isOrderedJSONPlainObject(val) {
				setOrderedJSONNestedPropertySafe(result, qwenGitCoAuthorPath, newQwenGitCoAuthorObj(false, false))
			}
		}
	}
	result.Set("$version", json.Number("4"))
	result.canonicalOrder()
	return result
}

// shouldMigrateQwenV5ToV4 mirrors Qwen 0.29.5 V5ToV4Migration.shouldMigrate (chunk-IH52ZLCU.js).
func shouldMigrateQwenV5ToV4(obj *orderedJSONObj) bool {
	if obj == nil {
		return false
	}
	if verVal, hasVer := obj.Get("$version"); hasVer {
		verNum, isNum := jsonNumericValue(verVal)
		return isNum && verNum == 5
	}
	mpVal, ok := obj.Get("modelProviders")
	if !ok {
		return false
	}
	mpObj, ok := mpVal.(*orderedJSONObj)
	if !ok || mpObj == nil {
		return false
	}
	for _, f := range mpObj.Fields {
		if isOrderedJSONPlainObject(f.Val) {
			return true
		}
	}
	return false
}

// migrateQwenV5ToV4 mirrors Qwen 0.29.5 V5ToV4Migration.migrate (chunk-IH52ZLCU.js).
func migrateQwenV5ToV4(source *orderedJSONObj) *orderedJSONObj {
	result := cloneOrderedJSONValue(source).(*orderedJSONObj)
	if mpVal, ok := result.Get("modelProviders"); ok {
		if mpObj, ok := mpVal.(*orderedJSONObj); ok && mpObj != nil {
			for _, f := range mpObj.Fields {
				if _, isArr := f.Val.([]any); isArr {
					continue
				}
				provObj, isObj := f.Val.(*orderedJSONObj)
				if !isObj || provObj == nil {
					continue
				}
				if modelsVal, hasModels := provObj.Get("models"); hasModels {
					if modelsArr, isArr := modelsVal.([]any); isArr {
						mpObj.Set(f.Key, modelsArr)
						continue
					}
				}
				mpObj.Set(f.Key, []any{})
			}
		}
	}
	result.Set("$version", json.Number("4"))
	result.canonicalOrder()
	return result
}

// migrateQwenSettingsLayerInMemory applies Qwen 0.29.5's in-memory convergence migrations
// (needsMigration + MigrationScheduler over CONVERGENCE_MIGRATIONS: V1→V2, V2→V3, V3→V4, V5→V4)
// without mutating disk files.
func migrateQwenSettingsLayerInMemory(obj *orderedJSONObj) *orderedJSONObj {
	if obj == nil {
		return nil
	}
	if verVal, hasVer := obj.Get("$version"); hasVer {
		if verNum, isNum := jsonNumericValue(verVal); isNum && verNum == 4 {
			return obj
		}
	}
	current := obj
	if shouldMigrateQwenV1ToV2(current) {
		current = migrateQwenV1ToV2(current)
	}
	if shouldMigrateQwenV2ToV3(current) {
		current = migrateQwenV2ToV3(current)
	}
	if shouldMigrateQwenV3ToV4(current) {
		current = migrateQwenV3ToV4(current)
	}
	if shouldMigrateQwenV5ToV4(current) {
		current = migrateQwenV5ToV4(current)
	}
	return current
}

// --- Path & environment helpers ---

// resolveQwenPath matches Qwen 0.29.5 Storage.resolvePath(dir, cwd) / resolveConfigPathLite:
// preserves literal untrimmed dir (no strings.TrimSpace), expands leading "~", "~/", or "~\"
// against os.UserHomeDir() (splitting nested "/" and "\" separators), and resolves relative
// paths against cwd (or process cwd when cwd is empty).
func resolveQwenPath(dir, cwd string) string {
	p := dir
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
		if cwd != "" {
			return filepath.Clean(filepath.Join(cwd, p))
		}
		if abs, err := filepath.Abs(p); err == nil {
			return filepath.Clean(abs)
		}
	}
	return filepath.Clean(p)
}

// resolveQwenGlobalDir is the single shared resolver matching Qwen 0.29.5 Storage.getGlobalQwenDir
// and getGlobalQwenDirLite: honors literal untrimmed QWEN_HOME (when raw != ""), expanding ~ and
// resolving relative paths against workDir, falling back to ~/.qwen (or tmpdir/.qwen if homedir
// is unavailable).
func resolveQwenGlobalDir(workDir string, envLookup func(string) (string, bool)) string {
	if envLookup != nil {
		if raw, ok := envLookup("QWEN_HOME"); ok && raw != "" {
			return resolveQwenPath(raw, workDir)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		if tmp := os.TempDir(); tmp != "" {
			return filepath.Clean(filepath.Join(tmp, ".qwen"))
		}
		return ""
	}
	return filepath.Clean(filepath.Join(home, ".qwen"))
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
	return resolveQwenGlobalDir(cwd, func(key string) (string, bool) {
		v, ok := env[key]
		return v, ok
	})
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
		st, serr := os.Stat(p)
		if serr != nil {
			return nil, serr
		}
		if st.IsDir() {
			return nil, fmt.Errorf("file %q is a directory", filePath)
		}
		return nil, fmt.Errorf("file %q is not a regular file", filePath)
	}
	return tasks.ReadBoundedRegularFileLeafInDir(parentDir, leaf, maxBytes)
}

// GlobalQwenDir returns Qwen Code's global configuration directory: QWEN_HOME if set, else ~/.qwen.
func GlobalQwenDir() string {
	return GlobalQwenDirWithCWD("")
}

// GlobalQwenDirWithCWD resolves literal QWEN_HOME (expanding ~ and resolving relative paths
// against cwd), falling back to ~/.qwen.
func GlobalQwenDirWithCWD(cwd string) string {
	return resolveQwenGlobalDir(cwd, os.LookupEnv)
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
	if v, ok := cfg.lookupEnv("QWEN_RUNTIME_DIR"); ok && v != "" {
		return resolveQwenPath(v, cwd)
	}
	if dir := cfg.Advanced.RuntimeOutputDir; dir != "" {
		return resolveQwenPath(dir, cwd)
	}
	if v, ok := cfg.lookupEnv("QWEN_HOME"); ok && v != "" {
		return resolveQwenGlobalDir(cwd, cfg.lookupEnv)
	}
	if cfg.envLoaded && cfg.globalQwenDir != "" {
		return cfg.globalQwenDir
	}
	return GlobalQwenDirWithCWD(cwd)
}

// QwenCandidateRuntimeDirsFromSettings returns the deduplicated list of candidate Qwen runtime
// base directories resolved from cfg (including the counterfactual branch when an opaque Linux
// launcher may evaluate advanced.runtimeOutputDir differently under glibc vs musl).
func QwenCandidateRuntimeDirsFromSettings(cfg QwenSettings, cwd string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(dir string) {
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if seen[clean] {
			return
		}
		seen[clean] = true
		out = append(out, dir)
	}
	if cfg.primaryBranchLoadErr == nil {
		add(QwenRuntimeDirFromSettings(cfg, cwd))
	}
	if cfg.altBranch != nil && cfg.altBranch.LoadErr == nil && cfg.altBranch.primaryBranchLoadErr == nil {
		add(QwenRuntimeDirFromSettings(*cfg.altBranch, cwd))
	}
	return out
}

// QwenRuntimeDirWithCWD returns Qwen Code's runtime base directory (matching Qwen 0.29.5
// Storage.getRuntimeBaseDir() + Storage.resolvePath(dir, cwd)):
//  1. QWEN_RUNTIME_DIR from process env or loaded home .env (literal, with ~ expansion and relative resolution against cwd)
//  2. effective settings.advanced.runtimeOutputDir (with ~ expansion and relative resolution against cwd)
//  3. effective GlobalQwenDirWithCWD(cwd) (literal QWEN_HOME resolved against cwd, else ~/.qwen)
func QwenRuntimeDirWithCWD(cwd string) string {
	if v, ok := os.LookupEnv("QWEN_RUNTIME_DIR"); ok && v != "" {
		return resolveQwenPath(v, cwd)
	}
	cfg, _ := LoadEffectiveQwenSettings(cwd)
	return QwenRuntimeDirFromSettings(cfg, cwd)
}

// ReadQwenSettings reads and parses Qwen Code's JSONC settings file from QwenSettingsPath().
func ReadQwenSettings() (QwenSettings, error) {
	return ReadQwenSettingsWithCWD("")
}

// isECMAScriptLineTerminator matches ECMA-262 §12.3 LineTerminator:
// LF (\n), CR (\r), LS (\u2028), and PS (\u2029).
func isECMAScriptLineTerminator(r rune) bool {
	return r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029'
}

func isQwenDotEnvLineStart(s string, pos int) bool {
	if pos == 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(s[:pos])
	return isECMAScriptLineTerminator(r)
}

func isQwenDotEnvLineEnd(s string, pos int) bool {
	if pos >= len(s) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[pos:])
	return isECMAScriptLineTerminator(r)
}

func nextQwenDotEnvLineStartAfter(s string, pos int) (int, bool) {
	for i := pos; i < len(s); {
		r, sz := utf8.DecodeRuneInString(s[i:])
		i += sz
		if isECMAScriptLineTerminator(r) {
			return i, true
		}
	}
	return len(s), false
}

func isQwenDotEnvKeyByte(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '.' || b == '-'
}

// matchQwenDotEnvLineEnding matches ECMAScript `\s*(?:#.*)?$` under /m where
// `.` excludes ECMAScript LineTerminators (\n, \r, \u2028, \u2029).
func matchQwenDotEnvLineEnding(s string, pos int) (int, bool) {
	q := pos
	for q < len(s) {
		r, sz := utf8.DecodeRuneInString(s[q:])
		if !isECMAScriptWhiteSpace(r) {
			break
		}
		q += sz
	}
	if q < len(s) && s[q] == '#' {
		q++
		for q < len(s) {
			r, sz := utf8.DecodeRuneInString(s[q:])
			if isECMAScriptLineTerminator(r) {
				break
			}
			q += sz
		}
		return q, true
	}
	for {
		if isQwenDotEnvLineEnd(s, q) {
			return q, true
		}
		if q <= pos {
			return 0, false
		}
		_, sz := utf8.DecodeLastRuneInString(s[pos:q])
		q -= sz
	}
}

// matchQwenDotEnvKeyAndSep matches `([\w.-]+)(?:\s*=\s*?|:\s+?)` starting at pos.
// Because the optional value + line-ending tail always succeeds at the minimal lazy
// separator width (k=0 for `=\s*?`, k=1 for `:\s+?`), sepEnd is uniquely determined.
func matchQwenDotEnvKeyAndSep(s string, pos int) (key string, sepEnd int, ok bool) {
	keyStart := pos
	keyEnd := pos
	for keyEnd < len(s) && isQwenDotEnvKeyByte(s[keyEnd]) {
		keyEnd++
	}
	if keyEnd == keyStart {
		return "", 0, false
	}
	key = s[keyStart:keyEnd]

	// Alt 1: \s*=\s*? (lazy k=0 -> sepEnd = eqPos + 1)
	p := keyEnd
	for p < len(s) {
		r, sz := utf8.DecodeRuneInString(s[p:])
		if !isECMAScriptWhiteSpace(r) {
			break
		}
		p += sz
	}
	if p < len(s) && s[p] == '=' {
		return key, p + 1, true
	}

	// Alt 2: :\s+? directly at keyEnd (lazy k=1 -> sepEnd = keyEnd + 1 + firstWSRuneSize)
	if keyEnd < len(s) && s[keyEnd] == ':' && keyEnd+1 < len(s) {
		r, sz := utf8.DecodeRuneInString(s[keyEnd+1:])
		if isECMAScriptWhiteSpace(r) {
			return key, keyEnd + 1 + sz, true
		}
	}
	return "", 0, false
}

// matchQwenDotEnvValueAndTail matches:
// (\s*'(?:\\'|[^'])*'|\s*"(?:\\"|[^"])*"|\s*`(?:\\`|[^`])*`|[^#\r\n]+)?\s*(?:#.*)?$
// starting at sepEnd.
func matchQwenDotEnvValueAndTail(s string, sepEnd int) (rawVal string, endPos int, ok bool) {
	// Alt 1/2/3: \s* followed by single-, double-, or backtick-quoted value.
	q := sepEnd
	for q < len(s) {
		r, sz := utf8.DecodeRuneInString(s[q:])
		if !isECMAScriptWhiteSpace(r) {
			break
		}
		q += sz
	}
	if q < len(s) && (s[q] == '\'' || s[q] == '"' || s[q] == '`') {
		quote := s[q]
		var closePositions []int
		for i := q + 1; i < len(s); {
			if s[i] == '\\' && i+1 < len(s) && s[i+1] == quote {
				// Backtrack option: consume '\' as [^q], closing quote is s[i+1] -> ends at i+2.
				closePositions = append(closePositions, i+2)
				// Greedy option: consume '\\q' and keep scanning.
				i += 2
				continue
			}
			if s[i] == quote {
				closePositions = append(closePositions, i+1)
				break
			}
			i++
		}
		for idx := len(closePositions) - 1; idx >= 0; idx-- {
			cp := closePositions[idx]
			if tailEnd, tailOK := matchQwenDotEnvLineEnding(s, cp); tailOK {
				return s[sepEnd:cp], tailEnd, true
			}
		}
	}

	// Alt 4: [^#\r\n]+
	end := sepEnd
	for end < len(s) && s[end] != '#' && s[end] != '\r' && s[end] != '\n' {
		end++
	}
	if end > sepEnd {
		if tailEnd, tailOK := matchQwenDotEnvLineEnding(s, end); tailOK {
			return s[sepEnd:end], tailEnd, true
		}
	}

	// Alt 5: omitted value
	if tailEnd, tailOK := matchQwenDotEnvLineEnding(s, sepEnd); tailOK {
		return "", tailEnd, true
	}
	return "", 0, false
}

// matchQwenDotEnvLineAt attempts to match Qwen 0.29.5 dotenv LINE starting at startPos
// (caller guarantees isQwenDotEnvLineStart(s, startPos)).
func matchQwenDotEnvLineAt(s string, startPos int) (key, rawVal string, endPos, firstNonWS int, ok bool) {
	p := startPos
	for p < len(s) {
		r, sz := utf8.DecodeRuneInString(s[p:])
		if !isECMAScriptWhiteSpace(r) {
			break
		}
		p += sz
	}
	firstNonWS = p
	if p >= len(s) {
		return "", "", 0, firstNonWS, false
	}

	// Choice A: (?:export\s+) followed by key + sep.
	if strings.HasPrefix(s[p:], "export") {
		afterExport := p + len("export")
		if afterExport < len(s) {
			r, sz := utf8.DecodeRuneInString(s[afterExport:])
			if isECMAScriptWhiteSpace(r) {
				keyPos := afterExport + sz
				for keyPos < len(s) {
					r2, sz2 := utf8.DecodeRuneInString(s[keyPos:])
					if !isECMAScriptWhiteSpace(r2) {
						break
					}
					keyPos += sz2
				}
				if k, sepEnd, kOK := matchQwenDotEnvKeyAndSep(s, keyPos); kOK {
					if rv, ep, vOK := matchQwenDotEnvValueAndTail(s, sepEnd); vOK {
						return k, rv, ep, firstNonWS, true
					}
				}
			}
		}
	}

	// Choice B: key + sep directly at firstNonWS.
	if k, sepEnd, kOK := matchQwenDotEnvKeyAndSep(s, p); kOK {
		if rv, ep, vOK := matchQwenDotEnvValueAndTail(s, sepEnd); vOK {
			return k, rv, ep, firstNonWS, true
		}
	}
	return "", "", 0, firstNonWS, false
}

func qwenDotEnvQuoteIndex(b byte) int {
	switch b {
	case '\'':
		return 0
	case '"':
		return 1
	case '`':
		return 2
	default:
		return -1
	}
}

// unquoteQwenDotEnvValue mirrors ECMAScript `value.replace(/^(['"`])([\s\S]*)\1$/mg, "$2")`
// with full ECMA-262 LineTerminator semantics (\n, \r, \u2028, \u2029) in O(len(val)) time.
func unquoteQwenDotEnvValue(val string) string {
	if len(val) < 2 {
		return val
	}
	lastClose := [3]int{-1, -1, -1}
	for i := 0; i < len(val); i++ {
		if qi := qwenDotEnvQuoteIndex(val[i]); qi >= 0 && isQwenDotEnvLineEnd(val, i+1) {
			lastClose[qi] = i
		}
	}
	if lastClose[0] <= 0 && lastClose[1] <= 0 && lastClose[2] <= 0 {
		return val
	}

	var b strings.Builder
	copied := 0
	for i := 0; i < len(val); {
		if isQwenDotEnvLineStart(val, i) {
			if qi := qwenDotEnvQuoteIndex(val[i]); qi >= 0 && lastClose[qi] > i {
				j := lastClose[qi]
				if copied == 0 {
					b.Grow(len(val) - 2)
				}
				b.WriteString(val[copied:i])
				b.WriteString(val[i+1 : j])
				copied = j + 1
				i = j + 1
				continue
			}
		}
		next, ok := nextQwenDotEnvLineStartAfter(val, i)
		if !ok {
			break
		}
		i = next
	}
	if copied == 0 {
		return val
	}
	b.WriteString(val[copied:])
	return b.String()
}

// parseQwenDotEnv parses a .env file matching Qwen 0.29.5's bundled dotenv.parse
// (chunks/chunk-U5CLHIFL.js) with exact ECMA-262 whitespace and LineTerminator semantics:
// ignores blank and '#' comment lines, strips optional leading "export ", supports '=' or ': ',
// handles single-quoted, double-quoted (expanding \n and \r only), and backtick-quoted values
// (including multiline and line-spanning separators), plus inline '#' comments. Later entries win.
func parseQwenDotEnv(raw []byte) map[string]string {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	out := map[string]string{}
	pos := 0
	for pos < len(text) {
		if !isQwenDotEnvLineStart(text, pos) {
			next, ok := nextQwenDotEnvLineStartAfter(text, pos)
			if !ok {
				break
			}
			pos = next
			continue
		}
		key, rawVal, endPos, firstNonWS, ok := matchQwenDotEnvLineAt(text, pos)
		if !ok {
			if firstNonWS >= len(text) {
				break
			}
			next, hasNext := nextQwenDotEnvLineStartAfter(text, firstNonWS)
			if !hasNext {
				break
			}
			pos = next
			continue
		}
		val := trimECMAScriptSpace(rawVal)
		maybeQuote := byte(0)
		if len(val) > 0 {
			maybeQuote = val[0]
		}
		val = unquoteQwenDotEnvValue(val)
		if maybeQuote == '"' {
			val = strings.ReplaceAll(val, `\n`, "\n")
			val = strings.ReplaceAll(val, `\r`, "\r")
		}
		// In JavaScript's dotenv.parse (chunks/chunk-U5CLHIFL.js), obj["__proto__"] = value
		// invokes Object.prototype.__proto__'s setter, which ignores primitive strings and
		// creates no own property.
		if key != "__proto__" {
			out[key] = val
		}
		pos = endPos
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

func detectExternalDotEnvFIFO(dir, leaf string, readErr error) error {
	if readErr == nil || isPathNotExistOrNotDir(readErr) {
		return nil
	}
	fullPath := filepath.Join(dir, leaf)
	if errors.Is(readErr, tasks.ErrFIFO) {
		return fmt.Errorf("dotenv %q: %w", fullPath, readErr)
	}
	if lerr := checkLiteralPathLimitInRoot(nil, fullPath); lerr != nil && errors.Is(lerr, tasks.ErrFIFO) {
		return fmt.Errorf("dotenv %q: %w", fullPath, lerr)
	}
	return nil
}

func truncateAtNUL(s string) string {
	if i := strings.IndexByte(s, 0); i >= 0 {
		return s[:i]
	}
	return s
}

// normalizeNodeProcessEnvWriteKey mirrors Node 22 process.env[key] = val (setenv)
// semantics: keys are truncated at the first NUL byte and empty or '='-containing
// keys are rejected.
func normalizeNodeProcessEnvWriteKey(key string) (string, bool) {
	k := truncateAtNUL(key)
	if k == "" || strings.IndexByte(k, '=') >= 0 {
		return "", false
	}
	return k, true
}

type qwenProcessEnvEqualsMode uint8

const (
	qwenEnvEqualsUnknown     qwenProcessEnvEqualsMode = iota // opaque/ambiguous launcher -> fail closed when glibc vs musl diverge
	qwenEnvEqualsReject                                      // musl, FreeBSD, Windows: getenv("K=P") -> not found
	qwenEnvEqualsValuePrefix                                 // glibc (Linux): CutPrefix(env[K], P+"=")
	qwenEnvEqualsBaseKey                                     // Darwin (Apple Libc __findenv): env[K]
)

const (
	maxLinuxExecClassifyDepth = 4
	maxShellLauncherBytes     = 4096
)

// lookupNodeProcessEnvReadWithMode mirrors Node 22 process.env[rawName] (uv_os_getenv -> libc getenv)
// semantics for a given libc '='-in-key mode:
//   - names are truncated at the first NUL byte;
//   - empty names and leading '=' return not found;
//   - without '=', exact env[name] lookup is performed;
//   - with '=' at eq > 0:
//     - qwenEnvEqualsValuePrefix (Linux glibc): matches env[K] with prefix P+"=" and returns suffix;
//     - qwenEnvEqualsBaseKey (Darwin Apple Libc __findenv): stops at first '=' and returns full env[K];
//     - qwenEnvEqualsReject (Linux musl, FreeBSD, Windows): rejects '=' and returns not found;
//     - qwenEnvEqualsUnknown (opaque Linux launcher): marks ambiguous=true iff glibc and musl would
//       diverge on this exact input (env[K] exists and has prefix P+"="), never asserting a resolved value.
//
// Returns baseKey (the underlying environ key when matched or probed) so callers can enforce
// protected-variable checks on the underlying key in all four modes.
func lookupNodeProcessEnvReadWithMode(env map[string]string, rawName string, mode qwenProcessEnvEqualsMode) (baseKey, val string, ok, ambiguous bool) {
	name := truncateAtNUL(rawName)
	if name == "" {
		return "", "", false, false
	}
	eq := strings.IndexByte(name, '=')
	if eq < 0 {
		v, exists := env[name]
		return name, v, exists, false
	}
	if eq == 0 {
		return "", "", false, false
	}
	baseKey = name[:eq]
	switch mode {
	case qwenEnvEqualsValuePrefix:
		rawVal, exists := env[baseKey]
		if !exists {
			return baseKey, "", false, false
		}
		if after, matched := strings.CutPrefix(rawVal, name[eq+1:]+"="); matched {
			return baseKey, after, true, false
		}
		return baseKey, "", false, false
	case qwenEnvEqualsBaseKey:
		rawVal, exists := env[baseKey]
		return baseKey, rawVal, exists, false
	case qwenEnvEqualsReject:
		return baseKey, "", false, false
	default: // qwenEnvEqualsUnknown
		if rawVal, exists := env[baseKey]; exists && strings.HasPrefix(rawVal, name[eq+1:]+"=") {
			return baseKey, "", false, true
		}
		return baseKey, "", false, false
	}
}

func lookupExecInPATH(pathEnv, name string) string {
	if pathEnv == "" || name == "" {
		return ""
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		cand := filepath.Join(dir, name)
		st, err := os.Stat(cand)
		if err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return cand
		}
	}
	return ""
}

func isPOSIXShellName(base string) bool {
	switch base {
	case "sh", "bash", "dash", "ash", "zsh":
		return true
	default:
		return false
	}
}

func isAnyShellBinaryName(base string) bool {
	switch base {
	case "sh", "bash", "dash", "ash", "zsh", "ksh", "csh", "tcsh", "fish":
		return true
	default:
		return false
	}
}

func isNodeBinaryName(base string) bool {
	if base == "node" || base == "nodejs" {
		return true
	}
	if strings.HasPrefix(base, "node") && len(base) > 4 {
		c := base[4]
		return (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_'
	}
	return false
}

func isDisallowedShellLauncherCommand(cmd string) bool {
	switch cmd {
	case "if", "then", "else", "elif", "fi",
		"case", "esac", "in",
		"for", "while", "until", "do", "done", "select",
		"eval", "source", ".", "test", "[", "[[",
		"set", "export", "unset", "cd", "shift", "return", "exit",
		"true", "false", ":", "!",
		"exec", "command", "builtin", "alias", "unalias",
		"readonly", "local", "typeset", "declare", "read",
		"trap", "umask", "ulimit", "wait", "break", "continue",
		"function", "time", "printf", "echo":
		return true
	}
	return isAnyShellBinaryName(filepath.Base(cmd))
}

func classifyLoaderName(name string) qwenProcessEnvEqualsMode {
	lower := strings.ToLower(name)
	if strings.Contains(lower, "ld-musl") || strings.Contains(lower, "libc.musl") {
		return qwenEnvEqualsReject
	}
	if strings.Contains(lower, "ld-linux") || strings.Contains(lower, "ld64.so") {
		return qwenEnvEqualsValuePrefix
	}
	return qwenEnvEqualsUnknown
}

func classifyOpenLinuxELF(ef *elf.File, binPath string) qwenProcessEnvEqualsMode {
	// Never classify a POSIX shell ELF as Node's libc runtime (e.g. a launcher invoking `/bin/sh ...`).
	if isAnyShellBinaryName(filepath.Base(binPath)) {
		return qwenEnvEqualsUnknown
	}
	resolvedPath := binPath
	if realPath, err := filepath.EvalSymlinks(binPath); err == nil && realPath != "" {
		resolvedPath = realPath
		if isAnyShellBinaryName(filepath.Base(resolvedPath)) {
			return qwenEnvEqualsUnknown
		}
	}

	hasInterp := false
	for _, p := range ef.Progs {
		if p.Type != elf.PT_INTERP || p.Filesz == 0 || p.Filesz > 4096 {
			continue
		}
		hasInterp = true
		interpBytes, rerr := io.ReadAll(io.LimitReader(p.Open(), 4096))
		if rerr != nil {
			continue
		}
		lower := strings.ToLower(strings.TrimRight(string(interpBytes), "\x00"))
		if strings.Contains(lower, "musl") {
			return qwenEnvEqualsReject
		}
		if strings.Contains(lower, "ld-linux") || strings.Contains(lower, "ld64.so") {
			return qwenEnvEqualsValuePrefix
		}
	}

	if libs, lerr := ef.ImportedLibraries(); lerr == nil {
		hasGlibc := false
		for _, lib := range libs {
			lower := strings.ToLower(lib)
			if strings.Contains(lower, "musl") {
				return qwenEnvEqualsReject
			}
			if lower == "libc.so.6" {
				hasGlibc = true
			}
		}
		if hasGlibc {
			return qwenEnvEqualsValuePrefix
		}
	}

	// Dynamic linker invoked directly (e.g. `exec /tmp/alpine/lib/ld-musl-x86_64.so.1 ...`),
	// which is itself ET_DYN with no PT_INTERP or DT_NEEDED.
	if ef.Type == elf.ET_DYN && !hasInterp {
		if sonames, serr := ef.DynString(elf.DT_SONAME); serr == nil {
			for _, soname := range sonames {
				if mode := classifyLoaderName(soname); mode != qwenEnvEqualsUnknown {
					return mode
				}
			}
		}
		if mode := classifyLoaderName(filepath.Base(resolvedPath)); mode != qwenEnvEqualsUnknown {
			return mode
		}
	}

	return qwenEnvEqualsUnknown
}

func classifyLinuxELFEqualsMode(binPath string) qwenProcessEnvEqualsMode {
	if binPath == "" {
		return qwenEnvEqualsUnknown
	}
	f, err := openExternalRegularFileNonBlockFollowingSymlinks(binPath)
	if err != nil {
		return qwenEnvEqualsUnknown
	}
	defer f.Close()
	ef, err := elf.NewFile(f)
	if err != nil {
		return qwenEnvEqualsUnknown
	}
	defer ef.Close()
	return classifyOpenLinuxELF(ef, binPath)
}

const maxLinuxShebangLineBytes = 255

func splitEnvSplitStringWhitespace(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\v' || r == '\f'
	})
}

func parseShebangLine(data []byte) (interp, rest string, ok bool) {
	if len(data) < 2 || data[0] != '#' || data[1] != '!' {
		return "", "", false
	}
	rawLine := data
	if nl := bytes.IndexByte(rawLine, '\n'); nl >= 0 {
		rawLine = rawLine[:nl]
	}
	if bytes.IndexByte(rawLine, 0) >= 0 {
		return "", "", false
	}
	// Match Linux fs/binfmt_script.c: trim trailing ASCII space and tab (never '\r')
	// before applying the 255-byte cutoff so trailing-space-padded shebang lines match Linux.
	trimmedEnd := bytes.TrimRight(rawLine, " \t")
	if len(trimmedEnd) > maxLinuxShebangLineBytes {
		return "", "", false
	}
	line := strings.TrimLeft(string(trimmedEnd[2:]), " \t")
	if line == "" {
		return "", "", false
	}
	if idx := strings.IndexAny(line, " \t"); idx >= 0 {
		return line[:idx], strings.TrimLeft(line[idx+1:], " \t"), true
	}
	return line, "", true
}

type qwenLauncherStatus uint8

const (
	qwenLauncherNormal  qwenLauncherStatus = iota // ordinary or opaque runnable launcher (may reach Qwen)
	qwenLauncherNonExec                           // proven terminal diagnostic or rejected-flag invocation (exits before running Qwen)
)

type qwenEnvShebangStatus uint8

const (
	envShebangValid qwenEnvShebangStatus = iota
	envShebangOpaque
	envShebangNonExec
)

type qwenNodeArgsStatus uint8

const (
	nodeArgsValid qwenNodeArgsStatus = iota
	nodeArgsOpaque
	nodeArgsNonExec
)

type qwenLoaderArgsStatus uint8

const (
	loaderArgsValid qwenLoaderArgsStatus = iota
	loaderArgsOpaque
	loaderArgsNonExec
)

// parseStrictEnvShebangTarget parses the single Linux kernel-supplied argument after
// `#!<path>/env` with exact `-S`/`-S<arg>`/`--split-string=<arg>` parity:
// without split-string, any ASCII whitespace (including '\r') causes Linux env to fail
// (exit 127) and returns envShebangNonExec; with split-string, strips a single trailing '\r'
// (CRLF line ending), returns envShebangOpaque for mid-line '\r' or expansion/quoting/comment
// syntax, splits on ASCII splitter whitespace (' ', '\t', '\v', '\f'), and returns the target
// program and trailing args.
func parseStrictEnvShebangTarget(rest string) (prog string, trailing []string, status qwenEnvShebangStatus) {
	if rest == "" || strings.IndexByte(rest, 0) >= 0 {
		return "", nil, envShebangOpaque
	}
	var (
		payload string
		split   bool
	)
	switch {
	case strings.HasPrefix(rest, "-S"):
		split = true
		payload = rest[2:]
	case strings.HasPrefix(rest, "--split-string="):
		split = true
		payload = rest[len("--split-string="):]
	}
	if split {
		// Allow a single trailing '\r' from CRLF (\r\n) line endings (real env -S treats
		// '\r' as whitespace while Node's JS shebang stripper handles \r\n), but treat
		// any embedded '\r' or shell/env syntax as opaque.
		payload = strings.TrimSuffix(payload, "\r")
		if strings.ContainsAny(payload, "$\\'\"#;\r\x00") {
			return "", nil, envShebangOpaque
		}
		fields := splitEnvSplitStringWhitespace(payload)
		if len(fields) == 0 {
			return "", nil, envShebangOpaque
		}
		prog = fields[0]
		if prog == "" || strings.HasPrefix(prog, "-") || strings.Contains(prog, "=") {
			return "", nil, envShebangOpaque
		}
		return prog, fields[1:], envShebangValid
	}
	if strings.HasPrefix(rest, "-") {
		return "", nil, envShebangOpaque
	}
	if strings.ContainsAny(rest, " \t\r\v\f") {
		// Linux passes everything after `#!<path>/env ` as a single argv[1] without splitting;
		// unsplit spaces or CRLF fail with exit 127 (or print env & exit 0 if containing '=').
		return "", nil, envShebangNonExec
	}
	if strings.ContainsAny(rest, "=$'\"\\#") {
		return "", nil, envShebangOpaque
	}
	return rest, nil, envShebangValid
}

// normalizeLongNodeOpt folds V8/Node v22 long-option underscore aliases (`--max_old_space_size`)
// to their canonical hyphenated spelling (`--max-old-space-size`). Short single-dash options are
// returned unchanged.
func normalizeLongNodeOpt(opt string) string {
	if strings.HasPrefix(opt, "--") {
		return "--" + strings.ReplaceAll(opt[2:], "_", "-")
	}
	return opt
}

// Known Node v22 native positive kBoolean flags (`--foo` sets true, `--no-foo` sets false;
// both bare and `=<anything>` forms are accepted, along with underscore aliases). Includes
// terminal diagnostic flags and Permission Model flags so last-value-wins negation
// (`--version --no-version`, `--permission --no-permission`, `--cpu-prof --no-cpu-prof`)
// matches Node v22 exactly.
var qwenNodePositiveBoolOpts = map[string]bool{
	"--enable-source-maps":                      true,
	"--throw-deprecation":                       true,
	"--pending-deprecation":                     true,
	"--trace-deprecation":                       true,
	"--trace-warnings":                          true,
	"--preserve-symlinks":                       true,
	"--preserve-symlinks-main":                  true,
	"--experimental-transform-types":            true,
	"--experimental-vm-modules":                 true,
	"--experimental-addon-modules":              true,
	"--experimental-async-context-frame":        true,
	"--use-bundled-ca":                          true,
	"--use-openssl-ca":                          true,
	"--use-system-ca":                           true,
	"--use-env-proxy":                           true,
	"--openssl-legacy-provider":                 true,
	"--openssl-shared-config":                   true,
	"--tls-min-v1.0":                            true,
	"--tls-min-v1.1":                            true,
	"--tls-min-v1.2":                            true,
	"--tls-min-v1.3":                            true,
	"--tls-max-v1.2":                            true,
	"--tls-max-v1.3":                            true,
	"--insecure-http-parser":                    true,
	"--zero-fill-buffers":                       true,
	"--disable-sigusr1":                         true,
	"--disable-wasm-trap-handler":               true,
	"--enable-network-family-autoselection":     true,
	"--frozen-intrinsics":                       true,
	"--cpu-prof":                                true,
	"--heap-prof":                               true,
	"--report-compact":                          true,
	"--report-exclude-env":                      true,
	"--report-exclude-network":                  true,
	"--report-on-fatalerror":                    true,
	"--report-on-signal":                        true,
	"--report-uncaught-exception":               true,
	"--allow-addons":                            true,
	"--allow-child-process":                     true,
	"--allow-wasi":                              true,
	"--allow-worker":                            true,
	"--entry-url":                               true,
	"--trace-sync-io":                           true,
	"--trace-tls":                               true,
	"--trace-uncaught":                          true,
	"--track-heap-objects":                      true,
	"--interactive":                             true,
	"--trace-exit":                              true,
	"--trace-sigint":                            true,
	"--trace-promises":                          true,
	"--trace-atomics-wait":                      true,
	"--trace-env":                               true,
	"--trace-env-js-stack":                      true,
	"--trace-env-native-stack":                  true,
	"--experimental-eventsource":                true,
	"--experimental-import-meta-resolve":        true,
	"--experimental-inspector-network-resource": true,
	"--experimental-network-inspection":         true,
	"--experimental-print-required-tla":         true,
	"--experimental-shadow-realm":               true,
	"--experimental-test-module-mocks":          true,
	"--experimental-wasm-modules":               true,
	"--experimental-webstorage":                 true,
	"--experimental-worker-inspection":          true,
	"--version":                                 true,
	"--help":                                    true,
	"--v8-options":                              true,
	"--completion-bash":                         true,
	"--prof-process":                            true,
	"--build-snapshot":                          true,
	"--check":                                   true,
	"--permission":                              true,
	"--experimental-permission":                 true,
}

// Known Node v22 native negative-default kBoolean flags (`--no-foo` sets true, `--foo` sets
// false; `--no-no-foo` exits 9 as bad option; bare and `=<anything>` forms accepted).
var qwenNodeNegativeDefaultBoolOpts = map[string]bool{
	"--no-warnings":                        true,
	"--no-deprecation":                     true,
	"--no-addons":                          true,
	"--no-global-search-paths":             true,
	"--no-experimental-strip-types":        true,
	"--no-experimental-detect-module":      true,
	"--no-experimental-require-module":     true,
	"--no-experimental-fetch":              true,
	"--no-experimental-sqlite":             true,
	"--no-experimental-websocket":          true,
	"--no-network-family-autoselection":    true,
	"--no-force-async-hooks-checks":        true,
	"--no-extra-info-on-fatal-exception":   true,
	"--no-experimental-global-navigator":   true,
	"--no-experimental-repl-await":         true,
	"--no-experimental-global-customevent": true,
	"--no-experimental-global-webcrypto":   true,
}

// Known Node v22 non-negatable safe flags (such as --trace-events-enabled) that accept bare
// form or `=<non-empty>` in both CLI and NODE_OPTIONS, but exit 9 on empty `=` or any
// `--no-`/`--no` negation (`is an invalid negation` / `bad option`).
var qwenNodeNonNegatableBoolOpts = map[string]bool{
	"--trace-events-enabled": true,
	"--node-memory-debug":    true,
}

// Known Node v22 V8 boolean flags that accept bare `--foo`, `--no-foo`, and compact `--nofoo`
// on CLI (hyphen or underscore) but reject `=<val>` with exit 9 (`illegal value for flag ...
// of type bool`) and reject compact `--nofoo` inside NODE_OPTIONS with exit 9.
var qwenSafeNodeV8BoolOpts = map[string]bool{
	"--expose-gc":                             true,
	"--expose-wasm":                           true,
	"--disallow-code-generation-from-strings": true,
	"--jitless":                               true,
	"--huge-max-old-generation-size":          true,
	"--abort-on-uncaught-exception":           true,
	"--prof":                                  true,
	"--logfile-per-isolate":                   true,
	"--interpreted-frames-native-stack":       true,
	"--log-ic":                                true,
	"--log-maps":                              true,
	"--log-code":                              true,
	"--log-all":                               true,
	"--log-function-events":                   true,
	"--log-source-code":                       true,
	"--log-deopt":                             true,
	"--log-internal-timer-events":             true,
}

// resolveNodeBoolOpt resolves a normalized long boolean option (`--foo`, `--no-foo`, or V8
// compact `--nofoo`) against Node v22's positive, negative-default, non-negatable, and V8
// boolean flag tables. Invalid negations such as `--no-no-warnings`, `--no-trace-events-enabled`,
// `--noenable-source-maps`, or `--noinspect` return invalid=true (Node v22 exits 9).
func resolveNodeBoolOpt(normOpt string) (canonKey string, setVal bool, isV8 bool, isCompactV8Neg bool, invalid bool, ok bool) {
	if !strings.HasPrefix(normOpt, "--") {
		return "", false, false, false, false, false
	}
	if normOpt == "--experimental-permission" {
		return "--permission", true, false, false, false, true
	}
	if normOpt == "--no-experimental-permission" {
		return "--permission", false, false, false, false, true
	}
	if qwenNodeNegativeDefaultBoolOpts[normOpt] {
		return normOpt, true, false, false, false, true
	}
	if strings.HasPrefix(normOpt, "--no-") {
		base := "--" + strings.TrimPrefix(normOpt, "--no-")
		if qwenNodeNegativeDefaultBoolOpts[base] || qwenNodeNonNegatableBoolOpts[base] {
			return "", false, false, false, true, true
		}
		if strings.HasPrefix(base, "--no-") {
			inner := "--" + strings.TrimPrefix(base, "--no-")
			if qwenNodePositiveBoolOpts[inner] || qwenSafeNodeV8BoolOpts[inner] || qwenNodeNonNegatableBoolOpts[inner] {
				return "", false, false, false, true, true
			}
		} else if strings.HasPrefix(base, "--no") {
			inner := "--" + strings.TrimPrefix(base, "--no")
			if qwenNodePositiveBoolOpts[inner] || qwenSafeNodeV8BoolOpts[inner] || qwenNodeNonNegatableBoolOpts[inner] {
				return "", false, false, false, true, true
			}
		}
		if qwenNodePositiveBoolOpts[base] {
			return base, false, false, false, false, true
		}
		if qwenSafeNodeV8BoolOpts[base] {
			return base, false, true, false, false, true
		}
		return "", false, false, false, false, false
	}
	negForm := "--no-" + strings.TrimPrefix(normOpt, "--")
	if qwenNodeNegativeDefaultBoolOpts[negForm] {
		return negForm, false, false, false, false, true
	}
	if qwenNodePositiveBoolOpts[normOpt] {
		return normOpt, true, false, false, false, true
	}
	if qwenSafeNodeV8BoolOpts[normOpt] {
		return normOpt, true, true, false, false, true
	}
	if strings.HasPrefix(normOpt, "--no") {
		pos := "--" + strings.TrimPrefix(normOpt, "--no")
		if qwenSafeNodeV8BoolOpts[pos] {
			return pos, false, true, true, false, true
		}
		if qwenNodePositiveBoolOpts[pos] ||
			qwenNodeNegativeDefaultBoolOpts[pos] ||
			qwenNodeNonNegatableBoolOpts[pos] ||
			qwenSafeNodeOptionalEqOpts[pos] ||
			qwenSafeNodeOneArgOpts[pos] ||
			qwenSafeNodeEqualsOnlyOpts[pos] ||
			qwenSafeNodeV8StringEqualsOnlyOpts[pos] ||
			qwenNodeNonExecNonBoolOpts[pos] {
			return "", false, false, false, true, true
		}
		if strings.HasPrefix(pos, "--no-") {
			inner := "--" + strings.TrimPrefix(pos, "--no-")
			if qwenNodePositiveBoolOpts[inner] || qwenSafeNodeV8BoolOpts[inner] || qwenNodeNonNegatableBoolOpts[inner] {
				return "", false, false, false, true, true
			}
		} else if strings.HasPrefix(pos, "--no") {
			inner := "--" + strings.TrimPrefix(pos, "--no")
			if qwenNodePositiveBoolOpts[inner] || qwenSafeNodeV8BoolOpts[inner] || qwenNodeNonNegatableBoolOpts[inner] {
				return "", false, false, false, true, true
			}
		}
	}
	return "", false, false, false, false, false
}

// Known safe Node v22 options that accept either bare form or =non-empty-value without consuming next arg.
var qwenSafeNodeOptionalEqOpts = map[string]bool{
	"--inspect":      true,
	"--inspect-brk":  true,
	"--inspect-wait": true,
}

// Non-boolean terminal Node v22 options that unconditionally exit before running Qwen.
var qwenNodeNonExecNonBoolOpts = map[string]bool{
	"--build-snapshot-config":   true,
	"--experimental-sea-config": true,
}

// Options disallowed specifically inside NODE_OPTIONS by Node v22 (exit 9:
// "<opt> is not allowed in NODE_OPTIONS"), checked on canonical option keys so both
// positive and negated boolean spellings (e.g. --version and --no-version, --prof and --no-prof)
// are rejected identically to Node v22.
var qwenNodeDisallowedInNodeOptions = map[string]bool{
	"-v":                                        true,
	"--version":                                 true,
	"-h":                                        true,
	"--help":                                    true,
	"--v8-options":                              true,
	"--completion-bash":                         true,
	"--prof-process":                            true,
	"--build-snapshot":                          true,
	"--build-snapshot-config":                   true,
	"--experimental-sea-config":                 true,
	"-c":                                        true,
	"--check":                                   true,
	"-i":                                        true,
	"--interactive":                             true,
	"-e":                                        true,
	"--eval":                                    true,
	"-p":                                        true,
	"--print":                                   true,
	"--prof":                                    true,
	"--logfile":                                 true,
	"--logfile-per-isolate":                     true,
	"--log-ic":                                  true,
	"--log-maps":                                true,
	"--log-code":                                true,
	"--log-all":                                 true,
	"--log-function-events":                     true,
	"--log-source-code":                         true,
	"--log-deopt":                               true,
	"--log-internal-timer-events":               true,
	"--expose-wasm":                             true,
	"--test":                                    true,
	"--watch":                                   true,
	"--run":                                     true,
	"--experimental-inspector-network-resource": true,
	"--experimental-network-inspection":         true,
	"--experimental-test-module-mocks":          true,
	"--experimental-worker-inspection":          true,
}

// Known safe Node v22 V8 size_t flags that ONLY accept --opt=<val> parsed by V8 TryParseUnsigned
// (empty string resets to default 0; otherwise C strtoul base-10 with optional leading ASCII
// isspace, optional +/- sign, and all remaining bytes ASCII decimal digits).
// Space-separated `--opt <val>` or invalid values cause Node v22 to exit 9.
var qwenSafeNodeEqualsOnlyOpts = map[string]bool{
	"--max-old-space-size":  true,
	"--max-semi-space-size": true,
}

// Known safe Node v22 V8 string flags that accept `--opt=<val>` (including empty `--opt=`) on CLI,
// are disallowed in NODE_OPTIONS (exit 9), reject `--no-*`/`--no*` negations (exit 9), and are
// NOT 1-arg Node options (bare `--logfile` without `=` does not consume the next CLI arg as a
// Node option value).
var qwenSafeNodeV8StringEqualsOnlyOpts = map[string]bool{
	"--logfile": true,
}

// isValidV8SizeTFlagValue matches V8 flags.cc TryParseUnsigned for size_t flags
// (--max-old-space-size, --max-semi-space-size) on Node v22:
//   - empty string "" resets to default 0 (accepted)
//   - otherwise skip leading C isspace, optional single '+' or '-', then 1+ ASCII digits to end.
func isValidV8SizeTFlagValue(val string) bool {
	if val == "" {
		return true
	}
	i := 0
	for i < len(val) {
		switch val[i] {
		case ' ', '\t', '\n', '\v', '\f', '\r':
			i++
		default:
			goto sign
		}
	}
sign:
	if i < len(val) && (val[i] == '+' || val[i] == '-') {
		i++
	}
	if i >= len(val) {
		return false
	}
	for ; i < len(val); i++ {
		if val[i] < '0' || val[i] > '9' {
			return false
		}
	}
	return true
}

// Known safe Node v22 1-arg execution options (accept either --opt=val or --opt val,
// subject to per-option value validation in validateNodeOneArgOptValue).
var qwenSafeNodeOneArgOpts = map[string]bool{
	"-C":                                             true,
	"--conditions":                                   true,
	"--disable-warning":                              true,
	"--disable-proto":                                true,
	"--dns-result-order":                             true,
	"--redirect-warnings":                            true,
	"--title":                                        true,
	"--unhandled-rejections":                         true,
	"--icu-data-dir":                                 true,
	"--openssl-config":                               true,
	"--tls-cipher-list":                              true,
	"--tls-keylog":                                   true,
	"--max-http-header-size":                         true,
	"--max-old-space-size-percentage":                true,
	"--v8-pool-size":                                 true,
	"--diagnostic-dir":                               true,
	"--heapsnapshot-near-heap-limit":                 true,
	"--localstorage-file":                            true,
	"--report-directory":                             true,
	"--report-dir":                                   true,
	"--report-filename":                              true,
	"--report-signal":                                true,
	"--trace-event-categories":                       true,
	"--trace-event-file-pattern":                     true,
	"--trace-require-module":                         true,
	"--use-largepages":                               true,
	"--network-family-autoselection-attempt-timeout": true,
	"--experimental-default-type":                    true,
	"--input-type":                                   true,
	"--inspect-port":                                 true,
	"--debug-port":                                   true,
	"--inspect-publish-uid":                          true,
	"--cpu-prof-dir":                                 true,
	"--cpu-prof-interval":                            true,
	"--cpu-prof-name":                                true,
	"--heap-prof-dir":                                true,
	"--heap-prof-interval":                           true,
	"--heap-prof-name":                               true,
	"--allow-fs-read":                                true,
	"--allow-fs-write":                               true,
	"--secure-heap":                                  true,
	"--secure-heap-min":                              true,
	"--heapsnapshot-signal":                          true,
}

// Catchable POSIX signal names accepted by Node v22 `--heapsnapshot-signal` on Linux
// (all 31 keys of os.constants.signals except uncatchable SIGKILL and SIGSTOP).
var qwenValidNodeSignals = map[string]bool{
	"SIGHUP":    true,
	"SIGINT":    true,
	"SIGQUIT":   true,
	"SIGILL":    true,
	"SIGTRAP":   true,
	"SIGABRT":   true,
	"SIGIOT":    true,
	"SIGBUS":    true,
	"SIGFPE":    true,
	"SIGUSR1":   true,
	"SIGSEGV":   true,
	"SIGUSR2":   true,
	"SIGPIPE":   true,
	"SIGALRM":   true,
	"SIGTERM":   true,
	"SIGSTKFLT": true,
	"SIGCHLD":   true,
	"SIGCONT":   true,
	"SIGTSTP":   true,
	"SIGTTIN":   true,
	"SIGTTOU":   true,
	"SIGURG":    true,
	"SIGXCPU":   true,
	"SIGXFSZ":   true,
	"SIGVTALRM": true,
	"SIGPROF":   true,
	"SIGWINCH":  true,
	"SIGIO":     true,
	"SIGPOLL":   true,
	"SIGPWR":    true,
	"SIGSYS":    true,
}

// isValidNodeInspectorHostPort matches Node v22 ParseHostPort (src/node_options.cc) for
// --inspect, --inspect-brk, --inspect-wait, --inspect-port, and --debug-port: any all-ASCII-digit
// port component must equal 0 or lie in 1024..65535 (values 1..1023, >= 65536, or uint64 overflow
// exit 9 before running any script).
func isValidNodeInspectorHostPort(val string) bool {
	portStr := val
	if lastColon := strings.LastIndexByte(val, ':'); lastColon >= 0 {
		if strings.HasPrefix(val, "[") {
			closeIdx := strings.IndexByte(val, ']')
			if closeIdx < 0 || lastColon < closeIdx {
				return true // bracketed IPv6 host without :port, e.g. "[::1]"
			}
		}
		portStr = val[lastColon+1:]
	}
	if portStr == "" {
		return true
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return true // non-numeric host/suffix accepted by Node ParseHostPort
		}
	}
	port, err := strconv.ParseUint(portStr, 10, 64)
	if err != nil {
		return false
	}
	return port == 0 || (port >= 1024 && port <= 65535)
}

const (
	maxNodePackageWalkDepth = 64
	maxNodePackageJSONBytes = 1 << 20 // 1 MiB cap for package.json reads
)

// isNodeESMEntryScript statically determines whether Node v22 treats scriptPath as an ES
// module entry point (causing `--input-type=...` to exit 1 with ERR_INPUT_TYPE_NOT_ALLOWED
// before executing any user code). Pure-static, zero-exec, and nonblocking.
func isNodeESMEntryScript(scriptPath string, preserveSymlinksMain bool) (isESM bool, known bool) {
	if !filepath.IsAbs(scriptPath) {
		return false, false
	}
	resolved := filepath.Clean(scriptPath)
	if !preserveSymlinksMain {
		if realPath, err := filepath.EvalSymlinks(scriptPath); err == nil && realPath != "" {
			resolved = filepath.Clean(realPath)
		}
	}
	switch strings.ToLower(filepath.Ext(resolved)) {
	case ".mjs":
		return true, true
	case ".cjs":
		return false, true
	}

	dir := filepath.Dir(resolved)
	for depth := 0; depth < maxNodePackageWalkDepth; depth++ {
		if filepath.Base(dir) == "node_modules" {
			return false, true
		}
		pkgPath := filepath.Join(dir, "package.json")
		f, err := openExternalRegularFileNonBlockFollowingSymlinks(pkgPath)
		if err != nil {
			if !isPathNotExistOrNotDir(err) {
				return false, false
			}
		} else {
			raw, rerr := io.ReadAll(io.LimitReader(f, maxNodePackageJSONBytes+1))
			_ = f.Close()
			if rerr != nil || len(raw) > maxNodePackageJSONBytes {
				return false, false
			}
			var pkg struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(raw, &pkg); err != nil {
				return false, false
			}
			return pkg.Type == "module", true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false, true
		}
		dir = parent
	}
	return false, false
}

// validateNodeOneArgOptValue enforces Node v22 empty-value, range, and enumeration
// constraints for recognized 1-arg options in both `--opt=val` (hasEq=true) and
// `--opt val` (hasEq=false) forms.
func validateNodeOneArgOptValue(normOpt, val string, hasEq bool) qwenNodeArgsStatus {
	if hasEq && val == "" {
		return nodeArgsNonExec
	}
	switch normOpt {
	case "--max-old-space-size-percentage":
		if !hasEq && val == "" {
			return nodeArgsValid
		}
		trimmed := strings.TrimLeft(val, " \t\n\v\f\r")
		if strings.ContainsRune(trimmed, '_') {
			return nodeArgsNonExec
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimLeft(trimmed, "+-")), "0x") {
			return nodeArgsOpaque
		}
		f, err := strconv.ParseFloat(trimmed, 64)
		if err == nil && math.IsNaN(f) {
			return nodeArgsOpaque
		}
		if err == nil && !math.IsInf(f, 0) && f > 0 && f <= 100 {
			return nodeArgsValid
		}
		return nodeArgsNonExec
	case "--disable-proto":
		if val == "delete" || val == "throw" || (!hasEq && val == "") {
			return nodeArgsValid
		}
		return nodeArgsNonExec
	case "--dns-result-order":
		if val == "ipv4first" || val == "ipv6first" || val == "verbatim" || (!hasEq && val == "") {
			return nodeArgsValid
		}
		return nodeArgsNonExec
	case "--unhandled-rejections":
		if val == "strict" || val == "warn" || val == "none" || val == "throw" || val == "warn-with-error-code" || (!hasEq && val == "") {
			return nodeArgsValid
		}
		return nodeArgsNonExec
	case "--use-largepages":
		if val == "off" || val == "on" || val == "silent" {
			return nodeArgsValid
		}
		return nodeArgsNonExec
	case "--experimental-default-type":
		if val == "module" || val == "commonjs" || (!hasEq && val == "") {
			return nodeArgsValid
		}
		return nodeArgsNonExec
	case "--input-type":
		switch val {
		case "module", "commonjs", "module-typescript", "commonjs-typescript":
			return nodeArgsValid
		case "":
			if !hasEq {
				return nodeArgsOpaque
			}
			return nodeArgsNonExec
		default:
			return nodeArgsNonExec
		}
	case "--trace-require-module":
		if val == "all" || val == "no-node-modules" || (!hasEq && val == "") {
			return nodeArgsValid
		}
		return nodeArgsNonExec
	case "--inspect-port", "--debug-port":
		if !hasEq && val == "" {
			return nodeArgsValid
		}
		if !isValidNodeInspectorHostPort(val) {
			return nodeArgsNonExec
		}
		return nodeArgsValid
	case "--inspect-publish-uid":
		if !hasEq && val == "" {
			return nodeArgsValid
		}
		validCount := 0
		for _, part := range strings.Split(val, ",") {
			if part == "" {
				continue
			}
			if part != "stderr" && part != "http" {
				return nodeArgsNonExec
			}
			validCount++
		}
		if validCount == 0 {
			return nodeArgsOpaque
		}
		return nodeArgsValid
	case "--heap-prof-interval":
		if !hasEq && val == "" {
			return nodeArgsOpaque
		}
		n := parseCStrtoullBase10(val)
		if n >= uint64(1)<<63 {
			return nodeArgsNonExec
		}
		if n == 0 {
			return nodeArgsOpaque
		}
		return nodeArgsValid
	case "--secure-heap":
		if !hasEq && val == "" {
			return nodeArgsValid
		}
		n := parseCStrtollBase10(val)
		if n < 0 || (n > 0 && (n&(n-1)) != 0) {
			return nodeArgsNonExec
		}
		return nodeArgsValid
	case "--heapsnapshot-signal":
		if !hasEq && val == "" {
			return nodeArgsValid
		}
		if qwenValidNodeSignals[val] {
			return nodeArgsValid
		}
		return nodeArgsNonExec
	default:
		return nodeArgsValid
	}
}

// parseNodeOptionsEnvVar tokenizes NODE_OPTIONS matching Node v22 src/node_options.cc
// (ParseNodeOptionsEnvVar): rejects NUL bytes, treats '"' as the only string delimiter
// (single quotes are literal characters), interprets '\' escapes ONLY inside double quotes,
// splits tokens ONLY on ASCII space (' ') outside double quotes, and rejects unterminated
// strings or trailing escapes inside strings.
func parseNodeOptionsEnvVar(raw string) ([]string, bool) {
	if strings.IndexByte(raw, 0) >= 0 {
		return nil, false
	}
	var args []string
	isInString := false
	willStartNewArg := true
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '\\' && isInString {
			if i+1 == len(raw) {
				return nil, false
			}
			i++
			c = raw[i]
		} else if c == ' ' && !isInString {
			willStartNewArg = true
			continue
		} else if c == '"' {
			isInString = !isInString
			continue
		}
		if willStartNewArg {
			args = append(args, string(c))
			willStartNewArg = false
		} else {
			args[len(args)-1] += string(c)
		}
	}
	if isInString {
		return nil, false
	}
	return args, true
}

// parseCStrtoullBase10 mirrors C strtoull(s, nullptr, 10) used by Node v22 kUInteger options
// (--cpu-prof-interval, --heap-prof-interval): skips leading C ASCII whitespace, parses optional
// single '+' or '-', consumes consecutive ASCII decimal digits stopping at the first non-digit,
// clamps magnitude overflow to math.MaxUint64, and wraps leading '-' via unary two's-complement.
func parseCStrtoullBase10(s string) uint64 {
	i := 0
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\n', '\v', '\f', '\r':
			i++
		default:
			goto sign
		}
	}
sign:
	neg := false
	if i < len(s) {
		if s[i] == '-' {
			neg = true
			i++
		} else if s[i] == '+' {
			i++
		}
	}
	var mag uint64
	hasDigit := false
	overflow := false
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		hasDigit = true
		d := uint64(s[i] - '0')
		if !overflow {
			if mag > (math.MaxUint64-d)/10 {
				overflow = true
				mag = math.MaxUint64
			} else {
				mag = mag*10 + d
			}
		}
		i++
	}
	if !hasDigit {
		return 0
	}
	if overflow {
		return math.MaxUint64
	}
	if neg {
		return -mag
	}
	return mag
}

// parseCStrtollBase10 mirrors C strtoll(s, nullptr, 10) used by Node v22 kInteger options
// (--secure-heap, --secure-heap-min): skips leading C ASCII whitespace, parses optional
// single '+' or '-', consumes consecutive ASCII decimal digits stopping at the first non-digit,
// and clamps overflow to math.MaxInt64 / math.MinInt64.
func parseCStrtollBase10(s string) int64 {
	i := 0
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\n', '\v', '\f', '\r':
			i++
		default:
			goto sign
		}
	}
sign:
	neg := false
	if i < len(s) {
		if s[i] == '-' {
			neg = true
			i++
		} else if s[i] == '+' {
			i++
		}
	}
	limit := uint64(math.MaxInt64)
	if neg {
		limit = uint64(1) << 63
	}
	var mag uint64
	hasDigit := false
	overflow := false
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		hasDigit = true
		d := uint64(s[i] - '0')
		if !overflow {
			if mag > (limit-d)/10 {
				overflow = true
			} else {
				mag = mag*10 + d
			}
		}
		i++
	}
	if !hasDigit {
		return 0
	}
	if overflow {
		if neg {
			return math.MinInt64
		}
		return math.MaxInt64
	}
	if neg {
		if mag == uint64(1)<<63 {
			return math.MinInt64
		}
		return -int64(mag)
	}
	return int64(mag)
}

type nodeScalarOptVal struct {
	val   string
	hasEq bool
}

type nodeOptionEvalState struct {
	sawOpaque         bool
	anyStageTruncated bool
	sawEvalOrPrint    bool
	sawAllowFS        bool
	boolState         map[string]bool
	scalars           map[string]nodeScalarOptVal
}

func (s *nodeOptionEvalState) setBool(canonKey string, val bool) {
	if s.boolState == nil {
		s.boolState = make(map[string]bool)
	}
	if canonKey == "--expose-wasm" {
		s.boolState["--no-expose-wasm"] = !val
		return
	}
	s.boolState[canonKey] = val
}

func (s *nodeOptionEvalState) hasDefinitiveConflict() bool {
	return (s.boolState["--use-bundled-ca"] && s.boolState["--use-openssl-ca"]) ||
		(s.boolState["--tls-min-v1.3"] && s.boolState["--tls-max-v1.2"])
}

func (s *nodeOptionEvalState) recordScalar(normOpt, val string, hasEq bool) {
	if s.scalars == nil {
		s.scalars = make(map[string]nodeScalarOptVal)
	}
	if normOpt == "--report-dir" {
		normOpt = "--report-directory"
	}
	s.scalars[normOpt] = nodeScalarOptVal{val: val, hasEq: hasEq}
	if normOpt == "--allow-fs-read" || normOpt == "--allow-fs-write" {
		s.sawAllowFS = true
	}
}

// checkStageOptions mirrors Node v22 C++ CheckOptions(), which runs at the end of Stage 1
// (NODE_OPTIONS) and again at the end of Stage 2 (CLI args) over the cumulative effective
// boolean and scalar option state (last-value-wins).
func (s *nodeOptionEvalState) checkStageOptions(finalStage bool) qwenNodeArgsStatus {
	if s.hasDefinitiveConflict() {
		return nodeArgsNonExec
	}
	if s.anyStageTruncated {
		return nodeArgsValid
	}

	// Profiling companion checks against effective final boolean & scalar values.
	cpuProfOptActive := false
	if sv, ok := s.scalars["--cpu-prof-dir"]; ok && sv.val != "" {
		cpuProfOptActive = true
	}
	if sv, ok := s.scalars["--cpu-prof-name"]; ok && sv.val != "" {
		cpuProfOptActive = true
	}
	if sv, ok := s.scalars["--cpu-prof-interval"]; ok {
		if parseCStrtoullBase10(sv.val) != 1000 {
			cpuProfOptActive = true
		}
	}
	if cpuProfOptActive && !s.boolState["--cpu-prof"] {
		return nodeArgsNonExec
	}

	heapProfOptActive := false
	if sv, ok := s.scalars["--heap-prof-dir"]; ok && sv.val != "" {
		heapProfOptActive = true
	}
	if sv, ok := s.scalars["--heap-prof-name"]; ok && sv.val != "" {
		heapProfOptActive = true
	}
	if sv, ok := s.scalars["--heap-prof-interval"]; ok {
		if parseCStrtoullBase10(sv.val) != 524288 {
			heapProfOptActive = true
		}
	}
	if heapProfOptActive && !s.boolState["--heap-prof"] {
		return nodeArgsNonExec
	}

	if s.sawAllowFS && !s.boolState["--permission"] {
		return nodeArgsNonExec
	}

	// C++ CheckOptions() scalar validations (executed at end of both Stage 1 and Stage 2).
	for _, optName := range []string{
		"--max-old-space-size-percentage",
		"--disable-proto",
		"--unhandled-rejections",
		"--use-largepages",
		"--experimental-default-type",
		"--input-type",
		"--trace-require-module",
		"--inspect-publish-uid",
	} {
		sv, ok := s.scalars[optName]
		if !ok {
			continue
		}
		st := validateNodeOneArgOptValue(optName, sv.val, sv.hasEq)
		if st == nodeArgsNonExec {
			return nodeArgsNonExec
		}
		if finalStage && st == nodeArgsOpaque {
			s.sawOpaque = true
		}
	}

	// Power-of-two checks in C++ CheckOptions() using exact C strtoll base-10 conversion:
	// --secure-heap (when > 0) and --secure-heap-min (clamped to std::min(secureHeap, minVal)
	// before power-of-two check, matching Node v22 PerProcessOptions::CheckOptions).
	var secureHeap int64
	if sv, ok := s.scalars["--secure-heap"]; ok && sv.val != "" {
		secureHeap = parseCStrtollBase10(sv.val)
		if secureHeap > 0 && (secureHeap&(secureHeap-1)) != 0 {
			return nodeArgsNonExec
		}
	}
	if secureHeap > 0 {
		if sv, ok := s.scalars["--secure-heap-min"]; ok && sv.val != "" {
			secureHeapMin := parseCStrtollBase10(sv.val)
			if secureHeapMin > secureHeap {
				s.scalars["--secure-heap-min"] = nodeScalarOptVal{val: strconv.FormatInt(secureHeap, 10)}
				secureHeapMin = secureHeap
			}
			if secureHeapMin > 0 && (secureHeapMin&(secureHeapMin-1)) != 0 {
				return nodeArgsNonExec
			}
		}
	}
	return nodeArgsValid
}

// checkFinalOptions runs post-Stage-2 startup checks that Node v22 and Qwen Code perform once
// after both NODE_OPTIONS and CLI arguments have been merged (terminal diagnostic flags,
// live-verified Qwen runtime incompatibilities, pre_execution.js, OpenSSL init, heap profiler
// startup, and ESM module loader `--input-type` compatibility).
func (s *nodeOptionEvalState) checkFinalOptions(scriptPath string) qwenNodeArgsStatus {
	if s.hasDefinitiveConflict() {
		return nodeArgsNonExec
	}
	if s.anyStageTruncated {
		return nodeArgsOpaque
	}

	// Terminal Node diagnostic booleans (effective final value after any `--no-*` negation).
	if s.boolState["--version"] ||
		s.boolState["--help"] ||
		s.boolState["--v8-options"] ||
		s.boolState["--completion-bash"] ||
		s.boolState["--prof-process"] ||
		s.boolState["--build-snapshot"] ||
		s.boolState["--check"] {
		return nodeArgsNonExec
	}

	// Live-verified Qwen 0.29.5 startup/runtime incompatibilities (0 chats, exit 1):
	//   - --permission: disables fchmod during ExtensionStore startup
	//   - --no-experimental-fetch: removes global Headers/fetch (`Headers is not defined`)
	//   - --jitless: disables WASM llhttp used by Node undici fetch (`Connection error`)
	//   - --no-expose-wasm: disables WebAssembly used by Node undici fetch (`Connection error`)
	if s.boolState["--permission"] ||
		s.boolState["--no-experimental-fetch"] ||
		s.boolState["--jitless"] ||
		s.boolState["--no-expose-wasm"] {
		return nodeArgsNonExec
	}

	if s.sawAllowFS {
		return nodeArgsNonExec
	}

	for _, optName := range []string{
		"--dns-result-order",
		"--heapsnapshot-signal",
	} {
		sv, ok := s.scalars[optName]
		if !ok {
			continue
		}
		st := validateNodeOneArgOptValue(optName, sv.val, sv.hasEq)
		if st == nodeArgsNonExec {
			return nodeArgsNonExec
		}
		if st == nodeArgsOpaque {
			s.sawOpaque = true
		}
	}

	if sv, ok := s.scalars["--heap-prof-interval"]; ok && s.boolState["--heap-prof"] {
		n := parseCStrtoullBase10(sv.val)
		if n >= uint64(1)<<63 {
			return nodeArgsNonExec
		}
		if n == 0 {
			s.sawOpaque = true
		}
	}

	if sv, ok := s.scalars["--secure-heap"]; ok && sv.val != "" {
		if parseCStrtollBase10(sv.val) < 0 {
			return nodeArgsNonExec
		}
	}

	if sv, ok := s.scalars["--input-type"]; ok && sv.val != "" && !s.sawEvalOrPrint {
		if scriptPath == "" || !filepath.IsAbs(scriptPath) {
			s.sawOpaque = true
		} else if isESM, known := isNodeESMEntryScript(scriptPath, s.boolState["--preserve-symlinks-main"]); known && isESM {
			return nodeArgsNonExec
		} else if !known {
			s.sawOpaque = true
		}
	}

	if s.sawOpaque {
		return nodeArgsOpaque
	}
	return nodeArgsValid
}

// parseStageWords scans one option stage (either Stage 1 NODE_OPTIONS when inNodeOptions=true, or
// Stage 2 CLI words when inNodeOptions=false) into s. Immediate parse-time failures return
// nodeArgsNonExec directly; boolean and scalar options are stored last-value-wins for stage/final
// checks. Unquoted shell glob words (`w.glob == true`) always mark `sawOpaque = true`, continue
// scanning when the glob is strictly in an `--opt=<glob>` value, and otherwise stop scanning
// further CLI words while allowing already-seen options to be checked in checkStageOptions and
// checkFinalOptions.
func (s *nodeOptionEvalState) parseStageWords(args []strictShellWord, inNodeOptions, requireScript bool, shebangScriptPath string) (scriptPath string, foundScript bool, status qwenNodeArgsStatus) {
	i := 0
	for i < len(args) {
		w := args[i]
		if w.glob {
			s.sawOpaque = true
			if opt, _, hasEq := strings.Cut(w.text, "="); hasEq && strings.HasPrefix(opt, "-") && !strings.ContainsAny(opt, "*?[") {
				normOpt := normalizeLongNodeOpt(opt)
				if normOpt == "--allow-fs-read" || normOpt == "--allow-fs-write" {
					s.sawAllowFS = true
				}
				i++
				continue
			}
			// Bare glob or glob in option name: cannot determine word count/positions, so stop
			// scanning further CLI words and evaluate already-seen non-glob options.
			return "", false, nodeArgsOpaque
		}
		arg := w.text
		if arg == "" {
			return "", false, nodeArgsNonExec
		}
		if arg == "--" {
			if inNodeOptions {
				return "", false, nodeArgsNonExec
			}
			if requireScript {
				if i+1 < len(args) && args[i+1].text != "" {
					if args[i+1].glob {
						s.sawOpaque = true
						foundScript = true
						break
					}
					scriptPath = args[i+1].text
					foundScript = true
					break
				}
				return "", false, nodeArgsNonExec
			}
			// In shebang mode, `--` is only valid as the final token before the kernel-appended script path.
			if i == len(args)-1 {
				scriptPath = shebangScriptPath
				break
			}
			s.sawOpaque = true
			break
		}
		if arg == "-" {
			if inNodeOptions {
				// Node OptionsParser stops parsing NODE_OPTIONS at '-' (non-option) without failing.
				break
			}
			// In CLI mode, Node reads stdin instead of executing a script file.
			return "", false, nodeArgsNonExec
		}
		if !strings.HasPrefix(arg, "-") {
			if inNodeOptions {
				// Node OptionsParser stops parsing NODE_OPTIONS at the first non-option token.
				break
			}
			if requireScript {
				// First positional operand ends Node option parsing; remaining args belong to the script.
				scriptPath = arg
				foundScript = true
				break
			}
			// Unexpected positional operand in shebang trailing args replaces the script path.
			scriptPath = arg
			s.sawOpaque = true
			break
		}
		opt, val, hasEq := strings.Cut(arg, "=")
		if strings.ContainsAny(opt, " \t\r\v\f\n\x00") {
			return "", false, nodeArgsNonExec
		}
		normOpt := normalizeLongNodeOpt(opt)
		if qwenNodeNonExecNonBoolOpts[normOpt] {
			return "", false, nodeArgsNonExec
		}
		if inNodeOptions && qwenNodeDisallowedInNodeOptions[normOpt] {
			return "", false, nodeArgsNonExec
		}
		if hasEq && !strings.HasPrefix(opt, "--") {
			// Node v22 rejects `=` on all short single-dash options with exit 9.
			return "", false, nodeArgsNonExec
		}
		if qwenNodeNonNegatableBoolOpts[normOpt] {
			if normOpt == "--trace-events-enabled" && hasEq {
				if val == "" {
					return "", false, nodeArgsNonExec
				}
				s.setBool(normOpt, true)
				if inNodeOptions {
					// In Node v22, valued --trace-events-enabled=<val> is an alias that stops
					// parsing the remaining NODE_OPTIONS tokens without failing.
					break
				}
				// In Node v22 CLI mode, valued --trace-events-enabled=<val> stops CLI option
				// parsing immediately and treats the very next argv token as the script operand.
				if requireScript {
					if i+1 >= len(args) {
						return "", false, nodeArgsNonExec
					}
					if args[i+1].glob {
						s.sawOpaque = true
						foundScript = true
						break
					}
					if args[i+1].text == "" || strings.HasPrefix(args[i+1].text, "-") {
						return "", false, nodeArgsNonExec
					}
					scriptPath = args[i+1].text
					foundScript = true
					break
				}
				// Shebang mode: kernel appends script path after trailing args.
				if i == len(args)-1 {
					scriptPath = shebangScriptPath
					break
				}
				if args[i+1].glob {
					s.sawOpaque = true
					break
				}
				if args[i+1].text == "" || strings.HasPrefix(args[i+1].text, "-") {
					return "", false, nodeArgsNonExec
				}
				scriptPath = args[i+1].text
				s.sawOpaque = true
				break
			}
			s.setBool(normOpt, true)
			i++
			continue
		}
		if canonKey, setVal, isV8, isCompactV8Neg, invalid, ok := resolveNodeBoolOpt(normOpt); ok {
			if invalid {
				return "", false, nodeArgsNonExec
			}
			if inNodeOptions && (isCompactV8Neg || qwenNodeDisallowedInNodeOptions[canonKey]) {
				return "", false, nodeArgsNonExec
			}
			if isV8 && hasEq {
				// V8 boolean flags reject `=<val>` with exit 9 (illegal value of type bool).
				return "", false, nodeArgsNonExec
			}
			s.setBool(canonKey, setVal)
			i++
			continue
		}
		if hasEq {
			if qwenSafeNodeEqualsOnlyOpts[normOpt] {
				if !isValidV8SizeTFlagValue(val) {
					return "", false, nodeArgsNonExec
				}
				i++
				continue
			}
			if qwenSafeNodeV8StringEqualsOnlyOpts[normOpt] {
				s.recordScalar(normOpt, val, true)
				i++
				continue
			}
			if qwenSafeNodeOptionalEqOpts[normOpt] {
				if val == "" || !isValidNodeInspectorHostPort(val) {
					return "", false, nodeArgsNonExec
				}
				i++
				continue
			}
			if qwenSafeNodeOneArgOpts[normOpt] {
				if val == "" {
					return "", false, nodeArgsNonExec
				}
				if (normOpt == "--inspect-port" || normOpt == "--debug-port") && !isValidNodeInspectorHostPort(val) {
					return "", false, nodeArgsNonExec
				}
				s.recordScalar(normOpt, val, true)
				i++
				continue
			}
			if strings.HasPrefix(normOpt, "--no-") {
				baseOpt := "--" + strings.TrimPrefix(normOpt, "--no-")
				if qwenSafeNodeOptionalEqOpts[baseOpt] || qwenSafeNodeOneArgOpts[baseOpt] || qwenSafeNodeEqualsOnlyOpts[baseOpt] || qwenSafeNodeV8StringEqualsOnlyOpts[baseOpt] {
					return "", false, nodeArgsNonExec
				}
				if strings.HasPrefix(baseOpt, "--no-") {
					innerOpt := "--" + strings.TrimPrefix(baseOpt, "--no-")
					if qwenSafeNodeOptionalEqOpts[innerOpt] || qwenSafeNodeOneArgOpts[innerOpt] || qwenSafeNodeEqualsOnlyOpts[innerOpt] || qwenSafeNodeV8StringEqualsOnlyOpts[innerOpt] {
						return "", false, nodeArgsNonExec
					}
				}
			}
			if normOpt == "--eval" || normOpt == "--print" {
				s.sawEvalOrPrint = true
			}
			// Unrecognized `=`-form option never consumes the next argv token; record opaque and
			// continue scanning so subsequent terminal flags, conflicts, or missing dependencies
			// still return nodeArgsNonExec.
			s.sawOpaque = true
			i++
			continue
		}
		if qwenSafeNodeEqualsOnlyOpts[normOpt] {
			return "", false, nodeArgsNonExec
		}
		switch arg {
		case "-v":
			s.setBool("--version", true)
			i++
			continue
		case "-h":
			s.setBool("--help", true)
			i++
			continue
		case "-c":
			s.setBool("--check", true)
			i++
			continue
		case "-i":
			s.setBool("--interactive", true)
			i++
			continue
		}
		if len(arg) > 2 && arg[0] == '-' && arg[1] != '-' && strings.ContainsAny(arg[1:], "vhc") {
			return "", false, nodeArgsNonExec
		}
		if qwenSafeNodeOptionalEqOpts[normOpt] {
			i++
			continue
		}
		if strings.HasPrefix(normOpt, "--no-") {
			baseOpt := "--" + strings.TrimPrefix(normOpt, "--no-")
			if qwenSafeNodeOptionalEqOpts[baseOpt] {
				i++
				continue
			}
			if qwenSafeNodeOneArgOpts[baseOpt] || qwenSafeNodeEqualsOnlyOpts[baseOpt] || qwenSafeNodeV8StringEqualsOnlyOpts[baseOpt] {
				return "", false, nodeArgsNonExec
			}
			if strings.HasPrefix(baseOpt, "--no-") {
				innerOpt := "--" + strings.TrimPrefix(baseOpt, "--no-")
				if qwenSafeNodeOptionalEqOpts[innerOpt] || qwenSafeNodeOneArgOpts[innerOpt] || qwenSafeNodeEqualsOnlyOpts[innerOpt] || qwenSafeNodeV8StringEqualsOnlyOpts[innerOpt] {
					return "", false, nodeArgsNonExec
				}
			}
		}
		if qwenSafeNodeOneArgOpts[normOpt] {
			if i+1 >= len(args) {
				return "", false, nodeArgsNonExec
			}
			if args[i+1].glob {
				s.sawOpaque = true
				if normOpt == "--allow-fs-read" || normOpt == "--allow-fs-write" {
					s.sawAllowFS = true
				}
				return "", false, nodeArgsOpaque
			}
			nextVal := args[i+1].text
			if strings.HasPrefix(nextVal, "-") {
				return "", false, nodeArgsNonExec
			}
			if (normOpt == "--inspect-port" || normOpt == "--debug-port") && nextVal != "" && !isValidNodeInspectorHostPort(nextVal) {
				return "", false, nodeArgsNonExec
			}
			s.recordScalar(normOpt, nextVal, false)
			i += 2
			continue
		}
		// Unrecognized non-`=` option has unknown arity; enforce already-seen definitive
		// mutual-exclusion conflicts and mark stage truncated/opaque.
		if s.hasDefinitiveConflict() {
			return "", false, nodeArgsNonExec
		}
		s.sawOpaque = true
		s.anyStageTruncated = true
		return "", false, nodeArgsOpaque
	}
	if !inNodeOptions && requireScript && !foundScript {
		return "", false, nodeArgsNonExec
	}
	if !inNodeOptions && !requireScript && scriptPath == "" {
		scriptPath = shebangScriptPath
	}
	return scriptPath, foundScript, nodeArgsValid
}

func stringsToStrictShellWords(args []string) []strictShellWord {
	if len(args) == 0 {
		return nil
	}
	out := make([]strictShellWord, len(args))
	for i, a := range args {
		out[i] = strictShellWord{text: a}
	}
	return out
}

// validateNodeLauncherArgs parses Node CLI options strictly BEFORE the script operand,
// respecting exact Node v22 option arity, underscore normalization, value rules,
// mutually exclusive option combinations, companion dependencies, and `--input-type`
// validation against the executed entry script.
func validateNodeLauncherArgs(args []string, requireScript bool) qwenNodeArgsStatus {
	return validateNodeLauncherArgsWithEnv(args, "", requireScript, "")
}

// validateNodeLauncherArgsWithScript parses Node CLI options strictly BEFORE the script operand
// with an explicit shebang script path and empty NODE_OPTIONS.
func validateNodeLauncherArgsWithScript(args []string, requireScript bool, shebangScriptPath string) qwenNodeArgsStatus {
	return validateNodeLauncherArgsWithEnv(args, "", requireScript, shebangScriptPath)
}

// validateNodeLauncherArgsWithEnv evaluates Node v22 options across both Stage 1 (inherited
// NODE_OPTIONS) and Stage 2 (literal CLI args before the script operand) on a shared option state.
func validateNodeLauncherArgsWithEnv(args []string, nodeOpts string, requireScript bool, shebangScriptPath string) qwenNodeArgsStatus {
	return validateNodeLauncherWordsWithEnv(stringsToStrictShellWords(args), nodeOpts, requireScript, shebangScriptPath)
}

// evalNodeLauncherWordsWithEnv evaluates Node v22 options across both Stage 1 (inherited
// NODE_OPTIONS) and Stage 2 (POSIX shell CLI words before the script operand) on a shared option
// state, returning both the accumulated option state and the classification status.
func evalNodeLauncherWordsWithEnv(args []strictShellWord, nodeOpts string, requireScript bool, shebangScriptPath string) (nodeOptionEvalState, qwenNodeArgsStatus) {
	var state nodeOptionEvalState

	if nodeOpts != "" {
		envArgs, ok := parseNodeOptionsEnvVar(nodeOpts)
		if !ok {
			return state, nodeArgsNonExec
		}
		if len(envArgs) > 0 {
			_, _, st := state.parseStageWords(stringsToStrictShellWords(envArgs), true, false, "")
			if st == nodeArgsNonExec {
				return state, nodeArgsNonExec
			}
			if state.checkStageOptions(false) == nodeArgsNonExec {
				return state, nodeArgsNonExec
			}
		}
	}

	scriptPath, _, st := state.parseStageWords(args, false, requireScript, shebangScriptPath)
	if st == nodeArgsNonExec {
		return state, nodeArgsNonExec
	}
	if state.checkStageOptions(true) == nodeArgsNonExec {
		return state, nodeArgsNonExec
	}
	return state, state.checkFinalOptions(scriptPath)
}

// validateNodeLauncherWordsWithEnv evaluates Node v22 options across both Stage 1 (inherited
// NODE_OPTIONS) and Stage 2 (POSIX shell CLI words before the script operand) on a shared option
// state, preserving glob provenance on unquoted shell wildcard words:
//   - nodeArgsValid: every option in NODE_OPTIONS and before the script operand is a known safe
//     non-glob execution flag whose stage and final effective option state passes Node v22 and Qwen
//     compatibility validation.
//   - nodeArgsNonExec: proven terminal diagnostic, Qwen-incompatible mode (--permission,
//     --no-experimental-fetch, --jitless, --no-expose-wasm), disallowed NODE_OPTIONS flag or syntax
//     error, rejected option spelling or value, mutually exclusive option pair, missing companion
//     flag, invalid final --secure-heap / --secure-heap-min / --heap-prof-interval, `--input-type`
//     on ESM entry, space-separated V8 size_t flag, missing value, or missing script operand.
//   - nodeArgsOpaque: opaque runnable options (e.g. --require, --import, --loader, --env-file,
//     -e/--eval, unquoted glob words without definitive non-exec state, or unrecognized flags).
func validateNodeLauncherWordsWithEnv(args []strictShellWord, nodeOpts string, requireScript bool, shebangScriptPath string) qwenNodeArgsStatus {
	_, st := evalNodeLauncherWordsWithEnv(args, nodeOpts, requireScript, shebangScriptPath)
	return st
}

func parseDirectLoaderTargetWords(args []strictShellWord, loaderMode qwenProcessEnvEqualsMode) (targetProg string, progArgs []strictShellWord, status qwenLoaderArgsStatus) {
	switch loaderMode {
	case qwenEnvEqualsReject: // musl ld-musl (ldso/dynlink.c)
		i := 0
		sawOpaquePreload := false
		for i < len(args) {
			if args[i].glob {
				return "", nil, loaderArgsOpaque
			}
			arg := args[i].text
			if arg == "--" {
				i++
				break
			}
			if !strings.HasPrefix(arg, "-") {
				break
			}
			if opt, val, hasEq := strings.Cut(arg, "="); hasEq {
				switch opt {
				case "--library-path", "--argv0":
					i++
					continue
				case "--preload":
					if strings.Trim(val, " \t:") != "" {
						sawOpaquePreload = true
					}
					i++
					continue
				default:
					return "", nil, loaderArgsNonExec
				}
			}
			switch arg {
			case "--library-path", "--argv0":
				if i+1 >= len(args) {
					return "", nil, loaderArgsNonExec
				}
				if args[i+1].glob {
					return "", nil, loaderArgsOpaque
				}
				i += 2
				continue
			case "--preload":
				if i+1 >= len(args) {
					return "", nil, loaderArgsNonExec
				}
				if args[i+1].glob {
					return "", nil, loaderArgsOpaque
				}
				if strings.Trim(args[i+1].text, " \t:") != "" {
					sawOpaquePreload = true
				}
				i += 2
				continue
			default:
				// musl ld-musl terminates on --list and rejects every other flag (including
				// glibc-only options like --inhibit-cache, --verify, etc.) with exit 1.
				return "", nil, loaderArgsNonExec
			}
		}
		if i >= len(args) || args[i].text == "" {
			return "", nil, loaderArgsNonExec
		}
		if args[i].glob {
			return "", nil, loaderArgsOpaque
		}
		if sawOpaquePreload {
			return "", nil, loaderArgsOpaque
		}
		return args[i].text, args[i+1:], loaderArgsValid

	case qwenEnvEqualsValuePrefix: // glibc ld-linux / ld64.so (elf/rtld.c)
		i := 0
		sawOpaquePreload := false
		for i < len(args) {
			if args[i].glob {
				return "", nil, loaderArgsOpaque
			}
			arg := args[i].text
			if arg == "--" {
				i++
				break
			}
			if !strings.HasPrefix(arg, "-") {
				break
			}
			if strings.Contains(arg, "=") {
				// glibc rtld rejects `=`-form option spellings without running the target.
				return "", nil, loaderArgsNonExec
			}
			switch arg {
			case "--library-path", "--argv0", "--inhibit-rpath",
				"--glibc-hwcaps-prepend", "--glibc-hwcaps-mask":
				if i+1 >= len(args) {
					return "", nil, loaderArgsNonExec
				}
				if args[i+1].glob {
					return "", nil, loaderArgsOpaque
				}
				i += 2
				continue
			case "--inhibit-cache":
				i++
				continue
			case "--preload", "--audit":
				if i+1 >= len(args) {
					return "", nil, loaderArgsNonExec
				}
				if args[i+1].glob {
					return "", nil, loaderArgsOpaque
				}
				if strings.Trim(args[i+1].text, " \t:") != "" {
					sawOpaquePreload = true
				}
				i += 2
				continue
			default:
				// Diagnostic flags (--list, --verify, --list-diagnostics, --list-tunables,
				// --help, --version) and unrecognized flags exit without running the target.
				return "", nil, loaderArgsNonExec
			}
		}
		if i >= len(args) || args[i].text == "" {
			return "", nil, loaderArgsNonExec
		}
		if args[i].glob {
			return "", nil, loaderArgsOpaque
		}
		if sawOpaquePreload {
			return "", nil, loaderArgsOpaque
		}
		return args[i].text, args[i+1:], loaderArgsValid

	default:
		return "", nil, loaderArgsOpaque
	}
}

func parseDirectLoaderTarget(args []string, loaderMode qwenProcessEnvEqualsMode) (targetProg string, progArgs []string, status qwenLoaderArgsStatus) {
	prog, wordArgs, st := parseDirectLoaderTargetWords(stringsToStrictShellWords(args), loaderMode)
	if st != loaderArgsValid {
		return "", nil, st
	}
	if len(wordArgs) > 0 {
		progArgs = make([]string, len(wordArgs))
		for i, w := range wordArgs {
			progArgs[i] = w.text
		}
	}
	return prog, progArgs, st
}

func isDirectDynamicLoaderELF(ef *elf.File) bool {
	if ef == nil || ef.Type != elf.ET_DYN {
		return false
	}
	for _, p := range ef.Progs {
		if p.Type == elf.PT_INTERP && p.Filesz > 0 {
			return false
		}
	}
	if sonames, err := ef.DynString(elf.DT_SONAME); err == nil {
		for _, soname := range sonames {
			if classifyLoaderName(soname) != qwenEnvEqualsUnknown {
				return true
			}
		}
	}
	return false
}

func matchExactArgForwardToken(line string, i int) (tok string, adv int, ok bool) {
	rest := line[i:]
	for _, cand := range []string{`"$@"`, `"$*"`, `$@`, `$*`} {
		if strings.HasPrefix(rest, cand) {
			end := i + len(cand)
			if end == len(line) || line[end] == ' ' || line[end] == '\t' {
				return cand, len(cand), true
			}
		}
	}
	return "", 0, false
}

type strictShellWord struct {
	text   string
	quoted bool
	glob   bool
}

// tokenizeStrictShellLine tokenizes a single POSIX shell launcher line with single/double-quote
// and backslash handling, stripping inline `#` comments ONLY when `#` is unquoted at the start
// of a new word. Rejects unterminated quotes, trailing bare `\`, unquoted shell control/redirection/
// tilde operators, and any `$` or backtick expansion outside single quotes except exact standalone
// argument-forwarding tokens (`"$@"`, `$@`, `"$*"`, `$*`). Unquoted pathname glob characters
// (`*`, `?`, `[`) mark the word with `glob = true` instead of discarding the entire command line.
func tokenizeStrictShellLine(line string) ([]strictShellWord, bool) {
	var words []strictShellWord
	i := 0
	n := len(line)
	for i < n {
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		if line[i] == '#' {
			break
		}
		if tok, adv, ok := matchExactArgForwardToken(line, i); ok {
			words = append(words, strictShellWord{text: tok, quoted: true})
			i += adv
			continue
		}

		var buf strings.Builder
		quoted := false
		hasGlob := false
		for i < n && line[i] != ' ' && line[i] != '\t' {
			ch := line[i]
			switch ch {
			case '\'':
				quoted = true
				i++
				start := i
				for i < n && line[i] != '\'' {
					i++
				}
				if i >= n {
					return nil, false
				}
				buf.WriteString(line[start:i])
				i++
			case '"':
				quoted = true
				i++
				for i < n && line[i] != '"' {
					c := line[i]
					if c == '$' || c == '`' {
						return nil, false
					}
					if c == '\\' {
						if i+1 >= n {
							return nil, false
						}
						next := line[i+1]
						if next == '$' || next == '`' {
							return nil, false
						}
						switch next {
						case '"', '\\':
							buf.WriteByte(next)
						default:
							buf.WriteByte('\\')
							buf.WriteByte(next)
						}
						i += 2
						continue
					}
					buf.WriteByte(c)
					i++
				}
				if i >= n {
					return nil, false
				}
				i++
			case '\\':
				quoted = true
				if i+1 >= n {
					return nil, false
				}
				if line[i+1] == '$' || line[i+1] == '`' {
					return nil, false
				}
				buf.WriteByte(line[i+1])
				i += 2
			case '*', '?', '[':
				hasGlob = true
				buf.WriteByte(ch)
				i++
			case ';', '&', '|', '<', '>', '(', ')', '`', '{', '}', '$', '~':
				return nil, false
			default:
				buf.WriteByte(ch)
				i++
			}
		}
		words = append(words, strictShellWord{text: buf.String(), quoted: quoted, glob: hasGlob})
	}
	if len(words) == 0 {
		return nil, false
	}
	return words, true
}

func parseStrictShellCommandLineWords(singleLine string) (string, []strictShellWord, bool) {
	words, ok := tokenizeStrictShellLine(singleLine)
	if !ok || len(words) == 0 {
		return "", nil, false
	}
	// Reject any leading VAR=VAL assignment word or glob in the command word.
	if words[0].glob || strings.Contains(words[0].text, "=") {
		return "", nil, false
	}
	if words[0].text == "exec" && !words[0].quoted {
		words = words[1:]
		if len(words) == 0 || words[0].glob {
			return "", nil, false
		}
		if words[0].text == "--" && !words[0].quoted {
			words = words[1:]
			if len(words) == 0 || words[0].glob {
				return "", nil, false
			}
		} else if strings.HasPrefix(words[0].text, "-") {
			return "", nil, false
		}
	}

	if words[0].glob {
		return "", nil, false
	}
	cmd := words[0].text
	if cmd == "" || strings.HasPrefix(cmd, "-") || strings.Contains(cmd, "=") || strings.Contains(cmd, "$") || isDisallowedShellLauncherCommand(cmd) {
		return "", nil, false
	}
	startIdx := 1
	if filepath.Base(cmd) == "env" {
		if cmd != "env" && !filepath.IsAbs(cmd) {
			return "", nil, false
		}
		if len(words) < 2 || words[1].glob || words[1].text == "" || strings.HasPrefix(words[1].text, "-") || strings.Contains(words[1].text, "=") || strings.Contains(words[1].text, "$") {
			return "", nil, false
		}
		cmd = words[1].text
		if filepath.Base(cmd) == "env" || isDisallowedShellLauncherCommand(cmd) {
			return "", nil, false
		}
		startIdx = 2
	}
	var args []strictShellWord
	if startIdx < len(words) {
		args = words[startIdx:]
	}
	return cmd, args, true
}

func isPOSIXShellVarName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_') {
				return false
			}
		} else {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
				return false
			}
		}
	}
	return true
}

// splitDiagnosticShellLogicalLines splits a POSIX shell script body into non-empty logical
// command lines for diagnostic output path extraction, joining POSIX backslash-LF line
// continuations (`\` immediately followed by `\n`) outside single quotes and outside `#`
// comments (including inside double quotes), while preserving single-quoted regions, `#`
// comments, and literal `\` followed by `\r\n` (which POSIX `/bin/sh` does NOT collapse).
func splitDiagnosticShellLogicalLines(body string) ([]string, bool) {
	var (
		lines       []string
		cur         strings.Builder
		inSingle    bool
		inDouble    bool
		inComment   bool
		atWordStart = true
	)
	flushLine := func() {
		line := cur.String()
		cur.Reset()
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed != "" {
			lines = append(lines, trimmed)
		}
		atWordStart = true
	}

	n := len(body)
	for i := 0; i < n; {
		ch := body[i]
		if inComment {
			if ch == '\n' {
				inComment = false
				flushLine()
			}
			i++
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			cur.WriteByte(ch)
			i++
			continue
		}
		if inDouble {
			if ch == '\\' {
				if i+1 < n && body[i+1] == '\n' {
					i += 2
					continue
				}
				if i+1 < n {
					cur.WriteByte('\\')
					cur.WriteByte(body[i+1])
					i += 2
					continue
				}
			}
			if ch == '"' {
				inDouble = false
			}
			cur.WriteByte(ch)
			i++
			continue
		}

		// Unquoted state
		if ch == '\\' {
			if i+1 < n && body[i+1] == '\n' {
				i += 2
				continue
			}
			if i+1 < n {
				cur.WriteByte('\\')
				cur.WriteByte(body[i+1])
				atWordStart = false
				i += 2
				continue
			}
			cur.WriteByte('\\')
			atWordStart = false
			i++
			continue
		}
		if ch == '\n' {
			flushLine()
			i++
			continue
		}
		if ch == '#' && atWordStart {
			inComment = true
			i++
			continue
		}
		if ch == '\'' {
			inSingle = true
			atWordStart = false
			cur.WriteByte(ch)
			i++
			continue
		}
		if ch == '"' {
			inDouble = true
			atWordStart = false
			cur.WriteByte(ch)
			i++
			continue
		}
		if ch == ' ' || ch == '\t' {
			atWordStart = true
		} else {
			atWordStart = false
		}
		cur.WriteByte(ch)
		i++
	}
	if inSingle || inDouble {
		return nil, false
	}
	flushLine()
	return lines, true
}

// parseDiagnosticShellLauncherWords parses a bounded (<= 4 KiB) simple multiline or
// line-continued POSIX shell wrapper strictly for diagnostic output path extraction (NEVER for
// libc/locality classification). It allows preceding simple `export ...` / `VAR=...` / blank /
// `#` comment lines and POSIX backslash-newline continuations before a final unambiguous command
// line (`exec`, `node`, `ld-*`, or `qwen`).
func parseDiagnosticShellLauncherWords(data []byte, inheritedNodeOpts string) (string, []strictShellWord, string, bool) {
	if len(data) > maxShellLauncherBytes || bytes.IndexByte(data, 0) >= 0 {
		return "", nil, inheritedNodeOpts, false
	}
	nl := bytes.IndexByte(data, '\n')
	if nl < 0 {
		return "", nil, inheritedNodeOpts, false
	}
	lines, ok := splitDiagnosticShellLogicalLines(string(data[nl+1:]))
	if !ok || len(lines) == 0 {
		return "", nil, inheritedNodeOpts, false
	}
	effNodeOpts := inheritedNodeOpts
	for _, line := range lines[:len(lines)-1] {
		words, ok := tokenizeStrictShellLine(line)
		if !ok || len(words) == 0 {
			return "", nil, inheritedNodeOpts, false
		}
		if words[0].text == "export" && !words[0].quoted {
			if len(words) < 2 {
				return "", nil, inheritedNodeOpts, false
			}
			for _, w := range words[1:] {
				if w.glob || w.text == "" || strings.HasPrefix(w.text, "-") || w.text == "$@" {
					return "", nil, inheritedNodeOpts, false
				}
				name, val, hasEq := strings.Cut(w.text, "=")
				if !isPOSIXShellVarName(name) || name == "PATH" {
					return "", nil, inheritedNodeOpts, false
				}
				if name == "NODE_OPTIONS" && hasEq {
					effNodeOpts = val
				}
			}
			continue
		}
		for _, w := range words {
			if w.glob || w.text == "$@" {
				return "", nil, inheritedNodeOpts, false
			}
			name, _, hasEq := strings.Cut(w.text, "=")
			if !hasEq || !isPOSIXShellVarName(name) || name == "PATH" || name == "NODE_OPTIONS" {
				return "", nil, inheritedNodeOpts, false
			}
		}
	}
	cmd, args, ok := parseStrictShellCommandLineWords(lines[len(lines)-1])
	if !ok {
		return "", nil, inheritedNodeOpts, false
	}
	return cmd, args, effNodeOpts, true
}

// parseSingleCommandShellLauncherWords parses a bounded (<= 4 KiB) POSIX shell launcher script
// containing strictly one non-empty, non-comment command line and returns its unambiguous
// target executable command and trailing argument words (preserving per-word glob flags). Any
// multi-line script, conditional, variable expansion, pipeline, redirection, env assignment,
// builtin, shell sub-invocation, or glob in the command word returns ("", nil, false).
func parseSingleCommandShellLauncherWords(data []byte) (string, []strictShellWord, bool) {
	if len(data) > maxShellLauncherBytes || bytes.IndexByte(data, 0) >= 0 {
		return "", nil, false
	}
	nl := bytes.IndexByte(data, '\n')
	if nl < 0 {
		return "", nil, false
	}
	body := string(data[nl+1:])
	var singleLine string
	found := false
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed == "" || trimmed[0] == '#' {
			continue
		}
		if found {
			return "", nil, false
		}
		singleLine = trimmed
		found = true
	}
	if !found {
		return "", nil, false
	}
	return parseStrictShellCommandLineWords(singleLine)
}

// parseSingleCommandShellLauncher parses a bounded (<= 4 KiB) POSIX shell launcher script
// containing strictly one non-empty, non-comment command line with no unquoted glob words.
func parseSingleCommandShellLauncher(data []byte) (string, []string, bool) {
	cmd, wordArgs, ok := parseSingleCommandShellLauncherWords(data)
	if !ok {
		return "", nil, false
	}
	var args []string
	if len(wordArgs) > 0 {
		args = make([]string, 0, len(wordArgs))
		for _, w := range wordArgs {
			if w.glob {
				return "", nil, false
			}
			args = append(args, w.text)
		}
	}
	return cmd, args, true
}

func isAllowedShellShebangRest(rest string) bool {
	switch rest {
	case "", "-e", "--":
		return true
	default:
		return false
	}
}

// classifyLinuxExecutableWithStatus performs pure-static, zero-exec, nonblocking libc and
// launcher-status classification on a Linux executable or unambiguous launcher script. Never
// spawns subprocesses and never blocks on FIFOs; distinguishes opaque runnable launchers
// (qwenEnvEqualsUnknown, qwenLauncherNormal) from proven terminal/invalid invocations
// (qwenEnvEqualsUnknown, qwenLauncherNonExec).
func classifyLinuxExecutableWithStatus(binPath, pathEnv string, depth int) (qwenProcessEnvEqualsMode, qwenLauncherStatus) {
	return classifyLinuxExecutableWithStatusAndNodeOpts(binPath, pathEnv, "", depth)
}

func classifyLinuxExecutableWithStatusAndNodeOpts(binPath, pathEnv, nodeOpts string, depth int) (qwenProcessEnvEqualsMode, qwenLauncherStatus) {
	if depth > maxLinuxExecClassifyDepth || binPath == "" {
		return qwenEnvEqualsUnknown, qwenLauncherNormal
	}
	f, err := openExternalRegularFileNonBlockFollowingSymlinks(binPath)
	if err != nil {
		return qwenEnvEqualsUnknown, qwenLauncherNormal
	}
	defer f.Close()

	if ef, err := elf.NewFile(f); err == nil {
		defer ef.Close()
		binBase := filepath.Base(binPath)
		realBase := ""
		if realPath, rerr := filepath.EvalSymlinks(binPath); rerr == nil && realPath != "" {
			realBase = filepath.Base(realPath)
		}
		if depth > 0 {
			allowedELF := isNodeBinaryName(binBase) || isNodeBinaryName(realBase) ||
				binBase == "qwen" || realBase == "qwen" ||
				classifyLoaderName(binBase) != qwenEnvEqualsUnknown ||
				classifyLoaderName(realBase) != qwenEnvEqualsUnknown ||
				isDirectDynamicLoaderELF(ef)
			if !allowedELF {
				return qwenEnvEqualsUnknown, qwenLauncherNormal
			}
		} else if nodeOpts != "" && (isNodeBinaryName(binBase) || isNodeBinaryName(realBase)) {
			switch validateNodeLauncherArgsWithEnv(nil, nodeOpts, false, "") {
			case nodeArgsNonExec:
				return qwenEnvEqualsUnknown, qwenLauncherNonExec
			case nodeArgsOpaque:
				return qwenEnvEqualsUnknown, qwenLauncherNormal
			}
		}
		return classifyOpenLinuxELF(ef, binPath), qwenLauncherNormal
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return qwenEnvEqualsUnknown, qwenLauncherNormal
	}
	data, err := io.ReadAll(io.LimitReader(f, maxShellLauncherBytes+1))
	if err != nil || len(data) < 2 || data[0] != '#' || data[1] != '!' {
		return qwenEnvEqualsUnknown, qwenLauncherNormal
	}

	interp, rest, ok := parseShebangLine(data)
	if !ok || !filepath.IsAbs(interp) {
		return qwenEnvEqualsUnknown, qwenLauncherNormal
	}
	base := filepath.Base(interp)

	parseShellBody := func() (qwenProcessEnvEqualsMode, qwenLauncherStatus) {
		cmd, args, ok := parseSingleCommandShellLauncherWords(data)
		if !ok {
			return qwenEnvEqualsUnknown, qwenLauncherNormal
		}
		var target string
		if strings.Contains(cmd, "/") {
			if !filepath.IsAbs(cmd) {
				return qwenEnvEqualsUnknown, qwenLauncherNormal
			}
			target = cmd
		} else {
			target = lookupExecInPATH(pathEnv, cmd)
		}
		if target == "" {
			return qwenEnvEqualsUnknown, qwenLauncherNormal
		}
		targetBase := filepath.Base(target)
		realBase := ""
		if realPath, rerr := filepath.EvalSymlinks(target); rerr == nil && realPath != "" {
			realBase = filepath.Base(realPath)
		}
		loaderMode := classifyLoaderName(targetBase)
		if loaderMode == qwenEnvEqualsUnknown {
			loaderMode = classifyLoaderName(realBase)
		}
		switch {
		case isNodeBinaryName(targetBase) || isNodeBinaryName(realBase):
			switch validateNodeLauncherWordsWithEnv(args, nodeOpts, true, "") {
			case nodeArgsNonExec:
				return qwenEnvEqualsUnknown, qwenLauncherNonExec
			case nodeArgsOpaque:
				return qwenEnvEqualsUnknown, qwenLauncherNormal
			}
			return classifyLinuxExecutableWithStatusAndNodeOpts(target, pathEnv, "", depth+1)
		case loaderMode != qwenEnvEqualsUnknown:
			prog, progArgs, loaderStatus := parseDirectLoaderTargetWords(args, loaderMode)
			switch loaderStatus {
			case loaderArgsNonExec:
				return qwenEnvEqualsUnknown, qwenLauncherNonExec
			case loaderArgsOpaque:
				return qwenEnvEqualsUnknown, qwenLauncherNormal
			}
			progBase := filepath.Base(prog)
			progRealBase := ""
			if filepath.IsAbs(prog) {
				if realProg, rerr := filepath.EvalSymlinks(prog); rerr == nil && realProg != "" {
					progRealBase = filepath.Base(realProg)
				}
			}
			progIsNode := isNodeBinaryName(progBase) || isNodeBinaryName(progRealBase)
			progIsQwen := progBase == "qwen" || progRealBase == "qwen"
			if !progIsNode && !progIsQwen {
				return qwenEnvEqualsUnknown, qwenLauncherNormal
			}
			if progIsNode {
				switch validateNodeLauncherWordsWithEnv(progArgs, nodeOpts, true, "") {
				case nodeArgsNonExec:
					return qwenEnvEqualsUnknown, qwenLauncherNonExec
				case nodeArgsOpaque:
					return qwenEnvEqualsUnknown, qwenLauncherNormal
				}
			}
			return classifyLinuxExecutableWithStatusAndNodeOpts(target, pathEnv, "", depth+1)
		case targetBase == "qwen" || realBase == "qwen":
			return classifyLinuxExecutableWithStatusAndNodeOpts(target, pathEnv, nodeOpts, depth+1)
		default:
			return qwenEnvEqualsUnknown, qwenLauncherNormal
		}
	}

	switch {
	case base == "env":
		prog, trailing, envStatus := parseStrictEnvShebangTarget(rest)
		switch envStatus {
		case envShebangNonExec:
			return qwenEnvEqualsUnknown, qwenLauncherNonExec
		case envShebangOpaque:
			return qwenEnvEqualsUnknown, qwenLauncherNormal
		}
		progBase := filepath.Base(prog)
		if isPOSIXShellName(progBase) {
			if len(trailing) > 0 && !(len(trailing) == 1 && isAllowedShellShebangRest(trailing[0])) {
				return qwenEnvEqualsUnknown, qwenLauncherNormal
			}
			return parseShellBody()
		}
		if !isNodeBinaryName(progBase) {
			return qwenEnvEqualsUnknown, qwenLauncherNormal
		}
		switch validateNodeLauncherArgsWithEnv(trailing, nodeOpts, false, binPath) {
		case nodeArgsNonExec:
			return qwenEnvEqualsUnknown, qwenLauncherNonExec
		case nodeArgsOpaque:
			return qwenEnvEqualsUnknown, qwenLauncherNormal
		}
		var target string
		if strings.Contains(prog, "/") {
			if !filepath.IsAbs(prog) {
				return qwenEnvEqualsUnknown, qwenLauncherNormal
			}
			target = prog
		} else {
			target = lookupExecInPATH(pathEnv, prog)
		}
		if target == "" {
			return qwenEnvEqualsUnknown, qwenLauncherNormal
		}
		return classifyLinuxExecutableWithStatusAndNodeOpts(target, pathEnv, "", depth+1)
	case isNodeBinaryName(base):
		if rest != "" {
			if strings.IndexByte(rest, 0) >= 0 {
				return qwenEnvEqualsUnknown, qwenLauncherNonExec
			}
			if !strings.HasPrefix(rest, "-") {
				// Kernel passes rest as argv[1] (script path) and wrapper path as argv[2];
				// e.g. `#!<node> /abs/dispatch.cjs` executes a runnable JS dispatcher.
				if nodeOpts != "" && validateNodeLauncherArgsWithEnv(nil, nodeOpts, false, rest) == nodeArgsNonExec {
					return qwenEnvEqualsUnknown, qwenLauncherNonExec
				}
				return qwenEnvEqualsUnknown, qwenLauncherNormal
			}
			switch validateNodeLauncherArgsWithEnv([]string{rest}, nodeOpts, false, binPath) {
			case nodeArgsNonExec:
				return qwenEnvEqualsUnknown, qwenLauncherNonExec
			case nodeArgsOpaque:
				return qwenEnvEqualsUnknown, qwenLauncherNormal
			}
		} else if nodeOpts != "" {
			switch validateNodeLauncherArgsWithEnv(nil, nodeOpts, false, binPath) {
			case nodeArgsNonExec:
				return qwenEnvEqualsUnknown, qwenLauncherNonExec
			case nodeArgsOpaque:
				return qwenEnvEqualsUnknown, qwenLauncherNormal
			}
		}
		return classifyLinuxExecutableWithStatusAndNodeOpts(interp, pathEnv, "", depth+1)
	case isPOSIXShellName(base):
		if !isAllowedShellShebangRest(rest) {
			return qwenEnvEqualsUnknown, qwenLauncherNormal
		}
		return parseShellBody()
	default:
		return qwenEnvEqualsUnknown, qwenLauncherNormal
	}
}

func classifyLinuxExecutable(binPath, pathEnv string, depth int) qwenProcessEnvEqualsMode {
	mode, _ := classifyLinuxExecutableWithStatus(binPath, pathEnv, depth)
	return mode
}

// detectQwenLauncherRuntime determines both how Qwen's active Node runtime handles '=' in
// process.env lookup names and whether static inspection proves the launcher terminates
// before executing Qwen. Never spawns any subprocess and never blocks on FIFOs.
func detectQwenLauncherRuntime(env map[string]string) (qwenProcessEnvEqualsMode, qwenLauncherStatus) {
	switch runtime.GOOS {
	case "darwin":
		return qwenEnvEqualsBaseKey, qwenLauncherNormal
	case "freebsd", "windows":
		return qwenEnvEqualsReject, qwenLauncherNormal
	case "linux":
	default:
		return qwenEnvEqualsReject, qwenLauncherNormal
	}

	pathEnv, hasPath := env["PATH"]
	if !hasPath {
		pathEnv = os.Getenv("PATH")
	}
	var nodeOpts string
	if env == nil {
		nodeOpts = os.Getenv("NODE_OPTIONS")
	} else {
		nodeOpts = env["NODE_OPTIONS"]
	}

	if qwenPath := lookupExecInPATH(pathEnv, "qwen"); qwenPath != "" {
		return classifyLinuxExecutableWithStatusAndNodeOpts(qwenPath, pathEnv, nodeOpts, 0)
	}
	if nodePath := lookupExecInPATH(pathEnv, "node"); nodePath != "" {
		if nodeOpts != "" {
			switch validateNodeLauncherArgsWithEnv(nil, nodeOpts, false, "") {
			case nodeArgsNonExec:
				return qwenEnvEqualsUnknown, qwenLauncherNonExec
			case nodeArgsOpaque:
				return qwenEnvEqualsUnknown, qwenLauncherNormal
			}
		}
		return classifyLinuxExecutableWithStatusAndNodeOpts(nodePath, pathEnv, "", 0)
	}
	return qwenEnvEqualsUnknown, qwenLauncherNormal
}

// detectQwenProcessEnvEqualsMode determines how Qwen's active Node runtime handles '=' in
// process.env lookup names (uv_os_getenv -> libc getenv) across Darwin, FreeBSD, Windows,
// and Linux (pure-static ELF + unambiguous single-command launcher classification). Never
// spawns any subprocess and never blocks on FIFOs.
func detectQwenProcessEnvEqualsMode(env map[string]string, _, _ string) qwenProcessEnvEqualsMode {
	mode, _ := detectQwenLauncherRuntime(env)
	return mode
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func parseNodeOptionsOnlyState(nodeOpts string) nodeOptionEvalState {
	var state nodeOptionEvalState
	if nodeOpts == "" {
		return state
	}
	envArgs, ok := parseNodeOptionsEnvVar(nodeOpts)
	if !ok || len(envArgs) == 0 {
		return state
	}
	_, _, _ = state.parseStageWords(stringsToStrictShellWords(envArgs), true, false, "")
	return state
}

func collectQwenLauncherNodeOptionStateFromPath(binPath, pathEnv, nodeOpts string, depth int) nodeOptionEvalState {
	if depth > maxLinuxExecClassifyDepth || binPath == "" {
		return parseNodeOptionsOnlyState(nodeOpts)
	}
	f, err := openExternalRegularFileNonBlockFollowingSymlinks(binPath)
	if err != nil {
		return parseNodeOptionsOnlyState(nodeOpts)
	}
	defer f.Close()

	if ef, err := elf.NewFile(f); err == nil {
		_ = ef.Close()
		return parseNodeOptionsOnlyState(nodeOpts)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return parseNodeOptionsOnlyState(nodeOpts)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxShellLauncherBytes+1))
	if err != nil || len(data) < 2 || data[0] != '#' || data[1] != '!' {
		return parseNodeOptionsOnlyState(nodeOpts)
	}

	interp, rest, ok := parseShebangLine(data)
	if !ok || !filepath.IsAbs(interp) {
		return parseNodeOptionsOnlyState(nodeOpts)
	}
	base := filepath.Base(interp)

	parseShellBody := func() nodeOptionEvalState {
		effNodeOpts := nodeOpts
		cmd, args, ok := parseSingleCommandShellLauncherWords(data)
		if !ok {
			cmd, args, effNodeOpts, ok = parseDiagnosticShellLauncherWords(data, nodeOpts)
			if !ok {
				return parseNodeOptionsOnlyState(nodeOpts)
			}
		}
		var target string
		if strings.Contains(cmd, "/") {
			if !filepath.IsAbs(cmd) {
				return parseNodeOptionsOnlyState(effNodeOpts)
			}
			target = cmd
		} else {
			target = lookupExecInPATH(pathEnv, cmd)
		}
		if target == "" {
			return parseNodeOptionsOnlyState(effNodeOpts)
		}
		targetBase := filepath.Base(target)
		realBase := ""
		if realPath, rerr := filepath.EvalSymlinks(target); rerr == nil && realPath != "" {
			realBase = filepath.Base(realPath)
		}
		loaderMode := classifyLoaderName(targetBase)
		if loaderMode == qwenEnvEqualsUnknown {
			loaderMode = classifyLoaderName(realBase)
		}
		switch {
		case isNodeBinaryName(targetBase) || isNodeBinaryName(realBase):
			state, _ := evalNodeLauncherWordsWithEnv(args, effNodeOpts, true, "")
			return state
		case loaderMode != qwenEnvEqualsUnknown:
			prog, progArgs, loaderStatus := parseDirectLoaderTargetWords(args, loaderMode)
			if loaderStatus != loaderArgsValid {
				return parseNodeOptionsOnlyState(effNodeOpts)
			}
			progBase := filepath.Base(prog)
			progRealBase := ""
			if filepath.IsAbs(prog) {
				if realProg, rerr := filepath.EvalSymlinks(prog); rerr == nil && realProg != "" {
					progRealBase = filepath.Base(realProg)
				}
			}
			if isNodeBinaryName(progBase) || isNodeBinaryName(progRealBase) {
				state, _ := evalNodeLauncherWordsWithEnv(progArgs, effNodeOpts, true, "")
				return state
			}
			return parseNodeOptionsOnlyState(effNodeOpts)
		case targetBase == "qwen" || realBase == "qwen":
			return collectQwenLauncherNodeOptionStateFromPath(target, pathEnv, effNodeOpts, depth+1)
		default:
			return parseNodeOptionsOnlyState(effNodeOpts)
		}
	}

	switch {
	case base == "env":
		prog, trailing, envStatus := parseStrictEnvShebangTarget(rest)
		if envStatus != envShebangValid {
			return parseNodeOptionsOnlyState(nodeOpts)
		}
		progBase := filepath.Base(prog)
		if isPOSIXShellName(progBase) {
			if len(trailing) > 0 && !(len(trailing) == 1 && isAllowedShellShebangRest(trailing[0])) {
				return parseNodeOptionsOnlyState(nodeOpts)
			}
			return parseShellBody()
		}
		if !isNodeBinaryName(progBase) {
			return parseNodeOptionsOnlyState(nodeOpts)
		}
		state, _ := evalNodeLauncherWordsWithEnv(stringsToStrictShellWords(trailing), nodeOpts, false, binPath)
		return state
	case isNodeBinaryName(base):
		if rest != "" && strings.IndexByte(rest, 0) < 0 && strings.HasPrefix(rest, "-") {
			state, _ := evalNodeLauncherWordsWithEnv(stringsToStrictShellWords([]string{rest}), nodeOpts, false, binPath)
			return state
		}
		return parseNodeOptionsOnlyState(nodeOpts)
	case isPOSIXShellName(base):
		if !isAllowedShellShebangRest(rest) {
			return parseNodeOptionsOnlyState(nodeOpts)
		}
		return parseShellBody()
	default:
		return parseNodeOptionsOnlyState(nodeOpts)
	}
}

// MaxNodeDiagnosticBytes caps bounded in-memory reads when validating Node/V8 JSON,
// keylog, warnings, or Web Storage SQLite diagnostic output content.
const MaxNodeDiagnosticBytes = 32 << 20 // 32 MiB

// MaxNodeDiagnosticWALPrefixBytes caps bounded prefix reads when inspecting an oversized
// (>MaxNodeDiagnosticBytes) SQLite WAL header and early frames.
const MaxNodeDiagnosticWALPrefixBytes = 1 << 20 // 1 MiB

// MaxV8ProfileLogBytes caps streaming line-by-line validation and hashing of V8 `--prof` /
// `--log-*` CSV logs (O(1) memory). Real Qwen `--log-maps` logs reach ~290 MiB while
// staying strictly bounded in O(1) memory.
const MaxV8ProfileLogBytes = 512 << 20 // 512 MiB

// MaxBytesForNodeDiagnosticKind returns the maximum validated file size in bytes for kind.
func MaxBytesForNodeDiagnosticKind(kind NodeDiagnosticKind) int64 {
	if kind == NodeDiagV8ProfLog {
		return MaxV8ProfileLogBytes
	}
	return MaxNodeDiagnosticBytes
}

// NodeDiagnosticKind identifies the exact Node/V8 diagnostic artifact format expected at a
// configured output path or pattern.
type NodeDiagnosticKind string

const (
	NodeDiagCPUProfile   NodeDiagnosticKind = "cpu-profile"
	NodeDiagHeapProfile  NodeDiagnosticKind = "heap-profile"
	NodeDiagTraceEvents  NodeDiagnosticKind = "trace-events"
	NodeDiagReport       NodeDiagnosticKind = "report"
	NodeDiagV8ProfLog    NodeDiagnosticKind = "v8-prof-log"
	NodeDiagTLSKeylog    NodeDiagnosticKind = "tls-keylog"
	NodeDiagWarnings     NodeDiagnosticKind = "warnings"
	NodeDiagLocalStorage NodeDiagnosticKind = "localstorage"
)

// NodeDiagnosticKindString returns the canonical manifest kind identifier for kind,
// or "" when kind is unrecognized.
func NodeDiagnosticKindString(kind NodeDiagnosticKind) string {
	switch kind {
	case NodeDiagCPUProfile:
		return "cpu_profile"
	case NodeDiagHeapProfile:
		return "heap_profile"
	case NodeDiagTraceEvents:
		return "trace_events"
	case NodeDiagReport:
		return "report"
	case NodeDiagV8ProfLog:
		return "v8_prof_log"
	case NodeDiagTLSKeylog:
		return "tls_keylog"
	case NodeDiagWarnings:
		return "warnings"
	case NodeDiagLocalStorage:
		return "localstorage"
	default:
		return ""
	}
}

// ParseNodeDiagnosticKind maps a canonical manifest kind string back to its
// NodeDiagnosticKind.
func ParseNodeDiagnosticKind(s string) (NodeDiagnosticKind, bool) {
	switch s {
	case "cpu_profile":
		return NodeDiagCPUProfile, true
	case "heap_profile":
		return NodeDiagHeapProfile, true
	case "trace_events":
		return NodeDiagTraceEvents, true
	case "report":
		return NodeDiagReport, true
	case "v8_prof_log":
		return NodeDiagV8ProfLog, true
	case "tls_keylog":
		return NodeDiagTLSKeylog, true
	case "warnings":
		return NodeDiagWarnings, true
	case "localstorage":
		return NodeDiagLocalStorage, true
	default:
		return "", false
	}
}

// NodeDiagnosticOutput describes a workspace-relative Node/V8 diagnostic output target
// extracted from NODE_OPTIONS and the active `qwen` launcher.
type NodeDiagnosticOutput struct {
	RelPath   string
	Kind      NodeDiagnosticKind
	IsPattern bool
}

var (
	v8CPUProfileTopKeys = map[string]bool{
		"nodes":      true,
		"startTime":  true,
		"endTime":    true,
		"samples":    true,
		"timeDeltas": true,
	}
	v8SamplingHeapProfileTopKeys = map[string]bool{
		"head":    true,
		"samples": true,
	}
	nodeTraceEventsTopKeys = map[string]bool{
		"traceEvents": true,
		"metadata":    true,
	}
	nodeDiagnosticReportTopKeys = map[string]bool{
		"header":                true,
		"javascriptStack":       true,
		"javascriptHeap":        true,
		"nativeStack":           true,
		"resourceUsage":         true,
		"uvthreadResourceUsage": true,
		"libuv":                 true,
		"workers":               true,
		"environmentVariables":  true,
		"userLimits":            true,
		"sharedObjects":         true,
	}
	v8HeapSnapshotTopKeys = map[string]bool{
		"snapshot":             true,
		"nodes":                true,
		"edges":                true,
		"trace_function_infos": true,
		"trace_tree":           true,
		"samples":              true,
		"locations":            true,
		"strings":              true,
	}
	v8ProfileLogAllowedPrefixes = []string{
		"shared-library,",
		"code-creation,",
		"code-move,",
		"code-delete,",
		"code-source-info,",
		"code-disassemble,",
		"code-deopt,",
		"sfi-move,",
		"tick,",
		"profiler,",
		"heap-capacity,",
		"heap-available,",
		"new,",
		"delete,",
		"script-source,",
		"script-details,",
		"function,",
		"timer-event",
		"current-time,",
		"active-runtime-timer,",
		"cpp,",
		"map,",
		"map-",
		"ic-",
		"LoadIC,",
		"StoreIC,",
		"KeyedLoadIC,",
		"KeyedStoreIC,",
		"StoreInArrayLiteralIC,",
		"LoadGlobalIC,",
		"StoreGlobalIC,",
		"DefineNamedOwnIC,",
		"DefineKeyedOwnIC,",
		"CloneObjectIC,",
		"KeyedHasIC,",
		"LoadNoFeedbackIC,",
		"StoreNoFeedbackIC,",
		"EnumeratedKeyedLoadIC,",
		"LoadSuperIC,",
		"gc-",
		"minor-gc,",
		"major-gc,",
		"snapshot-pos,",
		"api,",
		"compilation-cache,",
		"property-",
		"v8-version,",
		"v8-platform,",
		"distortion,",
		"repeat,",
		"feedback-vector,",
		"wasm-",
		"regexp-",
		"script,",
		"heap-sample-",
	}
	v8ProfileLogRuntimePrefixes = []string{
		"shared-library,",
		"code-creation,",
		"tick,",
		"profiler,",
		"new,",
		"delete,",
	}
	nssTLSKeylogLabels = map[string]bool{
		"CLIENT_RANDOM":                   true,
		"CLIENT_HANDSHAKE_TRAFFIC_SECRET": true,
		"SERVER_HANDSHAKE_TRAFFIC_SECRET": true,
		"CLIENT_TRAFFIC_SECRET_0":         true,
		"SERVER_TRAFFIC_SECRET_0":         true,
		"EXPORTER_SECRET":                 true,
		"EARLY_EXPORTER_SECRET":           true,
		"CLIENT_EARLY_TRAFFIC_SECRET":     true,
	}
)

func allDiagJSONKeysIn(m map[string]json.RawMessage, allowed map[string]bool) bool {
	if len(m) == 0 {
		return false
	}
	for k := range m {
		if !allowed[k] {
			return false
		}
	}
	return true
}

func isDiagJSONNumber(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || (b[0] != '-' && (b[0] < '0' || b[0] > '9')) {
		return false
	}
	var v float64
	return json.Unmarshal(b, &v) == nil
}

func isDiagJSONString(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	if len(b) < 2 || b[0] != '"' {
		return false
	}
	var s string
	return json.Unmarshal(b, &s) == nil
}

func isDiagJSONArray(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	return len(b) >= 2 && b[0] == '['
}

func isDiagJSONObject(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	return len(b) >= 2 && b[0] == '{'
}

func parseDiagJSONObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if !isDiagJSONObject(raw) {
		return nil, false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

func parseDiagJSONArray(raw json.RawMessage) ([]json.RawMessage, bool) {
	if !isDiagJSONArray(raw) {
		return nil, false
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil, false
	}
	return arr, true
}

func isDiagV8CallFrameObject(raw json.RawMessage) bool {
	cf, ok := parseDiagJSONObject(raw)
	if !ok {
		return false
	}
	return isDiagJSONString(cf["functionName"]) &&
		isDiagJSONString(cf["scriptId"]) &&
		isDiagJSONString(cf["url"])
}

func parseDiagTopJSONObject(raw []byte) (map[string]json.RawMessage, bool) {
	b := bytes.TrimSpace(raw)
	if len(b) < 2 || b[0] != '{' {
		return nil, false
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil || len(top) == 0 {
		return nil, false
	}
	return top, true
}

func isV8CPUProfileTopJSON(top map[string]json.RawMessage) bool {
	if !allDiagJSONKeysIn(top, v8CPUProfileTopKeys) {
		return false
	}
	nodesRaw, hasNodes := top["nodes"]
	startRaw, hasStart := top["startTime"]
	endRaw, hasEnd := top["endTime"]
	if !hasNodes || !hasStart || !hasEnd || !isDiagJSONNumber(startRaw) || !isDiagJSONNumber(endRaw) {
		return false
	}
	if samplesRaw, hasSamples := top["samples"]; hasSamples && !isDiagJSONArray(samplesRaw) {
		return false
	}
	if deltasRaw, hasDeltas := top["timeDeltas"]; hasDeltas && !isDiagJSONArray(deltasRaw) {
		return false
	}
	nodes, ok := parseDiagJSONArray(nodesRaw)
	if !ok || len(nodes) == 0 {
		return false
	}
	first, ok := parseDiagJSONObject(nodes[0])
	return ok && isDiagJSONNumber(first["id"]) && isDiagV8CallFrameObject(first["callFrame"])
}

func isV8SamplingHeapProfileTopJSON(top map[string]json.RawMessage) bool {
	if !allDiagJSONKeysIn(top, v8SamplingHeapProfileTopKeys) {
		return false
	}
	headRaw, hasHead := top["head"]
	samplesRaw, hasSamples := top["samples"]
	if !hasHead || !hasSamples || !isDiagJSONArray(samplesRaw) {
		return false
	}
	head, ok := parseDiagJSONObject(headRaw)
	return ok &&
		isDiagV8CallFrameObject(head["callFrame"]) &&
		isDiagJSONNumber(head["selfSize"]) &&
		isDiagJSONNumber(head["id"]) &&
		isDiagJSONArray(head["children"])
}

func isNodeTraceEventsTopJSON(top map[string]json.RawMessage) bool {
	if !allDiagJSONKeysIn(top, nodeTraceEventsTopKeys) {
		return false
	}
	if metaRaw, hasMeta := top["metadata"]; hasMeta && !isDiagJSONObject(metaRaw) {
		return false
	}
	eventsRaw, hasEvents := top["traceEvents"]
	if !hasEvents {
		return false
	}
	events, ok := parseDiagJSONArray(eventsRaw)
	if !ok {
		return false
	}
	if len(events) == 0 {
		return true
	}
	first, ok := parseDiagJSONObject(events[0])
	return ok &&
		isDiagJSONNumber(first["pid"]) &&
		isDiagJSONNumber(first["tid"]) &&
		isDiagJSONNumber(first["ts"]) &&
		isDiagJSONString(first["ph"]) &&
		isDiagJSONString(first["cat"]) &&
		isDiagJSONString(first["name"])
}

func isNodeDiagnosticReportTopJSON(top map[string]json.RawMessage) bool {
	if !allDiagJSONKeysIn(top, nodeDiagnosticReportTopKeys) {
		return false
	}
	headerRaw, hasHeader := top["header"]
	if !hasHeader {
		return false
	}
	header, ok := parseDiagJSONObject(headerRaw)
	return ok &&
		isDiagJSONNumber(header["reportVersion"]) &&
		isDiagJSONString(header["event"]) &&
		isDiagJSONString(header["nodejsVersion"])
}

func isV8HeapSnapshotTopJSON(top map[string]json.RawMessage) bool {
	if !allDiagJSONKeysIn(top, v8HeapSnapshotTopKeys) {
		return false
	}
	snapRaw, hasSnap := top["snapshot"]
	if !hasSnap || !isDiagJSONArray(top["nodes"]) || !isDiagJSONArray(top["edges"]) || !isDiagJSONArray(top["strings"]) {
		return false
	}
	snap, ok := parseDiagJSONObject(snapRaw)
	return ok &&
		isDiagJSONObject(snap["meta"]) &&
		isDiagJSONNumber(snap["node_count"]) &&
		isDiagJSONNumber(snap["edge_count"])
}

// IsAnyNodeDiagnosticJSON reports whether data strictly matches one of the 5 Node v22 / V8
// diagnostic JSON schemas: CpuProfile, SamplingHeapProfile, TraceEvents, DiagnosticReport,
// or HeapSnapshot.
func IsAnyNodeDiagnosticJSON(data []byte) bool {
	top, ok := parseDiagTopJSONObject(data)
	if !ok {
		return false
	}
	return isV8CPUProfileTopJSON(top) ||
		isV8SamplingHeapProfileTopJSON(top) ||
		isNodeTraceEventsTopJSON(top) ||
		isNodeDiagnosticReportTopJSON(top) ||
		isV8HeapSnapshotTopJSON(top)
}

const maxNodeDiagnosticJSONPrefixBytes = 4096

func hasJSONKeyInPrefix(prefix []byte, wantKey string) bool {
	needle := []byte(`"` + wantKey + `"`)
	for off := 0; off < len(prefix); {
		idx := bytes.Index(prefix[off:], needle)
		if idx < 0 {
			return false
		}
		pos := off + idx + len(needle)
		for pos < len(prefix) && (prefix[pos] == ' ' || prefix[pos] == '\t' || prefix[pos] == '\r' || prefix[pos] == '\n') {
			pos++
		}
		if pos < len(prefix) && prefix[pos] == ':' {
			return true
		}
		off += idx + len(needle)
	}
	return false
}

// HasNodeDiagnosticJSONPrefix checks bounded opening bytes (up to 4 KiB) for an unmistakable
// Node v22 / V8 diagnostic JSON object opening: CpuProfile (`{"nodes":[` + `"callFrame"`),
// TraceEvents (`{"traceEvents":[`), SamplingHeapProfile (`{"head":{` + `"callFrame"`),
// DiagnosticReport (`{"header":{` + `"reportVersion"`), or HeapSnapshot
// (`{"snapshot":{` + `"node_count"`), handling both compact and pretty-printed JSON.
func HasNodeDiagnosticJSONPrefix(prefix []byte) bool {
	if len(prefix) > maxNodeDiagnosticJSONPrefixBytes {
		prefix = prefix[:maxNodeDiagnosticJSONPrefixBytes]
	}
	if len(prefix) == 0 || bytes.IndexByte(prefix, 0) >= 0 {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(prefix))
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return false
	}
	keyTok, err := dec.Token()
	if err != nil {
		return false
	}
	key, ok := keyTok.(string)
	if !ok {
		return false
	}
	valTok, err := dec.Token()
	if err != nil {
		return false
	}
	valDelim, ok := valTok.(json.Delim)
	if !ok {
		return false
	}
	off := int(dec.InputOffset())
	if off < 0 || off > len(prefix) {
		off = len(prefix)
	}
	rest := prefix[off:]
	switch key {
	case "nodes":
		return valDelim == '[' && hasJSONKeyInPrefix(rest, "callFrame")
	case "traceEvents":
		return valDelim == '['
	case "head":
		return valDelim == '{' && hasJSONKeyInPrefix(rest, "callFrame")
	case "header":
		return valDelim == '{' && hasJSONKeyInPrefix(rest, "reportVersion")
	case "snapshot":
		return valDelim == '{' && hasJSONKeyInPrefix(rest, "node_count")
	default:
		return false
	}
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isAllASCIIHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func hasASCIIControlOrNUL(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func isValidV8VersionLine(line string) bool {
	if !strings.HasPrefix(line, "v8-version,") {
		return false
	}
	fields := strings.Split(line, ",")
	if len(fields) != 7 {
		return false
	}
	if fields[0] != "v8-version" {
		return false
	}
	if !isAllASCIIDigits(fields[1]) || !isAllASCIIDigits(fields[2]) ||
		!isAllASCIIDigits(fields[3]) || !isAllASCIIDigits(fields[4]) {
		return false
	}
	if hasASCIIControlOrNUL(fields[5]) {
		return false
	}
	return fields[6] == "0" || fields[6] == "1"
}

func isValidV8PlatformLine(line string) bool {
	if !strings.HasPrefix(line, "v8-platform,") {
		return false
	}
	fields := strings.Split(line, ",")
	if len(fields) != 3 {
		return false
	}
	return fields[0] == "v8-platform" &&
		fields[1] != "" && !hasASCIIControlOrNUL(fields[1]) &&
		fields[2] != "" && !hasASCIIControlOrNUL(fields[2])
}

func isRecognizedV8ProfileLogPrefix(prefix string, truncated bool) (valid bool, isRuntime bool) {
	if strings.IndexByte(prefix, 0) >= 0 {
		return false, false
	}
	if !truncated && (prefix == "shared-library-end" || prefix == "code-moving-gc") {
		return true, false
	}
	matched := false
	for _, p := range v8ProfileLogAllowedPrefixes {
		if strings.HasPrefix(prefix, p) {
			matched = true
			break
		}
	}
	if !matched {
		return false, false
	}
	for _, rp := range v8ProfileLogRuntimePrefixes {
		if strings.HasPrefix(prefix, rp) {
			return true, true
		}
	}
	return true, false
}

func isValidV8ProfileLogStream(r io.Reader, maxBytes int64, allowTruncatedTail bool) bool {
	if r == nil || maxBytes <= 0 {
		return false
	}
	br := bufio.NewReaderSize(r, 16*1024)
	var totalBytes int64
	readNextLinePrefix := func() (prefix string, truncated bool, partialTail bool, eof bool, ok bool) {
		chunk, err := br.ReadSlice('\n')
		totalBytes += int64(len(chunk))
		if totalBytes > maxBytes {
			if !allowTruncatedTail {
				return "", false, false, false, false
			}
			excess := totalBytes - maxBytes
			if excess >= int64(len(chunk)) {
				return "", false, true, true, true
			}
			chunk = chunk[:int64(len(chunk))-excess]
			if bytes.IndexByte(chunk, 0) >= 0 {
				return "", false, true, false, false
			}
			return "", false, true, true, true
		}
		if err == nil {
			s := string(chunk)
			s = strings.TrimSuffix(s, "\n")
			s = strings.TrimSuffix(s, "\r")
			return s, false, false, false, true
		}
		if errors.Is(err, io.EOF) {
			if len(chunk) == 0 {
				return "", false, false, true, true
			}
			if allowTruncatedTail && totalBytes == maxBytes {
				if bytes.IndexByte(chunk, 0) >= 0 {
					return "", false, true, false, false
				}
				return "", false, true, true, true
			}
			s := strings.TrimSuffix(string(chunk), "\r")
			return s, false, false, false, true
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			// Preserve the leading prefix (16 KiB) for validation and drain the rest of the
			// physical line while enforcing the maxBytes total byte budget.
			prefix = string(chunk)
			for errors.Is(err, bufio.ErrBufferFull) {
				var more []byte
				more, err = br.ReadSlice('\n')
				totalBytes += int64(len(more))
				if totalBytes > maxBytes {
					if !allowTruncatedTail {
						return "", true, false, false, false
					}
					return prefix, true, true, false, true
				}
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return "", true, false, false, false
			}
			return prefix, true, false, false, true
		}
		return "", false, false, false, false
	}

	line1, trunc1, tail1, eof1, ok := readNextLinePrefix()
	if !ok || eof1 || trunc1 || tail1 || !isValidV8VersionLine(line1) {
		return false
	}
	line2, trunc2, tail2, eof2, ok := readNextLinePrefix()
	if !ok || eof2 || trunc2 || tail2 || !isValidV8PlatformLine(line2) {
		return false
	}

	hasRuntime := false
	for {
		line, trunc, tail, eof, ok := readNextLinePrefix()
		if !ok {
			return false
		}
		if eof {
			break
		}
		if !trunc && line == "" {
			if tail {
				break
			}
			continue
		}
		valid, rt := isRecognizedV8ProfileLogPrefix(line, trunc)
		if !valid {
			return false
		}
		if rt {
			hasRuntime = true
		}
		if tail {
			break
		}
	}
	return hasRuntime
}

// IsValidV8ProfileLogReader validates a V8 `--prof` / `--log-*` CSV log stream (matching
// Node v22 / V8 `v8/src/logging/log.cc`) within MaxV8ProfileLogBytes (512 MiB) using O(1)
// memory without requiring huge buffers for long `script-source,` lines. Line 1 must be
// `v8-version,...`, line 2 must be `v8-platform,...`, every remaining non-empty line must
// start with a recognized V8 log event prefix (or exact `shared-library-end` / `code-moving-gc`),
// and at least one runtime record (`shared-library,`, `code-creation,`, `tick,`, `profiler,`,
// `new,`, or `delete,`) must appear.
func IsValidV8ProfileLogReader(r io.Reader) bool {
	return isValidV8ProfileLogStream(r, MaxV8ProfileLogBytes, false)
}

// IsValidV8ProfileLogPrefixReader validates up to prefixBytes of a V8 `--prof` / `--log-*`
// CSV log stream in O(1) memory so oversized (>MaxV8ProfileLogBytes) V8 logs can be detected
// and failed closed without misclassifying them as scene edits. Line 1 must be `v8-version,...`,
// line 2 must be `v8-platform,...`, every complete line inside prefixBytes must be a recognized
// V8 log record, and at least one runtime record must appear.
func IsValidV8ProfileLogPrefixReader(r io.Reader, prefixBytes int64) bool {
	if r == nil || prefixBytes <= 0 {
		return false
	}
	return isValidV8ProfileLogStream(io.LimitReader(r, prefixBytes), prefixBytes, true)
}

func readBoundedDiagnosticBytes(r io.Reader) ([]byte, bool) {
	if r == nil {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(r, MaxNodeDiagnosticBytes+1))
	if err != nil || len(data) == 0 || len(data) > MaxNodeDiagnosticBytes {
		return nil, false
	}
	return data, true
}

func isValidTLSKeylogReader(r io.Reader) bool {
	data, ok := readBoundedDiagnosticBytes(r)
	if !ok {
		return false
	}
	validEntries := 0
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, " ")
		if len(fields) != 3 {
			return false
		}
		if !nssTLSKeylogLabels[fields[0]] {
			return false
		}
		if len(fields[1]) < 16 || len(fields[1])%2 != 0 || !isAllASCIIHex(fields[1]) {
			return false
		}
		if len(fields[2]) < 16 || len(fields[2])%2 != 0 || !isAllASCIIHex(fields[2]) {
			return false
		}
		validEntries++
	}
	return validEntries > 0
}

func isNodeWarningHeaderLine(line string) bool {
	if !strings.HasPrefix(line, "(node:") {
		return false
	}
	rest := line[len("(node:"):]
	closeIdx := strings.Index(rest, ") ")
	if closeIdx <= 0 {
		return false
	}
	return isAllASCIIDigits(rest[:closeIdx]) && closeIdx+2 < len(rest)
}

func isValidNodeWarningsReader(r io.Reader) bool {
	data, ok := readBoundedDiagnosticBytes(r)
	if !ok {
		return false
	}
	sawWarning := false
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "" {
			continue
		}
		if isNodeWarningHeaderLine(line) {
			sawWarning = true
			continue
		}
		if strings.HasPrefix(line, "(Use `node --trace-") && strings.HasSuffix(line, ")") {
			continue
		}
		if sawWarning && (strings.HasPrefix(line, "    at ") || strings.HasPrefix(line, "\tat ")) {
			continue
		}
		return false
	}
	return sawWarning
}

type nodeWebStorageSchemaSpec struct {
	tblName      string
	expectNull   bool
	canonicalSQL string
}

// canonicalizeSQLiteDDL normalizes SQLite DDL whitespace outside single-quoted string
// literals while preserving single-quoted literals (including escaped ”) verbatim.
// ASCII whitespace runs collapse to a single space, and whitespace adjacent to DDL
// punctuation/operators (( ) , ; + - = >) is removed so benign formatting differences
// match while any column, type, default, constraint, or trigger-body change is rejected.
func canonicalizeSQLiteDDL(sql string) string {
	isPunctOrOp := func(b byte) bool {
		switch b {
		case '(', ')', ',', ';', '+', '-', '=', '>':
			return true
		default:
			return false
		}
	}
	var out strings.Builder
	out.Grow(len(sql))
	inSingleQuote := false
	pendingSpace := false
	lastWasPunctOrOp := false
	for i := 0; i < len(sql); i++ {
		b := sql[i]
		if inSingleQuote {
			out.WriteByte(b)
			if b == '\'' {
				if i+1 < len(sql) && sql[i+1] == '\'' {
					i++
					out.WriteByte('\'')
				} else {
					inSingleQuote = false
					lastWasPunctOrOp = false
				}
			}
			continue
		}
		switch b {
		case ' ', '\t', '\r', '\n':
			pendingSpace = true
		case '\'':
			if pendingSpace && out.Len() > 0 && !lastWasPunctOrOp {
				out.WriteByte(' ')
			}
			pendingSpace = false
			out.WriteByte('\'')
			inSingleQuote = true
		default:
			if isPunctOrOp(b) {
				pendingSpace = false
				out.WriteByte(b)
				lastWasPunctOrOp = true
				continue
			}
			if pendingSpace && out.Len() > 0 && !lastWasPunctOrOp {
				out.WriteByte(' ')
			}
			pendingSpace = false
			out.WriteByte(b)
			lastWasPunctOrOp = false
		}
	}
	return out.String()
}

var (
	nodeWebStorageRequiredSchemaObjects = []string{
		"table:nodejs_webstorage",
		"table:nodejs_webstorage_state",
		"trigger:nodejs_quota_insert",
		"trigger:nodejs_quota_update",
		"trigger:nodejs_quota_delete",
	}
	nodeWebStorageAllowedSchemaSpecs = map[string]nodeWebStorageSchemaSpec{
		"table:nodejs_webstorage": {
			tblName:      "nodejs_webstorage",
			canonicalSQL: "CREATE TABLE nodejs_webstorage(key BLOB NOT NULL,value BLOB NOT NULL,PRIMARY KEY(key))STRICT",
		},
		"table:nodejs_webstorage_state": {
			tblName:      "nodejs_webstorage_state",
			canonicalSQL: "CREATE TABLE nodejs_webstorage_state(max_size INTEGER NOT NULL DEFAULT 10485760,total_size INTEGER NOT NULL,schema_version INTEGER NOT NULL DEFAULT 0,single_row_ INTEGER NOT NULL DEFAULT 1 CHECK(single_row_=1),PRIMARY KEY(single_row_))STRICT",
		},
		"index:sqlite_autoindex_nodejs_webstorage_1": {
			tblName:    "nodejs_webstorage",
			expectNull: true,
		},
		"index:sqlite_autoindex_nodejs_webstorage_state_1": {
			tblName:    "nodejs_webstorage_state",
			expectNull: true,
		},
		"trigger:nodejs_quota_insert": {
			tblName:      "nodejs_webstorage",
			canonicalSQL: "CREATE TRIGGER nodejs_quota_insert AFTER INSERT ON nodejs_webstorage FOR EACH ROW BEGIN UPDATE nodejs_webstorage_state SET total_size=total_size+OCTET_LENGTH(NEW.key)+OCTET_LENGTH(NEW.value);SELECT RAISE(ABORT,'QuotaExceeded')WHERE EXISTS(SELECT 1 FROM nodejs_webstorage_state WHERE total_size>max_size);END",
		},
		"trigger:nodejs_quota_update": {
			tblName:      "nodejs_webstorage",
			canonicalSQL: "CREATE TRIGGER nodejs_quota_update AFTER UPDATE ON nodejs_webstorage FOR EACH ROW BEGIN UPDATE nodejs_webstorage_state SET total_size=total_size+((OCTET_LENGTH(NEW.key)+OCTET_LENGTH(NEW.value))-(OCTET_LENGTH(OLD.key)+OCTET_LENGTH(OLD.value)));SELECT RAISE(ABORT,'QuotaExceeded')WHERE EXISTS(SELECT 1 FROM nodejs_webstorage_state WHERE total_size>max_size);END",
		},
		"trigger:nodejs_quota_delete": {
			tblName:      "nodejs_webstorage",
			canonicalSQL: "CREATE TRIGGER nodejs_quota_delete AFTER DELETE ON nodejs_webstorage FOR EACH ROW BEGIN UPDATE nodejs_webstorage_state SET total_size=total_size-(OCTET_LENGTH(OLD.key)+OCTET_LENGTH(OLD.value));END",
		},
		// SQLite internal planner statistics tables created by Node's PRAGMA optimize / ANALYZE
		// on subsequent Web Storage opens/writes (names are reserved by SQLite itself).
		"table:sqlite_stat1": {
			tblName:      "sqlite_stat1",
			canonicalSQL: "CREATE TABLE sqlite_stat1(tbl,idx,stat)",
		},
		"table:sqlite_stat4": {
			tblName:      "sqlite_stat4",
			canonicalSQL: "CREATE TABLE sqlite_stat4(tbl,idx,neq,nlt,ndlt,sample)",
		},
	}
)

func readSQLiteVarint(b []byte) (uint64, int, bool) {
	var v uint64
	for i := 0; i < 8; i++ {
		if i >= len(b) {
			return 0, 0, false
		}
		v = (v << 7) | uint64(b[i]&0x7f)
		if b[i]&0x80 == 0 {
			return v, i + 1, true
		}
	}
	if len(b) < 9 {
		return 0, 0, false
	}
	v = (v << 8) | uint64(b[8])
	return v, 9, true
}

func sqliteSerialTypeSize(st uint64) (uint64, bool) {
	switch st {
	case 0, 8, 9:
		return 0, true
	case 1:
		return 1, true
	case 2:
		return 2, true
	case 3:
		return 3, true
	case 4:
		return 4, true
	case 5:
		return 6, true
	case 6, 7:
		return 8, true
	case 10, 11:
		return 0, false
	default:
		if st%2 == 0 {
			return (st - 12) / 2, true
		}
		return (st - 13) / 2, true
	}
}

func decodeSQLiteText(b []byte, encoding uint32) (string, bool) {
	switch encoding {
	case 1:
		return string(b), true
	case 2, 3:
		if len(b)%2 != 0 {
			return "", false
		}
		units := make([]uint16, len(b)/2)
		if encoding == 2 {
			for i := range units {
				units[i] = binary.LittleEndian.Uint16(b[i*2 : i*2+2])
			}
		} else {
			for i := range units {
				units[i] = binary.BigEndian.Uint16(b[i*2 : i*2+2])
			}
		}
		return string(utf16.Decode(units)), true
	default:
		return "", false
	}
}

// sqliteWALChecksum computes SQLite's cumulative 2-word additive WAL/SHM checksum over
// 8-byte aligned slices in either big-endian or little-endian 32-bit word order.
func sqliteWALChecksum(data []byte, bigEndian bool, s0, s1 uint32) (uint32, uint32) {
	for i := 0; i+8 <= len(data); i += 8 {
		var x0, x1 uint32
		if bigEndian {
			x0 = binary.BigEndian.Uint32(data[i : i+4])
			x1 = binary.BigEndian.Uint32(data[i+4 : i+8])
		} else {
			x0 = binary.LittleEndian.Uint32(data[i : i+4])
			x1 = binary.LittleEndian.Uint32(data[i+4 : i+8])
		}
		s0 += x0 + s1
		s1 += x1 + s0
	}
	return s0, s1
}

// SQLiteWALSummary captures verified page size, WAL header/salt metadata, and the exact
// committed transaction watermark from a Node Web Storage SQLite database and optional WAL.
type SQLiteWALSummary struct {
	PageSize         uint32
	HasWAL           bool    // true when a non-empty WAL (>= 32 bytes) exists
	WALHeaderOnly    bool    // true when WAL exceeded bounded full-read cap and only prefix was checked
	WALTotalSize     int64   // total WAL file size on disk
	WALBigEnd        bool    // true when WAL magic == 0x377f0683
	WALSalt          [8]byte // WAL header salt bytes [16:24]
	CommittedFrames  uint32  // exact 1-based index of last committed WAL frame (when !WALHeaderOnly)
	CommittedDBPages uint32  // effective dbSize at last committed WAL frame (when !WALHeaderOnly)
	CommittedCk1     uint32  // cumulative checksum word 1 at last committed WAL frame
	CommittedCk2     uint32  // cumulative checksum word 2 at last committed WAL frame
}

func parseSQLiteDBHeaderPageSize(hdr []byte) (int, bool) {
	if len(hdr) < 100 || !bytes.Equal(hdr[:16], []byte("SQLite format 3\x00")) {
		return 0, false
	}
	pageSize := int(binary.BigEndian.Uint16(hdr[16:18]))
	if pageSize == 1 {
		pageSize = 65536
	}
	if pageSize < 512 || pageSize > 65536 || (pageSize&(pageSize-1)) != 0 {
		return 0, false
	}
	return pageSize, true
}

func parseSQLiteWALHeader(walHdr []byte, expectedPageSize int) (bigEnd bool, salt1, salt2, s0, s1 uint32, ok bool) {
	if len(walHdr) < 32 {
		return false, 0, 0, 0, 0, false
	}
	switch binary.BigEndian.Uint32(walHdr[0:4]) {
	case 0x377f0682:
		bigEnd = false
	case 0x377f0683:
		bigEnd = true
	default:
		return false, 0, 0, 0, 0, false
	}
	if binary.BigEndian.Uint32(walHdr[4:8]) != 3007000 {
		return false, 0, 0, 0, 0, false
	}
	if binary.BigEndian.Uint32(walHdr[8:12]) != uint32(expectedPageSize) {
		return false, 0, 0, 0, 0, false
	}
	salt1 = binary.BigEndian.Uint32(walHdr[16:20])
	salt2 = binary.BigEndian.Uint32(walHdr[20:24])
	hdrCk1 := binary.BigEndian.Uint32(walHdr[24:28])
	hdrCk2 := binary.BigEndian.Uint32(walHdr[28:32])
	s0, s1 = sqliteWALChecksum(walHdr[:24], bigEnd, 0, 0)
	if s0 != hdrCk1 || s1 != hdrCk2 {
		return false, 0, 0, 0, 0, false
	}
	return bigEnd, salt1, salt2, s0, s1, true
}

func replaySQLiteWALFrames(
	walBytes []byte,
	pageSize int,
	bigEnd bool,
	hdrSalt1, hdrSalt2, s0, s1 uint32,
	nFrames int,
	walPages map[uint32][]byte,
	effectivePages uint32,
) (newEffectivePages, committedFrames, committedDBPages, committedCk1, committedCk2 uint32, ok bool) {
	frameSize := 24 + pageSize
	type pendingFrame struct {
		pageNum uint32
		data    []byte
	}
	var pendingTxn []pendingFrame
	newEffectivePages = effectivePages
	for i := 0; i < nFrames; i++ {
		off := 32 + i*frameSize
		frame := walBytes[off : off+frameSize]
		pageNum := binary.BigEndian.Uint32(frame[0:4])
		dbSize := binary.BigEndian.Uint32(frame[4:8])
		fs1 := binary.BigEndian.Uint32(frame[8:12])
		fs2 := binary.BigEndian.Uint32(frame[12:16])
		fck1 := binary.BigEndian.Uint32(frame[16:20])
		fck2 := binary.BigEndian.Uint32(frame[20:24])
		if fs1 != hdrSalt1 || fs2 != hdrSalt2 {
			break
		}
		s0, s1 = sqliteWALChecksum(frame[0:8], bigEnd, s0, s1)
		s0, s1 = sqliteWALChecksum(frame[24:frameSize], bigEnd, s0, s1)
		if s0 != fck1 || s1 != fck2 {
			if i == 0 {
				return 0, 0, 0, 0, 0, false
			}
			break
		}
		if pageNum == 0 {
			return 0, 0, 0, 0, 0, false
		}
		if walPages != nil {
			pendingTxn = append(pendingTxn, pendingFrame{
				pageNum: pageNum,
				data:    frame[24:frameSize],
			})
		}
		if dbSize > 0 {
			if walPages != nil {
				for _, pf := range pendingTxn {
					walPages[pf.pageNum] = pf.data
				}
				for k := range walPages {
					if k > dbSize {
						delete(walPages, k)
					}
				}
				pendingTxn = pendingTxn[:0]
			}
			newEffectivePages = dbSize
			committedFrames = uint32(i + 1)
			committedDBPages = dbSize
			committedCk1 = s0
			committedCk2 = s1
		}
	}
	return newEffectivePages, committedFrames, committedDBPages, committedCk1, committedCk2, true
}

func validateNodeWebStorageSQLiteMaster(pageSize int, maxPayload uint64, pageSlice func(uint32) ([]byte, bool), leafPage1Only bool) bool {
	page1, ok := pageSlice(1)
	if !ok {
		return false
	}
	p1Size, ok := parseSQLiteDBHeaderPageSize(page1)
	if !ok || p1Size != pageSize {
		return false
	}
	usableSize := pageSize - int(page1[20])
	if usableSize < 480 {
		return false
	}
	encoding := binary.BigEndian.Uint32(page1[56:60])
	if encoding != 1 && encoding != 2 && encoding != 3 {
		return false
	}

	readCellPayloadPrefix := func(page []byte, cellOff int) ([]byte, uint64, bool) {
		if cellOff < 0 || cellOff >= usableSize {
			return nil, 0, false
		}
		payloadSize, n1, ok := readSQLiteVarint(page[cellOff:usableSize])
		if !ok || payloadSize == 0 || payloadSize > maxPayload {
			return nil, 0, false
		}
		_, n2, ok := readSQLiteVarint(page[cellOff+n1 : usableSize])
		if !ok {
			return nil, 0, false
		}
		bodyStart := cellOff + n1 + n2
		if bodyStart >= usableSize {
			return nil, 0, false
		}
		maxLocal := uint64(usableSize - 35)
		minLocal := uint64(((usableSize-12)*32)/255 - 23)
		var localSize uint64
		if payloadSize <= maxLocal {
			localSize = payloadSize
		} else {
			if leafPage1Only {
				return nil, 0, false
			}
			k := minLocal + ((payloadSize - minLocal) % uint64(usableSize-4))
			if k <= maxLocal {
				localSize = k
			} else {
				localSize = minLocal
			}
		}
		if uint64(bodyStart)+localSize > uint64(usableSize) {
			return nil, 0, false
		}
		const maxPrefix = 4096
		target := payloadSize
		if target > maxPrefix {
			target = maxPrefix
		}
		if localSize >= target {
			return page[bodyStart : bodyStart+int(target)], payloadSize, true
		}
		if bodyStart+int(localSize)+4 > usableSize {
			return nil, 0, false
		}
		buf := make([]byte, 0, int(target))
		buf = append(buf, page[bodyStart:bodyStart+int(localSize)]...)
		nextOv := binary.BigEndian.Uint32(page[bodyStart+int(localSize) : bodyStart+int(localSize)+4])
		seenOv := make(map[uint32]bool)
		for uint64(len(buf)) < target {
			if nextOv == 0 || seenOv[nextOv] || len(seenOv) >= 64 {
				return nil, 0, false
			}
			seenOv[nextOv] = true
			ovPage, ok := pageSlice(nextOv)
			if !ok {
				return nil, 0, false
			}
			nextOv = binary.BigEndian.Uint32(ovPage[:4])
			take := int(target) - len(buf)
			if take > usableSize-4 {
				take = usableSize - 4
			}
			buf = append(buf, ovPage[4:4+take]...)
		}
		return buf, payloadSize, true
	}

	visited := make(map[uint32]bool)
	seenObjects := make(map[string]bool)

	var walkPage func(pageNum uint32) bool
	walkPage = func(pageNum uint32) bool {
		if visited[pageNum] || len(visited) >= 64 {
			return false
		}
		visited[pageNum] = true
		page, ok := pageSlice(pageNum)
		if !ok {
			return false
		}
		hdrOff := 0
		if pageNum == 1 {
			hdrOff = 100
		}
		if hdrOff+8 > usableSize {
			return false
		}
		pageType := page[hdrOff]
		cellCount := int(binary.BigEndian.Uint16(page[hdrOff+3 : hdrOff+5]))
		if leafPage1Only && (pageNum != 1 || pageType != 0x0d) {
			return false
		}
		switch pageType {
		case 0x05: // interior table B-tree page
			if hdrOff+12 > usableSize {
				return false
			}
			rightChild := binary.BigEndian.Uint32(page[hdrOff+8 : hdrOff+12])
			ptrBase := hdrOff + 12
			if ptrBase+cellCount*2 > usableSize {
				return false
			}
			for i := 0; i < cellCount; i++ {
				cellOff := int(binary.BigEndian.Uint16(page[ptrBase+i*2 : ptrBase+i*2+2]))
				if cellOff < ptrBase+cellCount*2 || cellOff+4 > usableSize {
					return false
				}
				leftChild := binary.BigEndian.Uint32(page[cellOff : cellOff+4])
				if !walkPage(leftChild) {
					return false
				}
			}
			return walkPage(rightChild)
		case 0x0d: // leaf table B-tree page
			ptrBase := hdrOff + 8
			if ptrBase+cellCount*2 > usableSize {
				return false
			}
			for i := 0; i < cellCount; i++ {
				cellOff := int(binary.BigEndian.Uint16(page[ptrBase+i*2 : ptrBase+i*2+2]))
				if cellOff < ptrBase+cellCount*2 || cellOff >= usableSize {
					return false
				}
				payload, payloadSize, ok := readCellPayloadPrefix(page, cellOff)
				if !ok {
					return false
				}
				recHdrSize, pos, ok := readSQLiteVarint(payload)
				if !ok || recHdrSize < uint64(pos) || recHdrSize > payloadSize || recHdrSize > uint64(len(payload)) {
					return false
				}
				var st [5]uint64
				nCols := 0
				for uint64(pos) < recHdrSize {
					if nCols >= 5 {
						return false
					}
					v, vn, ok := readSQLiteVarint(payload[pos:int(recHdrSize)])
					if !ok {
						return false
					}
					st[nCols] = v
					nCols++
					pos += vn
				}
				if nCols != 5 || uint64(pos) != recHdrSize {
					return false
				}
				var colLens [5]uint64
				var bodyTotal uint64
				for c := 0; c < 5; c++ {
					sz, ok := sqliteSerialTypeSize(st[c])
					if !ok || sz > payloadSize || bodyTotal > payloadSize-sz {
						return false
					}
					colLens[c] = sz
					bodyTotal += sz
				}
				if recHdrSize+bodyTotal != payloadSize {
					return false
				}
				// sqlite_master columns 0..2 (type, name, tbl_name) must be TEXT, and
				// column 3 (rootpage) must be a SQLite integer serial type.
				if st[0] < 13 || st[0]%2 != 1 || st[1] < 13 || st[1]%2 != 1 || st[2] < 13 || st[2]%2 != 1 {
					return false
				}
				if !((st[3] >= 1 && st[3] <= 6) || st[3] == 8 || st[3] == 9) {
					return false
				}
				off0 := recHdrSize
				off1 := off0 + colLens[0]
				off2 := off1 + colLens[1]
				off3 := off2 + colLens[2]
				off4 := off3 + colLens[3]
				off5 := off4 + colLens[4]
				if off5 != payloadSize || off5 > uint64(len(payload)) {
					return false
				}
				objType, ok1 := decodeSQLiteText(payload[off0:off1], encoding)
				objName, ok2 := decodeSQLiteText(payload[off1:off2], encoding)
				tblName, ok3 := decodeSQLiteText(payload[off2:off3], encoding)
				if !ok1 || !ok2 || !ok3 {
					return false
				}
				objKey := objType + ":" + objName
				spec, ok := nodeWebStorageAllowedSchemaSpecs[objKey]
				if !ok || seenObjects[objKey] || tblName != spec.tblName {
					return false
				}
				if spec.expectNull {
					if st[4] != 0 {
						return false
					}
				} else {
					if st[4] < 13 || st[4]%2 != 1 {
						return false
					}
					objSQL, ok4 := decodeSQLiteText(payload[off4:off5], encoding)
					if !ok4 || canonicalizeSQLiteDDL(objSQL) != spec.canonicalSQL {
						return false
					}
				}
				seenObjects[objKey] = true
			}
			return true
		default:
			return false
		}
	}

	if !walkPage(1) {
		return false
	}
	for _, req := range nodeWebStorageRequiredSchemaObjects {
		if !seenObjects[req] {
			return false
		}
	}
	return true
}

// InspectNodeWebStorageSQLiteWithWAL validates dbData (with optional committed frames
// overlaid from walData) against Node v22's `src/node_webstorage.cc` schema and returns
// its verified SQLiteWALSummary watermark (including exact committed frame index, effective
// page count, and cumulative checksum for WAL-index cross-checking).
func InspectNodeWebStorageSQLiteWithWAL(dbData, walData []byte) (SQLiteWALSummary, bool) {
	if len(dbData) < 100 || len(dbData) > MaxNodeDiagnosticBytes {
		return SQLiteWALSummary{}, false
	}
	pageSize, ok := parseSQLiteDBHeaderPageSize(dbData)
	if !ok || len(dbData) < pageSize || len(dbData)%pageSize != 0 {
		return SQLiteWALSummary{}, false
	}

	summary := SQLiteWALSummary{
		PageSize:     uint32(pageSize),
		WALTotalSize: int64(len(walData)),
	}
	walPages := make(map[uint32][]byte)
	effectivePages := uint32(len(dbData) / pageSize)

	if len(walData) > 0 {
		if len(walData) < 32 || len(walData) > MaxNodeDiagnosticBytes {
			return SQLiteWALSummary{}, false
		}
		bigEnd, hdrSalt1, hdrSalt2, s0, s1, ok := parseSQLiteWALHeader(walData[:32], pageSize)
		if !ok {
			return SQLiteWALSummary{}, false
		}
		frameSize := 24 + pageSize
		if (len(walData)-32)%frameSize != 0 {
			return SQLiteWALSummary{}, false
		}
		nFrames := (len(walData) - 32) / frameSize
		newEffective, commFrames, commDBPages, commCk1, commCk2, ok := replaySQLiteWALFrames(
			walData, pageSize, bigEnd, hdrSalt1, hdrSalt2, s0, s1, nFrames, walPages, effectivePages,
		)
		if !ok {
			return SQLiteWALSummary{}, false
		}
		effectivePages = newEffective
		summary.HasWAL = true
		summary.WALBigEnd = bigEnd
		copy(summary.WALSalt[:], walData[16:24])
		summary.CommittedFrames = commFrames
		summary.CommittedDBPages = commDBPages
		summary.CommittedCk1 = commCk1
		summary.CommittedCk2 = commCk2
	}

	pageSlice := func(pageNum uint32) ([]byte, bool) {
		if pageNum == 0 || pageNum > effectivePages {
			return nil, false
		}
		if p, ok := walPages[pageNum]; ok {
			return p, true
		}
		end := int64(pageNum) * int64(pageSize)
		if end <= 0 || end > int64(len(dbData)) {
			return nil, false
		}
		return dbData[end-int64(pageSize) : end], true
	}

	if !validateNodeWebStorageSQLiteMaster(pageSize, uint64(effectivePages)*uint64(pageSize), pageSlice, false) {
		return SQLiteWALSummary{}, false
	}
	return summary, true
}

// InspectNodeWebStorageSQLiteWithOversizedWALPrefix performs bounded O(1)-memory validation
// when a sibling `-wal` file exceeds MaxNodeDiagnosticBytes: it checks dbData, exact full-file
// WAL frame alignment, the 32-byte WAL header and checksum, replays all complete frames inside
// walPrefix (bounded to MaxNodeDiagnosticWALPrefixBytes), and verifies that overlaid page 1's
// sqlite_master strictly matches Node Web Storage's schema.
func InspectNodeWebStorageSQLiteWithOversizedWALPrefix(dbData, walPrefix []byte, walTotalSize int64) (SQLiteWALSummary, bool) {
	if len(dbData) < 100 || len(dbData) > MaxNodeDiagnosticBytes {
		return SQLiteWALSummary{}, false
	}
	pageSize, ok := parseSQLiteDBHeaderPageSize(dbData)
	if !ok || len(dbData) < pageSize || len(dbData)%pageSize != 0 {
		return SQLiteWALSummary{}, false
	}
	frameSize := 24 + pageSize
	if walTotalSize <= 32 || (walTotalSize-32)%int64(frameSize) != 0 {
		return SQLiteWALSummary{}, false
	}
	if len(walPrefix) < 32 || len(walPrefix) > MaxNodeDiagnosticWALPrefixBytes || int64(len(walPrefix)) > walTotalSize {
		return SQLiteWALSummary{}, false
	}
	bigEnd, hdrSalt1, hdrSalt2, s0, s1, ok := parseSQLiteWALHeader(walPrefix[:32], pageSize)
	if !ok {
		return SQLiteWALSummary{}, false
	}

	walPages := make(map[uint32][]byte)
	effectivePages := uint32(len(dbData) / pageSize)
	nPrefixFrames := (len(walPrefix) - 32) / frameSize
	newEffective, _, _, _, _, ok := replaySQLiteWALFrames(
		walPrefix, pageSize, bigEnd, hdrSalt1, hdrSalt2, s0, s1, nPrefixFrames, walPages, effectivePages,
	)
	if !ok {
		return SQLiteWALSummary{}, false
	}
	effectivePages = newEffective

	pageSlice := func(pageNum uint32) ([]byte, bool) {
		if pageNum == 0 || pageNum > effectivePages {
			return nil, false
		}
		if p, ok := walPages[pageNum]; ok {
			return p, true
		}
		end := int64(pageNum) * int64(pageSize)
		if end <= 0 || end > int64(len(dbData)) {
			return nil, false
		}
		return dbData[end-int64(pageSize) : end], true
	}

	if !validateNodeWebStorageSQLiteMaster(pageSize, uint64(effectivePages)*uint64(pageSize), pageSlice, false) {
		return SQLiteWALSummary{}, false
	}
	summary := SQLiteWALSummary{
		PageSize:      uint32(pageSize),
		HasWAL:        true,
		WALHeaderOnly: true,
		WALTotalSize:  walTotalSize,
		WALBigEnd:     bigEnd,
	}
	copy(summary.WALSalt[:], walPrefix[16:24])
	return summary, true
}

// IsValidOversizedNodeWebStorageSQLiteHeader performs a bounded <=64 KiB prefix check when
// a main SQLite database itself exceeds MaxNodeDiagnosticBytes: it verifies the SQLite 3
// header, power-of-2 page size, full-file page alignment, and that page 1 is a leaf
// sqlite_master table (0x0d, no overflow pages) containing ONLY Node Web Storage's schema.
func IsValidOversizedNodeWebStorageSQLiteHeader(dbPrefix []byte, dbTotalSize int64) (uint32, bool) {
	pageSize, ok := parseSQLiteDBHeaderPageSize(dbPrefix)
	if !ok {
		return 0, false
	}
	if dbTotalSize < int64(pageSize) || dbTotalSize%int64(pageSize) != 0 || len(dbPrefix) < pageSize {
		return 0, false
	}
	page1 := dbPrefix[:pageSize]
	pageSlice := func(pageNum uint32) ([]byte, bool) {
		if pageNum != 1 {
			return nil, false
		}
		return page1, true
	}
	if !validateNodeWebStorageSQLiteMaster(pageSize, uint64(dbTotalSize), pageSlice, true) {
		return 0, false
	}
	return uint32(pageSize), true
}

// IsValidNodeWebStorageSQLiteWithWAL verifies that dbData (with optional committed frames
// overlaid from walData) is a valid SQLite 3 database (within MaxNodeDiagnosticBytes) whose
// effective `sqlite_master` B-tree (root page 1) contains ONLY Node v22's
// `src/node_webstorage.cc` schema objects (plus optional SQLite autoindexes and
// `sqlite_stat1`/`sqlite_stat4`). Returns (true, pageSize) on success.
func IsValidNodeWebStorageSQLiteWithWAL(dbData, walData []byte) (bool, uint32) {
	summary, ok := InspectNodeWebStorageSQLiteWithWAL(dbData, walData)
	if !ok {
		return false, 0
	}
	return true, summary.PageSize
}

// IsValidNodeWebStorageSQLite verifies that data is a valid SQLite 3 database (within
// MaxNodeDiagnosticBytes) whose `sqlite_master` B-tree (root page 1) contains ONLY Node v22's
// `src/node_webstorage.cc` schema objects: tables `nodejs_webstorage` and
// `nodejs_webstorage_state`, triggers `nodejs_quota_insert`, `nodejs_quota_update`, and
// `nodejs_quota_delete`, and optional SQLite autoindex(es) for those two tables. Any extra
// table, index, view, or trigger (such as a scene database's `keyframes` table) is rejected.
func IsValidNodeWebStorageSQLite(data []byte) bool {
	ok, _ := IsValidNodeWebStorageSQLiteWithWAL(data, nil)
	return ok
}

// MinSQLiteSHMBytes returns the minimum SQLite WAL-index (-shm) size in bytes required to
// index mxFrame committed WAL frames per https://sqlite.org/walformat.html#wal_index_hash_tables.
// Region 0 (32,768 bytes) holds 4,062 frame slots; each subsequent 32,768-byte region holds
// 4,096 frame slots.
func MinSQLiteSHMBytes(mxFrame uint32) int64 {
	const (
		shmRegionBytes = 32768
		firstRegionMax = 4062
		nextRegionCap  = 4096
	)
	if mxFrame <= firstRegionMax {
		return shmRegionBytes
	}
	regions := 1 + (uint64(mxFrame-firstRegionMax)+nextRegionCap-1)/nextRegionCap
	return int64(regions) * shmRegionBytes
}

// IsValidNodeWebStorageSQLiteSHMHeader verifies a bounded >=96-byte SQLite WAL-index (-shm)
// header and total on-disk file size against the associated verified database/WAL summary,
// enforcing 32 KiB region alignment, twin WalIndexHdr consistency and checksum, minimum SHM
// region capacity for mxFrame, and exact cross-checks against the WAL watermark.
func IsValidNodeWebStorageSQLiteSHMHeader(shmHeader []byte, shmTotalSize int64, summary SQLiteWALSummary) bool {
	if summary.PageSize < 512 || summary.PageSize > 65536 || (summary.PageSize&(summary.PageSize-1)) != 0 {
		return false
	}
	if shmTotalSize < 32768 || shmTotalSize%32768 != 0 || len(shmHeader) < 96 {
		return false
	}
	if !bytes.Equal(shmHeader[0:48], shmHeader[48:96]) {
		return false
	}
	var (
		bigEnd bool
		bo     binary.ByteOrder
	)
	switch {
	case binary.LittleEndian.Uint32(shmHeader[0:4]) == 3007000:
		bigEnd = false
		bo = binary.LittleEndian
	case binary.BigEndian.Uint32(shmHeader[0:4]) == 3007000:
		bigEnd = true
		bo = binary.BigEndian
	default:
		return false
	}
	if bo.Uint32(shmHeader[4:8]) != 0 {
		return false
	}
	if shmHeader[12] != 1 || shmHeader[13] > 1 {
		return false
	}
	szPage := uint32(bo.Uint16(shmHeader[14:16]))
	if szPage == 1 {
		szPage = 65536
	}
	mxFrame := bo.Uint32(shmHeader[16:20])
	nPage := bo.Uint32(shmHeader[20:24])
	frameCk1 := bo.Uint32(shmHeader[24:28])
	frameCk2 := bo.Uint32(shmHeader[28:32])
	if mxFrame == 0 {
		if szPage != 0 && szPage != summary.PageSize {
			return false
		}
	} else {
		if szPage != summary.PageSize {
			return false
		}
	}
	s0, s1 := sqliteWALChecksum(shmHeader[0:40], bigEnd, 0, 0)
	if bo.Uint32(shmHeader[40:44]) != s0 || bo.Uint32(shmHeader[44:48]) != s1 {
		return false
	}
	if shmTotalSize < MinSQLiteSHMBytes(mxFrame) {
		return false
	}
	if !summary.HasWAL {
		return mxFrame == 0
	}
	if !summary.WALHeaderOnly {
		if mxFrame != summary.CommittedFrames {
			return false
		}
		if mxFrame > 0 {
			if !bytes.Equal(shmHeader[32:40], summary.WALSalt[:]) {
				return false
			}
			if (summary.WALBigEnd && shmHeader[13] != 1) || (!summary.WALBigEnd && shmHeader[13] != 0) {
				return false
			}
			if nPage != summary.CommittedDBPages {
				return false
			}
			if frameCk1 != summary.CommittedCk1 || frameCk2 != summary.CommittedCk2 {
				return false
			}
		}
		return true
	}
	frameSize := int64(24) + int64(summary.PageSize)
	if summary.WALTotalSize < 32 || (summary.WALTotalSize-32)%frameSize != 0 {
		return false
	}
	maxPhysFrames := (summary.WALTotalSize - 32) / frameSize
	if int64(mxFrame) > maxPhysFrames {
		return false
	}
	if mxFrame > 0 {
		if !bytes.Equal(shmHeader[32:40], summary.WALSalt[:]) {
			return false
		}
		if (summary.WALBigEnd && shmHeader[13] != 1) || (!summary.WALBigEnd && shmHeader[13] != 0) {
			return false
		}
		if nPage == 0 {
			return false
		}
	}
	return true
}

// IsValidNodeWebStorageSQLiteSHM verifies that shmData is a valid SQLite WAL-index (-shm)
// companion file (within MaxNodeDiagnosticBytes) matching expectedPageSize, minimum region
// capacity for mxFrame, and the committed WAL watermark of walData.
func IsValidNodeWebStorageSQLiteSHM(shmData []byte, expectedPageSize uint32, walData []byte) bool {
	if expectedPageSize < 512 || expectedPageSize > 65536 || (expectedPageSize&(expectedPageSize-1)) != 0 {
		return false
	}
	if len(shmData) > MaxNodeDiagnosticBytes {
		return false
	}
	summary := SQLiteWALSummary{
		PageSize:     expectedPageSize,
		WALTotalSize: int64(len(walData)),
	}
	if len(walData) > 0 {
		if len(walData) < 32 || len(walData) > MaxNodeDiagnosticBytes {
			return false
		}
		bigEnd, hdrSalt1, hdrSalt2, s0, s1, ok := parseSQLiteWALHeader(walData[:32], int(expectedPageSize))
		if !ok {
			return false
		}
		frameSize := 24 + int(expectedPageSize)
		if (len(walData)-32)%frameSize != 0 {
			return false
		}
		nFrames := (len(walData) - 32) / frameSize
		_, commFrames, commDBPages, commCk1, commCk2, ok := replaySQLiteWALFrames(
			walData, int(expectedPageSize), bigEnd, hdrSalt1, hdrSalt2, s0, s1, nFrames, nil, 0,
		)
		if !ok {
			return false
		}
		summary.HasWAL = true
		summary.WALBigEnd = bigEnd
		copy(summary.WALSalt[:], walData[16:24])
		summary.CommittedFrames = commFrames
		summary.CommittedDBPages = commDBPages
		summary.CommittedCk1 = commCk1
		summary.CommittedCk2 = commCk2
	}
	return IsValidNodeWebStorageSQLiteSHMHeader(shmData, int64(len(shmData)), summary)
}

var (
	sqliteRollbackJournalMagic = []byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7}
	sqliteZero8                [8]byte
	sqliteZero28               [28]byte
)

// IsValidNodeWebStorageSQLiteJournalHeader verifies a bounded >=28-byte SQLite rollback
// journal (-journal) prefix and total file size against expectedPageSize.
func IsValidNodeWebStorageSQLiteJournalHeader(journalPrefix []byte, journalTotalSize int64, expectedPageSize uint32) bool {
	if expectedPageSize < 512 || expectedPageSize > 65536 || (expectedPageSize&(expectedPageSize-1)) != 0 {
		return false
	}
	if journalTotalSize == 0 {
		return len(journalPrefix) == 0
	}
	if journalTotalSize < 28 || len(journalPrefix) < 28 || int64(len(journalPrefix)) > journalTotalSize {
		return false
	}
	validSectorAndPage := func() bool {
		sectorSize := binary.BigEndian.Uint32(journalPrefix[20:24])
		if sectorSize < 512 || sectorSize > 65536 || (sectorSize&(sectorSize-1)) != 0 {
			return false
		}
		return binary.BigEndian.Uint32(journalPrefix[24:28]) == expectedPageSize
	}
	if bytes.Equal(journalPrefix[:8], sqliteRollbackJournalMagic) {
		return validSectorAndPage()
	}
	if journalTotalSize >= 512 && bytes.Equal(journalPrefix[:8], sqliteZero8[:]) {
		if bytes.Equal(journalPrefix[:28], sqliteZero28[:]) {
			return true
		}
		return validSectorAndPage()
	}
	return false
}

// IsValidNodeWebStorageSQLiteJournal verifies that journalData is a valid SQLite rollback
// journal (-journal) companion (within MaxNodeDiagnosticBytes) for a verified Web Storage
// database with expectedPageSize.
func IsValidNodeWebStorageSQLiteJournal(journalData []byte, expectedPageSize uint32) bool {
	if len(journalData) > MaxNodeDiagnosticBytes {
		return false
	}
	return IsValidNodeWebStorageSQLiteJournalHeader(journalData, int64(len(journalData)), expectedPageSize)
}

func isValidNodeWebStorageSQLiteReader(r io.Reader) bool {
	data, ok := readBoundedDiagnosticBytes(r)
	if !ok {
		return false
	}
	return IsValidNodeWebStorageSQLite(data)
}

// ValidateNodeDiagnosticContent strictly verifies that r's contents match the exact Node/V8
// diagnostic format identified by kind within the 32 MiB cap. Used as the single source of
// truth by both runner manifest generation and evaluator content inspection.
func ValidateNodeDiagnosticContent(kind NodeDiagnosticKind, r io.Reader) bool {
	switch kind {
	case NodeDiagCPUProfile:
		data, ok := readBoundedDiagnosticBytes(r)
		if !ok {
			return false
		}
		top, ok := parseDiagTopJSONObject(data)
		return ok && isV8CPUProfileTopJSON(top)
	case NodeDiagHeapProfile:
		data, ok := readBoundedDiagnosticBytes(r)
		if !ok {
			return false
		}
		top, ok := parseDiagTopJSONObject(data)
		return ok && isV8SamplingHeapProfileTopJSON(top)
	case NodeDiagTraceEvents:
		data, ok := readBoundedDiagnosticBytes(r)
		if !ok {
			return false
		}
		top, ok := parseDiagTopJSONObject(data)
		return ok && isNodeTraceEventsTopJSON(top)
	case NodeDiagReport:
		data, ok := readBoundedDiagnosticBytes(r)
		if !ok {
			return false
		}
		top, ok := parseDiagTopJSONObject(data)
		return ok && isNodeDiagnosticReportTopJSON(top)
	case NodeDiagV8ProfLog:
		return IsValidV8ProfileLogReader(r)
	case NodeDiagTLSKeylog:
		return isValidTLSKeylogReader(r)
	case NodeDiagWarnings:
		return isValidNodeWarningsReader(r)
	case NodeDiagLocalStorage:
		return isValidNodeWebStorageSQLiteReader(r)
	default:
		return false
	}
}

func hasNodeTracePlaceholder(s string) bool {
	return strings.Contains(s, "${pid}") || strings.Contains(s, "${rotation}")
}

func matchNodeTracePatternSegment(patternSeg, relSeg string) bool {
	if patternSeg == "" || relSeg == "" {
		return false
	}
	type tok struct {
		isDigits bool
		lit      string
	}
	var toks []tok
	for i := 0; i < len(patternSeg); {
		if strings.HasPrefix(patternSeg[i:], "${pid}") {
			toks = append(toks, tok{isDigits: true})
			i += len("${pid}")
			continue
		}
		if strings.HasPrefix(patternSeg[i:], "${rotation}") {
			toks = append(toks, tok{isDigits: true})
			i += len("${rotation}")
			continue
		}
		start := i
		for i < len(patternSeg) &&
			!strings.HasPrefix(patternSeg[i:], "${pid}") &&
			!strings.HasPrefix(patternSeg[i:], "${rotation}") {
			i++
		}
		toks = append(toks, tok{lit: patternSeg[start:i]})
	}
	if len(toks) == 0 {
		return false
	}

	reachable := make([]bool, len(relSeg)+1)
	reachable[0] = true
	for _, tk := range toks {
		next := make([]bool, len(relSeg)+1)
		if !tk.isDigits {
			litLen := len(tk.lit)
			for j := 0; j+litLen <= len(relSeg); j++ {
				if reachable[j] && relSeg[j:j+litLen] == tk.lit {
					next[j+litLen] = true
				}
			}
		} else {
			for j := 0; j < len(relSeg); j++ {
				if relSeg[j] >= '0' && relSeg[j] <= '9' && (reachable[j] || next[j]) {
					next[j+1] = true
				}
			}
		}
		reachable = next
	}
	return reachable[len(relSeg)]
}

// MatchNodeTracePatternRelPath reports whether workspace-relative path rel matches a normalized
// Node `--trace-event-file-pattern` relative path containing `${pid}` and/or `${rotation}`
// placeholders. Each placeholder matches one or more ASCII digits and never crosses a `/`
// path separator; all other bytes match literally.
func MatchNodeTracePatternRelPath(pattern, rel string) bool {
	if pattern == "" || rel == "" || !hasNodeTracePlaceholder(pattern) {
		return false
	}
	if strings.ContainsRune(pattern, '\x00') || strings.ContainsRune(rel, '\x00') {
		return false
	}
	if runtime.GOOS == "windows" && (strings.ContainsRune(pattern, '\\') || strings.ContainsRune(rel, '\\')) {
		return false
	}
	if strings.HasPrefix(pattern, "/") || strings.HasSuffix(pattern, "/") ||
		strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") {
		return false
	}
	pSegs := strings.Split(pattern, "/")
	rSegs := strings.Split(rel, "/")
	if len(pSegs) != len(rSegs) {
		return false
	}
	for i := range pSegs {
		if pSegs[i] == "" || pSegs[i] == "." || pSegs[i] == ".." ||
			rSegs[i] == "" || rSegs[i] == "." || rSegs[i] == ".." {
			return false
		}
		if !matchNodeTracePatternSegment(pSegs[i], rSegs[i]) {
			return false
		}
	}
	return true
}

// MatchV8IsolateProfileRelPath reports whether workspace-relative path rel matches a V8
// per-isolate `--prof` log file generated for workspace-relative targetRel (e.g.
// targetRel="qwen-profile.log" -> "isolate-0x15082000-2269415-qwen-profile.log", or
// targetRel="sub/qwen-profile.log" -> "sub/isolate-0x17770000-2269447-qwen-profile.log").
func MatchV8IsolateProfileRelPath(targetRel, rel string) bool {
	if targetRel == "" || rel == "" {
		return false
	}
	if strings.ContainsRune(targetRel, '\x00') || strings.ContainsRune(rel, '\x00') {
		return false
	}
	if runtime.GOOS == "windows" && (strings.ContainsRune(targetRel, '\\') || strings.ContainsRune(rel, '\\')) {
		return false
	}
	if strings.HasPrefix(targetRel, "/") || strings.HasSuffix(targetRel, "/") ||
		strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") {
		return false
	}
	if path.Dir(targetRel) != path.Dir(rel) {
		return false
	}
	targetBase := path.Base(targetRel)
	relBase := path.Base(rel)
	suffix := "-" + targetBase
	if len(relBase) <= len("isolate-")+len(suffix) || !strings.HasPrefix(relBase, "isolate-") || !strings.HasSuffix(relBase, suffix) {
		return false
	}
	mid := relBase[len("isolate-") : len(relBase)-len(suffix)]
	addr, pid, hasDash := strings.Cut(mid, "-")
	if !hasDash || addr == "" || !isAllASCIIDigits(pid) {
		return false
	}
	if strings.HasPrefix(addr, "0x") || strings.HasPrefix(addr, "0X") {
		addr = addr[2:]
	}
	return isAllASCIIHex(addr)
}

// MatchNodeDiagnosticPatternRelPath reports whether workspace-relative path rel matches a
// pattern NodeDiagnosticOutput target (trace placeholder template or per-isolate V8 profile log).
func MatchNodeDiagnosticPatternRelPath(target NodeDiagnosticOutput, rel string) bool {
	if !target.IsPattern {
		return false
	}
	switch target.Kind {
	case NodeDiagTraceEvents:
		return MatchNodeTracePatternRelPath(target.RelPath, rel)
	case NodeDiagV8ProfLog:
		return MatchV8IsolateProfileRelPath(target.RelPath, rel)
	default:
		return false
	}
}

func extractNodeDiagnosticOutputs(state nodeOptionEvalState, workDir string) ([]NodeDiagnosticOutput, []NodeDiagnosticOutput) {
	if workDir == "" {
		return nil, nil
	}
	absWS, realWS := resolveWorkspaceBounds(workDir)
	if absWS == "" {
		return nil, nil
	}
	type rawTarget struct {
		path string
		kind NodeDiagnosticKind
	}
	var rawExact []rawTarget
	var rawPatterns []rawTarget

	if state.boolState["--cpu-prof"] {
		if name := state.scalars["--cpu-prof-name"].val; name != "" {
			dir := firstNonEmptyString(state.scalars["--cpu-prof-dir"].val, state.scalars["--diagnostic-dir"].val)
			if dir != "" {
				rawExact = append(rawExact, rawTarget{path: filepath.Join(dir, name), kind: NodeDiagCPUProfile})
			} else {
				rawExact = append(rawExact, rawTarget{path: name, kind: NodeDiagCPUProfile})
			}
		}
	}
	if state.boolState["--heap-prof"] {
		if name := state.scalars["--heap-prof-name"].val; name != "" {
			dir := firstNonEmptyString(state.scalars["--heap-prof-dir"].val, state.scalars["--diagnostic-dir"].val)
			if dir != "" {
				rawExact = append(rawExact, rawTarget{path: filepath.Join(dir, name), kind: NodeDiagHeapProfile})
			} else {
				rawExact = append(rawExact, rawTarget{path: name, kind: NodeDiagHeapProfile})
			}
		}
	}
	if name := state.scalars["--report-filename"].val; name != "" && name != "stdout" && name != "stderr" {
		dir := firstNonEmptyString(state.scalars["--report-directory"].val, state.scalars["--diagnostic-dir"].val)
		if dir != "" {
			rawExact = append(rawExact, rawTarget{path: filepath.Join(dir, name), kind: NodeDiagReport})
		} else {
			rawExact = append(rawExact, rawTarget{path: name, kind: NodeDiagReport})
		}
	}
	if state.boolState["--trace-events-enabled"] || state.scalars["--trace-event-categories"].val != "" {
		if pat := state.scalars["--trace-event-file-pattern"].val; pat != "" {
			if hasNodeTracePlaceholder(pat) {
				rawPatterns = append(rawPatterns, rawTarget{path: pat, kind: NodeDiagTraceEvents})
			} else if !strings.Contains(pat, "${") {
				rawExact = append(rawExact, rawTarget{path: pat, kind: NodeDiagTraceEvents})
			}
		}
	}
	if state.boolState["--prof"] ||
		state.boolState["--log-ic"] ||
		state.boolState["--log-maps"] ||
		state.boolState["--log-code"] ||
		state.boolState["--log-all"] ||
		state.boolState["--log-function-events"] ||
		state.boolState["--log-source-code"] ||
		state.boolState["--log-deopt"] ||
		state.boolState["--log-internal-timer-events"] {
		logfile := "v8.log"
		if sv, hasLogfile := state.scalars["--logfile"]; hasLogfile {
			logfile = sv.val
		}
		if logfile != "" {
			logfilePerIsolate := true
			if v, set := state.boolState["--logfile-per-isolate"]; set {
				logfilePerIsolate = v
			}
			if logfilePerIsolate {
				rawPatterns = append(rawPatterns, rawTarget{path: logfile, kind: NodeDiagV8ProfLog})
			} else {
				rawExact = append(rawExact, rawTarget{path: logfile, kind: NodeDiagV8ProfLog})
			}
		}
	}
	for _, spec := range []struct {
		opt  string
		kind NodeDiagnosticKind
	}{
		{"--redirect-warnings", NodeDiagWarnings},
		{"--tls-keylog", NodeDiagTLSKeylog},
	} {
		if p := state.scalars[spec.opt].val; p != "" {
			rawExact = append(rawExact, rawTarget{path: p, kind: spec.kind})
		}
	}
	if state.boolState["--experimental-webstorage"] {
		if p := state.scalars["--localstorage-file"].val; p != "" {
			rawExact = append(rawExact, rawTarget{path: p, kind: NodeDiagLocalStorage})
		}
	}

	type dedupKey struct {
		rel  string
		kind NodeDiagnosticKind
	}

	var exactOut []NodeDiagnosticOutput
	if len(rawExact) > 0 {
		seen := make(map[dedupKey]bool, len(rawExact))
		exactOut = make([]NodeDiagnosticOutput, 0, len(rawExact))
		for _, item := range rawExact {
			raw := item.path
			if raw == "" || strings.IndexByte(raw, 0) >= 0 {
				continue
			}
			cand := raw
			if !filepath.IsAbs(cand) {
				cand = filepath.Join(absWS, cand)
			}
			rel, ok := workspaceRelFromLexicalPath(cand, absWS, realWS)
			if !ok || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
				continue
			}
			if runstore.IsProtectedCoreStarterPath(rel) {
				continue
			}
			k := dedupKey{rel: rel, kind: item.kind}
			if !seen[k] {
				seen[k] = true
				exactOut = append(exactOut, NodeDiagnosticOutput{RelPath: rel, Kind: item.kind, IsPattern: false})
			}
		}
		sort.Slice(exactOut, func(i, j int) bool {
			if exactOut[i].RelPath != exactOut[j].RelPath {
				return exactOut[i].RelPath < exactOut[j].RelPath
			}
			return exactOut[i].Kind < exactOut[j].Kind
		})
	}

	var patternOut []NodeDiagnosticOutput
	if len(rawPatterns) > 0 {
		seenPat := make(map[dedupKey]bool, len(rawPatterns))
		patternOut = make([]NodeDiagnosticOutput, 0, len(rawPatterns))
		for _, item := range rawPatterns {
			raw := item.path
			if raw == "" || strings.IndexByte(raw, 0) >= 0 {
				continue
			}
			cand := raw
			if !filepath.IsAbs(cand) {
				cand = filepath.Join(absWS, cand)
			}
			rel, ok := workspaceRelFromLexicalPath(cand, absWS, realWS)
			if !ok || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
				continue
			}
			if runstore.IsProtectedCoreStarterPath(rel) {
				continue
			}
			if item.kind == NodeDiagTraceEvents {
				if !hasNodeTracePlaceholder(path.Base(rel)) || hasNodeTracePlaceholder(path.Dir(rel)) {
					continue
				}
			}
			k := dedupKey{rel: rel, kind: item.kind}
			if !seenPat[k] {
				seenPat[k] = true
				patternOut = append(patternOut, NodeDiagnosticOutput{RelPath: rel, Kind: item.kind, IsPattern: true})
			}
		}
		sort.Slice(patternOut, func(i, j int) bool {
			if patternOut[i].RelPath != patternOut[j].RelPath {
				return patternOut[i].RelPath < patternOut[j].RelPath
			}
			return patternOut[i].Kind < patternOut[j].Kind
		})
	}

	return exactOut, patternOut
}

// QwenLauncherDiagnosticOutputs performs pure-static, zero-exec, nonblocking inspection of
// NODE_OPTIONS and the active `qwen` launcher in PATH to return typed diagnostic output targets:
//   - exact: sorted workspace-relative paths of explicitly configured literal Node/V8 diagnostic
//     output files (tagged with their exact NodeDiagnosticKind)
//   - patterns: sorted workspace-relative pattern targets (`--trace-event-file-pattern` templates
//     with `${pid}`/`${rotation}` placeholders and per-isolate `--prof` log targets)
//
// All returned targets resolve strictly inside workDir and never name protected core starter paths.
func QwenLauncherDiagnosticOutputs(env map[string]string, workDir string) ([]NodeDiagnosticOutput, []NodeDiagnosticOutput) {
	if workDir == "" {
		return nil, nil
	}
	var pathEnv, nodeOpts string
	if env == nil {
		pathEnv = os.Getenv("PATH")
		nodeOpts = os.Getenv("NODE_OPTIONS")
	} else {
		var hasPath bool
		pathEnv, hasPath = env["PATH"]
		if !hasPath {
			pathEnv = os.Getenv("PATH")
		}
		nodeOpts = env["NODE_OPTIONS"]
	}

	var state nodeOptionEvalState
	if qwenPath := lookupExecInPATH(pathEnv, "qwen"); qwenPath != "" {
		state = collectQwenLauncherNodeOptionStateFromPath(qwenPath, pathEnv, nodeOpts, 0)
	} else {
		state = parseNodeOptionsOnlyState(nodeOpts)
	}
	return extractNodeDiagnosticOutputs(state, workDir)
}

// QwenLauncherDiagnosticFileRelPaths performs pure-static, zero-exec, nonblocking inspection of
// NODE_OPTIONS and the active `qwen` launcher in PATH to return sorted, slash-normalized
// workspace-relative paths of explicitly configured literal Node diagnostic output files (such as
// `--cpu-prof --cpu-prof-name=...`, `--heap-prof --heap-prof-name=...`, `--report-filename=...`,
// `--prof --no-logfile-per-isolate --logfile=...`, `--redirect-warnings=...`, `--tls-keylog=...`,
// `--localstorage-file=...`) that resolve strictly inside workDir and never name protected core
// starter paths.
func QwenLauncherDiagnosticFileRelPaths(env map[string]string, workDir string) []string {
	exact, _ := QwenLauncherDiagnosticOutputs(env, workDir)
	if len(exact) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(exact))
	out := make([]string, 0, len(exact))
	for _, item := range exact {
		if !seen[item.RelPath] {
			seen[item.RelPath] = true
			out = append(out, item.RelPath)
		}
	}
	return out
}

func memoizedQwenProcessEnvEqualsMode(env map[string]string, absWS, realWS string) func() qwenProcessEnvEqualsMode {
	var (
		resolved bool
		mode     qwenProcessEnvEqualsMode
	)
	return func() qwenProcessEnvEqualsMode {
		if !resolved {
			mode = detectQwenProcessEnvEqualsMode(env, absWS, realWS)
			resolved = true
		}
		return mode
	}
}

// preResolveQwenHomeEnvBootInRoot matches Qwen 0.29.5 preResolveHomeEnvOverrides without mutating
// process env: returns a cloned bootEnv overlaid with bootstrap keys from <globalQwenDir>/.env
// (and ~/.env when QWEN_HOME is unset), following QWEN_HOME redirection once if discovered.
// For any candidate directory inside the pinned workspace root (including external aliases that
// physically resolve inside the workspace), reads are anchored to root and any non-ErrNotExist/
// non-ENOTDIR error (such as EACCES, FIFO, or escaping workspace symlink) is returned in localErr.
// Any named pipe (bare FIFO or symlink-to-FIFO) encountered on an effective bootstrap .env read
// (workspace-local or external) is additionally returned in blockingIOErr.
func preResolveQwenHomeEnvBootInRoot(root *os.Root, absWS, realWS string, procEnv map[string]string) (map[string]string, error, error) {
	bootEnv := cloneEnvMap(procEnv)
	allSet := true
	for _, key := range qwenHomeEnvBootstrapKeys {
		if bootEnv[key] == "" {
			allSet = false
			break
		}
	}

	var blockingErrs []error
	readInto := func(dir string, propagateExternalErr bool) error {
		if dir == "" {
			return nil
		}
		var (
			raw []byte
			err error
		)
		if root != nil {
			rel, inside, rerr := resolveHomeCandidateInWorkspace(root, absWS, realWS, dir, propagateExternalErr)
			if rerr != nil {
				return rerr
			}
			if inside {
				resolvedRel, exists, _, hErr := resolveWorkspaceLocalHomeInRoot(root, absWS, realWS, rel)
				if hErr != nil {
					return hErr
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
				if err != nil {
					if !isPathNotExistOrNotDir(err) {
						if errors.Is(err, tasks.ErrFIFO) {
							blockingErrs = append(blockingErrs, fmt.Errorf("read workspace bootstrap .env in %q: %w", resolvedRel, err))
						} else if lerr := checkLiteralPathLimitInRoot(dirRoot, ".env"); lerr != nil && errors.Is(lerr, tasks.ErrFIFO) {
							blockingErrs = append(blockingErrs, fmt.Errorf("read workspace bootstrap .env in %q: %w", resolvedRel, lerr))
						}
					}
					closeDir()
					if isPathNotExistOrNotDir(err) {
						return nil
					}
					return fmt.Errorf("read workspace bootstrap .env in %q: %w", resolvedRel, err)
				}
				closeDir()
			} else {
				if allSet {
					return nil
				}
				raw, err = readExternalRegularFileFollowingSymlinks(nil, "", filepath.Join(dir, ".env"), maxQwenEnvFileBytes)
				if err != nil {
					if bErr := detectExternalDotEnvFIFO(dir, ".env", err); bErr != nil {
						blockingErrs = append(blockingErrs, bErr)
					}
					return nil
				}
			}
		} else {
			if allSet {
				return nil
			}
			raw, err = readExternalRegularFileFollowingSymlinks(nil, "", filepath.Join(dir, ".env"), maxQwenEnvFileBytes)
			if err != nil {
				if bErr := detectExternalDotEnvFIFO(dir, ".env", err); bErr != nil {
					blockingErrs = append(blockingErrs, bErr)
				}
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
				bootEnv[key] = truncateAtNUL(val)
			}
		}
		return nil
	}

	initialQwenHome := bootEnv["QWEN_HOME"]
	initialQwenDir := resolveGlobalQwenDirFromEnv(bootEnv, absWS)
	if initialQwenDir != "" {
		if err := readInto(initialQwenDir, initialQwenHome != ""); err != nil {
			return bootEnv, err, errors.Join(blockingErrs...)
		}
		if initialQwenHome == "" {
			if parent := filepath.Dir(initialQwenDir); parent != "" && parent != initialQwenDir {
				if err := readInto(parent, false); err != nil {
					return bootEnv, err, errors.Join(blockingErrs...)
				}
			}
		}
	}

	if discovered := bootEnv["QWEN_HOME"]; discovered != "" && discovered != initialQwenHome {
		discoveredDir := resolveGlobalQwenDirFromEnv(bootEnv, absWS)
		if discoveredDir != "" && discoveredDir != initialQwenDir {
			if err := readInto(discoveredDir, true); err != nil {
				return bootEnv, err, errors.Join(blockingErrs...)
			}
		}
	}
	return bootEnv, nil, errors.Join(blockingErrs...)
}

func preResolveQwenHomeEnvBoot(procEnv map[string]string, cwd string) map[string]string {
	bootEnv, _, _ := preResolveQwenHomeEnvBootInRoot(nil, cwd, "", procEnv)
	return bootEnv
}

// loadQwenHomeEnvFallbackInRoot reads fallback environment variables matching Qwen 0.29.5
// getHomeEnvFallbackVars:
//  1. <globalQwenDir>/.env
//  2. Only when QWEN_HOME is unset/empty: <dirname(globalQwenDir)>/.env (~/.env)
//
// First candidate wins for duplicate keys, and keys already set in bootEnv are never overridden.
// Workspace-local .env read errors (other than ErrNotExist/ENOTDIR) are returned in localErr, and
// any named pipe (bare FIFO or symlink-to-FIFO) on an effective candidate is returned in
// blockingIOErr.
func loadQwenHomeEnvFallbackInRoot(root *os.Root, absWS, realWS, globalQwenDir string, bootEnv map[string]string) (map[string]string, error, error) {
	if globalQwenDir == "" {
		return nil, nil, nil
	}
	type homeCandidate struct {
		dir            string
		propagateError bool
	}
	dirs := []homeCandidate{{dir: globalQwenDir, propagateError: bootEnv["QWEN_HOME"] != ""}}
	if bootEnv["QWEN_HOME"] == "" {
		if parent := filepath.Dir(globalQwenDir); parent != "" && parent != globalQwenDir {
			dirs = append(dirs, homeCandidate{dir: parent, propagateError: false})
		}
	}
	out := map[string]string{}
	var blockingErrs []error
	for _, cand := range dirs {
		dir := cand.dir
		var (
			raw []byte
			err error
		)
		if root != nil {
			rel, inside, rerr := resolveHomeCandidateInWorkspace(root, absWS, realWS, dir, cand.propagateError)
			if rerr != nil {
				return out, rerr, errors.Join(blockingErrs...)
			}
			if inside {
				resolvedRel, exists, _, hErr := resolveWorkspaceLocalHomeInRoot(root, absWS, realWS, rel)
				if hErr != nil {
					return out, hErr, errors.Join(blockingErrs...)
				}
				if !exists || resolvedRel == "" {
					continue
				}
				dirRoot, closeDir, oerr := openRealDirInRoot(root, resolvedRel)
				if oerr != nil {
					if isPathNotExistOrNotDir(oerr) {
						continue
					}
					return out, oerr, errors.Join(blockingErrs...)
				}
				raw, err = readBoundedRegularFileInOpenRoot(dirRoot, ".env", maxQwenEnvFileBytes)
				if err != nil {
					if !isPathNotExistOrNotDir(err) {
						if errors.Is(err, tasks.ErrFIFO) {
							blockingErrs = append(blockingErrs, fmt.Errorf("read workspace fallback .env in %q: %w", resolvedRel, err))
						} else if lerr := checkLiteralPathLimitInRoot(dirRoot, ".env"); lerr != nil && errors.Is(lerr, tasks.ErrFIFO) {
							blockingErrs = append(blockingErrs, fmt.Errorf("read workspace fallback .env in %q: %w", resolvedRel, lerr))
						}
					}
					closeDir()
					if isPathNotExistOrNotDir(err) {
						continue
					}
					return out, fmt.Errorf("read workspace fallback .env in %q: %w", resolvedRel, err), errors.Join(blockingErrs...)
				}
				closeDir()
			} else {
				raw, err = readExternalRegularFileFollowingSymlinks(nil, "", filepath.Join(dir, ".env"), maxQwenEnvFileBytes)
				if err != nil {
					if bErr := detectExternalDotEnvFIFO(dir, ".env", err); bErr != nil {
						blockingErrs = append(blockingErrs, bErr)
					}
					continue
				}
			}
		} else {
			raw, err = readExternalRegularFileFollowingSymlinks(nil, "", filepath.Join(dir, ".env"), maxQwenEnvFileBytes)
			if err != nil {
				if bErr := detectExternalDotEnvFIFO(dir, ".env", err); bErr != nil {
					blockingErrs = append(blockingErrs, bErr)
				}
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
	return out, nil, errors.Join(blockingErrs...)
}

func loadQwenHomeEnvFallback(globalQwenDir string, bootEnv map[string]string) map[string]string {
	out, _, _ := loadQwenHomeEnvFallbackInRoot(nil, "", "", globalQwenDir, bootEnv)
	return out
}

// resolveQwenEnvVarsWithEnvAndModeTracked interpolates $VAR and ${VAR} references in a Qwen
// settings string matching Qwen 0.29.5 resolveEnvVarsInString under Node 22: skipping protected
// session/broker/daemon tokens (on both raw and resolved process-env base keys), checking homeEnv
// by exact JS property name, checking bootEnv with Node 22 process.env read (getenv) semantics
// using the lazily supplied libc '='-in-key mode (only invoked when the NUL-truncated varName
// contains '='), and preserving unset placeholders verbatim. Reports ambiguous=true iff mode is
// qwenEnvEqualsUnknown and glibc vs musl would diverge on an interpolated reference.
func resolveQwenEnvVarsWithEnvAndModeTracked(s string, bootEnv, homeEnv map[string]string, getMode func() qwenProcessEnvEqualsMode) (string, bool) {
	if !strings.Contains(s, "$") {
		return s, false
	}
	ambiguous := false
	resolved := qwenEnvVarPattern.ReplaceAllStringFunc(s, func(match string) string {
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
		mode := qwenEnvEqualsReject
		truncated := truncateAtNUL(varName)
		if eq := strings.IndexByte(truncated, '='); eq > 0 {
			if qwenProtectedEnvVars[strings.ToUpper(truncated[:eq])] {
				return match
			}
			if getMode != nil {
				mode = getMode()
			} else {
				mode = qwenEnvEqualsUnknown
			}
		}
		baseKey, val, ok, amb := lookupNodeProcessEnvReadWithMode(bootEnv, varName, mode)
		if qwenProtectedEnvVars[strings.ToUpper(baseKey)] {
			return match
		}
		if amb {
			ambiguous = true
			return match
		}
		if ok {
			return val
		}
		return match
	})
	return resolved, ambiguous
}

func resolveQwenEnvVarsWithEnvAndMode(s string, bootEnv, homeEnv map[string]string, getMode func() qwenProcessEnvEqualsMode) string {
	resolved, _ := resolveQwenEnvVarsWithEnvAndModeTracked(s, bootEnv, homeEnv, getMode)
	return resolved
}

// resolveQwenEnvVarsWithEnv interpolates $VAR and ${VAR} references using lazy runtime detection
// of the active Node binary's libc '='-in-key getenv behavior.
func resolveQwenEnvVarsWithEnv(s string, bootEnv, homeEnv map[string]string) string {
	return resolveQwenEnvVarsWithEnvAndMode(s, bootEnv, homeEnv, memoizedQwenProcessEnvEqualsMode(bootEnv, "", ""))
}

func resolveQwenEnvVars(s string, homeEnv map[string]string) string {
	return resolveQwenEnvVarsWithEnv(s, snapshotProcessEnv(), homeEnv)
}

func canonicalQwenTrustPath(p, cwd string) string {
	resolved := joinUncleanedPath(cwd, p)
	if resolved == "" {
		return ""
	}
	cleanResolved := filepath.Clean(resolved)
	if canon, ok, err := resolveTrustRealpathInRoot(nil, "", "", cleanResolved); err == nil && ok && canon != "" {
		return canon
	}
	return cleanResolved
}

func canonicalQwenTrustPathInRoot(root *os.Root, absWS, realWS, p, cwd string) (string, error) {
	if root == nil || (absWS == "" && realWS == "") {
		return canonicalQwenTrustPath(p, cwd), nil
	}
	if p == "" {
		return "", nil
	}
	resolved := joinUncleanedPath(cwd, p)
	if resolved == "" {
		return "", nil
	}
	// Match Node.js fs.realpathSync (called by Qwen 0.29.5 getPathComparisonVariants in
	// chunk-IDXJIDME.js): lexically normalize via path.resolve BEFORE resolving symlinks,
	// and apply lexical path.resolve(previous, linkTarget) on symlink targets while keeping
	// workspace traversal anchored to root and propagating workspace root identity errors.
	cleanResolved := filepath.Clean(resolved)
	canon, ok, err := resolveTrustRealpathInRoot(root, absWS, realWS, cleanResolved)
	if err != nil {
		return "", err
	}
	if ok && canon != "" {
		return canon, nil
	}
	return cleanResolved, nil
}

// resolveTrustRealpathInRoot mirrors Node.js fs.realpathSync for Qwen trust-path comparison:
// it walks components left-to-right (up to maxWorkspaceSymlinkHops), verifies symlink targets
// exist in kernel order (matching Node's binding.stat(base)), and then applies Node's lexical
// path.resolve(previous, linkTarget) + path.resolve(resolvedLink, suffix) before restarting.
// Workspace-local components stay strictly anchored to root (*os.Root) with directory identity
// checks, and re-entry from external aliases into absWS/realWS verifies os.SameFile against root.
func resolveTrustRealpathInRoot(root *os.Root, absWS, realWS, startPath string) (string, bool, error) {
	if startPath == "" {
		return "", false, nil
	}
	curPath := filepath.Clean(startPath)
	if !filepath.IsAbs(curPath) {
		if abs, err := filepath.Abs(curPath); err == nil && abs != "" {
			curPath = filepath.Clean(abs)
		}
	}
	canonBase := realWS
	if canonBase == "" {
		canonBase = absWS
	}
	verifyRootIdentity := func(base, alias string) error {
		if root == nil || base == "" {
			return nil
		}
		rootSt, rerr := root.Stat(".")
		if rerr != nil {
			return rerr
		}
		wsSt, werr := os.Stat(base)
		if werr != nil {
			return werr
		}
		if !os.SameFile(rootSt, wsSt) {
			return fmt.Errorf("workspace root identity mismatch for external alias %q", alias)
		}
		return nil
	}
	hops := 0
	for {
		curPath = filepath.Clean(curPath)
		if root != nil && (absWS != "" || realWS != "") {
			if matchExactWorkspaceBase(curPath, absWS) || (realWS != "" && matchExactWorkspaceBase(curPath, realWS)) {
				return canonBase, true, nil
			}
			var (
				relRaw     string
				isLocalRel bool
			)
			if stripped, ok := stripUncleanedWorkspacePrefix(curPath, absWS); ok {
				relRaw = stripped
				isLocalRel = true
			} else if realWS != "" && realWS != absWS {
				if stripped, ok := stripUncleanedWorkspacePrefix(curPath, realWS); ok {
					relRaw = stripped
					isLocalRel = true
				}
			}
			if isLocalRel {
				nextPath, resolvedCanon, done, ok, err := stepTrustRealpathInPinnedRoot(root, absWS, realWS, canonBase, splitOSPathSegments(relRaw), &hops)
				if err != nil {
					return "", false, err
				}
				if done {
					return resolvedCanon, ok, nil
				}
				curPath = nextPath
				continue
			}
		}
		nextPath, resolvedCanon, done, ok, err := stepTrustRealpathExternal(root, absWS, realWS, curPath, &hops, verifyRootIdentity)
		if err != nil {
			return "", false, err
		}
		if done {
			return resolvedCanon, ok, nil
		}
		curPath = nextPath
	}
}

func stepTrustRealpathInPinnedRoot(root *os.Root, absWS, realWS, canonBase string, segs []string, hops *int) (nextPath, resolvedCanon string, done, ok bool, err error) {
	var (
		stack     []string
		openRoots []*os.Root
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

	for i := 0; i < len(segs); i++ {
		comp := segs[i]
		if comp == "" || comp == "." {
			continue
		}
		cr := curRoot()
		st, lerr := cr.Lstat(comp)
		if lerr != nil {
			return "", "", true, false, nil
		}
		if st.Mode()&os.ModeSymlink != 0 {
			*hops++
			if *hops > maxWorkspaceSymlinkHops {
				return "", "", true, false, nil
			}
			// Match Node fs.realpathSync's binding.stat(base) before readlink: verify the symlink
			// resolves to an existing entry in kernel order while keeping traversal anchored to root.
			linkSegs := make([]string, 0, len(stack)+1)
			linkSegs = append(linkSegs, stack...)
			linkSegs = append(linkSegs, comp)
			checkRes, cerr := resolvePathInPinnedRoot(root, absWS, realWS, linkSegs, false)
			if cerr != nil {
				if strings.Contains(cerr.Error(), "changed during resolution") {
					return "", "", true, false, cerr
				}
				return "", "", true, false, nil
			}
			if checkRes.escaped {
				if checkRes.escapedPath == "" {
					return "", "", true, false, nil
				}
				reentryRel, inside, exists, reErr := resolveExternalPathIntoWorkspaceWithExists(root, absWS, realWS, checkRes.escapedPath, false)
				if reErr != nil {
					return "", "", true, false, reErr
				}
				if inside {
					if !exists {
						return "", "", true, false, nil
					}
					if reentryRel != "" && reentryRel != "." {
						reCheck, rcErr := resolvePathInPinnedRoot(root, absWS, realWS, splitSlashRelSegments(reentryRel), false)
						if rcErr != nil {
							if strings.Contains(rcErr.Error(), "changed during resolution") {
								return "", "", true, false, rcErr
							}
							return "", "", true, false, nil
						}
						if reCheck.escaped || reCheck.brokenMissing || reCheck.notDir || !reCheck.exists {
							return "", "", true, false, nil
						}
					} else if _, serr := root.Stat("."); serr != nil {
						return "", "", true, false, nil
					}
				} else {
					if _, serr := os.Stat(checkRes.escapedPath); serr != nil {
						return "", "", true, false, nil
					}
				}
			} else if checkRes.brokenMissing || checkRes.notDir || !checkRes.exists {
				return "", "", true, false, nil
			}

			linkTarget, rerr := cr.Readlink(comp)
			if rerr != nil || linkTarget == "" {
				return "", "", true, false, nil
			}
			previous := canonBase
			if len(stack) > 0 {
				previous = filepath.Join(canonBase, filepath.Join(stack...))
			}
			var resolvedLink string
			if filepath.IsAbs(linkTarget) {
				resolvedLink = filepath.Clean(linkTarget)
			} else {
				resolvedLink = filepath.Clean(filepath.Join(previous, linkTarget))
			}
			next := resolvedLink
			if i+1 < len(segs) {
				next = filepath.Clean(filepath.Join(resolvedLink, filepath.Join(segs[i+1:]...)))
			}
			return next, "", false, false, nil
		}
		if st.IsDir() {
			if i+1 < len(segs) {
				nextRoot, oerr := cr.OpenRoot(comp)
				if oerr != nil {
					return "", "", true, false, nil
				}
				nextSt, serr := nextRoot.Stat(".")
				if serr != nil {
					_ = nextRoot.Close()
					return "", "", true, false, nil
				}
				if !os.SameFile(st, nextSt) {
					_ = nextRoot.Close()
					return "", "", true, false, fmt.Errorf("workspace directory component %q changed during resolution", comp)
				}
				stack = append(stack, comp)
				openRoots = append(openRoots, nextRoot)
			} else {
				stack = append(stack, comp)
			}
			continue
		}
		if i+1 < len(segs) {
			return "", "", true, false, nil
		}
		stack = append(stack, comp)
	}
	if len(stack) == 0 {
		return "", canonBase, true, true, nil
	}
	return "", filepath.Clean(filepath.Join(canonBase, filepath.Join(stack...))), true, true, nil
}

func stepTrustRealpathExternal(root *os.Root, absWS, realWS, curPath string, hops *int, verifyRootIdentity func(base, alias string) error) (nextPath, resolvedCanon string, done, ok bool, err error) {
	vol := filepath.VolumeName(curPath)
	rootPrefix := vol
	if len(curPath) > len(vol) && os.IsPathSeparator(curPath[len(vol)]) {
		rootPrefix = curPath[:len(vol)+1]
	}
	if rootPrefix == "" {
		return "", "", true, false, nil
	}
	if runtime.GOOS == "windows" {
		if _, lerr := os.Lstat(rootPrefix); lerr != nil {
			return "", "", true, false, nil
		}
	}
	rest := curPath[len(rootPrefix):]
	segs := splitOSPathSegments(rest)
	current := rootPrefix
	for i := 0; i < len(segs); i++ {
		comp := segs[i]
		if comp == "" || comp == "." {
			continue
		}
		previous := current
		base := filepath.Join(previous, comp)
		st, lerr := os.Lstat(base)
		if lerr != nil {
			return "", "", true, false, nil
		}
		if st.Mode()&os.ModeSymlink != 0 {
			*hops++
			if *hops > maxWorkspaceSymlinkHops {
				return "", "", true, false, nil
			}
			if _, serr := os.Stat(base); serr != nil {
				return "", "", true, false, nil
			}
			linkTarget, rerr := os.Readlink(base)
			if rerr != nil || linkTarget == "" {
				return "", "", true, false, nil
			}
			var resolvedLink string
			if filepath.IsAbs(linkTarget) {
				resolvedLink = filepath.Clean(linkTarget)
			} else {
				resolvedLink = filepath.Clean(filepath.Join(previous, linkTarget))
			}
			next := resolvedLink
			if i+1 < len(segs) {
				next = filepath.Clean(filepath.Join(resolvedLink, filepath.Join(segs[i+1:]...)))
			}
			if root != nil {
				matchedBase := ""
				if matchExactWorkspaceBase(next, absWS) {
					matchedBase = absWS
				} else if realWS != "" && matchExactWorkspaceBase(next, realWS) {
					matchedBase = realWS
				} else if _, inside := stripUncleanedWorkspacePrefix(next, absWS); inside {
					matchedBase = absWS
				} else if realWS != "" {
					if _, inside := stripUncleanedWorkspacePrefix(next, realWS); inside {
						matchedBase = realWS
					}
				}
				if matchedBase != "" {
					if verr := verifyRootIdentity(matchedBase, curPath); verr != nil {
						return "", "", true, false, verr
					}
				}
			}
			return next, "", false, false, nil
		}
		if !st.IsDir() && i+1 < len(segs) {
			return "", "", true, false, nil
		}
		current = base
		if root != nil && i+1 < len(segs) {
			if matchExactWorkspaceBase(current, absWS) || (realWS != "" && matchExactWorkspaceBase(current, realWS)) {
				if verr := verifyRootIdentity(current, curPath); verr != nil {
					return "", "", true, false, verr
				}
				return filepath.Clean(filepath.Join(current, filepath.Join(segs[i+1:]...))), "", false, false, nil
			}
		}
	}
	finalPath := filepath.Clean(current)
	if root != nil && (matchExactWorkspaceBase(finalPath, absWS) || (realWS != "" && matchExactWorkspaceBase(finalPath, realWS))) {
		if verr := verifyRootIdentity(finalPath, curPath); verr != nil {
			return "", "", true, false, verr
		}
	}
	return "", finalPath, true, true, nil
}

// qwenTrustPathDepth matches Qwen 0.29.5 pathDepth (chunk-EIPLDYEY.js): counts non-empty
// path components relative to the filesystem root.
func qwenTrustPathDepth(p string) int {
	clean := filepath.Clean(p)
	vol := filepath.VolumeName(clean)
	rest := strings.TrimLeft(clean[len(vol):], `/\`)
	if rest == "" || rest == "." {
		return 0
	}
	depth := 0
	for _, seg := range splitOSPathSegments(rest) {
		if seg != "" {
			depth++
		}
	}
	return depth
}

// qwenTrustPathVariantsInRoot mirrors Qwen 0.29.5 getPathComparisonVariants (chunk-IDXJIDME.js):
//   const variants = new Set([path.normalize(path.resolve(rawPath))]);
//   try { variants.add(path.normalize(fs.realpathSync(rawPath))); } catch {}
// Because Node.js fs.realpathSync lexically normalizes via path.resolve BEFORE resolving
// symlinks, we normalize lexically first and then resolve symlinks strictly on that normalized
// path (with workspace-local resolution anchored to root and propagating root identity errors).
func qwenTrustPathVariantsInRoot(root *os.Root, absWS, realWS, rawPath, cwd string) ([]string, error) {
	var variants []string
	addVariant := func(v string) {
		if v == "" {
			return
		}
		clean := filepath.Clean(v)
		for _, existing := range variants {
			if existing == clean {
				return
			}
		}
		variants = append(variants, clean)
	}
	var lex string
	if rawPath == "" {
		// Match Node.js path.resolve(cwd, "") == cwd (Qwen 0.29.5 getPathComparisonVariants).
		lex = cwd
		if lex == "" {
			if wd, err := os.Getwd(); err == nil && wd != "" {
				lex = wd
			}
		}
	} else {
		lex = joinUncleanedPath(cwd, rawPath)
	}
	if lex == "" {
		return nil, nil
	}
	lex = filepath.Clean(lex)
	addVariant(lex)
	canon, err := canonicalQwenTrustPathInRoot(root, absWS, realWS, lex, "")
	if err != nil {
		return nil, err
	}
	addVariant(canon)
	return variants, nil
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

func evalQwenWorkspaceTrustInRoot(root *os.Root, absWS, realWS, targetDir, trustBaseCWD, globalDir string, folderTrustEnabled bool, env map[string]string) (qwenTrustDecision, error, error) {
	if targetDir == "" {
		return qwenTrustUndecided, nil, nil
	}
	if !folderTrustEnabled {
		return qwenTrustAllowed, nil, nil
	}
	baseCWD := trustBaseCWD
	if baseCWD == "" {
		baseCWD = targetDir
	}
	var (
		raw       []byte
		err       error
		localRead bool
		localErr  error
	)
	if envPath := env["QWEN_CODE_TRUSTED_FOLDERS_PATH"]; envPath != "" {
		if root != nil {
			var (
				class   wsPathClass
				readErr error
			)
			raw, class, readErr = readWorkspaceLiteralFileInRoot(root, absWS, realWS, envPath, maxQwenSettingsFileBytes)
			switch class {
			case wsPathLocalAbsent, wsPathLocalNotDir:
				if readErr != nil && !isPathNotExistOrNotDir(readErr) {
					wrapped := fmt.Errorf("read workspace trustedFolders override %q: %w", envPath, readErr)
					if errors.Is(readErr, tasks.ErrFIFO) {
						return qwenTrustUndecided, wrapped, wrapped
					}
					return qwenTrustUndecided, wrapped, nil
				}
				return qwenTrustUndecided, nil, nil
			case wsPathLocalFound:
				if readErr != nil {
					if isPathNotExistOrNotDir(readErr) {
						return qwenTrustUndecided, nil, nil
					}
					wrapped := fmt.Errorf("read workspace trustedFolders override %q: %w", envPath, readErr)
					if errors.Is(readErr, tasks.ErrFIFO) {
						return qwenTrustUndecided, wrapped, wrapped
					}
					if lerr := checkLiteralPathLimitInRoot(root, envPath); lerr != nil && errors.Is(lerr, tasks.ErrFIFO) {
						return qwenTrustUndecided, wrapped, fmt.Errorf("read trustedFolders override %q: %w", envPath, lerr)
					}
					return qwenTrustUndecided, wrapped, nil
				}
				localRead = true
			default:
				if readErr != nil {
					if lerr := checkLiteralPathLimitInRoot(root, envPath); lerr != nil && errors.Is(lerr, tasks.ErrFIFO) {
						return qwenTrustUndecided, readErr, fmt.Errorf("read trustedFolders override %q: %w", envPath, lerr)
					}
					return qwenTrustUndecided, readErr, nil
				}
			}
		}
		if !localRead {
			checkPath := envPath
			if root == nil && !filepath.IsAbs(envPath) {
				checkPath = joinUncleanedPath(baseCWD, envPath)
			}
			if lerr := checkLiteralPathLimitInRoot(root, checkPath); lerr != nil && errors.Is(lerr, tasks.ErrFIFO) {
				return qwenTrustUndecided, nil, fmt.Errorf("read trustedFolders override %q: %w", envPath, lerr)
			}
			tfPath := joinUncleanedPath(baseCWD, envPath)
			if tfPath == "" {
				return qwenTrustUndecided, nil, nil
			}
			if root != nil && !filepath.IsAbs(envPath) && baseCWD == absWS {
				raw, err = readExternalRegularFileFollowingSymlinks(root, envPath, tfPath, maxQwenSettingsFileBytes)
			} else {
				raw, err = readExternalRegularFileFollowingSymlinks(nil, "", tfPath, maxQwenSettingsFileBytes)
			}
		}
	} else {
		if globalDir == "" {
			return qwenTrustUndecided, nil, nil
		}
		tfDefault := filepath.Join(globalDir, "trustedFolders.json")
		if root != nil {
			var readErr error
			raw, localRead, readErr = readWorkspaceHomeFileInRoot(root, absWS, realWS, globalDir, "trustedFolders.json", maxQwenSettingsFileBytes, env["QWEN_HOME"] != "")
			if localRead {
				if readErr != nil {
					if isPathNotExistOrNotDir(readErr) {
						return qwenTrustUndecided, nil, nil
					}
					wrapped := fmt.Errorf("read workspace trustedFolders.json: %w", readErr)
					if errors.Is(readErr, tasks.ErrFIFO) {
						return qwenTrustUndecided, wrapped, wrapped
					}
					if lerr := checkLiteralPathLimitInRoot(nil, tfDefault); lerr != nil && errors.Is(lerr, tasks.ErrFIFO) {
						return qwenTrustUndecided, wrapped, fmt.Errorf("read trustedFolders %q: %w", tfDefault, lerr)
					}
					return qwenTrustUndecided, wrapped, nil
				}
			} else if readErr != nil {
				return qwenTrustUndecided, readErr, nil
			}
		}
		if !localRead {
			if lerr := checkLiteralPathLimitInRoot(nil, tfDefault); lerr != nil && errors.Is(lerr, tasks.ErrFIFO) {
				return qwenTrustUndecided, nil, fmt.Errorf("read trustedFolders %q: %w", tfDefault, lerr)
			}
			raw, err = readExternalRegularFileFollowingSymlinks(nil, "", tfDefault, maxQwenSettingsFileBytes)
		}
	}
	if err != nil {
		if errors.Is(err, tasks.ErrFIFO) {
			return qwenTrustUndecided, localErr, err
		}
		return qwenTrustUndecided, localErr, nil
	}
	clean, serr := sanitizeJSONC(raw)
	if serr != nil {
		return qwenTrustUndecided, nil, nil
	}
	var rules map[string]json.RawMessage
	if err := json.Unmarshal(clean, &rules); err != nil {
		return qwenTrustUndecided, nil, nil
	}
	locationVariants, locErr := qwenTrustPathVariantsInRoot(root, absWS, realWS, targetDir, "")
	if locErr != nil {
		return qwenTrustUndecided, locErr, nil
	}
	if len(locationVariants) == 0 {
		return qwenTrustUndecided, nil, nil
	}
	bestDepth := -1
	bestMatched := false
	bestTrusted := false
	for rulePath, rawVal := range rules {
		var level string
		if err := json.Unmarshal(rawVal, &level); err != nil {
			continue
		}
		var (
			effectiveRulePath string
			trusted           bool
		)
		// Match Qwen 0.29.5 buildTrustPrecedenceRules (chunk-EIPLDYEY.js): compare the
		// raw trust-level string exactly without whitespace trimming and ignore unknown values.
		switch level {
		case "TRUST_FOLDER":
			effectiveRulePath = rulePath
			trusted = true
		case "TRUST_PARENT":
			// Match Qwen 0.29.5 buildTrustPrecedenceRules (chunk-EIPLDYEY.js): apply
			// path.dirname to the rule path as written BEFORE resolving comparison variants.
			effectiveRulePath = nodePathDirname(rulePath)
			trusted = true
		case "DO_NOT_TRUST":
			effectiveRulePath = rulePath
			trusted = false
		default:
			continue
		}
		ruleVariants, rerr := qwenTrustPathVariantsInRoot(root, absWS, realWS, effectiveRulePath, baseCWD)
		if rerr != nil {
			return qwenTrustUndecided, rerr, nil
		}
		if len(ruleVariants) == 0 {
			continue
		}
		deepestMatch := -1
		for _, locVar := range locationVariants {
			for _, ruleVar := range ruleVariants {
				if pathWithinOrEqual(locVar, ruleVar) {
					if d := qwenTrustPathDepth(ruleVar); d > deepestMatch {
						deepestMatch = d
					}
				}
			}
		}
		if deepestMatch < 0 {
			continue
		}
		if deepestMatch > bestDepth || (deepestMatch == bestDepth && !trusted && bestTrusted) {
			bestDepth = deepestMatch
			bestMatched = true
			bestTrusted = trusted
		}
	}
	if !bestMatched {
		return qwenTrustUndecided, nil, nil
	}
	if bestTrusted {
		return qwenTrustAllowed, nil, nil
	}
	return qwenTrustDenied, nil, nil
}

func evalQwenWorkspaceTrustWithEnv(targetDir, trustBaseCWD, globalDir string, folderTrustEnabled bool, env map[string]string) qwenTrustDecision {
	dec, _, _ := evalQwenWorkspaceTrustInRoot(nil, "", "", targetDir, trustBaseCWD, globalDir, folderTrustEnabled, env)
	return dec
}

func isQwenWorkspaceTrustedWithEnv(workspaceDir, globalDir string, folderTrustEnabled bool, env map[string]string) bool {
	return evalQwenWorkspaceTrustWithEnv(workspaceDir, workspaceDir, globalDir, folderTrustEnabled, env) == qwenTrustAllowed
}

// buildEffectiveQwenEnvOverlay matches Qwen 0.29.5 loadEnvironment / findEnvFiles / parseEnvFiles
// without mutating process env: discovers trusted workspace .env files and user-level home .env
// files, applies bounded regular-file reads and Qwen's security/exclusion rules, then overlays
// settings.env, returning only the file/settings-sourced overlay keys (first source wins).
// All workspace-local existence checks and reads route strictly through root, and any
// non-ErrNotExist/non-ENOTDIR lookup or read error is returned in localErr. Any named pipe
// (bare FIFO or symlink-to-FIFO) encountered on an effective dotenv or trust read is returned in
// blockingIOErr.
// isQwenEnvVarExcluded matches Qwen 0.29.5 canApplyParsedEnvKey:
//
//	const excludedVars = settings?.advanced?.excludedEnvVars || DEFAULT_EXCLUDED_ENV_VARS;
//	excludedVars.includes(key)
//
// Non-nil arrays use exact string-element membership, non-empty strings use JS
// String.prototype.includes (substring match), and falsy/unset values fall back
// to qwenDefaultExcludedEnvVars.
func isQwenEnvVarExcluded(cfg QwenSettings, key string) bool {
	if cfg.Advanced.ExcludedEnvVars != nil {
		return slices.Contains(cfg.Advanced.ExcludedEnvVars, key)
	}
	if cfg.Advanced.excludedEnvVarsString != "" {
		return strings.Contains(cfg.Advanced.excludedEnvVarsString, key)
	}
	return slices.Contains(qwenDefaultExcludedEnvVars, key)
}

func buildEffectiveQwenEnvOverlay(root *os.Root, absWS, realWS string, cfg QwenSettings, workspaceDir, globalQwenDir string, folderTrustEnabled, workspaceTrusted bool, procEnv, bootEnv map[string]string) (map[string]string, []string, error, error, error) {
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
	var localErrs []error
	var blockingErrs []error
	seen := map[string]bool{}
	realStartDir := ""
	if workspaceDir != "" {
		var rerr error
		realStartDir, rerr = canonicalQwenTrustPathInRoot(root, absWS, realWS, workspaceDir, "")
		if rerr != nil {
			localErrs = append(localErrs, rerr)
		}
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
		dec, terr, tblock := evalQwenWorkspaceTrustInRoot(root, absWS, realWS, wsCandidate, workspaceDir, globalQwenDir, folderTrustEnabled, bootEnv)
		if terr != nil {
			localErrs = append(localErrs, terr)
		}
		if tblock != nil {
			blockingErrs = append(blockingErrs, tblock)
		}
		return dec != qwenTrustDenied
	}

	pushCandidate := func(filePath string) bool {
		if filePath == "" {
			return false
		}
		normalized := filepath.Clean(filePath)
		if seen[normalized] {
			return false
		}
		if root != nil {
			dirPath := filepath.Dir(normalized)
			leaf := filepath.Base(normalized)
			isGlobalCand := cleanGlobalDir != "" && dirPath == cleanGlobalDir && bootEnv["QWEN_HOME"] != ""
			dirRel, inside, rerr := resolveHomeCandidateInWorkspace(root, absWS, realWS, dirPath, isGlobalCand)
			if rerr != nil {
				localErrs = append(localErrs, rerr)
				return false
			}
			if inside {
				resolvedRel, exists, _, hErr := resolveWorkspaceLocalHomeInRoot(root, absWS, realWS, dirRel)
				if hErr != nil {
					localErrs = append(localErrs, hErr)
					return false
				}
				if !exists || resolvedRel == "" {
					return false
				}
				dirRoot, closeDir, oerr := openRealDirInRoot(root, resolvedRel)
				if oerr != nil {
					if !isPathNotExistOrNotDir(oerr) {
						localErrs = append(localErrs, oerr)
					}
					return false
				}
				_, lerr := dirRoot.Lstat(leaf)
				closeDir()
				if lerr != nil {
					if !isPathNotExistOrNotDir(lerr) {
						localErrs = append(localErrs, fmt.Errorf("stat workspace env file %q: %w", joinWorkspaceRel(resolvedRel, leaf), lerr))
					}
					return false
				}
			} else {
				if _, err := os.Stat(normalized); err != nil {
					return false
				}
			}
		} else {
			if _, err := os.Stat(normalized); err != nil {
				return false
			}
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

	var overlayLoadErr error
	for _, envPath := range found {
		var (
			raw []byte
			err error
		)
		if root != nil {
			dirPath := filepath.Dir(envPath)
			isGlobalCand := cleanGlobalDir != "" && dirPath == cleanGlobalDir && bootEnv["QWEN_HOME"] != ""
			dirRel, inside, rerr := resolveHomeCandidateInWorkspace(root, absWS, realWS, dirPath, isGlobalCand)
			if rerr != nil {
				localErrs = append(localErrs, rerr)
				continue
			}
			if inside {
				resolvedRel, exists, _, hErr := resolveWorkspaceLocalHomeInRoot(root, absWS, realWS, dirRel)
				if hErr != nil {
					localErrs = append(localErrs, hErr)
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
				leaf := filepath.Base(envPath)
				raw, err = readBoundedRegularFileInOpenRoot(dirRoot, leaf, maxQwenEnvFileBytes)
				if err != nil {
					if !isPathNotExistOrNotDir(err) {
						wrapped := fmt.Errorf("read workspace env file %q: %w", joinWorkspaceRel(resolvedRel, leaf), err)
						localErrs = append(localErrs, wrapped)
						if errors.Is(err, tasks.ErrFIFO) {
							blockingErrs = append(blockingErrs, wrapped)
						} else if lerr := checkLiteralPathLimitInRoot(dirRoot, leaf); lerr != nil && errors.Is(lerr, tasks.ErrFIFO) {
							blockingErrs = append(blockingErrs, fmt.Errorf("read workspace env file %q: %w", joinWorkspaceRel(resolvedRel, leaf), lerr))
						}
					}
					closeDir()
					continue
				}
				closeDir()
			} else {
				leaf := filepath.Base(envPath)
				raw, err = readExternalRegularFileFollowingSymlinks(nil, "", filepath.Join(dirPath, leaf), maxQwenEnvFileBytes)
				if err != nil {
					if bErr := detectExternalDotEnvFIFO(dirPath, leaf, err); bErr != nil {
						blockingErrs = append(blockingErrs, bErr)
					}
					continue
				}
			}
		} else {
			dirPath := filepath.Dir(envPath)
			leaf := filepath.Base(envPath)
			raw, err = readExternalRegularFileFollowingSymlinks(nil, "", filepath.Join(dirPath, leaf), maxQwenEnvFileBytes)
			if err != nil {
				if bErr := detectExternalDotEnvFIFO(dirPath, leaf, err); bErr != nil {
					blockingErrs = append(blockingErrs, bErr)
				}
				continue
			}
		}
		if overlayLoadErr != nil {
			continue
		}
		parsed := parseQwenDotEnv(raw)
		isHomeScoped := userLevelPaths[envPath]
		isQwenScoped := isHomeScoped || filepath.Base(filepath.Dir(envPath)) == ".qwen"
		for key, val := range parsed {
			if isQwenLoaderEnvKey(key) || isQwenPrivateProvenanceEnvKey(key) {
				continue
			}
			if !isHomeScoped && isQwenHardcodedProjectEnvExclusion(key) {
				continue
			}
			if !isQwenScoped {
				if cfg.Advanced.excludedEnvVarsInvalid {
					overlayLoadErr = fmt.Errorf("qwen settings advanced.excludedEnvVars has unsupported truthy type (excludedVars.includes is not a function)")
					break
				}
				if isQwenEnvVarExcluded(cfg, key) {
					continue
				}
			}
			if qwenProtectedEnvVars[strings.ToUpper(key)] {
				continue
			}
			existing, has := overlay[key]
			isEffectivelyUnset := !has || (existing == "" && !keepsEmptyHomeEnvValue(key))
			if isEffectivelyUnset {
				overlay[key] = truncateAtNUL(val)
			}
		}
	}

	if overlayLoadErr != nil {
		return nil, found, errors.Join(localErrs...), errors.Join(blockingErrs...), overlayLoadErr
	}

	var envKeys []string
	if len(cfg.envOrder) > 0 {
		envKeys = cfg.envOrder
	} else if len(cfg.Env) > 0 {
		envKeys = make([]string, 0, len(cfg.Env))
		for k := range cfg.Env {
			envKeys = append(envKeys, k)
		}
		sort.Strings(envKeys)
	}
	for _, key := range envKeys {
		val, ok := cfg.Env[key]
		if !ok {
			continue
		}
		if isQwenLoaderEnvKey(key) || isQwenReloadExcludedKey(key) || isQwenHardcodedProjectEnvExclusion(key) {
			continue
		}
		envKey, validKey := normalizeNodeProcessEnvWriteKey(key)
		if !validKey {
			continue
		}
		if qwenProtectedEnvVars[strings.ToUpper(envKey)] {
			continue
		}
		existing, has := overlay[envKey]
		if !has || existing == "" {
			overlay[envKey] = truncateAtNUL(val)
		}
	}

	return overlay, found, errors.Join(localErrs...), errors.Join(blockingErrs...), nil
}

var errOperatorNotDir = errors.New("not a directory")

func isPathNotExistOrNotDir(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, errOperatorNotDir)
}

func isOperatorNotDirErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, errOperatorNotDir) || (!errors.Is(err, os.ErrNotExist) && isPathNotExistOrNotDir(err))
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

func isLowerHexString(s string, exactLen int) bool {
	if len(s) != exactLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// isCanonicalDecimalPID reports whether s is a canonical positive decimal PID (1 to 10 ASCII
// digits with no leading zero: [1-9][0-9]{0,9}), matching Node.js `${process.pid}`.
func isCanonicalDecimalPID(s string) bool {
	if len(s) < 1 || len(s) > 10 {
		return false
	}
	if s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isLowerUUIDv4 reports whether s matches Node.js crypto.randomUUID() lowercase RFC 4122 UUIDv4
// format: xxxxxxxx-xxxx-4xxx-[89ab]xxx-xxxxxxxxxxxx.
func isLowerUUIDv4(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if i == 14 {
			if c != '4' {
				return false
			}
			continue
		}
		if i == 19 {
			if c != '8' && c != '9' && c != 'a' && c != 'b' {
				return false
			}
			continue
		}
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

const (
	qwenGitHex3Glob   = "[0-9a-f][0-9a-f][0-9a-f]"
	qwenGitHex4Glob   = "[0-9a-f][0-9a-f][0-9a-f][0-9a-f]"
	qwenGitHex8Glob   = qwenGitHex4Glob + qwenGitHex4Glob
	qwenGitHex12Glob  = qwenGitHex4Glob + qwenGitHex4Glob + qwenGitHex4Glob
	qwenGitUUIDv4Glob = qwenGitHex8Glob + "-" + qwenGitHex4Glob + "-4" + qwenGitHex3Glob + "-[89ab]" + qwenGitHex3Glob + "-" + qwenGitHex12Glob
)

// IsQwenSensitiveConfigFileName reports whether name matches an exact Qwen Code 0.29.5 config,
// dotenv, credential cache, atomic-write temporary file (NORCJQQK: <base>.<12 lower hex>.tmp;
// UI3H4NK4: oauth_creds.json.tmp.<canonical-pid>.<uuidv4>), or lock entry (<base>.lock,
// oauth_creds.lock, oauth_creds.lock.stale.<uuidv4>) under a Qwen home directory. Unrelated
// same-prefix or scratch project files (e.g. settings.json.notes.tmp, oauth_creds.json.tmp.notes,
// oauth_creds.lock.stale.00000000-0000-0000-0000-000000000000, zero-padded/11-digit PIDs,
// oauth_creds.md, notes.md) always return false.
func IsQwenSensitiveConfigFileName(name string) bool {
	if name == "" || strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	if isDotEnvFileName(name) {
		return true
	}
	if name == "oauth_creds.lock" || name == "settings.json.corrupted" {
		return true
	}
	if rest, ok := strings.CutPrefix(name, "oauth_creds.lock.stale."); ok {
		return isLowerUUIDv4(rest)
	}
	// UI3H4NK4 cacheQwenCredentials: `${filePath}.tmp.${process.pid}.${randomUUID()}`
	if rest, ok := strings.CutPrefix(name, "oauth_creds.json.tmp."); ok {
		dot := strings.IndexByte(rest, '.')
		if dot <= 0 || dot >= len(rest)-1 {
			return false
		}
		return isCanonicalDecimalPID(rest[:dot]) && isLowerUUIDv4(rest[dot+1:])
	}
	for _, base := range qwenDirSensitiveJSONFiles {
		if name == base || name == base+".lock" {
			return true
		}
		// NORCJQQK atomicWriteFile / atomicWriteFileSync: `${targetPath}.${randomBytes(6).toString("hex")}.tmp`
		if rest, ok := strings.CutPrefix(name, base+"."); ok {
			if hexPart, ok2 := strings.CutSuffix(rest, ".tmp"); ok2 {
				return isLowerHexString(hexPart, 12)
			}
		}
	}
	return false
}

// QwenHomeGitExcludePatterns returns the exact gitignore character-class patterns (relative to a
// Qwen home directory) matching the exact Qwen Code 0.29.5 config, dotenv, credential cache,
// NORCJQQK 12-hex atomic temp, UI3H4NK4 canonical-PID+UUIDv4 temp/stale-lock, and lock
// file/directory formats, agreeing 100% identically with IsQwenSensitiveConfigFileName.
func QwenHomeGitExcludePatterns() []string {
	patterns := []string{
		".env",
		".env.*",
		"oauth_creds.lock",
		"oauth_creds.lock.stale." + qwenGitUUIDv4Glob,
		"settings.json.corrupted",
	}
	for digits := 1; digits <= 10; digits++ {
		pidGlob := "[1-9]" + strings.Repeat("[0-9]", digits-1)
		patterns = append(patterns, "oauth_creds.json.tmp."+pidGlob+"."+qwenGitUUIDv4Glob)
	}
	for _, base := range qwenDirSensitiveJSONFiles {
		patterns = append(patterns,
			base,
			base+"."+qwenGitHex12Glob+".tmp",
			base+".lock",
			base+".lock/",
		)
	}
	return patterns
}

// WorkspaceQwenConfigDiscovery holds workspace-local Qwen config/credential paths,
// workspace-local Qwen home directories, verified pre-existing physical home directory
// identities (os.FileInfo via pinned *os.Root), and optionally pinned open *os.Root handles
// (when discovered via DiscoverAndPinWorkspaceLocalQwenConfigInRoot) so the kernel cannot
// recycle a deleted home directory's inode across an agent run.
type WorkspaceQwenConfigDiscovery struct {
	RelPaths       []string
	HomeRelDirs    []string
	HomeIdentities map[string]os.FileInfo
	HomeRoots      map[string]*os.Root
}

// Close closes any pinned *os.Root handles retained in HomeRoots. Safe to call multiple times
// or on a zero-value discovery.
func (d *WorkspaceQwenConfigDiscovery) Close() error {
	if d == nil || len(d.HomeRoots) == 0 {
		return nil
	}
	var errs []error
	for rel, r := range d.HomeRoots {
		if r != nil {
			if err := r.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
				errs = append(errs, fmt.Errorf("close pinned Qwen home %q: %w", rel, err))
			}
		}
		delete(d.HomeRoots, rel)
	}
	d.HomeRoots = nil
	return errors.Join(errs...)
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
	return resolveWorkspaceBoundsInRoot(nil, workspaceDir)
}

// resolveWorkspaceBoundsInRoot computes absWS and realWS anchored to root when non-nil.
// It only calls filepath.EvalSymlinks(absWS) when os.SameFile confirms absWS still points to
// the exact directory pinned by root; if the workspace path on disk has been swapped, it
// canonicalizes only the parent directory so the swapped leaf is never followed.
func resolveWorkspaceBoundsInRoot(root *os.Root, workspaceDir string) (absWS, realWS string) {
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
	if root != nil {
		rootSt, rerr := root.Stat(".")
		wsSt, werr := os.Stat(abs)
		if rerr == nil && werr == nil && os.SameFile(rootSt, wsSt) {
			if eval, err := filepath.EvalSymlinks(abs); err == nil && eval != "" {
				realPath = filepath.Clean(eval)
			}
			return abs, realPath
		}
		parent := filepath.Dir(abs)
		base := filepath.Base(abs)
		if parent != abs && base != "" && base != "." && base != string(filepath.Separator) {
			if evalParent, err := filepath.EvalSymlinks(parent); err == nil && evalParent != "" {
				realPath = filepath.Clean(filepath.Join(evalParent, base))
			}
		}
		return abs, realPath
	}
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
	return tasks.ReadBoundedRegularFileInRoot(dirRoot, leaf, maxBytes)
}

// openPinnedRealDirInRoot opens a single independent, caller-owned *os.Root handle for the
// verified non-symlink directory rel beneath root, closing intermediate parent handles as it
// descends. For rel == "" or ".", it opens an independent handle via root.OpenRoot(".") so
// closing the returned handle never closes root.
func openPinnedRealDirInRoot(root *os.Root, rel string) (*os.Root, error) {
	if root == nil {
		return nil, os.ErrNotExist
	}
	segs := splitSlashRelSegments(rel)
	if len(segs) == 0 {
		return root.OpenRoot(".")
	}
	cur := root
	closeCur := false
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			if closeCur {
				_ = cur.Close()
			}
			return nil, fmt.Errorf("invalid workspace directory segment %q", seg)
		}
		st, err := cur.Lstat(seg)
		if err != nil {
			if closeCur {
				_ = cur.Close()
			}
			return nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			if closeCur {
				_ = cur.Close()
			}
			return nil, fmt.Errorf("refusing symlink directory component %q", seg)
		}
		if !st.IsDir() {
			if closeCur {
				_ = cur.Close()
			}
			return nil, syscall.ENOTDIR
		}
		next, err := cur.OpenRoot(seg)
		if err != nil {
			if closeCur {
				_ = cur.Close()
			}
			return nil, err
		}
		nextSt, serr := next.Stat(".")
		if serr != nil {
			_ = next.Close()
			if closeCur {
				_ = cur.Close()
			}
			return nil, serr
		}
		if !os.SameFile(st, nextSt) {
			_ = next.Close()
			if closeCur {
				_ = cur.Close()
			}
			return nil, fmt.Errorf("workspace directory component %q changed during open", seg)
		}
		if closeCur {
			_ = cur.Close()
		}
		cur = next
		closeCur = true
	}
	return cur, nil
}

// openRealDirInRoot steps strictly through verified non-symlink directories beneath root using
// chained *os.Root handles, confirming directory identity via os.SameFile at each step.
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
		nextSt, serr := next.Stat(".")
		if serr != nil {
			closeAll()
			return nil, nil, serr
		}
		if !os.SameFile(st, nextSt) {
			closeAll()
			return nil, nil, fmt.Errorf("workspace directory component %q changed during open", seg)
		}
		cur = next
	}
	return cur, closeAll, nil
}

const maxWorkspaceSymlinkHops = 40

type rootPathResolveResult struct {
	rel           string
	exists        bool
	isDir         bool
	escaped       bool
	escapedPath   string
	brokenMissing bool
	notDir        bool
	linkEntries   []string
}

func splitAbsOSPathRootAndSegments(p string) (rootPrefix string, segs []string, hasTrailingSep bool) {
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	i := 0
	for i < len(rest) && os.IsPathSeparator(rest[i]) {
		i++
	}
	if i > 0 {
		rootPrefix = vol + string(filepath.Separator)
	} else if vol != "" {
		rootPrefix = vol
	} else {
		rootPrefix = string(filepath.Separator)
	}
	tail := rest[i:]
	if len(tail) > 0 && os.IsPathSeparator(tail[len(tail)-1]) {
		hasTrailingSep = true
	}
	return rootPrefix, splitOSPathSegments(tail), hasTrailingSep
}

func joinAbsRootAndStack(rootPrefix string, stack []string) string {
	if len(stack) == 0 {
		return rootPrefix
	}
	return filepath.Join(append([]string{rootPrefix}, stack...)...)
}

// evalExternalPathKernelOrder resolves an OS path strictly in POSIX namei component order
// without lexically cleaning symlink targets. Returns (resolvedAbs, exists, brokenMissing, err).
func evalExternalPathKernelOrder(rawPath string) (string, bool, bool, error) {
	if rawPath == "" {
		return "", false, false, nil
	}
	p := rawPath
	if !filepath.IsAbs(p) {
		p = joinUncleanedPath("", p)
		if !filepath.IsAbs(p) {
			return "", false, false, nil
		}
	}
	curRootPrefix, queue, requireDir := splitAbsOSPathRootAndSegments(p)
	var stack []string
	hops := 0

	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		nextPath := joinAbsRootAndStack(curRootPrefix, append(append([]string(nil), stack...), comp))
		st, err := os.Lstat(nextPath)
		if err != nil {
			if isPathNotExistOrNotDir(err) {
				var tail []string
				for _, r := range queue {
					if r == "" || r == "." {
						continue
					}
					if r == ".." {
						return "", false, true, nil
					}
					tail = append(tail, r)
				}
				intended := append(append([]string(nil), stack...), comp)
				intended = append(intended, tail...)
				return joinAbsRootAndStack(curRootPrefix, intended), false, false, nil
			}
			return "", false, false, err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxWorkspaceSymlinkHops {
				return "", false, false, fmt.Errorf("symlink loop resolving %q", rawPath)
			}
			target, rerr := os.Readlink(nextPath)
			if rerr != nil {
				return "", false, false, rerr
			}
			if target == "" {
				return "", false, true, nil
			}
			if filepath.IsAbs(target) {
				newRoot, targetSegs, targetTrailing := splitAbsOSPathRootAndSegments(target)
				curRootPrefix = newRoot
				stack = nil
				if len(queue) == 0 && targetTrailing {
					requireDir = true
				}
				queue = append(targetSegs, queue...)
			} else {
				targetSegs := splitOSPathSegments(target)
				if len(queue) == 0 && len(target) > 0 && os.IsPathSeparator(target[len(target)-1]) {
					requireDir = true
				}
				queue = append(targetSegs, queue...)
			}
			continue
		}
		if st.IsDir() {
			stack = append(stack, comp)
			continue
		}
		if len(queue) > 0 {
			for _, r := range queue {
				if r != "" {
					return "", false, true, nil
				}
			}
		}
		if requireDir {
			return "", false, true, nil
		}
		stack = append(stack, comp)
		return joinAbsRootAndStack(curRootPrefix, stack), true, false, nil
	}
	return joinAbsRootAndStack(curRootPrefix, stack), true, false, nil
}

// resolveExternalPathIntoWorkspaceWithExists checks whether a lexically external path physically
// resolves inside the workspace pinned by root (verified via realWS and os.SameFile against root),
// preserving whether the kernel-resolved target actually existed.
func resolveExternalPathIntoWorkspaceWithExists(root *os.Root, absWS, realWS, extPath string, propagateErr bool) (string, bool, bool, error) {
	if extPath == "" || (realWS == "" && absWS == "") {
		return "", false, false, nil
	}
	fullExt := extPath
	if !filepath.IsAbs(fullExt) {
		fullExt = joinUncleanedPath(absWS, extPath)
	}
	resolved, exists, brokenMissing, err := evalExternalPathKernelOrder(fullExt)
	if err != nil {
		if propagateErr {
			return "", false, false, err
		}
		return "", false, false, nil
	}
	if brokenMissing || resolved == "" {
		return "", false, false, nil
	}
	rel, inside := relWithinCleanBase(resolved, realWS)
	matchedBase := realWS
	if !inside && absWS != "" && absWS != realWS {
		rel, inside = relWithinCleanBase(resolved, absWS)
		matchedBase = absWS
	}
	if !inside {
		return "", false, false, nil
	}
	if root != nil && matchedBase != "" {
		rootSt, rerr := root.Stat(".")
		wsSt, werr := os.Stat(matchedBase)
		if rerr != nil {
			return "", false, false, rerr
		}
		if werr != nil {
			return "", false, false, werr
		}
		if !os.SameFile(rootSt, wsSt) {
			return "", false, false, fmt.Errorf("workspace root identity mismatch for external alias %q", extPath)
		}
	}
	return rel, true, exists, nil
}

// resolveExternalPathIntoWorkspace checks whether a lexically external path physically resolves
// inside the workspace pinned by root (verified via realWS and os.SameFile against root).
func resolveExternalPathIntoWorkspace(root *os.Root, absWS, realWS, extPath string, propagateErr bool) (string, bool, error) {
	rel, inside, _, err := resolveExternalPathIntoWorkspaceWithExists(root, absWS, realWS, extPath, propagateErr)
	return rel, inside, err
}

func matchExactWorkspaceBase(raw, wsBase string) bool {
	if raw == "" || wsBase == "" {
		return false
	}
	cleanBase := filepath.Clean(wsBase)
	trimmed := raw
	for len(trimmed) > len(cleanBase) && os.IsPathSeparator(trimmed[len(trimmed)-1]) {
		trimmed = trimmed[:len(trimmed)-1]
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(trimmed), cleanBase)
	}
	return trimmed == cleanBase
}

// resolvePathInPinnedRoot implements true POSIX namei component-by-component resolution strictly
// through root (*os.Root). It maintains a verified non-symlink directory stack and an uncleaned
// component queue, NEVER lexically cleaning Readlink output so `sublink/../target` resolves
// `sublink` first before stepping to its parent.
func resolvePathInPinnedRoot(root *os.Root, absWS, realWS string, rawSegs []string, requireDir bool) (rootPathResolveResult, error) {
	if root == nil {
		return rootPathResolveResult{}, nil
	}
	var (
		stack     []string
		openRoots []*os.Root
		linkSeen  = map[string]bool{}
		links     []string
		hops      int
	)
	queue := append([]string(nil), rawSegs...)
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

	buildEscaped := func(base string, remaining []string) string {
		ext := base
		for _, r := range remaining {
			ext = joinUncleanedPath(ext, r)
		}
		return ext
	}

	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(stack) == 0 {
				return rootPathResolveResult{
					escaped:     true,
					escapedPath: buildEscaped(joinUncleanedPath(absWS, ".."), queue),
					linkEntries: links,
				}, nil
			}
			stack = stack[:len(stack)-1]
			last := openRoots[len(openRoots)-1]
			openRoots = openRoots[:len(openRoots)-1]
			_ = last.Close()
			continue
		}

		cr := curRoot()
		st, lerr := cr.Lstat(comp)
		if lerr != nil {
			if isOperatorNotDirErr(lerr) {
				return rootPathResolveResult{
					notDir:      true,
					linkEntries: links,
				}, nil
			}
			if isPathNotExistOrNotDir(lerr) {
				var tail []string
				for _, r := range queue {
					if r == "" || r == "." {
						continue
					}
					if r == ".." {
						return rootPathResolveResult{
							brokenMissing: true,
							linkEntries:   links,
						}, nil
					}
					tail = append(tail, r)
				}
				intended := append(append([]string(nil), stack...), comp)
				intended = append(intended, tail...)
				return rootPathResolveResult{
					rel:         strings.Join(intended, "/"),
					exists:      false,
					linkEntries: links,
				}, nil
			}
			return rootPathResolveResult{}, lerr
		}

		if st.Mode()&os.ModeSymlink != 0 {
			linkRel := joinWorkspaceRel(strings.Join(stack, "/"), comp)
			if !linkSeen[linkRel] {
				linkSeen[linkRel] = true
				links = append(links, linkRel)
			}
			hops++
			if hops > maxWorkspaceSymlinkHops {
				return rootPathResolveResult{}, fmt.Errorf("refusing workspace symlink loop at %q", linkRel)
			}
			target, rerr := cr.Readlink(comp)
			if rerr != nil {
				return rootPathResolveResult{}, fmt.Errorf("readlink workspace %q: %w", linkRel, rerr)
			}
			if target == "" {
				return rootPathResolveResult{brokenMissing: true, linkEntries: links}, nil
			}
			if filepath.IsAbs(target) {
				if stripped, ok := stripUncleanedWorkspacePrefix(target, absWS); ok {
					closeAll()
					stack = nil
					if len(queue) == 0 && len(target) > 0 && os.IsPathSeparator(target[len(target)-1]) {
						requireDir = true
					}
					queue = append(splitOSPathSegments(stripped), queue...)
					continue
				}
				if realWS != "" && realWS != absWS {
					if stripped, ok := stripUncleanedWorkspacePrefix(target, realWS); ok {
						closeAll()
						stack = nil
						if len(queue) == 0 && len(target) > 0 && os.IsPathSeparator(target[len(target)-1]) {
							requireDir = true
						}
						queue = append(splitOSPathSegments(stripped), queue...)
						continue
					}
				}
				if matchExactWorkspaceBase(target, absWS) || (realWS != "" && matchExactWorkspaceBase(target, realWS)) {
					closeAll()
					stack = nil
					continue
				}
				return rootPathResolveResult{
					escaped:     true,
					escapedPath: buildEscaped(target, queue),
					linkEntries: links,
				}, nil
			}
			// Relative symlink target: keep stack at symlink's verified real parent and prepend
			// raw uncleaned components to the FRONT of queue (exact kernel namei order).
			if len(queue) == 0 && len(target) > 0 && os.IsPathSeparator(target[len(target)-1]) {
				requireDir = true
			}
			queue = append(splitOSPathSegments(target), queue...)
			continue
		}

		if st.IsDir() {
			if len(queue) == 0 {
				return rootPathResolveResult{
					rel:         joinWorkspaceRel(strings.Join(stack, "/"), comp),
					exists:      true,
					isDir:       true,
					linkEntries: links,
				}, nil
			}
			next, oerr := cr.OpenRoot(comp)
			if oerr != nil {
				if isOperatorNotDirErr(oerr) {
					return rootPathResolveResult{notDir: true, linkEntries: links}, nil
				}
				if isPathNotExistOrNotDir(oerr) {
					return rootPathResolveResult{brokenMissing: true, linkEntries: links}, nil
				}
				return rootPathResolveResult{}, oerr
			}
			nextSt, serr := next.Stat(".")
			if serr != nil {
				_ = next.Close()
				return rootPathResolveResult{}, serr
			}
			if !os.SameFile(st, nextSt) {
				_ = next.Close()
				return rootPathResolveResult{}, fmt.Errorf("workspace directory component %q changed during resolution", comp)
			}
			stack = append(stack, comp)
			openRoots = append(openRoots, next)
			continue
		}

		// Non-directory, non-symlink entry (regular file, FIFO, socket, etc.).
		hasMore := false
		for _, r := range queue {
			if r != "" {
				hasMore = true
				break
			}
		}
		if hasMore || requireDir {
			return rootPathResolveResult{
				notDir:      true,
				linkEntries: links,
			}, nil
		}
		return rootPathResolveResult{
			rel:         joinWorkspaceRel(strings.Join(stack, "/"), comp),
			exists:      true,
			isDir:       false,
			linkEntries: links,
		}, nil
	}

	rel := "."
	if len(stack) > 0 {
		rel = strings.Join(stack, "/")
	}
	return rootPathResolveResult{
		rel:         rel,
		exists:      true,
		isDir:       true,
		linkEntries: links,
	}, nil
}

// resolveHomeCandidateInWorkspace maps a lexically resolved Qwen home directory (whether
// lexically inside workDir or reached through an external parent/symlink alias pointing back
// inside workDir) to its workspace-relative path inside root.
func resolveHomeCandidateInWorkspace(root *os.Root, absWS, realWS, lexDir string, propagateExternalErr bool) (string, bool, error) {
	if lexDir == "" {
		return "", false, nil
	}
	if rel, inside := workspaceRelFromLexicalPath(lexDir, absWS, realWS); inside {
		return rel, true, nil
	}
	return resolveExternalPathIntoWorkspace(root, absWS, realWS, lexDir, propagateExternalErr)
}

// resolveWorkspaceLocalHomeInRoot walks a workspace-local Qwen home directory (rel,
// either "." or "a/b/c") strictly through the pinned *os.Root workspace handle using kernel-order
// namei symlink resolution.
//   - If a component is a symlink resolving strictly inside workDir, both the symlink path
//     (in linkEntries) and the workspace-local target directory (resolvedRel) are returned.
//   - If a symlink escapes outside workDir, loops, or points to a non-directory, an explicit
//     error is returned so callers refuse publication rather than silently dropping or modifying
//     external files.
//   - If a symlink target contains ".." after a missing component (e.g. sublink/../target when
//     sublink is missing), resolution fails cleanly without collapsing onto "target".
//   - If a component does not exist yet (ENOENT without subsequent ".."), exists=false and the
//     intended workspace-local resolvedRel is returned so persistent Git exclusion rules can be
//     installed ahead of runtime creation.
func resolveWorkspaceLocalHomeInRoot(root *os.Root, absWS, realWS, rel string) (resolvedRel string, exists bool, linkEntries []string, err error) {
	resolvedRel, exists, _, linkEntries, err = resolveWorkspaceLocalHomeDetailInRoot(root, absWS, realWS, rel)
	return resolvedRel, exists, linkEntries, err
}

func resolveWorkspaceLocalHomeDetailInRoot(root *os.Root, absWS, realWS, rel string) (resolvedRel string, exists bool, notDir bool, linkEntries []string, err error) {
	if root == nil {
		return "", false, false, nil, nil
	}
	rawSegs := splitSlashRelSegments(rel)
	res, rerr := resolvePathInPinnedRoot(root, absWS, realWS, rawSegs, true)
	if rerr != nil {
		return "", false, false, nil, rerr
	}
	if res.escaped {
		if res.escapedPath != "" {
			reentryRel, inside, reErr := resolveExternalPathIntoWorkspace(root, absWS, realWS, res.escapedPath, true)
			if reErr != nil {
				return "", false, false, nil, reErr
			}
			if inside {
				res2, rerr2 := resolvePathInPinnedRoot(root, absWS, realWS, splitSlashRelSegments(reentryRel), true)
				if rerr2 != nil {
					return "", false, false, nil, rerr2
				}
				mergedLinks := append(append([]string(nil), res.linkEntries...), res2.linkEntries...)
				if res2.escaped {
					linkName := rel
					if len(mergedLinks) > 0 {
						linkName = mergedLinks[0]
					}
					return "", false, false, nil, fmt.Errorf("refusing workspace-local Qwen home symlink %q escaping workspace", linkName)
				}
				if res2.brokenMissing {
					return "", false, false, mergedLinks, nil
				}
				if res2.notDir || (res2.exists && !res2.isDir) {
					if len(mergedLinks) > 0 {
						return "", false, false, nil, fmt.Errorf("refusing workspace-local Qwen home symlink %q targeting non-directory", mergedLinks[0])
					}
					return "", false, true, nil, nil
				}
				return res2.rel, res2.exists, false, mergedLinks, nil
			}
		}
		linkName := rel
		if len(res.linkEntries) > 0 {
			linkName = res.linkEntries[0]
		}
		return "", false, false, nil, fmt.Errorf("refusing workspace-local Qwen home symlink %q escaping workspace", linkName)
	}
	if res.brokenMissing {
		return "", false, false, res.linkEntries, nil
	}
	if res.notDir || (res.exists && !res.isDir) {
		if len(res.linkEntries) > 0 {
			return "", false, false, nil, fmt.Errorf("refusing workspace-local Qwen home symlink %q targeting non-directory", res.linkEntries[0])
		}
		return "", false, true, nil, nil
	}
	return res.rel, res.exists, false, res.linkEntries, nil
}

type wsPathClass int

const (
	wsPathExternal wsPathClass = iota
	wsPathLocalFound
	wsPathLocalAbsent
	wsPathLocalNotDir
)

func resolveExternalParentIntoWorkspace(root *os.Root, absWS, realWS, externalParent, leaf string, propagateErr bool) (string, wsPathClass, error) {
	if (realWS == "" && absWS == "") || externalParent == "" {
		return "", wsPathExternal, nil
	}
	relParent, inside, err := resolveExternalPathIntoWorkspace(root, absWS, realWS, externalParent, propagateErr)
	if err != nil {
		return "", wsPathExternal, err
	}
	if !inside {
		return "", wsPathExternal, nil
	}
	rel := joinWorkspaceRel(relParent, leaf)
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return "", wsPathLocalAbsent, nil
	}
	if root != nil {
		dirRoot, closeDir, oerr := openRealDirInRoot(root, relParent)
		if oerr != nil {
			if isPathNotExistOrNotDir(oerr) {
				if runstore.CoversProtectedCoreStarterPath(rel) {
					return "", wsPathLocalAbsent, fmt.Errorf("refusing workspace literal config override covering protected core starter path %q", rel)
				}
				if errors.Is(oerr, os.ErrNotExist) {
					return rel, wsPathLocalAbsent, nil
				}
				return "", wsPathLocalNotDir, nil
			}
			return "", wsPathLocalFound, oerr
		}
		st, lerr := dirRoot.Lstat(leaf)
		closeDir()
		if lerr != nil && !isPathNotExistOrNotDir(lerr) {
			return "", wsPathLocalFound, lerr
		}
		if lerr != nil && isOperatorNotDirErr(lerr) {
			return "", wsPathLocalNotDir, nil
		}
		if lerr == nil && st.IsDir() && runstore.CoversProtectedCoreStarterPath(rel) {
			return "", wsPathLocalFound, fmt.Errorf("refusing workspace literal config override resolving to directory %q covering protected core starter file", rel)
		}
		return rel, wsPathLocalFound, nil
	}
	return rel, wsPathLocalFound, nil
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
// QWEN_CODE_TRUSTED_FOLDERS_PATH) using true OS-kernel namei semantics — NEVER lexically
// collapsing ".." past a missing intermediate directory or inside Readlink output, NEVER trimming
// whitespace from literal filenames, detecting external aliases that physically land inside the
// workspace, and rejecting directory-valued overrides covering protected core starter files —
// while anchoring all workspace-internal traversal strictly to root.
func workspaceLocalLiteralRelFileInRoot(root *os.Root, absWS, realWS, rawCandidate string, propagateExternalErr bool) (string, wsPathClass, error) {
	if root == nil || rawCandidate == "" {
		return "", wsPathExternal, nil
	}
	relRaw := rawCandidate
	if filepath.IsAbs(rawCandidate) {
		if matchExactWorkspaceBase(rawCandidate, absWS) || (realWS != "" && matchExactWorkspaceBase(rawCandidate, realWS)) {
			return "", wsPathLocalNotDir, nil
		}
		if stripped, ok := stripUncleanedWorkspacePrefix(rawCandidate, absWS); ok {
			relRaw = stripped
		} else if realWS != "" && realWS != absWS {
			if stripped, ok := stripUncleanedWorkspacePrefix(rawCandidate, realWS); ok {
				relRaw = stripped
			} else {
				parentDir, leaf, ok := splitUncleanedParentAndLeaf(rawCandidate)
				if !ok {
					return "", wsPathExternal, nil
				}
				return resolveExternalParentIntoWorkspace(root, absWS, realWS, parentDir, leaf, propagateExternalErr)
			}
		} else {
			parentDir, leaf, ok := splitUncleanedParentAndLeaf(rawCandidate)
			if !ok {
				return "", wsPathExternal, nil
			}
			return resolveExternalParentIntoWorkspace(root, absWS, realWS, parentDir, leaf, propagateExternalErr)
		}
	}

	parentPart, leaf, ok := splitUncleanedParentAndLeaf(relRaw)
	if !ok {
		res, rerr := resolvePathInPinnedRoot(root, absWS, realWS, splitOSPathSegments(relRaw), true)
		if rerr != nil {
			return "", wsPathLocalFound, rerr
		}
		if res.escaped {
			return "", wsPathExternal, nil
		}
		if res.notDir || res.exists {
			return "", wsPathLocalNotDir, nil
		}
		return "", wsPathLocalAbsent, nil
	}
	parentRel := "."
	if parentPart != "." {
		res, rerr := resolvePathInPinnedRoot(root, absWS, realWS, splitOSPathSegments(parentPart), true)
		if rerr != nil {
			return "", wsPathLocalFound, rerr
		}
		if res.escaped {
			return resolveExternalParentIntoWorkspace(root, absWS, realWS, res.escapedPath, leaf, propagateExternalErr)
		}
		if res.notDir || (res.exists && !res.isDir) {
			return "", wsPathLocalNotDir, nil
		}
		if res.brokenMissing || !res.exists || !res.isDir {
			if !res.brokenMissing && !res.exists && res.rel != "" {
				intendedRel := joinWorkspaceRel(res.rel, leaf)
				if runstore.CoversProtectedCoreStarterPath(intendedRel) {
					return "", wsPathLocalAbsent, fmt.Errorf("refusing workspace literal config override %q covering protected core starter path %q", rawCandidate, intendedRel)
				}
				if intendedRel != "" && intendedRel != "." && intendedRel != ".." && !strings.HasPrefix(intendedRel, "../") && !strings.HasPrefix(intendedRel, "/") {
					return intendedRel, wsPathLocalAbsent, nil
				}
			}
			return "", wsPathLocalAbsent, nil
		}
		parentRel = res.rel
	}

	rel := joinWorkspaceRel(parentRel, leaf)
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return "", wsPathLocalAbsent, nil
	}

	dirRoot, closeDir, oerr := openRealDirInRoot(root, parentRel)
	if oerr != nil {
		if isPathNotExistOrNotDir(oerr) {
			if runstore.CoversProtectedCoreStarterPath(rel) {
				return "", wsPathLocalAbsent, fmt.Errorf("refusing workspace literal config override %q covering protected core starter path %q", rawCandidate, rel)
			}
			if errors.Is(oerr, os.ErrNotExist) {
				return rel, wsPathLocalAbsent, nil
			}
			return "", wsPathLocalNotDir, nil
		}
		return "", wsPathLocalFound, oerr
	}
	st, lerr := dirRoot.Lstat(leaf)
	closeDir()
	if lerr != nil && !isPathNotExistOrNotDir(lerr) {
		return "", wsPathLocalFound, lerr
	}
	if lerr != nil && isOperatorNotDirErr(lerr) {
		return "", wsPathLocalNotDir, nil
	}
	if lerr == nil && st.IsDir() && runstore.CoversProtectedCoreStarterPath(rel) {
		return "", wsPathLocalFound, fmt.Errorf("refusing workspace literal config override %q resolving to directory %q covering protected core starter file", rawCandidate, rel)
	}
	return rel, wsPathLocalFound, nil
}

// readWorkspaceHomeFileInRoot reads leaf inside homeDir strictly through root when homeDir
// resolves inside the pinned workspace (lexically or via an external alias).
// Returns (raw, workspaceLocal, err).
func readWorkspaceHomeFileInRoot(root *os.Root, absWS, realWS, homeDir, leaf string, maxBytes int64, propagateExternalErr bool) ([]byte, bool, error) {
	if root == nil || homeDir == "" {
		return nil, false, nil
	}
	rel, inside, rerr := resolveHomeCandidateInWorkspace(root, absWS, realWS, homeDir, propagateExternalErr)
	if rerr != nil {
		return nil, true, rerr
	}
	if !inside {
		return nil, false, nil
	}
	resolvedRel, exists, notDir, _, hErr := resolveWorkspaceLocalHomeDetailInRoot(root, absWS, realWS, rel)
	if hErr != nil {
		return nil, true, hErr
	}
	if notDir {
		return nil, true, errOperatorNotDir
	}
	if !exists || resolvedRel == "" {
		return nil, true, os.ErrNotExist
	}
	dirRoot, closeDir, oerr := openRealDirInRoot(root, resolvedRel)
	if oerr != nil {
		return nil, true, oerr
	}
	raw, err := readBoundedRegularFileInOpenRoot(dirRoot, leaf, maxBytes)
	closeDir()
	return raw, true, err
}

// readWorkspaceLiteralFileInRoot reads rawCandidate strictly through root when rawCandidate
// resolves inside the pinned workspace (lexically, via internal symlinks, or via an external
// alias pointing back inside the workspace). Returns (raw, class, err) where:
//   - wsPathLocalFound: resolved inside root (read strictly through root)
//   - wsPathLocalAbsent: workspace-owned path whose file or parent is absent under root
//     (callers MUST treat as absent and NEVER fall back to process-pathname reads)
//   - wsPathLocalNotDir: workspace-owned path with a non-directory parent component under root
//     (operator settings loaders propagate ENOTDIR; non-operator readers treat as absent)
//   - wsPathExternal: genuinely outside the workspace (callers may use external bounded reader)
func readWorkspaceLiteralFileInRoot(root *os.Root, absWS, realWS, rawCandidate string, maxBytes int64) ([]byte, wsPathClass, error) {
	if root == nil || rawCandidate == "" {
		return nil, wsPathExternal, nil
	}
	rel, class, err := workspaceLocalLiteralRelFileInRoot(root, absWS, realWS, rawCandidate, false)
	if err != nil {
		return nil, class, err
	}
	switch class {
	case wsPathLocalAbsent:
		return nil, wsPathLocalAbsent, os.ErrNotExist
	case wsPathLocalNotDir:
		return nil, wsPathLocalNotDir, errOperatorNotDir
	case wsPathExternal:
		return nil, wsPathExternal, nil
	}
	parentRel := "."
	leaf := rel
	if slash := strings.LastIndexByte(rel, '/'); slash >= 0 {
		parentRel = rel[:slash]
		leaf = rel[slash+1:]
	}
	dirRoot, closeDir, oerr := openRealDirInRoot(root, parentRel)
	if oerr != nil {
		if isOperatorNotDirErr(oerr) {
			return nil, wsPathLocalNotDir, errOperatorNotDir
		}
		if errors.Is(oerr, os.ErrNotExist) {
			return nil, wsPathLocalAbsent, os.ErrNotExist
		}
		return nil, wsPathLocalFound, oerr
	}
	raw, rerr := readBoundedRegularFileInOpenRoot(dirRoot, leaf, maxBytes)
	closeDir()
	if rerr != nil {
		if isOperatorNotDirErr(rerr) {
			return nil, wsPathLocalNotDir, errOperatorNotDir
		}
		if errors.Is(rerr, os.ErrNotExist) {
			return nil, wsPathLocalAbsent, os.ErrNotExist
		}
	}
	return raw, wsPathLocalFound, rerr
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

func collectQwenWorkspaceLocalConfigInRoot(root *os.Root, absWS, realWS string, procEnv, bootEnv map[string]string, extraEnvFiles []string, pinHomeRoots bool) (WorkspaceQwenConfigDiscovery, error) {
	if root == nil {
		return WorkspaceQwenConfigDiscovery{}, nil
	}

	seen := map[string]bool{}
	seenHomes := map[string]bool{}
	homeIdentities := map[string]os.FileInfo{}
	homeRoots := map[string]*os.Root{}
	releaseHomeRootsOnErr := true
	defer func() {
		if !releaseHomeRootsOnErr {
			return
		}
		for _, r := range homeRoots {
			if r != nil {
				_ = r.Close()
			}
		}
	}()

	addHome := func(relDir string) {
		if relDir == "" {
			relDir = "."
		}
		seenHomes[relDir] = true
	}

	recordHomeIdentity := func(relDir string) error {
		if relDir == "" {
			relDir = "."
		}
		if _, exists := homeIdentities[relDir]; exists {
			return nil
		}
		dirRoot, oerr := openPinnedRealDirInRoot(root, relDir)
		if oerr != nil {
			if isPathNotExistOrNotDir(oerr) {
				return nil
			}
			return oerr
		}
		st, serr := dirRoot.Stat(".")
		if serr != nil {
			_ = dirRoot.Close()
			if isPathNotExistOrNotDir(serr) {
				return nil
			}
			return serr
		}
		if !st.IsDir() {
			_ = dirRoot.Close()
			return nil
		}
		homeIdentities[relDir] = st
		if pinHomeRoots {
			homeRoots[relDir] = dirRoot
		} else {
			_ = dirRoot.Close()
		}
		return nil
	}

	addLiteralFile := func(rawCandidate string, propagateExternalErr bool) error {
		if lerr := checkLiteralPathLimitInRoot(root, rawCandidate); lerr != nil {
			if isLiteralPathLimitErr(lerr) {
				return nil
			}
			if !errors.Is(lerr, tasks.ErrFIFO) {
				return lerr
			}
		}
		rel, class, aerr := workspaceLocalLiteralRelFileInRoot(root, absWS, realWS, rawCandidate, propagateExternalErr)
		if aerr != nil {
			return aerr
		}
		if (class == wsPathLocalFound || class == wsPathLocalAbsent) && rel != "" {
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
			if err := recordHomeIdentity(qwenResolved); err != nil {
				return WorkspaceQwenConfigDiscovery{}, err
			}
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
	// resolved using the unified literal QWEN_HOME helper and classified through the pinned
	// *os.Root workspace handle (including external aliases that physically resolve inside workDir).
	type envView struct {
		env map[string]string
	}
	seenLexDirs := map[string]bool{}
	for _, view := range []envView{{procEnv}, {bootEnv}} {
		lexDir := resolveGlobalQwenDirFromEnv(view.env, absWS)
		if lexDir == "" || seenLexDirs[lexDir] {
			continue
		}
		seenLexDirs[lexDir] = true

		relCandidate, inside, candErr := resolveHomeCandidateInWorkspace(root, absWS, realWS, lexDir, view.env["QWEN_HOME"] != "")
		if candErr != nil {
			return WorkspaceQwenConfigDiscovery{}, candErr
		}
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
			if err := recordHomeIdentity(resolvedRel); err != nil {
				return WorkspaceQwenConfigDiscovery{}, err
			}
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
	sysConfigured := procEnv["QWEN_CODE_SYSTEM_SETTINGS_PATH"] != ""
	sysRaw := getQwenSystemSettingsRawPath(procEnv)
	if err := addLiteralFile(sysRaw, sysConfigured); err != nil {
		return WorkspaceQwenConfigDiscovery{}, err
	}
	defConfigured := procEnv["QWEN_CODE_SYSTEM_DEFAULTS_PATH"] != ""
	defRaw := procEnv["QWEN_CODE_SYSTEM_DEFAULTS_PATH"]
	if defRaw == "" {
		defRaw = filepath.Join(nodePathDirname(sysRaw), "system-defaults.json")
	}
	if err := addLiteralFile(defRaw, defConfigured || sysConfigured); err != nil {
		return WorkspaceQwenConfigDiscovery{}, err
	}
	if tf := procEnv["QWEN_CODE_TRUSTED_FOLDERS_PATH"]; tf != "" {
		if err := addLiteralFile(tf, true); err != nil {
			return WorkspaceQwenConfigDiscovery{}, err
		}
	}
	if tf := bootEnv["QWEN_CODE_TRUSTED_FOLDERS_PATH"]; tf != "" {
		if err := addLiteralFile(tf, true); err != nil {
			return WorkspaceQwenConfigDiscovery{}, err
		}
	}

	for _, envFile := range extraEnvFiles {
		if err := addLiteralFile(envFile, false); err != nil {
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
	if len(homeIdentities) > 0 {
		disc.HomeIdentities = homeIdentities
	}
	if len(homeRoots) > 0 {
		disc.HomeRoots = homeRoots
	}
	releaseHomeRootsOnErr = false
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
	absWS, realWS := resolveWorkspaceBoundsInRoot(root, workspaceDir)
	procEnv := snapshotProcessEnv()
	bootEnv, bootErr, _ := preResolveQwenHomeEnvBootInRoot(root, absWS, realWS, procEnv)
	if bootErr != nil {
		return WorkspaceQwenConfigDiscovery{}, bootErr
	}
	return collectQwenWorkspaceLocalConfigInRoot(root, absWS, realWS, procEnv, bootEnv, nil, false)
}

// DiscoverAndPinWorkspaceLocalQwenConfigInRoot performs DiscoverWorkspaceLocalQwenConfigInRoot
// and additionally retains an open, caller-owned *os.Root handle in HomeRoots for every
// pre-existing physical Qwen home directory beneath root. Keeping those directory handles open
// across an agent run prevents the kernel from recycling a deleted directory's inode on POSIX
// filesystems (e.g. ext4). Callers MUST invoke disc.Close() on all exit paths.
func DiscoverAndPinWorkspaceLocalQwenConfigInRoot(root *os.Root, workspaceDir string) (WorkspaceQwenConfigDiscovery, error) {
	if root == nil || workspaceDir == "" {
		return WorkspaceQwenConfigDiscovery{}, nil
	}
	absWS, realWS := resolveWorkspaceBoundsInRoot(root, workspaceDir)
	procEnv := snapshotProcessEnv()
	bootEnv, bootErr, _ := preResolveQwenHomeEnvBootInRoot(root, absWS, realWS, procEnv)
	if bootErr != nil {
		return WorkspaceQwenConfigDiscovery{}, bootErr
	}
	return collectQwenWorkspaceLocalConfigInRoot(root, absWS, realWS, procEnv, bootEnv, nil, true)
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

// validateOperatorExecutionSandbox mirrors Qwen 0.29.5 parseExecutionSandboxSettings +
// selectOperatorExecutionSandbox (chunk-EKRCICRK.js), validating scope.tools?.executionSandbox
// on operator scopes (systemDefaults, user, system) strictly before scope merging or env
// interpolation.
func validateOperatorExecutionSandbox(obj *orderedJSONObj) error {
	if obj == nil {
		return nil
	}
	toolsVal, ok := obj.Get("tools")
	if !ok {
		return nil
	}
	toolsObj, ok := toolsVal.(*orderedJSONObj)
	if !ok || toolsObj == nil {
		return nil
	}
	sbVal, ok := toolsObj.Get("executionSandbox")
	if !ok {
		return nil
	}
	sbObj, ok := sbVal.(*orderedJSONObj)
	if !ok || sbObj == nil {
		return fmt.Errorf("invalid operator tools.executionSandbox policy")
	}
	for _, f := range sbObj.Fields {
		switch f.Key {
		case "backend", "filesystem", "network":
		default:
			return fmt.Errorf("invalid operator tools.executionSandbox policy")
		}
	}
	fsVal, hasFS := sbObj.Get("filesystem")
	fsStr, okFS := fsVal.(string)
	if !hasFS || !okFS || (fsStr != "read-only" && fsStr != "workspace-write") {
		return fmt.Errorf("invalid operator tools.executionSandbox policy")
	}
	netVal, hasNet := sbObj.Get("network")
	netStr, okNet := netVal.(string)
	if !hasNet || !okNet || (netStr != "open" && netStr != "closed") {
		return fmt.Errorf("invalid operator tools.executionSandbox policy")
	}
	if beVal, hasBe := sbObj.Get("backend"); hasBe {
		beStr, okBe := beVal.(string)
		if !okBe || (beStr != "auto" && beStr != "bwrap" && beStr != "landlock") {
			return fmt.Errorf("invalid operator tools.executionSandbox policy")
		}
	}
	return nil
}

func parseOperatorSettingsLayerBytes(raw []byte, label string) (*orderedJSONObj, bool, error) {
	obj, err := parseOrderedJSONObject(stripSettingsJSONComments(raw))
	if err != nil {
		// Match Qwen 0.29.5 readOperatorSettingsScopes (chunk-EKRCICRK.js): operator settings
		// layers (systemDefaults, user, system) fail with InvalidExecutionSandboxConfigError
		// (exit 52) on invalid JSON or non-object roots; only workspace settings recover to {}.
		return nil, false, fmt.Errorf("parse operator settings %q: %w", label, err)
	}
	if verr := validateOperatorExecutionSandbox(obj); verr != nil {
		return nil, false, fmt.Errorf("operator settings %q: %w", label, verr)
	}
	return migrateQwenSettingsLayerInMemory(obj), true, nil
}

func loadSettingsLayerJSON(filePath string) (*orderedJSONObj, bool, error) {
	if lerr := checkLiteralPathLimitInRoot(nil, filePath); lerr != nil {
		return nil, false, fmt.Errorf("operator settings path %q: %w", filePath, lerr)
	}
	raw, err := readBoundedRegularFileAtPath(filePath, maxQwenSettingsFileBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return parseOperatorSettingsLayerBytes(raw, filePath)
}

func loadLiteralSettingsLayerInRoot(root *os.Root, absWS, realWS, rawPath, fullPath string) (*orderedJSONObj, bool, bool, error) {
	if lerr := checkLiteralPathLimitInRoot(root, rawPath); lerr != nil {
		return nil, false, false, fmt.Errorf("operator settings path %q: %w", rawPath, lerr)
	}
	if root != nil {
		raw, class, err := readWorkspaceLiteralFileInRoot(root, absWS, realWS, rawPath, maxQwenSettingsFileBytes)
		switch class {
		case wsPathLocalAbsent:
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				if isOperatorNotDirErr(err) {
					return nil, false, false, fmt.Errorf("operator settings path %q: %w", rawPath, err)
				}
				return nil, false, true, err
			}
			return nil, false, true, nil
		case wsPathLocalNotDir:
			if err == nil {
				err = errOperatorNotDir
			}
			return nil, false, false, fmt.Errorf("operator settings path %q: %w", rawPath, err)
		case wsPathLocalFound:
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil, false, true, nil
				}
				if isOperatorNotDirErr(err) {
					return nil, false, false, fmt.Errorf("operator settings path %q: %w", rawPath, err)
				}
				return nil, false, true, err
			}
			obj, ok, perr := parseOperatorSettingsLayerBytes(raw, rawPath)
			return obj, ok, false, perr
		default:
			if err != nil {
				return nil, false, true, err
			}
			if !filepath.IsAbs(rawPath) {
				extRaw, rerr := readBoundedRegularFileRelativeToRoot(root, rawPath, fullPath, maxQwenSettingsFileBytes)
				if rerr != nil {
					if errors.Is(rerr, os.ErrNotExist) {
						return nil, false, false, nil
					}
					return nil, false, false, rerr
				}
				obj, ok, perr := parseOperatorSettingsLayerBytes(extRaw, rawPath)
				return obj, ok, false, perr
			}
		}
	}
	obj, ok, err := loadSettingsLayerJSON(fullPath)
	return obj, ok, false, err
}

func loadHomeSettingsLayerInRoot(root *os.Root, absWS, realWS, globalDir string, propagateExternalErr bool) (*orderedJSONObj, bool, bool, error) {
	if globalDir == "" {
		return nil, false, false, nil
	}
	userSettingsPath := filepath.Join(globalDir, "settings.json")
	if lerr := checkLiteralPathLimitInRoot(nil, userSettingsPath); lerr != nil && errors.Is(lerr, tasks.ErrFIFO) {
		return nil, false, false, fmt.Errorf("operator settings path %q: %w", userSettingsPath, lerr)
	}
	if root != nil {
		raw, local, err := readWorkspaceHomeFileInRoot(root, absWS, realWS, globalDir, "settings.json", maxQwenSettingsFileBytes, propagateExternalErr)
		if local {
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil, false, true, nil
				}
				if isOperatorNotDirErr(err) {
					return nil, false, false, fmt.Errorf("operator settings path %q: %w", userSettingsPath, err)
				}
				return nil, false, true, err
			}
			obj, ok, perr := parseOperatorSettingsLayerBytes(raw, userSettingsPath)
			return obj, ok, false, perr
		}
	}
	obj, ok, err := loadSettingsLayerJSON(userSettingsPath)
	return obj, ok, false, err
}

// LoadEffectiveQwenSettingsInRoot loads Qwen Code's effective settings anchored to a pinned
// *os.Root workspace handle (when root is non-nil), routing ALL workspace-local settings,
// folder-trust, and dotenv lookups/reads exclusively through that pinned handle and propagating
// workspace-local errors onto QwenSettings.WorkspaceDiscoveryErr so callers fail closed.
func LoadEffectiveQwenSettingsInRoot(root *os.Root, workspaceDir string) (QwenSettings, error) {
	var (
		absWS     string
		realWS    string
		localRoot = root
		closeRoot func()
	)
	ws := workspaceDir
	if ws != "" {
		if localRoot == nil {
			absInit, _ := resolveWorkspaceBounds(ws)
			if r, err := os.OpenRoot(absInit); err == nil {
				localRoot = r
				closeRoot = func() { _ = r.Close() }
			}
		}
		absWS, realWS = resolveWorkspaceBoundsInRoot(localRoot, ws)
	}
	if closeRoot != nil {
		defer closeRoot()
	}

	procEnv := snapshotProcessEnv()
	bootEnv, bootLocalErr, bootBlockingIOErr := preResolveQwenHomeEnvBootInRoot(localRoot, absWS, realWS, procEnv)
	globalDir := resolveGlobalQwenDirFromEnv(bootEnv, absWS)
	homeEnvFallback, fallbackLocalErr, fallbackBlockingIOErr := loadQwenHomeEnvFallbackInRoot(localRoot, absWS, realWS, globalDir, bootEnv)

	systemSettingsRaw := getQwenSystemSettingsRawPath(procEnv)
	systemSettingsPath := getQwenSystemSettingsPathWithCWD(procEnv, absWS)
	systemDefaultsRaw := procEnv["QWEN_CODE_SYSTEM_DEFAULTS_PATH"]
	if systemDefaultsRaw == "" {
		systemDefaultsRaw = filepath.Join(nodePathDirname(systemSettingsRaw), "system-defaults.json")
	}
	systemDefaultsPath := getQwenSystemDefaultsPathWithCWD(procEnv, absWS)

	earlySnap := QwenSettings{
		globalQwenDir:         globalDir,
		WorkspaceDiscoveryErr: errors.Join(bootLocalErr, fallbackLocalErr),
		BlockingIOErr:         errors.Join(bootBlockingIOErr, fallbackBlockingIOErr),
	}

	var opErr error
	recordBlockingIO := func(err error) {
		if err != nil && errors.Is(err, tasks.ErrFIFO) {
			earlySnap.BlockingIOErr = errors.Join(earlySnap.BlockingIOErr, err)
		}
	}
	systemObj, hasSystem, sysLocalIOErr, err := loadLiteralSettingsLayerInRoot(localRoot, absWS, realWS, systemSettingsRaw, systemSettingsPath)
	if err != nil {
		recordBlockingIO(err)
		if sysLocalIOErr {
			earlySnap.WorkspaceDiscoveryErr = errors.Join(earlySnap.WorkspaceDiscoveryErr, err)
			earlySnap.LoadErr = err
			return earlySnap, err
		}
		opErr = errors.Join(opErr, err)
	}
	systemDefaultsObj, hasSystemDefaults, defLocalIOErr, err := loadLiteralSettingsLayerInRoot(localRoot, absWS, realWS, systemDefaultsRaw, systemDefaultsPath)
	if err != nil {
		recordBlockingIO(err)
		if defLocalIOErr {
			earlySnap.WorkspaceDiscoveryErr = errors.Join(earlySnap.WorkspaceDiscoveryErr, err)
			earlySnap.LoadErr = err
			return earlySnap, err
		}
		opErr = errors.Join(opErr, err)
	}
	userObj, hasUser, userLocalIOErr, err := loadHomeSettingsLayerInRoot(localRoot, absWS, realWS, globalDir, bootEnv["QWEN_HOME"] != "")
	if err != nil {
		recordBlockingIO(err)
		if userLocalIOErr {
			earlySnap.WorkspaceDiscoveryErr = errors.Join(earlySnap.WorkspaceDiscoveryErr, err)
			earlySnap.LoadErr = err
			return earlySnap, err
		}
		opErr = errors.Join(opErr, err)
	}
	if earlySnap.BlockingIOErr != nil {
		opErr = errors.Join(opErr, earlySnap.BlockingIOErr)
	}
	if opErr != nil {
		earlySnap.LoadErr = opErr
		return earlySnap, opErr
	}

	var wsObj *orderedJSONObj
	hasWS := false
	workspaceActive := false
	if ws != "" {
		canonWS, cerr := canonicalQwenTrustPathInRoot(localRoot, absWS, realWS, ws, "")
		if cerr != nil {
			earlySnap.WorkspaceDiscoveryErr = errors.Join(earlySnap.WorkspaceDiscoveryErr, cerr)
			earlySnap.LoadErr = cerr
			return earlySnap, cerr
		}
		canonHome := ""
		if home, herr := os.UserHomeDir(); herr == nil && home != "" {
			canonHome = canonicalQwenTrustPath(home, "")
		}
		canonGlobal, gerr := canonicalQwenTrustPathInRoot(localRoot, absWS, realWS, globalDir, absWS)
		if gerr != nil {
			earlySnap.WorkspaceDiscoveryErr = errors.Join(earlySnap.WorkspaceDiscoveryErr, gerr)
			earlySnap.LoadErr = gerr
			return earlySnap, gerr
		}
		sameAsGlobal := canonWS != "" && canonGlobal != "" && filepath.Clean(filepath.Join(canonWS, ".qwen")) == canonGlobal
		if canonWS != "" && canonWS != canonHome && !sameAsGlobal {
			workspaceActive = true
			var (
				raw  []byte
				rerr error
			)
			if localRoot != nil {
				qRel, qExists, _, qerr := resolveWorkspaceLocalHomeInRoot(localRoot, absWS, realWS, ".qwen")
				if qerr != nil {
					earlySnap.WorkspaceDiscoveryErr = errors.Join(earlySnap.WorkspaceDiscoveryErr, qerr)
					earlySnap.LoadErr = qerr
					return earlySnap, qerr
				}
				if qExists && qRel != "" {
					dirRoot, closeDir, oerr := openRealDirInRoot(localRoot, qRel)
					if oerr != nil {
						rerr = oerr
					} else {
						if lerr := checkLiteralPathLimitInRoot(dirRoot, "settings.json"); lerr != nil && errors.Is(lerr, tasks.ErrFIFO) {
							rerr = lerr
						} else {
							raw, rerr = readBoundedRegularFileInOpenRoot(dirRoot, "settings.json", maxQwenSettingsFileBytes)
						}
						closeDir()
					}
				} else {
					rerr = os.ErrNotExist
				}
			} else {
				rerr = os.ErrNotExist
			}
			if rerr == nil {
				if parsed, perr := parseOrderedJSONObject(stripSettingsJSONComments(raw)); perr == nil {
					wsObj = migrateQwenSettingsLayerInMemory(parsed)
					hasWS = true
				}
			} else if !isPathNotExistOrNotDir(rerr) {
				recordBlockingIO(rerr)
				earlySnap.WorkspaceDiscoveryErr = errors.Join(earlySnap.WorkspaceDiscoveryErr, rerr)
				earlySnap.LoadErr = rerr
				return earlySnap, rerr
			}
		}
	}

	rawSystemObj := systemObj
	rawSystemDefaultsObj := systemDefaultsObj
	rawUserObj := userObj
	rawWSObj := wsObj

	finalizeLayerSet := func(mode qwenProcessEnvEqualsMode) (QwenSettings, bool, error) {
		fixedMode := func() qwenProcessEnvEqualsMode { return mode }
		var sysObj, sysDefObj, uObj, wObj *orderedJSONObj
		if rawSystemObj != nil {
			sysObj = resolveEnvVarsInOrderedJSONValue(rawSystemObj, bootEnv, homeEnvFallback, fixedMode).(*orderedJSONObj)
		}
		if rawSystemDefaultsObj != nil {
			sysDefObj = resolveEnvVarsInOrderedJSONValue(rawSystemDefaultsObj, bootEnv, homeEnvFallback, fixedMode).(*orderedJSONObj)
		}
		if rawUserObj != nil {
			uObj = resolveEnvVarsInOrderedJSONValue(rawUserObj, bootEnv, homeEnvFallback, fixedMode).(*orderedJSONObj)
		}
		if rawWSObj != nil {
			wObj = resolveEnvVarsInOrderedJSONValue(rawWSObj, bootEnv, homeEnvFallback, fixedMode).(*orderedJSONObj)
		}

		trustCheckObj := mergeOrderedJSONObjects(sysDefObj, uObj, sysObj)
		folderTrustEnabled := folderTrustEnabledFromJSON(trustCheckObj)

		isTrusted := false
		var trustLocalErr error
		if ws != "" {
			dec, terr, trustBlockingIOErr := evalQwenWorkspaceTrustInRoot(localRoot, absWS, realWS, ws, ws, globalDir, folderTrustEnabled, bootEnv)
			if trustBlockingIOErr != nil {
				snap := earlySnap
				snap.BlockingIOErr = errors.Join(snap.BlockingIOErr, trustBlockingIOErr)
				if terr != nil {
					snap.WorkspaceDiscoveryErr = errors.Join(snap.WorkspaceDiscoveryErr, terr)
				}
				snap.LoadErr = errors.Join(snap.LoadErr, trustBlockingIOErr)
				return snap, false, snap.LoadErr
			}
			trustLocalErr = terr
			isTrusted = dec == qwenTrustAllowed
		}

		var safeWorkspaceObj *orderedJSONObj
		branchHasWS := hasWS
		if workspaceActive && isTrusted && wObj != nil {
			safeWorkspaceObj = stripWorkspaceRestrictedJSON(wObj)
		} else {
			branchHasWS = false
		}

		mergedObj := mergeOrderedJSONObjects(sysDefObj, uObj, safeWorkspaceObj, sysObj)

		var effective QwenSettings
		mergedBytes, err := marshalOrderedJSON(mergedObj)
		if err != nil {
			snap := earlySnap
			snap.LoadErr = err
			return snap, false, err
		}
		if err := json.Unmarshal(mergedBytes, &effective); err != nil {
			snap := earlySnap
			snap.LoadErr = err
			return snap, false, err
		}

		var (
			foundEnvFiles        []string
			overlayLocalErr      error
			overlayBlockingIOErr error
			overlayLoadErr       error
		)
		effective.envOverlay, foundEnvFiles, overlayLocalErr, overlayBlockingIOErr, overlayLoadErr = buildEffectiveQwenEnvOverlay(localRoot, absWS, realWS, effective, workspaceDir, globalDir, folderTrustEnabled, isTrusted, procEnv, bootEnv)
		effective.envLoaded = true
		effective.globalQwenDir = globalDir
		disc, discErr := collectQwenWorkspaceLocalConfigInRoot(localRoot, absWS, realWS, procEnv, bootEnv, foundEnvFiles, false)
		effective.WorkspaceLocalConfigRelPaths = disc.RelPaths
		effective.WorkspaceLocalHomeRelDirs = disc.HomeRelDirs
		effective.WorkspaceDiscoveryErr = errors.Join(bootLocalErr, fallbackLocalErr, trustLocalErr, overlayLocalErr, discErr)
		effective.BlockingIOErr = errors.Join(earlySnap.BlockingIOErr, overlayBlockingIOErr)
		if effective.BlockingIOErr != nil {
			effective.LoadErr = errors.Join(effective.LoadErr, effective.BlockingIOErr)
			return effective, false, effective.LoadErr
		}
		if overlayLoadErr != nil {
			effective.LoadErr = errors.Join(effective.LoadErr, overlayLoadErr)
			return effective, false, effective.LoadErr
		}

		anyLayer := hasSystem || hasSystemDefaults || hasUser || branchHasWS
		return effective, anyLayer, nil
	}

	launcherMode, launcherStatus := detectQwenLauncherRuntime(procEnv)
	if launcherStatus == qwenLauncherNormal &&
		launcherMode == qwenEnvEqualsUnknown &&
		orderedJSONLayersHaveEqualsEnvRef(rawSystemDefaultsObj, rawUserObj, rawWSObj, rawSystemObj) {
		glibcSnap, glibcAny, glibcErr := finalizeLayerSet(qwenEnvEqualsValuePrefix)
		muslSnap, muslAny, muslErr := finalizeLayerSet(qwenEnvEqualsReject)

		snap := glibcSnap
		snap.BlockingIOErr = errors.Join(glibcSnap.BlockingIOErr, muslSnap.BlockingIOErr)
		snap.WorkspaceDiscoveryErr = errors.Join(glibcSnap.WorkspaceDiscoveryErr, muslSnap.WorkspaceDiscoveryErr)
		snap.WorkspaceLocalConfigRelPaths = mergeSortedUniqueStrings(glibcSnap.WorkspaceLocalConfigRelPaths, muslSnap.WorkspaceLocalConfigRelPaths)
		snap.WorkspaceLocalHomeRelDirs = mergeSortedUniqueStrings(glibcSnap.WorkspaceLocalHomeRelDirs, muslSnap.WorkspaceLocalHomeRelDirs)
		if snap.BlockingIOErr != nil {
			snap.LoadErr = errors.Join(glibcSnap.LoadErr, muslSnap.LoadErr, snap.BlockingIOErr)
			return snap, snap.LoadErr
		}
		if glibcErr != nil && muslErr != nil {
			snap.LoadErr = errors.Join(glibcErr, muslErr)
			return snap, snap.LoadErr
		}
		if glibcErr != nil {
			snap.primaryBranchLoadErr = glibcErr
			snap.LoadErr = nil
		}
		alt := muslSnap
		snap.altBranch = &alt
		if !glibcAny && !muslAny {
			return snap, os.ErrNotExist
		}
		return snap, nil
	}

	effective, anyLayer, ferr := finalizeLayerSet(launcherMode)
	if effective.BlockingIOErr != nil {
		return effective, effective.LoadErr
	}
	if launcherStatus == qwenLauncherNonExec {
		effective.NonExecLauncher = true
		effective.LoadErr = errors.Join(effective.LoadErr, errors.New("qwen launcher terminates before executing Qwen"))
		return effective, effective.LoadErr
	}
	if ferr != nil {
		return effective, ferr
	}
	if !anyLayer {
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
		if len(named.Models) == 0 {
			continue
		}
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
			wireSet := m.WireAPISet || m.WireAPI != ""
			eligibleProto := protocol != "" && (protocol == selectedAuthType ||
				((wireSet || providerProto == "openai-responses") &&
					(protocol == "openai" || protocol == "openai-responses")))
			if m.ID != resolvedModel || !eligibleProto {
				continue
			}
			candidates = append(candidates, candidate{model: m, authType: protocol})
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

// trimECMAScriptSpace strips leading and trailing ECMA-262 WhiteSpace/LineTerminator
// characters (matching JavaScript String.prototype.trim(): includes U+FEFF and all
// Unicode Zs, excludes U+0085).
func trimECMAScriptSpace(s string) string {
	return strings.TrimFunc(s, isECMAScriptWhiteSpace)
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
	if settings.LoadErr != nil || settings.NonExecLauncher {
		return "", "", "", false
	}
	committedAuthType := resolveQwenSelectedAuthType(settings)
	if settings.altBranch == nil {
		return resolveQwenActiveEndpointSingleWithAuth(requestedModel, committedAuthType, settings)
	}
	if settings.primaryBranchLoadErr != nil || settings.altBranch.LoadErr != nil || settings.altBranch.primaryBranchLoadErr != nil {
		return "", "", "", false
	}
	a1, m1, b1, ok1 := resolveQwenActiveEndpointSingleWithAuth(requestedModel, committedAuthType, settings)
	a2, m2, b2, ok2 := resolveQwenActiveEndpointSingleWithAuth(requestedModel, committedAuthType, *settings.altBranch)
	if a1 == a2 && m1 == m2 && b1 == b2 && ok1 == ok2 {
		return a1, m1, b1, ok1
	}
	return "", "", "", false
}

func resolveQwenActiveEndpointSingleWithAuth(requestedModel, selectedAuthType string, settings QwenSettings) (authType, modelID, baseURL string, hasBaseURL bool) {
	if settings.LoadErr != nil || settings.NonExecLauncher {
		return "", "", "", false
	}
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
		if resolvedFromSettings && authType != "qwen-subscription" {
			if settings.Model.BaseURL.Set && !settings.Model.BaseURL.Null && settings.Model.BaseURL.Value != "" {
				for i := range providers {
					if providers[i].ID == modelID && providers[i].BaseURL == settings.Model.BaseURL.Value {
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
		if matched != nil && isQwenStringPresent(matched.BaseURL) {
			return authType, modelID, matched.BaseURL, true
		}
	}

	if baseEnv := qwenAuthEnvBaseURLVar(authType); baseEnv != "" {
		if rawVal, ok := settings.lookupEnv(baseEnv); ok && isQwenStringPresent(rawVal) {
			return authType, modelID, rawVal, true
		}
	}

	if isQwenStringPresent(settings.Security.Auth.BaseURL) {
		return authType, modelID, settings.Security.Auth.BaseURL, true
	}
	return authType, modelID, "", false
}

func isEscapedQuote(s []byte, quotePos int) bool {
	index := quotePos - 1
	backslashCount := 0
	for index >= 0 && s[index] == '\\' {
		index--
		backslashCount++
	}
	return backslashCount%2 == 1
}

func isJSSpaceRune(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\r', '\v', '\f',
		'\u00A0', '\uFEFF', '\u1680',
		'\u2028', '\u2029', '\u202F', '\u205F', '\u3000':
		return true
	}
	return r >= '\u2000' && r <= '\u200A'
}

func stripCommentWithWhitespace(segment []byte) []byte {
	out := make([]byte, 0, len(segment))
	for i := 0; i < len(segment); {
		r, size := utf8.DecodeRune(segment[i:])
		if r != utf8.RuneError || size != 1 {
			if isJSSpaceRune(r) {
				out = append(out, segment[i:i+size]...)
			} else {
				out = append(out, ' ')
			}
		} else {
			out = append(out, ' ')
		}
		i += size
	}
	return out
}

// stripSettingsJSONComments matches Qwen 0.29.5 readSettingsLayers
// (chunk-IH52ZLCU.js + node_modules/strip-json-comments/index.js in chunk-EKRCICRK.js):
// strips at most one leading UTF-8 BOM, then strips // (terminated only by \r\n or \n,
// NOT bare \r) and /* ... */ (including unclosed /* and /*/ to EOF) comments outside JSON
// strings, replacing non-whitespace comment characters with ASCII space while preserving
// JS whitespace runes. Trailing commas are NOT stripped so strict JSON parsing rejects them.
func stripSettingsJSONComments(raw []byte) []byte {
	s := bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})

	const (
		commentNone   = 0
		commentSingle = 1
		commentMulti  = 2
	)

	insideString := false
	insideComment := commentNone
	offset := 0
	out := make([]byte, 0, len(s))

	for i := 0; i < len(s); i++ {
		c := s[i]
		hasNext := i+1 < len(s)
		var next byte
		if hasNext {
			next = s[i+1]
		}

		if insideComment == commentNone && c == '"' {
			if !isEscapedQuote(s, i) {
				insideString = !insideString
			}
		}
		if insideString {
			continue
		}

		if insideComment == commentNone && c == '/' && hasNext && next == '/' {
			out = append(out, s[offset:i]...)
			offset = i
			insideComment = commentSingle
			i++
		} else if insideComment == commentSingle && c == '\r' && hasNext && next == '\n' {
			i++
			insideComment = commentNone
			out = append(out, stripCommentWithWhitespace(s[offset:i])...)
			offset = i
			continue
		} else if insideComment == commentSingle && c == '\n' {
			insideComment = commentNone
			out = append(out, stripCommentWithWhitespace(s[offset:i])...)
			offset = i
		} else if insideComment == commentNone && c == '/' && hasNext && next == '*' {
			out = append(out, s[offset:i]...)
			offset = i
			insideComment = commentMulti
			i++
			continue
		} else if insideComment == commentMulti && c == '*' && hasNext && next == '/' {
			i++
			insideComment = commentNone
			out = append(out, stripCommentWithWhitespace(s[offset:i+1])...)
			offset = i + 1
			continue
		}
	}

	if insideComment != commentNone {
		out = append(out, stripCommentWithWhitespace(s[offset:])...)
	} else {
		out = append(out, s[offset:]...)
	}
	return out
}

func isJSONASCIIWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// PlainJSON converts JSON with comments, as harness settings files may be, to standard JSON.
func PlainJSON(raw []byte) ([]byte, error) { return sanitizeJSONC(raw) }

// sanitizeJSONC strips at most one leading UTF-8 BOM, single-line // (CR or LF terminated)
// and closed block /* */ comments outside JSON string literals, and valid trailing commas
// before } or ] outside JSON string literals, returning an error on unterminated block comments.
func sanitizeJSONC(raw []byte) ([]byte, error) {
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
				for i < len(raw) && raw[i] != '\n' && raw[i] != '\r' {
					i++
				}
				continue
			}
			if raw[i+1] == '*' {
				i += 2
				closed := false
				for i+1 < len(raw) {
					if raw[i] == '*' && raw[i+1] == '/' {
						i += 2
						closed = true
						break
					}
					i++
				}
				if !closed {
					return nil, errors.New("unterminated JSONC block comment")
				}
				noComments = append(noComments, ' ')
				continue
			}
		}
		noComments = append(noComments, c)
		i++
	}

	// Pass 2: strip valid trailing commas before } or ] outside JSON strings.
	out := make([]byte, 0, len(noComments))
	inString = false
	escaped = false
	var prevNonWS byte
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
				prevNonWS = '"'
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
			for j < len(noComments) && isJSONASCIIWhitespace(noComments[j]) {
				j++
			}
			if j < len(noComments) && (noComments[j] == '}' || noComments[j] == ']') &&
				prevNonWS != 0 && prevNonWS != '{' && prevNonWS != '[' && prevNonWS != ',' && prevNonWS != ':' {
				continue
			}
			out = append(out, c)
			prevNonWS = ','
			continue
		}
		out = append(out, c)
		if !isJSONASCIIWhitespace(c) {
			prevNonWS = c
		}
	}
	return out, nil
}
