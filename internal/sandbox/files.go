package sandbox

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// writeRubricFreeCopy copies the binary at src to dst with every embedded judge text overwritten
// by spaces. go:embed stores files verbatim, so a text that is not found means the binary was
// packed or rewritten; that is an error, because the copy could still hold it.
func writeRubricFreeCopy(src, dst string) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	for _, text := range tasks.EmbeddedJudgeTexts() {
		blank := bytes.Repeat([]byte(" "), len(text.Data))
		found := false
		for i := bytes.Index(raw, text.Data); i >= 0; i = bytes.Index(raw, text.Data) {
			copy(raw[i:], blank)
			found = true
		}
		if !found {
			return fmt.Errorf("cannot remove %s from the realism-bench binary given to the agent (is the binary compressed?)", text.Name)
		}
	}
	return os.WriteFile(dst, raw, 0o755)
}

// Finish copies the session logs the agent wrote into the harness's real log directories, so
// telemetry finds them where it always has, and removes the run's private directories. When a
// log cannot be copied the private directory is kept and named in the error.
func (s *Sandbox) Finish() error {
	if s == nil || s.private == "" {
		return nil
	}
	defer s.closeSessions()
	private := s.private
	s.private = "" // the runner also defers Finish; one attempt is enough
	// The agent may have removed its own access to directories it made.
	_ = filepath.WalkDir(private, func(path string, d fs.DirEntry, _ error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	var errs []error
	for _, d := range s.sessions {
		if err := mergeTree(d.private, d.host); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("session logs left in %s: %w", private, errors.Join(errs...))
	}
	if err := os.RemoveAll(private); err != nil {
		return fmt.Errorf("remove sandbox directory: %w", err)
	}
	return nil
}

// discard removes the private directories of a launch that never happened.
func (s *Sandbox) discard() {
	s.closeSessions()
	_ = os.RemoveAll(s.private)
}

func (s *Sandbox) closeSessions() {
	for _, d := range s.sessions {
		_ = d.host.Close()
	}
}

// mergeTree copies regular files from src to the same relative path in dst. The agent controls
// src, so symlinks are ignored, an existing file is never overwritten, and dst cannot be escaped.
func mergeTree(src string, dst *os.Root) error {
	root, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer root.Close()
	var errs []error
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			err = copyInto(root, dst, rel)
		}
		if err != nil {
			errs = append(errs, err)
		}
		return nil
	})
	return errors.Join(append(errs, err)...)
}

func copyInto(src, dst *os.Root, rel string) error {
	if err := dst.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
		return err
	}
	in, err := src.Open(rel)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := dst.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, cpErr := io.Copy(out, in)
	if err := errors.Join(cpErr, out.Close()); err != nil {
		return err
	}
	// Telemetry selects logs by modification time.
	return dst.Chtimes(rel, st.ModTime(), st.ModTime())
}
