package lb

import "math/rand"

// WeightedOrder returns the backends of a group ordered for use: the first
// element is the backend to send to, and the rest are the retry order within
// the same group. Drained backends (weight 0) are excluded.
//
// Selection is a weighted shuffle — each position is drawn from the remaining
// backends with probability proportional to weight. Over many requests this
// produces the same traffic split as a round robin cursor, without the shared
// state a true cursor would need: each request runs in its own Compute
// instance with no memory of the previous one, so a real cursor would mean a
// KV Store read plus write on every request. If strict per-request rotation
// ever becomes a requirement, that is where it would go.
func WeightedOrder(g Group, rnd *rand.Rand) []Backend {
	pool := g.Candidates()
	out := make([]Backend, 0, len(pool))

	for len(pool) > 0 {
		total := 0
		for _, b := range pool {
			total += b.Weight
		}

		idx := 0
		if total > 0 {
			r, acc := rnd.Intn(total), 0
			for i, b := range pool {
				acc += b.Weight
				if r < acc {
					idx = i
					break
				}
			}
		}

		out = append(out, pool[idx])
		pool = append(pool[:idx], pool[idx+1:]...)
	}

	return out
}
