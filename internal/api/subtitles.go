package api

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"mediaplayer/internal/transcode"
)

// subWindow is how many seconds of an embedded track one request returns. The
// client asks for "the window at t" and is told where it began and ended, so
// this is the only place that knows the grid.
const subWindow = 120.0

// sidecar is a subtitle file sitting next to a video: movie.srt, movie.en.srt.
type sidecar struct {
	File     string `json:"file"`     // name within the video's directory
	Language string `json:"language"` // what stands between the two names, "" when nothing does
}

// findSidecars lists the subtitle files belonging to the video at rel under
// root. Any failure means none: the video plays without.
func findSidecars(root, rel string) []sidecar {
	out := []sidecar{}
	dir := filepath.Dir(rel)
	full, err := safeJoin(root, dir)
	if err != nil {
		return out
	}
	entries, err := os.ReadDir(full)
	if err != nil {
		return out
	}
	for _, e := range entries {
		lang, ok := sidecarLanguage(filepath.Base(rel), e.Name())
		if !ok || e.IsDir() {
			continue
		}
		// A link out of the mount would be refused when opened; don't offer it.
		if _, err := safeJoin(root, filepath.Join(dir, e.Name())); err != nil {
			continue
		}
		out = append(out, sidecar{File: e.Name(), Language: lang})
	}
	return out
}

// sidecarLanguage reports whether file is a subtitle file belonging to the
// video of the given name, and the tag between the two: "en" for movie.en.srt
// next to movie.mkv, "" for movie.srt. The dot is required, or "part 1.mkv"
// would claim "part 10.srt".
func sidecarLanguage(video, file string) (lang string, ok bool) {
	if !transcode.IsSubtitleFile(file) {
		return "", false
	}
	stem := strings.ToLower(strings.TrimSuffix(video, filepath.Ext(video)))
	name := strings.ToLower(strings.TrimSuffix(file, filepath.Ext(file)))
	rest, ok := strings.CutPrefix(name, stem)
	if !ok || (rest != "" && rest[0] != '.') {
		return "", false
	}
	return strings.TrimPrefix(rest, "."), true
}

// subtitles returns cues as JSON, timed on the player's clock.
//
// Query: mount, path, and either track + t (an embedded text track, the window
// containing second t) or file (a sidecar by name, returned whole). The reply's
// start/end say which stretch of the video it covers.
func (h *Handler) subtitles(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	rel := query.Get("path")
	mount, full, ok := h.queryTarget(w, r)
	if !ok {
		return
	}
	probe, err := transcode.Probe(full)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "probe failed: "+err.Error())
		return
	}

	var cues []transcode.Cue
	start, end := 0.0, probe.Duration
	if file := query.Get("file"); file != "" {
		// Only a file the probe would have listed, so the name can't be used to
		// read anything else in the mount.
		if _, ok := sidecarLanguage(filepath.Base(rel), file); !ok || file != filepath.Base(file) {
			writeErr(w, http.StatusBadRequest, "not a subtitle file of this video")
			return
		}
		path, err := safeJoin(mount.Path, filepath.Join(filepath.Dir(rel), file))
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		cues, err = transcode.SubtitleFile(r.Context(), path)
		if err != nil {
			h.subtitlesFailed(w, r, rel, err)
			return
		}
	} else {
		track, err := strconv.Atoi(query.Get("track"))
		if err != nil || !hasTextTrack(probe, track) {
			writeErr(w, http.StatusBadRequest, "no such text track")
			return
		}
		t, _ := strconv.ParseFloat(query.Get("t"), 64)
		start, end = subtitleWindow(t, probe.Duration)
		cues, err = transcode.SubtitleWindow(r.Context(), full, track, probe.StartTime, start, end)
		if err != nil {
			h.subtitlesFailed(w, r, rel, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"start": start, "end": end, "cues": cues})
}

// subtitlesFailed answers a failed extraction, unless the client has gone (a
// seek aborts the window it no longer needs), which is no failure.
func (h *Handler) subtitlesFailed(w http.ResponseWriter, r *http.Request, rel string, err error) {
	if r.Context().Err() != nil {
		return
	}
	log.Printf("subtitles %s: %v", filepath.Base(rel), err)
	writeErr(w, http.StatusInternalServerError, "cannot read these subtitles")
}

func hasTextTrack(probe *transcode.ProbeResult, n int) bool {
	for _, t := range probe.SubtitleTracks {
		if t.Index == n {
			return !t.Image
		}
	}
	return false
}

// subtitleWindow is the subWindow-grid interval containing t, clamped to the
// video. Anything that isn't a position in it (NaN included) means the first.
func subtitleWindow(t, dur float64) (start, end float64) {
	if t > 0 && (t < dur || dur <= 0) {
		start = float64(int(t/subWindow)) * subWindow
	}
	if dur <= 0 { // unknown length; the read ends where the file does
		return start, start + subWindow
	}
	return start, min(start+subWindow, dur)
}
