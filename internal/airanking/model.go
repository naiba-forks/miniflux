// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking // import "miniflux.app/v2/internal/airanking"

import (
	"errors"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"sort"
)

// Model is a Bayesian logistic regression whose weight posterior is
// approximated by an independent Gaussian per feature (mean, precision).
type Model struct {
	PreAnalysis          *Model    `json:"pre_analysis,omitempty"`
	Version              int64     `json:"-"`
	FeatureSchemaVersion int       `json:"feature_schema_version"`
	Names                []string  `json:"names"`
	Mean                 []float64 `json:"mean"`
	Precision            []float64 `json:"precision"`
}

// Sample is one labeled training example.
type Sample struct {
	preAnalysis []float64
	X           []float64
	Y           float64
	Weight      float64
}

// Contribution is the share of one feature in the logit, used to explain
// why an article was folded.
type Contribution struct {
	Feature string  `json:"feature"`
	Value   float64 `json:"value"`
}

// NewColdStartModel returns the prior model used before any feedback.
func NewColdStartModel() *Model {
	m := &Model{
		FeatureSchemaVersion: FeatureSchemaVersion,
		Names:                append([]string(nil), FeatureNames...),
		Mean:                 make([]float64, len(FeatureNames)),
		Precision:            make([]float64, len(FeatureNames)),
	}
	for i, name := range FeatureNames {
		m.Mean[i] = coldStartMeans[name]
		m.Precision[i] = coldStartPrecision
		// Votes are self-selected. A run of dislikes provides little evidence
		// about the base rate or the value of an entire article format.
		if name == "bias" {
			m.Precision[i] = 16
		} else if m.Mean[i] == 0 {
			m.Precision[i] = 4
		}
	}
	return m
}

// AlignToCurrentSchema remaps a stored model onto FeatureNames by name.
// Unknown or new features fall back to the cold start prior.
func (m *Model) AlignToCurrentSchema() *Model {
	prior := NewColdStartModel()
	if m.PreAnalysis != nil && m.PreAnalysis.FeatureSchemaVersion == FeatureSchemaVersion {
		prior.PreAnalysis = m.PreAnalysis.AlignToCurrentSchema()
	}
	if len(m.Names) != len(m.Mean) || len(m.Names) != len(m.Precision) {
		prior.Version = m.Version
		return prior
	}
	index := make(map[string]int, len(m.Names))
	for i, name := range m.Names {
		index[name] = i
	}
	for i, name := range FeatureNames {
		if j, ok := index[name]; ok && m.Precision[j] > 0 {
			prior.Mean[i] = m.Mean[j]
			prior.Precision[i] = m.Precision[j]
		}
	}
	prior.Version = m.Version
	return prior
}

func dot(a, b []float64) float64 {
	sum := 0.0
	for i := range a {
		sum += a[i] * b[i]
	}
	return sum
}

// Predict returns P(reject) at the posterior mean.
func (m *Model) Predict(x []float64) float64 {
	return sigmoid(dot(m.Mean, x))
}

// PredictSampled draws one weight vector from the posterior (Thompson
// sampling) and returns P(reject) under it. The seed makes the draw
// reproducible for the same article and model version.
func (m *Model) PredictSampled(x []float64, seed uint64) float64 {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	z := 0.0
	for i := range m.Mean {
		w := m.Mean[i] + rng.NormFloat64()/math.Sqrt(m.Precision[i])
		z += constrainedWeight(m.Names[i], w) * x[i]
	}
	return sigmoid(z)
}

// FitRanking always starts at the prior. A changed judgment must replace
// its old contribution, including its effect on other articles' features.
func FitRanking(samples []Sample) (*Model, error) {
	fitted, err := Fit(NewColdStartModel(), samples)
	if err != nil {
		return nil, err
	}
	if len(samples) == 0 {
		return fitted, nil
	}
	before := make([]Sample, len(samples))
	for i, sample := range samples {
		before[i] = sample
		before[i].X = sample.preAnalysis
		if before[i].X == nil {
			before[i].X = PreAnalysisFeatures(sample.X)
		}
	}
	fitted.PreAnalysis, err = Fit(NewColdStartModel(), before)
	return fitted, err
}

// With sparse, one-sided feedback the model learned to reward low
// originality. A directional feature may lose influence but never reverse.
func constrainedWeight(name string, value float64) float64 {
	switch name {
	case "info_density", "originality", "writing_quality":
		return min(0, value)
	case "llm_reject", "promotional", "type_promotion", "clickbait", "neighbor_reject", "max_reject_similarity", "feed_reject", "topic_reject", "duplicate_member":
		return max(0, value)
	default:
		return value
	}
}

// Fit computes the MAP weights from the prior and all samples with Newton's
// method on the full Hessian, then sets the precision to the Hessian
// diagonal (Laplace approximation). The prior model is not modified.
func Fit(prior *Model, samples []Sample) (*Model, error) {
	n := len(prior.Mean)
	w := append([]float64(nil), prior.Mean...)
	hessian := make([][]float64, n)
	for i := range hessian {
		hessian[i] = make([]float64, n)
	}
	gradient := make([]float64, n)

	const maxIterations = 50
	for iteration := 0; iteration < maxIterations; iteration++ {
		for i := 0; i < n; i++ {
			gradient[i] = prior.Precision[i] * (w[i] - prior.Mean[i])
			for j := 0; j < n; j++ {
				hessian[i][j] = 0
			}
			hessian[i][i] = prior.Precision[i]
		}
		for _, sample := range samples {
			if sample.Weight <= 0 {
				continue
			}
			p := sigmoid(dot(w, sample.X))
			curvature := sample.Weight * p * (1 - p)
			residual := sample.Weight * (p - sample.Y)
			for i, xi := range sample.X {
				if xi == 0 {
					continue
				}
				gradient[i] += residual * xi
				for j, xj := range sample.X {
					if xj != 0 {
						hessian[i][j] += curvature * xi * xj
					}
				}
			}
		}
		// Hold active bounds fixed while solving for the free coordinates.
		for i, name := range prior.Names {
			if w[i] == 0 && constrainedWeight(name, -gradient[i]) == 0 && gradient[i] != 0 {
				for j := range w {
					hessian[i][j], hessian[j][i] = 0, 0
				}
				hessian[i][i], gradient[i] = 1, 0
			}
		}
		step, err := solveLinearSystem(hessian, gradient)
		if err != nil {
			return nil, err
		}
		// Newton steps on the logistic loss can overshoot when the start is
		// far from the optimum (saturated predictions have ~0 curvature), so
		// backtrack until the negative log posterior decreases.
		current := negativeLogPosterior(prior, samples, w)
		candidate := make([]float64, n)
		scale := 1.0
		for attempt := 0; attempt < 30; attempt++ {
			for i := range w {
				candidate[i] = constrainedWeight(prior.Names[i], w[i]-scale*step[i])
			}
			if negativeLogPosterior(prior, samples, candidate) <= current+1e-12 {
				break
			}
			scale /= 2
		}
		maxStep := 0.0
		for i := range w {
			maxStep = math.Max(maxStep, math.Abs(w[i]-candidate[i]))
			w[i] = candidate[i]
		}
		if maxStep < 1e-7 {
			break
		}
	}

	precision := make([]float64, n)
	for i := 0; i < n; i++ {
		precision[i] = prior.Precision[i]
	}
	for _, sample := range samples {
		if sample.Weight <= 0 {
			continue
		}
		p := sigmoid(dot(w, sample.X))
		curvature := sample.Weight * p * (1 - p)
		for i, xi := range sample.X {
			precision[i] += curvature * xi * xi
		}
	}

	return &Model{
		FeatureSchemaVersion: FeatureSchemaVersion,
		Names:                append([]string(nil), FeatureNames...),
		Mean:                 w,
		Precision:            precision,
	}, nil
}

func negativeLogPosterior(prior *Model, samples []Sample, w []float64) float64 {
	value := 0.0
	for i := range w {
		delta := w[i] - prior.Mean[i]
		value += 0.5 * prior.Precision[i] * delta * delta
	}
	for _, sample := range samples {
		if sample.Weight <= 0 {
			continue
		}
		z := dot(w, sample.X)
		// log(1+exp(z)) - y*z, computed without overflow.
		value += sample.Weight * (math.Max(z, 0) + math.Log1p(math.Exp(-math.Abs(z))) - sample.Y*z)
	}
	return value
}

// solveLinearSystem solves A x = b with Gaussian elimination and partial
// pivoting. A is positive definite here (prior precision on the diagonal),
// so a singular matrix means invalid input.
func solveLinearSystem(a [][]float64, b []float64) ([]float64, error) {
	n := len(b)
	m := make([][]float64, n)
	for i := range a {
		m[i] = make([]float64, n+1)
		copy(m[i], a[i])
		m[i][n] = b[i]
	}
	for col := 0; col < n; col++ {
		pivot := col
		for row := col + 1; row < n; row++ {
			if math.Abs(m[row][col]) > math.Abs(m[pivot][col]) {
				pivot = row
			}
		}
		if math.Abs(m[pivot][col]) < 1e-12 {
			return nil, errors.New("airanking: singular Hessian")
		}
		m[col], m[pivot] = m[pivot], m[col]
		for row := col + 1; row < n; row++ {
			factor := m[row][col] / m[col][col]
			for k := col; k <= n; k++ {
				m[row][k] -= factor * m[col][k]
			}
		}
	}
	x := make([]float64, n)
	for row := n - 1; row >= 0; row-- {
		sum := m[row][n]
		for k := row + 1; k < n; k++ {
			sum -= m[row][k] * x[k]
		}
		x[row] = sum / m[row][row]
	}
	return x, nil
}

// Contributions returns w_i * x_i for every non-bias feature, sorted by
// absolute value, largest first.
func (m *Model) Contributions(x []float64) []Contribution {
	result := make([]Contribution, 0, len(x))
	for i, name := range m.Names {
		if name == "bias" || x[i] == 0 {
			continue
		}
		value := m.Mean[i] * x[i]
		if math.Abs(value) < 0.05 {
			continue
		}
		result = append(result, Contribution{Feature: name, Value: math.Round(value*100) / 100})
	}
	sort.SliceStable(result, func(i, j int) bool {
		return math.Abs(result[i].Value) > math.Abs(result[j].Value)
	})
	return result
}

// ExplorationSeed derives the Thompson sampling seed of an article for a
// model version, so the same article keeps the same draw.
func ExplorationSeed(entryID, modelVersion int64) uint64 {
	h := fnv.New64a()
	var buffer [16]byte
	for i := 0; i < 8; i++ {
		buffer[i] = byte(entryID >> (8 * i))
		buffer[8+i] = byte(modelVersion >> (8 * i))
	}
	h.Write(buffer[:])
	return h.Sum64()
}
