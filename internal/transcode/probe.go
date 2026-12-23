package transcode

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type AudioTrack struct {
	Index    int    `json:"index"`    // audio-stream-relative index (0-based among audio streams)
	Language string `json:"language"` // ISO 639-2/T language tag, e.g. "eng"
	Title    string `json:"title"`
	Codec    string `json:"codec"`
	Default  bool   `json:"default"`
}

// SubtitleTrack is one embedded subtitle stream the player can offer. Codecs
// neither list below knows (teletext, CEA-608) are left out of the probe, since
// ffmpeg could do nothing with them here.
type SubtitleTrack struct {
	Index    int    `json:"index"` // subtitle-stream-relative index, as in ffmpeg's 0:s:N
	Language string `json:"language"`
	Title    string `json:"title"`
	Codec    string `json:"codec"`
	Forced   bool   `json:"forced"`
	// Image marks bitmap subtitles: there is no text to hand the browser, so
	// showing them means burning them into a transcode (BurnIn).
	Image bool `json:"image"`
}

// textSubCodecs convert to WebVTT; imageSubCodecs are pictures.
var textSubCodecs = map[string]bool{
	"subrip": true, "srt": true, "ass": true, "ssa": true, "mov_text": true,
	"webvtt": true, "text": true, "microdvd": true, "subviewer": true,
}

var imageSubCodecs = map[string]bool{
	"hdmv_pgs_subtitle": true, "dvd_subtitle": true, "dvb_subtitle": true, "xsub": true,
}

type ProbeResult struct {
	Container string  `json:"container"`
	VCodec    string  `json:"vcodec"`
	ACodec    string  `json:"acodec"`
	Width     int     `json:"width"`
	Height    int     `json:"height"`
	Duration  float64 `json:"duration"`
	// StartTime is the container's start_time: the source PTS that ffmpeg's
	// -ss counts from. Matroska and mp4 start at (or a few ms off) zero, but an
	// mpegts recording carries the broadcast clock — thousands of seconds —
	// so every raw PTS ffprobe reports has to be rebased by it before it can be
	// compared with a playlist position. See Origin on BatchSpec.
	StartTime float64 `json:"start_time"`
	// PixFmt and Interlaced feed the browser-compatibility checks: 10-bit or
	// 4:2:2/4:4:4 h264 decodes in few browsers, and interlaced video shows
	// combing unless the transcode deinterlaces it.
	PixFmt     string `json:"pix_fmt"`
	Interlaced bool   `json:"interlaced"`
	// Transfer is the video's color_transfer; see HDR.
	Transfer string `json:"color_transfer"`
	// Rotated is set when the container asks for the picture to be turned (a
	// phone held upright). mpegts has nowhere to say so: see Remuxable.
	Rotated        bool            `json:"rotated"`
	Direct         bool            `json:"direct"` // every browser can play the source as it is; see DirectFor
	AudioTracks    []AudioTrack    `json:"audio_tracks"`
	SubtitleTracks []SubtitleTrack `json:"subtitle_tracks"`
	// PreferredAudio is the audio-stream-relative index we want to use by
	// default. English-tagged tracks win; otherwise a default-flagged track;
	// otherwise 0.
	PreferredAudio int `json:"preferred_audio"`
}

type ffprobeOut struct {
	Format struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
		StartTime  string `json:"start_time"`
	} `json:"format"`
	Streams []struct {
		CodecType     string `json:"codec_type"`
		CodecName     string `json:"codec_name"`
		Width         int    `json:"width"`
		Height        int    `json:"height"`
		PixFmt        string `json:"pix_fmt"`
		FieldOrder    string `json:"field_order"`
		ColorTransfer string `json:"color_transfer"`
		Duration      string `json:"duration"`
		Tags          struct {
			Language string `json:"language"`
			Title    string `json:"title"`
		} `json:"tags"`
		Disposition struct {
			Default     int `json:"default"`
			Forced      int `json:"forced"`
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
		SideData []struct {
			Rotation float64 `json:"rotation"`
		} `json:"side_data_list"`
	} `json:"streams"`
}

var directContainers = map[string]bool{
	"mov": true, "mp4": true, "m4a": true, "3gp": true, "3g2": true, "mj2": true,
	"webm": true, "matroska": true, // matroska often works in Chrome/Firefox if codec is right
}

// Caps is the set of formats a client says it can decode beyond the baseline
// every current browser shares. Support for these depends on the machine — a
// hardware decoder, a licensed codec, the platform's own media stack — so the
// server cannot know it and the player reports it (`caps` on /api/probe and
// /api/stream/open; web/js/api.js runs the tests behind the names).
//
// A cap is a claim, not a fact: Chromium answers yes for HEVC on the strength
// of the GPU driver, which with some flags then fails to decode it. Every verdict that rests on one
// therefore names it, so the player can withdraw the claim and ask again.
type Caps map[string]bool

const (
	CapH264Hi10 = "h264-10" // High 10 profile, common in anime encodes
	CapHEVC     = "hevc"
	CapHEVC10   = "hevc-10" // Main 10, which is what HDR and most 4K uses
	CapAC3      = "ac3"
	CapEAC3     = "eac3"
)

// ParseCaps reads the comma-separated `caps` query value. Unknown names are
// kept: nothing ever asks for them.
func ParseCaps(s string) Caps {
	c := Caps{}
	for name := range strings.SplitSeq(s, ",") {
		if name != "" {
			c[name] = true
		}
	}
	return c
}

var directACodecs = map[string]bool{
	"aac": true, "opus": true, "vorbis": true, "mp3": true, "flac": true,
}

// audioCaps are the audio codecs only some clients decode.
var audioCaps = map[string]string{"ac3": CapAC3, "eac3": CapEAC3}

// videoCap reports what a browser needs to decode the video stream as it is:
// nothing special (""), a cap, or — ok false — something not to be counted on.
// That includes 4:2:2 and 4:4:4 h264: Chromium plays the former, but they are
// too rare to be worth a cap.
//
// The pixel format matters as much as the codec name. 10-bit h264 shares its
// name with the 8-bit kind but only software decoders (Chromium on a desktop)
// take it. An unknown format is given the benefit of the doubt: refusing it
// would push every file ffprobe describes incompletely onto a full transcode.
// VP9 and AV1 decoders handle 10-bit fine and are not restricted.
func (r *ProbeResult) videoCap() (need string, ok bool) {
	eightBit := r.PixFmt == "" || r.PixFmt == "yuv420p" || r.PixFmt == "yuvj420p"
	tenBit := r.PixFmt == "yuv420p10le"
	switch r.VCodec {
	case "vp8", "vp9", "av1":
		return "", true
	case "h264":
		if tenBit {
			return CapH264Hi10, true
		}
		return "", eightBit
	case "hevc":
		if tenBit {
			return CapHEVC10, true
		}
		return CapHEVC, eightBit
	}
	return "", false
}

// Remuxable reports whether a client with caps can be sent the video stream
// copied into mpegts segments, and the cap that rests on ("" for none).
//
// Only h264 and HEVC have an mpegts mapping players read. A rotated picture is
// out because the rotation lives in the source container and would be lost;
// the transcode applies it.
func (r *ProbeResult) Remuxable(caps Caps) (need string, ok bool) {
	if (r.VCodec != "h264" && r.VCodec != "hevc") || r.Rotated {
		return "", false
	}
	need, ok = r.videoCap()
	return need, ok && (need == "" || caps[need])
}

// CopyableAudio reports whether an audio codec can be passed through into
// mpegts segments for a client with caps, and the cap that rests on. E-AC-3 is
// absent whatever the client says: hls.js refuses it in mpegts.
func CopyableAudio(codec string, caps Caps) (need string, ok bool) {
	switch codec {
	case "aac", "mp3":
		return "", true
	case "ac3":
		return CapAC3, caps[CapAC3]
	}
	return "", false
}

// HDR reports whether the video is graded for an HDR display (PQ or HLG).
// Squeezed into 8-bit SDR without tone mapping it comes out grey and flat.
func (r *ProbeResult) HDR() bool {
	return r.Transfer == "smpte2084" || r.Transfer == "arib-std-b67"
}

// interlacedOrders are ffprobe's field_order values for interlaced content
// ("progressive" and "unknown" are the others).
var interlacedOrders = map[string]bool{"tt": true, "bb": true, "tb": true, "bt": true}

// probeCache memoizes ffprobe results keyed by path + size + mtime. The
// player page probes a file and then opens a stream within the same second,
// which would otherwise run ffprobe twice on every video open.
var probeCache = newLRU[*ProbeResult](probeCacheMax)

const probeCacheMax = 512

// probeTimeout bounds one ffprobe run. A stalled network mount would
// otherwise hang the request — and the process — for as long as it stays
// stalled; a healthy probe takes well under a second.
const probeTimeout = time.Minute

// Probe describes the file at path. The result is cached and shared: treat it
// as read-only.
func Probe(path string) (*ProbeResult, error) {
	return probeCache.load(statKey(path), func() (*ProbeResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		defer cancel()
		out, err := exec.CommandContext(ctx, "ffprobe",
			"-v", "error",
			"-print_format", "json",
			"-show_format",
			"-show_streams",
			path,
		).Output()
		if err != nil {
			return nil, err
		}
		return parseProbe(out)
	})
}

// rawFormats are ffprobe's names for video streams with no container around
// them, which cameras and recorders write under all sorts of extensions (.vid,
// .h264, .m2v). They have no timestamps and no index: ffprobe finds no length,
// or makes one up from a bitrate, and a seek yields no frames at all.
var rawFormats = map[string]bool{
	"h264": true, "hevc": true, "vvc": true, "obu": true, "m4v": true, "mpegvideo": true, "h263": true,
	"h261": true, "vc1": true, "cavsvideo": true, "dirac": true, "mjpeg": true, "jpeg_pipe": true,
}

// parseProbe turns ffprobe's -show_format -show_streams JSON into a
// ProbeResult, including the direct-play verdict. Pure, so the stream-decision
// inputs can be tested without ffprobe.
func parseProbe(out []byte) (*ProbeResult, error) {
	var p ffprobeOut
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, err
	}
	if rawFormats[p.Format.FormatName] {
		return nil, fmt.Errorf("this is a bare %s stream without a container, so it has no length and can't be seeked; "+
			"put it in one first: ffmpeg -i FILE -c copy FILE.mp4", strings.TrimSuffix(p.Format.FormatName, "_pipe"))
	}
	r := &ProbeResult{Container: p.Format.FormatName}
	if d, err := strconv.ParseFloat(p.Format.Duration, 64); err == nil && d > 0 {
		r.Duration = d
	} else {
		// No container duration ("N/A" for some growing recordings): the longest stream's will do, where the
		// alternative is a file that can't be streamed at all.
		for _, st := range p.Streams {
			if d, err := strconv.ParseFloat(st.Duration, 64); err == nil && d > r.Duration {
				r.Duration = d
			}
		}
	}
	if st, err := strconv.ParseFloat(p.Format.StartTime, 64); err == nil {
		r.StartTime = st
	}
	audioIdx, subIdx := 0, 0
	for _, s := range p.Streams {
		switch s.CodecType {
		case "video":
			// The first real video stream, because that is the one every batch
			// maps (0:V:0) and every keyframe scan selects. Cover art is a
			// video stream too, and some files put it first.
			if r.VCodec == "" && s.Disposition.AttachedPic == 0 {
				r.VCodec = s.CodecName
				r.Width = s.Width
				r.Height = s.Height
				r.PixFmt = s.PixFmt
				r.Interlaced = interlacedOrders[s.FieldOrder]
				r.Transfer = s.ColorTransfer
				for _, sd := range s.SideData {
					r.Rotated = r.Rotated || sd.Rotation != 0
				}
			}
		case "audio":
			if r.ACodec == "" {
				r.ACodec = s.CodecName
			}
			r.AudioTracks = append(r.AudioTracks, AudioTrack{
				Index:    audioIdx,
				Language: strings.ToLower(s.Tags.Language),
				Title:    s.Tags.Title,
				Codec:    s.CodecName,
				Default:  s.Disposition.Default == 1,
			})
			audioIdx++
		case "subtitle":
			if textSubCodecs[s.CodecName] || imageSubCodecs[s.CodecName] {
				r.SubtitleTracks = append(r.SubtitleTracks, SubtitleTrack{
					Index:    subIdx,
					Language: strings.ToLower(s.Tags.Language),
					Title:    s.Tags.Title,
					Codec:    s.CodecName,
					Forced:   s.Disposition.Forced == 1,
					Image:    imageSubCodecs[s.CodecName],
				})
			}
			subIdx++ // skipped ones still count: 0:s:N does
		}
	}
	r.PreferredAudio = pickPreferredAudio(r.AudioTracks)
	_, r.Direct = r.DirectFor(nil)
	return r, nil
}

// DirectFor reports whether a client with caps can play the raw file, and which
// of its caps that rests on.
func (r *ProbeResult) DirectFor(caps Caps) (uses []string, ok bool) {
	containerOK := false
	// container is comma-separated list; at least one must be direct
	for c := range strings.SplitSeq(r.Container, ",") {
		containerOK = containerOK || directContainers[c]
	}
	need, ok := r.videoCap()
	if !containerOK || !ok || (need != "" && !caps[need]) {
		return nil, false
	}
	if need != "" {
		uses = append(uses, need)
	}
	if need, ok = r.directAudio(caps); !ok {
		return nil, false
	}
	if need != "" {
		uses = append(uses, need)
	}
	return uses, true
}

// browserAudio is the track a browser plays from the raw file: the
// default-flagged one, else the first. (HTMLMediaElement.audioTracks could
// switch it, but only Safari implements that.)
func browserAudio(tracks []AudioTrack) int {
	for _, t := range tracks {
		if t.Default {
			return t.Index
		}
	}
	return 0
}

// directAudio reports whether serving the raw file plays acceptable audio, and
// the cap that rests on: the track the browser picks must be decodable and,
// when the video could be remuxed cheaply instead, be the preferred one —
// otherwise an mkv whose default track is German plays German while the player
// shows English selected. For video that can't be remuxed a mismatch is
// tolerated: the only way to switch tracks there is a full re-encode, and the
// player still tries audioTracks and offers the selector.
func (r *ProbeResult) directAudio(caps Caps) (need string, ok bool) {
	if len(r.AudioTracks) == 0 {
		return "", true
	}
	played := browserAudio(r.AudioTracks)
	codec := r.AudioTracks[played].Codec
	if !directACodecs[codec] {
		if need = audioCaps[codec]; need == "" || !caps[need] {
			return "", false
		}
	}
	_, remuxable := r.Remuxable(caps)
	return need, played == r.PreferredAudio || !remuxable
}

// englishTags covers the common ISO 639 spellings that show up in mkv/mp4 tags.
var englishTags = map[string]bool{"eng": true, "en": true, "english": true}

// pickPreferredAudio picks the best audio track to default to. English wins;
// otherwise a track flagged as default; otherwise the first track.
func pickPreferredAudio(tracks []AudioTrack) int {
	for _, t := range tracks {
		if englishTags[t.Language] {
			return t.Index
		}
	}
	for _, t := range tracks {
		if t.Default {
			return t.Index
		}
	}
	return 0
}
