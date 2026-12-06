// Package arena runs manifest-driven blind A/B human-judging arenas (voice, text, sandboxed web)
// alongside the built-in visual-realism arena. Each arena lives in <store>/arenas/<arena_id>/ with
// a manifest.json describing items and candidates, the candidate assets, and a votes.jsonl ledger.
//
// The package loads and strictly validates manifests, schedules least-voted blind pairs with
// revocable opaque asset tokens, records votes in a per-arena append-only ledger, and turns the
// ledger into Bradley-Terry/Elo leaderboards and non-identifying receipts.
package arena

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Manifest schema versions.
const (
	SchemaVoice   = "voice-arena-manifest.v1"
	SchemaGeneric = "arena-manifest.v1"
)

// Modalities.
const (
	ModalityAudio = "audio_ab"
	ModalityText  = "text_ab"
	ModalityWeb   = "sandboxed_web_ab"
)

// ReservedArenaID is the built-in video arena; no manifest may claim it.
const ReservedArenaID = "visual-realism"

const (
	// ManifestFile and LedgerFile are the fixed names inside an arena directory.
	ManifestFile = "manifest.json"
	LedgerFile   = "votes.jsonl"

	maxManifestBytes  = 32 << 20
	maxTitleBytes     = 256
	maxTextFieldBytes = 1024
	maxResponseBytes  = 256 << 10
	maxAssetPathBytes = 512
	maxSystemKeyBytes = 128
	maxModelBytes     = 256
)

var (
	arenaIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	itemIDPattern  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	langPattern    = regexp.MustCompile(`^[a-z]{2,3}(-[a-z0-9]{1,8})*$`)
)

// assetTypes maps each asset-backed modality to its allowlisted extensions and content types.
var assetTypes = map[string]map[string]string{
	ModalityAudio: {
		".opus": "audio/ogg",
		".ogg":  "audio/ogg",
		".mp3":  "audio/mpeg",
		".wav":  "audio/wav",
		".m4a":  "audio/mp4",
		".webm": "audio/webm",
	},
	ModalityWeb: {
		".html": "text/html; charset=utf-8",
	},
}

// Manifest is a decoded arena manifest. Unknown fields are ignored so producers can extend it.
type Manifest struct {
	SchemaVersion string `json:"schema_version"`
	ArenaID       string `json:"arena_id"`
	Title         string `json:"title"`
	Modality      string `json:"modality"`
	Description   string `json:"description,omitempty"`
	Items         []Item `json:"items"`
}

// Item is one prompt judged across its candidates.
type Item struct {
	ItemID       string      `json:"item_id"`
	Lang         string      `json:"lang"`
	PromptText   string      `json:"prompt_text"`
	ContextLabel string      `json:"context_label"`
	Candidates   []Candidate `json:"candidates"`
}

// Candidate is one system's answer to an item. Which fields are required depends on the modality.
type Candidate struct {
	SystemKey    string `json:"system_key"`
	Model        string `json:"model"`
	RecipeID     string `json:"recipe_id,omitempty"`
	AudioFile    string `json:"audio_file,omitempty"`
	AssetFile    string `json:"asset_file,omitempty"`
	ResponseText string `json:"response_text,omitempty"`
	Transcript   string `json:"transcript,omitempty"`
	DurationMS   int    `json:"duration_ms,omitempty"`
}

// assetPath returns the candidate's asset file for an asset-backed modality, else "".
func (c Candidate) assetPath(modality string) string {
	switch modality {
	case ModalityAudio:
		return c.AudioFile
	case ModalityWeb:
		return c.AssetFile
	}
	return ""
}

func (c Candidate) info() SystemInfo {
	return SystemInfo{SystemKey: c.SystemKey, Model: c.Model, RecipeID: c.RecipeID}
}

// SystemInfo is what a vote reveals about one side, and what the leaderboard shows per system.
type SystemInfo struct {
	SystemKey string `json:"system_key"`
	Model     string `json:"model"`
	RecipeID  string `json:"recipe_id,omitempty"`
}

// Arena is a loaded, validated manifest arena.
type Arena struct {
	Manifest
	// Dir is the arena directory, <store>/arenas/<arena_id>.
	Dir string

	langs   []string
	systems []string
	info    map[string]SystemInfo
	items   map[string]*Item
	ledger  ledger
	// voteMu serializes this arena's duplicate checks, ledger appends and pair consumption.
	voteMu sync.Mutex
}

// Langs returns the arena's sorted distinct item languages (lowercase).
func (a *Arena) Langs() []string { return slices.Clone(a.langs) }

// Systems returns the arena's sorted distinct system keys.
func (a *Arena) Systems() []string { return slices.Clone(a.systems) }

// System returns the public description of a system key.
func (a *Arena) System(key string) (SystemInfo, bool) {
	si, ok := a.info[key]
	return si, ok
}

// AssetBacked reports whether the arena's candidates are files served through asset tokens.
func (a *Arena) AssetBacked() bool { return assetTypes[a.Modality] != nil }

// ValidArenaID reports whether id is a syntactically valid manifest arena ID.
func ValidArenaID(id string) bool { return arenaIDPattern.MatchString(id) && id != ReservedArenaID }

// NormalizeLang lowercases and trims a language filter; "" and "all" mean no filter. ok is false
// for a value that is not a language tag.
func NormalizeLang(lang string) (string, bool) {
	lang = strings.ToLower(strings.TrimSpace(lang))
	if lang == "" || lang == "all" {
		return "", true
	}
	return lang, len(lang) <= 35 && langPattern.MatchString(lang)
}

// langMatches reports whether an item language matches a normalized filter: an exact tag, or a
// primary-language filter ("pt") matching its regional tags ("pt-br").
func langMatches(itemLang, filter string) bool {
	return filter == "" || itemLang == filter || strings.HasPrefix(itemLang, filter+"-")
}

// LoadAll loads every arena under <root>/arenas. A missing arenas directory is no arenas. Dot
// entries, symlinks and non-directories are skipped. An arena that fails to load is left out
// and reported in errs, keyed by directory name; it never stops the others.
func LoadAll(root string) (arenas []*Arena, errs map[string]error, err error) {
	dir := filepath.Join(root, "arenas")
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return nil, nil, fmt.Errorf("arenas directory is not a plain directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	errs = map[string]error{}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		fi, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			errs[name] = err
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			continue
		}
		a, err := Load(root, name)
		if err != nil {
			errs[name] = err
			continue
		}
		arenas = append(arenas, a)
	}
	slices.SortFunc(arenas, func(x, y *Arena) int { return strings.Compare(x.ArenaID, y.ArenaID) })
	return arenas, errs, nil
}

// Load reads and validates <root>/arenas/<arenaID>/manifest.json. The manifest's arena_id must
// equal arenaID, and every asset must be a regular, allowlisted file inside the arena directory
// reached without following any symlink.
func Load(root, arenaID string) (*Arena, error) {
	if !ValidArenaID(arenaID) {
		return nil, fmt.Errorf("invalid arena directory name %q", arenaID)
	}
	f, err := openArenaFile(root, arenaID, ManifestFile)
	if err != nil {
		return nil, fmt.Errorf("open manifest: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
	f.Close()
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	if len(raw) > maxManifestBytes {
		return nil, fmt.Errorf("manifest exceeds %d bytes", maxManifestBytes)
	}
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("decode manifest: trailing data after the JSON object")
	}
	dir := filepath.Join(root, "arenas", arenaID)
	a, err := validate(m, arenaID, func(rel string) error { return checkAssetTree(dir, rel) })
	if err != nil {
		return nil, err
	}
	a.Dir = dir
	a.ledger = ledger{root: root, arenaID: arenaID}
	return a, nil
}

// validate checks m against its directory name and returns the indexed arena. checkFile vets
// each asset path on disk once its syntax and extension have passed.
func validate(m Manifest, dirName string, checkFile func(rel string) error) (*Arena, error) {
	switch m.SchemaVersion {
	case SchemaVoice:
		if m.Modality == "" {
			m.Modality = ModalityAudio
		}
		if m.Modality != ModalityAudio {
			return nil, fmt.Errorf("%s requires modality %q, got %q", SchemaVoice, ModalityAudio, m.Modality)
		}
	case SchemaGeneric:
		switch m.Modality {
		case ModalityAudio, ModalityText, ModalityWeb:
		default:
			return nil, fmt.Errorf("unsupported modality %q", m.Modality)
		}
	default:
		return nil, fmt.Errorf("unsupported schema_version %q", m.SchemaVersion)
	}
	if !arenaIDPattern.MatchString(m.ArenaID) {
		return nil, fmt.Errorf("invalid arena_id %q", m.ArenaID)
	}
	if m.ArenaID == ReservedArenaID {
		return nil, fmt.Errorf("arena_id %q is reserved", m.ArenaID)
	}
	if m.ArenaID != dirName {
		return nil, fmt.Errorf("arena_id %q does not match its directory %q", m.ArenaID, dirName)
	}
	m.Title = strings.TrimSpace(m.Title)
	if m.Title == "" {
		m.Title = m.ArenaID
	}
	if len(m.Title) > maxTitleBytes || len(m.Description) > maxTextFieldBytes {
		return nil, errors.New("title or description too long")
	}
	if len(m.Items) == 0 {
		return nil, errors.New("manifest has no items")
	}
	a := &Arena{info: map[string]SystemInfo{}, items: map[string]*Item{}}
	langs := map[string]bool{}
	for i := range m.Items {
		it := &m.Items[i]
		if !itemIDPattern.MatchString(it.ItemID) {
			return nil, fmt.Errorf("item %d: invalid item_id %q", i, it.ItemID)
		}
		if a.items[it.ItemID] != nil {
			return nil, fmt.Errorf("duplicate item_id %q", it.ItemID)
		}
		lang, ok := NormalizeLang(it.Lang)
		if !ok || lang == "" {
			return nil, fmt.Errorf("item %q: invalid lang %q", it.ItemID, it.Lang)
		}
		it.Lang = lang
		if len(it.PromptText) > maxResponseBytes || len(it.ContextLabel) > maxTextFieldBytes {
			return nil, fmt.Errorf("item %q: prompt_text or context_label too long", it.ItemID)
		}
		if len(it.Candidates) < 2 {
			return nil, fmt.Errorf("item %q: needs at least two candidates", it.ItemID)
		}
		seen := map[string]bool{}
		for j := range it.Candidates {
			c := &it.Candidates[j]
			if err := validateCandidate(m.Modality, c, checkFile); err != nil {
				return nil, fmt.Errorf("item %q candidate %d: %w", it.ItemID, j, err)
			}
			if seen[c.SystemKey] {
				return nil, fmt.Errorf("item %q: duplicate system_key %q", it.ItemID, c.SystemKey)
			}
			seen[c.SystemKey] = true
			if prev, ok := a.info[c.SystemKey]; ok {
				if prev.Model != c.Model {
					return nil, fmt.Errorf("system_key %q names two models (%q, %q)", c.SystemKey, prev.Model, c.Model)
				}
			} else {
				a.info[c.SystemKey] = SystemInfo{SystemKey: c.SystemKey, Model: c.Model, RecipeID: c.RecipeID}
				a.systems = append(a.systems, c.SystemKey)
			}
		}
		a.items[it.ItemID] = it
		langs[lang] = true
	}
	slices.Sort(a.systems)
	for l := range langs {
		a.langs = append(a.langs, l)
	}
	slices.Sort(a.langs)
	a.Manifest = m
	return a, nil
}

func validateCandidate(modality string, c *Candidate, checkFile func(string) error) error {
	if !validSystemKey(c.SystemKey) {
		return fmt.Errorf("invalid system_key %q", c.SystemKey)
	}
	c.Model = strings.TrimSpace(c.Model)
	if c.Model == "" || len(c.Model) > maxModelBytes || len(c.RecipeID) > maxModelBytes {
		return errors.New("model is required (at most 256 bytes), recipe_id at most 256 bytes")
	}
	if len(c.Transcript) > maxResponseBytes || c.DurationMS < 0 {
		return errors.New("invalid transcript or duration_ms")
	}
	switch modality {
	case ModalityText:
		if strings.TrimSpace(c.ResponseText) == "" || len(c.ResponseText) > maxResponseBytes {
			return fmt.Errorf("response_text is required for %s (at most %d bytes)", ModalityText, maxResponseBytes)
		}
	case ModalityAudio, ModalityWeb:
		field := "audio_file"
		if modality == ModalityWeb {
			field = "asset_file"
		}
		rel := c.assetPath(modality)
		if rel == "" {
			return fmt.Errorf("%s is required for %s", field, modality)
		}
		if _, err := assetContentType(modality, rel); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		if err := checkFile(rel); err != nil {
			return fmt.Errorf("%s %q: %w", field, rel, err)
		}
	}
	return nil
}

// validSystemKey accepts 1-128 printable, non-space ASCII bytes other than '|' and '\'.
func validSystemKey(k string) bool {
	if k == "" || len(k) > maxSystemKeyBytes {
		return false
	}
	for i := 0; i < len(k); i++ {
		if c := k[i]; c < 0x21 || c > 0x7e || c == '|' || c == '\\' {
			return false
		}
	}
	return true
}

// assetContentType validates rel's syntax and returns its allowlisted content type.
func assetContentType(modality, rel string) (string, error) {
	if _, err := splitAssetPath(rel); err != nil {
		return "", err
	}
	types := assetTypes[modality]
	ct, ok := types[strings.ToLower(path.Ext(rel))]
	if !ok {
		return "", fmt.Errorf("extension %q is not allowed for %s", path.Ext(rel), modality)
	}
	return ct, nil
}

// splitAssetPath splits a manifest-relative asset path into its components, refusing absolute
// paths, backslashes, NUL, empty, "." and ".." components and dot-prefixed names.
func splitAssetPath(rel string) ([]string, error) {
	if rel == "" || len(rel) > maxAssetPathBytes || strings.HasPrefix(rel, "/") ||
		strings.ContainsAny(rel, "\\\x00") || strings.Contains(rel, "..") {
		return nil, errors.New("asset path must be a plain relative path inside the arena directory")
	}
	segs := strings.Split(rel, "/")
	for _, s := range segs {
		if s == "" || s == "." || strings.HasPrefix(s, ".") {
			return nil, errors.New("asset path must be a plain relative path inside the arena directory")
		}
	}
	return segs, nil
}

// checkAssetTree walks rel below dir with Lstat: every directory step must be a real directory
// and the leaf a regular file, with no symlink anywhere.
func checkAssetTree(dir, rel string) error {
	segs, err := splitAssetPath(rel)
	if err != nil {
		return err
	}
	cur := dir
	for i, s := range segs {
		cur = filepath.Join(cur, s)
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return errors.New("asset file does not exist")
			}
			return errors.New("asset file is not accessible")
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return errors.New("asset path contains a symlink")
		}
		if i < len(segs)-1 && !fi.IsDir() {
			return errors.New("asset path component is not a directory")
		}
		if i == len(segs)-1 && !fi.Mode().IsRegular() {
			return errors.New("asset is not a regular file")
		}
	}
	return nil
}
