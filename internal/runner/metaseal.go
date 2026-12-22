package runner

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// metaSeal records the meta.json the runner wrote before launching the agent: the file's
// identity and the SHA-256 of its bytes.
type metaSeal struct {
	info os.FileInfo
	sum  [sha256.Size]byte
}

// sealMeta records path as the runner just wrote it.
func sealMeta(path string) (metaSeal, error) {
	f, err := os.Open(path)
	if err != nil {
		return metaSeal{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return metaSeal{}, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return metaSeal{}, err
	}
	var s metaSeal
	s.info = fi
	copy(s.sum[:], h.Sum(nil))
	return s, nil
}

// intact reports whether path is still exactly the file the seal recorded: present, a regular
// file rather than a symlink, the same inode, with no other hard link to it, and the same bytes.
func (s metaSeal) intact(path string) bool {
	if s.info == nil {
		return false
	}
	lst, err := os.Lstat(path)
	if err != nil || !lst.Mode().IsRegular() || !os.SameFile(lst, s.info) || linkCount(lst) != 1 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	fst, err := f.Stat()
	if err != nil || !os.SameFile(fst, s.info) || linkCount(fst) != 1 {
		return false
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return sum == s.sum
}

// secureRunDirAfterAgent runs once the agent has exited, on success and failure alike. It moves
// everything the agent left beside its workspace into a fresh private quarantine, including a
// meta.json that is no longer the sealed runner-written file (edited, replaced, linked or
// removed), and then atomically installs meta as a fresh runner-owned meta.json. When cleanup
// cannot finish, meta.json is withheld so the run cannot be loaded with leftover forged files.
func secureRunDirAfterAgent(store *runstore.Store, runDir string, meta runstore.RunMeta, seal metaSeal) error {
	metaPath := filepath.Join(runDir, "meta.json")
	intact := seal.intact(metaPath)
	if _, err := quarantineAgentEscapeArtifacts(runDir, intact); err != nil {
		if werr := withholdMeta(runDir); werr != nil {
			err = errors.Join(err, werr)
		}
		return fmt.Errorf("quarantine agent artifacts: %w", err)
	}
	if !intact {
		if err := store.SaveMeta(runDir, meta); err != nil {
			return fmt.Errorf("reinstall meta.json: %w", err)
		}
	}
	return nil
}

// withholdMeta renames runDir/meta.json aside (keeping its bytes) so store.Load and store.List no
// longer treat the directory as a run.
func withholdMeta(runDir string) error {
	metaPath := filepath.Join(runDir, "meta.json")
	if _, err := os.Lstat(metaPath); os.IsNotExist(err) {
		return nil
	}
	dst := filepath.Join(runDir, fmt.Sprintf(".meta.json.withheld-%d", time.Now().UnixNano()))
	if err := os.Rename(metaPath, dst); err != nil {
		return fmt.Errorf("withhold meta.json: %w", err)
	}
	fmt.Fprintf(os.Stderr, "WARN: agent artifacts could not all be quarantined; withheld %s as %s so the run is not loadable\n", metaPath, dst)
	return nil
}
