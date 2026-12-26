package youtubeHandler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// Use real HTTP ranges, yt-dlp and FFmpeg, with no external API or credentials.
func TestLongVideo(t *testing.T) {
	if testing.Short() {
		t.Skip("media integration")
	}
	for _, tool := range []string{"ffmpeg", "ffprobe", "yt-dlp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("missing %s", tool)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	src, dst := t.TempDir(), t.TempDir()
	video := filepath.Join(src, "source.mp4")
	audio := filepath.Join(src, "source.m4a")
	err := ffmpeg(ctx, "-f", "lavfi", "-i", "testsrc2=size=426x240:rate=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100",
		"-map", "0:v:0", "-an", "-t", "900", "-g", "24", "-c:v", "libx264", "-threads", "2",
		"-preset", "ultrafast", "-pix_fmt", "yuv420p", "-b:v", "520k", video,
		"-map", "1:a:0", "-vn", "-t", "900", "-c:a", "aac", "-b:a", "64k", audio)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inspect(ctx, video, 900); err == nil {
		t.Fatal("accepted a silent result")
	}

	var failedAt atomic.Int64
	var resumed atomic.Bool
	var videoParts, audioParts atomic.Int32
	files := http.FileServer(http.Dir(src))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start, end int64
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil || end-start+1 > 2<<20 {
			t.Errorf("unexpected HTTP range %q", r.Header.Get("Range"))
		}
		if r.URL.Path == "/source.mp4" {
			videoParts.Add(1)
			if start > 20_000_000 && failedAt.CompareAndSwap(0, start) {
				http.Error(w, "temporary failure", http.StatusServiceUnavailable)
				return
			}
			if failedAt.Load() != 0 && !resumed.Load() {
				if start != failedAt.Load() {
					t.Errorf("restarted at %d, want %d", start, failedAt.Load())
				}
				resumed.Store(true)
			}
		} else {
			audioParts.Add(1)
		}
		files.ServeHTTP(w, r)
	}))
	defer server.Close()

	fixture := fmt.Sprintf(`{"id":"abcdefghijk","title":"Synthetic recording","duration":900,
		"extractor":"generic","webpage_url":"%s","formats":[
		{"url":"%s/source.mp4","format_id":"v","height":240,"width":426,"vcodec":"avc1","acodec":"none","ext":"mp4"},
		{"url":"%s/source.m4a","format_id":"a","acodec":"mp4a.40.2","vcodec":"none","ext":"m4a"}]}`, server.URL, server.URL, server.URL)
	fixturePath := filepath.Join(src, "info.json")
	if err := os.WriteFile(fixturePath, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	args := append(downloadArgs(240), "--load-info-json", fixturePath)
	info, err := runDownloader(ctx, dst, args...)
	if err != nil {
		t.Fatal(err)
	}
	if !resumed.Load() || videoParts.Load() < 3 || audioParts.Load() < 2 || info.Duration != 900 {
		t.Fatalf("resume or metadata failure, video requests %d, audio requests %d, duration %v", videoParts.Load(), audioParts.Load(), info.Duration)
	}
	output, err := prepareVideo(ctx, dst, info.Duration)
	if err != nil {
		t.Fatal(err)
	}
	const limit = 50_000_000
	if output.size <= limit || output.audio != "aac" || output.video != "h264" {
		t.Fatalf("invalid result %+v", output)
	}
	if _, err := inspect(ctx, output.path, 1000); err == nil {
		t.Fatal("accepted truncated tracks")
	}
	paths, err := splitVideo(ctx, output, limit)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) < 2 {
		t.Fatal("expected multiple files")
	}
	want := packetCounts(t, output.path)
	var got [2]int
	for _, path := range paths {
		m, err := inspect(ctx, path, 0)
		if err != nil || m.size > limit {
			t.Fatalf("invalid segment %+v: %v", m, err)
		}
		counts := packetCounts(t, path)
		got[0] += counts[0]
		got[1] += counts[1]
	}
	if got != want || got[0] != 900*12 || got[1] == 0 {
		t.Fatalf("packets after segmentation %v, original %v", got, want)
	}
	t.Logf("%d bytes, %.2fs, %d video / %d audio HTTP requests, %d parts, packets %v", output.size, output.duration, videoParts.Load(), audioParts.Load(), len(paths), got)
}

func packetCounts(t *testing.T, path string) [2]int {
	out, err := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-count_packets", "-of", "json", "-show_entries", "stream=nb_read_packets", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Streams []struct {
			Packets int `json:"nb_read_packets,string"`
		}
	}
	if err := json.Unmarshal(out, &data); err != nil || len(data.Streams) != 2 {
		t.Fatalf("ffprobe output: %s (%v)", out, err)
	}
	return [2]int{data.Streams[0].Packets, data.Streams[1].Packets}
}

func TestConvertCombinedMP4(t *testing.T) {
	if testing.Short() {
		t.Skip("media integration")
	}
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("missing %s", tool)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "video.mp4")
	if err := ffmpeg(t.Context(), "-f", "lavfi", "-i", "testsrc2=size=128x72:rate=15",
		"-f", "lavfi", "-i", "sine=frequency=440", "-t", "3", "-c:v", "mpeg4", "-c:a", "aac", path); err != nil {
		t.Fatal(err)
	}
	output, err := prepareVideo(t.Context(), dir, 3)
	if err != nil || output.audio != "aac" || output.video != "h264" || output.duration < 2.95 {
		t.Fatalf("conversion %+v: %v", output, err)
	}
}
