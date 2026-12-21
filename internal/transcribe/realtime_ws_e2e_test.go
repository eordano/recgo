package transcribe

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// RECGO_REALTIME_E2E=<16 kHz mono s16le wav> RECGO_STT_ENDPOINT=https://host/v1
// go test ./internal/transcribe -run Realtime -v
func TestRealtimeEndToEnd(t *testing.T) {
	wav := os.Getenv("RECGO_REALTIME_E2E")
	endpoint := os.Getenv("RECGO_STT_ENDPOINT")
	if wav == "" || endpoint == "" {
		t.Skip("set RECGO_REALTIME_E2E and RECGO_STT_ENDPOINT")
	}
	data, err := os.ReadFile(wav)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 44 || string(data[:4]) != "RIFF" || binary.LittleEndian.Uint32(data[24:]) != sampleRate {
		t.Fatalf("%s: need a 16 kHz RIFF wav", wav)
	}
	pcm := data[44:]
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	s := NewFeed(ctx, Config{Endpoint: endpoint, APIKey: os.Getenv("LLM_API_KEY"), Realtime: true})
	if err := s.StartFeed(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	// Feed at 4x real time, then a tail of silence so server VAD closes the last utterance.
	go func() {
		step := sampleRate * bytesPerSample / 10
		for i := 0; i < len(pcm); i += step {
			end := i + step
			if end > len(pcm) {
				end = len(pcm)
			}
			s.Feed(pcm[i:end])
			time.Sleep(25 * time.Millisecond)
		}
		silence := make([]byte, sampleRate*bytesPerSample*2)
		for i := 0; i < 5; i++ {
			s.Feed(silence)
			time.Sleep(200 * time.Millisecond)
		}
	}()
	var partials, finals []string
	deadline := time.After(80 * time.Second)
	for {
		select {
		case st, ok := <-s.Updates():
			if !ok {
				t.Fatalf("feed closed; partials=%v finals=%v", partials, finals)
			}
			if st.Err != nil {
				t.Fatalf("realtime error: %v", st.Err)
			}
			if st.PassText != "" {
				finals = append(finals, st.PassText)
				t.Logf("final  %q [%d..%d]", st.PassText, st.PassStartSample, st.PassEndSample)
				if strings.Contains(strings.ToLower(strings.Join(finals, " ")), "working") {
					t.Logf("partials seen: %d", len(partials))
					return
				}
			} else if st.Fast != "" {
				partials = append(partials, st.Fast)
				t.Logf("partial %q", st.Fast)
			}
		case <-deadline:
			t.Fatalf("no final transcript with 'working'; partials=%v finals=%v", partials, finals)
		}
	}
}

func TestRealtimeURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://llm.example.org/v1":              "wss://llm.example.org/v1/realtime?intent=transcription",
		"http://127.0.0.1:8000/v1/":               "ws://127.0.0.1:8000/v1/realtime?intent=transcription",
		"wss://x/v1/realtime?intent=conversation": "wss://x/v1/realtime?intent=conversation",
	} {
		got, err := RealtimeURL(in)
		if err != nil || got != want {
			t.Errorf("RealtimeURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestUpsample16to24(t *testing.T) {
	in := make([]byte, 0)
	for _, v := range []int16{0, 300, 600, 900} {
		in = binary.LittleEndian.AppendUint16(in, uint16(v))
	}
	var carry int16
	have := false
	out := upsample16to24(in, &carry, &have)
	if len(out) != 3*4/2*bytesPerSample-bytesPerSample*0 && len(out)/bytesPerSample != 4 {
		t.Fatalf("got %d samples", len(out)/bytesPerSample)
	}
	got := []int16{}
	for i := 0; i+1 < len(out); i += 2 {
		got = append(got, int16(binary.LittleEndian.Uint16(out[i:])))
	}
	if got[0] != 0 || got[1] != 200 || got[2] != 400 || got[3] != 600 {
		t.Fatalf("interpolation wrong: %v", got)
	}
	if !have || carry != 900 {
		t.Fatalf("carry = %d, have = %v", carry, have)
	}
}

func TestLivePartialTakesWholePreviewsOverTheirDeltas(t *testing.T) {
	const partial = "input_audio_buffer.partial_transcription"
	const delta = "conversation.item.input_audio_transcription.delta"
	var p livePartial
	steps := []struct {
		ev      realtimeEvent
		want    string
		changed bool
	}{
		{realtimeEvent{Type: partial, Transcript: "Hello, world how"}, "Hello, world how", true},
		{realtimeEvent{Type: delta, Delta: "Hello,"}, "Hello, world how", false},
		{realtimeEvent{Type: partial, Transcript: "Hello, world how are you"}, "Hello, world how are you", true},
		{realtimeEvent{Type: delta, Delta: " world how"}, "Hello, world how are you", false},
	}
	for i, step := range steps {
		next, changed := p.apply(step.ev)
		if next.text != step.want || changed != step.changed {
			t.Fatalf("step %d: got %q changed=%v, want %q changed=%v", i, next.text, changed, step.want, step.changed)
		}
		p = next
	}
	var deltasOnly livePartial
	for _, d := range []string{"Hello,", " world"} {
		deltasOnly, _ = deltasOnly.apply(realtimeEvent{Type: delta, Delta: d})
	}
	if deltasOnly.text != "Hello, world" {
		t.Fatalf("a recogniser that sends only deltas: got %q", deltasOnly.text)
	}
}

func TestRealtimeSurvivesSilenceAcrossPings(t *testing.T) {
	origInterval, origTimeout := realtimePingInterval, realtimePingTimeout
	realtimePingInterval = 30 * time.Millisecond
	realtimePingTimeout = 200 * time.Millisecond
	defer func() {
		realtimePingInterval = origInterval
		realtimePingTimeout = origTimeout
	}()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		// Consume incoming messages (session.update + pings handled automatically by Read).
		go func() {
			for {
				if _, _, err := conn.Read(ctx); err != nil {
					return
				}
			}
		}()
		// Stay silent across several ping intervals, then emit one completed transcript.
		select {
		case <-ctx.Done():
			return
		case <-time.After(150 * time.Millisecond):
		}
		ev, _ := json.Marshal(map[string]any{
			"type":       "conversation.item.input_audio_transcription.completed",
			"item_id":    "item_1",
			"transcript": "still connected after silence",
		})
		_ = conn.Write(ctx, websocket.MessageText, ev)
		<-ctx.Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s := NewFeed(ctx, Config{Endpoint: srv.URL + "/v1", Realtime: true})
	if err := s.StartFeed(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()

	for {
		select {
		case st, ok := <-s.Updates():
			if !ok {
				t.Fatal("updates channel closed before transcript arrived")
			}
			if st.Err != nil {
				t.Fatalf("silent connection must not error: %v", st.Err)
			}
			if st.PassText == "still connected after silence" {
				return
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for transcript after silence")
		}
	}
}
