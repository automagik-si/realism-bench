package server

import "math"

// taste is what a voter's answers say about how much they like each base model: Bradley-Terry
// strengths with a standard normal prior, and their covariance. It only decides which pairs are
// worth asking next; the visitor's own profile is computed in the browser (web/src/taste.ts).
type taste struct {
	at    map[string]int
	games map[[2]int]result
	mean  []float64
	cov   [][]float64
}

// result adds up the answers about two models. An "about the same" is half a win for the first.
type result struct{ won, n float64 }

func newTaste(models map[string]bool) *taste {
	t := &taste{at: map[string]int{}, games: map[[2]int]result{}}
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
		if i > j {
			i, j, won = j, i, 1-won
		}
		r := t.games[[2]int{i, j}]
		t.games[[2]int{i, j}] = result{r.won + won, r.n + 1}
	}
}

func chance(d float64) float64 { return 1 / (1 + math.Exp(-d)) }

// fit finds the most likely strengths with Newton's method. The work depends on the number of
// models and not on the number of answers.
func (t *taste) fit() {
	n := len(t.mean)
	for range 25 {
		grad, info := make([]float64, n), make([][]float64, n)
		for i, m := range t.mean {
			grad[i], info[i] = -m, make([]float64, n)
			info[i][i] = 1 // the prior
		}
		for g, r := range t.games {
			a, b := g[0], g[1]
			p := chance(t.mean[a] - t.mean[b])
			grad[a] += r.won - r.n*p
			grad[b] -= r.won - r.n*p
			v := r.n * p * (1 - p)
			info[a][a] += v
			info[b][b] += v
			info[a][b] -= v
			info[b][a] -= v
		}
		invert(info)
		t.cov = info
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

// invert replaces a symmetric positive definite matrix by its inverse.
func invert(m [][]float64) {
	for k := range m {
		pivot := m[k][k]
		m[k][k] = 1
		for j := range m {
			m[k][j] /= pivot
		}
		for i := range m {
			if i == k {
				continue
			}
			f := m[i][k]
			m[i][k] = 0
			for j := range m {
				m[i][j] -= f * m[k][j]
			}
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
