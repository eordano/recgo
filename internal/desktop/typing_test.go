package desktop

import (
	"sync"
	"testing"
	"time"

	"github.com/eordano/recgo/internal/tab"
)

func typingEvents(rec *tab.Recording) []tab.Event {
	var out []tab.Event
	for _, e := range rec.Snapshot() {
		if e.Kind == "typing" {
			out = append(out, e)
		}
	}
	return out
}

// Keys close together are one event; a pause starts the next. The event
// counts keys and names the window, and holds nothing else.
func TestTypingTrackerGroupsBursts(t *testing.T) {
	rec := tab.NewRecording(tab.NewClock(), t.TempDir())
	var mu sync.Mutex
	var ended []int
	tr := newTypingTracker(rec, func() string { return "Konsole" }, func(_ *tab.Event, seq int) {
		mu.Lock()
		ended = append(ended, seq)
		mu.Unlock()
	})
	tr.idle = 60 * time.Millisecond

	for i := 0; i < 5; i++ {
		tr.Key()
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	tr.Key()
	tr.Key()
	tr.Close()
	tr.Key()

	got := typingEvents(rec)
	if len(got) != 2 {
		t.Fatalf("recorded %d typing events, want 2: %+v", len(got), got)
	}
	if got[0].Keys != 5 || got[1].Keys != 2 {
		t.Errorf("key counts = %d, %d; want 5, 2", got[0].Keys, got[1].Keys)
	}
	if got[0].Title != "Konsole" || got[0].Text != "" {
		t.Errorf("first burst = %+v", got[0])
	}
	if got[0].DurationMs < 15 || got[0].DurationMs > 140 {
		t.Errorf("first burst lasted %.0fms, want about 20", got[0].DurationMs)
	}
	if got[0].Seq == got[1].Seq || got[0].Seq == 0 {
		t.Errorf("bursts share or lack a seq: %d, %d", got[0].Seq, got[1].Seq)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ended) != 2 {
		t.Errorf("onEnd ran %d time(s), want once per burst", len(ended))
	}
}

// A followed browser names the field, whether its report comes during the
// burst or just before the tap saw the first key; the first field wins.
func TestTypingTrackerTakesTheFieldFromThePage(t *testing.T) {
	clock := tab.NewClock()
	rec := tab.NewRecording(clock, t.TempDir())
	tr := newTypingTracker(rec, nil, nil)
	field := func(sel string) tab.PageClick {
		return tab.PageClick{T: clock.Now(), URL: "https://app.example/", TargetID: "TAB1",
			Elem: &tab.Element{Selector: sel, Tag: "input"}}
	}

	tr.Page(field("#early"))
	tr.Key()
	tr.Page(field("#later"))
	tr.Close()
	got := typingEvents(rec)
	if len(got) != 1 || got[0].Elem == nil || got[0].Elem.Selector != "#early" {
		t.Fatalf("burst field = %+v", got)
	}
	if got[0].URL != "https://app.example/" || got[0].TargetID != "TAB1" {
		t.Errorf("burst lacks the page: %+v", got[0])
	}

	rec2 := tab.NewRecording(clock, t.TempDir())
	tr2 := newTypingTracker(rec2, nil, nil)
	stale := field("#stale")
	stale.T -= 5000
	tr2.Page(stale)
	tr2.Key()
	tr2.Close()
	if got := typingEvents(rec2); len(got) != 1 || got[0].Elem != nil {
		t.Errorf("a field report from 5s earlier named the burst: %+v", got)
	}
}
