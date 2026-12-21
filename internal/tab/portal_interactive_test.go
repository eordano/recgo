package tab

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestPackUnpackInteractiveBinary(t *testing.T) {
	hdr := map[string]any{"v": 1, "t": "frame", "id": "f-1", "mime": "image/jpeg"}
	payload := []byte{0xff, 0xd8, 0x01, 0x02, 0xff, 0xd9}
	pkt, err := PackInteractiveBinary(hdr, payload)
	if err != nil {
		t.Fatal(err)
	}
	gotHdr, gotPayload, err := UnpackInteractiveBinary(pkt)
	if err != nil {
		t.Fatal(err)
	}
	if gotHdr["t"] != "frame" || gotHdr["id"] != "f-1" {
		t.Fatalf("unexpected header: %#v", gotHdr)
	}
	if !bytes.Equal(gotPayload, payload) {
		t.Fatalf("payload mismatch: got %x want %x", gotPayload, payload)
	}
}

func TestInteractivePortalURL(t *testing.T) {
	got := InteractivePortalURL("https://portal.example/", "reel-1", "capture", "cap-1", "tok")
	if !strings.HasPrefix(got, "wss://portal.example/?") {
		t.Fatalf("unexpected scheme/host: %s", got)
	}
	for _, sub := range []string{"intent=interactive", "room=reel-1", "role=capture", "peer=cap-1", "token=tok"} {
		if !strings.Contains(got, sub) {
			t.Fatalf("missing %q in %s", sub, got)
		}
	}
}

func TestInteractivePortalRoundtrip(t *testing.T) {
	gotText := make(chan map[string]any, 16)
	gotBin := make(chan []byte, 4)
	cmdSeen := make(chan string, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		// Send an agent.status frame + a remote cmd frame to capture peer
		_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"v":1,"t":"agent.status","d":{"interactive_session_id":"ai-sess-42","host":"agent-host","repo":"/repo","adapter":"vlc+reel"}}`))
		_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"v":1,"t":"cmd","d":{"action":"mark"}}`))
		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				gotBin <- append([]byte(nil), data...)
				continue
			}
			var m map[string]any
			if json.Unmarshal(data, &m) == nil {
				gotText <- m
			}
		}
	}))
	defer srv.Close()

	ip, err := StartInteractivePortal(InteractivePortalOptions{
		Server: srv.URL,
		Room:   "room-a",
		Peer:   "cap-test",
		OnCmd: func(action string, _ map[string]any) {
			cmdSeen <- action
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ip.Close()

	// Write a tiny PNG and publish it as a click event
	dir := t.TempDir()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(2, 2, color.RGBA{255, 80, 0, 255})
	f, err := os.Create(filepath.Join(dir, "click-01.png"))
	if err != nil {
		t.Fatal(err)
	}
	_ = png.Encode(f, img)
	_ = f.Close()

	ip.PublishSTTFinal("mic", "operator", true, "item-1", "move bar up", 1200)
	ip.PublishTabEvent(dir, Event{T: 1250, Kind: "click", Seq: 1, X: 100, Y: 200, FullShot: "click-01.png"})

	select {
	case act := <-cmdSeen:
		if act != "mark" {
			t.Fatalf("got cmd %q want mark", act)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for inbound cmd")
	}

	seenSTT := false
	seenClick := false
	deadline := time.After(3 * time.Second)
	for !(seenSTT && seenClick) {
		select {
		case m := <-gotText:
			switch m["t"] {
			case "stt.final":
				seenSTT = true
			case "input.click":
				seenClick = true
			}
		case <-deadline:
			t.Fatalf("missing events: stt=%v click=%v", seenSTT, seenClick)
		}
	}

	select {
	case bin := <-gotBin:
		hdr, payload, err := UnpackInteractiveBinary(bin)
		if err != nil {
			t.Fatal(err)
		}
		if hdr["t"] != "frame" || hdr["mime"] != "image/jpeg" || len(payload) < 10 {
			t.Fatalf("unexpected binary frame: hdr=%#v len=%d", hdr, len(payload))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for JPEG frame")
	}

	link := ip.InteractiveLink()
	if link == nil || link.SessionID != "ai-sess-42" || link.AgentHost != "agent-host" || link.Adapter != "vlc+reel" {
		t.Fatalf("unexpected interactive link: %#v", link)
	}
}
