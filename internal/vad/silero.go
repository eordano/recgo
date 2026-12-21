// Package vad runs the Silero voice activity detector in pure Go, from the
// whisper.cpp ggml export of the model (ggml-silero-v6.2.0.bin), so no
// binary that links it needs cgo or onnxruntime.
package vad

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
)

const (
	SampleRate = 16000
	// FrameSamples is the window Silero scores at 16 kHz: 32 ms.
	FrameSamples   = 512
	contextSamples = 64
	stftHop        = 128
	stftWindow     = 256
	stftBins       = 129
	stftFrames     = 4
	hidden         = 128
)

type conv struct {
	w       []float32 // [out][in][3]
	b       []float32
	in, out int
	stride  int
}

// Model holds the weights; it is read-only and shared by any number of
// Streams.
type Model struct {
	Version string
	stft    []float32 // [2*stftBins][stftWindow]
	enc     [4]conv
	wih     []float32 // [4*hidden][hidden]
	whh     []float32
	bias    []float32 // bih+bhh, [4*hidden]
	outW    []float32 // [hidden]
	outB    float32
}

// Load reads a whisper.cpp ggml Silero export.
func Load(path string) (*Model, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	m, err := parse(bufio.NewReaderSize(f, 1<<16))
	if err != nil {
		return nil, fmt.Errorf("vad: %s: %w", path, err)
	}
	return m, nil
}

func parse(r io.Reader) (*Model, error) {
	i32 := func() (int, error) {
		var v int32
		err := binary.Read(r, binary.LittleEndian, &v)
		return int(v), err
	}
	magic, err := i32()
	if err != nil || magic != 0x67676d6c {
		return nil, fmt.Errorf("not a ggml file")
	}
	n, err := i32()
	if err != nil || n <= 0 || n > 64 {
		return nil, fmt.Errorf("bad model type length")
	}
	kind := make([]byte, n)
	if _, err := io.ReadFull(r, kind); err != nil {
		return nil, err
	}
	if string(kind) != "silero-16k" {
		return nil, fmt.Errorf("model type %q, want silero-16k", kind)
	}
	hp := make([]int, 3+2+1+4*3+2+2)
	for i := range hp {
		if hp[i], err = i32(); err != nil {
			return nil, err
		}
	}
	m := &Model{Version: fmt.Sprintf("%d.%d.%d", hp[0], hp[1], hp[2])}
	if hp[3] != FrameSamples || hp[4] != contextSamples || hp[5] != 4 {
		return nil, fmt.Errorf("unsupported window %d context %d layers %d", hp[3], hp[4], hp[5])
	}
	strides := [4]int{1, 2, 2, 1}
	for l := 0; l < 4; l++ {
		in, out, k := hp[6+3*l], hp[7+3*l], hp[8+3*l]
		if k != 3 {
			return nil, fmt.Errorf("encoder %d kernel %d", l, k)
		}
		m.enc[l] = conv{in: in, out: out, stride: strides[l]}
	}
	if m.enc[0].in != stftBins || m.enc[3].out != hidden || hp[18] != hidden || hp[19] != hidden {
		return nil, fmt.Errorf("unsupported layer sizes")
	}
	tensors := map[string][]float32{}
	for {
		nd, err := i32()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		nameLen, err := i32()
		if err != nil {
			return nil, err
		}
		ftype, err := i32()
		if err != nil {
			return nil, err
		}
		count := 1
		for d := 0; d < nd; d++ {
			v, err := i32()
			if err != nil {
				return nil, err
			}
			count *= v
		}
		name := make([]byte, nameLen)
		if _, err := io.ReadFull(r, name); err != nil {
			return nil, err
		}
		data := make([]float32, count)
		switch ftype {
		case 0:
			if err := binary.Read(r, binary.LittleEndian, data); err != nil {
				return nil, err
			}
		case 1:
			raw := make([]uint16, count)
			if err := binary.Read(r, binary.LittleEndian, raw); err != nil {
				return nil, err
			}
			for i, h := range raw {
				data[i] = halfToFloat(h)
			}
		default:
			return nil, fmt.Errorf("tensor %s: type %d", name, ftype)
		}
		tensors[string(name)] = data
	}
	take := func(name string, want int) ([]float32, error) {
		t, ok := tensors["_model."+name]
		if !ok {
			return nil, fmt.Errorf("missing tensor %s", name)
		}
		if len(t) != want {
			return nil, fmt.Errorf("tensor %s has %d values, want %d", name, len(t), want)
		}
		return t, nil
	}
	if m.stft, err = take("stft.forward_basis_buffer", 2*stftBins*stftWindow); err != nil {
		return nil, err
	}
	for l := range m.enc {
		c := &m.enc[l]
		if c.w, err = take(fmt.Sprintf("encoder.%d.reparam_conv.weight", l), c.out*c.in*3); err != nil {
			return nil, err
		}
		if c.b, err = take(fmt.Sprintf("encoder.%d.reparam_conv.bias", l), c.out); err != nil {
			return nil, err
		}
	}
	if m.wih, err = take("decoder.rnn.weight_ih", 4*hidden*hidden); err != nil {
		return nil, err
	}
	if m.whh, err = take("decoder.rnn.weight_hh", 4*hidden*hidden); err != nil {
		return nil, err
	}
	bih, err := take("decoder.rnn.bias_ih", 4*hidden)
	if err != nil {
		return nil, err
	}
	bhh, err := take("decoder.rnn.bias_hh", 4*hidden)
	if err != nil {
		return nil, err
	}
	m.bias = make([]float32, 4*hidden)
	for i := range m.bias {
		m.bias[i] = bih[i] + bhh[i]
	}
	if m.outW, err = take("decoder.decoder.2.weight", hidden); err != nil {
		return nil, err
	}
	ob, err := take("decoder.decoder.2.bias", 1)
	if err != nil {
		return nil, err
	}
	m.outB = ob[0]
	return m, nil
}

func halfToFloat(h uint16) float32 {
	sign := uint32(h>>15) << 31
	exp := uint32(h>>10) & 0x1f
	frac := uint32(h) & 0x3ff
	switch {
	case exp == 0 && frac == 0:
		return math.Float32frombits(sign)
	case exp == 0:
		for frac&0x400 == 0 {
			frac <<= 1
			exp--
		}
		exp++
		frac &= 0x3ff
	case exp == 0x1f:
		return math.Float32frombits(sign | 0x7f800000 | frac<<13)
	}
	return math.Float32frombits(sign | (exp+112)<<23 | frac<<13)
}

// Stream scores consecutive 512-sample frames, carrying the LSTM state and
// the 64-sample context across calls the way Silero's own streaming wrapper
// does. It is not safe for concurrent use.
type Stream struct {
	m      *Model
	h, c   [hidden]float32
	ctx    [contextSamples]float32
	padded [contextSamples + FrameSamples + contextSamples]float32
	spec   [2 * stftBins * stftFrames]float32
	mag    [stftBins * stftFrames]float32
	a, b   [hidden * stftFrames]float32
	gates  [4 * hidden]float32
}

func (m *Model) NewStream() *Stream { return &Stream{m: m} }

func (s *Stream) Reset() {
	s.h, s.c, s.ctx = [hidden]float32{}, [hidden]float32{}, [contextSamples]float32{}
}

// Prob returns the speech probability of one frame of FrameSamples samples
// scaled to [-1, 1].
func (s *Stream) Prob(frame []float32) float32 {
	m := s.m
	n := contextSamples + FrameSamples
	copy(s.padded[:contextSamples], s.ctx[:])
	copy(s.padded[contextSamples:n], frame[:FrameSamples])
	for j := 0; j < contextSamples; j++ {
		s.padded[n+j] = s.padded[n-2-j]
	}
	copy(s.ctx[:], frame[FrameSamples-contextSamples:FrameSamples])

	w0, w1, w2, w3 := s.padded[0:stftWindow], s.padded[stftHop:stftHop+stftWindow],
		s.padded[2*stftHop:2*stftHop+stftWindow], s.padded[3*stftHop:3*stftHop+stftWindow]
	for ch := 0; ch < 2*stftBins; ch++ {
		basis := m.stft[ch*stftWindow : (ch+1)*stftWindow]
		var a0, a1, a2, a3 float32
		for k, w := range basis {
			a0 += w * w0[k]
			a1 += w * w1[k]
			a2 += w * w2[k]
			a3 += w * w3[k]
		}
		s.spec[ch*stftFrames], s.spec[ch*stftFrames+1], s.spec[ch*stftFrames+2], s.spec[ch*stftFrames+3] = a0, a1, a2, a3
	}
	for i := 0; i < stftBins*stftFrames; i++ {
		re, im := s.spec[i], s.spec[stftBins*stftFrames+i]
		s.mag[i] = float32(math.Sqrt(float64(re*re + im*im)))
	}

	in, out, steps := s.mag[:], s.a[:], stftFrames
	for l := range m.enc {
		steps = convRelu(&m.enc[l], in, steps, out)
		in = out
		if l%2 == 0 {
			out = s.b[:]
		} else {
			out = s.a[:]
		}
	}
	x := in[:hidden] // steps == 1, so channel-major is the feature vector

	copy(s.gates[:], m.bias)
	for g := 0; g < 4*hidden; g++ {
		wi := m.wih[g*hidden : (g+1)*hidden]
		wh := m.whh[g*hidden : (g+1)*hidden]
		var acc float32
		for k := 0; k < hidden; k++ {
			acc += wi[k]*x[k] + wh[k]*s.h[k]
		}
		s.gates[g] += acc
	}
	var logit float32 = m.outB
	for k := 0; k < hidden; k++ {
		i := sigmoid(s.gates[k])
		f := sigmoid(s.gates[hidden+k])
		g := float32(math.Tanh(float64(s.gates[2*hidden+k])))
		o := sigmoid(s.gates[3*hidden+k])
		s.c[k] = f*s.c[k] + i*g
		s.h[k] = o * float32(math.Tanh(float64(s.c[k])))
		if s.h[k] > 0 {
			logit += m.outW[k] * s.h[k]
		}
	}
	return sigmoid(logit)
}

// convRelu is a kernel-3, padding-1 conv1d plus ReLU over channel-major
// input [c.in][steps]; it returns the output step count.
func convRelu(c *conv, in []float32, steps int, out []float32) int {
	outSteps := (steps-1)/c.stride + 1
	out = out[:c.out*outSteps]
	for o := 0; o < c.out; o++ {
		acc := out[o*outSteps : (o+1)*outSteps]
		for t := range acc {
			acc[t] = c.b[o]
		}
		ws := c.w[o*c.in*3 : (o+1)*c.in*3]
		for i := 0; i < c.in; i++ {
			w0, w1, w2 := ws[3*i], ws[3*i+1], ws[3*i+2]
			row := in[i*steps : (i+1)*steps]
			for t := range acc {
				p := t * c.stride
				v := w1 * row[p]
				if p > 0 {
					v += w0 * row[p-1]
				}
				if p+1 < steps {
					v += w2 * row[p+1]
				}
				acc[t] += v
			}
		}
		for t, v := range acc {
			if v < 0 {
				acc[t] = 0
			}
		}
	}
	return outSteps
}

func sigmoid(x float32) float32 { return float32(1 / (1 + math.Exp(-float64(x)))) }

// Discover finds a ggml Silero export: $RECGO_VAD_MODEL, else the newest
// ggml-silero-*.bin in recgo's model directories.
func Discover() string {
	if p := os.Getenv("RECGO_VAD_MODEL"); p != "" {
		return p
	}
	var dirs []string
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		dirs = append(dirs, filepath.Join(d, "recgo", "models"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "share", "recgo", "models"),
			filepath.Join(home, ".local", "share", "whisper"), filepath.Join(home, "models"))
	}
	for _, d := range dirs {
		matches, _ := filepath.Glob(filepath.Join(d, "ggml-silero*.bin"))
		if len(matches) > 0 {
			sort.Strings(matches)
			return matches[len(matches)-1]
		}
	}
	return ""
}
