package screencast

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// RECGO_GST_E2E=1 go test ./internal/screencast -run VideoPipeline -v
//
// Runs the real pipeline with a test pattern in place of the portal stream:
// needs gst-launch-1.0 and gst-inspect-1.0 with base, good and an encoder.
func TestVideoPipelineRecordsAndFinalizes(t *testing.T) {
	if os.Getenv("RECGO_GST_E2E") == "" {
		t.Skip("set RECGO_GST_E2E=1 with gst-launch-1.0 on PATH")
	}
	encoder, err := pickVideoEncoder("gst-launch-1.0")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	frames := filepath.Join(dir, ".frames")
	if err := os.MkdirAll(frames, 0o700); err != nil {
		t.Fatal(err)
	}
	o := PumpOptions{Dir: frames, VideoPath: filepath.Join(dir, "video.mkv")}
	desc := pumpPipeline(3, 42, o, encoder)
	const src = "pipewiresrc fd=3 path=42 do-timestamp=true"
	if !strings.HasPrefix(desc, src) {
		t.Fatalf("unexpected source in %s", desc)
	}
	desc = "videotestsrc is-live=true ! video/x-raw,width=1920,height=1080,framerate=30/1" + strings.TrimPrefix(desc, src)

	start := time.Now()
	p := &Pump{
		dir: frames, window: 20_000, videoPath: o.VideoPath,
		now:  func() float64 { return float64(time.Since(start).Microseconds()) / 1000 },
		seen: map[string]bool{}, done: make(chan struct{}),
	}
	if err := p.launch("gst-launch-1.0", append([]string{"-e"}, strings.Fields(desc)...), nil, 25*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * time.Second)
	shots := p.Count()
	stopping := time.Now()
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(stopping); took > 4*time.Second {
		t.Errorf("stop took %s: the pipeline did not end on the interrupt", took)
	}
	if shots < 10 {
		t.Errorf("%d screenshots in 4s beside the encoder; stderr: %s", shots, p.stderr.String())
	}
	path, at, note := p.Video()
	if path == "" {
		t.Fatalf("no video: %s; stderr: %s", note, p.stderr.String())
	}
	if at <= 0 || at > 3000 {
		t.Errorf("video anchored at %.0fms", at)
	}
	if probe, err := exec.LookPath("ffprobe"); err == nil {
		out, err := exec.Command(probe, "-v", "error", "-show_entries", "format=duration",
			"-of", "csv=p=0", path).Output()
		dur := strings.TrimSpace(string(out))
		if err != nil || dur == "" || dur == "N/A" {
			t.Errorf("the file has no duration, so it was not finalized: %q %v", dur, err)
		}
		t.Logf("%s, %s s, first frame at %.0f ms, %d screenshots", encoder, dur, at, shots)
	}
}
