package eval

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/scenefile"
)

type RailKey struct {
	T          float64            `json:"t"`
	Pos        [3]float64         `json:"pos"`
	Target     [3]float64         `json:"target"`
	Up         *[3]float64        `json:"up,omitempty"`
	VFovDeg    float64            `json:"vfov_deg"`
	FocusM     float64            `json:"focus_m,omitempty"`
	FNumber    float64            `json:"f_number,omitempty"`
	ShutterDeg float64            `json:"shutter_deg,omitempty"`
	ExposureEV *float64           `json:"exposure_ev,omitempty"`
	Controls   map[string]float64 `json:"controls,omitempty"`
}

type Rail struct {
	Version   int        `json:"version"`
	Scene     string     `json:"scene,omitempty"`
	Units     string     `json:"units"`
	Up        [3]float64 `json:"up"`
	FPS       int        `json:"fps"`
	DurationS float64    `json:"duration_s"`
	Keys      []RailKey  `json:"keys"`
}

type RailSample struct {
	T        float64
	Pos      [3]float64
	Target   [3]float64
	Up       [3]float64
	VFovDeg  float64
	Controls map[string]float64
}

func ParseRail(raw []byte) (Rail, error) {
	var r Rail
	if err := json.Unmarshal(raw, &r); err != nil {
		return Rail{}, err
	}
	if len(r.Keys) == 0 {
		return Rail{}, fmt.Errorf("rail has no keys")
	}
	if r.Up == [3]float64{} {
		r.Up = [3]float64{0, 1, 0}
	}
	if r.DurationS <= 0 {
		r.DurationS = r.Keys[len(r.Keys)-1].T
	}
	if r.FPS <= 0 {
		r.FPS = 30
	}
	return r, nil
}

// SampleRail mirrors tasks/_starter-scene/src/realism/rail.js bit-for-bit.
func SampleRail(r Rail, rawT float64) RailSample {
	t := math.Max(0, math.Min(r.DurationS, rawT))
	keys := r.Keys
	if len(keys) == 1 || t <= keys[0].T {
		return sampleFromKey(r, keys[0], t)
	}
	last := keys[len(keys)-1]
	if t >= last.T {
		return sampleFromKey(r, last, t)
	}
	lo, hi := 0, len(keys)-1
	for hi-lo > 1 {
		mid := (lo + hi) >> 1
		if keys[mid].T <= t {
			lo = mid
		} else {
			hi = mid
		}
	}
	a, b := keys[lo], keys[hi]
	u := 0.0
	if span := b.T - a.T; span > 0 {
		u = (t - a.T) / span
	}
	upA := r.Up
	if a.Up != nil {
		upA = *a.Up
	}
	upB := upA
	if b.Up != nil {
		upB = *b.Up
	}
	ctrls := map[string]float64{}
	for k, va := range a.Controls {
		ctrls[k] = va
	}
	for k, vb := range b.Controls {
		if _, ok := ctrls[k]; !ok || u >= 1 {
			ctrls[k] = vb
		}
	}
	return RailSample{
		T:        t,
		Pos:      lerp3(a.Pos, b.Pos, u),
		Target:   lerp3(a.Target, b.Target, u),
		Up:       lerp3(upA, upB, u),
		VFovDeg:  a.VFovDeg + (b.VFovDeg-a.VFovDeg)*u,
		Controls: ctrls,
	}
}

func sampleFromKey(r Rail, k RailKey, t float64) RailSample {
	up := r.Up
	if k.Up != nil {
		up = *k.Up
	}
	ctrls := map[string]float64{}
	for ck, cv := range k.Controls {
		ctrls[ck] = cv
	}
	return RailSample{T: t, Pos: k.Pos, Target: k.Target, Up: up, VFovDeg: k.VFovDeg, Controls: ctrls}
}

type OffRailPose struct {
	Name    string
	Pos     [3]float64
	Target  [3]float64
	VFovDeg float64
}

// ComputeOffRailPoses derives left, right, high, and reverse free-cam poses from a rail camera pose.
func ComputeOffRailPoses(pos, target [3]float64, vfov float64) []OffRailPose {
	dx, dy, dz := target[0]-pos[0], target[1]-pos[1], target[2]-pos[2]
	dist := math.Sqrt(dx*dx + dy*dy + dz*dz)
	if dist < 0.2 {
		dist = 1.0
	}
	fx, fy, fz := dx/dist, dy/dist, dz/dist
	// right = normalize(forward x up(0,1,0)) = (-fz, 0, fx)
	rx, rz := -fz, fx
	rl := math.Hypot(rx, rz)
	if rl < 1e-6 {
		rx, rz = 1, 0
	} else {
		rx, rz = rx/rl, rz/rl
	}
	shift := dist * 0.10
	rise := dist * 0.50
	// reverse stands beyond target looking back at the rail camera position
	revPos := [3]float64{target[0] + fx*dist*0.8, math.Max(0.4, target[1]+0.35), target[2] + fz*dist*0.8}
	_ = fy
	return []OffRailPose{
		{Name: "left", Pos: [3]float64{pos[0] - rx*shift, pos[1], pos[2] - rz*shift}, Target: target, VFovDeg: vfov},
		{Name: "right", Pos: [3]float64{pos[0] + rx*shift, pos[1], pos[2] + rz*shift}, Target: target, VFovDeg: vfov},
		{Name: "high", Pos: [3]float64{pos[0], pos[1] + rise, pos[2]}, Target: target, VFovDeg: vfov},
		{Name: "reverse", Pos: revPos, Target: pos, VFovDeg: vfov},
	}
}

func CompareCameraPose(gotPos, gotTarget [3]float64, gotVFov float64, exp RailSample, pol Policy) (bool, string) {
	posErr := vecDist(gotPos, exp.Pos)
	if posErr > pol.RailPosTolM {
		return false, fmt.Sprintf("camera position mismatch: %.4fm > %.4fm", posErr, pol.RailPosTolM)
	}
	if math.Abs(gotVFov-exp.VFovDeg) > pol.RailVFovTolDeg {
		return false, fmt.Sprintf("camera vFOV mismatch: %.4f° vs %.4f°", gotVFov, exp.VFovDeg)
	}
	gDir := vecNorm(vecSub(gotTarget, gotPos))
	eDir := vecNorm(vecSub(exp.Target, exp.Pos))
	dot := math.Max(-1, math.Min(1, gDir[0]*eDir[0]+gDir[1]*eDir[1]+gDir[2]*eDir[2]))
	angDeg := math.Acos(dot) * 180.0 / math.Pi
	if angDeg > pol.RailDirTolDeg {
		return false, fmt.Sprintf("camera direction mismatch: %.3f° > %.3f°", angDeg, pol.RailDirTolDeg)
	}
	return true, ""
}

// evalSeedFor picks the seed for evaluating a run. The first evaluation draws it at random after
// the agent has exited, so the agent cannot know it. A later one repeats the recorded seed, and a
// report from before seeds were recorded repeats the formula used then.
func evalSeedFor(bundle runstore.RunBundle) uint32 {
	if bundle.Eval != nil {
		if bundle.Eval.EvalSeed != 0 {
			return bundle.Eval.EvalSeed
		}
		return DeriveEvalSeed(bundle.Meta.ID)
	}
	var b [4]byte
	for {
		_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error
		if v := binary.BigEndian.Uint32(b[:]); v != 0 {
			return v
		}
	}
}

// DeriveEvalSeed deterministically hashes an ID into a uint32 seed (never zero). Anyone who knows
// the ID can compute it, so it is only for local checks and old reports.
func DeriveEvalSeed(runID string) uint32 {
	sum := sha256.Sum256([]byte("realism-bench-v1:" + runID))
	v := binary.BigEndian.Uint32(sum[:4])
	if v == 0 {
		v = 0x51a7c301
	}
	return v
}

// HashDirSHA256 produces a deterministic SHA-256 over all files in dir (sorted by relative path). It gives up on
// a folder that is too large for a scene, or that has anything else than files, folders and links to files.
func HashDirSHA256(dir string) (string, error) {
	var rels []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if rels = append(rels, filepath.ToSlash(rel)); len(rels) > maxSceneFiles {
			return errors.New("too many files")
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(rels)
	h := sha256.New()
	var size int64
	for _, rel := range rels {
		raw, err := scenefile.Read(filepath.Join(dir, filepath.FromSlash(rel)), scenefile.MaxBytes)
		if err != nil {
			return "", err
		}
		if size += int64(len(raw)); size > maxSceneBytes {
			return "", errors.New("too large")
		}
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write(raw)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func lerp3(a, b [3]float64, u float64) [3]float64 {
	return [3]float64{a[0] + (b[0]-a[0])*u, a[1] + (b[1]-a[1])*u, a[2] + (b[2]-a[2])*u}
}
func vecSub(a, b [3]float64) [3]float64 { return [3]float64{a[0] - b[0], a[1] - b[1], a[2] - b[2]} }
func vecDist(a, b [3]float64) float64 {
	d := vecSub(a, b)
	return math.Sqrt(d[0]*d[0] + d[1]*d[1] + d[2]*d[2])
}
func vecNorm(v [3]float64) [3]float64 {
	l := math.Sqrt(v[0]*v[0] + v[1]*v[1] + v[2]*v[2])
	if l < 1e-9 {
		return [3]float64{0, 0, -1}
	}
	return [3]float64{v[0] / l, v[1] / l, v[2] / l}
}
