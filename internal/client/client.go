// Package client uploads evaluated runs (meta, eval, judge, showcase.mp4, segments, screenshots, offrail) to a Realism-Bench server.
package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// ChunkSize caps each raw HTTP upload chunk well below proxy/CDN limits (e.g. Cloudflare 100 MiB).
var ChunkSize int64 = 20 << 20 // 20 MiB

type SubmitResult struct {
	OK            bool   `json:"ok"`
	RunID         string `json:"run_id"`
	URL           string `json:"url"`
	ChunkedUpload bool   `json:"chunked_upload,omitempty"`
}

// ValidatePublishable checks that a run bundle is eligible for publication to a Realism-Bench
// server: it must have a passing evaluation (eval.passed == true) and a concrete non-placeholder
// model identifier (after canonicalizing any attached recipe model).
func ValidatePublishable(b runstore.RunBundle) error {
	if b.Meta.Failure != nil {
		if b.Eval != nil && b.Eval.Passed && !b.Eval.StarterUnmodified {
			return fmt.Errorf("cannot publish this run as a failure: it passed its evaluation")
		}
	} else if b.Eval == nil || !b.Eval.Passed {
		return fmt.Errorf("cannot publish failed or unevaluated run; only valid passing runs (eval.passed=true) may be published")
	} else if b.Eval.StarterUnmodified {
		return fmt.Errorf("cannot publish run with unmodified starter scene (starter_unmodified=true)")
	}
	if err := CheckNames(b.Meta); err != nil {
		return err
	}
	sanitized := runstore.SanitizeMetaForPublic(b.Meta)
	if runstore.IsPlaceholderModel(sanitized.Model) {
		return fmt.Errorf("cannot publish run with placeholder model %q; model must name a specific model", sanitized.Model)
	}
	if b.Meta.Recipe != nil && strings.TrimSpace(b.Meta.Recipe.Model) != "" {
		if runstore.IsPlaceholderModel(b.Meta.Recipe.Model) {
			return fmt.Errorf("cannot publish run with placeholder model %q; model must name a specific model", b.Meta.Recipe.Model)
		}
	} else if runstore.IsPlaceholderModel(b.Meta.Model) {
		return fmt.Errorf("cannot publish run with placeholder model %q; model must name a specific model", b.Meta.Model)
	}
	return nil
}

// CheckNames refuses what the server refuses, and says where to change it. The names count as they
// were declared and as they would be sent. The error shows no folder and no run ID, because the
// runner makes both from the model's name.
func CheckNames(meta runstore.RunMeta) error {
	declared := meta
	declared.ProducingRoute = declared.Route()
	err := declared.CheckNames()
	if err == nil {
		err = wireMeta(meta).CheckNames()
	}
	if err != nil {
		return fmt.Errorf("cannot publish run: %w. Change it in the meta.json of this run (and \"model\" there, if it comes from the same name) or, for a recipe field, in the recipe of --recipe, and submit again", err)
	}
	return nil
}

func Submit(cloudURL, token string, bundle runstore.RunBundle) (SubmitResult, error) {
	cloudURL = strings.TrimRight(strings.TrimSpace(cloudURL), "/")
	if cloudURL == "" {
		return SubmitResult{}, fmt.Errorf("cloud URL is required")
	}
	if err := ValidatePublishable(bundle); err != nil {
		return SubmitResult{}, err
	}
	if bundle.Meta.Failure != nil {
		bundle.Eval, bundle.Judge = nil, nil // a failure record is metadata only
	}
	if err := validateBundleMediaPaths(bundle.Eval); err != nil {
		return SubmitResult{}, err
	}
	var (
		bundleRoot   *os.Root
		privateInfos []os.FileInfo
	)
	if bundle.Dir != "" && hasBundleMediaRefs(bundle.Eval) {
		dirLstat, err := os.Lstat(bundle.Dir)
		if err != nil {
			return SubmitResult{}, fmt.Errorf("stat bundle directory: %w", err)
		}
		if dirLstat.Mode()&os.ModeSymlink != 0 || !dirLstat.IsDir() {
			return SubmitResult{}, fmt.Errorf("refusing symlink or non-directory bundle path %q", bundle.Dir)
		}
		r, err := os.OpenRoot(bundle.Dir)
		if err != nil {
			return SubmitResult{}, fmt.Errorf("open bundle directory: %w", err)
		}
		defer r.Close()
		rootStat, err := r.Stat(".")
		if err != nil {
			return SubmitResult{}, fmt.Errorf("stat pinned bundle root: %w", err)
		}
		if !os.SameFile(dirLstat, rootStat) {
			return SubmitResult{}, fmt.Errorf("bundle directory %q changed during open", bundle.Dir)
		}
		privateInfos, err = collectBundlePrivateFileInfos(r)
		if err != nil {
			return SubmitResult{}, err
		}
		if err := preflightBundleMediaFiles(r, privateInfos, bundle.Eval); err != nil {
			return SubmitResult{}, err
		}
		bundleRoot = r
	}
	if suiteTotalWh := localSuiteMeteredEnergyWh(bundle); suiteTotalWh > 0 {
		if bundle.Meta.Energy == nil {
			bundle.Meta.Energy = &runstore.EnergyInfo{
				SharedBatch:   true,
				SuiteEnergyWh: suiteTotalWh,
			}
		} else {
			en := *bundle.Meta.Energy
			if en.SuiteEnergyWh > 0 && !math.IsNaN(en.SuiteEnergyWh) && !math.IsInf(en.SuiteEnergyWh, 0) {
				tol := math.Max(1e-6, 1e-9*math.Max(en.SuiteEnergyWh, suiteTotalWh))
				if math.Abs(en.SuiteEnergyWh-suiteTotalWh) > tol {
					return SubmitResult{}, fmt.Errorf("cannot publish run: energy.suite_energy_wh (%g Wh) conflicts with local suite manifest total (%g Wh)", en.SuiteEnergyWh, suiteTotalWh)
				}
			} else {
				en.SuiteEnergyWh = suiteTotalWh
			}
			en.SharedBatch = true
			bundle.Meta.Energy = &en
		}
	}
	bundle.Meta = wireMeta(bundle.Meta)
	httpClient := &http.Client{Timeout: 5 * time.Minute}

	if supportsChunkedUpload(httpClient, cloudURL) {
		return submitChunked(httpClient, cloudURL, token, bundle, bundleRoot, privateInfos)
	}
	return submitMonolithic(httpClient, cloudURL, token, bundle, bundleRoot, privateInfos)
}

// wireMeta returns the metadata both upload paths send: a sanitized copy of meta. The
// producing route is ProducingRoute or, for a run from the preceding runner, its sole saved
// alias, recovered before sanitizing sorts other identities in. A run with neither a route nor
// an alias (recorded before any recipe) was produced through its own model, which is kept as
// the route before an attached recipe replaces it. The aliases are never sent: the
// server derives them itself. The host-neutral route is sent as ProducingRoute and, when an
// attached recipe declares the model, also as the model, so the server records it as an alias
// of the recipe model exactly as for a direct submission. A recipe without a model keeps the
// run's model and still carries the route.
func wireMeta(meta runstore.RunMeta) runstore.RunMeta {
	meta.ProducingRoute = meta.Route()
	m := runstore.SanitizeMetaForPublic(meta)
	m.ModelAliases = nil
	if m.ProducingRoute != "" && m.Recipe != nil && strings.TrimSpace(m.Recipe.Model) != "" {
		m.Model = m.ProducingRoute
	}
	return m
}

// localSuiteMeteredEnergyWh reads any positive rig_energy_wh / total_energy_wh from a local
// <store>/suites/<suite_id>/suite.json manifest alongside bundle.Dir so existing and new
// parallel-suite bundles always carry their trusted rig meter when uploaded.
func localSuiteMeteredEnergyWh(bundle runstore.RunBundle) float64 {
	if bundle.Dir == "" || bundle.Meta.Orchestration == nil {
		return 0
	}
	suiteID := strings.TrimSpace(bundle.Meta.Orchestration.SuiteID)
	if suiteID == "" || suiteID == "." || suiteID == ".." || strings.ContainsAny(suiteID, `/\`) {
		return 0
	}
	runsDir := filepath.Dir(filepath.Dir(filepath.Clean(bundle.Dir)))
	if filepath.Base(runsDir) != "runs" {
		return 0
	}
	suitePath := filepath.Join(filepath.Dir(runsDir), "suites", suiteID, "suite.json")
	info, err := os.Lstat(suitePath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return 0
	}
	data, err := os.ReadFile(suitePath)
	if err != nil {
		return 0
	}
	var rec struct {
		TotalEnergyWh float64 `json:"total_energy_wh"`
		RigEnergyWh   float64 `json:"rig_energy_wh"`
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return 0
	}
	best := 0.0
	if rec.TotalEnergyWh > 0 && !math.IsNaN(rec.TotalEnergyWh) && !math.IsInf(rec.TotalEnergyWh, 0) {
		best = rec.TotalEnergyWh
	}
	if rec.RigEnergyWh > best && !math.IsNaN(rec.RigEnergyWh) && !math.IsInf(rec.RigEnergyWh, 0) {
		best = rec.RigEnergyWh
	}
	return best
}

// AttachRecipe retroactively stamps or updates a run's RecipeInfo on an already-submitted
// cloud run via PATCH /api/v1/submissions/<runID>/recipe without re-uploading media.
func AttachRecipe(cloudURL, token, runID string, rec *runstore.RecipeInfo) error {
	if rec == nil {
		return fmt.Errorf("cloud URL, run ID, and recipe are required")
	}
	if err := rec.CheckNames(); err != nil {
		return fmt.Errorf("cannot attach recipe: %w. Change it in the recipe and try again", err)
	}
	return patchSubmissionJSON(context.Background(), cloudURL, token, runID, "recipe", "attach recipe", rec)
}

// AttachJudge retroactively attaches or updates a run's JudgeReport on an already-submitted
// cloud run via PATCH /api/v1/submissions/<runID>/judge without duplicating the run or re-uploading media.
func AttachJudge(cloudURL, token, runID string, jr *runstore.JudgeReport) error {
	if jr == nil {
		return fmt.Errorf("cloud URL, run ID, and judge report are required")
	}
	return patchSubmissionJSON(context.Background(), cloudURL, token, runID, "judge", "attach judge", jr)
}

// AttachPanelReport adds one report to the panel reports of a published run.
func AttachPanelReport(cloudURL, token, runID string, jr *runstore.JudgeReport) error {
	return patchSubmissionJSON(context.Background(), cloudURL, token, runID, "judges", "attach panel report", jr)
}

// sanitizeOrchestrationForWire builds a public-safe copy of orch without mutating the caller's
// struct, rejecting any nonempty role identity that cannot be safely represented so
// judge-independence evidence is never silently stripped before upload.
func sanitizeOrchestrationForWire(orch *runstore.OrchestrationInfo) (*runstore.OrchestrationInfo, error) {
	if orch == nil {
		return nil, fmt.Errorf("cloud URL, run ID, and orchestration are required")
	}
	sanitized := runstore.SanitizeOrchestrationForPublic(orch)
	for _, role := range []struct {
		name string
		raw  string
		safe string
	}{
		{"orchestrator_model", orch.OrchestratorModel, sanitized.OrchestratorModel},
		{"worker_model", orch.WorkerModel, sanitized.WorkerModel},
		{"verifier_model", orch.VerifierModel, sanitized.VerifierModel},
	} {
		if strings.TrimSpace(role.raw) != "" && role.safe == "" {
			return nil, fmt.Errorf("cannot safely publish orchestration %s: unrepresentable private model identity", role.name)
		}
	}
	return sanitized, nil
}

// PatchOrchestration retroactively updates a run's OrchestrationInfo on an already-submitted
// cloud run via PATCH /api/v1/submissions/<runID>/orchestration without re-uploading media.
func PatchOrchestration(ctx context.Context, cloudURL, token, runID string, orch *runstore.OrchestrationInfo) error {
	if orch == nil {
		return fmt.Errorf("cloud URL, run ID, and orchestration are required")
	}
	wireOrch, err := sanitizeOrchestrationForWire(orch)
	if err != nil {
		return err
	}
	return patchSubmissionJSON(ctx, cloudURL, token, runID, "orchestration", "patch orchestration", wireOrch)
}

func patchSubmissionJSON(ctx context.Context, cloudURL, token, runID, suffix, label string, payload any) error {
	cloudURL = strings.TrimRight(strings.TrimSpace(cloudURL), "/")
	runID = strings.Trim(strings.TrimSpace(runID), "/")
	if cloudURL == "" || runID == "" {
		return fmt.Errorf("cloud URL and run ID are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, cloudURL+"/api/v1/submissions/"+runID+"/"+suffix, bytes.NewReader(raw))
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
		return fmt.Errorf("%s failed (HTTP %d): %s", label, resp.StatusCode, strings.TrimSpace(string(body)))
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

func hasBundleMediaRefs(ev *runstore.EvalReport) bool {
	if ev == nil {
		return false
	}
	return ev.VideoFile != "" || len(ev.Screenshots) > 0 || len(ev.OffRailShots) > 0 || len(ev.SegmentVideos) > 0
}

func hasAllowedMediaExt(name string, exts ...string) bool {
	lower := strings.ToLower(name)
	for _, ext := range exts {
		if strings.HasSuffix(lower, ext) && len(lower) > len(ext) {
			return true
		}
	}
	return false
}

// validateBundleMediaRelPath enforces the strict media-path allowlist for client uploads so
// mislabeled or traversal paths (e.g. starter_excluded.json, meta.json, eval.json, judge.json,
// workspace/..., .quarantine-*, or ../...) are rejected before any file is opened or uploaded.
func validateBundleMediaRelPath(kind, rel string) error {
	if rel == "" {
		return fmt.Errorf("invalid %s media path: empty path", kind)
	}
	if strings.ContainsAny(rel, "\\\x00") || strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) || strings.Contains(rel, "..") {
		return fmt.Errorf("invalid %s media path %q: forbidden path characters or traversal", kind, rel)
	}
	segs := strings.Split(rel, "/")
	for _, seg := range segs {
		if seg == "" || strings.HasPrefix(seg, ".") {
			return fmt.Errorf("invalid %s media path %q: empty or hidden path segment", kind, rel)
		}
	}
	switch segs[0] {
	case runstore.StarterExcludedFile, "meta.json", "eval.json", "judge.json", "workspace":
		return fmt.Errorf("invalid %s media path %q: private run file is not uploadable media", kind, rel)
	}
	switch kind {
	case "video":
		if len(segs) != 1 || !hasAllowedMediaExt(segs[0], ".mp4", ".webm") {
			return fmt.Errorf("invalid video media path %q: must be top-level .mp4 or .webm", rel)
		}
	case "screenshots":
		if len(segs) != 2 || segs[0] != "screenshots" || !hasAllowedMediaExt(segs[1], ".png", ".jpg", ".jpeg", ".webp") {
			return fmt.Errorf("invalid screenshots media path %q: must be screenshots/<file>.(png|jpg|jpeg|webp)", rel)
		}
	case "offrail":
		if len(segs) != 2 || segs[0] != "offrail" || !hasAllowedMediaExt(segs[1], ".png", ".jpg", ".jpeg", ".webp") {
			return fmt.Errorf("invalid offrail media path %q: must be offrail/<file>.(png|jpg|jpeg|webp)", rel)
		}
	case "segments":
		if len(segs) != 2 || segs[0] != "segments" || !hasAllowedMediaExt(segs[1], ".mp4", ".webm") {
			return fmt.Errorf("invalid segments media path %q: must be segments/<file>.(mp4|webm)", rel)
		}
	default:
		return fmt.Errorf("unknown media kind %q", kind)
	}
	return nil
}

func validateBundleMediaPaths(ev *runstore.EvalReport) error {
	if ev == nil {
		return nil
	}
	if ev.VideoFile != "" {
		if err := validateBundleMediaRelPath("video", ev.VideoFile); err != nil {
			return err
		}
	}
	for _, rel := range ev.Screenshots {
		if err := validateBundleMediaRelPath("screenshots", rel); err != nil {
			return err
		}
	}
	for _, rel := range ev.OffRailShots {
		if err := validateBundleMediaRelPath("offrail", rel); err != nil {
			return err
		}
	}
	for _, rel := range ev.SegmentVideos {
		if err := validateBundleMediaRelPath("segments", rel); err != nil {
			return err
		}
	}
	return nil
}

var bundlePrivateRunFiles = []string{
	runstore.StarterExcludedFile,
	"meta.json",
	"eval.json",
	"judge.json",
}

func collectBundlePrivateFileInfos(root *os.Root) ([]os.FileInfo, error) {
	if root == nil {
		return nil, nil
	}
	var infos []os.FileInfo
	for _, name := range bundlePrivateRunFiles {
		fi, err := root.Lstat(name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("stat private run file %q: %w", name, err)
		}
		infos = append(infos, fi)
	}
	return infos, nil
}

func validateMediaLinkCount(rel string, nlink uint64) error {
	if nlink != 1 {
		return fmt.Errorf("refusing media file %q with invalid link count (links=%d, want 1)", rel, nlink)
	}
	return nil
}

// openBundleMediaFile opens a validated media file strictly inside root (*os.Root) using a
// nonblocking, no-follow descriptor open (never blocking on FIFOs, never following symlinks on
// parent media directories or leaves), requires an exact single-link invariant (nlink == 1,
// rejecting both 0 and > 1), and refuses any file sharing an inode with runner-owned private
// run metadata/sidecars.
func openBundleMediaFile(root *os.Root, privateInfos []os.FileInfo, kind, rel string) (*os.File, os.FileInfo, error) {
	if err := validateBundleMediaRelPath(kind, rel); err != nil {
		return nil, nil, err
	}
	if root == nil {
		return nil, nil, os.ErrNotExist
	}
	f, statInfo, nlink, err := tasks.OpenRegularFileNonBlockInRoot(root, rel)
	if err != nil {
		return nil, nil, err
	}
	if err := validateMediaLinkCount(rel, nlink); err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	for _, priv := range privateInfos {
		if os.SameFile(statInfo, priv) {
			_ = f.Close()
			return nil, nil, fmt.Errorf("refusing media file %q aliasing private run file", rel)
		}
	}
	return f, statInfo, nil
}

func preflightBundleMediaFiles(root *os.Root, privateInfos []os.FileInfo, ev *runstore.EvalReport) error {
	if ev == nil {
		return nil
	}
	check := func(kind, rel string) error {
		f, _, err := openBundleMediaFile(root, privateInfos, kind, rel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		return f.Close()
	}
	if ev.VideoFile != "" {
		if err := check("video", ev.VideoFile); err != nil {
			return err
		}
	}
	for _, rel := range ev.Screenshots {
		if err := check("screenshots", rel); err != nil {
			return err
		}
	}
	for _, rel := range ev.OffRailShots {
		if err := check("offrail", rel); err != nil {
			return err
		}
	}
	for _, rel := range ev.SegmentVideos {
		if err := check("segments", rel); err != nil {
			return err
		}
	}
	return nil
}

func submitChunked(httpClient *http.Client, cloudURL, token string, bundle runstore.RunBundle, bundleRoot *os.Root, privateInfos []os.FileInfo) (SubmitResult, error) {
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
	if bundle.Eval != nil && bundleRoot != nil {
		var videoSHA string
		if bundle.Eval.VideoFile != "" {
			vf, vst, err := openBundleMediaFile(bundleRoot, privateInfos, "video", bundle.Eval.VideoFile)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					return SubmitResult{}, fmt.Errorf("open showcase.mp4: %w", err)
				}
			} else {
				videoSHA, _ = openFileSHA256(vf)
				if _, serr := vf.Seek(0, io.SeekStart); serr != nil {
					_ = vf.Close()
					return SubmitResult{}, fmt.Errorf("rewind showcase.mp4: %w", serr)
				}
				uerr := uploadOpenFileChunked(httpClient, cloudURL, token, out.RunID, "video", "showcase.mp4", vf, vst.Size())
				_ = vf.Close()
				if uerr != nil {
					return SubmitResult{}, fmt.Errorf("upload showcase.mp4: %w", uerr)
				}
			}
		}
		for _, rel := range bundle.Eval.Screenshots {
			sf, sst, err := openBundleMediaFile(bundleRoot, privateInfos, "screenshots", rel)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					return SubmitResult{}, fmt.Errorf("open screenshot %s: %w", rel, err)
				}
				continue
			}
			base := path.Base(rel)
			uerr := uploadOpenFileChunked(httpClient, cloudURL, token, out.RunID, "screenshots", base, sf, sst.Size())
			_ = sf.Close()
			if uerr != nil {
				return SubmitResult{}, fmt.Errorf("upload screenshot %s: %w", base, uerr)
			}
		}
		for _, rel := range bundle.Eval.OffRailShots {
			sf, sst, err := openBundleMediaFile(bundleRoot, privateInfos, "offrail", rel)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					return SubmitResult{}, fmt.Errorf("open offrail %s: %w", rel, err)
				}
				continue
			}
			base := path.Base(rel)
			uerr := uploadOpenFileChunked(httpClient, cloudURL, token, out.RunID, "offrail", base, sf, sst.Size())
			_ = sf.Close()
			if uerr != nil {
				return SubmitResult{}, fmt.Errorf("upload offrail %s: %w", base, uerr)
			}
		}
		for _, rel := range bundle.Eval.SegmentVideos {
			sf, sst, err := openBundleMediaFile(bundleRoot, privateInfos, "segments", rel)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					return SubmitResult{}, fmt.Errorf("open segment %s: %w", rel, err)
				}
				continue
			}
			base := path.Base(rel)
			copied := false
			if videoSHA != "" {
				if segSHA, herr := openFileSHA256(sf); herr == nil && segSHA == videoSHA {
					if cerr := copySegmentFromVideo(httpClient, cloudURL, token, out.RunID, base); cerr == nil {
						copied = true
					}
				}
				if !copied {
					if _, serr := sf.Seek(0, io.SeekStart); serr != nil {
						_ = sf.Close()
						return SubmitResult{}, fmt.Errorf("rewind segment %s: %w", base, serr)
					}
				}
			}
			if copied {
				_ = sf.Close()
				continue
			}
			uerr := uploadOpenFileChunked(httpClient, cloudURL, token, out.RunID, "segments", base, sf, sst.Size())
			_ = sf.Close()
			if uerr != nil {
				return SubmitResult{}, fmt.Errorf("upload segment %s: %w", base, uerr)
			}
		}
		if videoSHA != "" {
			// Optional: without a web copy the run page plays the master.
			if err := submitWebCopy(httpClient, cloudURL, token, out.RunID, bundleRoot, privateInfos, bundle.Eval.VideoFile); err != nil {
				fmt.Fprintf(os.Stderr, "WARN: no web copy for %s, its page will play the master: %v\n", out.RunID, err)
			}
			// Optional: without a tile film the home page shows stills of this run.
			if err := submitTileFilm(httpClient, cloudURL, token, out.RunID, bundleRoot, privateInfos, bundle.Eval.VideoFile); err != nil {
				fmt.Fprintf(os.Stderr, "WARN: no tile film for %s, the home page will show stills of it: %v\n", out.RunID, err)
			}
		}
		// Optional too: without a light clip the rating pages show the full segment.
		for _, rel := range bundle.Eval.SegmentVideos {
			if err := submitLightClip(httpClient, cloudURL, token, out.RunID, bundle.Meta.Task, bundleRoot, privateInfos, rel); err != nil {
				fmt.Fprintf(os.Stderr, "WARN: no light clip of %s for %s, voters will load the full segment: %v\n", path.Base(rel), out.RunID, err)
			}
		}
	}

	if out.URL != "" && strings.HasPrefix(out.URL, "/") {
		out.URL = cloudURL + out.URL
	}
	return out, nil
}

func uploadOpenFileChunked(httpClient *http.Client, cloudURL, token, runID, kind, name string, f *os.File, total int64) error {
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

func submitMonolithic(httpClient *http.Client, cloudURL, token string, bundle runstore.RunBundle, bundleRoot *os.Root, privateInfos []os.FileInfo) (SubmitResult, error) {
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
	appendMediaPart := func(kind, rel, fieldName, partFileName string) error {
		f, _, err := openBundleMediaFile(bundleRoot, privateInfos, kind, rel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		defer f.Close()
		part, err := mw.CreateFormFile(fieldName, partFileName)
		if err != nil {
			return err
		}
		_, err = io.Copy(part, f)
		return err
	}
	if bundle.Eval != nil && bundleRoot != nil {
		if bundle.Eval.VideoFile != "" {
			if err := appendMediaPart("video", bundle.Eval.VideoFile, "video", "showcase.mp4"); err != nil {
				return SubmitResult{}, fmt.Errorf("attach showcase.mp4: %w", err)
			}
		}
		for _, rel := range bundle.Eval.Screenshots {
			if err := appendMediaPart("screenshots", rel, "screenshots", path.Base(rel)); err != nil {
				return SubmitResult{}, fmt.Errorf("attach screenshot %s: %w", rel, err)
			}
		}
		for _, rel := range bundle.Eval.OffRailShots {
			if err := appendMediaPart("offrail", rel, "offrail", path.Base(rel)); err != nil {
				return SubmitResult{}, fmt.Errorf("attach offrail %s: %w", rel, err)
			}
		}
		for _, rel := range bundle.Eval.SegmentVideos {
			if err := appendMediaPart("segments", rel, "segments", path.Base(rel)); err != nil {
				return SubmitResult{}, fmt.Errorf("attach segment %s: %w", rel, err)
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

func openFileSHA256(f *os.File) (string, error) {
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
