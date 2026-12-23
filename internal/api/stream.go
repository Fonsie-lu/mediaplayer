package api

import (
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"mediaplayer/internal/session"
	"mediaplayer/internal/transcode"
)

// probeReply is the probe as one client should see it: Direct (which shadows
// the embedded field) is the verdict for the caps it sent, DirectCaps the ones
// that verdict rests on.
type probeReply struct {
	*transcode.ProbeResult
	Direct     bool      `json:"direct"`
	DirectCaps []string  `json:"direct_caps"`
	Sidecars   []sidecar `json:"sidecars"`
}

func (h *Handler) probe(w http.ResponseWriter, r *http.Request) {
	mount, full, ok := h.queryTarget(w, r)
	if !ok {
		return
	}
	if _, err := os.Stat(full); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	res, err := transcode.Probe(full)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	reply := probeReply{ProbeResult: res, Sidecars: findSidecars(mount.Path, r.URL.Query().Get("path"))}
	reply.DirectCaps, reply.Direct = res.DirectFor(transcode.ParseCaps(r.URL.Query().Get("caps")))
	writeJSON(w, http.StatusOK, reply)
}

func (h *Handler) streamDirect(w http.ResponseWriter, r *http.Request) {
	_, full, ok := h.queryTarget(w, r)
	if !ok {
		return
	}
	// No session involved: the browser fetches the file itself. (This used to
	// close "the client's" HLS session, which with one cookie per browser was
	// any other tab's.)
	switch strings.ToLower(filepath.Ext(full)) {
	case ".mkv":
		w.Header().Set("Content-Type", "video/x-matroska")
	case ".ts", ".m2ts", ".mts":
		w.Header().Set("Content-Type", "video/mp2t")
	case ".webm":
		w.Header().Set("Content-Type", "video/webm")
	case ".mp4", ".m4v":
		w.Header().Set("Content-Type", "video/mp4")
	}
	http.ServeFile(w, r, full)
}

// remuxMaxSegment caps segment length in remux mode. Sources with very
// sparse keyframes would otherwise produce huge segments (slow seeks, big
// tmpfs spikes), so those fall back to a re-encode with forced keyframes.
const remuxMaxSegment = 30.0

// qualityHeights maps the player's quality selector to a height cap. Anything
// else ("", "auto", "source") means the source resolution.
var qualityHeights = map[string]int{"1080": 1080, "720": 720, "480": 480}

// hdrMaxHeight caps an HDR transcode unless the source resolution was asked for
// by name. Tone mapping is the most expensive thing a batch can do: measured on
// a fast 8-core desktop, 4K ran at 1.4x realtime against 4x once scaled down to
// 1080, which leaves an ordinary server no room to keep up. A big GPU does 4K at
// 3.7x, but how big the GPU is nobody has asked.
const hdrMaxHeight = 1080

// streamRequest is what a client asked for, as the query string gave it.
type streamRequest struct {
	Quality string
	Audio   string // audio-stream-relative index; anything invalid means the probed preference
	Burn    string // subtitle-stream-relative index of a bitmap track to draw in; "" for none
	Caps    transcode.Caps
}

// streamPlan is how a session will produce its segments: the whole
// remux-vs-transcode decision, as a value.
type streamPlan struct {
	MaxHeight  int
	AudioIdx   int
	CopyAudio  bool
	CopyVideo  bool      // remux mode
	Boundaries []float64 // remux segment boundaries, from the source origin
	ToneMap    string    // HDR transfer to convert from, "" for none
	Burn       *transcode.BurnIn
	// Caps are the client's claims this plan rests on. The player gets them
	// back, so that when playback fails it knows which to withdraw.
	Caps []string
}

func (p streamPlan) mode() string {
	if p.CopyVideo {
		return "remux"
	}
	return "transcode"
}

// planStream decides how to stream probe for req. keyframes supplies the
// source's keyframe times measured from its origin, and is only called when
// remux is on the table — it is the expensive part (a whole-file scan), which
// is also why it is a parameter: everything else here is pure and tested
// without ffprobe.
//
// Remux needs video the client decodes and mpegts can carry (see
// ProbeResult.Remuxable), no height cap, nothing to draw into the picture, and
// a keyframe layout that splits into segments of at most remuxMaxSegment.
// Anything else is transcoded.
func planStream(probe *transcode.ProbeResult, req streamRequest, keyframes func() ([]float64, error)) streamPlan {
	p := streamPlan{MaxHeight: qualityHeights[req.Quality], AudioIdx: probe.PreferredAudio}
	if a, err := strconv.Atoi(req.Audio); err == nil && a >= 0 && a < len(probe.AudioTracks) {
		p.AudioIdx = a
	}
	acodec := ""
	if p.AudioIdx < len(probe.AudioTracks) {
		acodec = probe.AudioTracks[p.AudioIdx].Codec
	}
	// No caps here: a transcode copies audio only in a batch with nothing to
	// trim, so the first batch would carry AC-3 and the rest AAC.
	_, p.CopyAudio = transcode.CopyableAudio(acodec, nil)
	burn, burning := burnTrack(probe, req.Burn)
	if need, ok := probe.Remuxable(req.Caps); ok && p.MaxHeight == 0 && !burning {
		// Unscannable, or keyframes too sparse to split on: re-encode instead.
		if kfs, err := keyframes(); err == nil && len(kfs) > 0 {
			b := transcode.BuildBoundaries(kfs, probe.Duration, session.SegDuration)
			if transcode.MaxGap(b) <= remuxMaxSegment {
				p.CopyVideo, p.Boundaries = true, b
				if need != "" {
					p.Caps = append(p.Caps, need)
				}
				if need, p.CopyAudio = transcode.CopyableAudio(acodec, req.Caps); need != "" && p.CopyAudio {
					p.Caps = append(p.Caps, need)
				}
				return p
			}
		}
	}
	if probe.HDR() {
		p.ToneMap = probe.Transfer
		if p.MaxHeight == 0 && req.Quality != "source" && probe.Height > hdrMaxHeight {
			p.MaxHeight = hdrMaxHeight
		}
	}
	if burning {
		w, h := outputSize(probe.Width, probe.Height, p.MaxHeight)
		p.Burn = &transcode.BurnIn{Track: burn, W: w, H: h}
	}
	return p
}

// burnTrack resolves a requested burn-in index to a bitmap subtitle track of
// the probed file. Text tracks don't qualify: the browser renders those.
func burnTrack(probe *transcode.ProbeResult, req string) (int, bool) {
	n, err := strconv.Atoi(req)
	if err != nil {
		return 0, false
	}
	for _, t := range probe.SubtitleTracks {
		if t.Index == n && t.Image {
			return n, true
		}
	}
	return 0, false
}

// outputSize is the frame size a transcode capped at maxHeight (0 = uncapped)
// produces, matching ffmpeg's scale=-2:min(maxHeight,ih).
func outputSize(w, h, maxHeight int) (int, int) {
	if maxHeight == 0 || h <= maxHeight {
		return w, h
	}
	return (w*maxHeight/h + 1) / 2 * 2, maxHeight
}

// streamOpen registers a transcode session. No ffmpeg yet — segments are
// produced on demand by streamHLS, so the client sees the full timeline
// immediately and can seek anywhere.
//
// Query: mount, path, q (quality: source/1080/720/480), audio
// (audio-stream-relative track index; defaults to the probed preference), burn
// (subtitle-stream-relative index of a bitmap track to draw in), caps (see
// transcode.Caps).
// The legacy `t` (start seconds) is accepted for backward compat but
// ignored: with VOD playlists the client seeks via standard HLS, not via a
// re-spawn at offset. See planStream for the remux-vs-transcode decision.
func (h *Handler) streamOpen(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	rel, q := query.Get("path"), query.Get("q")
	_, full, ok := h.queryTarget(w, r)
	if !ok {
		return
	}
	probe, err := transcode.Probe(full)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "probe failed: "+err.Error())
		return
	}
	if probe.Duration <= 0 {
		writeErr(w, http.StatusInternalServerError, "could not determine duration")
		return
	}
	plan := planStream(probe, streamRequest{
		Quality: q,
		Audio:   query.Get("audio"),
		Burn:    query.Get("burn"),
		Caps:    transcode.ParseCaps(query.Get("caps")),
	}, func() ([]float64, error) {
		return transcode.KeyframeTimes(full, probe.StartTime)
	})
	var hw *transcode.Hardware
	if !plan.CopyVideo && h.Hardware != nil {
		hw = h.Hardware()
	}
	if plan.ToneMap != "" && !(hw != nil && hw.ToneMap) && !transcode.CanToneMap() {
		plan.ToneMap = ""
	}

	// A keyframe scan can take minutes. Nobody would ever learn the ID of a
	// session registered for an open the client has already abandoned (a
	// quality switch, another video), so it would only hold a dir until the
	// reaper found it.
	if r.Context().Err() != nil {
		return
	}
	dir, err := session.MkdirTemp(session.SessTempPrefix)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	sess := &session.Session{
		Input:       full,
		Duration:    probe.Duration,
		MaxHeight:   plan.MaxHeight,
		AudioIdx:    plan.AudioIdx,
		Dir:         dir,
		Origin:      probe.StartTime,
		HW:          hw,
		Deinterlace: probe.Interlaced,
		Rotated:     probe.Rotated,
		ToneMap:     plan.ToneMap,
		Burn:        plan.Burn,
		CopyVideo:   plan.CopyVideo,
		CopyAudio:   plan.CopyAudio,
		Boundaries:  plan.Boundaries,
	}
	sid, err := h.Sessions.Add(sess)
	if err != nil {
		_ = os.RemoveAll(dir)
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	encoder := "copy"
	if !plan.CopyVideo {
		encoder = hw.Name()
	}
	log.Printf("[session %s] opened path=%s dur=%.1fs q=%s audio=%d mode=%s enc=%s acopy=%t deint=%t tonemap=%t burn=%t caps=%s origin=%.3f segs=%d dir=%s",
		sid, rel, probe.Duration, q, plan.AudioIdx, plan.mode(), encoder, plan.CopyAudio, sess.Deinterlace && !plan.CopyVideo,
		plan.ToneMap != "", plan.Burn != nil, strings.Join(plan.Caps, ","), probe.StartTime, sess.NumSegments(), dir)
	writeJSON(w, http.StatusOK, map[string]any{
		"session":  sid,
		"playlist": "/api/stream/hls/" + sid + "/playlist.m3u8",
		"duration": probe.Duration,
		"mode":     plan.mode(),
		"encoder":  encoder,
		"caps":     plan.Caps,
		"tonemap":  plan.ToneMap != "",
	})
}

// streamClose ends the session named by ?session=. The player sends it as a
// beacon on its way out of a stream, so the reply is never read; an unknown
// ID — already reaped, or closed twice — is not an error.
func (h *Handler) streamClose(w http.ResponseWriter, r *http.Request) {
	sid := r.URL.Query().Get("session")
	if sid == "" {
		writeErr(w, http.StatusBadRequest, "missing session")
		return
	}
	if h.Sessions.Close(sid) {
		log.Printf("[session %s] closed", sid)
	}
	writeOK(w)
}

// streamHLS handles both the playlist and the segments under
// /api/stream/hls/{sid}/{file}. The playlist is generated from session
// metadata; segments are transcoded on demand in ~1 min batches.
//
// file needs no path sanitising: it is one path segment (the mux's {file}
// wildcard cannot span a slash) and it is never joined onto anything — either
// it equals the playlist name, or ParseSegName validates it down to an int and
// the segment path is rebuilt from that.
func (h *Handler) streamHLS(w http.ResponseWriter, r *http.Request) {
	sid, file := r.PathValue("sid"), r.PathValue("file")
	sess, ok := h.Sessions.Get(sid)
	if !ok {
		writeErr(w, http.StatusNotFound, "no session")
		return
	}
	sess.Touch()

	if file == "playlist.m3u8" {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(sess.PlaylistText()))
		return
	}

	n, ok := transcode.ParseSegName(file)
	if !ok {
		writeErr(w, http.StatusBadRequest, "bad segment name")
		return
	}
	f, err := sess.EnsureSegment(r.Context(), n)
	if err != nil {
		switch {
		case r.Context().Err() != nil:
			// Client aborted the request (hls.js cancels segment loads on
			// seeks); nobody is listening for a response.
		case errors.Is(err, session.ErrSessionClosed):
			// Closed while this request waited: the same answer as a session
			// that was never there, which the player meets by reopening at
			// once (a 5xx would first sit through hls.js's retry backoff).
			writeErr(w, http.StatusNotFound, "no session")
		case errors.Is(err, session.ErrSegmentTimeout):
			writeErr(w, http.StatusGatewayTimeout, err.Error())
		default:
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	// Served from the handle EnsureSegment opened under the session lock:
	// another request's batch start can evict or clear the name at any moment
	// after that, and an open file survives it.
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "video/mp2t")
	// Scratch files gone from the server within minutes: a film's worth would
	// only fill the browser's disk cache.
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, file, st.ModTime(), f)
}
