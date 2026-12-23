package server

import "math"

// taste is what a voter's answers say about how much they like each base model: Bradley-Terry
// strengths with a standard normal prior, and their covariance. It only decides which pairs are
// worth asking next; the visitor's own profile is computed in the browser (web/src/taste.ts).
type taste struct {
	at    map[string]int
	games []game
	mean  []float64
	cov   [][]float64
}

type game struct {
	a, b int
	won  float64 // 1 when a won, 0.5 for "about the same"
}

func newTaste(models map[string]bool) *taste {
	t := &taste{at: map[string]int{}}
	for m := range models {
		t.at[m] = len(t.at)
	}
	n := len(t.at)
	t.mean, t.cov = make([]float64, n), make([][]float64, n)
	for i := range t.cov {
		t.cov[i] = make([]float64, n)
		t.cov[i][i] = 1
	}
	return t
}

func (t *taste) add(a, b, outcome string) {
	i, okA := t.at[a]
	j, okB := t.at[b]
	won, okO := map[string]float64{"A": 1, "B": 0, "tie": 0.5}[outcome]
	if okA && okB && okO && i != j {
		t.games = append(t.games, game{i, j, won})
	}
}

func chance(d float64) float64 { return 1 / (1 + math.Exp(-d)) }

// fit finds the most likely strengths with Newton's method. Each step builds the covariance from
// the prior by one update per game.
func (t *taste) fit() {
	n := len(t.mean)
	for range 25 {
		for i := range t.cov {
			clear(t.cov[i])
			t.cov[i][i] = 1
		}
		grad := make([]float64, n)
		for i, m := range t.mean {
			grad[i] = -m
		}
		for _, g := range t.games {
			p := chance(t.mean[g.a] - t.mean[g.b])
			grad[g.a] += g.won - p
			grad[g.b] -= g.won - p
			t.learn(g.a, g.b, p*(1-p))
		}
		largest := 0.0
		for i := range t.mean {
			step := 0.0
			for j, v := range grad {
				step += t.cov[i][j] * v
			}
			t.mean[i] += step
			largest = max(largest, math.Abs(step))
		}
		if largest < 1e-6 {
			return
		}
	}
}

// spread is the variance of the difference between two strengths.
func (t *taste) spread(i, j int) float64 { return t.cov[i][i] + t.cov[j][j] - 2*t.cov[i][j] }

// learn updates the covariance for one more game with the given information.
func (t *taste) learn(i, j int, info float64) {
	k := info / (1 + info*t.spread(i, j))
	d := make([]float64, len(t.cov))
	for x := range d {
		d[x] = t.cov[x][i] - t.cov[x][j]
	}
	for x := range d {
		for y := range d {
			t.cov[x][y] -= k * d[x] * d[y]
		}
	}
}

// worth is how much an answer would teach, with some preference for models the voter likes:
// which of two bad ones is worse helps nobody to choose.
func (t *taste) worth(a, b string) float64 {
	i, okA := t.at[a]
	j, okB := t.at[b]
	if !okA || !okB {
		return 0
	}
	p := chance(t.mean[i] - t.mean[j])
	return p * (1 - p) * t.spread(i, j) * (0.5 + chance(t.mean[i]) + chance(t.mean[j]))
}

// expect counts a pair as asked, so that the rest of the round asks something else.
func (t *taste) expect(a, b string) {
	i, okA := t.at[a]
	j, okB := t.at[b]
	if okA && okB && i != j {
		p := chance(t.mean[i] - t.mean[j])
		t.learn(i, j, p*(1-p))
	}
}
