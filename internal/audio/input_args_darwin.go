//go:build darwin

package audio

func ffmpegInputArgs(device string) []string {
	return []string{"-f", "avfoundation", "-i", ":" + device}
}

func ffmpegMonitorInputArgs(device string) []string { return ffmpegInputArgs(device) }
