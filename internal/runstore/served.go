package runstore

import (
	"path"
	"regexp"
	"strings"
)

var (
	modelRevision = regexp.MustCompile(`@(refs/.*|[^/]*)$`)
	modelDate     = regexp.MustCompile(`-(\d{8}|\d{4}-\d{2}-\d{2})$`)
	// bedrockModel is a name of Amazon Bedrock: "us.anthropic.claude-opus-5-6-v1:0". Another
	// version than "-v1" stays part of the name.
	bedrockModel = regexp.MustCompile(`^(?:[a-z]{2,6}(?:-gov)?\.)?(?:openai\.(gpt-oss-.+?)-1:0|` +
		`(?:ai21|amazon|anthropic|cohere|deepseek|google|meta|minimax|mistral|moonshot|moonshotai|nvidia|openai|qwen|stability|twelvelabs|writer|zai)` +
		`\.(.+?)(?:-v1)?(?::0)?(?::\d+k)?)$`)
	weightsFormat = regexp.MustCompile(`(-\d{5}-of-\d{5})?[.-](gguf|safetensors)$`)
	// weightsPrecision is the precision of the same weights, as an Ollama tag or in a file name.
	weightsPrecision = regexp.MustCompile(`[:.-](ud-)?(i?q\d(_(xxs|[a-z0-9]{1,2}))*|b?f(16|32)|(fp|int|nvfp|mxfp)\d+)$`)
	// nameEndings are endings that do not make another model. "-tiered" is agy's marker for a price
	// that depends on the prompt size; ":free" to ":online" choose a route of OpenRouter.
	nameEndings = append([]string{"[1m]", "-latest", "-tiered", "-fast", ":latest", ":free", ":nitro", ":floor", ":online"}, ModelEffortSuffixes...)
)

// withoutEndings cuts the endings of a name that do not make another model.
func withoutEndings(name string) string {
	for before := ""; before != name; {
		before = name
		for _, ending := range nameEndings {
			name = strings.TrimSuffix(name, ending)
		}
		name = weightsFormat.ReplaceAllString(modelDate.ReplaceAllString(name, ""), "")
	}
	return name
}

// comparableModel reduces a model name to what tells two models apart: no path, provider, revision,
// date, effort or file format. For weights with a precision it also returns the name without it.
func comparableModel(name string) (key, weights string) {
	name = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), `\`, "/")
	name = strings.TrimRight(modelRevision.ReplaceAllString(name, ""), "/")
	name = name[strings.LastIndex(name, "/")+1:]
	key = withoutEndings(name)
	file := weightsFormat.MatchString(name)
	if !file { // "mistral.q4_k_m.gguf" is no name of Bedrock
		key = withoutEndings(bedrockModel.ReplaceAllString(key, "$1$2"))
	}
	if weights = key; file || strings.Contains(key, ":") {
		weights = withoutEndings(weightsPrecision.ReplaceAllString(key, ""))
	}
	return strings.ReplaceAll(key, ".", "-"), strings.ReplaceAll(weights, ".", "-")
}

// Route returns the name under which the run's model was called: its producing route or, for older
// runs, its only alias or its own model. An upload carries this name and no other alias.
func (m RunMeta) Route() string {
	switch {
	case CanonicalModel(m.ProducingRoute, nil, false) != "default": // an empty one is "default", too
		return m.ProducingRoute
	case len(m.ModelAliases) == 1:
		return m.ModelAliases[0]
	case len(m.ModelAliases) == 0:
		return m.Model
	}
	return ""
}

// DeclaredModels returns every name that the run gives to its own model.
func (m RunMeta) DeclaredModels() []string {
	names := []string{m.Model, m.Route()}
	if m.Recipe != nil {
		names = append(names, m.Recipe.Model, m.Recipe.WeightsRepo)
	}
	return names
}

// ownModel returns the test whether a name from the session log is the run's own model, and what
// the public sees of it. It must see the names before any cleaning, which can hide what tells them
// apart. The vendors of public, the run's public model, decide first: no declared name makes a model
// of another judge's vendor the run's own. The vendor of a declared name is the one that its public
// form shows. A name that is only declared shows as declared, so that everybody can see it, but
// without the path or host before it.
func (m RunMeta) ownModel(public string, isLocal bool) func(name string) (shown string, own bool) {
	vendors := ModelFamilies(public)
	foreign := func(name string) bool {
		for vendor := range ModelFamilies(name) {
			if !vendors[vendor] {
				return true
			}
		}
		return strings.Contains(name, "%") // an encoded name can hold any vendor
	}
	shownAs := map[string]string{}
	declare := func(name, shown string) {
		if IsPlaceholderModel(public) || IsPlaceholderModel(name) || foreign(CanonicalModel(name, nil, isLocal)) {
			return
		}
		key, weights := comparableModel(name)
		if same, _ := comparableModel(shown); same != key {
			shown = public // hidden, or not recognised the next time
		}
		for _, k := range []string{key, weights} {
			if _, taken := shownAs[k]; k != "" && !taken {
				shownAs[k] = shown
			}
		}
	}
	declare(public, public)
	if m.Recipe != nil && len(splitModelParts(m.Recipe.Model)) > 0 {
		declare(m.Recipe.Model, public)
	} else {
		declare(m.Model, public)
	}
	declare(m.Route(), publicServedName(path.Base(m.Route()), isLocal))
	if m.Recipe != nil {
		declare(m.Recipe.WeightsRepo, publicServedName(path.Base(m.Recipe.WeightsRepo), isLocal))
	}
	return func(name string) (string, bool) {
		if foreign(name) {
			return "", false
		}
		key, weights := comparableModel(name)
		if shown, own := shownAs[key]; own {
			return shown, true
		}
		shown, own := shownAs[weights]
		return shown, own
	}
}

// IsOwnModel reports whether a name in the ModelsServed of public metadata is the run's own model.
func (m RunMeta) IsOwnModel(name string) bool {
	_, own := m.ownModel(m.Model, m.isLocalMeta() || m.hasLocalModelHint())(name)
	return own
}
