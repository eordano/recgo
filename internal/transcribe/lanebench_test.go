package transcribe

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestLaneBench replays a real recording through the live lanes at real
// time against a real endpoint and writes one JSON line per event, for
// comparing requests, server time, latency and text between lanes:
//
//	RECGO_LANE_BENCH_WAV=a.wav RECGO_LANE_BENCH_OUT=out.jsonl \
//	RECGO_LANE_BENCH_ENDPOINT=https://host/v1 LLM_API_KEY=... \
//	RECGO_LANE_BENCH_LANES=chunked,gated,realtime go test -run LaneBench -timeout 0
func TestLaneBench(t *testing.T) {
	wav, out, ep := os.Getenv("RECGO_LANE_BENCH_WAV"), os.Getenv("RECGO_LANE_BENCH_OUT"), os.Getenv("RECGO_LANE_BENCH_ENDPOINT")
	if wav == "" || out == "" || ep == "" {
		t.Skip("set RECGO_LANE_BENCH_WAV, RECGO_LANE_BENCH_OUT and RECGO_LANE_BENCH_ENDPOINT")
	}
	raw, err := os.ReadFile(wav)
	if err != nil {
		t.Fatal(err)
	}
	pcm := raw[44:]
	if s := os.Getenv("RECGO_LANE_BENCH_SECONDS"); s != "" {
		var sec int
		json.Unmarshal([]byte(s), &sec)
		if n := sec * sampleRate * bytesPerSample; n < len(pcm) {
			pcm = pcm[:n]
		}
	}
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var mu sync.Mutex
	enc := json.NewEncoder(f)
	t0 := time.Now()
	record := func(v map[string]any) {
		v["t"] = time.Since(t0).Seconds()
		mu.Lock()
		enc.Encode(v)
		mu.Unlock()
	}

	// A counting proxy in front of the HTTP endpoint: every request's
	// audio length and round trip.
	target, _ := url.Parse(strings.TrimRight(ep, "/"))
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		lane, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/v1")
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, target.String()+rest, strings.NewReader(string(body)))
		req.Header = r.Header.Clone()
		start := time.Now()
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		data, _ := io.ReadAll(res.Body)
		res.Body.Close()
		record(map[string]any{"lane": lane, "ev": "request", "ms": time.Since(start).Milliseconds(), "bytes": len(body), "status": res.StatusCode})
		w.WriteHeader(res.StatusCode)
		w.Write(data)
	}))
	defer proxy.Close()

	key := os.Getenv("LLM_API_KEY")
	lanes := strings.Split(os.Getenv("RECGO_LANE_BENCH_LANES"), ",")
	sessions := map[string]*Session{}
	var wg sync.WaitGroup
	for _, lane := range lanes {
		cfg := Config{Endpoint: proxy.URL + "/" + lane + "/v1", APIKey: key, Model: "whisper", Language: os.Getenv("RECGO_LANE_BENCH_LANGUAGE")}
		switch lane {
		case "chunked":
			cfg.VADModel, cfg.Chunked = "off", true
		case "gated":
			cfg.VADModel, cfg.Chunked = installedVAD, true
		case "realtime":
			cfg.Endpoint, cfg.Realtime = ep, true
		default:
			t.Fatalf("lane %q", lane)
		}
		s := NewFeed(context.Background(), cfg)
		if err := s.StartFeed(); err != nil {
			t.Fatal(err)
		}
		sessions[lane] = s
		wg.Add(1)
		go func(lane string, s *Session) {
			defer wg.Done()
			for st := range s.Updates() {
				ev := map[string]any{"lane": lane}
				switch {
				case st.Err != nil:
					ev["ev"], ev["err"] = "error", st.Err.Error()
				case st.PassText != "" || st.PassEndSample > 0:
					ev["ev"], ev["text"], ev["start"], ev["end"] = "final", st.PassText, st.PassStartSample, st.PassEndSample
				case st.Fast != "":
					ev["ev"], ev["text"] = "partial", st.Fast
				default:
					continue
				}
				record(ev)
			}
		}(lane, s)
	}
	step := sampleRate * bytesPerSample / 10
	tick := time.NewTicker(100 * time.Millisecond)
	for off := 0; off < len(pcm); off += step {
		<-tick.C
		end := min(off+step, len(pcm))
		for _, s := range sessions {
			s.Feed(pcm[off:end])
		}
		if off%(sampleRate*bytesPerSample) == 0 {
			record(map[string]any{"ev": "fed", "samples": end / bytesPerSample})
		}
	}
	tick.Stop()
	time.Sleep(8 * time.Second)
	for _, s := range sessions {
		s.Stop()
	}
	wg.Wait()
	record(map[string]any{"ev": "done", "samples": len(pcm) / bytesPerSample})
}
