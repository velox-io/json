package main

import (
	"math/rand/v2"
	"testing"
)

// Every workload must hold its own expectations before a soak relies on them.
func TestWorkloads(t *testing.T) {
	for _, w := range workloads {
		t.Run(w.name, func(t *testing.T) {
			for seed := range uint64(300) {
				check, err := w.run(rand.New(rand.NewPCG(seed, 0)))
				if err != nil {
					t.Fatalf("seed %d: %v", seed, err)
				}
				if check != nil && !check() {
					t.Fatalf("seed %d: result differs", seed)
				}
			}
		})
	}
}
