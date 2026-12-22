package server

import (
	"regexp"
	"strings"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

var modelDate = regexp.MustCompile(`-(\d{8}|\d{4}-\d{2}-\d{2})$`)

// comparableModel reduces a model name to what tells two models apart. Names are stored as the
// harness logged them, and compared only through this function.
func comparableModel(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name, _, _ = strings.Cut(name, "@") // the revision of a weights repository
	name = name[strings.LastIndex(name, "/")+1:]
	for before := ""; before != name; {
		before = name
		// "-tiered" is agy's marker for a price that depends on the prompt size.
		for _, suffix := range append([]string{"[1m]", "-latest", "-tiered", "-fast"}, runstore.ModelEffortSuffixes...) {
			name = strings.TrimSuffix(name, suffix)
		}
		name = modelDate.ReplaceAllString(name, "")
	}
	return strings.ReplaceAll(name, ".", "-")
}

// ownModelNames returns every name that the run gives to its own model.
func ownModelNames(meta runstore.RunMeta) []string {
	names := append([]string{meta.Model, meta.ProducingRoute}, meta.ModelAliases...)
	if meta.Recipe != nil {
		names = append(names, meta.Recipe.Model, meta.Recipe.WeightsRepo)
	}
	return names
}

// servedModels returns the names in the session logs that served tokens of the run.
func servedModels(meta runstore.RunMeta) []string {
	var names []string
	if meta.Usage != nil {
		for name, tokens := range meta.Usage.ModelsServed {
			if tokens > 0 && name != runstore.UnknownModel {
				names = append(names, name)
			}
		}
	}
	return names
}

// mixedModels reports whether another model served any of the run's tokens.
func mixedModels(meta runstore.RunMeta) bool {
	own := map[string]bool{}
	for _, name := range ownModelNames(meta) {
		own[comparableModel(name)] = true
	}
	ownServed, others := false, map[string]bool{}
	for _, name := range servedModels(meta) {
		if key := comparableModel(name); own[key] {
			ownServed = true
		} else {
			others[key] = true
		}
	}
	if ownServed || len(others) != 1 {
		return len(others) > 0
	}
	// One foreign name for everything. A local server often answers under a route name that says
	// nothing about the weights, so it takes two names of known vendors to tell models apart.
	return len(modelFamilies(servedModels(meta)...)) > 0 && len(modelFamilies(ownModelNames(meta)...)) > 0
}
