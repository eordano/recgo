package screencast

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/eordano/recgo/internal/proc"
)

type Frame struct {
	T    float64
	Path string
}

type Pump struct {
	dir    string
	cmd    *exec.Cmd
	now    func() float64
	window float64
	stderr strings.Builder

	videoPath string
	videoNote string

	mu     sync.Mutex
	first  float64
	any    bool
	frames []Frame
	seen   map[string]bool
	done   chan struct{}
	closed bool
}

type PumpOptions struct {
	Now          func() float64
	Dir          string
	WindowMs     float64
	FPS          int
	GstLaunch    string
	PollInterval time.Duration

	// VideoPath, when set, also encodes the stream to that Matroska file.
	// VideoFPS caps its frame rate (15 when zero); a still screen adds no
	// frames. VideoW and VideoH pin the encoded size, which a stream that
	// can be resized (a single window) needs: the muxer takes one size.
	VideoPath      string
	VideoFPS       int
	VideoW, VideoH int
}

// videoEncoders are tried in order; the first one this GStreamer has is
// used. x264 needs zerolatency: with its default lookahead the pipeline
// delivers no frame at all at 1080p once a second branch hangs off the tee.
var videoEncoders = []struct{ Element, Launch string }{
	{"x264enc", "x264enc speed-preset=ultrafast tune=zerolatency pass=qual quantizer=26 key-int-max=150"},
	{"vp8enc", "vp8enc deadline=1 cpu-used=8 threads=4 keyframe-max-dist=150"},
}

// pickVideoEncoder asks gst-inspect, found beside gst-launch, which encoder
// exists. A pipeline naming a missing element does not start, and then there
// would be no screenshots either, so an unknown answer means no video.
func pickVideoEncoder(gstLaunch string) (string, error) {
	base := filepath.Base(gstLaunch)
	if !strings.Contains(base, "gst-launch") {
		return "", fmt.Errorf("cannot find gst-inspect beside %s", gstLaunch)
	}
	inspect := strings.Replace(base, "gst-launch", "gst-inspect", 1)
	if strings.ContainsRune(gstLaunch, filepath.Separator) {
		inspect = filepath.Join(filepath.Dir(gstLaunch), inspect)
	}
	if _, err := exec.LookPath(inspect); err != nil {
		return "", fmt.Errorf("%s not found", inspect)
	}
	if exec.Command(inspect, "--exists", "matroskamux").Run() != nil {
		return "", fmt.Errorf("this GStreamer has no matroskamux (gst-plugins-good)")
	}
	for _, e := range videoEncoders {
		if exec.Command(inspect, "--exists", e.Element).Run() == nil {
			return e.Launch, nil
		}
	}
	return "", fmt.Errorf("this GStreamer has neither x264enc (gst-plugins-ugly) nor vp8enc (gst-plugins-good)")
}

// pumpPipeline is the gst-launch description. Without video it is the one
// PNG chain; with video a tee feeds both, each behind a queue, and the video
// queue drops frames rather than hold the screenshots back.
func pumpPipeline(fd int, node uint32, o PumpOptions, encoder string) string {
	rate := ""
	if o.FPS > 0 {
		rate = fmt.Sprintf("videorate ! video/x-raw,framerate=%d/1 ! ", o.FPS)
	}
	src := fmt.Sprintf("pipewiresrc fd=%d path=%d do-timestamp=true ! %s", fd, node, rate)
	png := fmt.Sprintf("videoconvert ! pngenc ! multifilesink location=%s/f%%06d.png", o.Dir)
	if o.VideoPath == "" || encoder == "" {
		return src + png
	}
	fps := o.VideoFPS
	if fps <= 0 {
		fps = 15
	}
	size := ""
	if o.VideoW > 0 && o.VideoH > 0 {
		size = fmt.Sprintf("videoscale ! video/x-raw,width=%d,height=%d ! ", o.VideoW, o.VideoH)
	}
	return src + "tee name=t t. ! queue ! " + png + " t. ! " +
		"queue leaky=downstream max-size-buffers=4 max-size-bytes=0 max-size-time=0 ! " +
		fmt.Sprintf("videorate drop-only=true max-rate=%d ! %svideoconvert ! %s ! matroskamux ! filesink location=%s",
			fps, size, encoder, o.VideoPath)
}

func StartPump(sess *Session, stream Stream, o PumpOptions) (*Pump, error) {
	if o.Now == nil {
		return nil, fmt.Errorf("PumpOptions.Now is required")
	}
	if o.Dir == "" {
		return nil, fmt.Errorf("PumpOptions.Dir is required")
	}
	if o.GstLaunch == "" {
		o.GstLaunch = "gst-launch-1.0"
	}
	if o.WindowMs == 0 {
		o.WindowMs = 20_000
	}
	if o.PollInterval == 0 {
		o.PollInterval = 25 * time.Millisecond
	}
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return nil, err
	}

	fd, err := sess.OpenPipeWireRemote()
	if err != nil {
		return nil, err
	}
	defer fd.Close()

	const childFD = 3

	p := &Pump{
		dir: o.Dir, now: o.Now, window: o.WindowMs,
		seen: map[string]bool{}, done: make(chan struct{}),
	}

	encoder := ""
	if o.VideoPath != "" {
		var err error
		if encoder, err = pickVideoEncoder(o.GstLaunch); err != nil {
			p.videoNote = err.Error()
		} else {
			p.videoPath = o.VideoPath
		}
	}
	args := strings.Fields(pumpPipeline(childFD, stream.NodeID, o, encoder))
	if p.videoPath != "" {
		// -e turns the interrupt Stop sends into an end-of-stream, which is
		// what lets the muxer write the duration and the seek index.
		args = append([]string{"-e"}, args...)
	}

	if err := p.launch(o.GstLaunch, args, fd, o.PollInterval); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Pump) launch(gstLaunch string, args []string, fd *os.File, poll time.Duration) error {
	p.cmd = exec.Command(gstLaunch, args...)
	proc.Detach(p.cmd)
	p.cmd.Stderr = &p.stderr
	if fd != nil {
		p.cmd.ExtraFiles = []*os.File{fd}
	}
	if err := p.cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", gstLaunch, err)
	}
	go p.watch(poll)
	return nil
}

func (p *Pump) watch(interval time.Duration) {
	defer close(p.done)
	tick := time.NewTicker(interval)
	defer tick.Stop()

	for {
		<-tick.C

		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()

		entries, err := os.ReadDir(p.dir)
		if err != nil {
			continue
		}
		now := p.now()

		var fresh []string
		p.mu.Lock()
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".png") || p.seen[name] {
				continue
			}
			p.seen[name] = true
			fresh = append(fresh, name)
		}
		p.mu.Unlock()

		sort.Strings(fresh)
		for _, name := range fresh {
			full := filepath.Join(p.dir, name)
			if st, err := os.Stat(full); err != nil || st.Size() == 0 {
				continue
			}
			p.mu.Lock()
			if !p.any {
				p.first, p.any = now, true
			}
			p.frames = append(p.frames, Frame{T: now, Path: full})
			p.mu.Unlock()
		}
		p.trim(now)
	}
}

func (p *Pump) trim(now float64) {
	cutoff := now - p.window
	p.mu.Lock()
	i := 0
	for i < len(p.frames) && p.frames[i].T < cutoff {
		os.Remove(p.frames[i].Path)
		delete(p.seen, filepath.Base(p.frames[i].Path))
		i++
	}
	p.frames = p.frames[i:]
	p.mu.Unlock()
}

func (p *Pump) FrameAt(t float64) (Frame, bool, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	var chosen Frame
	var found, later bool
	for _, f := range p.frames {
		if f.T <= t && (!found || f.T > chosen.T) {
			chosen, found = f, true
		}
		if f.T > t {
			later = true
		}
	}
	return chosen, found, later
}

func (p *Pump) Count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.frames)
}

// Video reports the video file once Stop has returned: its path and the
// session time of its first frame, which is when the first frame of the
// stream arrived. An empty path comes with the reason there is no video.
func (p *Pump) Video() (path string, startMs float64, note string) {
	if p.videoPath == "" {
		return "", 0, p.videoNote
	}
	p.mu.Lock()
	first, any := p.first, p.any
	p.mu.Unlock()
	if st, err := os.Stat(p.videoPath); err != nil || st.Size() == 0 || !any {
		os.Remove(p.videoPath)
		return "", 0, "the video encoder wrote nothing"
	}
	return p.videoPath, first, ""
}

func (p *Pump) Stop() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()

	if p.cmd != nil && p.cmd.Process != nil {
		proc.Interrupt(p.cmd.Process)
		exited := make(chan struct{})
		go func() { p.cmd.Wait(); close(exited) }()
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			proc.KillGroup(p.cmd.Process)
			<-exited
		}
	}
	<-p.done

	if s := strings.TrimSpace(p.stderr.String()); p.Count() == 0 && s != "" {
		return fmt.Errorf("no frames captured: %s", tailStr(s, 400))
	}
	return nil
}

func tailStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
