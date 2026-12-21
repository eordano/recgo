package transcribe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eordano/recgo/internal/vad"
)

// installedVAD is the Silero model on this machine, found before TestMain
// turns discovery off so the older lane tests stay hermetic.
var installedVAD string

func TestMain(m *testing.M) {
	installedVAD = vad.Discover()
	os.Setenv("RECGO_VAD_MODEL", "off")
	os.Exit(m.Run())
}

const fs = vad.FrameSamples

// probs feeds a probability per frame: n frames at p.
func feed(g *vad.Gate, p float32, n int) {
	for i := 0; i < n; i++ {
		g.Observe(p)
	}
}

func TestPlanSkipsSilenceButKeepsPrePad(t *testing.T) {
	g := vad.NewProbGate(500)
	feed(g, 0.02, 100)
	p := defaultGateParams()
	plan := planPass(g, 0, 100*fs, p)
	if plan.send {
		t.Fatal("silence was sent")
	}
	if plan.skipTo != 100*fs-p.prePad {
		t.Fatalf("skipTo %d, want %d", plan.skipTo, 100*fs-p.prePad)
	}
}

func TestPlanSendsUtteranceWithPadding(t *testing.T) {
	g := vad.NewProbGate(500)
	feed(g, 0.02, 50)
	feed(g, 0.9, 40)
	p := defaultGateParams()
	// Still talking (silence shorter than the end-of-utterance wait): hold.
	feed(g, 0.1, 5)
	if plan := planPass(g, 0, g.Scored()*fs, p); plan.send || plan.skipTo != 0 {
		t.Fatalf("sent or skipped mid-utterance: %+v", plan)
	}
	feed(g, 0.1, 20)
	plan := planPass(g, 0, g.Scored()*fs, p)
	if !plan.send {
		t.Fatalf("utterance not sent: %+v", plan)
	}
	if plan.start != 50*fs-p.prePad || plan.end != 90*fs+p.postPad {
		t.Fatalf("window %d..%d, want %d..%d", plan.start, plan.end, 50*fs-p.prePad, 90*fs+p.postPad)
	}
}

// A dip between Off and On does not end the utterance; a quiet syllable
// scored just above Off stays inside it.
func TestPlanHysteresisKeepsQuietSyllables(t *testing.T) {
	g := vad.NewProbGate(500)
	feed(g, 0.9, 10)
	feed(g, 0.4, 30)
	feed(g, 0.9, 10)
	feed(g, 0.0, 20)
	segs := g.Segments()
	if len(segs) != 1 || segs[0].Start != 0 || segs[0].End != 50 || segs[0].Open {
		t.Fatalf("segments %+v", segs)
	}
}

func TestPlanMergesCloseUtterances(t *testing.T) {
	g := vad.NewProbGate(300)
	feed(g, 0.9, 20)
	feed(g, 0.0, 20)
	feed(g, 0.9, 20)
	feed(g, 0.0, 20)
	plan := planPass(g, 0, g.Scored()*fs, defaultGateParams())
	if !plan.send || plan.end < 60*fs {
		t.Fatalf("close utterances not merged: %+v", plan)
	}
}

func TestPlanCutsLongSpeechAtAPause(t *testing.T) {
	g := vad.NewProbGate(500)
	feed(g, 0.9, 80)
	feed(g, 0.2, 3)
	feed(g, 0.9, 20)
	p := defaultGateParams()
	plan := planPass(g, 0, g.Scored()*fs, p)
	if !plan.send || plan.end/fs < 80 || plan.end/fs > 83 {
		t.Fatalf("long speech not cut at the pause: %+v", plan)
	}
	// Without a pause it waits until the hard limit, then cuts anyway.
	g = vad.NewProbGate(500)
	feed(g, 0.9, 120)
	if plan := planPass(g, 0, g.Scored()*fs, p); plan.send {
		t.Fatalf("cut before the hard limit: %+v", plan)
	}
	feed(g, 0.9, 80)
	if plan := planPass(g, 0, g.Scored()*fs, p); !plan.send {
		t.Fatalf("no cut past the hard limit: %+v", plan)
	}
}

func TestGateDropKeepsOpenSegment(t *testing.T) {
	g := vad.NewProbGate(500)
	feed(g, 0.9, 10)
	feed(g, 0.0, 30)
	feed(g, 0.9, 10)
	g.Drop(45)
	if segs := g.Segments(); len(segs) != 1 || !segs[0].Open || segs[0].Start != 40 {
		t.Fatalf("segments after drop %+v", segs)
	}
	if g.Prob(44) != 0 || g.Prob(45) != 0.9 {
		t.Fatalf("probabilities after drop: %v %v", g.Prob(44), g.Prob(45))
	}
}

// With the real model, a gated session sends nothing for silence and room
// noise, where the ungated lane would post a chunk every tick.
func TestGatedSessionSendsNoSilence(t *testing.T) {
	if installedVAD == "" {
		t.Skip("no Silero model installed")
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte(`{"text":"you"}`))
	}))
	defer srv.Close()
	s := NewFeed(context.Background(), Config{Endpoint: srv.URL, VADModel: installedVAD, Chunked: true})
	if err := s.StartFeed(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	noise := make([]byte, 2*sampleRate)
	seed := uint32(7)
	for i := 0; i < len(noise); i += 2 {
		seed = seed*1664525 + 1013904223
		v := int16(int32(seed>>16)%200 - 100)
		noise[i], noise[i+1] = byte(v), byte(uint16(v)>>8)
	}
	for i := 0; i < 6; i++ {
		s.Feed(noise)
	}
	time.Sleep(4 * gatedTick)
	if n := hits.Load(); n != 0 {
		t.Fatalf("%d requests for 6s of room noise", n)
	}
	s.stateMu.RLock()
	locked := s.lockedN
	s.stateMu.RUnlock()
	if locked < 5*sampleRate {
		t.Fatalf("silence not skipped: lockedN=%d", locked)
	}
}
