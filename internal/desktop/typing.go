package desktop

import (
	"math"
	"sync"
	"time"

	"github.com/eordano/recgo/internal/tab"
)

// typingIdle ends a burst: keys closer together than this are one stretch
// of typing, a longer pause starts the next.
const typingIdle = 1500 * time.Millisecond

// typingTracker turns key presses into typing events: one per burst, at
// the time of its first key, carrying how many keys and for how long. It is
// told that a key went down and never which, so the session holds no text;
// what was typed is in the screenshot taken when the burst ends. The window
// with focus names where the keys went, and a followed browser names the
// field (Page).
type typingTracker struct {
	rec  *tab.Recording
	idle time.Duration
	// window is the focused window's description, "" when unknown.
	window func() string
	// onEnd runs once per burst, after its last key, with the event to
	// attach a screenshot to.
	onEnd func(ev *tab.Event, seq int)

	mu     sync.Mutex
	cur    *tab.Event
	seq    int
	keys   int
	startT float64
	lastT  float64
	gen    int
	timer  *time.Timer
	// page is the latest field report, for a burst whose first key the
	// page saw before the tap did.
	page   tab.PageClick
	paged  bool
	closed bool
}

func newTypingTracker(rec *tab.Recording, window func() string, onEnd func(*tab.Event, int)) *typingTracker {
	return &typingTracker{rec: rec, idle: typingIdle, window: window, onEnd: onEnd}
}

func (t *typingTracker) applyPage(ev *tab.Event, pc tab.PageClick) {
	t.rec.Update(ev, func(e *tab.Event) {
		if e.Elem != nil || pc.Elem == nil {
			return
		}
		e.Elem, e.URL, e.TargetID = pc.Elem, pc.URL, pc.TargetID
	})
}

// Key is one typed key, now.
func (t *typingTracker) Key() {
	now := t.rec.Clock.Now()
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	var adopt *tab.PageClick
	if t.cur == nil {
		t.seq = t.rec.NextClickSeq()
		t.startT, t.keys = now, 0
		title := ""
		if t.window != nil {
			title = t.window()
		}
		t.cur = t.rec.Push(tab.Event{T: now, Kind: "typing", Seq: t.seq, Title: title})
		if t.paged && math.Abs(t.page.T-now) <= clickMatchWindowMs {
			pc := t.page
			adopt = &pc
		}
	}
	t.keys++
	t.lastT = now
	t.gen++
	gen, ev := t.gen, t.cur
	if t.timer != nil {
		t.timer.Stop()
	}
	t.timer = time.AfterFunc(t.idle, func() { t.end(gen) })
	t.mu.Unlock()
	if adopt != nil {
		t.applyPage(ev, *adopt)
	}
}

// Page is a followed tab saying which field keys are going to. The first
// field of a burst names it.
func (t *typingTracker) Page(pc tab.PageClick) {
	t.mu.Lock()
	t.page, t.paged = pc, true
	ev := t.cur
	t.mu.Unlock()
	if ev != nil {
		t.applyPage(ev, pc)
	}
}

func (t *typingTracker) end(gen int) {
	t.mu.Lock()
	if t.cur == nil || gen != t.gen {
		t.mu.Unlock()
		return
	}
	ev, seq, keys, dur := t.cur, t.seq, t.keys, t.lastT-t.startT
	t.cur = nil
	t.mu.Unlock()
	t.rec.Update(ev, func(e *tab.Event) { e.Keys, e.DurationMs = keys, dur })
	if t.onEnd != nil {
		t.onEnd(ev, seq)
	}
}

// Close ends the burst in progress, if any, and ignores later keys. Call it
// while screenshots can still be taken.
func (t *typingTracker) Close() {
	t.mu.Lock()
	t.closed = true
	if t.timer != nil {
		t.timer.Stop()
	}
	gen := t.gen
	t.mu.Unlock()
	t.end(gen)
}
