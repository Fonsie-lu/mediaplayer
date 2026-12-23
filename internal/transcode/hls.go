package transcode

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// SegPattern is the segment filename format: ffmpeg's output pattern, the
// name the session checks for completeness, and the name the HLS handler
// parses back are all this one format. It lives here because transcode is the
// package the others import, and a literal repeated in three packages would
// let a rename silently produce segments nobody looks for (the same reasoning
// as session.SessTempPrefix) instead of failing to compile.
const SegPattern = "seg_%05d.ts"

const segPrefix, segSuffix = "seg_", ".ts"

// SegName is the on-disk filename of segment n.
func SegName(n int) string { return fmt.Sprintf(SegPattern, n) }

// ParseSegName is SegName's inverse, reporting false for anything that isn't a
// segment filename.
func ParseSegName(name string) (int, bool) {
	if !strings.HasPrefix(name, segPrefix) || !strings.HasSuffix(name, segSuffix) {
		return 0, false
	}
	// Atoi accepts a leading "-", so reject negatives explicitly: this is the
	// gate an untrusted URL path segment passes through, and a negative index
	// should read as "not a segment name" rather than reach a range check.
	n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, segPrefix), segSuffix))
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// Batch is a short-lived ffmpeg invocation that emits a contiguous range of
// HLS segments [StartSeg, StartSeg+Count). Each batch covers ~1 min of
// video — when the client seeks elsewhere, the running batch is stopped and
// a fresh one spawned at the new offset. This keeps RAM bounded (segments
// outside the active window get evicted by the session) and honors the
// spec's "do not transcode the whole video at once" rule.
type Batch struct {
	Dir      string
	StartSeg int
	Count    int
	Cmd      *exec.Cmd

	// Sequential marks batches produced by the segment muxer (remux mode),
	// which has no temp_file flag: a segment file is only known-complete
	// once its successor exists or ffmpeg has exited. The hls muxer
	// (encode mode) renames segments into place atomically instead.
	Sequential bool

	// Hardware marks batches encoded on a GPU; see Failed.
	Hardware bool

	failed   atomic.Bool // set before done closes; see Failed
	started  time.Time   // before ffmpeg ran: older files in range predate it
	stopping atomic.Bool // Stop was called; see Stopping
	done     chan struct{}
	once     sync.Once
}

// BatchSpec describes one ffmpeg batch.
//
// StartSec/DurSec are given explicitly rather than derived from StartSeg
// because remux mode splits on source keyframes, so segments are not on a
// uniform SegDur grid.
type BatchSpec struct {
	Input    string
	Dir      string
	StartSeg int     // index of the first emitted segment
	Count    int     // number of segments this batch produces
	StartSec float64 // source time of the first segment
	DurSec   float64 // total batch duration
	SegDur   float64 // target segment duration (split threshold)

	MaxHeight int // 0 = keep source resolution (encode mode only)
	AudioIdx  int // audio-stream-relative index to map

	// Origin is the source's container start_time (ProbeResult.StartTime).
	// Every time in a spec — StartSec, SplitTimes, the playlist — is measured
	// from it, because that is what -ss counts from; the landing probes see
	// raw PTS and subtract it. Zero-ish for Matroska/mp4, the broadcast clock
	// for an mpegts recording.
	Origin float64

	// HW (encode mode only) is the GPU to encode on, nil for software.
	HW *Hardware

	// Rotated says the container asks for the picture to be turned, which
	// ffmpeg does by itself as long as it can touch the frames.
	Rotated bool

	// Deinterlace (encode mode only) runs the video through bwdif first.
	// Browsers display interlaced frames as-is, combing and all.
	Deinterlace bool

	// ToneMap (encode mode only) is the source's HDR transfer function
	// (ProbeResult.Transfer), "" for SDR. See toneMapFilter.
	ToneMap string

	// Burn (encode mode only) draws a bitmap subtitle track into the picture.
	Burn *BurnIn

	// CopyVideo enables remux mode: the source h264 stream is copied
	// bit-for-bit and segments split on existing keyframes. CopyAudio
	// likewise passes the audio stream through (codec must be valid in
	// mpegts and browser-decodable, e.g. aac/mp3).
	CopyVideo bool
	CopyAudio bool

	// SplitTimes (remux mode) are the source times (from Origin) of the
	// batch's internal segment boundaries — keyframe timestamps for segments
	// StartSeg+1 .. StartSeg+Count-1.
	SplitTimes []float64
}

// BurnIn names a bitmap subtitle track to draw into the video, and the size of
// the frames it is drawn on.
type BurnIn struct {
	Track int // subtitle-stream-relative index
	W, H  int // output frame size, after any height cap
}

// batchPlan is everything NewBatch decides before it can build an ffmpeg
// command line: where to seek, where the content that seek reaches actually
// begins, and how much of it must be trimmed back off.
//
// Splitting it out is what makes the command line testable — planning needs
// ffmpeg probes against a real file, building the args from a plan needs
// nothing at all.
type batchPlan struct {
	// seekAt is the -ss value: StartSec, or earlier when the landing overshot.
	seekAt float64
	// anchor is the source time at which the batch's content actually begins:
	// the PTS of the first packet copied (remux), or StartSec minus the lead
	// (encode). Remux measures its segment split times from it, since that is
	// where the muxer starts counting, and both modes stretch -t by however
	// much earlier than StartSec it sits.
	anchor float64
	// backoff (encode) is how many seconds before StartSec decoding begins. All
	// but `lead` of it is cut back off by the trim filter.
	backoff float64
	// lead (encode) is how much of the backoff is kept, so the first segment
	// starts before the playlist position it is advertised at. See segmentLead.
	lead float64
}

// segmentLead is how far before its advertised playlist position a batch's
// first segment begins.
//
// Without it, a seek that lands within a few tens of milliseconds of a segment
// boundary does not play. The media a segment carries never starts exactly at
// the playlist position it is advertised at: the encoder's first frame lands on
// the source's frame grid rather than on our 4s one, AAC priming shifts the
// audio, and hls.js re-derives each fragment's start from the PTS it parses —
// measured, the first sample sits 20-80ms late. A playhead inside that window
// is in a hole, so hls.js goes and fetches the *previous* segment to fill it,
// and on this server fetching a segment no batch covers stops the batch that
// was started for the seek target milliseconds earlier and spawns another one.
// The player then waits for both, from scratch; on a slow source that is
// seconds per round trip, and enough round trips exhaust its retry budget and
// end the stream in a fatal error.
//
// Starting the batch a little early makes its first segment — the one a seek
// actually lands on — cover its whole advertised range with margin, so
// whichever fragment the player picks for a position already contains it. The
// cost is `lead` seconds of duplicated decoding per batch (a few percent of one
// segment, once per 16) and an overlap that MSE resolves by keeping the newer
// append.
//
// Encode mode only. Remux was tried and reverted: its -output_ts_offset undoes
// the -ss rebase exactly, which holds only while the seek lands where it was
// aimed, and aiming a lead earlier makes correctSeek walk back past whole GOPs
// on a sparse-keyframe source. Measured, that put a batch's media seconds away
// from where the playlist said and left the playhead permanently unbuffered —
// worse than the ~20-45ms exposure it was meant to close, which is itself the
// smallest of the two modes because copied packets carry their own timestamps.
const segmentLead = 0.25

// leadFor is the lead a batch starting at startSec can have: the full
// segmentLead, less at the head of the video, none at all for the batch that
// starts at 0 — there is nothing before it to start early from, and it is also
// the one batch whose position no seek can land in front of.
func leadFor(startSec float64) float64 {
	return math.Max(0, math.Min(segmentLead, startSec))
}

// burnPreroll is how much earlier a burn-in batch starts decoding, so that a
// subtitle already on screen at the batch's first frame is drawn on it. Bitmap
// subtitles are sent once, when they appear: starting any later than that, the
// picture has none until the next one, and every batch seam that falls inside a
// line of dialogue would blink it away. Longer than nearly any subtitle stays
// up, at the price of a few seconds of extra decoding per batch.
const burnPreroll = 6.0

// encodeTarget is where an encode batch wants its content to start, before the
// back-off walk finds out where a seek really lands.
func encodeTarget(spec BatchSpec, lead float64) float64 {
	want := spec.StartSec - lead
	if spec.Burn != nil {
		want = math.Max(0, want-burnPreroll)
	}
	return want
}

// planBatch decides the seek correction for spec by probing the input.
//
// Where -ss lands is container-dependent. Containers with a real keyframe
// index (matroska cues, mp4 stss) seek to a keyframe at or before the target.
// Index-less containers (mpegts DVB recordings) binary-search to a byte
// position, and usable content only begins at the next keyframe — possibly
// seconds *after* the target. A batch whose first segment is missing its head
// leaves a buffer hole at the player's seek position that no amount of
// fetching can fill: hls.js backtracks to n-1, whose own batch has the same
// defect, and stalls. When the landing overshoots, back the seek off until
// content starts at or before StartSec; each mode then reconciles the early
// start exactly (see batchArgs).
//
// Encode additionally aims a segmentLead before StartSec, so its first segment
// starts ahead of the playlist position it is advertised at; remux deliberately
// does not (see segmentLead).
//
// The two modes differ only in how they probe (a copy replay vs a keyframe
// scan) and in how they reconcile the early start, so the back-off walk itself
// is shared — see correctSeek. Both probes are best-effort, but they fail
// differently: encode keeps its lead anyway, since the trim filter puts t=0
// wherever it chooses, while remux falls back to the uncorrected seek.
func planBatch(spec BatchSpec) batchPlan {
	if spec.CopyVideo {
		p := batchPlan{seekAt: spec.StartSec, anchor: spec.StartSec}
		if s, l, ok := correctSeek(spec.StartSec, func(at float64) (float64, error) {
			return probeLanding(spec.Input, at, spec.Origin)
		}); ok {
			p.seekAt = s
			if l > spec.StartSec+landingSlop {
				log.Printf("remux batch [%d..]: copy seek lands at %.2fs, after segment start %.2fs — first segment will be short",
					spec.StartSeg, l, spec.StartSec)
			}
			p.anchor = l
		}
		return p
	}
	// Encode: seek early by the lead even when the probe fails, since the trim
	// filter places t=0 where the content begins regardless of the landing.
	lead := leadFor(spec.StartSec)
	want := encodeTarget(spec, lead)
	p := batchPlan{seekAt: want, anchor: spec.StartSec - lead, backoff: spec.StartSec - want, lead: lead}
	if s, l, ok := correctSeek(want, func(at float64) (float64, error) {
		return keyframeLanding(spec.Input, at, spec.Origin)
	}); ok {
		p.seekAt = s
		if l > spec.StartSec+landingSlop {
			log.Printf("encode batch [%d..]: no keyframe at or before segment start %.2fs (decode starts %.2fs) — first segment will be short",
				spec.StartSeg, spec.StartSec, l)
		}
		p.backoff = spec.StartSec - p.seekAt
		// Everything the back-off walk reached beyond the lead is trimmed off,
		// so the lead can never exceed it.
		p.lead = math.Min(lead, p.backoff)
		p.anchor = spec.StartSec - p.lead
	}
	return p
}

// timelinePad is added to every batch's output timestamps, so that none of
// them can go negative. B-frames give an h264 stream (copied or x264's own)
// a first DTS a frame or two *before* its first PTS, and AAC priming puts the
// first audio packet 21ms early. On a batch whose timeline starts at 0 — the
// batch at the head of the video, and no other — those came out negative,
// make_non_negative shifted that batch alone ~80-170ms late, and its seam
// with the next batch played as an overlap. Players map a stream's PTS onto
// the playlist from the first fragment they load, so a constant offset is
// invisible to them; only a per-batch one is not. Anything comfortably above
// a GOP's decode delay would do.
const timelinePad = 10.0

// toneMapFilter converts HDR video (transfer is ffprobe's color_transfer) to
// the SDR BT.709 every browser displays: undo the HDR curve to linear light,
// move the wide BT.2020 primaries to BT.709, compress the highlights, re-encode
// for SDR.
//
// npl is the brightness that becomes SDR white: 203 nits is where ITU-R BT.2408
// puts it, for HDR10 and HLG alike (58% and 75% signal). The operator was picked
// by converting a known SDR picture to HDR10 and back: mobius returned it within
// 4% of its brightness, where the hable:npl=100 usually copied around came out a
// fifth to a third too dark. A round trip can't check npl for HLG, since zscale
// makes the same mistake both ways; the standard's signal levels can, and agree
// with libplacebo's (gpuToneMap) at 203.
func toneMapFilter(transfer string) string {
	return hdrTags(transfer) + ",zscale=t=linear:npl=203,format=gbrpf32le," +
		"zscale=p=bt709,tonemap=mobius:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p"
}

// hdrTags labels the frames as the HDR video they are. Plenty of files name only
// the transfer, and zscale fails on frames whose primaries it isn't told
// (naming them in its own options, pin=, covers only its first instance).
func hdrTags(transfer string) string {
	return "setparams=color_primaries=bt2020:color_trc=" + transfer + ":colorspace=bt2020nc"
}

// CanToneMap reports whether this host's ffmpeg has the filters toneMapFilter
// needs; zscale is an optional build dependency (libzimg). Without them HDR is
// transcoded as it always was, flat but playing.
var CanToneMap = sync.OnceValue(func() bool {
	ctx, cancel := context.WithTimeout(context.Background(), landingProbeTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-filters").Output()
	ok := err == nil && strings.Contains(string(out), " zscale ") && strings.Contains(string(out), " tonemap ")
	if !ok {
		log.Printf("ffmpeg has no zscale/tonemap filters: HDR video will look washed out when transcoded")
	}
	return ok
})

// videoFilters returns the encode-mode filter chain up to but excluding any
// subtitle overlay. trim is the pair that cuts the backoff off again, empty
// when there is nothing to cut.
//
// Deinterlacing goes first, on the source frames: bwdif is temporal, so it
// wants its neighbours before the trim discards any. deint=interlaced leaves
// frames not flagged as interlaced untouched, which makes it safe on streams
// that mix the two (DVB ad breaks). Tone mapping goes last, on the scaled
// picture: it works in 32-bit float and costs several times what the scaler
// does per pixel. On the GPU the two are one filter.
func videoFilters(spec BatchSpec, trim []string) []string {
	if spec.gpuFrames() {
		return append(slices.Clone(trim), gpuToneMap(spec.ToneMap, spec.MaxHeight)...)
	}
	var vf []string
	if spec.Deinterlace {
		vf = append(vf, "bwdif=mode=send_frame:deint=interlaced")
	}
	vf = append(vf, trim...)
	if spec.MaxHeight > 0 {
		vf = append(vf, fmt.Sprintf("scale=-2:'min(%d,ih)':flags=lanczos", spec.MaxHeight))
	}
	if spec.ToneMap != "" {
		vf = append(vf, toneMapFilter(spec.ToneMap))
	}
	return vf
}

// burnGraph is the filter graph that draws spec.Burn into the video, ending in
// the label [v]. Here the trim comes after the overlay: the two inputs are
// matched up by timestamp, so neither may be rebased before they meet.
//
// The subtitle canvas is fitted inside the frame rather than laid over it
// pixel for pixel. A Blu-ray's is always 1920x1080 while the film it belongs to
// is often cropped to 1920x800, and unscaled its lowest lines would fall
// outside the picture.
func burnGraph(spec BatchSpec, trim []string) string {
	vf := videoFilters(spec, nil)
	if len(vf) == 0 {
		vf = []string{"null"}
	}
	out := append([]string{"overlay=x=(W-w)/2:y=(H-h)/2:eof_action=pass"}, trim...)
	out = append(out, spec.HW.uploadFilters(false)...)
	return fmt.Sprintf("[0:V:0]%s[base];[0:s:%d]scale=%d:%d:force_original_aspect_ratio=decrease[sub];[base][sub]%s[v]",
		strings.Join(vf, ","), spec.Burn.Track, spec.Burn.W, spec.Burn.H, strings.Join(out, ","))
}

// batchArgs builds ffmpeg's full argument list for spec under plan. Pure: no
// filesystem access, no subprocesses — the streaming path's trickiest logic
// (which muxer, what gets copied, how the timeline is rebased) reduced to a
// value a test can assert on.
func batchArgs(spec BatchSpec, plan batchPlan) []string {
	segPattern := filepath.Join(spec.Dir, SegPattern)
	// internal playlist file ffmpeg insists on writing — we ignore it and
	// generate our own VOD playlist from session metadata instead.
	internalPlaylist := filepath.Join(spec.Dir, ".batch.m3u8")
	seekAt, anchor, backoff := plan.seekAt, plan.anchor, plan.backoff
	// What the trim filter cuts: everything the seek reached before the lead.
	trimAt := backoff - plan.lead
	video := "0:V:0?"
	if spec.Burn != nil && !spec.CopyVideo {
		video = "[v]" // burnGraph's output
	}

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
	}
	if !spec.CopyVideo {
		args = append(args, spec.HW.inputArgs(spec.gpuFrames())...)
	}
	args = append(args,
		"-ss", strconv.FormatFloat(seekAt, 'f', 3, 64),
		"-i", spec.Input,
		// Both modes measure -t from where their content begins rather than
		// from StartSec — the landing keyframe in copy mode, StartSec minus the
		// lead in encode mode — so stretch it by however much earlier that is
		// or the batch tail comes up short.
		"-t", strconv.FormatFloat(spec.DurSec+(spec.StartSec-anchor), 'f', 3, 64),
		"-map", video,
		"-map", fmt.Sprintf("0:a:%d?", spec.AudioIdx),
	)
	if spec.CopyVideo {
		args = append(args, "-c:v", "copy")
	} else {
		args = append(args, spec.HW.codecArgs()...)
		args = append(args,
			// Every segment must open on an IDR. The grid is offset by the
			// lead because t=0 is the lead's start, not StartSec, so the first
			// forced keyframe lands on StartSec and the rest follow SegDur from
			// there — the batch's segment boundaries are where the playlist
			// says regardless of the lead, and only its first segment is longer.
			"-force_key_frames", fmt.Sprintf("expr:gte(t,%.3f+n_forced*%.3f)", plan.lead, spec.SegDur),
		)
		// With a backoff, decode starts early and the trim filter cuts the
		// output back to the lead before StartSec; setpts then puts t=0 at the
		// lead's start, which is what the downstream args (-t,
		// force_key_frames, -output_ts_offset) are all measured from.
		//
		// The timeline is rebased to the lead rather than to StartSec — which
		// would be the tidier zero — because ffmpeg drops video frames whose
		// filtered PTS is negative (measured: the audio lead survived, the
		// video lead did not, and the segment started at StartSec after all).
		var trim []string
		if trimAt > 0 {
			trim = []string{
				fmt.Sprintf("trim=start=%.3f", trimAt),
				fmt.Sprintf("setpts=PTS-%.3f/TB", trimAt),
			}
		}
		if spec.Burn != nil {
			args = append(args, "-filter_complex", burnGraph(spec, trim))
		} else if vf := append(videoFilters(spec, trim), spec.HW.uploadFilters(spec.gpuFrames())...); len(vf) > 0 {
			args = append(args, "-vf", strings.Join(vf, ","))
		}
	}
	if spec.CopyAudio && trimAt == 0 {
		args = append(args, "-c:a", "copy")
	} else {
		// Copied audio can't be trimmed by a filter, so a trim forces an audio
		// re-encode even for browser-compatible codecs.
		args = append(args,
			"-c:a", "aac",
			"-ac", "2",
			"-b:a", "192k",
		)
		if trimAt > 0 {
			args = append(args, "-af",
				fmt.Sprintf("atrim=start=%.3f,asetpts=PTS-%.3f/TB", trimAt, trimAt))
		}
	}
	// Restore the global timeline: input timestamps were shifted down by the
	// -ss value (and by the trim/setpts backoff in encode mode), adding it
	// back makes every batch's PTS equal the source's — plus timelinePad, the
	// same for every batch, so all batches still share one timeline.
	//
	// -muxdelay 0 plus make_non_negative stops mpegts from adding its default
	// 1.4s start offset. Without this, every segment's content begins 1.4s
	// after its playlist position — after a seek the fetched segment then
	// doesn't cover the playhead, and hls.js backtracks to fetch n-1, n,
	// n+1 out of order for every seek.
	tsOffset := seekAt // remux: undo the -ss rebase exactly
	if !spec.CopyVideo {
		// encode: post-trim the timeline is 0 where the content begins, which
		// is StartSec less whatever lead the plan kept.
		tsOffset = anchor
	}
	tsOffset += timelinePad
	args = append(args,
		"-output_ts_offset", strconv.FormatFloat(tsOffset, 'f', 3, 64),
		"-muxdelay", "0",
		"-avoid_negative_ts", "make_non_negative",
	)

	if spec.CopyVideo {
		// Remux mode uses the segment muxer because it accepts explicit
		// split times. An input -ss with -c copy lands on *some* keyframe at
		// or before the target (matroska cue granularity) and those early
		// packets can't be decoded away — with the hls muxer's count-based
		// splitting they would shift every segment of the batch. Explicit
		// split times instead absorb the slop into the first segment, which
		// simply starts a little early (PTS stay source-true, players align
		// by timestamp). Splits happen at the first keyframe at/after each
		// time, and every split time IS a keyframe time, so the cut is exact.
		//
		// The muxer measures split times from the batch's first video packet
		// — the landing keyframe — so they must be anchored to where the
		// seek actually lands, not to the requested position. probeLanding
		// (run above to validate the seek) reports the landed keyframe's PTS.
		args = append(args,
			"-f", "segment",
			"-segment_format", "mpegts",
			"-segment_start_number", strconv.Itoa(spec.StartSeg),
		)
		if len(spec.SplitTimes) > 0 {
			a := anchor
			if a >= spec.SplitTimes[0] {
				a = spec.StartSec // probe failed or landed absurdly late
			}
			parts := make([]string, len(spec.SplitTimes))
			for i, t := range spec.SplitTimes {
				parts[i] = strconv.FormatFloat(t-a, 'f', 3, 64)
			}
			args = append(args, "-segment_times", strings.Join(parts, ","))
		} else {
			// single-segment batch: disable time-based splitting entirely
			args = append(args, "-segment_time", "999999")
		}
		args = append(args, segPattern)
	} else {
		args = append(args,
			"-f", "hls",
			"-hls_time", strconv.FormatFloat(spec.SegDur, 'f', 3, 64),
			"-hls_list_size", "0",
			"-hls_segment_type", "mpegts",
			"-hls_segment_filename", segPattern,
			"-start_number", strconv.Itoa(spec.StartSeg),
			"-hls_flags", "temp_file+independent_segments+omit_endlist",
			internalPlaylist,
		)
	}
	return args
}

// NewBatch prepares the ffmpeg run that produces segments
// seg_<StartSeg>..seg_<StartSeg+Count-1> in spec.Dir, without starting it.
// Each segment's PTS is offset so that segments produced by different batches
// share a single global timeline (no EXT-X-DISCONTINUITY needed at batch
// boundaries).
//
// In encode mode `-force_key_frames` ensures every segment begins with an
// IDR frame, which HLS requires for independent decoding. In copy mode the
// muxer splits at the source's own keyframes — the same boundaries the
// session's playlist was built from.
//
// Preparing and starting are separate so the session can install the batch —
// where its completeness check sees it — before any of its files can exist:
// a remux batch writes in place, and a file it is still writing must never be
// judged by a check that doesn't know the batch is there. The work is three
// steps: planBatch probes where the seek lands (slow, so it happens here,
// outside any session lock), batchArgs turns spec+plan into a command line
// (pure, so it is the tested part), and Start spawns it and watches the
// process.
func NewBatch(spec BatchSpec) (*Batch, error) {
	if err := os.MkdirAll(spec.Dir, 0o755); err != nil {
		return nil, err
	}
	if spec.ToneMap != "" && !spec.gpuFrames() && !CanToneMap() {
		spec.ToneMap = ""
	}
	cmd := exec.Command("ffmpeg", batchArgs(spec, planBatch(spec))...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return &Batch{
		Dir:        spec.Dir,
		StartSeg:   spec.StartSeg,
		Count:      spec.Count,
		Cmd:        cmd,
		Sequential: spec.CopyVideo,
		Hardware:   spec.HW != nil && !spec.CopyVideo,
		done:       make(chan struct{}),
	}, nil
}

// Start spawns the prepared ffmpeg. On error the batch counts as finished
// (Done is closed), so nothing waits on a process that never ran.
func (b *Batch) Start() error {
	first, last := b.StartSeg, b.StartSeg+b.Count-1
	logPath := filepath.Join(b.Dir, fmt.Sprintf("ffmpeg-%05d.log", first))
	if logFile, err := os.Create(logPath); err == nil {
		b.Cmd.Stderr = logFile
		b.Cmd.Stdout = logFile
		defer logFile.Close() // the child holds its own descriptor
	}
	b.started = time.Now()
	if err := b.Cmd.Start(); err != nil {
		b.once.Do(func() {}) // Stop has no process to signal
		close(b.done)
		return err
	}
	go func() {
		werr := b.Cmd.Wait()
		if werr != nil {
			var exit *exec.ExitError
			switch {
			case !errors.As(werr, &exit):
				log.Printf("ffmpeg batch [%d..%d] wait: %v", first, last, werr)
			case !b.stopping.Load():
				// Not our signal, so ffmpeg itself gave up. Its log is in a
				// session dir that is about to be deleted; its last line is
				// what explains the failure — except on a GPU; see gpuError.
				b.failed.Store(true)
				why := lastLine(logPath)
				if b.Hardware {
					raw, _ := os.ReadFile(logPath)
					why = gpuError(raw)
				}
				log.Printf("ffmpeg batch [%d..%d] failed (%v): %s", first, last, werr, why)
			}
			// Whatever ended it, the segment it was writing may be cut short
			// under its final name — drop it before waiters re-check.
			b.discardPartial()
		}
		close(b.done)
	}()
	return nil
}

// Failed reports whether ffmpeg gave up by itself, as opposed to finishing or
// being stopped. Only meaningful once the batch has Finished.
func (b *Batch) Failed() bool { return b.failed.Load() }

// lastLine returns the last non-empty line of the file at path, or "" when it
// can't be read.
func lastLine(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

const (
	// landingSlop is how far past a segment's start a probed landing may sit
	// before it counts as an overshoot — a keyframe a few ms late leaves no
	// hole worth re-probing for.
	landingSlop = 0.05
	// maxSeekTries bounds the back-off walk: each try costs a probe, and a
	// container that hasn't converged by then won't with more attempts.
	maxSeekTries = 3
)

// correctSeek walks a seek position backwards until the content it lands on
// starts at or before want, returning the corrected position and where the
// last probe landed. probe reports the source time at which a seek to a given
// position actually begins producing usable content; both modes have one (a
// 1-frame copy replay for remux, a keyframe scan for encode) and the walk is
// identical, so only the probe differs.
//
// ok is false when the first probe fails — best-effort by design, the caller
// then proceeds with the uncorrected seek. A returned landing still after want
// means the walk gave up; the caller decides what to do about the short first
// segment.
func correctSeek(want float64, probe func(float64) (float64, error)) (seekAt, landing float64, ok bool) {
	seekAt = want
	l, err := probe(seekAt)
	if err != nil {
		return want, 0, false
	}
	// Overshoot by (l-want) plus 2s of slack, since the next keyframe back is
	// an unknown distance earlier.
	for tries := 0; l > want+landingSlop && seekAt > 0 && tries < maxSeekTries; tries++ {
		seekAt = math.Max(0, seekAt-(l-want)-2.0)
		nl, nerr := probe(seekAt)
		if nerr != nil {
			break
		}
		l = nl
	}
	return seekAt, l, true
}

// landingProbeTimeout bounds each landing probe. They run while the session
// holds its batch-start lock, so one hung on a stalled mount would wedge every
// later seek in that session; a healthy probe takes tens of milliseconds.
const landingProbeTimeout = 20 * time.Second

// probeLanding reports where a stream-copy `-ss target` actually lands, as a
// time measured from origin: ffmpeg seeks exactly the way the batch will,
// copies a single video frame with timestamps preserved, and prints it as a
// framecrc line — the packet's raw PTS plus its stream timebase — to stdout.
// Matroska seeks land on cue points, which can be one or more keyframes before
// the target.
//
// framecrc keeps this to one process with no scratch file. It used to be an
// ffmpeg run writing a one-frame .ts and an ffprobe run reading it back: two
// more opens of the source over a possibly slow mount, per probe, up to
// 1+maxSeekTries probes per seek.
func probeLanding(input string, target, origin float64) (float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), landingProbeTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error",
		"-ss", strconv.FormatFloat(target, 'f', 3, 64),
		"-i", input,
		"-map", "0:V:0",
		"-c", "copy",
		"-frames:v", "1",
		"-copyts",
		"-avoid_negative_ts", "disabled",
		"-f", "framecrc", "-",
	).Output()
	if err != nil {
		return 0, err
	}
	pts, err := parseFramecrcPTS(string(out))
	if err != nil {
		return 0, err
	}
	return pts - origin, nil
}

// parseFramecrcPTS reads the first packet's PTS, in seconds, out of framecrc
// output: a "#tb 0: num/den" header, then one
// "stream, dts, pts, duration, size, crc[, side data…]" line per packet with
// timestamps in that timebase.
func parseFramecrcPTS(out string) (float64, error) {
	num, den := int64(0), int64(0)
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "#tb 0:"); ok {
			n, d, ok := strings.Cut(strings.TrimSpace(rest), "/")
			if !ok {
				return 0, fmt.Errorf("framecrc: bad timebase %q", rest)
			}
			var err1, err2 error
			num, err1 = strconv.ParseInt(n, 10, 64)
			den, err2 = strconv.ParseInt(d, 10, 64)
			if err1 != nil || err2 != nil || den == 0 {
				return 0, fmt.Errorf("framecrc: bad timebase %q", rest)
			}
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) < 3 || den == 0 {
			return 0, fmt.Errorf("framecrc: unexpected line %q", line)
		}
		pts, err := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("framecrc: bad pts in %q", line)
		}
		return float64(pts) * float64(num) / float64(den), nil
	}
	return 0, errors.New("framecrc: no packet")
}

// keyframeLanding reports the first keyframe-flagged video packet at or after
// where a seek to target lands, measured from origin — i.e. the earliest
// point an encode batch's decoded output can begin. Demux-only (no decoding),
// so it costs a few tens of milliseconds. Containers with a keyframe index
// land at a keyframe at/before target; index-less ones (mpegts) can land
// mid-GOP, putting the first decodable frame after target.
//
// The interval is given in its "+offset" form, which ffprobe measures from the
// container start the same way ffmpeg's -ss does. The bare form is an absolute
// PTS: for an mpegts recording whose clock starts at, say, 5000s, every seek
// resolved to the head of the file, the back-off walk gave up at 0, and each
// batch decoded — and threw away — everything from the start of the recording
// up to the seek point.
func keyframeLanding(input string, target, origin float64) (float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), landingProbeTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error",
		"-read_intervals", "+"+strconv.FormatFloat(target, 'f', 3, 64)+"%+#2000",
		"-select_streams", "V:0",
		"-show_entries", "packet=pts_time,flags",
		"-of", "csv=p=0", input,
	).Output()
	if err != nil {
		return 0, err
	}
	pts, err := firstKeyframePTS(string(out))
	if err != nil {
		return 0, err
	}
	return pts - origin, nil
}

// firstKeyframePTS returns the first keyframe-flagged entry of ffprobe's
// `pts_time,flags` CSV.
func firstKeyframePTS(out string) (float64, error) {
	for line := range strings.Lines(out) {
		ptsStr, flags, ok := strings.Cut(strings.TrimSpace(line), ",")
		if !ok || !strings.Contains(flags, "K") {
			continue
		}
		if pts, err := strconv.ParseFloat(ptsStr, 64); err == nil {
			return pts, nil
		}
	}
	return 0, errors.New("no keyframe within probe window")
}

// discardPartial deletes what an interrupted batch may have left half-written:
// the last segment file it wrote, and any temp file of the hls muxer's.
//
// Both muxers can leave one. The segment muxer writes in place, so its
// in-progress file is simply truncated. The hls muxer's temp_file flag does not
// save it either: on SIGTERM ffmpeg writes its trailer, and the trailer renames
// the in-progress segment into place — a 0.8s file under a name the playlist
// says is 4s, which encode mode's "present = complete" rule would then serve,
// leaving a hole in the player's buffer. (Only a SIGKILL leaves it as .tmp.)
//
// "Last written" is the newest mtime in the batch's range, not the highest
// index: encode mode doesn't clear its range first, so files from earlier
// batches can sit above the one this batch was writing. Anything older than
// the batch's start is one of those and is left alone. Deleting a segment that
// was in fact complete is harmless — it is regenerated on demand.
func (b *Batch) discardPartial() {
	newest, newestAt := "", b.started
	for n := b.StartSeg; n < b.StartSeg+b.Count; n++ {
		p := filepath.Join(b.Dir, SegName(n))
		if st, err := os.Stat(p); err == nil && !st.ModTime().Before(newestAt) {
			newest, newestAt = p, st.ModTime()
		}
	}
	if newest != "" {
		_ = os.Remove(newest)
	}
	tmps, _ := filepath.Glob(filepath.Join(b.Dir, "seg_*.ts.tmp"))
	for _, p := range tmps {
		_ = os.Remove(p)
	}
}

// Contains reports whether segment N is inside this batch's range.
func (b *Batch) Contains(n int) bool {
	return n >= b.StartSeg && n < b.StartSeg+b.Count
}

// Done is closed when ffmpeg exits.
func (b *Batch) Done() <-chan struct{} { return b.done }

// Stopping reports whether Stop has been called. From then until Finished, no
// file in the batch's range can be trusted: ffmpeg's signal handling may still
// be finalizing a partial segment, and exit cleanup (discardPartial) has not
// run yet.
func (b *Batch) Stopping() bool { return b.stopping.Load() }

// Finished reports whether ffmpeg has exited, without blocking. Exit cleanup
// has run by then.
func (b *Batch) Finished() bool {
	select {
	case <-b.done:
		return true
	default:
		return false
	}
}

// Stop signals the batch's ffmpeg process group: SIGTERM first so ffmpeg
// closes its files, SIGKILL after a short grace period if it hasn't exited.
// Either way the segment it was writing is incomplete, and exit cleanup
// (discardPartial) removes it; Stopping covers the window until then. Stop
// returns once ffmpeg has exited, or after the grace periods run out.
func (b *Batch) Stop() {
	b.stopping.Store(true)
	b.once.Do(func() {
		if b.Cmd == nil || b.Cmd.Process == nil {
			return
		}
		pgid, pgErr := syscall.Getpgid(b.Cmd.Process.Pid)
		if pgErr == nil {
			_ = syscall.Kill(-pgid, syscall.SIGTERM)
		} else {
			_ = b.Cmd.Process.Signal(syscall.SIGTERM)
		}
		select {
		case <-b.done:
			return
		case <-time.After(750 * time.Millisecond):
		}
		if pgErr == nil {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		} else {
			_ = b.Cmd.Process.Kill()
		}
		select {
		case <-b.done:
		case <-time.After(2 * time.Second):
		}
	})
}
