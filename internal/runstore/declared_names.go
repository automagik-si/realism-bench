package runstore

import (
	"regexp"
	"slices"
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

// What a refused name seems to hold. Only the message depends on it, and what RouteToRecord keeps.
const (
	privatePath    = "a file path"
	privateWindows = "a Windows path"
	privateHost    = "a host, a port or an unknown tag"
	privateLogin   = "a login, or an unknown revision after @"
	privateQuery   = "a query, a fragment, a variable or encoded text"
	privateOther   = "more than a public model name"
)

// A declared name is published only when all of it matches the forms below. Nothing looks for
// private data, because a search always misses a form of it.
const (
	quantPart = `(?:ud-|i1-)?i?q\d{1,2}(?:_(?:\d|k|xxs|xs|s|m|l|xl))*|(?:b?f|fp|int|nvfp|mxfp|nf)\d{1,2}|w\d{1,2}a\d{1,2}|` +
		`\d(?:\.\d{1,2})?[_-]?(?:bits?|bpw)|gptq|awq|exl[23]|\d{2,3}g|actorder_(?:true|false)`
	datePart    = `20\d{6}|20\d{2}-\d{2}-\d{2}|\d{2}-20\d{2}`
	versionPart = `v\d{1,3}(?:\.\d{1,3}){0,2}`
	tagPart     = quantPart + `|` + datePart + `|` + versionPart + `|2[3-9](?:0[1-9]|1[0-2])|\d{1,3}(?:\.\d{1,2})?[bmk]|\d{1,2}x\d{1,3}b|[ae]\d{1,3}b|` +
		`latest|free|nitro|floor|online|extended|exacto|cloud|instruct|it|chat|base|text|thinking|think|reasoning|coder|code|vision|vl|tools|` +
		`mini|small|medium|large|low|high|max|fast|flash|pro|turbo|preview|beta|distill|qat|mlx|gguf|uncensored`
	awsRegion = `(?:us|eu|ap|ca|sa|me|af|cn)(?:-gov)?-(?:north|south|east|west|central|northeast|northwest|southeast|southwest)-\d`
)

var (
	nameWord     = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9_-]{0,126}[A-Za-z0-9])?$`)
	nameVersion  = regexp.MustCompile(`\d+(?:\.\d+){1,2}`) // two dots at most: an IPv4 address has three
	nameEnding   = regexp.MustCompile(`(?i)(?:(?:\.(?:` + quantPart + `))?(?:-\d{5}-of-\d{5})?\.(?:gguf|safetensors)|\.cpp|\.js)$`)
	nameTag      = regexp.MustCompile(`(?i)^(?:` + tagPart + `)(?:[-_](?:` + tagPart + `))*$`)
	nameRevision = regexp.MustCompile(`(?i)^(?:main|master|latest|[0-9a-f]{7,40}|sha256:[0-9a-f]{12,64}|\d{1,3}\.\d{1,3}(?:\.\d{1,3})?|` +
		datePart + `|` + versionPart + `|(?:` + quantPart + `)(?:[-_](?:` + quantPart + `))*)$`)
	// bedrockName is "us.anthropic.claude-opus-5-6-v1:0". Every such model has a digit or "-" in its
	// name, and "meta.local" has not.
	bedrockName = regexp.MustCompile(`^(?:(?:us|eu|apac|global|us-gov|au|jp|ca)\.)?` +
		`(?:ai21|amazon|anthropic|cohere|deepseek|google|meta|minimax|mistral|moonshot|moonshotai|nvidia|openai|qwen|stability|twelvelabs|writer|zai)` +
		`\.([a-z0-9._-]*[\d-][a-z0-9._-]*)(?::\d{1,2}(?::\d{1,4}k)?)?$`)
	// routePart is a leading part that only says who serves the model, besides knownPublicModelPrefixes.
	routePart = regexp.MustCompile(`^(?:bedrock|converse|` + awsRegion + `|arn:aws(?:-cn|-us-gov)?:bedrock:(?:` + awsRegion + `)?::foundation-model|` +
		`vertex|vertex_ai|publishers|accounts|fireworks|fireworks_ai|azure|azure_ai|gemini|groq|cerebras|together|together_ai|deepinfra|nvidia_nim|sambanova|` +
		`workers-ai|@cf|@hf|litellm|litellm_proxy|custom_openai|library|deepseek-ai|zai|zai-org|z\.ai|x\.ai|cohere|ai21)$`)
	publicLink = regexp.MustCompile(`(?i)^(?:(?:https?://)?(?:www\.)?(?:huggingface\.co|hf\.co|github\.com|modelscope\.cn|ollama\.com|registry\.ollama\.ai|openrouter\.ai)/|hf://)`)
	linkView   = map[string]bool{"tree": true, "blob": true, "resolve": true, "raw": true}
	// noPublicWord are words that start a path or name this machine.
	noPublicWord = map[string]bool{"home": true, "users": true, "user": true, "srv": true, "mnt": true, "root": true, "var": true, "tmp": true, "opt": true,
		"etc": true, "usr": true, "media": true, "volumes": true, "private": true, "localhost": true}
	windowsDrive = regexp.MustCompile(`(?:^|/)\s*[A-Za-z]:(?:[^:]|$)`)
)

// isNameWord reports whether part is one plain word: letters, digits, "-" and "_", with dots only
// inside a version.
func isNameWord(part string) bool {
	return nameWord.MatchString(nameVersion.ReplaceAllString(part, "0")) && !noPublicWord[strings.ToLower(part)]
}

func isFileWord(part string) bool { return isNameWord(nameEnding.ReplaceAllString(part, "")) }

func isRoute(part string) bool {
	part = strings.ToLower(part)
	return knownPublicModelPrefixes[part] || routePart.MatchString(part)
}

// isPublicLeaf reports whether part is a model with at most one tag, one revision and "[1m]".
func isPublicLeaf(part string) bool {
	part = strings.TrimSuffix(part, "[1m]")
	if m := bedrockName.FindStringSubmatch(strings.ToLower(part)); m != nil {
		return isNameWord(m[1])
	}
	part, revision, revised := strings.Cut(part, "@")
	model, tag, tagged := strings.Cut(part, ":")
	return isFileWord(model) && (!tagged || nameTag.MatchString(tag)) && (!revised || nameRevision.MatchString(revision))
}

// isPublicName reports whether all of name reads as a public model name. When CanonicalModel cleans
// the name before anybody sees it, one more word may lead, which it cuts off: "my-host/org/model".
func isPublicName(name string, cleaned bool) bool {
	name = strings.TrimSpace(name)
	if len(splitModelParts(name)) == 0 {
		return true // refused elsewhere, as no model
	}
	link := publicLink.FindString(name)
	parts := strings.Split(strings.TrimSuffix(name[len(link):], "/"), "/")
	if link != "" {
		if len(parts) > 3 && linkView[parts[2]] {
			if !nameRevision.MatchString(parts[3]) || slices.ContainsFunc(parts[4:], func(p string) bool { return !isFileWord(p) }) {
				return false
			}
			parts = parts[:2]
		}
		if len(parts) < 2 {
			return false
		}
	} else {
		cutRoutes := func() {
			for len(parts) > 1 && isRoute(parts[0]) {
				parts = parts[1:]
			}
		}
		if cutRoutes(); cleaned && len(parts) > 2 && isNameWord(parts[0]) {
			parts = parts[1:]
			cutRoutes()
		}
	}
	if len(parts) == 3 && strings.HasSuffix(strings.ToLower(parts[1]), "-gguf") { // a file of a repository
		if !isFileWord(parts[2]) {
			return false
		}
		parts = parts[:2]
	}
	return len(parts) == 1 && isPublicLeaf(parts[0]) || len(parts) == 2 && isNameWord(parts[0]) && isPublicLeaf(parts[1])
}

// privateNameKind returns "" for a public name, and otherwise what the name seems to hold.
func privateNameKind(name string, cleaned bool) string {
	if isPublicName(name, cleaned) {
		return ""
	}
	name = strings.TrimSpace(name)
	low := strings.ToLower(name)
	folder := slices.ContainsFunc(strings.Split(low, "/"), func(part string) bool {
		part = strings.TrimSpace(part)
		return strings.HasPrefix(part, ".") || strings.HasPrefix(part, "~") || noPublicWord[part] && part != "localhost"
	})
	switch {
	case strings.Contains(name, `\`), windowsDrive.MatchString(name):
		return privateWindows
	case strings.HasPrefix(name, "/"), strings.HasPrefix(low, "file:"), folder && !strings.ContainsAny(name, "@:"):
		return privatePath
	case strings.Contains(name, "@"):
		return privateLogin
	case strings.ContainsAny(name, "?#%$"):
		return privateQuery
	case strings.ContainsAny(name, ":."), strings.Contains(low, "localhost"):
		return privateHost
	}
	return privateOther
}

func checkDeclaredName(field, name string, cleaned bool) error {
	if kind := privateNameKind(name, cleaned); kind != "" {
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
	if err := checkDeclaredName("recipe.model", r.Model, true); err != nil {
		return err
	}
	return checkDeclaredName("recipe.weights_repo", r.WeightsRepo, false)
}

// CheckNames returns a PrivateNameError for the first name that the run gives to its model
// and that must not be published. It needs the names as they were declared: cleaning
// "/home/alice/qwen4" leaves "alice/qwen4", which reads as a public name.
func (m RunMeta) CheckNames() error {
	if err := checkDeclaredName("model", m.Model, true); err != nil {
		return err
	}
	if err := checkDeclaredName("producing_route", m.ProducingRoute, true); err != nil {
		return err
	}
	return m.Recipe.CheckNames()
}

// RouteToRecord returns the producing route that the runner stores: the host-neutral form of model.
// A path stays as it is when that form would still hold a folder, which can be a user's name and
// would read as an organization.
func RouteToRecord(model string, isLocal bool) string {
	route := CanonicalModel(model, nil, isLocal)
	if kind := privateNameKind(model, true); (kind == privatePath || kind == privateWindows) && strings.Contains(strings.TrimPrefix(route, "local/"), "/") {
		return strings.TrimSpace(model)
	}
	return route
}
