package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Serve synthetic media over loopback. Simulate an unknown-duration channel
// with enough segments to force eviction, then EOF so tests run at full speed.
func TestRealFFmpegNetwork(t *testing.T) {
	ff := findFFmpeg(t)
	input := fixture(t, "network-h264-aac.ts", func(author, path string) {
		cmd := exec.Command(author, "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=duration=72:size=160x90:rate=10",
			"-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo", "-shortest",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "30", "-c:a", "aac", path)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("author: %v %s", err, b)
		}
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.m3u8" {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:72\n#EXTINF:72,\nclip.ts\n#EXT-X-ENDLIST\n")
			return
		}
		if r.URL.Path != "/clip.ts" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		http.ServeFile(w, r, input)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		path     string
		duration float64
	}{
		{"/clip.ts?token=a%2Bb&ts=1", 0}, {"/index.m3u8", 72},
	} {
		t.Run(tc.path, func(t *testing.T) {
			c := baseCfg()
			c.Source, c.FFmpeg, c.OutDir = srv.URL+tc.path, ff, t.TempDir()
			c.VCodec, c.ACodec, c.Duration = "h264", "aac", tc.duration
			stop, done := RunJob(c, io.Discard)
			defer stop()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("stream timed out")
			}
			b, err := os.ReadFile(filepath.Join(c.OutDir, "index.m3u8"))
			if err != nil {
				t.Fatal(err)
			}
			playlist := string(b)
			if !strings.Contains(playlist, "#EXTINF:") || strings.Contains(playlist, srv.URL) {
				t.Fatal(playlist)
			}
			parts, err := filepath.Glob(filepath.Join(c.OutDir, "seg_*.m4s"))
			if err != nil || len(parts) == 0 {
				t.Fatal("missing segments")
			}
			if tc.duration == 0 {
				if len(parts) > 16 || strings.Count(playlist, "#EXTINF:") != 12 || strings.Contains(playlist, "seg_0000.m4s") {
					t.Fatalf("expected a rolling window, got %d files and %s", len(parts), playlist)
				}
			} else if !strings.Contains(playlist, "#EXT-X-PLAYLIST-TYPE:EVENT") || !strings.Contains(playlist, "seg_0000.m4s") {
				t.Fatalf("lost VOD history: %s", playlist)
			}
		})
	}
}
