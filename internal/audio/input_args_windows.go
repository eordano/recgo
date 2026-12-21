//go:build windows

package audio

func ffmpegInputArgs(device string) []string {
	return []string{"-f", "dshow", "-i", "audio=" + device}
}

func ffmpegMonitorInputArgs(device string) []string { return ffmpegInputArgs(device) }
