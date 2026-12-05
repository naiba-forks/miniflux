// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package airanking // import "miniflux.app/v2/internal/airanking"

import (
	"encoding/binary"
	"errors"
	"math"
	"sort"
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
}

// Retrieval limits.
const (
	neighborCount         = 10
	neighborMinSimilarity = 0.5
	promptExampleCount    = 8
)

// FindNeighbors returns neighbor statistics and the most similar labeled
// articles (for prompt examples), excluding the article itself.
func FindNeighbors(entryID int64, vector []float32, labeled []LabeledNeighbor) (NeighborStats, []LabeledNeighbor) {
	candidates := make([]LabeledNeighbor, 0, len(labeled))
	for _, neighbor := range labeled {
		if neighbor.EntryID == entryID {
			continue
		}
		similarity := Similarity(vector, neighbor.Vector)
		if similarity < neighborMinSimilarity {
			continue
		}
		neighbor.Similarity = similarity
		candidates = append(candidates, neighbor)
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].Similarity > candidates[j].Similarity })
	if len(candidates) > neighborCount {
		candidates = candidates[:neighborCount]
	}

	var stats NeighborStats
	for _, neighbor := range candidates {
		stats.WeightedTotal += neighbor.Similarity
		stats.WeightedRejects += neighbor.Similarity * neighbor.Y
		if neighbor.Y >= 1 && neighbor.Similarity > stats.MaxRejectSimilarity {
			stats.MaxRejectSimilarity = neighbor.Similarity
		}
	}
	examples := candidates
	if len(examples) > promptExampleCount {
		examples = examples[:promptExampleCount]
	}
	return stats, examples
}

// ClusterCandidate is a recent article that a new article may join.
type ClusterCandidate struct {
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
