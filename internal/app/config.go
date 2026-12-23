// Package app provides the submission launch contract shared by preview, shot, check, and eval.
package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"syscall"
)

type Config struct {
	Install string
	Build   string
	Test    string
	Serve   string
	Port    int
	Entry   string
}

type ConfigCheck struct {
	Present     bool     `json:"present"`
	Valid       bool     `json:"valid"`
	MissingKeys []string `json:"missing_keys"`
	FileName    string   `json:"file_name,omitempty"`
}

func ParseConfig(data []byte) (Config, ConfigCheck, error) {
	var c Config
	check := ConfigCheck{Present: true, MissingKeys: []string{}}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return c, check, errors.New("realism.json / lmark.json must be a JSON object")
	}
	var problems []error
	for _, f := range []struct {
		name     string
		dest     any
		optional bool
	}{
		{"install", &c.Install, false},
		{"build", &c.Build, false},
		{"test", &c.Test, true}, // Optional for kind="scene" (conformance comes from realism-bench check)
		{"serve", &c.Serve, false},
		{"port", &c.Port, false},
		{"entry", &c.Entry, false},
	} {
		raw, ok := fields[f.name]
		if !ok {
			if !f.optional {
				check.MissingKeys = append(check.MissingKeys, f.name)
			}
			continue
		}
		if string(raw) == "null" {
			if !f.optional {
				problems = append(problems, fmt.Errorf("invalid %q", f.name))
			}
			continue
		}
		if json.Unmarshal(raw, f.dest) != nil {
			problems = append(problems, fmt.Errorf("invalid %q", f.name))
		} else if s, ok := f.dest.(*string); ok && strings.TrimSpace(*s) == "" && !f.optional {
			problems = append(problems, fmt.Errorf("empty %q", f.name))
		}
	}
	if len(check.MissingKeys) > 0 {
		problems = append(problems, fmt.Errorf("missing keys: %s", strings.Join(check.MissingKeys, ", ")))
	}
	if c.Port < 0 || c.Port > 65535 {
		problems = append(problems, errors.New("port must be in 0–65535"))
	}
	if c.Entry != "" {
		entry, err := url.ParseRequestURI(c.Entry)
		if err != nil || !strings.HasPrefix(c.Entry, "/") || strings.HasPrefix(c.Entry, "//") ||
			strings.ContainsAny(c.Entry, "#\\") || entry.Host != "" || entry.IsAbs() {
			problems = append(problems, errors.New("entry must be a local absolute URL path"))
		} else {
			c.Entry = entry.RequestURI()
		}
	}
	check.Valid = len(problems) == 0
	return c, check, errors.Join(problems...)
}

// ReadConfig loads realism.json (preferred) or legacy lmark.json from work.
func ReadConfig(work string) (Config, ConfigCheck, error) {
	check := ConfigCheck{MissingKeys: []string{}}
	root, err := os.OpenRoot(work)
	if err != nil {
		return Config{}, check, err
	}
	defer root.Close()

	var fileName string
	var info os.FileInfo
	for _, cand := range []string{"realism.json", "lmark.json"} {
		st, err := root.Lstat(cand)
		if err == nil {
			fileName = cand
			info = st
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return Config{}, check, err
		}
	}
	if fileName == "" {
		return Config{}, check, errors.New("workspace has no realism.json (or legacy lmark.json)")
	}
	check.Present = true
	check.FileName = fileName
	if !info.Mode().IsRegular() {
		return Config{}, check, fmt.Errorf("%s must be a regular file", fileName)
	}
	f, err := root.OpenFile(fileName, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0) // a pipe must not block it
	if err != nil {
		return Config{}, check, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return Config{}, check, fmt.Errorf("%s must be a regular file", fileName)
	}
	const maxSize = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return Config{}, check, err
	}
	if len(data) > maxSize {
		return Config{}, check, fmt.Errorf("%s exceeds 1 MiB", fileName)
	}
	cfg, parsedCheck, err := ParseConfig(data)
	parsedCheck.FileName = fileName
	return cfg, parsedCheck, err
}
