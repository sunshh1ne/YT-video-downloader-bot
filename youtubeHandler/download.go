package youtubeHandler

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"
)

type format struct {
	Height int
	VCodec string
	ACodec string
}

type videoInfo struct {
	Title      string
	Duration   float64
	LiveStatus string `json:"live_status"`
	Formats    []format
}

// Keep the actual height in the callback, even when the list is reordered
// between the metadata request and the download.
func (v videoInfo) qualities() []int {
	var heights []int
	hasAudio := false
	for _, f := range v.Formats {
		if f.VCodec == "none" && f.ACodec != "none" && f.ACodec != "" {
			hasAudio = true
		}
	}
	for _, f := range v.Formats {
		if f.Height <= 0 || f.Height > 1080 || f.VCodec == "" || f.VCodec == "none" {
			continue
		}
		if !hasAudio && (f.ACodec == "" || f.ACodec == "none") {
			continue
		}
		heights = append(heights, f.Height)
	}
	slices.Sort(heights)
	heights = slices.Compact(heights)
	slices.Reverse(heights)
	return heights
}

func videoURL(id string) string {
	return "https://www.youtube.com/watch?v=" + id
}

func lookup(ctx context.Context, id string) (videoInfo, error) {
	return runDownloader(ctx, "", "--dump-single-json", "--skip-download", "--", videoURL(id))
}

func downloadArgs(height int) []string {
	// Prefer a separate video and audio pair. The fallback must already
	// contain both tracks, never silently accept a video-only result.
	selector := fmt.Sprintf("bv[height=%d]+ba/b[height=%d]", height, height)
	return []string{
		"--format", selector, "--format-sort", "lang,vcodec:h264,acodec:aac,proto:https",
		"--match-filters", "!is_live & !is_upcoming",
		"--http-chunk-size", "2M", "--concurrent-fragments", "3",
		"--continue", "--retries", "5", "--fragment-retries", "5",
		"--retry-sleep", "http:exp=1:8", "--retry-sleep", "fragment:exp=1:8",
		"--abort-on-unavailable-fragments",
		"--merge-output-format", "mp4", "--remux-video", "mp4",
		"--output", "video.%(ext)s", "--no-simulate",
		"--print", "after_move:%(.{title,duration})j",
	}
}

// Do not pass server credentials into the downloader, its JavaScript
// runtime or the media utilities it starts.
func mediaCommand(ctx context.Context, dir, tool string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Dir = dir
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return name == "YANDEX_CLIENT_SECRET" || name == "DISK_TOKEN_KEY"
	})
	return cmd
}

func runDownloader(ctx context.Context, dir string, args ...string) (videoInfo, error) {
	base := []string{
		"--ignore-config", "--no-playlist", "--no-cache-dir", "--js-runtimes", "node",
		"--no-progress", "--socket-timeout", "30",
	}
	cmd := mediaCommand(ctx, dir, "yt-dlp", append(base, args...)...)
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return videoInfo{}, ctx.Err()
	}
	if err != nil {
		// yt-dlp diagnostics may include signed URLs. Keep them out of bot logs.
		return videoInfo{}, fmt.Errorf("yt-dlp: %w", err)
	}
	var info videoInfo
	if err := json.Unmarshal(output, &info); err != nil {
		return videoInfo{}, fmt.Errorf("yt-dlp metadata: %w", err)
	}
	return info, nil
}
