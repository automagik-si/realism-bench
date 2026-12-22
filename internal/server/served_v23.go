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

// foreignModels sorts the names that served tokens of the run and are not its own. Another model
// makes the run mixed, however few or many tokens it served. A name of no known vendor can be a
// route of the local server, which says nothing about the weights: on a local run it is only
// listed, by its public name.
func foreignModels(meta runstore.RunMeta) (mixed bool, unrecognized []string) {
	if len(servedModels(meta)) == 0 {
		return false, nil
	}
	meta = runstore.SanitizeMetaForPublic(meta) // so that every server decides alike
	own := map[string]bool{}
	for _, name := range ownModelNames(meta) {
		own[comparableModel(name)] = true
	}
	for _, name := range servedModels(meta) {
		switch {
		case own[comparableModel(name)]:
		case meta.EffectiveIsLocal() && len(modelFamilies(name)) == 0:
			unrecognized = append(unrecognized, name)
		default:
			mixed = true
		}
	}
	slices.Sort(unrecognized)
	return mixed, unrecognized
}
