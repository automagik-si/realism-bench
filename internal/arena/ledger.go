package arena

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// VoteRecord is one ledger line. It names the voter only by the salted per-arena hash (verified)
// or the client's own voter string (unverified): never a subject or any profile data.
type VoteRecord struct {
	ID        string    `json:"id"`
	ArenaID   string    `json:"arena_id"`
	ItemID    string    `json:"item_id"`
	Lang      string    `json:"lang"`
	SystemA   string    `json:"system_a"`
	SystemB   string    `json:"system_b"`
	Outcome   string    `json:"outcome"` // "A" | "B" | "tie" | "both_bad", relative to the sides shown
	Voter     string    `json:"voter"`
	VoterTier string    `json:"voter_tier"`
	CreatedAt time.Time `json:"created_at"`
}

// ledger is an arena's append-only votes.jsonl. Appends are serialized by the arena's vote lock.
type ledger struct {
	root, arenaID string
}

func (l ledger) path() string { return filepath.Join(l.root, "arenas", l.arenaID, LedgerFile) }

// read returns every record in the ledger. Lines have no length cap; a final line without a
// trailing newline is still read; blank and undecodable lines are skipped; a missing ledger is
// empty; any other open or read error is returned. The file is opened without following
// symlinks and must be a regular file.
func (l ledger) read() ([]VoteRecord, error) {
	f, err := openArenaFile(l.root, l.arenaID, LedgerFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []VoteRecord
	rd := bufio.NewReader(f)
	for {
		line, err := rd.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			var v VoteRecord
			if json.Unmarshal(trimmed, &v) == nil {
				out = append(out, v)
			}
		}
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// append writes v as one line with a single write and syncs it to disk. The ledger is created
// with mode 0600 when absent; the arena directory must still be a plain directory and the
// ledger itself is opened without following a symlink and must be a regular file.
func (l ledger) append(v VoteRecord) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	for _, dir := range []string{filepath.Join(l.root, "arenas"), filepath.Join(l.root, "arenas", l.arenaID)} {
		fi, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("arena directory is not a plain directory")
		}
	}
	f, err := os.OpenFile(l.path(), os.O_CREATE|os.O_WRONLY|os.O_APPEND|oNoFollow|oNonblock, 0o600)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return errNotRegular
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
