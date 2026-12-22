package server

import (
	"slices"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// servedModels returns the public names that served tokens of the run.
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

// mixedModels reports whether a model that is not the run's own served any of its tokens. In public
// metadata only the run's own model has the name of the run's model, before and after an upload. A
// hidden name is never its own, even if the run's model has one.
func mixedModels(meta runstore.RunMeta) bool {
	model := runstore.SanitizeMetaForPublic(meta).Model
	return slices.ContainsFunc(servedModels(meta), func(name string) bool { return name != model || runstore.IsHiddenModel(name) })
}
