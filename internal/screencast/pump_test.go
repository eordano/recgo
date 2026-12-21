package screencast

import (
	"strings"
	"testing"
)

func TestPumpPipelineWithoutVideoIsTheScreenshotChain(t *testing.T) {
	want := "pipewiresrc fd=3 path=42 do-timestamp=true ! videoconvert ! pngenc ! " +
		"multifilesink location=/s/.frames/f%06d.png"
	for _, o := range []PumpOptions{
		{Dir: "/s/.frames"},
		{Dir: "/s/.frames", VideoPath: "/s/video.mkv"},
	} {
		if got := pumpPipeline(3, 42, o, ""); got != want {
			t.Errorf("no encoder, video %q:\n got %s\nwant %s", o.VideoPath, got, want)
		}
	}
}

func TestPumpPipelineWithVideoKeepsScreenshotsAhead(t *testing.T) {
	got := pumpPipeline(3, 42, PumpOptions{Dir: "/s/.frames", VideoPath: "/s/video.mkv"}, "x264enc tune=zerolatency")
	for _, want := range []string{
		"tee name=t t. ! queue ! videoconvert ! pngenc ! multifilesink location=/s/.frames/f%06d.png",
		"t. ! queue leaky=downstream ",
		"videorate drop-only=true max-rate=15 ! videoconvert ! x264enc tune=zerolatency ! matroskamux ! filesink location=/s/video.mkv",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("pipeline missing %q\ngot %s", want, got)
		}
	}
	if strings.Contains(got, "videoscale") {
		t.Errorf("a stream of unknown size must not be scaled: %s", got)
	}
}

func TestPumpPipelinePinsTheSizeOfAResizableStream(t *testing.T) {
	got := pumpPipeline(3, 42, PumpOptions{
		Dir: "/s/.frames", VideoPath: "/s/video.mkv", VideoFPS: 5, VideoW: 800, VideoH: 600,
	}, "vp8enc")
	want := "max-rate=5 ! videoscale ! video/x-raw,width=800,height=600 ! videoconvert ! vp8enc ! matroskamux"
	if !strings.Contains(got, want) {
		t.Errorf("pipeline missing %q\ngot %s", want, got)
	}
}

func TestEveryVideoEncoderLineStartsWithItsElement(t *testing.T) {
	for _, e := range videoEncoders {
		if !strings.HasPrefix(e.Launch, e.Element+" ") {
			t.Errorf("%s is probed but %q is launched", e.Element, e.Launch)
		}
	}
}

func TestNoVideoEncoderWithoutGstInspect(t *testing.T) {
	if enc, err := pickVideoEncoder("/nonexistent/gst-launch-1.0"); err == nil || enc != "" {
		t.Errorf("got %q, %v; want no encoder and a reason", enc, err)
	}
	if enc, err := pickVideoEncoder("/usr/bin/my-wrapper"); err == nil || enc != "" {
		t.Errorf("got %q, %v; want no encoder and a reason", enc, err)
	}
}
