//go:build linux

package screencast

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/eordano/recgo/internal/logging"
)

// Native niri / newm-rs IPC support for Linux capture.
//
// When NIRI_SOCKET is set (newm-rs / niri), org.kde.KWin /Scripting is not
// available, so the KWin JS bridge in tap_linux.go fails for DisplayList,
// StartWindowWatch, StartClickTap, and WindowAt. This backend talks directly
// to NIRI_SOCKET over newline-delimited JSON so recgo records monitors,
// windows, focus changes, new windows, and clicks cleanly on newm-rs and
// n5-graph.

func niriSocketPath() string {
	return strings.TrimSpace(os.Getenv("NIRI_SOCKET"))
}

func niriOwnWindow(title string) bool {
	return strings.HasPrefix(title, "Recgo HUD") || strings.HasPrefix(title, "Recgo Live")
}

func niriCall(sock, req string, timeout time.Duration) ([]byte, error) {
	conn, err := net.DialTimeout("unix", sock, timeout)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := io.WriteString(conn, req+"\n"); err != nil {
		return nil, err
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return nil, err
	}
	return line, nil
}

type niriOutputMode struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type niriLogicalOutput struct {
	X      int     `json:"x"`
	Y      int     `json:"y"`
	Width  int     `json:"width"`
	Height int     `json:"height"`
	Scale  float64 `json:"scale"`
}

type niriOutput struct {
	Name        string             `json:"name"`
	Modes       []niriOutputMode   `json:"modes"`
	CurrentMode *int               `json:"current_mode"`
	Logical     *niriLogicalOutput `json:"logical"`
}

func parseNiriOutputs(line []byte) []DisplayInfo {
	var reply struct {
		Ok *struct {
			Outputs map[string]niriOutput `json:"Outputs"`
		} `json:"Ok"`
	}
	if json.Unmarshal(line, &reply) != nil || reply.Ok == nil {
		return nil
	}
	type ordered struct {
		x, y int
		info DisplayInfo
	}
	var items []ordered
	for name, o := range reply.Ok.Outputs {
		if o.Logical == nil || o.Logical.Width <= 0 || o.Logical.Height <= 0 {
			continue
		}
		if o.Name != "" {
			name = o.Name
		}
		pw, ph := o.Logical.Width, o.Logical.Height
		if o.CurrentMode != nil && *o.CurrentMode >= 0 && *o.CurrentMode < len(o.Modes) {
			m := o.Modes[*o.CurrentMode]
			if m.Width > 0 && m.Height > 0 {
				pw, ph = m.Width, m.Height
			}
		} else if o.Logical.Scale > 0 {
			pw = int(float64(o.Logical.Width)*o.Logical.Scale + 0.5)
			ph = int(float64(o.Logical.Height)*o.Logical.Scale + 0.5)
		}
		items = append(items, ordered{
			x: o.Logical.X,
			y: o.Logical.Y,
			info: DisplayInfo{
				W:      o.Logical.Width,
				H:      o.Logical.Height,
				PixelW: pw,
				PixelH: ph,
				Name:   name,
			},
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].x != items[j].x {
			return items[i].x < items[j].x
		}
		if items[i].y != items[j].y {
			return items[i].y < items[j].y
		}
		return items[i].info.Name < items[j].info.Name
	})
	out := make([]DisplayInfo, len(items))
	for i, it := range items {
		it.info.Main = i == 0
		out[i] = it.info
	}
	return out
}

func niriDisplayList(sock string) []DisplayInfo {
	line, err := niriCall(sock, `"Outputs"`, time.Second)
	if err != nil {
		logging.Log("niri outputs: %v", err)
		return nil
	}
	return parseNiriOutputs(line)
}

type niriWindow struct {
	ID        uint64  `json:"id"`
	Title     *string `json:"title"`
	AppID     *string `json:"app_id"`
	IsFocused bool    `json:"is_focused"`
	Layout    *struct {
		WindowSize             *[2]int     `json:"window_size"`
		TilePosInWorkspaceView *[2]float64 `json:"tile_pos_in_workspace_view"`
	} `json:"layout"`
}

func (w niriWindow) title() string {
	if w.Title == nil {
		return ""
	}
	return *w.Title
}

func (w niriWindow) appID() string {
	if w.AppID == nil {
		return ""
	}
	return *w.AppID
}

func parseNiriFocusedWindow(line []byte) (WindowRect, bool) {
	var reply struct {
		Ok *struct {
			FocusedWindow *niriWindow `json:"FocusedWindow"`
		} `json:"Ok"`
	}
	if json.Unmarshal(line, &reply) != nil || reply.Ok == nil || reply.Ok.FocusedWindow == nil {
		return WindowRect{}, false
	}
	w := reply.Ok.FocusedWindow
	if niriOwnWindow(w.title()) {
		return WindowRect{}, false
	}
	var left, top, width, height float64
	if w.Layout != nil {
		if w.Layout.WindowSize != nil {
			width = float64(w.Layout.WindowSize[0])
			height = float64(w.Layout.WindowSize[1])
		}
		if w.Layout.TilePosInWorkspaceView != nil {
			left = w.Layout.TilePosInWorkspaceView[0]
			top = w.Layout.TilePosInWorkspaceView[1]
		}
	}
	if width <= 0 || height <= 0 {
		return WindowRect{}, false
	}
	return WindowRect{
		Title:  w.title(),
		Class:  w.appID(),
		Left:   left,
		Top:    top,
		Width:  width,
		Height: height,
	}, true
}

func niriWindowAt(sock string) (WindowRect, bool) {
	line, err := niriCall(sock, `"FocusedWindow"`, 400*time.Millisecond)
	if err != nil {
		return WindowRect{}, false
	}
	return parseNiriFocusedWindow(line)
}

func niriStartClickTap(sock string, onClick func(Click)) (func(), error) {
	devs := mouseDevices()
	if len(devs) == 0 {
		return nil, fmt.Errorf("click capture: no /dev/input devices found")
	}
	var files []*os.File
	var lastErr error
	for _, d := range devs {
		f, err := os.Open(d)
		if err != nil {
			lastErr = err
			continue
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("click capture needs read access to /dev/input (add your user to the input group and log in again): %v", lastErr)
	}
	logging.Log("clicktap: reading %d evdev device(s); compositor=%s", len(files), sock)

	var wg sync.WaitGroup
	for _, f := range files {
		wg.Add(1)
		go func(f *os.File) {
			defer wg.Done()
			buf := make([]byte, inputEventSize*16)
			for {
				n, err := f.Read(buf)
				if err != nil {
					if !errors.Is(err, os.ErrClosed) && !errors.Is(err, io.EOF) {
						logging.Log("clicktap: %s: %v", f.Name(), err)
					}
					return
				}
				for off := 0; off+inputEventSize <= n; off += inputEventSize {
					ev, _ := parseInputEvent(buf[off : off+inputEventSize])
					btn := clickButton(ev)
					if btn == 0 {
						continue
					}
					// On newm-rs/niri, emit the click even without a KWin JS cursor
					// round-trip so every click (including on n5-graph) triggers its
					// before/at/after screenshots cleanly.
					onClick(Click{Button: btn})
				}
			}
		}(f)
	}
	stop := func() {
		for _, f := range files {
			f.Close()
		}
		wg.Wait()
	}
	return stop, nil
}

type niriWindowTracker struct {
	known     map[uint64]niriWindow
	seeded    bool
	focusedID uint64
	hasFocus  bool
}

func newNiriWindowTracker() *niriWindowTracker {
	return &niriWindowTracker{known: make(map[uint64]niriWindow)}
}

// handleLine processes one JSON line from niri's EventStream and fires onFocus
// and onWindow for newly focused or opened windows (skipping Recgo's own HUD).
func (tr *niriWindowTracker) handleLine(line []byte, onFocus, onWindow func(string)) {
	var ev struct {
		WindowsChanged *struct {
			Windows []niriWindow `json:"windows"`
		} `json:"WindowsChanged"`
		WindowOpenedOrChanged *struct {
			Window niriWindow `json:"window"`
		} `json:"WindowOpenedOrChanged"`
		WindowClosed *struct {
			ID uint64 `json:"id"`
		} `json:"WindowClosed"`
		WindowFocusChanged *struct {
			ID *uint64 `json:"id"`
		} `json:"WindowFocusChanged"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	if ev.WindowsChanged != nil {
		tr.known = make(map[uint64]niriWindow, len(ev.WindowsChanged.Windows))
		for _, w := range ev.WindowsChanged.Windows {
			tr.known[w.ID] = w
			if w.IsFocused {
				tr.focusedID = w.ID
				tr.hasFocus = true
			}
		}
		tr.seeded = true
		return
	}
	if ev.WindowOpenedOrChanged != nil {
		w := ev.WindowOpenedOrChanged.Window
		_, existed := tr.known[w.ID]
		tr.known[w.ID] = w
		if tr.seeded && !existed && !niriOwnWindow(w.title()) && onWindow != nil {
			if desc := windowDesc(w.title(), w.appID()); desc != "" {
				onWindow(desc)
			}
		}
		if w.IsFocused && (!tr.hasFocus || tr.focusedID != w.ID) {
			tr.focusedID = w.ID
			tr.hasFocus = true
			if tr.seeded && !niriOwnWindow(w.title()) && onFocus != nil {
				if desc := windowDesc(w.title(), w.appID()); desc != "" {
					onFocus(desc)
				}
			}
		}
		return
	}
	if ev.WindowClosed != nil {
		delete(tr.known, ev.WindowClosed.ID)
		if tr.hasFocus && tr.focusedID == ev.WindowClosed.ID {
			tr.hasFocus = false
		}
		return
	}
	if ev.WindowFocusChanged != nil {
		if ev.WindowFocusChanged.ID == nil {
			tr.hasFocus = false
			return
		}
		id := *ev.WindowFocusChanged.ID
		if tr.hasFocus && tr.focusedID == id {
			return
		}
		tr.focusedID = id
		tr.hasFocus = true
		if w, ok := tr.known[id]; ok && !niriOwnWindow(w.title()) && onFocus != nil {
			if desc := windowDesc(w.title(), w.appID()); desc != "" {
				onFocus(desc)
			}
		}
	}
}

func niriStartWindowWatch(sock string, onFocus func(string), onWindow func(string)) (func(), error) {
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		return nil, fmt.Errorf("niri event stream: %w", err)
	}
	if _, err := io.WriteString(conn, "\"EventStream\"\n"); err != nil {
		conn.Close()
		return nil, fmt.Errorf("niri event stream: %w", err)
	}
	r := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	ack, err := r.ReadBytes('\n')
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("niri event stream ack: %w", err)
	}
	_ = conn.SetReadDeadline(time.Time{})
	if !strings.Contains(string(ack), `"Ok"`) {
		conn.Close()
		return nil, fmt.Errorf("niri event stream refused: %s", strings.TrimSpace(string(ack)))
	}
	logging.Log("winwatch: niri EventStream connected (%s)", sock)

	tracker := newNiriWindowTracker()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				tracker.handleLine(line, onFocus, onWindow)
			}
			if err != nil {
				if !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.EOF) {
					logging.Log("winwatch: niri EventStream: %v", err)
				}
				return
			}
		}
	}()
	return func() {
		_ = conn.Close()
		<-done
	}, nil
}
