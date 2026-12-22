//go:build unix

package client

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"golang.org/x/sys/unix"
)

func TestSubmitRejectsHardlinksAndFIFOsInBothUploadModesUnix(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		modeName := "monolithic"
		if chunked {
			modeName = "chunked"
		}
		t.Run(modeName, func(t *testing.T) {
			var uploadHits atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/health":
					_ = json.NewEncoder(w).Encode(map[string]any{"chunked_upload": chunked})
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/submissions":
					uploadHits.Add(1)
					_ = json.NewEncoder(w).Encode(SubmitResult{OK: true, RunID: "run-bad", URL: "/runs/run-bad", ChunkedUpload: chunked})
				case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/submissions/"):
					uploadHits.Add(1)
					w.WriteHeader(http.StatusOK)
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			bundleDir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(bundleDir, "screenshots"), 0o755); err != nil {
				t.Fatal(err)
			}
			excludedPath := filepath.Join(bundleDir, runstore.StarterExcludedFile)
			if err := os.WriteFile(excludedPath, []byte(`{"version":1,"path_hashes":[]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			metaPath := filepath.Join(bundleDir, "meta.json")
			if err := os.WriteFile(metaPath, []byte(`{"id":"secret-meta"}`), 0o600); err != nil {
				t.Fatal(err)
			}

			// Hardlink aliases of private run files.
			if err := os.Link(excludedPath, filepath.Join(bundleDir, "screenshots", "alias.png")); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(metaPath, filepath.Join(bundleDir, "video.mp4")); err != nil {
				t.Fatal(err)
			}

			// FIFOs in media locations must fail immediately without blocking.
			if err := unix.Mkfifo(filepath.Join(bundleDir, "screenshots", "pipe.png"), 0o600); err != nil {
				t.Fatalf("mkfifo screenshot: %v", err)
			}
			if err := unix.Mkfifo(filepath.Join(bundleDir, "pipe.mp4"), 0o600); err != nil {
				t.Fatalf("mkfifo video: %v", err)
			}

			baseMeta := runstore.RunMeta{
				ID:      "r-rain-window/20261206-100000_qwen_model",
				Task:    "r-rain-window",
				User:    "demo",
				Harness: "qwen",
				Model:   "Qwen/Qwen4-35B-A3B",
			}

			cases := []struct {
				name string
				eval *runstore.EvalReport
			}{
				{
					name: "hardlink screenshots/alias.png -> starter_excluded.json",
					eval: &runstore.EvalReport{Passed: true, Screenshots: []string{"screenshots/alias.png"}},
				},
				{
					name: "hardlink video.mp4 -> meta.json",
					eval: &runstore.EvalReport{Passed: true, VideoFile: "video.mp4"},
				},
				{
					name: "FIFO screenshots/pipe.png",
					eval: &runstore.EvalReport{Passed: true, Screenshots: []string{"screenshots/pipe.png"}},
				},
				{
					name: "FIFO pipe.mp4",
					eval: &runstore.EvalReport{Passed: true, VideoFile: "pipe.mp4"},
				},
			}

			for _, tc := range cases {
				t.Run("rejects "+tc.name, func(t *testing.T) {
					before := uploadHits.Load()
					done := make(chan error, 1)
					go func() {
						_, err := Submit(ts.URL, "tok", runstore.RunBundle{
							Dir:  bundleDir,
							Meta: baseMeta,
							Eval: tc.eval,
						})
						done <- err
					}()
					select {
					case err := <-done:
						if err == nil {
							t.Fatalf("Submit(%s) = nil error, want rejection", tc.name)
						}
					case <-hangtest.TimedOut():
						hangtest.Fatalf(t, "Submit(%s) blocked", tc.name)
					}
					if uploadHits.Load() != before {
						t.Fatalf("Submit(%s) issued HTTP upload despite invalid media", tc.name)
					}
				})
			}
		})
	}
}

func TestValidateMediaLinkCountStrictSingleLink(t *testing.T) {
	if err := validateMediaLinkCount("screenshots/shot.png", 1); err != nil {
		t.Fatalf("validateMediaLinkCount(nlink=1) = %v, want nil", err)
	}
	if err := validateMediaLinkCount("screenshots/shot.png", 0); err == nil {
		t.Fatal("validateMediaLinkCount(nlink=0) = nil, want rejection error")
	}
	if err := validateMediaLinkCount("screenshots/shot.png", 2); err == nil {
		t.Fatal("validateMediaLinkCount(nlink=2) = nil, want rejection error")
	}
}
