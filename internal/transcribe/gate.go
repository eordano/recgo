package transcribe

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/eordano/recgo/internal/logging"
	"github.com/eordano/recgo/internal/vad"
)

// The chunked lane sends only what Silero hears as speech. Whisper fills
// silence with invented text ("you", "Thank you.", ". . ."), and the fleet
// endpoint ignores vad_filter, so the gate runs here: frames are scored as
// they arrive, a pass goes out when an utterance ends (or a long one reaches
// a pause), and silence between utterances is skipped without a request.
const (
	gatedTick      = 250 * time.Millisecond
	gatePrePadMs   = 300
	gatePostPadMs  = 200
	gateSilenceMs  = 500
	gateTargetMs   = 3000
	gateHardMs     = 6000
	gateMergeGapMs = 1500
	gateMaxMs      = 15000
)

var (
	modelsMu sync.Mutex
	models   = map[string]*vad.Model{}
)

func loadVAD(path string) (*vad.Model, error) {
	modelsMu.Lock()
	defer modelsMu.Unlock()
	if m, ok := models[path]; ok {
		return m, nil
	}
	m, err := vad.Load(path)
	if err != nil {
		return nil, err
	}
	models[path] = m
	return m, nil
}

// passPlan is what the gated lane does next, in samples: send [start, end)
// and lock through end, or skip ahead to skipTo without a request.
type passPlan struct {
	send       bool
	start, end int
	skipTo     int
}

type gateParams struct {
	prePad, postPad, target, hard, mergeGap, max int // samples
}

func defaultGateParams() gateParams {
	ms := func(v int) int { return v * sampleRate / 1000 }
	return gateParams{prePad: ms(gatePrePadMs), postPad: ms(gatePostPadMs), target: ms(gateTargetMs),
		hard: ms(gateHardMs), mergeGap: ms(gateMergeGapMs), max: ms(gateMaxMs)}
}

// planPass decides the next pass from the gate's segments. from is the first
// sample not yet transcribed, scored the number of samples the gate has
// scored.
func planPass(g *vad.Gate, from, scored int, p gateParams) passPlan {
	const fs = vad.FrameSamples
	var seg *vad.Segment
	segs := g.Segments()
	for i := range segs {
		if segs[i].Open || segs[i].End*fs > from {
			seg = &segs[i]
			segs = segs[i:]
			break
		}
	}
	if seg == nil {
		return passPlan{skipTo: max(from, scored-p.prePad)}
	}
	start := max(from, seg.Start*fs-p.prePad)
	if !seg.Open {
		end := seg.End * fs
		for _, next := range segs[1:] {
			if next.Open || next.Start*fs-end > p.mergeGap || next.End*fs-start > p.max {
				break
			}
			end = next.End * fs
		}
		return passPlan{send: true, start: start, end: min(scored, end+p.postPad)}
	}
	if scored-start < p.target {
		return passPlan{skipTo: from}
	}
	// A long utterance: cut at the quietest frame in the back half, if it
	// is a pause or the run has grown past the hard limit.
	lo := (start + p.target/2) / fs
	hi := scored / fs
	best, bestP := -1, float32(2)
	for f := lo; f < hi; f++ {
		if pr := g.Prob(f); pr <= bestP {
			best, bestP = f, pr
		}
	}
	if best < 0 || (bestP >= g.Off && scored-start < p.hard) {
		return passPlan{skipTo: from}
	}
	return passPlan{send: true, start: start, end: best*fs + fs/2}
}

// gateStats is logged when the session stops: how much audio the gate kept
// away from the endpoint.
type gateStats struct {
	passes         int
	sentSamples    int
	skippedSamples int
	serverTime     time.Duration
}

func (st gateStats) String() string {
	sec := func(n int) float64 { return float64(n) / sampleRate }
	return fmt.Sprintf("%d passes, sent %.1fs, skipped %.1fs of silence, server %.1fs",
		st.passes, sec(st.sentSamples), sec(st.skippedSamples), st.serverTime.Seconds())
}

// feedGate scores whatever arrived since the last call.
func (s *Session) feedGate() int {
	s.pcmMu.Lock()
	var fresh []byte
	if off := (s.gateSamples - s.pcmBase) * bytesPerSample; off < len(s.pcm) {
		fresh = s.pcm[off:]
		s.gateSamples = s.pcmBase + len(s.pcm)/bytesPerSample
	}
	// The slice aliases s.pcm; appends never rewrite bytes already there.
	s.pcmMu.Unlock()
	s.gate.Write(fresh)
	return s.gate.Scored() * vad.FrameSamples
}

func (s *Session) doGatedPass() {
	scored := s.feedGate()
	s.stateMu.RLock()
	from := s.lockedN
	gen0 := s.gen
	prompt := s.prompt(strings.TrimSpace(s.locked))
	s.stateMu.RUnlock()

	plan := planPass(s.gate, from, scored, s.gateParams)
	if !plan.send {
		if plan.skipTo > from {
			s.stateMu.Lock()
			if gen0 == s.gen && s.lockedN == from {
				s.lockedN = plan.skipTo
				s.gateStats.skippedSamples += plan.skipTo - from
			}
			s.stateMu.Unlock()
			s.gate.Drop((plan.skipTo - s.gateParams.prePad) / vad.FrameSamples)
			s.trimPCM(plan.skipTo)
		}
		return
	}
	chunk := s.snapshotRange(plan.start, plan.end)
	t0 := time.Now()
	var result string
	var err error
	if s.cfg.usesLocal() {
		result, err = s.whisperLocal(chunk, prompt)
	} else {
		result, err = s.whisper(chunk, s.cfg.Model, prompt)
	}
	dur := time.Since(t0)
	sentSec := float64(len(chunk)) / float64(sampleRate*bytesPerSample)
	if err != nil {
		logging.Log("transcribe: pass failed (%dms, sent=%.1fs): %v", dur.Milliseconds(), sentSec, err)
		if s.ctx.Err() == nil && s.passFailed.CompareAndSwap(false, true) {
			s.emit(State{Err: fmt.Errorf("live transcription pass failed: %w", err)})
		}
		return
	}
	s.passFailed.Store(false)
	lag := float64(scored-plan.end) / sampleRate
	logging.Log("transcribe: pass ok (%dms, sent=%.1fs, speech gate, lag=%.1fs) -> %q", dur.Milliseconds(), sentSec, lag, result)

	s.stateMu.Lock()
	if gen0 != s.gen {
		s.stateMu.Unlock()
		return
	}
	s.gateStats.passes++
	s.gateStats.sentSamples += plan.end - plan.start
	s.gateStats.skippedSamples += plan.start - from
	s.gateStats.serverTime += dur
	if s.locked != "" && result != "" {
		s.locked += " "
	}
	s.locked += result
	s.lockedN = plan.end
	snap := s.snapshot()
	s.stateMu.Unlock()
	s.gate.Drop((plan.end - s.gateParams.prePad) / vad.FrameSamples)
	s.trimPCM(plan.end)
	snap.PassText = result
	snap.PassStartSample = plan.start
	snap.PassEndSample = plan.end
	s.emit(snap)
}

func (s *Session) snapshotRange(start, end int) []byte {
	s.pcmMu.Lock()
	defer s.pcmMu.Unlock()
	a, b := max(0, start-s.pcmBase)*bytesPerSample, min((end-s.pcmBase)*bytesPerSample, len(s.pcm))
	if a >= b {
		return nil
	}
	out := make([]byte, b-a)
	copy(out, s.pcm[a:b])
	return out
}
