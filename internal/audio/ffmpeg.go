package audio

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eordano/recgo/internal/logging"
	"github.com/eordano/recgo/internal/proc"
)

type RecordingStats struct {
	Duration time.Duration
	Size     int64
	Bitrate  float64
	Speed    float64
}

type Recorder struct {
	outputPath   string
	micDevice    string
	monitorDev   string
	audioCodec   string
	bitrate      string
	progressChan chan RecordingStats
	cmd          *exec.Cmd
	cancel       context.CancelFunc
	done         chan struct{}
	mu           sync.Mutex
	running      bool
	started      bool
	said         []string
}

// startGrace is how long Start watches a new ffmpeg: one that is gone by then
// never opened its inputs (a rejected option, a device that is not there), and
// a recorder in that state must not be reported as recording.
const startGrace = 700 * time.Millisecond

// MonitorGapFill pads a monitor capture with silence where its timestamps
// jump: a relinked PipeWire stream pauses, the pulse demuxer stamps the wall
// clock, and amix counts samples, so without it later audio lands early.
const MonitorGapFill = "aresample=async=1"

var progressRegex = regexp.MustCompile(`size=\s*(\d+)\s*([KMGTkmgt]i?[Bb])?\s+time=(\d+:\d+:\d+\.\d+)\s+bitrate=\s*([\d.]+)kbits/s\s+speed=\s*([\d.]+)x`)

func NewRecorder(outputPath, micDevice, monitorDevice, codec, bitrate string) *Recorder {
	return &Recorder{
		outputPath:   outputPath,
		micDevice:    micDevice,
		monitorDev:   monitorDevice,
		audioCodec:   codec,
		bitrate:      bitrate,
		progressChan: make(chan RecordingStats, 10),
		done:         make(chan struct{}),
	}
}

func (r *Recorder) buildArgs() []string {
	var args []string
	hasMic := r.micDevice != ""
	hasMonitor := r.monitorDev != ""

	if hasMonitor {
		args = append(args, ffmpegInputArgs(r.monitorDev)...)
	}
	if hasMic {
		args = append(args, ffmpegInputArgs(r.micDevice)...)
	}
	switch {
	case hasMic && hasMonitor:
		args = append(args,
			"-filter_complex", "[0:a:0]"+MonitorGapFill+",asplit=2[sys][sysmix];[sysmix][1:a:0]amix=inputs=2:duration=longest:normalize=0[a]",
			"-map", "[a]", "-map", "[sys]", "-map", "1:a",
		)
	case hasMonitor:
		args = append(args, "-af", MonitorGapFill)
	}

	return append(args, "-c:v", "copy", "-c:a", r.audioCodec, "-ac", "2", "-ar", "48000", "-b:a", r.bitrate, "-y", r.outputPath)
}

func (r *Recorder) Start(ctx context.Context) error {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return fmt.Errorf("recorder already used - create a new Recorder instance")
	}
	r.started = true

	if err := os.MkdirAll(filepath.Dir(r.outputPath), 0755); err != nil {
		r.mu.Unlock()
		return fmt.Errorf("create output directory: %w", err)
	}

	ctx, r.cancel = context.WithCancel(ctx)
	r.done = make(chan struct{})
	args := r.buildArgs()

	logging.Log("ffmpeg args: %v", args)

	r.cmd = exec.CommandContext(ctx, "ffmpeg", args...)
	proc.Detach(r.cmd)

	stderr, err := r.cmd.StderrPipe()
	if err != nil {
		r.mu.Unlock()
		return fmt.Errorf("stderr pipe: %w", err)
	}

	if err := r.cmd.Start(); err != nil {
		r.mu.Unlock()
		return fmt.Errorf("start ffmpeg: %w", err)
	}

	logging.Log("ffmpeg started, pid=%d", r.cmd.Process.Pid)
	r.running = true
	r.mu.Unlock()

	parsed := make(chan struct{})
	go func() {
		r.parseProgress(stderr)
		close(parsed)
	}()

	go func() {
		<-parsed
		err := r.cmd.Wait()
		r.mu.Lock()
		r.running = false
		r.mu.Unlock()

		if err != nil && ctx.Err() == nil {
			logging.Log("ffmpeg exited with error: %v: %s", err, r.lastWords())
		} else {
			logging.Log("ffmpeg exited cleanly")
		}
		close(r.progressChan)
		close(r.done)
	}()

	select {
	case <-r.done:
		if ctx.Err() == nil {
			return fmt.Errorf("ffmpeg exited as it started, nothing is being recorded: %s", r.lastWords())
		}
	case <-time.After(startGrace):
	}
	return nil
}

func (r *Recorder) lastWords() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.said) == 0 {
		return "it printed nothing"
	}
	return strings.Join(r.said, " | ")
}

func (r *Recorder) parseProgress(stderr io.Reader) {
	scanner := bufio.NewScanner(stderr)
	scanner.Split(scanFFmpegLines)

	for scanner.Scan() {
		line := scanner.Text()
		if stats := parseProgressLine(line); stats != nil {
			select {
			case r.progressChan <- *stats:
			default:
			}
			continue
		}
		if line = strings.TrimSpace(line); line != "" {
			r.mu.Lock()
			if r.said = append(r.said, line); len(r.said) > 4 {
				r.said = r.said[len(r.said)-4:]
			}
			r.mu.Unlock()
		}
	}
}

func scanFFmpegLines(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	for i := 0; i < len(data); i++ {
		if data[i] == '\r' || data[i] == '\n' {
			return i + 1, data[:i], nil
		}
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func parseProgressLine(line string) *RecordingStats {
	m := progressRegex.FindStringSubmatch(line)
	if m == nil {
		return nil
	}
	sizeVal, _ := strconv.ParseInt(m[1], 10, 64)
	bitrate, _ := strconv.ParseFloat(m[4], 64)
	speed, _ := strconv.ParseFloat(m[5], 64)

	return &RecordingStats{
		Duration: parseFFmpegTime(m[3]),
		Size:     convertToBytes(sizeVal, m[2]),
		Bitrate:  bitrate,
		Speed:    speed,
	}
}

func convertToBytes(size int64, unit string) int64 {
	switch strings.ToUpper(unit) {
	case "B", "":
		return size
	case "KB":
		return size * 1000
	case "KIB":
		return size * 1024
	case "MB":
		return size * 1000 * 1000
	case "MIB":
		return size * 1024 * 1024
	case "GB":
		return size * 1000 * 1000 * 1000
	case "GIB":
		return size * 1024 * 1024 * 1024
	default:
		return size * 1024
	}
}

func parseFFmpegTime(timeStr string) time.Duration {
	parts := strings.Split(timeStr, ":")
	if len(parts) != 3 {
		return 0
	}

	hours, _ := strconv.Atoi(parts[0])
	minutes, _ := strconv.Atoi(parts[1])

	secParts := strings.Split(parts[2], ".")
	seconds, _ := strconv.Atoi(secParts[0])
	var ms int
	if len(secParts) > 1 {
		ms, _ = strconv.Atoi(secParts[1])
		for len(secParts[1]) < 3 {
			ms *= 10
			secParts[1] += "0"
		}
	}

	return time.Duration(hours)*time.Hour +
		time.Duration(minutes)*time.Minute +
		time.Duration(seconds)*time.Second +
		time.Duration(ms)*time.Millisecond
}

func (r *Recorder) Stop() error {
	r.mu.Lock()
	if !r.running {
		r.mu.Unlock()
		return nil
	}
	done := r.done
	cmd := r.cmd
	r.mu.Unlock()

	if cmd != nil && cmd.Process != nil {
		proc.Interrupt(cmd.Process)

		select {
		case <-done:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-done
		}
	}

	return nil
}

func (r *Recorder) ProgressChan() <-chan RecordingStats {
	return r.progressChan
}

func (r *Recorder) IsRunning() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

func (r *Recorder) OutputPath() string {
	return r.outputPath
}

func ConcatSegments(segments []string, outputPath string) error {
	if len(segments) < 2 {
		return fmt.Errorf("need at least 2 segments to concat, got %d", len(segments))
	}

	listFile, err := os.CreateTemp("", "recgo-concat-*.txt")
	if err != nil {
		return fmt.Errorf("create concat list: %w", err)
	}
	defer os.Remove(listFile.Name())

	for _, seg := range segments {
		abs, err := filepath.Abs(seg)
		if err != nil {
			listFile.Close()
			return fmt.Errorf("abs path %s: %w", seg, err)
		}
		escaped := strings.ReplaceAll(abs, "'", "'\\''")
		if _, err := fmt.Fprintf(listFile, "file '%s'\n", escaped); err != nil {
			listFile.Close()
			return fmt.Errorf("write concat list: %w", err)
		}
	}
	if err := listFile.Close(); err != nil {
		return fmt.Errorf("close concat list: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-f", "concat", "-safe", "0", "-i", listFile.Name(),
		"-c", "copy", "-y", outputPath)
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("ffmpeg concat timed out after 2m")
	}
	if err != nil {
		return fmt.Errorf("ffmpeg concat: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}
