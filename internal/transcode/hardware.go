package transcode

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Hardware is a GPU to encode h264 on, one DetectHardware has seen work. A nil
// *Hardware is the software encoder, and every method accepts it.
//
// Only decoding and encoding move to the GPU. Decoded frames come back to
// memory for the same filters a software batch runs, so scaling,
// deinterlacing, rotation and subtitles look the same and need no second
// implementation per vendor, and a codec the GPU can't decode is decoded by
// ffmpeg in software without the graph noticing. Measured against keeping the
// frames on the GPU, that costs a tenth of the speed at 4K and nothing at 1080.
//
// HDR is the exception (see gpuFrames): tone mapping is far too slow on a CPU.
type Hardware struct {
	API    string // "vaapi" (AMD, Intel) or "nvenc" (NVIDIA)
	Device string // the VAAPI render node, /dev/dri/renderD*
	// LowPower picks VAAPI's fixed-function encoder, the only one recent Intel
	// chips have; ffmpeg doesn't look for it by itself.
	LowPower bool
	// ToneMap means HDR is decoded and tone-mapped on the GPU too, through
	// Vulkan. Not every GPU that can should: see gpuToneMapWins.
	ToneMap bool
}

func (h *Hardware) String() string {
	switch {
	case h == nil:
		return "libx264"
	case h.LowPower:
		return h.API + " low-power on " + h.Device
	case h.Device != "":
		return h.API + " on " + h.Device
	}
	return h.API
}

// Name is the short form for logs and the player: "vaapi", "nvenc", or
// "software".
func (h *Hardware) Name() string {
	if h == nil {
		return "software"
	}
	return h.API
}

// gpuFrames reports whether spec's frames stay on the GPU from the decoder
// through tone mapping. Everything that needs a CPU filter rules it out:
// deinterlacing, subtitles, and rotation, which ffmpeg silently skips for
// frames it can't touch, so a phone's HDR video would come out sideways.
func (spec BatchSpec) gpuFrames() bool {
	return spec.HW != nil && spec.HW.ToneMap && spec.ToneMap != "" &&
		!spec.Deinterlace && !spec.Rotated && spec.Burn == nil
}

// inputArgs are the options that go before -i: which device to open, and to
// decode on it. ffmpeg falls back to decoding in software by itself.
//
// The Vulkan device is derived from the encoder's, which is what keeps both on
// the same GPU in a machine that has two.
func (h *Hardware) inputArgs(gpuFrames bool) []string {
	if h == nil {
		return nil
	}
	device, decoder := "vaapi=hw:"+h.Device, "vaapi"
	if h.API == "nvenc" {
		device, decoder = "cuda=hw", "cuda"
	}
	args := []string{"-init_hw_device", device}
	if gpuFrames {
		return append(args, "-init_hw_device", "vulkan=vk@hw", "-filter_hw_device", "vk",
			"-hwaccel", "vulkan", "-hwaccel_device", "vk", "-hwaccel_output_format", "vulkan")
	}
	return append(args, "-filter_hw_device", "hw", "-hwaccel", decoder, "-hwaccel_device", "hw")
}

// uploadFilters end the filter chain with frames the encoder takes. NVENC reads
// them from memory itself.
func (h *Hardware) uploadFilters(gpuFrames bool) []string {
	switch {
	case h == nil:
		return nil
	case h.API == "nvenc":
		return []string{"format=nv12"}
	case gpuFrames:
		// The filter device is the Vulkan one here; this finds its way back to
		// the VAAPI device that one was derived from.
		return []string{"format=nv12", "hwupload=derive_device=vaapi"}
	}
	return []string{"format=nv12", "hwupload"}
}

// gopSize is x264's default, given to the GPU encoders too. Theirs are shorter
// than a segment at high frame rates, which only adds keyframes nobody asked
// for: the ones that matter are forced (see batchArgs).
const gopSize = "250"

// codecArgs selects and tunes the video encoder.
//
// LAN-only target: bitrate is free, CPU is not. For x264 that means a low CRF
// with a fast preset, buying quality with bits instead of encode time. VAAPI's
// QP was picked to match it: on detailed 1080p material 22 scored VMAF 94.4 at
// 14.6 Mbit/s, against 93.1 at 16.0 for the x264 settings. NVENC's is NVIDIA's
// equivalent scale, not measured.
func (h *Hardware) codecArgs() []string {
	switch {
	case h == nil:
		return []string{"-c:v", "libx264", "-preset", "veryfast", "-crf", "19", "-pix_fmt", "yuv420p"}
	case h.API == "nvenc":
		// Without forced-idr a forced keyframe is a plain I-frame, which a
		// segment can't start on.
		return []string{"-c:v", "h264_nvenc", "-preset", "p4", "-rc", "vbr", "-cq", "22", "-b:v", "0",
			"-forced-idr", "1", "-g", gopSize}
	}
	args := []string{"-c:v", "h264_vaapi", "-rc_mode", "CQP", "-qp", "22", "-g", gopSize}
	if h.LowPower {
		args = append(args, "-low_power", "1")
	}
	return args
}

// gpuToneMap is toneMapFilter's counterpart for frames on the GPU, height cap
// included. Same operator, measured within 3% of the same brightness on greys.
// gamut_mode=clip is the closest to zscale on colours: the default washes out
// ordinary saturated ones, and "relative" turns a pure blue cyan.
//
// peak_detect stays off: it adapts to each scene, so a bright object entering
// the picture darkened everything around it by a quarter, and every batch would
// start adapting afresh. The leading format and hwupload are for sources the
// GPU couldn't decode; frames already there pass through.
func gpuToneMap(transfer string, maxHeight int) []string {
	size := ""
	if maxHeight > 0 {
		size = fmt.Sprintf("w=-2:h='min(%d,ih)':", maxHeight)
	}
	return []string{
		hdrTags(transfer),
		"format=p010|vulkan",
		"hwupload",
		"libplacebo=" + size + "tonemapping=mobius:peak_detect=0:gamut_mode=clip:" +
			"colorspace=bt709:color_primaries=bt709:color_trc=bt709:range=tv:format=nv12",
		"hwdownload",
	}
}

// DetectHardware picks the video encoder for setting (config's "encoder"): the
// first candidate that completes a real test encode, or nil for software.
//
// Asking what the driver supports isn't enough. It lists encoders the user
// isn't allowed to open, ffmpeg builds list encoders for GPUs that aren't
// there, and neither says whether forced keyframes arrive, without which no
// segment starts where the playlist says.
func DetectHardware(setting string) *Hardware {
	nodes, _ := filepath.Glob("/dev/dri/renderD*") // sorted; only a bad pattern errors
	candidates, err := hardwareCandidates(setting, nodes)
	if err != nil {
		log.Printf("config: %v", err)
	}
	var failures []string
	for _, hw := range candidates {
		if _, err := testEncode(hw, false); err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", hw, err))
			continue
		}
		wins, why := gpuToneMapWins(hw)
		hw.ToneMap = wins
		where := "CPU"
		if wins {
			where = "GPU"
		}
		log.Printf("video encoder: %s, HDR tone mapping on the %s (%s)", hw, where, why)
		return hw
	}
	log.Printf("video encoder: libx264, on the CPU")
	for _, f := range failures {
		log.Printf("  not usable: %s", f)
	}
	return nil
}

// gpuToneMapWins races hw's tone mapping against the CPU's and says what
// happened. It takes a race because either can win by a wide margin: 4K HDR to
// 1080 ran at 8.4x realtime on a Radeon 7900 XT against 4.3x with the CPU's
// filter, and at 1.6x against 3.4x on the small GPU inside the same machine's
// processor.
func gpuToneMapWins(hw *Hardware) (bool, string) {
	onGPU, onCPU := *hw, *hw
	onGPU.ToneMap, onCPU.ToneMap = true, false
	gpu, err := testEncode(&onGPU, true)
	if err != nil {
		return false, "GPU: " + err.Error()
	}
	if !CanToneMap() {
		return true, "CPU: no zscale filter"
	}
	cpu, err := testEncode(&onCPU, true)
	if err != nil {
		return true, "CPU: " + err.Error()
	}
	return gpu >= cpu, fmt.Sprintf("GPU %.0f fps, CPU %.0f", gpu, cpu)
}

// hardwareCandidates lists what is worth testing for setting, best first. An
// unknown setting is an error and treated like "auto".
func hardwareCandidates(setting string, nodes []string) ([]*Hardware, error) {
	vaapi := func(nodes ...string) (out []*Hardware) {
		for _, n := range nodes {
			out = append(out, &Hardware{API: "vaapi", Device: n}, &Hardware{API: "vaapi", Device: n, LowPower: true})
		}
		return out
	}
	nvenc := []*Hardware{{API: "nvenc"}}
	switch {
	case setting == "" || setting == "auto":
		return append(nvenc, vaapi(nodes...)...), nil
	case setting == "software":
		return nil, nil
	case setting == "nvenc":
		return nvenc, nil
	case setting == "vaapi":
		return vaapi(nodes...), nil
	case strings.HasPrefix(setting, "/dev/"):
		return vaapi(setting), nil
	}
	return append(nvenc, vaapi(nodes...)...),
		fmt.Errorf("unknown encoder %q (want auto, software, vaapi, nvenc or a /dev/dri/renderD* device), using auto", setting)
}

// testEncodeTimeout bounds one test encode. They take well under a second; a
// wedged driver takes forever, and the first transcode waits for the verdict.
const testEncodeTimeout = 10 * time.Second

// A test encode is testFrames long, with testKeyframes of them forced.
const (
	testFrames    = 50
	testKeyframes = 4
)

// testArgs is a short encode put together from the same pieces as a real batch,
// printing one framecrc line per packet. With hdr it is the work a 4K HDR film
// makes, tone-mapped wherever hw says.
//
// The picture is one frame repeated, past the point where a film's frames would
// come out of the decoder: drawing it, and for the GPU uploading it, is not
// part of what a batch does and would drown out what is.
func testArgs(hw *Hardware, hdr bool) []string {
	spec := BatchSpec{HW: hw, MaxHeight: 360}
	size, pixFmt := "1280x720", "nv12"
	if hdr {
		spec.ToneMap, spec.MaxHeight = "smpte2084", 1080
		size, pixFmt = "3840x2160", "p010"
	}
	gpu := spec.gpuFrames()
	vf := []string{"format=" + pixFmt}
	if gpu {
		vf = append(vf, "hwupload")
	}
	vf = append(vf, fmt.Sprintf("loop=loop=%d:size=1", testFrames-1))
	vf = append(vf, videoFilters(spec, nil)...)
	vf = append(vf, hw.uploadFilters(gpu)...)

	args := append([]string{"-hide_banner", "-loglevel", "error"}, hw.inputArgs(gpu)...)
	args = append(args,
		"-f", "lavfi", "-i", "testsrc2=size="+size+":rate=25:duration=0.04",
		"-vf", strings.Join(vf, ","),
	)
	args = append(args, hw.codecArgs()...)
	return append(args,
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%.3f)", testFrames/25.0/testKeyframes),
		"-flush_packets", "1", "-f", "framecrc", "-")
}

// testEncode runs testArgs, checks that every keyframe it forced came out, and
// returns the speed in frames per second. That is timed from the first packet
// to the last: opening the devices takes longer than a fast GPU's whole test,
// and is paid once per batch of a thousand-odd frames.
func testEncode(hw *Hardware, hdr bool) (fps float64, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), testEncodeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", testArgs(hw, hdr)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	var first, last time.Time
	packets, keys := 0, 0
	for lines := bufio.NewScanner(stdout); lines.Scan(); {
		packet, key := parsePacket(lines.Text())
		if !packet {
			continue
		}
		last = time.Now()
		if packets == 0 {
			first = last
		}
		packets++
		if key {
			keys++
		}
	}
	err = cmd.Wait()
	switch line := gpuError(stderr.Bytes()); {
	case ctx.Err() != nil:
		return 0, fmt.Errorf("no answer within %s", testEncodeTimeout)
	case err != nil && line != "":
		return 0, errors.New(line)
	case err != nil:
		return 0, err
	case packets < 2 || keys < testKeyframes:
		return 0, fmt.Errorf("%d packets with %d keyframes came out, want %d with %d", packets, keys, testFrames, testKeyframes)
	}
	return float64(packets-1) / max(last.Sub(first).Seconds(), 0.001), nil
}

// parsePacket reads one line of framecrc output: whether it describes a packet
// at all, and whether that is a keyframe. Every other packet carries an "F="
// flags field.
func parsePacket(line string) (packet, key bool) {
	line = strings.TrimSpace(line)
	packet = line != "" && !strings.HasPrefix(line, "#")
	return packet, packet && !strings.Contains(line, "F=")
}

// gpuError picks the line of ffmpeg's output that says why an encoder or filter
// failed: the first, since the rest is the pipeline coming down. What the
// decoder says when it falls back to software comes earlier still, and is not
// an error at all.
func gpuError(out []byte) string {
	for line := range strings.Lines(string(out)) {
		line = strings.TrimSpace(line)
		if line != "" && !strings.Contains(line, "Failed setup for format") && !strings.Contains(line, "No support for codec") {
			return line
		}
	}
	return ""
}
