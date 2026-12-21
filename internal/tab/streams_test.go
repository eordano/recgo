package tab

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/eordano/recgo/internal/config"
)

func TestParseAudioStreamFlag(t *testing.T) {
	s, err := ParseAudioStreamFlag("id=vlc,device=app:vlc,role=media,stt=realtime,triggers=false,record=true")
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != "vlc" || s.Device != "app:vlc" || s.Role != "media" || s.STT != "realtime" || s.TriggersAgent || !s.Record {
		t.Fatalf("unexpected spec: %+v", s)
	}

	op, err := ParseAudioStreamFlag("device=default,role=operator")
	if err != nil {
		t.Fatal(err)
	}
	if !op.TriggersAgent || op.ID != "default" {
		t.Fatalf("operator should default triggers=true: %+v", op)
	}

	if _, err := ParseAudioStreamFlag("role=bogus,device=x"); err == nil {
		t.Fatal("expected error for bogus role")
	}
	if _, err := ParseAudioStreamFlag("id=no-dev"); err == nil {
		t.Fatal("expected error for missing device")
	}
}

func TestMergeAudioStreamsOverridesByID(t *testing.T) {
	f := false
	cfg := []config.AudioStreamConfig{
		{ID: "vlc", Device: "app:vlc", Role: "media", STT: "off", TriggersAgent: &f},
	}
	merged, err := MergeAudioStreams(cfg, []string{"id=vlc,device=app:vlc,role=media,stt=realtime"})
	if err != nil {
		t.Fatal(err)
	}
	if len(merged) != 1 || merged[0].STT != "realtime" {
		t.Fatalf("CLI flag did not override config stream: %+v", merged)
	}
}

func TestPCMLevel(t *testing.T) {
	buf := make([]byte, 8)
	binary.LittleEndian.PutUint16(buf[0:], uint16(16384))
	binary.LittleEndian.PutUint16(buf[2:], uint16(16384))
	val := int16(-16384)
	binary.LittleEndian.PutUint16(buf[4:], uint16(val))
	binary.LittleEndian.PutUint16(buf[6:], uint16(val))
	rms, peak := PCMLevel(buf)
	if math.Abs(float64(rms)-0.5) > 0.01 || math.Abs(float64(peak)-0.5) > 0.01 {
		t.Fatalf("unexpected level rms=%f peak=%f", rms, peak)
	}
}
