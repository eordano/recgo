//go:build linux

package audio

func ffmpegInputArgs(device string) []string {
	return []string{"-f", "pulse", "-ar", "48000", "-i", device}
}

func ffmpegMonitorInputArgs(device string) []string {
	return []string{"-f", "pulse", "-ar", "48000",
		"-stream_name", SystemAudioStream, "-i", device}
}
