package transcode

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Cue is one subtitle, timed from the start of the video. Text is WebVTT cue
// markup, which is what the browser's VTTCue takes.
type Cue struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Text  string  `json:"text"`
}

const (
	// subLead is how far before its window an extraction starts reading, to
	// pick up a line that is already on screen when the window opens.
	subLead = 10.0
	// subTail is how far past the window it reads: subtitle packets are only
	// roughly interleaved with the video whose timestamps end the read.
	subTail = 2.0
	// subTimeout bounds one extraction, against a stalled mount.
	subTimeout = 2 * time.Minute
)

// SubtitleWindow extracts the cues of embedded text track `track` (counted
// among the subtitle streams) shown between start and end, both measured from
// origin. Cues reaching into the window from before it are included, so
// neighbouring windows can repeat one.
//
// Subtitles are interleaved with the video, so reading a track costs reading
// the file. A whole film's worth would be tens of gigabytes over a network
// mount before the first line appeared; a window costs what playing it does.
//
// Bounding that read is the hard part. An input -t does not stop the demuxer
// here, and an output -t stops it only at the next cue, which on a
// forced-dialogue track with three lines in it is the end of the file. The
// concat demuxer's outpoint does it: it ends the input at the first packet of
// any mapped stream past the mark, and mapping the video to a null output is
// what guarantees there is one.
func SubtitleWindow(ctx context.Context, input string, track int, origin, start, end float64) ([]Cue, error) {
	in := math.Max(0, start-subLead)
	script, err := concatScript(input, origin+in, origin+end+subTail)
	if err != nil {
		return nil, err
	}
	out, err := runSubtitles(ctx, script,
		// Without -copyts ffmpeg rebases to the keyframe the seek landed on,
		// and every cue is off by up to a GOP. With it, 0 is the inpoint.
		"-copyts",
		"-f", "concat", "-safe", "0", "-protocol_whitelist", "file,pipe", "-i", "pipe:0",
		"-map", "0:s:"+strconv.Itoa(track), "-f", "webvtt", "pipe:1",
		"-map", "0:V:0", "-c", "copy", "-f", "null", "-",
	)
	if err != nil {
		return nil, err
	}
	return windowCues(parseVTT(out), in, start), nil
}

// windowCues moves cues extracted from `in` onto the video's timeline and drops
// those that are over before start. A cue already showing at the inpoint comes
// out clamped to 0 with its full length, i.e. mistimed, so it goes too; it is
// at least subLead old by the time the window opens.
func windowCues(cues []Cue, in, start float64) []Cue {
	out := []Cue{}
	for _, c := range cues {
		if in > 0 && c.Start == 0 {
			continue
		}
		c.Start += in
		c.End += in
		if c.End > start {
			out = append(out, c)
		}
	}
	return out
}

// concatScript is the ffconcat document that plays input between two of its own
// (raw) timestamps. It goes to ffmpeg on stdin, relative to which a bare path
// would resolve, hence the explicit file: protocol.
//
// The script is line-based, so a newline in a file name would end the directive
// and let the rest of the name be read as further ones — naming, say, a file
// outside the mount. No quoting covers that; such names are refused.
func concatScript(input string, in, out float64) (string, error) {
	if strings.ContainsAny(input, "\r\n") {
		return "", errors.New("unsupported file name")
	}
	return fmt.Sprintf("ffconcat version 1.0\nfile 'file:%s'\ninpoint %.3f\noutpoint %.3f\n",
		strings.ReplaceAll(input, "'", `'\''`), in, out), nil
}

// subDemuxers are the subtitle files SubtitleFile reads, by extension, and the
// demuxer each is read with. Naming it matters: left to sniff the content,
// ffmpeg would follow a "subtitle" that is really a playlist to whatever files
// it lists.
var subDemuxers = map[string]string{".srt": "srt", ".ass": "ass", ".ssa": "ass", ".vtt": "webvtt"}

// maxSubtitleFile bounds what SubtitleFile loads; real ones are a few hundred KB.
const maxSubtitleFile = 16 << 20

// IsSubtitleFile reports whether SubtitleFile can read a file of this name.
func IsSubtitleFile(name string) bool {
	return subDemuxers[strings.ToLower(filepath.Ext(name))] != ""
}

// SubtitleFile converts a whole subtitle file to cues. ffmpeg insists on UTF-8,
// and plenty of .srt files predate it: anything that isn't valid UTF-8 (or
// UTF-16, which ffmpeg recognises by its byte-order mark) is read as
// Windows-1252, the likeliest by far for western European ones.
func SubtitleFile(ctx context.Context, path string) ([]Cue, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > maxSubtitleFile {
		return nil, errors.New("not a subtitle file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	args := []string{"-f", subDemuxers[strings.ToLower(filepath.Ext(path))]}
	if !utf8.Valid(raw) && !hasUTF16BOM(raw) {
		args = append(args, "-sub_charenc", "CP1252")
	}
	out, err := runSubtitles(ctx, "", append(args, "-i", "file:"+path, "-map", "0:s:0", "-f", "webvtt", "pipe:1")...)
	if err != nil {
		return nil, err
	}
	return parseVTT(out), nil
}

func hasUTF16BOM(b []byte) bool {
	return len(b) >= 2 && (b[0] == 0xff && b[1] == 0xfe || b[0] == 0xfe && b[1] == 0xff)
}

func runSubtitles(ctx context.Context, stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, subTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", append([]string{"-v", "error"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		lines := strings.Split(strings.TrimSpace(string(exit.Stderr)), "\n")
		return "", fmt.Errorf("subtitles: %w: %s", err, lines[len(lines)-1])
	}
	return string(out), err
}

// parseVTT reads the cues out of a WebVTT document as ffmpeg writes it: blocks
// separated by blank lines, a timing line, then the text. Cue settings and
// anything that isn't a cue are ignored.
func parseVTT(doc string) []Cue {
	cues := []Cue{}
	for block := range strings.SplitSeq(strings.ReplaceAll(doc, "\r\n", "\n"), "\n\n") {
		lines := strings.Split(strings.Trim(block, "\n"), "\n")
		for i, line := range lines {
			from, rest, ok := strings.Cut(line, " --> ")
			if !ok {
				continue
			}
			to, _, _ := strings.Cut(rest, " ")
			start, ok1 := vttTime(from)
			end, ok2 := vttTime(to)
			text := strings.TrimSpace(strings.Join(lines[i+1:], "\n"))
			if ok1 && ok2 && end > start && text != "" {
				cues = append(cues, Cue{start, end, escapeCue(text)})
			}
			break
		}
	}
	return cues
}

// escapeCue escapes every "<" that doesn't open one of the tags ffmpeg writes
// (b, i, u). It passes the others through as they are, and the browser takes
// "a < b" for an unfinished tag and drops the rest of the line.
func escapeCue(text string) string {
	parts := strings.Split(text, "<")
	for i, p := range parts[1:] {
		tag, _, closed := strings.Cut(strings.TrimPrefix(p, "/"), ">")
		if closed && (tag == "b" || tag == "i" || tag == "u") {
			parts[i+1] = "<" + p
		} else {
			parts[i+1] = "&lt;" + p
		}
	}
	return strings.Join(parts, "")
}

// vttTime parses [hh:]mm:ss.mmm.
func vttTime(s string) (float64, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	t := 0.0
	for _, p := range parts {
		v, err := strconv.ParseFloat(p, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		t = t*60 + v
	}
	return t, true
}
