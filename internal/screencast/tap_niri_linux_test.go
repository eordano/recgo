//go:build linux

package screencast

import (
	"bufio"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseNiriOutputs(t *testing.T) {
	raw := []byte(`{"Ok":{"Outputs":{"DP-4":{"name":"DP-4","modes":[{"width":3440,"height":1440}],"current_mode":0,"logical":{"x":1440,"y":0,"width":3440,"height":1440,"scale":1.0}},"eDP-1":{"name":"eDP-1","modes":[{"width":2880,"height":1920}],"current_mode":0,"logical":{"x":0,"y":0,"width":1440,"height":960,"scale":2.0}}}}}`)
	got := parseNiriOutputs(raw)
	if len(got) != 2 {
		t.Fatalf("len=%d, want 2: %+v", len(got), got)
	}
	if got[0].Name != "eDP-1" || !got[0].Main || got[0].W != 1440 || got[0].H != 960 || got[0].PixelW != 2880 || got[0].PixelH != 1920 {
		t.Errorf("first output = %+v", got[0])
	}
	if got[1].Name != "DP-4" || got[1].Main || got[1].PixelW != 3440 || got[1].PixelH != 1440 {
		t.Errorf("second output = %+v", got[1])
	}
}

func TestNiriWindowTrackerEmitsFocusAndOpenIgnoringRecgoHUD(t *testing.T) {
	tr := newNiriWindowTracker()
	var focus, opened []string
	onFocus := func(s string) { focus = append(focus, s) }
	onOpen := func(s string) { opened = append(opened, s) }

	tr.handleLine([]byte(`{"WindowsChanged":{"windows":[{"id":1,"title":"Editor","app_id":"code","is_focused":true}]}}`), onFocus, onOpen)
	if len(focus) != 0 || len(opened) != 0 {
		t.Fatalf("initial seed must not emit events: focus=%v opened=%v", focus, opened)
	}

	// Recgo HUD must be ignored.
	tr.handleLine([]byte(`{"WindowOpenedOrChanged":{"window":{"id":2,"title":"Recgo HUD","app_id":"recgo","is_focused":false}}}`), onFocus, onOpen)
	if len(opened) != 0 {
		t.Fatalf("Recgo HUD should be ignored: opened=%v", opened)
	}

	// New real window opened + focused.
	tr.handleLine([]byte(`{"WindowOpenedOrChanged":{"window":{"id":3,"title":"Terminal","app_id":"com.mitchellh.ghostty","is_focused":true}}}`), onFocus, onOpen)
	if len(opened) != 1 || !strings.Contains(opened[0], "Terminal") {
		t.Fatalf("expected open event for Terminal, got %v", opened)
	}
	if len(focus) != 1 || !strings.Contains(focus[0], "Terminal") {
		t.Fatalf("expected focus event for Terminal, got %v", focus)
	}

	// Focus back to window 1.
	tr.handleLine([]byte(`{"WindowFocusChanged":{"id":1}}`), onFocus, onOpen)
	if len(focus) != 2 || !strings.Contains(focus[1], "Editor") {
		t.Fatalf("expected focus event for Editor, got %v", focus)
	}
}

func TestNiriStartWindowWatchOverUnixSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "niri.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		req, _ := r.ReadString('\n')
		if strings.TrimSpace(req) != `"EventStream"` {
			return
		}
		_, _ = io.WriteString(conn, "{\"Ok\":\"Handled\"}\n")
		_, _ = io.WriteString(conn, "{\"WindowsChanged\":{\"windows\":[{\"id\":10,\"title\":\"Browser\",\"app_id\":\"chromium\",\"is_focused\":true}]}}\n")
		_, _ = io.WriteString(conn, "{\"WindowOpenedOrChanged\":{\"window\":{\"id\":11,\"title\":\"MicroVM\",\"app_id\":\"ghostty\",\"is_focused\":true}}}\n")
		time.Sleep(200 * time.Millisecond)
	}()

	gotOpen := make(chan string, 1)
	gotFocus := make(chan string, 1)
	stop, err := niriStartWindowWatch(sock, func(s string) {
		select {
		case gotFocus <- s:
		default:
		}
	}, func(s string) {
		select {
		case gotOpen <- s:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	select {
	case s := <-gotOpen:
		if !strings.Contains(s, "MicroVM") {
			t.Fatalf("gotOpen=%q, want MicroVM", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for window open event")
	}
	select {
	case s := <-gotFocus:
		if !strings.Contains(s, "MicroVM") {
			t.Fatalf("gotFocus=%q, want MicroVM", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for focus event")
	}
}
