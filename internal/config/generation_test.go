// file: internal/config/generation_test.go
// guid: d858cf4c-5ceb-4497-892a-3cefc92f03c9

package config

import "testing"

// Generation is the publication counter the package's tests read: it moves on
// every Mutate, and a reader that sees the new value then sees the write.
func Generation() uint64 { return generation.Load() }

// TestGenerationMovesOnMutate holds that contract.
func TestGenerationMovesOnMutate(t *testing.T) {
	prev := Snapshot()
	t.Cleanup(func() { Mutate(func(c *Config) { *c = prev }) })

	before := Generation()
	if Generation() != before {
		t.Fatal("Generation moved without a Mutate")
	}
	Mutate(func(c *Config) { c.FilenameParseModel = "generation-test-model" })
	after := Generation()
	if after == before {
		t.Fatal("Generation did not move on Mutate")
	}
	if got := Snapshot().FilenameParseModel; got != "generation-test-model" {
		t.Errorf("Snapshot after the generation moved = %q, want the write", got)
	}

	func() {
		defer func() { _ = recover() }()
		Mutate(func(c *Config) { panic("fn failed after changing nothing") })
	}()
	if Generation() == after {
		t.Error("Generation did not move when fn panicked; fn may have written before it did")
	}
}
