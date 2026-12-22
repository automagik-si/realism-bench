package server

import (
	"regexp"
	"slices"
	"strings"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

var modelDate = regexp.MustCompile(`-(\d{8}|\d{4}-\d{2}-\d{2})$`)

// comparableModel reduces a model name to what tells two models apart. Names are stored as the
// harness logged them, and compared only through this function.
func comparableModel(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name, _, _ = strings.Cut(name, "@") // the revision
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

// servedModels returns the public names that served tokens of the run, so that a run is judged the
// same before and after its upload.
func servedModels(meta runstore.RunMeta) []string {
	var names []string
	if meta.Usage != nil && len(meta.Usage.ModelsServed) > 0 {
		for name, tokens := range runstore.SanitizeMetaForPublic(meta).Usage.ModelsServed {
			if tokens > 0 && name != runstore.UnknownModel {
				names = append(names, name)
			}
		}
	}
	return names
}

// mixedModels reports whether a model that is not the run's own served any of its tokens. It fails
// closed. The vendors of the public model decide first: no declared name makes a model of another
// judge's vendor the run's own. Of the rest, only names that the run declares are its own.
func mixedModels(meta runstore.RunMeta) bool {
	served := servedModels(meta)
	if len(served) == 0 {
		return false
	}
	meta = runstore.SanitizeMetaForPublic(meta)
	vendors := runstore.ModelFamilies(meta.Model)
	foreign := func(name string) bool {
		for vendor := range runstore.ModelFamilies(name) {
			if !vendors[vendor] {
				return true
			}
		}
		return runstore.IsHiddenModel(name)
	}
	own := map[string]bool{}
	for _, name := range ownModelNames(meta) {
		if key := comparableModel(name); key != "" && !foreign(name) {
			own[key] = true
		}
	}
	return slices.ContainsFunc(served, func(name string) bool { return foreign(name) || !own[comparableModel(name)] })
}
