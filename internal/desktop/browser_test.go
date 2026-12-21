package desktop

import (
	"testing"

	"github.com/eordano/recgo/internal/tab"
)

func pageClick(t float64, sel string) tab.PageClick {
	return tab.PageClick{T: t, URL: "https://app.example/", Title: "App", TargetID: "TAB1",
		Elem: &tab.Element{Selector: sel, Tag: "button"}}
}

func selectorOf(e *tab.Event) string {
	if e.Elem == nil {
		return ""
	}
	return e.Elem.Selector
}

// The tap and the page report one press in either order.
func TestClickMatcherPairsEitherOrder(t *testing.T) {
	rec := tab.NewRecording(tab.NewClock(), t.TempDir())
	m := &clickMatcher{rec: rec}

	first := rec.Push(tab.Event{T: 1000, Kind: "click", Seq: 1, X: 812, Y: 340})
	m.Desktop(first, 1000)
	m.Page(pageClick(980, "#save"))
	if selectorOf(first) != "#save" || first.URL != "https://app.example/" || first.TargetID != "TAB1" {
		t.Errorf("desktop-first click = %+v", first)
	}
	if first.X != 812 || first.Y != 340 {
		t.Errorf("position became %v,%v; it must stay the desktop's", first.X, first.Y)
	}

	m.Page(pageClick(5000, "#next"))
	second := rec.Push(tab.Event{T: 5040, Kind: "click", Seq: 2})
	m.Desktop(second, 5040)
	if selectorOf(second) != "#next" {
		t.Errorf("page-first click = %+v", second)
	}
}

// A click outside the browser, and a page click with no press behind it
// (Enter on a button), pair with nothing.
func TestClickMatcherLeavesUnrelatedClicksAlone(t *testing.T) {
	rec := tab.NewRecording(tab.NewClock(), t.TempDir())
	m := &clickMatcher{rec: rec}

	m.Page(pageClick(1000, "#keyboard"))
	far := rec.Push(tab.Event{T: 3000, Kind: "click", Seq: 1})
	m.Desktop(far, 3000)
	if far.Elem != nil || far.URL != "" {
		t.Errorf("a click 2s after a page click took its element: %+v", far)
	}
}

// A double-click: two presses 150ms apart, each gets its own page click,
// and none is used twice.
func TestClickMatcherTakesTheNearestOnce(t *testing.T) {
	rec := tab.NewRecording(tab.NewClock(), t.TempDir())
	m := &clickMatcher{rec: rec}

	a := rec.Push(tab.Event{T: 1010, Kind: "click", Seq: 1})
	b := rec.Push(tab.Event{T: 1160, Kind: "click", Seq: 2})
	m.Desktop(a, 1010)
	m.Desktop(b, 1160)
	m.Page(pageClick(1150, "#second"))
	m.Page(pageClick(1000, "#first"))
	if selectorOf(a) != "#first" || selectorOf(b) != "#second" {
		t.Errorf("double-click paired as %q, %q", selectorOf(a), selectorOf(b))
	}
	c := rec.Push(tab.Event{T: 1200, Kind: "click", Seq: 3})
	m.Desktop(c, 1200)
	if c.Elem != nil {
		t.Errorf("a third click reused a consumed page click: %+v", c.Elem)
	}
}

// No browser on the port is not an error, and a nil browserInfo is inert.
func TestBrowserInfoAbsentIsInert(t *testing.T) {
	rec := tab.NewRecording(tab.NewClock(), t.TempDir())
	logf := func(string, ...any) {}
	if b := startBrowserInfo(0, rec, nil, logf); b != nil {
		t.Error("port 0 must disable browser info")
	}
	b := startBrowserInfo(1, rec, nil, logf)
	if b != nil {
		t.Fatal("nothing listens on port 1, yet browser info started")
	}
	b.Click(rec.Push(tab.Event{Kind: "click"}), 0)
	b.Stop()
}
