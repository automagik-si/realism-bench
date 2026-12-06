// Package client uploads evaluated runs (meta, eval, judge, showcase.mp4, segments, screenshots, offrail) to a Realism-Bench server.
package client

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"automagik.si/lmark/internal/runstore"
)

// ChunkSize caps each raw HTTP upload chunk well below proxy/CDN limits (e.g. Cloudflare 100 MiB).
var ChunkSize int64 = 20 << 20 // 20 MiB

type SubmitResult struct {
	OK            bool   `json:"ok"`
	RunID         string `json:"run_id"`
	URL           string `json:"url"`
	ChunkedUpload bool   `json:"chunked_upload,omitempty"`
}

func Submit(cloudURL, token string, bundle runstore.RunBundle) (SubmitResult, error) {
	cloudURL = strings.TrimRight(strings.TrimSpace(cloudURL), "/")
	if cloudURL == "" {
		return SubmitResult{}, fmt.Errorf("cloud URL is required")
	}
	bundle.Meta = wireMeta(bundle.Meta)
	httpClient := &http.Client{Timeout: 5 * time.Minute}

	if supportsChunkedUpload(httpClient, cloudURL) {
		return submitChunked(httpClient, cloudURL, token, bundle)
	}
	return submitMonolithic(httpClient, cloudURL, token, bundle)
}

// wireMeta returns the metadata both upload paths send: a sanitized copy of m. When an attached
// recipe's declared model replaced the route the run was produced through, the route's
// host-neutral form (ProducingRoute, or for older runs the first of ModelAliases) is sent as the
// model and ProducingRoute and the aliases are left off, so the server, which derives both
// itself and discards client-supplied ones, sees the producing route and records it as an alias
// of the recipe model exactly as for a direct submission.
func wireMeta(m runstore.RunMeta) runstore.RunMeta {
	m = runstore.SanitizeMetaForPublic(m)
	if m.Recipe != nil && strings.TrimSpace(m.Recipe.Model) != "" {
		// The recorded producing route wins over the sorted alias history, which after a
		// recipe replacement may start with the former recipe's model instead.
		route := m.ProducingRoute
		if route == "" && len(m.ModelAliases) > 0 {
			route = m.ModelAliases[0]
		}
		if route != "" {
			m.Model = route
		}
	}
	m.ModelAliases = nil
	m.ProducingRoute = ""
	return m
}

// AttachRecipe retroactively stamps or updates a run's RecipeInfo on an already-submitted
// cloud run via PATCH /api/v1/submissions/<runID>/recipe without re-uploading media.
func AttachRecipe(cloudURL, token, runID string, rec *runstore.RecipeInfo) error {
	cloudURL = strings.TrimRight(strings.TrimSpace(cloudURL), "/")
	runID = strings.Trim(strings.TrimSpace(runID), "/")
	if cloudURL == "" || runID == "" || rec == nil {
		return fmt.Errorf("cloud URL, run ID, and recipe are required")
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPatch, cloudURL+"/api/v1/submissions/"+runID+"/recipe", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	httpClient := &http.Client{Timeout: 30 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("attach recipe failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// AttachJudge retroactively attaches or updates a run's JudgeReport on an already-submitted
// cloud run via PATCH /api/v1/submissions/<runID>/judge without duplicating the run or re-uploading media.
func AttachJudge(cloudURL, token, runID string, jr *runstore.JudgeReport) error {
	cloudURL = strings.TrimRight(strings.TrimSpace(cloudURL), "/")
	runID = strings.Trim(strings.TrimSpace(runID), "/")
	if cloudURL == "" || runID == "" || jr == nil {
		return fmt.Errorf("cloud URL, run ID, and judge report are required")
	}
	raw, err := json.Marshal(jr)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPatch, cloudURL+"/api/v1/submissions/"+runID+"/judge", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	httpClient := &http.Client{Timeout: 30 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("attach judge failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func supportsChunkedUpload(httpClient *http.Client, cloudURL string) bool {
	c := &http.Client{Timeout: 8 * time.Second}
	resp, err := c.Get(cloudURL + "/api/v1/health")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var h struct {
		ChunkedUpload bool `json:"chunked_upload"`
	}
	if json.NewDecoder(resp.Body).Decode(&h) != nil {
		return false
	}
	return h.ChunkedUpload
}

func submitChunked(httpClient *http.Client, cloudURL, token string, bundle runstore.RunBundle) (SubmitResult, error) {
	// 1. Create the run with metadata + eval + judge JSON only (a few KB).
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	metaBytes, err := json.Marshal(bundle.Meta)
	if err != nil {
		return SubmitResult{}, err
	}
	_ = mw.WriteField("meta", string(metaBytes))
	if bundle.Eval != nil {
		b, _ := json.Marshal(bundle.Eval)
		_ = mw.WriteField("eval", string(b))
	}
	if bundle.Judge != nil {
		b, _ := json.Marshal(bundle.Judge)
		_ = mw.WriteField("judge", string(b))
	}
	if err := mw.Close(); err != nil {
		return SubmitResult{}, err
	}

	req, err := http.NewRequest(http.MethodPost, cloudURL+"/api/v1/submissions", &body)
	if err != nil {
		return SubmitResult{}, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return SubmitResult{}, err
	}
	respBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return SubmitResult{}, fmt.Errorf("submit failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var out SubmitResult
	if err := json.Unmarshal(respBytes, &out); err != nil {
		return SubmitResult{}, err
	}
	if out.RunID == "" {
		return SubmitResult{}, fmt.Errorf("server did not return run_id")
	}

	// 2. Upload media artifacts individually in <= ChunkSize pieces, deduplicating identical seg_0.mp4.
	if bundle.Eval != nil {
		var videoSHA string
		if bundle.Eval.VideoFile != "" {
			vp := filepath.Join(bundle.Dir, filepath.FromSlash(bundle.Eval.VideoFile))
			if st, err := os.Stat(vp); err == nil && !st.IsDir() {
				videoSHA, _ = fileSHA256(vp)
				if err := uploadFileChunked(httpClient, cloudURL, token, out.RunID, "video", "showcase.mp4", vp); err != nil {
					return SubmitResult{}, fmt.Errorf("upload showcase.mp4: %w", err)
				}
			}
		}
		for _, rel := range bundle.Eval.Screenshots {
			sp := filepath.Join(bundle.Dir, filepath.FromSlash(rel))
			if st, err := os.Stat(sp); err == nil && !st.IsDir() {
				if err := uploadFileChunked(httpClient, cloudURL, token, out.RunID, "screenshots", filepath.Base(sp), sp); err != nil {
					return SubmitResult{}, fmt.Errorf("upload screenshot %s: %w", filepath.Base(sp), err)
				}
			}
		}
		for _, rel := range bundle.Eval.OffRailShots {
			sp := filepath.Join(bundle.Dir, filepath.FromSlash(rel))
			if st, err := os.Stat(sp); err == nil && !st.IsDir() {
				if err := uploadFileChunked(httpClient, cloudURL, token, out.RunID, "offrail", filepath.Base(sp), sp); err != nil {
					return SubmitResult{}, fmt.Errorf("upload offrail %s: %w", filepath.Base(sp), err)
				}
			}
		}
		for _, rel := range bundle.Eval.SegmentVideos {
			sp := filepath.Join(bundle.Dir, filepath.FromSlash(rel))
			if st, err := os.Stat(sp); err == nil && !st.IsDir() {
				if videoSHA != "" {
					if segSHA, err := fileSHA256(sp); err == nil && segSHA == videoSHA {
						if err := copySegmentFromVideo(httpClient, cloudURL, token, out.RunID, filepath.Base(sp)); err == nil {
							continue
						}
					}
				}
				if err := uploadFileChunked(httpClient, cloudURL, token, out.RunID, "segments", filepath.Base(sp), sp); err != nil {
					return SubmitResult{}, fmt.Errorf("upload segment %s: %w", filepath.Base(sp), err)
				}
			}
		}
	}

	if out.URL != "" && strings.HasPrefix(out.URL, "/") {
		out.URL = cloudURL + out.URL
	}
	return out, nil
}

func uploadFileChunked(httpClient *http.Client, cloudURL, token, runID, kind, name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	total := st.Size()
	cs := ChunkSize
	if cs <= 0 {
		cs = 20 << 20
	}

	buf := make([]byte, minInt64(cs, maxInt64(total, 1)))
	var offset int64
	for {
		n, rerr := io.ReadFull(f, buf)
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			return rerr
		}
		if n == 0 && offset > 0 {
			break
		}
		q := url.Values{}
		q.Set("kind", kind)
		q.Set("name", name)
		q.Set("offset", fmt.Sprintf("%d", offset))
		endpoint := fmt.Sprintf("%s/api/v1/submissions/%s/file?%s", cloudURL, runID, q.Encode())
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(buf[:n]))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return err
		}
		rb, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
		}
		offset += int64(n)
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF || offset >= total {
			break
		}
	}
	return nil
}

func copySegmentFromVideo(httpClient *http.Client, cloudURL, token, runID, segName string) error {
	q := url.Values{}
	q.Set("kind", "segments")
	q.Set("name", segName)
	q.Set("copy_from", "showcase.mp4")
	endpoint := fmt.Sprintf("%s/api/v1/submissions/%s/file?%s", cloudURL, runID, q.Encode())
	req, err := http.NewRequest(http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	rb, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	return nil
}

func submitMonolithic(httpClient *http.Client, cloudURL, token string, bundle runstore.RunBundle) (SubmitResult, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	metaBytes, err := json.Marshal(bundle.Meta)
	if err != nil {
		return SubmitResult{}, err
	}
	_ = mw.WriteField("meta", string(metaBytes))

	if bundle.Eval != nil {
		b, _ := json.Marshal(bundle.Eval)
		_ = mw.WriteField("eval", string(b))
	}
	if bundle.Judge != nil {
		b, _ := json.Marshal(bundle.Judge)
		_ = mw.WriteField("judge", string(b))
	}
	if bundle.Eval != nil && bundle.Eval.VideoFile != "" {
		vp := filepath.Join(bundle.Dir, bundle.Eval.VideoFile)
		if f, err := os.Open(vp); err == nil {
			part, _ := mw.CreateFormFile("video", "showcase.mp4")
			_, _ = io.Copy(part, f)
			_ = f.Close()
		}
	}
	if bundle.Eval != nil {
		for _, rel := range bundle.Eval.Screenshots {
			sp := filepath.Join(bundle.Dir, filepath.FromSlash(rel))
			if f, err := os.Open(sp); err == nil {
				part, _ := mw.CreateFormFile("screenshots", filepath.Base(sp))
				_, _ = io.Copy(part, f)
				_ = f.Close()
			}
		}
		for _, rel := range bundle.Eval.OffRailShots {
			sp := filepath.Join(bundle.Dir, filepath.FromSlash(rel))
			if f, err := os.Open(sp); err == nil {
				part, _ := mw.CreateFormFile("offrail", filepath.Base(sp))
				_, _ = io.Copy(part, f)
				_ = f.Close()
			}
		}
		for _, rel := range bundle.Eval.SegmentVideos {
			sp := filepath.Join(bundle.Dir, filepath.FromSlash(rel))
			if f, err := os.Open(sp); err == nil {
				part, _ := mw.CreateFormFile("segments", filepath.Base(sp))
				_, _ = io.Copy(part, f)
				_ = f.Close()
			}
		}
	}
	if err := mw.Close(); err != nil {
		return SubmitResult{}, err
	}

	req, err := http.NewRequest(http.MethodPost, cloudURL+"/api/v1/submissions", &body)
	if err != nil {
		return SubmitResult{}, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return SubmitResult{}, err
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return SubmitResult{}, fmt.Errorf("submit failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var out SubmitResult
	if err := json.Unmarshal(respBytes, &out); err != nil {
		return SubmitResult{}, err
	}
	if out.URL != "" && strings.HasPrefix(out.URL, "/") {
		out.URL = cloudURL + out.URL
	}
	return out, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
