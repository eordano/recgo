package vad

import "encoding/binary"

// Segment is a run of speech in frames: [Start, End) once closed. While the
// speaker is still talking Open is set and End is the frame after the last
// one scored as speech so far.
type Segment struct {
	Start, End int
	Open       bool
}

// Gate scores 16 kHz s16le PCM as it arrives and turns Silero's per-frame
// probabilities into speech segments with hysteresis: a segment opens on a
// frame at or above On and closes once MinSilence frames in a row fall below
// Off. Probabilities and segments are kept until Drop discards them.
type Gate struct {
	On, Off    float32
	MinSilence int

	s       *Stream
	carry   []byte
	frame   [FrameSamples]float32
	scored  int
	base    int
	probs   []float32
	segs    []Segment
	quiet   int
	talking bool
}

// FramesFor converts milliseconds to whole frames, rounding up.
func FramesFor(ms int) int { return (ms*SampleRate/1000 + FrameSamples - 1) / FrameSamples }

// NewGate uses Silero's own defaults: on at 0.5, off at 0.35.
func (m *Model) NewGate(minSilenceMs int) *Gate {
	g := NewProbGate(minSilenceMs)
	g.s = m.NewStream()
	return g
}

// NewProbGate is a gate fed only through Observe, with no model.
func NewProbGate(minSilenceMs int) *Gate {
	return &Gate{On: 0.5, Off: 0.35, MinSilence: FramesFor(minSilenceMs)}
}

// Write scores every complete frame in pcm (plus bytes held from the last
// call) and returns how many frames it scored.
func (g *Gate) Write(pcm []byte) int {
	n := 0
	if len(g.carry) > 0 {
		need := 2*FrameSamples - len(g.carry)
		if len(pcm) < need {
			g.carry = append(g.carry, pcm...)
			return 0
		}
		g.carry = append(g.carry, pcm[:need]...)
		g.score(g.carry)
		pcm = pcm[need:]
		g.carry = g.carry[:0]
		n++
	}
	for len(pcm) >= 2*FrameSamples {
		g.score(pcm[:2*FrameSamples])
		pcm = pcm[2*FrameSamples:]
		n++
	}
	g.carry = append(g.carry, pcm...)
	return n
}

func (g *Gate) score(b []byte) {
	for i := range g.frame {
		g.frame[i] = float32(int16(binary.LittleEndian.Uint16(b[2*i:]))) / 32768
	}
	g.Observe(g.s.Prob(g.frame[:]))
}

// Observe applies one frame's speech probability; Write calls it for every
// frame it scores.
func (g *Gate) Observe(p float32) {
	idx := g.scored
	g.scored++
	g.probs = append(g.probs, p)
	switch {
	case !g.talking && p >= g.On:
		g.talking, g.quiet = true, 0
		g.segs = append(g.segs, Segment{Start: idx, End: idx + 1, Open: true})
	case g.talking && p >= g.Off:
		g.quiet = 0
		g.segs[len(g.segs)-1].End = idx + 1
	case g.talking:
		g.quiet++
		if g.quiet >= g.MinSilence {
			g.talking = false
			g.segs[len(g.segs)-1].Open = false
		}
	}
}

// Scored is the number of frames scored since the gate was made.
func (g *Gate) Scored() int { return g.scored }

// Segments are the kept segments, oldest first; the last may be open.
func (g *Gate) Segments() []Segment { return g.segs }

// Prob is the probability of an absolute frame index still kept, else 0.
func (g *Gate) Prob(frame int) float32 {
	if i := frame - g.base; i >= 0 && i < len(g.probs) {
		return g.probs[i]
	}
	return 0
}

// Drop forgets probabilities before frame and segments that end at or
// before it; an open segment is always kept.
func (g *Gate) Drop(frame int) {
	if frame > g.scored {
		frame = g.scored
	}
	if k := frame - g.base; k > 0 {
		g.probs = append(g.probs[:0], g.probs[k:]...)
		g.base = frame
	}
	i := 0
	for i < len(g.segs) && !g.segs[i].Open && g.segs[i].End <= frame {
		i++
	}
	g.segs = append(g.segs[:0], g.segs[i:]...)
}
