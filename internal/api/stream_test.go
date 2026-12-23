package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"mediaplayer/internal/session"
	"mediaplayer/internal/transcode"
)

// keyframesEvery returns a keyframe source with one keyframe per gop seconds.
func keyframesEvery(gop, dur float64) func() ([]float64, error) {
	return func() ([]float64, error) {
		var kfs []float64
		for t := 0.0; t < dur; t += gop {
			kfs = append(kfs, t)
		}
		return kfs, nil
	}
}

func h264Probe() *transcode.ProbeResult {
	return &transcode.ProbeResult{
		VCodec: "h264", PixFmt: "yuv420p", Duration: 120,
		AudioTracks: []transcode.AudioTrack{
			{Index: 0, Codec: "ac3", Language: "ger"},
			{Index: 1, Codec: "aac", Language: "eng"},
		},
		PreferredAudio: 1,
	}
}

func TestPlanStreamRemuxesBrowserH264(t *testing.T) {
	p := planStream(h264Probe(), streamRequest{}, keyframesEvery(2, 120))
	if !p.CopyVideo || p.mode() != "remux" {
		t.Fatalf("mode = %s, want remux for 8-bit h264 at source quality", p.mode())
	}
	if p.Boundaries[0] != 0 || p.Boundaries[len(p.Boundaries)-1] != 120 {
		t.Errorf("Boundaries = %v, want 0 … duration", p.Boundaries)
	}
	if p.AudioIdx != 1 || !p.CopyAudio {
		t.Errorf("audio = %d copy=%t, want the preferred aac track, copied", p.AudioIdx, p.CopyAudio)
	}
}

func TestPlanStreamFallsBackToTranscode(t *testing.T) {
	hi10 := h264Probe()
	hi10.PixFmt = "yuv420p10le"
	hevc := h264Probe()
	hevc.VCodec = "hevc"
	cases := []struct {
		name      string
		probe     *transcode.ProbeResult
		q         string
		keyframes func() ([]float64, error)
		scans     bool // remux was possible until the keyframes said no
	}{
		// Neither is remuxed for a client that doesn't claim to decode it.
		{"10-bit h264", hi10, "", keyframesEvery(2, 120), false},
		{"not h264", hevc, "", keyframesEvery(2, 120), false},
		{"quality cap", h264Probe(), "720", keyframesEvery(2, 120), false},
		{"unscannable", h264Probe(), "", func() ([]float64, error) { return nil, errors.New("scan failed") }, true},
		{"sparse keyframes", h264Probe(), "", keyframesEvery(40, 120), true},
	}
	for _, c := range cases {
		scanned := false
		kf := func() ([]float64, error) { scanned = true; return c.keyframes() }
		p := planStream(c.probe, streamRequest{Quality: c.q}, kf)
		if p.CopyVideo || p.Boundaries != nil {
			t.Errorf("%s: mode = %s, want transcode", c.name, p.mode())
		}
		// The scan reads the whole file; it must not run when its answer
		// can't matter.
		if scanned != c.scans {
			t.Errorf("%s: keyframe scan ran = %t, want %t", c.name, scanned, c.scans)
		}
	}
}

func TestPlanStreamQualityAndAudio(t *testing.T) {
	p := planStream(h264Probe(), streamRequest{Quality: "480", Audio: "0"}, keyframesEvery(2, 120))
	if p.MaxHeight != 480 {
		t.Errorf("MaxHeight = %d, want 480", p.MaxHeight)
	}
	if p.AudioIdx != 0 || p.CopyAudio {
		t.Errorf("audio = %d copy=%t, want track 0 (ac3) re-encoded", p.AudioIdx, p.CopyAudio)
	}
	// An out-of-range or junk track falls back to the probed preference.
	for _, audio := range []string{"7", "-1", "x"} {
		if p := planStream(h264Probe(), streamRequest{Audio: audio}, keyframesEvery(2, 120)); p.AudioIdx != 1 {
			t.Errorf("audio=%q: AudioIdx = %d, want the preferred 1", audio, p.AudioIdx)
		}
	}
	if p := planStream(h264Probe(), streamRequest{Quality: "source"}, keyframesEvery(2, 120)); p.MaxHeight != 0 {
		t.Errorf("q=source: MaxHeight = %d, want no cap", p.MaxHeight)
	}
}

// Segments are scratch files gone within minutes; a cached copy would only
// fill the browser's disk cache.
func TestStreamHLSSegmentsNotCacheable(t *testing.T) {
	mux, mgr := testMux(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, transcode.SegName(0)), []byte("ts"), 0o644); err != nil {
		t.Fatal(err)
	}
	sid, _ := mgr.Add(&session.Session{Duration: 8, Dir: dir})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/stream/hls/"+sid+"/seg_00000.ts", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("segment: status %d, want 200", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

func TestPlanStreamRemuxesClaimedCodecs(t *testing.T) {
	hevc := h264Probe()
	hevc.VCodec, hevc.PixFmt = "hevc", "yuv420p10le"
	hevc.PreferredAudio = 0 // ac3
	p := planStream(hevc, streamRequest{Caps: transcode.ParseCaps("hevc-10,ac3")}, keyframesEvery(2, 120))
	if !p.CopyVideo || !p.CopyAudio || !slices.Equal(p.Caps, []string{"hevc-10", "ac3"}) {
		t.Errorf("mode=%s acopy=%t caps=%v, want both streams copied on the two claims", p.mode(), p.CopyAudio, p.Caps)
	}
	// A transcode copies audio in some batches and not others, so only a codec
	// every browser takes may be copied there.
	p = planStream(hevc, streamRequest{Quality: "720", Caps: transcode.ParseCaps("hevc-10,ac3")}, keyframesEvery(2, 120))
	if p.CopyVideo || p.CopyAudio || p.Caps != nil {
		t.Errorf("mode=%s acopy=%t caps=%v, want a transcode resting on no claim", p.mode(), p.CopyAudio, p.Caps)
	}
}

func TestPlanStreamHDR(t *testing.T) {
	probe := h264Probe()
	probe.VCodec, probe.PixFmt, probe.Transfer, probe.Width, probe.Height = "hevc", "yuv420p10le", "smpte2084", 3840, 1600
	for q, height := range map[string]int{"": 1080, "720": 720, "source": 0} {
		p := planStream(probe, streamRequest{Quality: q}, keyframesEvery(2, 120))
		if p.ToneMap != "smpte2084" || p.MaxHeight != height {
			t.Errorf("q=%q: tonemap=%q height=%d, want tone mapping at %d", q, p.ToneMap, p.MaxHeight, height)
		}
	}
	// A client that decodes it gets the HDR untouched.
	if p := planStream(probe, streamRequest{Caps: transcode.ParseCaps("hevc-10")}, keyframesEvery(2, 120)); p.ToneMap != "" || !p.CopyVideo {
		t.Errorf("mode=%s tonemap=%q, want a plain remux", p.mode(), p.ToneMap)
	}
}

func TestPlanStreamBurnIn(t *testing.T) {
	probe := h264Probe()
	probe.Width, probe.Height = 1920, 800
	probe.SubtitleTracks = []transcode.SubtitleTrack{{Index: 0}, {Index: 3, Image: true}}
	p := planStream(probe, streamRequest{Burn: "3", Quality: "480"}, keyframesEvery(2, 120))
	if p.CopyVideo || p.Burn == nil || *p.Burn != (transcode.BurnIn{Track: 3, W: 1152, H: 480}) {
		t.Errorf("mode=%s burn=%+v, want track 3 on a 1152x480 transcode", p.mode(), p.Burn)
	}
	// Text tracks, unknown ones and junk change nothing: still a remux.
	for _, burn := range []string{"0", "1", "-1", "x", ""} {
		if p := planStream(probe, streamRequest{Burn: burn}, keyframesEvery(2, 120)); p.Burn != nil || !p.CopyVideo {
			t.Errorf("burn=%q: mode=%s burn=%+v, want it ignored", burn, p.mode(), p.Burn)
		}
	}
}
