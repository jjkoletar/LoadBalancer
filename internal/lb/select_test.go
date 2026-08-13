package lb

import (
	"math"
	"math/rand"
	"testing"
)

func TestWeightedOrderReturnsEveryCandidateOnce(t *testing.T) {
	g := Group{Label: "A", Backends: []Backend{
		{Name: "a1", Weight: 10},
		{Name: "a2", Weight: 5},
		{Name: "a3", Weight: 0}, // drained
	}}

	rnd := rand.New(rand.NewSource(1))
	for i := 0; i < 100; i++ {
		order := WeightedOrder(g, rnd)
		if len(order) != 2 {
			t.Fatalf("got %d candidates, want 2 (a3 is drained)", len(order))
		}
		if order[0].Name == order[1].Name {
			t.Fatalf("backend %s appears twice", order[0].Name)
		}
		for _, b := range order {
			if b.Name == "a3" {
				t.Fatal("drained backend was selected")
			}
		}
	}
}

// The first pick is the one that carries traffic, so its distribution is what
// has to match the configured weights.
func TestWeightedOrderMatchesWeights(t *testing.T) {
	g := Group{Label: "A", Backends: []Backend{
		{Name: "a1", Weight: 70},
		{Name: "a2", Weight: 20},
		{Name: "a3", Weight: 10},
	}}

	const runs = 200000
	rnd := rand.New(rand.NewSource(42))
	counts := map[string]int{}
	for i := 0; i < runs; i++ {
		counts[WeightedOrder(g, rnd)[0].Name]++
	}

	for _, b := range g.Backends {
		want := float64(b.Weight) / 100
		got := float64(counts[b.Name]) / runs
		if math.Abs(got-want) > 0.01 {
			t.Errorf("%s got %.3f of traffic, want %.3f", b.Name, got, want)
		}
	}
}

func TestWeightedOrderEmptyGroup(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	if got := WeightedOrder(Group{Label: "B"}, rnd); len(got) != 0 {
		t.Errorf("got %+v, want no candidates", got)
	}
}
