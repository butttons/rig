package sim

import (
	"testing"

	"github.com/butttons/rig/packs"
)

func BenchmarkEngineClone(b *testing.B) {
	packList, _, err := packs.LoadAll("")
	if err != nil {
		b.Fatalf("LoadAll: %v", err)
	}
	eng, err := NewEngine(packList, nil)
	if err != nil {
		b.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cl, err := eng.Clone()
		if err != nil {
			b.Fatalf("Clone: %v", err)
		}
		_ = cl.Close()
	}
}

func BenchmarkEngineSnapshotRestore(b *testing.B) {
	packList, _, err := packs.LoadAll("")
	if err != nil {
		b.Fatalf("LoadAll: %v", err)
	}
	eng, err := NewEngine(packList, nil)
	if err != nil {
		b.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	snapID, err := eng.Snapshot()
	if err != nil {
		b.Fatalf("Snapshot: %v", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := eng.Restore(snapID); err != nil {
			b.Fatalf("Restore: %v", err)
		}
	}
}
