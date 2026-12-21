package vad

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// testModel finds the ggml Silero export: $RECGO_VAD_MODEL, else the copy
// the desktop module installs. Tests that need it skip without it.
func testModel(t testing.TB) *Model {
	t.Helper()
	path := os.Getenv("RECGO_VAD_MODEL")
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".local/share/recgo/models/ggml-silero-v6.2.0.bin")
	}
	m, err := Load(path)
	if err != nil {
		t.Skipf("no Silero model: %v", err)
	}
	return m
}

func readPCM(t testing.TB, path string) []float32 {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 44 && string(raw[:4]) == "RIFF" {
		raw = raw[44:]
	}
	out := make([]float32, len(raw)/2)
	for i := range out {
		out[i] = float32(int16(binary.LittleEndian.Uint16(raw[2*i:]))) / 32768
	}
	return out
}

func readF32(t testing.TB, path string) []float32 {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]float32, len(raw)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
	}
	return out
}

func TestLoadV62(t *testing.T) {
	m := testModel(t)
	if m.Version != "6.2.0" {
		t.Logf("model version %s", m.Version)
	}
}

func TestHalfToFloat(t *testing.T) {
	for h, want := range map[uint16]float32{0x3c00: 1, 0xc000: -2, 0x0001: 5.960464477539063e-08, 0x7bff: 65504, 0x3555: 0.33325195} {
		if got := halfToFloat(h); got != want {
			t.Errorf("halfToFloat(%#x) = %g, want %g", h, got, want)
		}
	}
}

// TestSilenceScoresLow: digital silence and faint noise never read as speech.
func TestSilenceScoresLow(t *testing.T) {
	s := testModel(t).NewStream()
	frame := make([]float32, FrameSamples)
	seed := uint32(1)
	for i := 0; i < 200; i++ {
		for j := range frame {
			seed = seed*1664525 + 1013904223
			frame[j] = (float32(seed>>8)/float32(1<<24) - 0.5) * 0.002
		}
		if p := s.Prob(frame); p > 0.2 {
			t.Fatalf("frame %d: noise scored %.3f", i, p)
		}
	}
}

// TestMatchesONNX compares against probabilities onnxruntime computed with
// the official v6.2 ONNX export on the same audio, frame by frame:
// RECGO_VAD_WAV (16 kHz mono s16) and RECGO_VAD_REF (float32 per frame).
func TestMatchesONNX(t *testing.T) {
	wav, ref := os.Getenv("RECGO_VAD_WAV"), os.Getenv("RECGO_VAD_REF")
	if wav == "" || ref == "" {
		t.Skip("set RECGO_VAD_WAV and RECGO_VAD_REF")
	}
	s := testModel(t).NewStream()
	pcm, want := readPCM(t, wav), readF32(t, ref)
	var maxd, sum float64
	agree := 0
	n := 0
	for i := 0; i+FrameSamples <= len(pcm) && n < len(want); i += FrameSamples {
		p := float64(s.Prob(pcm[i : i+FrameSamples]))
		d := math.Abs(p - float64(want[n]))
		sum += d
		maxd = math.Max(maxd, d)
		if (p >= 0.5) == (want[n] >= 0.5) {
			agree++
		}
		n++
	}
	t.Logf("frames=%d max|d|=%.5f mean|d|=%.6f decision agreement=%.4f", n, maxd, sum/float64(n), float64(agree)/float64(n))
	if sum/float64(n) > 0.005 || float64(agree)/float64(n) < 0.995 {
		t.Fatalf("diverges from onnxruntime")
	}
}

func BenchmarkProb(b *testing.B) {
	s := testModel(b).NewStream()
	frame := make([]float32, FrameSamples)
	for i := range frame {
		frame[i] = float32(math.Sin(float64(i)*0.07)) * 0.3
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Prob(frame)
	}
}
