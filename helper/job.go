package main

import (
	"bufio"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

type JobConfig struct {
	FFmpeg    string
	Source    string
	OutDir    string
	VCodec    string
	ACodec    string
	AChannels int
	VMap      int
	AMap      int
	// VDepth is the source video's bit depth (0 = unknown, treated as 8) and
	// VHeight its height in pixels (0 = unknown). Both only matter when the
	// video is re-encoded: they pick the HEVC profile and the target bitrate.
	VDepth  int
	VHeight int
	// Subtitles are optional; zero values mean "no subtitle track". SubMap
	// holds the ff-index as a string so the zero value can't be mistaken
	// for stream 0. SubPath (external file, fed as input 1) wins over SubMap.
	SubPath  string
	SubMap   string
	SubLang  string
	SubName  string
	Duration float64
}

func (c JobConfig) HasSub() bool { return c.SubPath != "" || c.SubMap != "" }

// PlaylistName is the playlist the TV is handed: ffmpeg's master playlist
// when a subtitle rendition exists, the media playlist alone otherwise.
func (c JobConfig) PlaylistName() string {
	if c.HasSub() {
		return "master.m3u8"
	}
	return "index.m3u8"
}

// Transcodes reports whether the video is re-encoded rather than copied.
// Apple TV takes H.264 and HEVC as-is; everything else (AV1, VP9, MPEG-2,
// VC-1, ...) goes through hevc_videotoolbox.
func (c JobConfig) Transcodes() bool { return c.VCodec != "h264" && c.VCodec != "hevc" }

// TranscodeBitrate is the hevc_videotoolbox target in bits/s. 12M suits
// 1080p; UHD sources (common for AV1) get more, since 12M visibly smears
// 4K detail. Unknown height keeps the long-standing 12M.
func (c JobConfig) TranscodeBitrate() int {
	if c.VHeight > 1080 {
		return 30_000_000
	}
	return 12_000_000
}

func isHTTP(source string) bool {
	scheme, _, found := strings.Cut(source, "://")
	return found && (strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https"))
}

// Scope the allowlist to each input. A remote playlist must never open a
// file on the Mac. Local files retain offline behavior even in a network build.
func inputOptions(source string) []string {
	if isHTTP(source) {
		opts := []string{"-protocol_whitelist", "http,https,tcp,tls,crypto", "-rw_timeout", "30000000"}
		// Plain HTTP rejects TLS options. The bundled FFmpeg also verifies
		// certificates by default for nested HTTPS requests and redirects.
		if strings.EqualFold(source[:5], "https") {
			opts = append(opts, "-tls_verify", "1")
		}
		return opts
	}
	return []string{"-protocol_whitelist", "file,crypto,data"}
}

// BuildArgs ports the proven serve.sh recipe (docs/prototype.md) to a live
// event playlist. Apple TV compatibility matrix: docs/feasibility.md.
func BuildArgs(c JobConfig) []string {
	args := []string{
		"-hide_banner", "-nostats", "-loglevel", "warning", "-y",
		"-progress", "pipe:1",
	}
	args = append(args, inputOptions(c.Source)...)
	if c.VCodec == "av1" {
		// ffmpeg's native "av1" decoder is hardware-only: without a hwaccel
		// it fails every frame ("Your platform doesn't support hardware
		// accelerated AV1 decoding"), and no Mac before M3 has AV1 decode
		// hardware. dav1d decodes in software on every Mac; name it
		// explicitly so a build without it fails loudly at startup instead
		// of silently falling back to the decoder that can't work.
		args = append(args, "-c:v", "libdav1d")
	}
	args = append(args, "-i", c.Source)
	if c.SubPath != "" {
		args = append(args, inputOptions(c.SubPath)...)
		args = append(args, "-i", c.SubPath)
	}
	args = append(args,
		"-map", "0:"+strconv.Itoa(c.VMap),
		"-map", "0:"+strconv.Itoa(c.AMap),
	)
	switch {
	case c.SubPath != "":
		args = append(args, "-map", "1:0", "-dn")
	case c.SubMap != "":
		args = append(args, "-map", "0:"+c.SubMap, "-dn")
	default:
		args = append(args, "-sn", "-dn")
	}
	switch c.VCodec {
	case "h264":
		args = append(args, "-c:v", "copy")
	case "hevc":
		args = append(args, "-c:v", "copy", "-tag:v", "hvc1")
	default:
		args = append(args, "-c:v", "hevc_videotoolbox",
			"-b:v", strconv.Itoa(c.TranscodeBitrate()/1_000_000)+"M", "-tag:v", "hvc1")
		if c.VDepth >= 10 {
			// 10-bit sources (most AV1, all HDR) stay 10-bit: Main 10 from
			// p010le. Left to itself ffmpeg would hand VideoToolbox an 8-bit
			// frame, banding every gradient and breaking HDR10/HLG, whose
			// PQ/HLG transfer only means anything at 10 bits. The colour
			// tags (bt2020, smpte2084/arib-std-b67) carry over from the
			// decoded frames on their own.
			args = append(args, "-profile:v", "main10", "-pix_fmt", "p010le")
		}
	}
	switch c.ACodec {
	case "aac", "ac3", "eac3":
		args = append(args, "-c:a", "copy")
		// MPEG-TS (including HLS segments) carries ADTS headers. The fMP4
		// muxer needs AudioSpecificConfig. Already converted AAC passes through.
		if c.ACodec == "aac" && isHTTP(c.Source) {
			args = append(args, "-bsf:a", "aac_adtstoasc")
		}
	default:
		if c.AChannels > 2 {
			args = append(args, "-c:a", "eac3", "-b:a", "640k", "-ac", "6")
		} else {
			args = append(args, "-c:a", "aac", "-b:a", "256k")
		}
	}
	if c.HasSub() {
		args = append(args, "-c:s", "webvtt")
	}
	args = append(args, "-f", "hls")
	if isHTTP(c.Source) && c.Duration <= 0 {
		// Indefinite input: keep a sliding playlist with a short grace period
		// for receivers that are still fetching recently expired segments.
		args = append(args, "-hls_time", "3", "-hls_list_size", "12",
			"-hls_delete_threshold", "4", "-hls_segment_type", "fmp4",
			"-hls_flags", "independent_segments+delete_segments")
	} else {
		args = append(args, "-hls_time", "6", "-hls_playlist_type", "event",
			"-hls_segment_type", "fmp4", "-hls_flags", "independent_segments")
	}
	args = append(args,
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", filepath.Join(c.OutDir, "seg_%04d.m4s"),
	)
	if c.HasSub() {
		// v:0/a:0/s:0 are positions within each stream type among the MAPPED
		// output streams (BuildArgs always maps exactly one video, one audio,
		// one subtitle, in that order) — not ff-indices — so this is correct
		// for any -vmap/-amap/-smap values. Without -var_stream_map, ffmpeg
		// writes the subtitle rendition to disk but omits the
		// #EXT-X-MEDIA:TYPE=SUBTITLES line from the master playlist.
		args = append(args, "-var_stream_map", "v:0,a:0,s:0,sgroup:subs")
		args = append(args, "-master_pl_name", "master.m3u8")
	}
	return append(args, filepath.Join(c.OutDir, "index.m3u8"))
}

func ParseProgressValue(line string) (string, string, bool) {
	k, v, found := strings.Cut(strings.TrimSpace(line), "=")
	if !found || k == "" {
		return "", "", false
	}
	return k, v, true
}

func ProgressPct(outTimeUS int64, duration float64) float64 {
	if duration <= 0 {
		return 0
	}
	pct := float64(outTimeUS) / 1e6 / duration * 100
	if pct > 100 {
		return 100
	}
	if pct < 0 {
		return 0
	}
	return pct
}

func RunJob(c JobConfig, out io.Writer) (func(), <-chan error) {
	done := make(chan error, 1)
	cmd := exec.Command(c.FFmpeg, BuildArgs(c)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
	var stderr strings.Builder
	network := isHTTP(c.Source) || isHTTP(c.SubPath)
	// Diagnostics can include signed segment URLs. Do not retain these or
	// accumulate unbounded warnings over hours of live playback.
	if !network {
		cmd.Stderr = &stderr
	}
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		done <- err
		return func() {}, done
	}

	// Flag to track when job has completed (0 = running, 1 = done)
	var jobDone atomic.Int32
	// Closed once ffmpeg has exited and its result is on done, so stop can
	// block until the process is really gone.
	finished := make(chan struct{})

	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			k, v, ok := ParseProgressValue(sc.Text())
			if !ok {
				continue
			}
			switch k {
			case "out_time_us":
				if us, perr := strconv.ParseInt(v, 10, 64); perr == nil && c.Duration > 0 {
					Emit(out, "progress", map[string]any{"pct": ProgressPct(us, c.Duration)})
				}
			case "progress":
				if v == "end" {
					Emit(out, "packaged", nil)
				}
			}
		}
		// Handle any scanner error, then wait for process
		werr := cmd.Wait()
		if werr != nil && network {
			werr = fmt.Errorf("FFmpeg could not read or package this stream (%w). Check the direct media URL, access requirements and selected tracks", werr)
		} else if werr != nil {
			werr = fmt.Errorf("ffmpeg: %w; stderr: %s", werr, strings.TrimSpace(stderr.String()))
		}
		// Mark job as done before sending to channel
		jobDone.Store(1)
		done <- werr
		close(finished)
	}()

	// stop signals ffmpeg's process group and returns only once ffmpeg has
	// exited: the caller sweeps the output directory next, and a segment
	// ffmpeg was still flushing would otherwise reappear after the sweep.
	// ffmpeg honours SIGTERM within a fraction of a second; a process that
	// ignores it is SIGKILLed after a grace period chosen to stay well inside
	// the exitGrace this helper itself gets from whoever is ending it.
	// Safe to call more than once and after done has fired.
	stop := func() {
		// Only signal if job is still running
		if jobDone.Load() == 0 {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			// Close stdout to help the scanner exit if it's still reading
			if c, ok := stdout.(io.Closer); ok {
				c.Close()
			}
		}
		select {
		case <-finished:
			return
		case <-time.After(2 * time.Second):
		}
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		select {
		case <-finished:
		case <-time.After(time.Second):
		}
	}
	return stop, done
}
