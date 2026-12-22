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

// mixedModels reports whether a model that is not the run's own served any of its tokens.
func mixedModels(meta runstore.RunMeta) bool {
	meta = runstore.SanitizeMetaForPublic(meta) // the same before and after the upload
	return slices.ContainsFunc(servedModels(meta), func(name string) bool { return !meta.IsOwnModel(name) })
}
