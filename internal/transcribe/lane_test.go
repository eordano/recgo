package transcribe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestEndpointDefaultsToRealtime(t *testing.T) {
	if !(Config{Endpoint: "http://x/v1"}).usesRealtime() {
		t.Fatal("an endpoint should stream over realtime by default")
	}
	if (Config{Endpoint: "http://x/v1", Chunked: true}).usesRealtime() {
		t.Fatal("Chunked should force the chunked lane")
	}
	t.Setenv("RECGO_LIVE_LANE", "chunked")
	if (Config{Endpoint: "http://x/v1"}).withDefaults().usesRealtime() {
		t.Fatal("RECGO_LIVE_LANE=chunked should force the chunked lane")
	}
}

// An endpoint with no realtime route answers the websocket handshake with a
// plain 404; the session drops to the chunked lane at once and transcribes.
func TestEndpointWithoutRealtimeFallsBackToChunked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/realtime") {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"text":"fallback text"}`))
	}))
	defer srv.Close()
	s := NewFeed(context.Background(), Config{Endpoint: srv.URL, VADModel: "off"})
	s.interval = 50 * time.Millisecond
	if err := s.StartFeed(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	s.Feed(make([]byte, sampleRate*bytesPerSample))
	deadline := time.After(3 * time.Second)
	for {
		select {
		case st := <-s.Updates():
			if st.Err != nil {
				t.Fatalf("fallback surfaced an error: %v", st.Err)
			}
			if st.PassText == "fallback text" {
				return
			}
		case <-deadline:
			t.Fatal("no chunked pass after the realtime handshake was refused")
		}
	}
}

// The next utterance's speech_started can arrive before the previous one's
// transcript completes; each transcript keeps its own item's bounds.
func TestRealtimeBoundsArePerItem(t *testing.T) {
	events := []any{
		map[string]any{"type": "input_audio_buffer.speech_started", "item_id": "a", "audio_start_ms": 1000},
		map[string]any{"type": "input_audio_buffer.speech_stopped", "item_id": "a", "audio_end_ms": 2000},
		map[string]any{"type": "input_audio_buffer.speech_started", "item_id": "b", "audio_start_ms": 2500},
		map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "a", "transcript": "first"},
		map[string]any{"type": "input_audio_buffer.speech_stopped", "item_id": "b", "audio_end_ms": 3000},
		map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "b", "transcript": "second"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		var setup map[string]any
		if wsjson.Read(r.Context(), c, &setup) != nil {
			return
		}
		for _, ev := range events {
			wsjson.Write(r.Context(), c, ev)
		}
		time.Sleep(2 * time.Second)
	}))
	defer srv.Close()
	s := NewFeed(context.Background(), Config{Endpoint: srv.URL})
	if err := s.StartFeed(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	want := map[string][2]int{"first": {16000, 32000}, "second": {40000, 48000}}
	deadline := time.After(3 * time.Second)
	for len(want) > 0 {
		select {
		case st := <-s.Updates():
			if w, ok := want[st.PassText]; ok {
				if st.PassStartSample != w[0] || st.PassEndSample != w[1] {
					t.Errorf("%q at %d..%d, want %d..%d", st.PassText, st.PassStartSample, st.PassEndSample, w[0], w[1])
				}
				delete(want, st.PassText)
			}
		case <-deadline:
			t.Fatalf("missing transcripts %v", want)
		}
	}
}

func TestRealtimeSpeculativeTranscriptionPreviewWithoutDuplicateCommit(t *testing.T) {
	setupCh := make(chan map[string]any, 1)
	events := []any{
		map[string]any{"type": "input_audio_buffer.speech_started", "item_id": "s1", "audio_start_ms": 100},
		map[string]any{"type": "input_audio_buffer.partial_transcription", "item_id": "s1", "transcript": "hello wor"},
		map[string]any{"type": "input_audio_buffer.speculative_transcription", "item_id": "s1", "transcript": "Hello world.", "eou_prob": 0.92, "audio_end_ms": 900},
		map[string]any{"type": "input_audio_buffer.speech_stopped", "item_id": "s1", "audio_end_ms": 1200},
		map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "s1", "transcript": "Hello world."},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		var setup map[string]any
		if wsjson.Read(r.Context(), c, &setup) != nil {
			return
		}
		setupCh <- setup
		for _, ev := range events {
			wsjson.Write(r.Context(), c, ev)
		}
		time.Sleep(2 * time.Second)
	}))
	defer srv.Close()

	s := NewFeed(context.Background(), Config{Endpoint: srv.URL})
	if err := s.StartFeed(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()

	select {
	case setup := <-setupCh:
		sess, _ := setup["session"].(map[string]any)
		td, _ := sess["turn_detection"].(map[string]any)
		if td["speculative_transcription"] != true {
			t.Fatalf("session.update turn_detection.speculative_transcription = %v, want true", td["speculative_transcription"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for session.update")
	}

	var sawSpeculative, sawCompleted bool
	deadline := time.After(3 * time.Second)
	for !sawCompleted {
		select {
		case st := <-s.Updates():
			if st.Fast == "Hello world." && st.PassText == "" {
				if st.Locked != "" {
					t.Fatalf("speculative preview mutated Locked = %q", st.Locked)
				}
				sawSpeculative = true
			}
			if st.PassText == "Hello world." {
				if st.Locked != "Hello world." {
					t.Fatalf("completed Locked = %q, want %q", st.Locked, "Hello world.")
				}
				sawCompleted = true
			}
		case <-deadline:
			t.Fatalf("timed out: sawSpeculative=%v sawCompleted=%v", sawSpeculative, sawCompleted)
		}
	}
	if !sawSpeculative {
		t.Fatal("expected speculative preview before completed commit")
	}
}

// A long session trims audio every lane is past, and sample indices stay
// absolute across the trim.
func TestLongSessionTrimsConsumedPCM(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"text":"x"}`))
	}))
	defer srv.Close()
	s := NewFeed(context.Background(), Config{Endpoint: srv.URL, Chunked: true, VADModel: "off"})
	s.interval = 20 * time.Millisecond
	if err := s.StartFeed(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	second := make([]byte, sampleRate*bytesPerSample)
	lastEnd := 0
	deadline := time.After(10 * time.Second)
	for fed := 0; fed < 150; {
		select {
		case st := <-s.Updates():
			if st.PassEndSample > 0 {
				if st.PassStartSample != lastEnd {
					t.Fatalf("pass starts at %d, previous ended at %d", st.PassStartSample, lastEnd)
				}
				lastEnd = st.PassEndSample
			}
		case <-deadline:
			t.Fatal("passes stopped")
		default:
			s.Feed(second)
			fed++
			time.Sleep(time.Millisecond)
		}
	}
	waitUntil := time.After(5 * time.Second)
	for lastEnd < 150*sampleRate {
		select {
		case st := <-s.Updates():
			if st.PassEndSample > 0 {
				lastEnd = st.PassEndSample
			}
		case <-waitUntil:
			t.Fatalf("transcribed through %d of %d samples", lastEnd, 150*sampleRate)
		}
	}
	s.pcmMu.Lock()
	held, base := len(s.pcm)/bytesPerSample, s.pcmBase
	s.pcmMu.Unlock()
	if base == 0 || held > 2*trimAfter {
		t.Fatalf("holding %d samples after trimming %d", held, base)
	}
}
