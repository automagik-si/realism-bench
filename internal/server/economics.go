package server

import (
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"automagik.si/lmark/internal/recipe"
)

const defaultGPUEconomicsURL = "https://raw.githubusercontent.com/namastex888/inference-recipes/main/gpu-economics.json"

type remoteJSONCache struct {
	mu        sync.Mutex
	body      []byte
	fetchedAt time.Time
	source    string
}

func (c *remoteJSONCache) get(source string, ttl time.Duration) ([]byte, error) {
	c.mu.Lock()
	if c.source == source && len(c.body) > 0 && time.Since(c.fetchedAt) < ttl {
		out := append([]byte(nil), c.body...)
		c.mu.Unlock()
		return out, nil
	}
	stale := append([]byte(nil), c.body...)
	staleSrc := c.source
	c.mu.Unlock()

	var raw []byte
	var err error
	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		client := &http.Client{Timeout: 12 * time.Second}
		var resp *http.Response
		resp, err = client.Get(source)
		if err == nil {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				err = http.ErrNoLocation
			} else {
				raw, err = io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			}
		}
	} else {
		raw, err = os.ReadFile(source)
	}
	if err != nil {
		if staleSrc == source && len(stale) > 0 {
			return stale, nil
		}
		return nil, err
	}

	c.mu.Lock()
	c.body = append([]byte(nil), raw...)
	c.fetchedAt = time.Now()
	c.source = source
	c.mu.Unlock()
	return raw, nil
}

func (s *Server) handleGPUEconomics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	src := strings.TrimSpace(os.Getenv("REALISM_BENCH_ECONOMICS_URL"))
	if src == "" {
		src = defaultGPUEconomicsURL
	}
	raw, err := s.econCache.get(src, 10*time.Minute)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "failed to load gpu-economics.json: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleRecipesCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	src := strings.TrimSpace(os.Getenv("REALISM_BENCH_RECIPES_URL"))
	if src == "" {
		src = recipe.DefaultCatalogURL
	}
	raw, err := s.recipesCache.get(src, 10*time.Minute)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "failed to load recipes.json: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}
