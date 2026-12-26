package cdp

import (
	"encoding/json"
	"testing"
	"time"
)

func TestScreencastZeroOverheadAndDedup(t *testing.T) {
	p := &Page{
		loadCh: make(chan struct{}, 1),
		domCh:  make(chan struct{}, 1),
	}

	// When recording is disabled, screencastFrame events are ignored completely.
	params, _ := json.Marshal(map[string]any{
		"data":      "AQID",
		"sessionId": 1,
		"metadata":  map[string]any{"timestamp": 100.5},
	})
	p.handleEvent("Page.screencastFrame", params)
	if len(p.recordFrames) != 0 {
		t.Fatalf("expected 0 frames when recording is disabled, got %d", len(p.recordFrames))
	}

	// Deduplication and frame cap when appending directly.
	p.maxRecordFrames = 3
	t0 := time.Unix(100, 0)
	p.appendRecordFrame([]byte{1, 2, 3}, t0)
	p.appendRecordFrame([]byte{1, 2, 3}, t0.Add(10*time.Millisecond)) // duplicate
	p.appendRecordFrame([]byte{4, 5, 6}, t0.Add(20*time.Millisecond))
	p.appendRecordFrame([]byte{7, 8, 9}, t0.Add(30*time.Millisecond))
	p.appendRecordFrame([]byte{10, 11}, t0.Add(40*time.Millisecond)) // exceeds cap

	if len(p.recordFrames) != 3 {
		t.Fatalf("expected 3 deduplicated capped frames, got %d", len(p.recordFrames))
	}
}
