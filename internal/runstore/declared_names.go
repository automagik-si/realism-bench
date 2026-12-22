package runstore

import (
	"regexp"
	"strings"
)

// PrivateNameError says which declared name must not be published and why. It never holds the name.
type PrivateNameError struct {
	Field string // as in meta.json, such as "recipe.weights_repo"
	Kind  string
}

func (e *PrivateNameError) Error() string {
	return e.Field + " holds " + e.Kind + "; give the model's public name instead, such as org/model"
}

const (
	privatePath    = "a file path"
	privateWindows = "a Windows path"
	privateHost    = "a private host name or IP address"
	privateLogin   = "a login, or an unknown revision after @"
	privateQuery   = "a query, a fragment, a variable or encoded text"
)

var (
	namedRegistry = regexp.MustCompile(`(?i)^(hf|huggingface|ollama):/{1,2}`)
	// A foundation model of Bedrock has no account number in its ARN.
	bedrockARN = regexp.MustCompile(`^(bedrock/)?arn:aws[a-z-]*:bedrock:[a-z0-9-]*::foundation-model/`)
	// Cloudflare's names start with "@cf/" or "@hf/".
	cloudflareName = regexp.MustCompile(`(^|/)@(cf|hf)/`)
	// publicRevision is what follows "@" in an honest name: a date, a version, a commit, a digest,
	// a usual branch, or a branch that names the precision, such as "gptq-4bit-32g".
	publicRevision = regexp.MustCompile(`(?i)^(\d{4}-\d{2}-\d{2}|v?\d+([.:_]\d+)*|[0-9a-f]{7,40}|sha256:[0-9a-f]{12,64}|main|master|latest|default|refs/[\w./-]+|([\w.-]*[_-])?\d+(\.\d+)?_?(bit|bits|bpw)([_-][\w.-]*)?)$`)
	ipv4Inside     = regexp.MustCompile(`(^|[^\d.])((25[0-5]|2[0-4]\d|1?\d?\d)\.){3}(25[0-5]|2[0-4]\d|1?\d?\d)($|[^\d.])`)
	ipv6Bracket    = regexp.MustCompile(`\[[^\]]*:[^\]]*\]`)
	// portTag is ":8000" at the end of a name. ":2407" is a release in Ollama's names.
	portTag     = regexp.MustCompile(`^\d{4,5}$`)
	releaseTag  = regexp.MustCompile(`^2[3-9](0[1-9]|1[0-2])$`)
	hostEnding  = regexp.MustCompile(`^[a-z]{2,}$`)
	leafHostTLD = regexp.MustCompile(`^(com|net|org|io|dev|app|me|xyz|cloud|info|biz|tech|site|online|example|test|invalid)$`)
	// privateRoots are folders at the start of a path. A model's name has none before two more parts.
	privateRoots = map[string]bool{"home": true, "users": true, "srv": true, "mnt": true, "root": true, "var": true,
		"tmp": true, "opt": true, "etc": true, "media": true, "volumes": true, "private": true}
	// publicModelHosts serve models or their code to everybody.
	publicModelHosts = map[string]bool{"huggingface.co": true, "www.huggingface.co": true, "hf.co": true, "github.com": true, "www.github.com": true,
		"raw.githubusercontent.com": true, "gitlab.com": true, "modelscope.cn": true, "www.modelscope.cn": true, "modelscope.ai": true,
		"ollama.com": true, "registry.ollama.ai": true, "openrouter.ai": true, "ghcr.io": true, "docker.io": true, "nvcr.io": true}
	// Endings of two letters that are no countries here: "model.Q4.pt", "whisper.base.en".
	noCountry = map[string]bool{"pt": true, "en": true}
)

// hostLike reports whether a part of a name can only be a host that is not known to be public.
func hostLike(part string, leaf bool) bool {
	host := strings.ToLower(strings.TrimSuffix(part, "."))
	if isPrivateRoleHost(host) {
		return true
	}
	labels := strings.Split(host, ".")
	last := labels[len(labels)-1]
	switch {
	case len(labels) < 2 || publicModelHosts[host] || last == "cpp" || !hostEnding.MatchString(last):
		return false
	case last == "ai": // "z.ai/glm-5" is a vendor
		return len(labels) > 2
	case leaf: // "model.gguf" is a file
		return leafHostTLD.MatchString(last) || len(last) == 2 && len(labels) > 2 && !noCountry[last]
	}
	return true
}

// privateNameKind returns what makes a declared model name unfit to publish, or "". It refuses only
// what a public name does not have. "alice-box/qwen4" and "qwen4:alice" read as public names and pass.
func privateNameKind(name string) string {
	name = strings.TrimSpace(name)
	name = bedrockARN.ReplaceAllString(namedRegistry.ReplaceAllString(name, ""), "")
	name = strings.TrimSuffix(cloudflareName.ReplaceAllString(name, "$1"), "[1m]")
	switch {
	case len(splitModelParts(name)) == 0:
		return "" // refused elsewhere, as no model
	case strings.Contains(name, `\`):
		return privateWindows
	case strings.HasPrefix(strings.ToLower(name), "file:"), len(name) > 1 && name[0] == '/' && name[1] != ' ':
		return privatePath
	case ipv4Inside.MatchString(name), ipv6Bracket.MatchString(name):
		return privateHost
	}
	base, revision, revised := strings.Cut(name, "@")
	if revised {
		_, tag, _ := strings.Cut(base[strings.LastIndex(base, "/")+1:], ":")
		if base == "" || !publicRevision.MatchString(revision) || tag != "" && !strings.HasPrefix(revision, "sha256:") {
			return privateLogin
		}
	}
	if strings.ContainsAny(name, "?#%$") {
		return privateQuery
	}
	if _, rest, isURL := strings.Cut(base, "://"); isURL {
		host, _, _ := strings.Cut(rest, "/")
		if !publicModelHosts[strings.ToLower(host)] {
			return privateHost
		}
		base = rest
	}
	parts := strings.Split(strings.TrimRight(base, "/ "), "/")
	for i, part := range parts {
		part = strings.TrimSpace(part)
		after := len(parts) - 1 - i
		switch {
		case after > 0 && len(part) == 2 && isDrivePrefix(part):
			return privateWindows
		case strings.HasPrefix(part, "."), strings.HasPrefix(part, "~"), after > 1 && privateRoots[strings.ToLower(part)]:
			return privatePath
		case after > 0 && strings.Contains(part, ":"), hostLike(part, after == 0):
			return privateHost
		}
		if host, tag, tagged := strings.Cut(part, ":"); tagged {
			if portTag.MatchString(tag) && !releaseTag.MatchString(tag) || hostLike(host, true) {
				return privateHost
			}
		}
	}
	return ""
}

func checkDeclaredName(field, name string) error {
	if kind := privateNameKind(name); kind != "" {
		return &PrivateNameError{Field: field, Kind: kind}
	}
	return nil
}

// CheckNames returns a PrivateNameError for the first name in the recipe that must not be
// published.
func (r *RecipeInfo) CheckNames() error {
	if r == nil {
		return nil
	}
	if err := checkDeclaredName("recipe.model", r.Model); err != nil {
		return err
	}
	return checkDeclaredName("recipe.weights_repo", r.WeightsRepo)
}

// CheckNames returns a PrivateNameError for the first name that the run gives to its model
// and that must not be published. It needs the names as they were declared: cleaning
// "/home/alice/qwen4" leaves "alice/qwen4", which reads as a public name.
func (m RunMeta) CheckNames() error {
	if err := checkDeclaredName("model", m.Model); err != nil {
		return err
	}
	if err := checkDeclaredName("producing_route", m.ProducingRoute); err != nil {
		return err
	}
	return m.Recipe.CheckNames()
}

// RouteToRecord returns the producing route that the runner stores: the host-neutral form of model.
// A path stays as it is when that form would still hold a folder, which can be a user's name and
// would read as an organization.
func RouteToRecord(model string, isLocal bool) string {
	route := CanonicalModel(model, nil, isLocal)
	if kind := privateNameKind(model); (kind == privatePath || kind == privateWindows) && strings.Contains(strings.TrimPrefix(route, "local/"), "/") {
		return strings.TrimSpace(model)
	}
	return route
}
