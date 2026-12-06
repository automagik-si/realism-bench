package arena

import (
	"errors"
	"os"
	"strings"
)

var errNotRegular = errors.New("not a plain regular file")

// arenaComponents returns the directory steps below the store root ("arenas", arenaID and the
// asset's own directories) and the leaf name of rel, refusing anything but plain components.
func arenaComponents(arenaID, rel string) ([]string, string, error) {
	if !ValidArenaID(arenaID) {
		return nil, "", errors.New("invalid arena id")
	}
	var segs []string
	if rel == ManifestFile || rel == LedgerFile {
		segs = []string{rel}
	} else {
		var err error
		if segs, err = splitAssetPath(rel); err != nil {
			return nil, "", err
		}
	}
	dirs := append([]string{"arenas", arenaID}, segs[:len(segs)-1]...)
	leaf := segs[len(segs)-1]
	for _, s := range append(dirs, leaf) {
		if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\\\x00") {
			return nil, "", errors.New("invalid path component")
		}
	}
	return dirs, leaf, nil
}

// openArenaFile opens <root>/arenas/<arenaID>/<rel> read-only through the pinned parent
// directory (see openArenaLeaf): no step may be a symlink and the file must be a regular file.
func openArenaFile(root, arenaID, rel string) (*os.File, error) {
	return openArenaLeaf(root, arenaID, rel, os.O_RDONLY, 0)
}
