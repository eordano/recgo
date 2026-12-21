package transcribe

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/eordano/recgo/internal/logging"
)

const (
	realtimeRate     = 24000
	realtimeTick     = 100 * time.Millisecond
	realtimeMaxRetry = 10 * time.Second
)

var (
	realtimePingInterval = 30 * time.Second
	realtimePingTimeout  = 10 * time.Second
)

// RealtimeURL turns an OpenAI-compatible base URL into the websocket of its
// realtime lane: https://host/v1 -> wss://host/v1/realtime?intent=transcription.
func RealtimeURL(endpoint string) (string, error) {
	u, err := url.Parse(strings.TrimRight(endpoint, "/"))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("realtime: unsupported endpoint scheme %q", u.Scheme)
	}
	if !strings.HasSuffix(u.Path, "/realtime") {
		u.Path = strings.TrimRight(u.Path, "/") + "/realtime"
	}
	q := u.Query()
	if q.Get("intent") == "" {
		q.Set("intent", "transcription")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// mergeSessionExtra folds RECGO_REALTIME_SESSION (a JSON object) into the
// session.update one level deep, so a server option such as
// turn_detection.early_final_ms can be tried without a rebuild.
func mergeSessionExtra(sess map[string]any, raw string) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var extra map[string]any
	if err := json.Unmarshal([]byte(raw), &extra); err != nil {
		return fmt.Errorf("RECGO_REALTIME_SESSION: %w", err)
	}
	for k, v := range extra {
		if sub, ok := v.(map[string]any); ok {
			if cur, ok := sess[k].(map[string]any); ok {
				for sk, sv := range sub {
					cur[sk] = sv
				}
				continue
			}
		}
		sess[k] = v
	}
	return nil
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// usesRealtime: an endpoint streams over its realtime websocket unless the
// chunked lane is asked for. The server runs Silero there, so silence never
// reaches the recogniser, and partials arrive while the person speaks; an
// endpoint without the websocket drops the session to the chunked lane.
func (c Config) usesRealtime() bool {
	return c.Endpoint != "" && (c.Realtime || !c.Chunked)
}

// errNoRealtime is a websocket handshake the endpoint answered with a plain
// HTTP status: it has no realtime route.
type errNoRealtime struct{ err error }

func (e errNoRealtime) Error() string { return e.err.Error() }

const realtimeFallbackAfter = 3

func (s *Session) realtimeLoop() {
	backoff := time.Second
	failures := 0
	for s.ctx.Err() == nil {
		started := time.Now()
		err := s.realtimeOnce()
		if s.ctx.Err() != nil {
			return
		}
		if time.Since(started) >= realtimeMaxRetry {
			backoff = time.Second
		}
		if err != nil && !s.rtConnected.Load() {
			failures++
			_, refused := err.(errNoRealtime)
			if refused || failures >= realtimeFallbackAfter {
				logging.Log("transcribe: realtime unavailable (%v), using the chunked lane", err)
				s.transcribeLoop()
				return
			}
		}
		if err != nil {
			logging.Log("transcribe: realtime: %v", err)
			if s.passFailed.CompareAndSwap(false, true) {
				s.emit(State{Err: fmt.Errorf("live transcription (realtime) failed: %w", err)})
			}
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < realtimeMaxRetry {
			backoff *= 2
		}
	}
}

type realtimeEvent struct {
	Type         string           `json:"type"`
	ItemID       string           `json:"item_id"`
	Delta        string           `json:"delta"`
	Transcript   string           `json:"transcript"`
	Text         string           `json:"text"`
	AudioStartMs *float64         `json:"audio_start_ms"`
	AudioEndMs   *float64         `json:"audio_end_ms"`
	Error        json.RawMessage  `json:"error"`
	Speaker      *realtimeSpeaker `json:"speaker"`
}

// realtimeSpeaker is speaches' per-utterance speaker match against its voices
// workspace registry (cosine of the WeSpeaker embedding to a cluster centroid,
// only reported at or above the registry's link threshold).
type realtimeSpeaker struct {
	ID    string  `json:"id"`
	Name  *string `json:"name"`
	Score float64 `json:"score"`
}

func (r *realtimeSpeaker) label() string {
	if r == nil {
		return ""
	}
	if r.Name != nil && strings.TrimSpace(*r.Name) != "" {
		return strings.TrimSpace(*r.Name)
	}
	return r.ID
}

func (s *Session) realtimeOnce() error {
	target, err := RealtimeURL(s.cfg.Endpoint)
	if err != nil {
		return err
	}
	hdr := http.Header{}
	if s.cfg.APIKey != "" {
		hdr.Set("Authorization", "Bearer "+s.cfg.APIKey)
	}
	dctx, dcancel := context.WithTimeout(s.ctx, 10*time.Second)
	conn, resp, err := websocket.Dial(dctx, target, &websocket.DialOptions{HTTPHeader: hdr})
	dcancel()
	if err != nil {
		if resp != nil {
			return errNoRealtime{fmt.Errorf("dial %s: %v (http %d)", target, err, resp.StatusCode)}
		}
		return fmt.Errorf("dial %s: %w", target, err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(-1)
	s.rtConnected.Store(true)

	setup := map[string]any{
		"type": "session.update",
		"session": map[string]any{
			// Narration pauses mid-sentence; the upstream default (about half
			// a second of silence) chops it into fragments, so the turn waits
			// longer before it closes. RECGO_REALTIME_SILENCE_MS overrides.
			"turn_detection": map[string]any{
				"type": "server_vad", "create_response": false, "interrupt_response": false,
				"threshold": 0.5, "prefix_padding_ms": 300,
				"silence_duration_ms":       envInt("RECGO_REALTIME_SILENCE_MS", 900),
				"speculative_transcription": true,
			},
			"input_audio_format":  "pcm16",
			"output_audio_format": "pcm16",
		},
	}
	if s.cfg.Language != "" {
		// The realtime session takes the language (the decoder prompt only the batch passes do).
		setup["session"].(map[string]any)["input_audio_transcription"] = map[string]any{"language": s.cfg.Language}
	}
	if err := mergeSessionExtra(setup["session"].(map[string]any), os.Getenv("RECGO_REALTIME_SESSION")); err != nil {
		return err
	}
	if err := wsjson.Write(s.ctx, conn, setup); err != nil {
		return fmt.Errorf("session.update: %w", err)
	}
	logging.Log("transcribe: realtime connected to %s", target)

	// Audio recorded before this connection is not replayed: the server's
	// clock starts at this connection's first sample, so base maps its
	// millisecond offsets back onto the session's sample count.
	s.pcmMu.Lock()
	base := s.pcmBase + len(s.pcm)/bytesPerSample
	s.pcmMu.Unlock()

	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	bgErr := make(chan error, 2)
	go func() {
		if err := s.realtimeSend(ctx, conn, base); err != nil {
			bgErr <- err
			cancel()
		}
	}()
	go func() {
		if err := realtimePing(ctx, conn); err != nil {
			bgErr <- err
			cancel()
		}
	}()

	partials := map[string]livePartial{}
	// Bounds are kept per item: the next utterance's speech_started often
	// arrives before the previous one's transcript completes.
	type bounds struct{ start, end int }
	utter := map[string]*bounds{}
	item := func(id string) *bounds {
		b := utter[id]
		if b == nil {
			b = &bounds{start: -1, end: -1}
			utter[id] = b
		}
		return b
	}
	for {
		select {
		case err := <-bgErr:
			return err
		default:
		}
		_, data, err := conn.Read(ctx)
		if err != nil {
			select {
			case berr := <-bgErr:
				return berr
			default:
			}
			if s.ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("read: %w", err)
		}
		var ev realtimeEvent
		if json.Unmarshal(data, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "error":
			return fmt.Errorf("server error: %s", strings.TrimSpace(string(ev.Error)))
		case "input_audio_buffer.speech_started":
			item(ev.ItemID).start = s.realtimePos(base, ev.AudioStartMs)
		case "input_audio_buffer.speech_stopped":
			item(ev.ItemID).end = s.realtimePos(base, ev.AudioEndMs)
		case "input_audio_buffer.partial_transcription",
			"input_audio_buffer.speculative_transcription",
			"conversation.item.input_audio_transcription.delta":
			next, changed := partials[ev.ItemID].apply(ev)
			if !changed {
				continue
			}
			partials[ev.ItemID] = next
			said := next.text
			if strings.TrimSpace(said) != "" {
				s.stateMu.RLock()
				st := State{Locked: s.locked, Fast: said}
				s.stateMu.RUnlock()
				s.emit(st)
			}
		case "conversation.item.input_audio_transcription.completed":
			delete(partials, ev.ItemID)
			said := strings.TrimSpace(ev.Transcript)
			if said == "" {
				continue
			}
			b := item(ev.ItemID)
			delete(utter, ev.ItemID)
			end := b.end
			if end < 0 {
				end = s.realtimePos(base, nil)
			}
			start := b.start
			if start < 0 || start > end {
				start = end
			}
			s.stateMu.Lock()
			if s.locked != "" {
				s.locked += " "
			}
			s.locked += said
			st := State{Locked: s.locked, PassText: said, PassStartSample: start, PassEndSample: end,
				Speaker: ev.Speaker.label()}
			if ev.Speaker != nil {
				st.SpeakerScore = ev.Speaker.Score
			}
			s.stateMu.Unlock()
			s.passFailed.Store(false)
			logging.Log("transcribe: realtime heard %q [%d..%d] speaker=%q", said, start, end, st.Speaker)
			s.emit(st)
		}
	}
}

// realtimePos maps a server millisecond offset (relative to this connection's
// audio) onto the session's 16 kHz sample index; without one it is the send
// position.
func (s *Session) realtimePos(base int, ms *float64) int {
	if ms != nil {
		return base + int(*ms*float64(sampleRate)/1000)
	}
	s.pcmMu.Lock()
	defer s.pcmMu.Unlock()
	return s.rtSent
}

func realtimePing(ctx context.Context, conn *websocket.Conn) error {
	ticker := time.NewTicker(realtimePingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		pctx, pcancel := context.WithTimeout(ctx, realtimePingTimeout)
		err := conn.Ping(pctx)
		pcancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("ping: %w", err)
		}
	}
}

func (s *Session) realtimeSend(ctx context.Context, conn *websocket.Conn, base int) error {
	ticker := time.NewTicker(realtimeTick)
	defer ticker.Stop()
	s.pcmMu.Lock()
	s.rtSent = base
	s.pcmMu.Unlock()
	var carry int16
	haveCarry := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		s.pcmMu.Lock()
		from := max(0, s.rtSent-s.pcmBase) * bytesPerSample
		var chunk []byte
		if from < len(s.pcm) {
			chunk = make([]byte, len(s.pcm)-from)
			copy(chunk, s.pcm[from:])
			s.rtSent = s.pcmBase + len(s.pcm)/bytesPerSample
		}
		sent := s.rtSent
		s.pcmMu.Unlock()
		s.trimPCM(sent)
		if len(chunk) < bytesPerSample {
			continue
		}
		out := upsample16to24(chunk, &carry, &haveCarry)
		msg := map[string]string{
			"type":  "input_audio_buffer.append",
			"audio": base64.StdEncoding.EncodeToString(out),
		}
		wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
		err := wsjson.Write(wctx, conn, msg)
		wcancel()
		if err != nil {
			return fmt.Errorf("append: %w", err)
		}
	}
}

// upsample16to24 linearly interpolates 16 kHz s16le mono to 24 kHz. carry
// keeps the previous chunk's last sample so chunk boundaries stay smooth.
func upsample16to24(in []byte, carry *int16, haveCarry *bool) []byte {
	n := len(in) / bytesPerSample
	samples := make([]int16, 0, n+1)
	if *haveCarry {
		samples = append(samples, *carry)
	}
	for i := 0; i < n; i++ {
		samples = append(samples, int16(binary.LittleEndian.Uint16(in[i*2:])))
	}
	if len(samples) < 2 {
		if n > 0 {
			*carry = samples[len(samples)-1]
			*haveCarry = true
		}
		return nil
	}
	// Output sample j sits at input position j*2/3 within this window.
	total := (len(samples) - 1) * realtimeRate / sampleRate
	out := make([]byte, total*bytesPerSample)
	for j := 0; j < total; j++ {
		pos := float64(j) * float64(sampleRate) / float64(realtimeRate)
		i := int(pos)
		frac := pos - float64(i)
		a := float64(samples[i])
		b := a
		if i+1 < len(samples) {
			b = float64(samples[i+1])
		}
		v := a + (b-a)*frac
		binary.LittleEndian.PutUint16(out[j*2:], uint16(int16(v)))
	}
	*carry = samples[len(samples)-1]
	*haveCarry = true
	return out
}

// livePartial is the preview text of one item. speaches sends the whole preview and, from a
// streaming recogniser, the same words again as a delta: an item that has whole previews takes
// its text from those alone, or every agreed word shows twice.
type livePartial struct {
	text string
	full bool
}

func (p livePartial) apply(ev realtimeEvent) (livePartial, bool) {
	if strings.HasSuffix(ev.Type, ".delta") {
		if p.full {
			return p, false
		}
		return livePartial{text: p.text + ev.Delta}, true
	}
	said := ev.Transcript
	if said == "" {
		said = ev.Text
	}
	return livePartial{text: said, full: true}, true
}
