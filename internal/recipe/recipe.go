// Package recipe resolves reproducible inference recipes from a catalog JSON, local file, or URL.
package recipe

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// DefaultCatalogURL points to the canonical Alexandria inference recipes catalog (schema v1.0).
// Public mirror: https://raw.githubusercontent.com/weunfold/alexandria/main/recipes.json
// Override with REALISM_BENCH_RECIPES_URL (local file path or HTTP(S) URL).
const DefaultCatalogURL = "https://raw.githubusercontent.com/automagik-si/alexandria/main/recipes.json"

type catalogFile struct {
	SchemaVersion string      `json:"schema_version"`
	Recipes       []rawRecipe `json:"recipes"`
}

type rawRecipe struct {
	ID              string          `json:"id"`
	Badge           string          `json:"badge"`
	Status          string          `json:"status"`
	Model           string          `json:"model"`
	WeightsRepo     string          `json:"weights_repo"`
	WeightsQuant    string          `json:"weights_quant"`
	PLETable        string          `json:"ple_table"`
	Engine          string          `json:"engine"`
	EngineVersion   string          `json:"engine_version"`
	EngineRepo      string          `json:"engine_repo"`
	EnginePatches   []string        `json:"engine_patches"`
	KVQuant         string          `json:"kv_quant"`
	ContextWindow   int             `json:"context_window"`
	ParallelSlots   int             `json:"parallel_slots"`
	SpecDecode      string          `json:"spec_decode"`
	Vision          bool            `json:"vision"`
	HardwareGPUs    string          `json:"hardware_gpus"`
	HardwareArch    string          `json:"hardware_arch"`
	HardwareVRAMGiB int             `json:"hardware_vram_gib"`
	Hardware        *rawHardware    `json:"hardware"`
	ClientHarness   json.RawMessage `json:"client_harness"`
	RecipeCardURL   string          `json:"recipe_card_url"`
	ProfileURL      string          `json:"profile_url"`
	BenchmarksURL   string          `json:"benchmarks_url"`
	DeployCmd       string          `json:"deploy_cmd"`
	AgentPrompt     string          `json:"agent_prompt"`
}

type rawHardware struct {
	GPUs         string `json:"gpus"`
	Arch         string `json:"arch"`
	VRAMGiBTotal int    `json:"vram_gib_total"`
}

type rawClientHarness struct {
	Harness    string `json:"harness"`
	Effort     string `json:"effort"`
	MaxTokens  int    `json:"max_tokens"`
	Compaction string `json:"compaction"`
}

// Resolve loads a RecipeInfo from:
//   - a local JSON file path (optional `#recipe-id` fragment when pointing to a catalog)
//   - an HTTP(S) URL (optional `#recipe-id` fragment when pointing to a catalog)
//   - a recipe ID (exact or unique suffix match) resolved against REALISM_BENCH_RECIPES_URL or DefaultCatalogURL.
func Resolve(spec string) (*runstore.RecipeInfo, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}

	// Split optional #id fragment (e.g. recipes.json#strata-swarm-6x131k-pipedmtp)
	source, wantID := spec, ""
	if idx := strings.IndexByte(spec, '#'); idx >= 0 {
		source = strings.TrimSpace(spec[:idx])
		wantID = strings.TrimSpace(spec[idx+1:])
	}

	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		raw, err := fetchURL(source)
		if err != nil {
			return nil, fmt.Errorf("fetch recipe %s: %w", source, err)
		}
		return parsePayload(raw, wantID)
	}

	if st, err := os.Stat(source); err == nil && !st.IsDir() {
		raw, err := os.ReadFile(source)
		if err != nil {
			return nil, fmt.Errorf("read recipe file %s: %w", source, err)
		}
		return parsePayload(raw, wantID)
	}

	// Otherwise treat spec as a recipe ID looked up in the catalog.
	catalogSrc := strings.TrimSpace(os.Getenv("REALISM_BENCH_RECIPES_URL"))
	if catalogSrc == "" {
		catalogSrc = DefaultCatalogURL
	}
	var raw []byte
	var err error
	if strings.HasPrefix(catalogSrc, "http://") || strings.HasPrefix(catalogSrc, "https://") {
		raw, err = fetchURL(catalogSrc)
	} else {
		raw, err = os.ReadFile(catalogSrc)
	}
	if err != nil {
		return nil, fmt.Errorf("load recipe catalog (%s): %w", catalogSrc, err)
	}
	return parsePayload(raw, spec)
}

func fetchURL(u string) ([]byte, error) {
	c := &http.Client{Timeout: 15 * time.Second}
	resp, err := c.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

func parsePayload(raw []byte, wantID string) (*runstore.RecipeInfo, error) {
	var cat catalogFile
	if err := json.Unmarshal(raw, &cat); err == nil && len(cat.Recipes) > 0 {
		if wantID == "" {
			if len(cat.Recipes) == 1 {
				return cat.Recipes[0].toInfo(), nil
			}
			return nil, fmt.Errorf("recipe catalog has %d entries; specify a recipe ID (e.g. path#id)", len(cat.Recipes))
		}
		if match := findRecipe(cat.Recipes, wantID); match != nil {
			return match.toInfo(), nil
		}
		return nil, fmt.Errorf("recipe %q not found in catalog (%d entries)", wantID, len(cat.Recipes))
	}

	var single rawRecipe
	if err := json.Unmarshal(raw, &single); err != nil {
		return nil, fmt.Errorf("invalid recipe JSON: %w", err)
	}
	if strings.TrimSpace(single.ID) == "" && strings.TrimSpace(single.Badge) == "" && strings.TrimSpace(single.Engine) == "" {
		return nil, fmt.Errorf("recipe JSON must define id, badge, or engine")
	}
	return single.toInfo(), nil
}

func findRecipe(list []rawRecipe, wantID string) *rawRecipe {
	wantLow := strings.ToLower(strings.TrimSpace(wantID))
	for i := range list {
		if strings.ToLower(strings.TrimSpace(list[i].ID)) == wantLow {
			return &list[i]
		}
	}
	var suffixMatches []*rawRecipe
	for i := range list {
		idLow := strings.ToLower(strings.TrimSpace(list[i].ID))
		if strings.HasSuffix(idLow, "/"+wantLow) {
			suffixMatches = append(suffixMatches, &list[i])
		}
	}
	if len(suffixMatches) == 1 {
		return suffixMatches[0]
	}
	return nil
}

func (r rawRecipe) toInfo() *runstore.RecipeInfo {
	info := &runstore.RecipeInfo{
		ID:              strings.TrimSpace(r.ID),
		Badge:           strings.TrimSpace(r.Badge),
		Status:          strings.TrimSpace(r.Status),
		Model:           strings.TrimSpace(r.Model),
		WeightsRepo:     strings.TrimSpace(r.WeightsRepo),
		WeightsQuant:    strings.TrimSpace(r.WeightsQuant),
		PLETable:        strings.TrimSpace(r.PLETable),
		Engine:          strings.TrimSpace(r.Engine),
		EngineVersion:   strings.TrimSpace(r.EngineVersion),
		EngineRepo:      strings.TrimSpace(r.EngineRepo),
		EnginePatches:   r.EnginePatches,
		KVQuant:         strings.TrimSpace(r.KVQuant),
		ContextWindow:   r.ContextWindow,
		ParallelSlots:   r.ParallelSlots,
		SpecDecode:      strings.TrimSpace(r.SpecDecode),
		Vision:          r.Vision,
		HardwareGPUs:    strings.TrimSpace(r.HardwareGPUs),
		HardwareArch:    strings.TrimSpace(r.HardwareArch),
		HardwareVRAMGiB: r.HardwareVRAMGiB,
		RecipeCardURL:   strings.TrimSpace(r.RecipeCardURL),
		ProfileURL:      strings.TrimSpace(r.ProfileURL),
		BenchmarksURL:   strings.TrimSpace(r.BenchmarksURL),
		DeployCmd:       strings.TrimSpace(r.DeployCmd),
		AgentPrompt:     strings.TrimSpace(r.AgentPrompt),
	}
	if r.Hardware != nil {
		if info.HardwareGPUs == "" {
			info.HardwareGPUs = strings.TrimSpace(r.Hardware.GPUs)
		}
		if info.HardwareArch == "" {
			info.HardwareArch = strings.TrimSpace(r.Hardware.Arch)
		}
		if info.HardwareVRAMGiB == 0 {
			info.HardwareVRAMGiB = r.Hardware.VRAMGiBTotal
		}
	}
	if len(r.ClientHarness) > 0 {
		var s string
		if json.Unmarshal(r.ClientHarness, &s) == nil {
			info.ClientHarness = strings.TrimSpace(s)
		} else {
			var ch rawClientHarness
			if json.Unmarshal(r.ClientHarness, &ch) == nil && ch.Harness != "" {
				var parts []string
				parts = append(parts, ch.Harness)
				if ch.Effort != "" {
					parts = append(parts, "effort="+ch.Effort)
				}
				if ch.MaxTokens > 0 {
					parts = append(parts, fmt.Sprintf("max=%d", ch.MaxTokens))
				}
				if ch.Compaction != "" {
					parts = append(parts, ch.Compaction)
				}
				info.ClientHarness = strings.Join(parts, " · ")
			}
		}
	}
	if info.Badge == "" && info.Engine != "" {
		var b []string
		b = append(b, info.Engine)
		if info.WeightsQuant != "" {
			b = append(b, info.WeightsQuant)
		}
		if info.KVQuant != "" {
			b = append(b, strings.ToUpper(info.KVQuant)+" KV")
		}
		info.Badge = strings.Join(b, " · ")
	}
	return info
}
