package tab

import (
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"
)

func bindingCall(payload map[string]any) map[string]any {
	raw, _ := json.Marshal(payload)
	return map[string]any{
		"method": "Runtime.bindingCalled",
		"params": map[string]any{"name": "__rtEmit", "payload": string(raw)},
	}
}

func consoleCall(text string, wallMs float64) map[string]any {
	return map[string]any{
		"method": "Runtime.consoleAPICalled",
		"params": map[string]any{
			"type": "error", "timestamp": wallMs,
			"args": []map[string]any{{"type": "string", "value": text}},
		},
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func kinds(events []Event) map[string]int {
	out := map[string]int{}
	for _, e := range events {
		out[e.Kind]++
	}
	return out
}

// A companion tab the person never looked at leaves nothing in the session;
// once focused it is the tab in front and its console is recorded; its
// clicks go to the callback and never become events of their own.
func TestCompanionRecorderIsSilentUntilFocused(t *testing.T) {
	fake := newFakeCDP(t)
	echoResults(fake)
	cdp := dialFake(t, fake)

	clock := NewClock()
	clock.browserCalibrated = true
	rec := NewRecording(clock, t.TempDir())

	var mu sync.Mutex
	var clicks []PageClick
	r := NewSessionRecorder(cdp, rec, "TAB1", "https://app.example/start")
	var typed []PageClick
	r.SetCompanion(func(pc PageClick) {
		mu.Lock()
		clicks = append(clicks, pc)
		mu.Unlock()
	}, func(pc PageClick) {
		mu.Lock()
		typed = append(typed, pc)
		mu.Unlock()
	})
	if _, _, err := r.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	fake.mu.Lock()
	for _, m := range fake.received {
		if m["method"] == "Page.startScreencast" {
			t.Error("a companion started a screencast; the desktop owns the screenshots")
		}
	}
	fake.mu.Unlock()
	if n := len(rec.Snapshot()); n != 0 {
		t.Fatalf("companion start pushed %d event(s), want none: %v", n, kinds(rec.Snapshot()))
	}

	vis := func(focused bool) map[string]any {
		return bindingCall(map[string]any{
			"kind": "visibility", "top": true, "visible": true, "focused": focused,
			"timeOrigin": 0, "pageTime": 10,
			"url": "https://app.example/start", "title": "Start",
		})
	}

	fake.broadcast(consoleCall("background noise", 20))
	fake.broadcast(vis(false))
	fake.broadcast(bindingCall(map[string]any{
		"kind": "navigation", "top": true, "timeOrigin": 0, "pageTime": 30,
		"url": "https://app.example/unseen", "title": "Unseen",
	}))
	fake.broadcast(vis(true))
	waitFor(t, "the tab switch", func() bool { return kinds(rec.Snapshot())["tab-switch"] == 1 })

	events := rec.Snapshot()
	if len(events) != 1 {
		t.Fatalf("before focus the tab recorded %v, want only the tab-switch", kinds(events))
	}
	if events[0].TargetID != "TAB1" {
		t.Errorf("tab-switch target = %q, want TAB1", events[0].TargetID)
	}

	fake.broadcast(consoleCall("seen error", 40))
	waitFor(t, "the console line", func() bool { return kinds(rec.Snapshot())["console"] == 1 })

	fake.broadcast(bindingCall(map[string]any{
		"kind": "click", "top": true, "timeOrigin": 0, "pageTime": 50,
		"x": 12, "y": 34, "url": "https://app.example/start", "title": "Start",
		"target": map[string]any{"selector": "#save", "tag": "button", "text": "Save"},
	}))
	waitFor(t, "the page click", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(clicks) == 1
	})
	mu.Lock()
	pc := clicks[0]
	mu.Unlock()
	if pc.T != 50 || pc.TargetID != "TAB1" || pc.Elem == nil || pc.Elem.Selector != "#save" {
		t.Errorf("page click = %+v (elem %+v)", pc, pc.Elem)
	}

	fake.broadcast(bindingCall(map[string]any{
		"kind": "typing", "top": true, "timeOrigin": 0, "pageTime": 60,
		"url": "https://app.example/start", "title": "Start",
		"target": map[string]any{"selector": "#query", "tag": "input"},
	}))
	waitFor(t, "the typing report", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(typed) == 1
	})
	mu.Lock()
	ty := typed[0]
	mu.Unlock()
	if ty.T != 60 || ty.Elem == nil || ty.Elem.Selector != "#query" {
		t.Errorf("typing report = %+v (elem %+v)", ty, ty.Elem)
	}

	r.Stop()
	got := kinds(rec.Snapshot())
	for _, k := range []string{"click", "typing", "record-start", "record-stop"} {
		if got[k] != 0 {
			t.Errorf("companion pushed %d %s event(s); those belong to the desktop recorder", got[k], k)
		}
	}
}

// A click is engagement too: a tab whose focus report was missed still
// starts recording from the first click in it.
func TestCompanionClickEngagesTheTab(t *testing.T) {
	fake := newFakeCDP(t)
	echoResults(fake)
	cdp := dialFake(t, fake)

	clock := NewClock()
	clock.browserCalibrated = true
	rec := NewRecording(clock, t.TempDir())
	r := NewSessionRecorder(cdp, rec, "TAB1", "https://app.example/")
	r.SetCompanion(nil, nil)
	if _, _, err := r.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	fake.broadcast(bindingCall(map[string]any{
		"kind": "click", "top": true, "timeOrigin": 0, "pageTime": 5,
		"url": "https://app.example/", "title": "App",
		"target": map[string]any{"selector": "a", "tag": "a"},
	}))
	fake.broadcast(consoleCall("after the click", 6))
	waitFor(t, "the console line", func() bool { return kinds(rec.Snapshot())["console"] == 1 })
	if kinds(rec.Snapshot())["tab-switch"] != 1 {
		t.Errorf("events = %v, want the clicked tab named as the one in front", kinds(rec.Snapshot()))
	}
}

// Against a real browser: the follower lists no tabs, takes no screenshots,
// and hands over the element under a click.
func TestCompanionFollowerEndToEnd(t *testing.T) {
	chromium := os.Getenv("CHROMIUM")
	if chromium == "" {
		t.Skip("set CHROMIUM to run the companion end-to-end test")
	}
	fx := newFixture(t)
	const port = 9425
	launchTestChromium(t, chromium, port)

	drv, _, err := Attach(port, "")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer drv.Close()
	if err := drv.Send("Page.navigate", map[string]any{"url": fx.server.URL + "/"}, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)

	outDir := t.TempDir()
	clock := NewClock()
	rec := NewRecording(clock, outDir)
	var mu sync.Mutex
	var clicks []PageClick
	f := NewFollower(port, rec)
	f.Companion = true
	f.OnPageClick = func(pc PageClick) {
		mu.Lock()
		clicks = append(clicks, pc)
		mu.Unlock()
	}
	var typed []PageClick
	f.OnPageTyping = func(pc PageClick) {
		mu.Lock()
		typed = append(typed, pc)
		mu.Unlock()
	}
	if err := f.Start(); err != nil {
		t.Fatalf("follower start: %v", err)
	}
	time.Sleep(500 * time.Millisecond)

	before := clock.Now()
	clickSelector(t, drv, "[data-testid=load]")
	waitFor(t, "the page click", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(clicks) == 1
	})
	after := clock.Now()
	mu.Lock()
	pc := clicks[0]
	mu.Unlock()
	if pc.Elem == nil || pc.Elem.TestID != "load" {
		t.Errorf("page click element = %+v, want testid load", pc.Elem)
	}
	if pc.T < before-50 || pc.T > after+50 {
		t.Errorf("page click at %.0fms, outside the %.0f..%.0fms it was sent in", pc.T, before, after)
	}
	if pc.URL == "" || pc.TargetID == "" {
		t.Errorf("page click carries no url or tab: %+v", pc)
	}

	// Keys into a contenteditable: the report names the field by its label
	// and carries none of what was typed.
	if err := drv.Send("Runtime.evaluate", map[string]any{"expression": `(() => {
		const d = document.createElement('div');
		d.id = 'notes'; d.contentEditable = 'true';
		d.setAttribute('aria-label', 'Notes'); d.textContent = 'secret draft';
		document.body.appendChild(d); d.focus(); })()`}, nil); err != nil {
		t.Fatal(err)
	}
	for _, typ := range []string{"keyDown", "keyUp"} {
		if err := drv.Send("Input.dispatchKeyEvent", map[string]any{
			"type": typ, "key": "x", "code": "KeyX", "text": "x",
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the typing report", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(typed) >= 1
	})
	mu.Lock()
	ty := typed[0]
	mu.Unlock()
	if ty.Elem == nil || ty.Elem.Selector != "#notes" {
		t.Errorf("typing field = %+v, want #notes", ty.Elem)
	} else if ty.Elem.Text != "Notes" {
		t.Errorf("typing field text = %q, want the aria-label and never the typed text", ty.Elem.Text)
	}

	events := f.Stop()
	got := kinds(events)
	for _, k := range []string{"click", "typing", "tab-attach", "tab-close", "record-start", "record-stop"} {
		if got[k] != 0 {
			t.Errorf("companion follower pushed %d %s event(s): %v", got[k], k, got)
		}
	}
	if pngs, _ := os.ReadDir(outDir); len(pngs) != 0 {
		t.Errorf("companion wrote %d file(s) into the session; it takes no screenshots", len(pngs))
	}
}
