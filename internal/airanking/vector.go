// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking // import "miniflux.app/v2/internal/airanking"

import (
	"encoding/binary"
	"errors"
	"math"
	"time"
)

// StoredEmbeddingDims is the stored vector length. Qwen3-Embedding supports
// truncated (Matryoshka) dimensions; 512 keeps storage and scans small.
const StoredEmbeddingDims = 512

// PrepareEmbedding truncates a vector to dims and L2-normalizes it.
func PrepareEmbedding(vector []float32, dims int) ([]float32, error) {
	if len(vector) == 0 {
		return nil, errors.New("airanking: empty embedding")
	}
	if dims > 0 && len(vector) > dims {
		vector = vector[:dims]
	}
	result := append([]float32(nil), vector...)
	norm := 0.0
	for _, value := range result {
		norm += float64(value) * float64(value)
	}
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		return nil, errors.New("airanking: invalid embedding norm")
	}
	scale := float32(1 / math.Sqrt(norm))
	for i := range result {
		result[i] *= scale
	}
	return result, nil
}

// EncodeEmbedding serializes a vector as little-endian float32.
func EncodeEmbedding(vector []float32) []byte {
	buffer := make([]byte, 4*len(vector))
	for i, value := range vector {
		binary.LittleEndian.PutUint32(buffer[4*i:], math.Float32bits(value))
	}
	return buffer
}

// DecodeEmbedding parses a little-endian float32 vector.
func DecodeEmbedding(buffer []byte) ([]float32, error) {
	if len(buffer)%4 != 0 {
		return nil, errors.New("airanking: invalid embedding length")
	}
	vector := make([]float32, len(buffer)/4)
	for i := range vector {
		vector[i] = math.Float32frombits(binary.LittleEndian.Uint32(buffer[4*i:]))
	}
	return vector, nil
}

// Similarity is the cosine similarity of two normalized vectors.
func Similarity(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	sum := 0.0
	for i := range a {
		sum += float64(a[i]) * float64(b[i])
	}
	return sum
}

// LabeledNeighbor is a labeled article available for retrieval.
type LabeledNeighbor struct {
	EntryID    int64
	Title      string
	Vector     []float32
	Y          float64
	Reason     string
	Similarity float64
	Weight     float64
	Explicit   bool
}

// Retrieval limits.
const (
	neighborCount         = 10
	neighborMinSimilarity = 0.5
	promptExampleCount    = 8
)

// FindNeighbors retains only the best votes and the best explicit examples.
// A large page of weak reads must never crowd out all explicit judgments.
func FindNeighbors(entryID int64, vector []float32, labeled []LabeledNeighbor) (NeighborStats, []LabeledNeighbor) {
	var votes [neighborCount]LabeledNeighbor
	var examples [promptExampleCount]LabeledNeighbor
	nv, ne := 0, 0
	for _, n := range labeled {
		if n.EntryID == entryID || n.Weight <= 0 {
			continue
		}
		n.Similarity = Similarity(vector, n.Vector)
		if n.Similarity < neighborMinSimilarity {
			continue
		}
		// A complaint about quality or advertising is not a topic veto.
		if n.Reason != ReasonLowQuality && n.Reason != ReasonPromotional {
			nv = insertNeighbor(votes[:], nv, n)
		}
		if n.Explicit {
			ne = insertNeighbor(examples[:], ne, n)
		}
	}
	var stats NeighborStats
	for _, n := range votes[:nv] {
		w := n.Weight * n.Similarity
		stats.WeightedTotal += w
		stats.WeightedRejects += w * n.Y
		if n.Y == 1 {
			stats.MaxRejectSimilarity = max(stats.MaxRejectSimilarity, neighborMinSimilarity+n.Weight*(n.Similarity-neighborMinSimilarity))
		}
	}
	if ne == 0 {
		return stats, nil
	}
	return stats, examples[:ne]
}

// Lists are small and fixed-size. Avoid allocating and sorting all candidates.
func insertNeighbor(best []LabeledNeighbor, count int, n LabeledNeighbor) int {
	score := n.Similarity * n.Weight
	i := count
	for i > 0 && score > best[i-1].Similarity*best[i-1].Weight {
		i--
	}
	if i < len(best) {
		copy(best[i+1:], best[i:count])
		best[i] = n
	}
	return min(count+1, len(best))
}

// ClusterCandidate is a recent article that a new article may join.
type ClusterCandidate struct {
	WatchMatch  bool
	EntryID     int64
	ClusterID   int64
	Vector      []float32
	PublishedAt time.Time
}

// FindCluster returns the most similar candidate above the threshold.
// Candidates in excluded clusters (ones the user split the article out of)
// are skipped.
func FindCluster(vector []float32, candidates []ClusterCandidate, threshold float64, excludedClusters map[int64]bool) (ClusterCandidate, float64, bool) {
	var best ClusterCandidate
	bestSimilarity := -1.0
	for _, candidate := range candidates {
		if candidate.ClusterID != 0 && excludedClusters[candidate.ClusterID] {
			continue
		}
		similarity := Similarity(vector, candidate.Vector)
		if similarity >= threshold && similarity > bestSimilarity {
			best, bestSimilarity = candidate, similarity
		}
	}
	return best, bestSimilarity, bestSimilarity >= threshold
}

// RepresentativeCandidate is a cluster member considered as representative.
type RepresentativeCandidate struct {
	EntryID     int64
	InfoDensity int
	Originality int
	PublishedAt time.Time
}

// ChooseRepresentative picks the member with the most information; ties go
// to the earliest article, which is usually the original report.
func ChooseRepresentative(members []RepresentativeCandidate) int64 {
	if len(members) == 0 {
		return 0
	}
	best := members[0]
	for _, member := range members[1:] {
		score, bestScore := member.InfoDensity+member.Originality, best.InfoDensity+best.Originality
		if score > bestScore || (score == bestScore && member.PublishedAt.Before(best.PublishedAt)) {
			best = member
		}
	}
	return best.EntryID
}
