package transcode

import (
	"slices"
	"strings"
	"testing"
)

func TestParseVTT(t *testing.T) {
	doc := "WEBVTT\n\n00:01.000 --> 00:04.500\n<i>one</i>\nsecond line\n\n" +
		"id\n01:24:21.000 --> 01:24:24.000 line:0 align:start\r\ntwo\n\n" +
		"00:09.000 --> 00:08.000\nbackwards\n\n00:10.000 --> 00:11.000\n\n\nNOTE not a cue\n"
	want := []Cue{{1, 4.5, "<i>one</i>\nsecond line"}, {5061, 5064, "two"}}
	if got := parseVTT(doc); !slices.Equal(got, want) {
		t.Errorf("parseVTT = %+v, want %+v", got, want)
	}
	// JSON must say [] rather than null, or the page trips over it.
	if got := parseVTT("WEBVTT\n"); got == nil || len(got) != 0 {
		t.Errorf("no cues = %#v, want an empty slice", got)
	}
}

func TestWindowCues(t *testing.T) {
	cues := []Cue{
		{0, 3, "clamped"},   // on screen at the inpoint: its times are wrong
		{2, 5, "over"},      // ends before the window opens
		{8, 12, "reaching"}, // on screen as it opens
		{20, 22, "inside"},
	}
	want := []Cue{{598, 602, "reaching"}, {610, 612, "inside"}}
	if got := windowCues(cues, 590, 600); !slices.Equal(got, want) {
		t.Errorf("windowCues = %+v, want %+v", got, want)
	}
	// At the head of the video nothing was cut off, so 0 is a real start.
	if got := windowCues([]Cue{{0, 3, "first"}}, 0, 0); len(got) != 1 {
		t.Errorf("a cue at 0 in the first window was dropped: %+v", got)
	}
}

// The script is line-based: a file name must not be able to add lines to it.
func TestConcatScript(t *testing.T) {
	got, err := concatScript("/m/it's.mkv", 5590, 5722)
	if err != nil {
		t.Fatal(err)
	}
	if want := `file 'file:/m/it'\''s.mkv'`; !strings.Contains(got, want+"\n") {
		t.Errorf("script = %q, want the line %s", got, want)
	}
	if !strings.Contains(got, "inpoint 5590.000\noutpoint 5722.000\n") {
		t.Errorf("script = %q, want both ends of the window", got)
	}
	for _, name := range []string{"/m/a'\nfile '/etc/passwd", "/m/a\rb"} {
		if s, err := concatScript(name, 0, 1); err == nil {
			t.Errorf("concatScript(%q) = %q, want it refused", name, s)
		}
	}
}

func TestEscapeCue(t *testing.T) {
	for in, want := range map[string]string{
		"<i>a</i> < b":     "<i>a</i> &lt; b",
		"I <3 you":         "I &lt;3 you",
		"<b>x</b><u>y</u>": "<b>x</b><u>y</u>",
		"<line> <":         "&lt;line> &lt;",
		"plain & simple":   "plain & simple",
	} {
		if got := escapeCue(in); got != want {
			t.Errorf("escapeCue(%q) = %q, want %q", in, got, want)
		}
	}
}
