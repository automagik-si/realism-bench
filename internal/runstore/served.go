package runstore

import (
	"regexp"
	"slices"
	"strings"
)

var (
	modelRevision = regexp.MustCompile(`@(refs/.*|[^/]*)$`)
	modelDate     = regexp.MustCompile(`-(\d{8}|\d{4}-\d{2}-\d{2})$`)
	// bedrockVersion and bedrockPrefix are what "us.anthropic.claude-opus-5-6-v1:0" adds to a name.
	bedrockVersion = regexp.MustCompile(`(-v\d+)?:0(:\d+k)?$`)
	bedrockPrefix  = regexp.MustCompile(`^(?:[a-z]{2,6}(?:-gov)?\.)?[a-z]+\.([a-z].*?)(?:-v\d+)?$`)
	weightsFormat  = regexp.MustCompile(`(-\d{5}-of-\d{5})?[.-](gguf|safetensors)$`)
	// weightsPrecision is the precision of the same weights, as an Ollama tag or in a file name.
	weightsPrecision = regexp.MustCompile(`[:.-](ud-)?(i?q\d\w*|b?f(16|32)|(fp|int|nvfp|mxfp)\d+)$`)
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
		name = weightsFormat.ReplaceAllString(bedrockVersion.ReplaceAllString(modelDate.ReplaceAllString(name, ""), ""), "")
	}
	return name
}

// comparableModel reduces a model name to what tells two models apart: no path, provider, revision,
// date, effort or file format. For weights with a precision it also returns the name without it.
func comparableModel(name string) (key, weights string) {
	name = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), `\`, "/")
	name = modelRevision.ReplaceAllString(name, "")
	name = name[strings.LastIndex(name, "/")+1:]
	isWeights := strings.Contains(name, ":") || weightsFormat.MatchString(name)
	key = withoutEndings(name)
	if !weightsFormat.MatchString(name) { // "mistral.q4_k_m.gguf" is no name of Bedrock
		key = withoutEndings(bedrockPrefix.ReplaceAllString(key, "$1"))
	}
	if weights = key; isWeights {
		weights = withoutEndings(weightsPrecision.ReplaceAllString(key, ""))
	}
	return strings.ReplaceAll(key, ".", "-"), strings.ReplaceAll(weights, ".", "-")
}

// DeclaredModels returns every name that the run gives to its own model. Aliases are never cleaned
// elsewhere, and the host in one is no vendor.
func (m RunMeta) DeclaredModels() []string {
	names := []string{m.Model, m.ProducingRoute}
	for _, alias := range m.ModelAliases {
		names = append(names, CanonicalModel(alias, nil, m.isLocalMeta() || m.hasLocalModelHint()))
	}
	if m.Recipe != nil {
		names = append(names, m.Recipe.Model, m.Recipe.WeightsRepo)
	}
	return names
}

// ownModel returns the test whether a name from the session log is the run's own model. It must see
// the names before any cleaning, which can hide what tells them apart. The vendors of public, the
// run's public model, decide first: no declared name makes a model of another judge's vendor the
// run's own. The vendor of a declared name is the one that its public form shows.
func (m RunMeta) ownModel(public string, isLocal bool) func(name string) bool {
	vendors := ModelFamilies(public)
	foreign := func(name string) bool {
		for vendor := range ModelFamilies(name) {
			if !vendors[vendor] {
				return true
			}
		}
		return strings.Contains(name, "%") // an encoded name can hold any vendor
	}
	var own []string
	for _, name := range append(m.DeclaredModels(), public) {
		if key, _ := comparableModel(name); key != "" && !foreign(CanonicalModel(name, nil, isLocal)) && !IsPlaceholderModel(name) && !IsPlaceholderModel(public) {
			own = append(own, key)
		}
	}
	return func(name string) bool {
		key, weights := comparableModel(name)
		return !foreign(name) && (slices.Contains(own, key) || slices.Contains(own, weights))
	}
}
