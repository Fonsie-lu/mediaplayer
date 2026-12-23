package transcode

import (
	"slices"
	"strings"
	"testing"
)

func TestPickPreferredAudio(t *testing.T) {
	cases := []struct {
		name   string
		tracks []AudioTrack
		want   int
	}{
		{"empty", nil, 0},
		{"english wins over default", []AudioTrack{
			{Index: 0, Language: "ger", Default: true},
			{Index: 1, Language: "eng"},
		}, 1},
		{"default when no english", []AudioTrack{
			{Index: 0, Language: "ger"},
			{Index: 1, Language: "fre", Default: true},
		}, 1},
		{"first as fallback", []AudioTrack{
			{Index: 0, Language: "ger"},
			{Index: 1, Language: "fre"},
		}, 0},
	}
	for _, c := range cases {
		if got := pickPreferredAudio(c.tracks); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

// probeJSON is a trimmed ffprobe -show_format -show_streams document.
func probeJSON(format, start, vcodec, pixFmt, fieldOrder, acodec string) []byte {
	return []byte(`{"format":{"format_name":"` + format + `","duration":"120.0","start_time":"` + start + `"},
		"streams":[
			{"codec_type":"video","codec_name":"` + vcodec + `","width":1920,"height":1080,
			 "pix_fmt":"` + pixFmt + `","field_order":"` + fieldOrder + `"},
			{"codec_type":"audio","codec_name":"` + acodec + `","tags":{"language":"eng"}}]}`)
}

func TestParseProbeDirectPlay(t *testing.T) {
	cases := []struct {
		name   string
		doc    []byte
		direct bool
	}{
		{"8-bit h264 mkv", probeJSON("matroska,webm", "0.000", "h264", "yuv420p", "progressive", "aac"), true},
		{"full-range 8-bit h264", probeJSON("mov,mp4,m4a,3gp,3g2,mj2", "0.000", "h264", "yuvj420p", "progressive", "aac"), true},
		// Hi10P shares the codec name, but only some browsers decode it: not
		// without the client saying so (TestDirectForCaps).
		{"10-bit h264", probeJSON("matroska,webm", "0.000", "h264", "yuv420p10le", "progressive", "aac"), false},
		{"4:4:4 h264", probeJSON("matroska,webm", "0.000", "h264", "yuv444p", "progressive", "aac"), false},
		// VP9/AV1 decoders do handle 10-bit.
		{"10-bit vp9", probeJSON("matroska,webm", "0.000", "vp9", "yuv420p10le", "progressive", "opus"), true},
		{"hevc", probeJSON("matroska,webm", "0.000", "hevc", "yuv420p", "progressive", "aac"), false},
		{"mpegts container", probeJSON("mpegts", "5001.379", "h264", "yuv420p", "progressive", "aac"), false},
		{"flac audio", probeJSON("matroska,webm", "0.000", "h264", "yuv420p", "progressive", "flac"), true},
		{"ac3 audio", probeJSON("matroska,webm", "0.000", "h264", "yuv420p", "progressive", "ac3"), false},
		// ffprobe leaving pix_fmt out must not demote a file to a transcode.
		{"unknown pix_fmt", probeJSON("matroska,webm", "0.000", "h264", "", "progressive", "aac"), true},
	}
	for _, c := range cases {
		r, err := parseProbe(c.doc)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if r.Direct != c.direct {
			t.Errorf("%s: Direct = %t, want %t", c.name, r.Direct, c.direct)
		}
	}
}

// The container start time is what every raw PTS has to be rebased by; for a
// broadcast recording it is thousands of seconds, not zero.
func TestParseProbeStartTimeAndInterlace(t *testing.T) {
	r, err := parseProbe(probeJSON("mpegts", "30001.389978", "mpeg2video", "yuv420p", "tt", "mp2"))
	if err != nil {
		t.Fatal(err)
	}
	if r.StartTime != 30001.389978 {
		t.Errorf("StartTime = %v, want the container start_time", r.StartTime)
	}
	if !r.Interlaced {
		t.Error("field_order tt not reported as interlaced")
	}
	for _, order := range []string{"progressive", "unknown", ""} {
		r, err := parseProbe(probeJSON("mpegts", "0", "h264", "yuv420p", order, "aac"))
		if err != nil {
			t.Fatal(err)
		}
		if r.Interlaced {
			t.Errorf("field_order %q reported as interlaced", order)
		}
	}
}

// The browser plays a raw file's default (or first) track, so direct play must
// judge that track — not merely the first — and, for remuxable h264, step
// aside when the preferred track is a different one.
func TestParseProbeDirectAudioTrack(t *testing.T) {
	doc := func(vcodec, a0, a1 string, a0Default bool) []byte {
		def := "0"
		if a0Default {
			def = "1"
		}
		return []byte(`{"format":{"format_name":"matroska,webm","duration":"60"},
			"streams":[
			{"codec_type":"video","codec_name":"` + vcodec + `","pix_fmt":"yuv420p"},
			{"codec_type":"audio","codec_name":"` + a0 + `","tags":{"language":"ger"},"disposition":{"default":` + def + `}},
			{"codec_type":"audio","codec_name":"` + a1 + `","tags":{"language":"eng"}}]}`)
	}
	cases := []struct {
		name string
		doc  []byte
		want bool
	}{
		{"h264, browser plays German, English preferred", doc("h264", "aac", "aac", true), false},
		{"vp9, same mismatch: tolerated over a re-encode", doc("vp9", "opus", "opus", true), true},
		{"browser track undecodable", doc("vp9", "ac3", "opus", true), false},
	}
	for _, c := range cases {
		r, err := parseProbe(c.doc)
		if err != nil {
			t.Fatal(err)
		}
		if r.Direct != c.want {
			t.Errorf("%s: Direct = %t, want %t", c.name, r.Direct, c.want)
		}
	}
}

func TestParseProbeDurationFallsBackToStreams(t *testing.T) {
	r, err := parseProbe([]byte(`{"format":{"format_name":"flv","duration":"N/A"},
		"streams":[{"codec_type":"video","codec_name":"h264","duration":"42.5"},
		{"codec_type":"audio","codec_name":"aac","duration":"42.0"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if r.Duration != 42.5 {
		t.Errorf("Duration = %v, want 42.5 from the longest stream", r.Duration)
	}
}

// What only some browsers decode is direct for the clients that claim it, and
// the verdict names the claims it rests on so they can be withdrawn.
func TestDirectForCaps(t *testing.T) {
	all := ParseCaps("h264-10,hevc,hevc-10,ac3,eac3")
	cases := []struct {
		name, vcodec, pixFmt, acodec string
		caps                         Caps
		want                         bool
		uses                         []string
	}{
		{"hi10p claimed", "h264", "yuv420p10le", "aac", all, true, []string{CapH264Hi10}},
		{"hevc claimed", "hevc", "yuv420p", "aac", all, true, []string{CapHEVC}},
		{"hevc main 10 is a claim of its own", "hevc", "yuv420p10le", "aac", ParseCaps("hevc"), false, nil},
		{"video and audio claims", "hevc", "yuv420p10le", "eac3", all, true, []string{CapHEVC10, CapEAC3}},
		{"audio unclaimed", "h264", "yuv420p", "ac3", ParseCaps("hevc"), false, nil},
		{"baseline rests on nothing", "h264", "yuv420p", "aac", all, true, nil},
		{"4:4:4 has no cap", "h264", "yuv444p", "aac", all, false, nil},
		{"dts decodes nowhere", "h264", "yuv420p", "dts", all, false, nil},
	}
	for _, c := range cases {
		r, err := parseProbe(probeJSON("matroska,webm", "0", c.vcodec, c.pixFmt, "progressive", c.acodec))
		if err != nil {
			t.Fatal(err)
		}
		uses, ok := r.DirectFor(c.caps)
		if ok != c.want || !slices.Equal(uses, c.uses) {
			t.Errorf("%s: DirectFor = %v, %t, want %v, %t", c.name, uses, ok, c.uses, c.want)
		}
	}
}

func TestParseProbeSkipsCoverArt(t *testing.T) {
	r, err := parseProbe([]byte(`{"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","duration":"60"},
		"streams":[
		{"codec_type":"video","codec_name":"mjpeg","width":600,"height":600,"disposition":{"attached_pic":1}},
		{"codec_type":"video","codec_name":"h264","width":1920,"height":1080,"pix_fmt":"yuv420p",
		 "color_transfer":"smpte2084","side_data_list":[{"side_data_type":"Display Matrix","rotation":-90}]},
		{"codec_type":"audio","codec_name":"aac"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if r.VCodec != "h264" || r.Height != 1080 {
		t.Errorf("video = %s %dp, want the film, not its cover", r.VCodec, r.Height)
	}
	if !r.HDR() {
		t.Error("smpte2084 not reported as HDR")
	}
	// mpegts can't carry the rotation, so a copy would play sideways; the raw
	// file is fine.
	if _, ok := r.Remuxable(nil); !r.Rotated || ok || !r.Direct {
		t.Errorf("Rotated=%t Remuxable=%t Direct=%t, want true, false, true", r.Rotated, ok, r.Direct)
	}
}

// The index is ffmpeg's 0:s:N, which counts the tracks we can't offer too.
func TestParseProbeSubtitleTracks(t *testing.T) {
	r, err := parseProbe([]byte(`{"format":{"format_name":"matroska,webm","duration":"60"},
		"streams":[
		{"codec_type":"subtitle","codec_name":"dvb_teletext"},
		{"codec_type":"subtitle","codec_name":"subrip","tags":{"language":"ENG"}},
		{"codec_type":"subtitle","codec_name":"hdmv_pgs_subtitle","disposition":{"forced":1}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []SubtitleTrack{
		{Index: 1, Language: "eng", Codec: "subrip"},
		{Index: 2, Codec: "hdmv_pgs_subtitle", Forced: true, Image: true},
	}
	if !slices.Equal(r.SubtitleTracks, want) {
		t.Errorf("SubtitleTracks = %+v, want %+v", r.SubtitleTracks, want)
	}
}

// hls.js refuses E-AC-3 in mpegts, so no claim makes it copyable there.
func TestCopyableAudio(t *testing.T) {
	caps := ParseCaps("ac3,eac3")
	for codec, want := range map[string]bool{"aac": true, "mp3": true, "ac3": true, "eac3": false, "dts": false, "": false} {
		if _, ok := CopyableAudio(codec, caps); ok != want {
			t.Errorf("CopyableAudio(%q) = %t, want %t", codec, ok, want)
		}
	}
	if _, ok := CopyableAudio("ac3", nil); ok {
		t.Error("ac3 copied for a client that never claimed it")
	}
}

// A bare video stream must be refused with a reason. ffprobe gives most of them
// no length, and this one a made-up fraction of a second.
func TestParseProbeRefusesRawStreams(t *testing.T) {
	for _, format := range []string{"h264", "hevc", "mpegvideo", "jpeg_pipe"} {
		_, err := parseProbe([]byte(`{"format":{"format_name":"` + format + `","duration":"0.078405"},
			"streams":[{"codec_type":"video","codec_name":"x","width":640,"height":360}]}`))
		if err == nil || !strings.Contains(err.Error(), "without a container") {
			t.Errorf("%s: err = %v", format, err)
		}
	}
	// The same codec inside a container is the normal case.
	if _, err := parseProbe([]byte(`{"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","duration":"10"},
		"streams":[{"codec_type":"video","codec_name":"h264","width":640,"height":360}]}`)); err != nil {
		t.Errorf("mp4: %v", err)
	}
}
