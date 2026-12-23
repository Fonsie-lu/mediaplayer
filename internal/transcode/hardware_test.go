package transcode

import (
	"slices"
	"strings"
	"testing"
)

var (
	vaapiGPU = &Hardware{API: "vaapi", Device: "/dev/dri/renderD128"}
	vulkan   = &Hardware{API: "vaapi", Device: "/dev/dri/renderD128", ToneMap: true}
	nvidia   = &Hardware{API: "nvenc"}
)

func encodeSpec(hw *Hardware) (BatchSpec, batchPlan) {
	return BatchSpec{
		HW: hw, Input: "in.mkv", Dir: "/d", StartSeg: 5, Count: 4,
		StartSec: 20, DurSec: 16, SegDur: 4, MaxHeight: 720,
	}, batchPlan{seekAt: 18, anchor: 19.75, backoff: 2, lead: 0.25}
}

// The GPU replaces the encoder and nothing else: the seek, the keyframe grid,
// the audio and the timeline must be the software batch's, or segments from
// the two stop lining up — which they have to, since a session changes over in
// the middle when the GPU fails.
func TestHardwareBatchKeepsTheTimeline(t *testing.T) {
	spec, plan := encodeSpec(nil)
	soft := batchArgs(spec, plan)
	for _, hw := range []*Hardware{vaapiGPU, nvidia} {
		spec.HW = hw
		args := batchArgs(spec, plan)
		for _, flag := range []string{"-ss", "-t", "-force_key_frames", "-output_ts_offset", "-muxdelay",
			"-avoid_negative_ts", "-af", "-c:a", "-hls_time", "-start_number", "-hls_flags"} {
			if got, want := argVal(t, args, flag), argVal(t, soft, flag); got != want {
				t.Errorf("%s: %s = %q, software has %q", hw, flag, got, want)
			}
		}
		if !slices.Equal(argVals(args, "-map"), argVals(soft, "-map")) {
			t.Errorf("%s: -map = %v", hw, argVals(args, "-map"))
		}
		// Same filters, plus the hand-over to the encoder.
		vf, softVF := argVal(t, args, "-vf"), argVal(t, soft, "-vf")
		if !strings.HasPrefix(vf, softVF+",format=nv12") {
			t.Errorf("%s: -vf = %q, want the software chain %q and an upload", hw, vf, softVF)
		}
		// Device and decoder options only apply to the input that follows.
		if slices.Index(args, "-hwaccel") > slices.Index(args, "-i") || !has(args, "-hwaccel") {
			t.Errorf("%s: -hwaccel must precede -i: %v", hw, args)
		}
	}
	if has(soft, "-init_hw_device") || argVal(t, soft, "-c:v") != "libx264" {
		t.Errorf("software batch touches a GPU: %v", soft)
	}
}

// A forced keyframe is only a segment start if it is an IDR frame, which NVENC
// has to be told.
func TestNvencForcesIDR(t *testing.T) {
	spec, plan := encodeSpec(nvidia)
	if got := argVal(t, batchArgs(spec, plan), "-forced-idr"); got != "1" {
		t.Errorf("-forced-idr = %q", got)
	}
}

func TestRemuxIgnoresHardware(t *testing.T) {
	spec, _ := encodeSpec(vulkan)
	spec.CopyVideo = true
	args := batchArgs(spec, batchPlan{seekAt: 20, anchor: 20})
	if has(args, "-init_hw_device") || has(args, "-hwaccel") || argVal(t, args, "-c:v") != "copy" {
		t.Errorf("remux batch opens a GPU: %v", args)
	}
}

// HDR stays on the GPU, except when a filter needs the frames in memory.
// Rotation is the treacherous one: ffmpeg skips it without a word for frames it
// can't touch, and the video plays sideways.
func TestHDRStaysOnTheGPUWhenItCan(t *testing.T) {
	hdr := func(edit func(*BatchSpec)) []string {
		spec, plan := encodeSpec(vulkan)
		spec.ToneMap = "smpte2084"
		if edit != nil {
			edit(&spec)
		}
		return batchArgs(spec, plan)
	}
	args := hdr(nil)
	vf := argVal(t, args, "-vf")
	if argVal(t, args, "-hwaccel_output_format") != "vulkan" || !strings.Contains(vf, "libplacebo=w=-2:h='min(720,ih)'") {
		t.Errorf("HDR is not tone-mapped on the GPU: %v", args)
	}
	if strings.Contains(vf, "zscale") || strings.Contains(vf, "scale=-2") {
		t.Errorf("-vf = %q does the work twice", vf)
	}
	if trim, lp := strings.Index(vf, "trim=start"), strings.Index(vf, "libplacebo"); trim < 0 || trim > lp {
		t.Errorf("-vf = %q, want the trim first", vf)
	}
	// Adapting to the scene would change the picture at every batch seam.
	if !strings.Contains(vf, "peak_detect=0") {
		t.Errorf("-vf = %q leaves peak detection on", vf)
	}

	for name, edit := range map[string]func(*BatchSpec){
		"rotated":      func(s *BatchSpec) { s.Rotated = true },
		"interlaced":   func(s *BatchSpec) { s.Deinterlace = true },
		"burn-in":      func(s *BatchSpec) { s.Burn = &BurnIn{W: 1280, H: 720} },
		"no vulkan":    func(s *BatchSpec) { s.HW = vaapiGPU },
		"not HDR":      func(s *BatchSpec) { s.ToneMap = "" },
		"software HDR": func(s *BatchSpec) { s.HW = nil },
	} {
		args := hdr(edit)
		if has(args, "-hwaccel_output_format") || strings.Contains(strings.Join(args, " "), "libplacebo") {
			t.Errorf("%s: frames stay on the GPU: %v", name, args)
		}
	}
}

// The burn-in graph has its own exit, so it needs its own upload.
func TestHardwareBurnInUploads(t *testing.T) {
	spec, plan := encodeSpec(vaapiGPU)
	spec.Burn = &BurnIn{W: 1280, H: 720}
	if g := argVal(t, batchArgs(spec, plan), "-filter_complex"); !strings.HasSuffix(g, "format=nv12,hwupload[v]") {
		t.Errorf("-filter_complex = %q, want it to end in an upload", g)
	}
}

func TestHardwareCandidates(t *testing.T) {
	nodes := []string{"/dev/dri/renderD128", "/dev/dri/renderD129"}
	names := func(setting string, nodes []string) (string, error) {
		hws, err := hardwareCandidates(setting, nodes)
		var out []string
		for _, hw := range hws {
			out = append(out, hw.String())
		}
		return strings.Join(out, "; "), err
	}
	const (
		first  = "vaapi on /dev/dri/renderD128; vaapi low-power on /dev/dri/renderD128"
		second = "vaapi on /dev/dri/renderD129; vaapi low-power on /dev/dri/renderD129"
	)
	for _, c := range []struct{ setting, want string }{
		{"", "nvenc; " + first + "; " + second},
		{"auto", "nvenc; " + first + "; " + second},
		{"software", ""},
		{"nvenc", "nvenc"},
		{"vaapi", first + "; " + second},
		{"/dev/dri/renderD129", second},
	} {
		if got, err := names(c.setting, nodes); got != c.want || err != nil {
			t.Errorf("%q: %q, %v; want %q", c.setting, got, err, c.want)
		}
	}
	// A typo must not quietly cost someone their GPU.
	if got, err := names("vappi", nodes); err == nil || !strings.HasPrefix(got, "nvenc; "+first) {
		t.Errorf("unknown setting: %q, %v; want an error and the auto list", got, err)
	}
	if got, _ := names("auto", nil); got != "nvenc" {
		t.Errorf("no render nodes: %q", got)
	}
}

// The test encode has to exercise what a batch would run, or it proves nothing.
func TestTestArgsMatchABatch(t *testing.T) {
	for _, c := range []struct {
		name      string
		hw        *Hardware
		hdr       bool
		want, not string
	}{
		{"sdr", vulkan, false, "format=nv12,hwupload", "tonemap"},
		{"hdr on the cpu", vaapiGPU, true, "color_trc=smpte2084:colorspace=bt2020nc,zscale=", "libplacebo"},
		{"hdr on the gpu", vulkan, true, "libplacebo", "zscale"},
	} {
		args := testArgs(c.hw, c.hdr)
		vf := argVal(t, args, "-vf")
		if !strings.Contains(vf, c.want) || strings.Contains(vf, c.not) {
			t.Errorf("%s: -vf = %q, want %q and no %q", c.name, vf, c.want, c.not)
		}
		if argVal(t, args, "-c:v") != "h264_vaapi" || !has(args, "-force_key_frames") {
			t.Errorf("%s: %v", c.name, args)
		}
		// Only frames that would have been decoded onto the GPU are repeated
		// there; see testArgs.
		if got, want := strings.Contains(vf, "hwupload,loop="), c.name == "hdr on the gpu"; got != want {
			t.Errorf("%s: -vf = %q, uploads before repeating: %t", c.name, vf, got)
		}
	}
}

func TestParsePacket(t *testing.T) {
	for _, c := range []struct {
		line        string
		packet, key bool
	}{
		{"#tb 0: 1/25", false, false},
		{"", false, false},
		{"0,         -1,          0,        1,    33153, 0xa544886f", true, true},
		{"0,          0,          2,        1,    25065, 0x930cff1e, F=0x0", true, false},
		{"0,         12,         13,        1,    34196, 0xf18bb844, S=1, 8", true, true},
	} {
		if packet, key := parsePacket(c.line); packet != c.packet || key != c.key {
			t.Errorf("parsePacket(%q) = %t, %t; want %t, %t", c.line, packet, key, c.packet, c.key)
		}
	}
}

func TestGPUErrorSkipsDecoderFallback(t *testing.T) {
	out := `[h264 @ 0x1] No support for codec h264 profile 110.
[h264 @ 0x1] Failed setup for format vaapi: hwaccel initialisation returned error.
[h264_vaapi @ 0x2] Hardware does not support encoding at size 96x64 (constraints: width 128-4096 height 128-4096).
[out#0/hls @ 0x3] Nothing was written into output file
`
	if got := gpuError([]byte(out)); !strings.Contains(got, "does not support encoding at size 96x64") {
		t.Errorf("gpuError = %q", got)
	}
	if got := gpuError(nil); got != "" {
		t.Errorf("gpuError(nothing) = %q", got)
	}
}
