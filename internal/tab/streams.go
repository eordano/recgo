package tab

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eordano/recgo/internal/audio"
	"github.com/eordano/recgo/internal/config"
	"github.com/eordano/recgo/internal/proc"
)

// AudioStreamSpec describes one independent audio capture stream.
type AudioStreamSpec struct {
	ID            string
	Device        string
	Role          string // operator | media | peer | ambient
	STT           string // realtime | local | remote | off
	TriggersAgent bool
	Record        bool
}

// StreamInfo is the live public view of a stream broadcast over Portal.
type StreamInfo struct {
	ID            string `json:"id"`
	Device        string `json:"device"`
	Role          string `json:"role"`
	STT           string `json:"stt"`
	TriggersAgent bool   `json:"triggers_agent"`
	Record        bool   `json:"record"`
	Muted         bool   `json:"muted"`
}

var safeStreamIDRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func sanitizeStreamID(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = safeStreamIDRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-.")
	if s == "" {
		return "stream"
	}
	return s
}

// ParseAudioStreamFlag parses a repeatable --audio-stream value:
//   id=vlc,device=app:vlc,role=media,stt=realtime,triggers=false,record=true
// Defaults: role=media, stt=realtime, triggers=(role=="operator"), record=true.
func ParseAudioStreamFlag(raw string) (AudioStreamSpec, error) {
	spec := AudioStreamSpec{
		Role:   "media",
		STT:    "realtime",
		Record: true,
	}
	triggersSet := false
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			if spec.Device == "" {
				spec.Device = part
				continue
			}
			return spec, fmt.Errorf("invalid --audio-stream token %q (want key=value)", part)
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch k {
		case "id", "name":
			spec.ID = sanitizeStreamID(v)
		case "device", "dev", "src":
			spec.Device = v
		case "role":
			switch strings.ToLower(v) {
			case "operator", "media", "peer", "ambient":
				spec.Role = strings.ToLower(v)
			default:
				return spec, fmt.Errorf("invalid stream role %q (want operator|media|peer|ambient)", v)
			}
		case "stt":
			switch strings.ToLower(v) {
			case "realtime", "local", "remote", "off", "none":
				if strings.ToLower(v) == "none" {
					spec.STT = "off"
				} else {
					spec.STT = strings.ToLower(v)
				}
			default:
				return spec, fmt.Errorf("invalid stream stt %q (want realtime|local|remote|off)", v)
			}
		case "triggers", "triggers_agent", "trigger":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return spec, fmt.Errorf("invalid triggers=%q: %w", v, err)
			}
			spec.TriggersAgent = b
			triggersSet = true
		case "record":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return spec, fmt.Errorf("invalid record=%q: %w", v, err)
			}
			spec.Record = b
		default:
			return spec, fmt.Errorf("unknown --audio-stream key %q", k)
		}
	}
	if spec.Device == "" {
		return spec, fmt.Errorf("--audio-stream requires device=<source|monitor|app:name>")
	}
	if !triggersSet {
		spec.TriggersAgent = spec.Role == "operator"
	}
	if spec.ID == "" {
		base := strings.TrimPrefix(spec.Device, "app:")
		spec.ID = sanitizeStreamID(base)
	}
	return spec, nil
}

// MergeAudioStreams combines [[audio.streams]] from config.toml with CLI --audio-stream flags.
// CLI flags with the same ID override config entries.
func MergeAudioStreams(cfgStreams []config.AudioStreamConfig, flagSpecs []string) ([]AudioStreamSpec, error) {
	byID := map[string]int{}
	var out []AudioStreamSpec
	add := func(s AudioStreamSpec) {
		if idx, exists := byID[s.ID]; exists {
			out[idx] = s
			return
		}
		byID[s.ID] = len(out)
		out = append(out, s)
	}
	for _, c := range cfgStreams {
		if strings.TrimSpace(c.Device) == "" {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(c.Role))
		if role == "" {
			role = "media"
		}
		stt := strings.ToLower(strings.TrimSpace(c.STT))
		if stt == "" {
			stt = "realtime"
		}
		trig := role == "operator"
		if c.TriggersAgent != nil {
			trig = *c.TriggersAgent
		}
		rec := true
		if c.Record != nil {
			rec = *c.Record
		}
		id := sanitizeStreamID(FirstNonEmpty(c.ID, strings.TrimPrefix(c.Device, "app:")))
		add(AudioStreamSpec{ID: id, Device: c.Device, Role: role, STT: stt, TriggersAgent: trig, Record: rec})
	}
	for _, raw := range flagSpecs {
		s, err := ParseAudioStreamFlag(raw)
		if err != nil {
			return nil, err
		}
		add(s)
	}
	return out, nil
}

// PCMLevel returns normalized 0..1 RMS and peak amplitude for 16-bit little-endian PCM.
func PCMLevel(pcm []byte) (rms, peak float32) {
	n := len(pcm) / 2
	if n == 0 {
		return 0, 0
	}
	var sum float64
	var pk float64
	for i := 0; i < n; i++ {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[2*i:]))) / 32768.0
		a := math.Abs(s)
		if a > pk {
			pk = a
		}
		sum += s * s
	}
	return float32(math.Sqrt(sum / float64(n))), float32(pk)
}

// ResolveStreamDevice maps default, monitor, or app:<name> to a concrete capture device.
func ResolveStreamDevice(device string) (resolved, note string, err error) {
	d := strings.TrimSpace(device)
	switch {
	case d == "" || d == "default":
		dev, err := audio.DefaultMic()
		return dev, "", err
	case d == "monitor" || d == "system" || d == "default-monitor":
		mon, err := ResolveMonitor("default")
		return mon, "", err
	case strings.HasPrefix(d, "app:"):
		app := strings.TrimSpace(strings.TrimPrefix(d, "app:"))
		if runtime.GOOS == "linux" {
			if target, ok := findLinuxAppMonitor(app); ok {
				return target, fmt.Sprintf("matched PipeWire/Pulse sink for %s", app), nil
			}
		}
		mon, merr := ResolveMonitor("default")
		if merr != nil {
			return "", "", fmt.Errorf("app:%s: %w", app, merr)
		}
		return mon, fmt.Sprintf("app:%s not playing yet; falling back to default monitor %s", app, mon), nil
	default:
		return d, "", nil
	}
}

func findLinuxAppMonitor(app string) (string, bool) {
	out, err := exec.Command("pactl", "--format=json", "list", "sink-inputs").Output()
	if err != nil {
		return "", false
	}
	var inputs []struct {
		Sink       int               `json:"sink"`
		Properties map[string]string `json:"properties"`
	}
	if json.Unmarshal(out, &inputs) != nil {
		return "", false
	}
	needle := strings.ToLower(app)
	sinkIdx := -1
	for _, in := range inputs {
		for _, k := range []string{"application.process.binary", "application.name", "media.name", "node.name"} {
			if strings.Contains(strings.ToLower(in.Properties[k]), needle) {
				sinkIdx = in.Sink
				break
			}
		}
		if sinkIdx >= 0 {
			break
		}
	}
	if sinkIdx < 0 {
		return "", false
	}
	sinksOut, err := exec.Command("pactl", "--format=json", "list", "sinks").Output()
	if err != nil {
		return "", false
	}
	var sinks []struct {
		Index         int    `json:"index"`
		MonitorSource string `json:"monitor_source"`
	}
	if json.Unmarshal(sinksOut, &sinks) != nil {
		return "", false
	}
	for _, s := range sinks {
		if s.Index == sinkIdx && s.MonitorSource != "" {
			return s.MonitorSource, true
		}
	}
	return "", false
}

// ExtraStream captures one secondary audio stream (e.g. app:vlc media track or peer audio).
type ExtraStream struct {
	Spec     AudioStreamSpec
	Resolved string
	cmd      *exec.Cmd
	rawPath  string
	wavPath  string
	muted    atomic.Bool
	done     chan struct{}
	tap      func([]byte)
	onLevel  func(id string, rms, peak float32)
}

func StartExtraStream(spec AudioStreamSpec, outDir, ffmpegBin string, tap func([]byte), onLevel func(string, float32, float32)) (*ExtraStream, string, error) {
	if ffmpegBin == "" {
		ffmpegBin = "ffmpeg"
	}
	resolved, note, err := ResolveStreamDevice(spec.Device)
	if err != nil {
		return nil, note, err
	}
	es := &ExtraStream{
		Spec:     spec,
		Resolved: resolved,
		rawPath:  filepath.Join(outDir, fmt.Sprintf("stream-%s.pcm", spec.ID)),
		wavPath:  filepath.Join(outDir, fmt.Sprintf("stream-%s.wav", spec.ID)),
		done:     make(chan struct{}),
		tap:      tap,
		onLevel:  onLevel,
	}
	es.cmd = exec.Command(ffmpegBin, micFFmpegArgs(resolved, "")...)
	proc.Detach(es.cmd)
	stdout, err := es.cmd.StdoutPipe()
	if err != nil {
		return nil, note, err
	}
	stderr, err := es.cmd.StderrPipe()
	if err != nil {
		return nil, note, err
	}
	if err := es.cmd.Start(); err != nil {
		return nil, note, fmt.Errorf("start stream %s: %w", spec.ID, err)
	}
	var raw *os.File
	if spec.Record {
		raw, err = os.OpenFile(es.rawPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, sessionFileMode)
		if err != nil {
			_ = es.cmd.Process.Kill()
			return nil, note, err
		}
	}
	go io.Copy(io.Discard, stderr)
	go func() {
		defer close(es.done)
		if raw != nil {
			defer raw.Close()
		}
		buf := make([]byte, 8<<10)
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				chunk := append([]byte(nil), buf[:n]...)
				if es.muted.Load() {
					clear(chunk)
				}
				if raw != nil {
					_, _ = raw.Write(chunk)
				}
				if es.onLevel != nil {
					rms, pk := PCMLevel(chunk)
					es.onLevel(spec.ID, rms, pk)
				}
				if es.tap != nil && !es.muted.Load() {
					es.tap(chunk)
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return es, note, nil
}

func (es *ExtraStream) SetMuted(m bool) {
	if es != nil {
		es.muted.Store(m)
	}
}

func (es *ExtraStream) Muted() bool {
	if es == nil {
		return false
	}
	return es.muted.Load()
}

func (es *ExtraStream) Info() StreamInfo {
	return StreamInfo{
		ID:            es.Spec.ID,
		Device:        es.Resolved,
		Role:          es.Spec.Role,
		STT:           es.Spec.STT,
		TriggersAgent: es.Spec.TriggersAgent,
		Record:        es.Spec.Record,
		Muted:         es.Muted(),
	}
}

func (es *ExtraStream) Stop(keepRaw bool) StreamRecord {
	rec := StreamRecord{
		ID:            es.Spec.ID,
		Device:        es.Resolved,
		Role:          es.Spec.Role,
		STT:           es.Spec.STT,
		TriggersAgent: es.Spec.TriggersAgent,
	}
	if es == nil {
		return rec
	}
	if es.cmd != nil && es.cmd.Process != nil {
		_ = proc.Interrupt(es.cmd.Process)
		select {
		case <-es.done:
		case <-time.After(3 * time.Second):
			_ = es.cmd.Process.Kill()
			<-es.done
		}
		_ = es.cmd.Wait()
	}
	if es.Spec.Record {
		if st, err := os.Stat(es.rawPath); err == nil && st.Size() > 0 {
			if writeWAV(es.rawPath, es.wavPath, st.Size()) == nil {
				rec.File = filepath.Base(es.wavPath)
			}
		}
		if !keepRaw {
			_ = os.Remove(es.rawPath)
		}
	}
	return rec
}

// LevelAggregator throttles per-stream VU levels to ~15 Hz for the HUD.
type LevelAggregator struct {
	mu     sync.Mutex
	latest map[string]AudioLevel
	stop   chan struct{}
	done   chan struct{}
}

func StartLevelAggregator(interval time.Duration, emit func(map[string]AudioLevel)) *LevelAggregator {
	if interval <= 0 {
		interval = 66 * time.Millisecond
	}
	a := &LevelAggregator{
		latest: map[string]AudioLevel{},
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go func() {
		defer close(a.done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-a.stop:
				return
			case <-t.C:
				a.mu.Lock()
				if len(a.latest) == 0 {
					a.mu.Unlock()
					continue
				}
				snap := make(map[string]AudioLevel, len(a.latest))
				for k, v := range a.latest {
					snap[k] = v
				}
				clear(a.latest)
				a.mu.Unlock()
				emit(snap)
			}
		}
	}()
	return a
}

func (a *LevelAggregator) Update(id string, rms, peak float32) {
	if a == nil {
		return
	}
	a.mu.Lock()
	cur := a.latest[id]
	if rms > cur.RMS {
		cur.RMS = rms
	}
	if peak > cur.Peak {
		cur.Peak = peak
	}
	a.latest[id] = cur
	a.mu.Unlock()
}

func (a *LevelAggregator) Stop() {
	if a == nil {
		return
	}
	select {
	case <-a.stop:
	default:
		close(a.stop)
	}
	<-a.done
}
