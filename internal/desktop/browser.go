package desktop

import (
	"fmt"
	"math"
	"sync"

	"github.com/eordano/recgo/internal/tab"
)

// clickMatchWindowMs is how far apart the desktop tap and the page may
// place one press and still be the same click. The page stamps pointerdown
// on its own clock (calibrated to a few ms); the tap stamps when the
// compositor answered, tens of ms later on KDE.
const clickMatchWindowMs = 400

// clickMatchKeepMs bounds the unmatched backlog. The page reports on
// release, so a press held for a while still finds its desktop click.
const clickMatchKeepMs = 30000

type deskClick struct {
	t  float64
	ev *tab.Event
}

// clickMatcher pairs each desktop click with the page click of the same
// press, whichever side arrives first, and writes what the page knew (the
// element, the URL, the tab) into the desktop event. The position and the
// screenshots stay the desktop's. A page click with no desktop click (Enter
// on a button) and a desktop click outside any page are left alone.
type clickMatcher struct {
	rec *tab.Recording

	mu   sync.Mutex
	desk []deskClick
	page []tab.PageClick
}

func (m *clickMatcher) apply(ev *tab.Event, pc tab.PageClick) {
	m.rec.Update(ev, func(e *tab.Event) {
		if pc.Elem != nil {
			e.Elem = pc.Elem
		}
		e.URL, e.Title, e.TargetID = pc.URL, pc.Title, pc.TargetID
	})
}

// Desktop offers a desktop click pushed at t.
func (m *clickMatcher) Desktop(ev *tab.Event, t float64) {
	m.mu.Lock()
	best := -1
	for i, pc := range m.page {
		if d := math.Abs(pc.T - t); d <= clickMatchWindowMs &&
			(best < 0 || d < math.Abs(m.page[best].T-t)) {
			best = i
		}
	}
	if best < 0 {
		m.desk = append(pruneDesk(m.desk, t), deskClick{t, ev})
		m.mu.Unlock()
		return
	}
	pc := m.page[best]
	m.page = append(m.page[:best], m.page[best+1:]...)
	m.mu.Unlock()
	m.apply(ev, pc)
}

// Page offers a click a followed tab reported.
func (m *clickMatcher) Page(pc tab.PageClick) {
	m.mu.Lock()
	best := -1
	for i, dc := range m.desk {
		if d := math.Abs(dc.t - pc.T); d <= clickMatchWindowMs &&
			(best < 0 || d < math.Abs(m.desk[best].t-pc.T)) {
			best = i
		}
	}
	if best < 0 {
		m.page = append(prunePage(m.page, pc.T), pc)
		m.mu.Unlock()
		return
	}
	ev := m.desk[best].ev
	m.desk = append(m.desk[:best], m.desk[best+1:]...)
	m.mu.Unlock()
	m.apply(ev, pc)
}

func pruneDesk(in []deskClick, now float64) []deskClick {
	out := in[:0]
	for _, c := range in {
		if now-c.t <= clickMatchKeepMs {
			out = append(out, c)
		}
	}
	return out
}

func prunePage(in []tab.PageClick, now float64) []tab.PageClick {
	out := in[:0]
	for _, c := range in {
		if now-c.T <= clickMatchKeepMs {
			out = append(out, c)
		}
	}
	return out
}

// browserInfo is the optional Chromium side of a desktop recording: when a
// browser answers the DevTools protocol on port, its tabs are followed as
// companions (tab.Recorder.SetCompanion), so a click in a page names the
// element under it and the tabs used during the recording add their
// navigation, console and network-error lines. Nothing answering is not an
// error: the recording is then what it was without this.
type browserInfo struct {
	matcher  *clickMatcher
	follower *tab.Follower

	mu      sync.Mutex
	stopped bool
}

// startBrowserInfo returns nil when port is 0 or no browser answers there.
// Tabs are attached in the background, so a browser with many tabs does
// not hold up the start of the recording.
func startBrowserInfo(port int, rec *tab.Recording, onTyping func(tab.PageClick),
	logf func(format string, args ...any)) *browserInfo {
	if port <= 0 {
		return nil
	}
	if _, err := tab.ListTargets(port); err != nil {
		return nil
	}
	b := &browserInfo{matcher: &clickMatcher{rec: rec}, follower: tab.NewFollower(port, rec)}
	b.follower.Companion = true
	b.follower.OnPageClick = b.matcher.Page
	b.follower.OnPageTyping = onTyping
	go func() {
		if err := b.follower.Start(); err != nil {
			logf("browser info disabled: %v", err)
			return
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.stopped {
			return
		}
		line := fmt.Sprintf("Browser on 127.0.0.1:%d followed over the DevTools protocol: a click in "+
			"one of its pages names the element under it, typing names the field, and the tabs focused or clicked during "+
			"the recording add their navigation, console and network-error lines", port)
		logf("%s (--browser-port=0 to disable)", line)
		rec.Push(tab.Event{T: rec.Clock.Now(), Kind: "note", Text: line})
	}()
	return b
}

// Click offers a desktop click event for pairing with a page click.
func (b *browserInfo) Click(ev *tab.Event, t float64) {
	if b != nil {
		b.matcher.Desktop(ev, t)
	}
}

// Stop detaches from every tab. Call it before the event snapshot.
func (b *browserInfo) Stop() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.stopped = true
	b.mu.Unlock()
	b.follower.Stop()
}
