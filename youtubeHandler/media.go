package youtubeHandler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
)

type media struct {
	path         string
	size         int64
	duration     float64
	video, audio string
}

func inspect(ctx context.Context, path string, expected float64) (media, error) {
	file, err := os.Stat(path)
	if err != nil {
		return media{}, err
	}
	out, err := mediaCommand(ctx, "", "ffprobe", "-v", "error", "-of", "json",
		"-show_entries", "stream=codec_type,codec_name,duration", path).Output()
	if err != nil {
		return media{}, fmt.Errorf("ffprobe: %w", err)
	}
	var info struct {
		Streams []struct {
			Type     string  `json:"codec_type"`
			Codec    string  `json:"codec_name"`
			Duration float64 `json:"duration,string"`
		}
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return media{}, err
	}
	m := media{path: path, size: file.Size()}
	var audioDuration float64
	for _, stream := range info.Streams {
		switch stream.Type {
		case "video":
			m.video, m.duration = stream.Codec, stream.Duration
		case "audio":
			m.audio, audioDuration = stream.Codec, stream.Duration
		}
	}
	// YouTube rounds the duration to seconds. Allow for that and encoder delay.
	if m.video == "" || m.audio == "" || m.duration <= 0 || audioDuration <= 0 ||
		min(m.duration, audioDuration)+2 < max(expected, m.duration, audioDuration) {
		return media{}, fmt.Errorf("incomplete tracks: expected %.2fs, video %.2fs, audio %.2fs", expected, m.duration, audioDuration)
	}
	return m, nil
}

func ffmpeg(ctx context.Context, args ...string) error {
	base := []string{"-nostdin", "-v", "error", "-xerror"}
	cmd := mediaCommand(ctx, "", "ffmpeg", append(base, args...)...)
	if _, err := cmd.Output(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return fmt.Errorf("ffmpeg: %w: %s", err, exit.Stderr)
		}
		return err
	}
	return nil
}

// yt-dlp muxes the two tracks. Only re-encode codecs that won't reliably
// play in Telegram's MP4 player.
func prepareVideo(ctx context.Context, dir string, expected float64) (media, error) {
	m, err := inspect(ctx, filepath.Join(dir, "video.mp4"), expected)
	if err != nil || (m.video == "h264" && m.audio == "aac") {
		return m, err
	}
	args := []string{"-i", m.path, "-map", "0:v:0", "-map", "0:a:0"}
	if m.video == "h264" {
		args = append(args, "-c:v", "copy")
	} else {
		args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "20", "-pix_fmt", "yuv420p")
	}
	if m.audio == "aac" {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "aac", "-b:a", "160k")
	}
	dest := filepath.Join(dir, "converted.mp4")
	if err := ffmpeg(ctx, append(args, "-movflags", "+faststart", dest)...); err != nil {
		return media{}, err
	}
	return inspect(ctx, dest, expected)
}

// Without Disk, split only for delivery. Keyframe boundaries and variable
// bitrates affect the sizes, so check the real files before sending any.
func splitVideo(ctx context.Context, m media, limit int64) ([]string, error) {
	seconds := m.duration * float64(limit) / float64(m.size) * 0.9
	dir := filepath.Dir(m.path)
	for {
		seconds = max(1, seconds)
		pattern := filepath.Join(dir, "part-%06d.mp4")
		if err := ffmpeg(ctx, "-i", m.path, "-map", "0:v:0", "-map", "0:a:0",
			"-c", "copy", "-f", "segment", "-segment_time", strconv.FormatFloat(seconds, 'f', 3, 64),
			"-reset_timestamps", "1", "-segment_format_options", "movflags=+faststart", pattern); err != nil {
			return nil, err
		}
		paths, err := filepath.Glob(filepath.Join(dir, "part-*.mp4"))
		if err != nil || len(paths) == 0 {
			return nil, errors.New("no video segments")
		}
		var largest int64
		for _, path := range paths {
			part, err := inspect(ctx, path, 0)
			if err != nil {
				return nil, err
			}
			largest = max(largest, part.size)
		}
		if largest <= limit {
			return paths, nil
		}
		if seconds <= 1 {
			return nil, errors.New("a video keyframe interval exceeds the upload limit")
		}
		for _, path := range paths {
			if err := os.Remove(path); err != nil {
				return nil, err
			}
		}
		seconds *= min(0.75, float64(limit)/float64(largest)*0.9)
	}
}
