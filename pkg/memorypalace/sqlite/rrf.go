package sqlite

import (
	"math"
	"sort"

	"fritz/pkg/memorypalace"
)

const rrfConstant = 60.0

// normalizeBM25 converts SQLite FTS5 bm25() values (where more negative means
// a better match) into a strictly monotonic score in (0, 1) where higher is
// more relevant.
func normalizeBM25(rawBM25 float64) float64 {
	rel := -rawBM25
	return 0.5 + 0.5*(rel/(1.0+math.Abs(rel)))
}

// normalizeVectorDistance converts a non-negative vector distance (smaller is
// closer) into a score in (0, 1] where higher is more relevant.
func normalizeVectorDistance(distance float64) float64 {
	if distance < 0 {
		distance = 0
	}
	return 1.0 / (1.0 + distance)
}

func fuseHybrid(keywordHits, vectorHits []memorypalace.SearchHit, limit int) []memorypalace.SearchHit {
	type aggregate struct {
		hit   memorypalace.SearchHit
		score float64
	}
	combined := map[string]*aggregate{}
	merge := func(hits []memorypalace.SearchHit, isKeyword bool) {
		for idx, hit := range hits {
			agg, ok := combined[hit.Chunk.ID]
			if !ok {
				copyHit := hit
				agg = &aggregate{hit: copyHit}
				combined[hit.Chunk.ID] = agg
			}
			agg.score += 1.0 / (rrfConstant + float64(idx) + 1.0)
			if isKeyword {
				agg.hit.KeywordScore = hit.KeywordScore
			} else {
				agg.hit.VectorDistance = hit.VectorDistance
			}
		}
	}
	merge(keywordHits, true)
	merge(vectorHits, false)

	out := make([]memorypalace.SearchHit, 0, len(combined))
	for _, agg := range combined {
		agg.hit.Score = agg.score
		out = append(out, agg.hit)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score == out[j].Score {
			return out[i].Chunk.ID < out[j].Chunk.ID
		}
		return out[i].Score > out[j].Score
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
