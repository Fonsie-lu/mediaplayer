package api

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestFindSidecars(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	dir := filepath.Join(root, "films")
	if err := os.MkdirAll(filepath.Join(dir, "part 1.dir.srt"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		filepath.Join(dir, "part 1.srt"),
		filepath.Join(dir, "Part 1.EN.forced.SRT"),
		filepath.Join(dir, "part 1.de.ass"),
		filepath.Join(dir, "part 10.srt"), // another film's
		filepath.Join(dir, "part 1.nfo"),
		filepath.Join(outside, "secret.srt"),
	} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A link out of the mount would be refused when opened.
	if err := os.Symlink(filepath.Join(outside, "secret.srt"), filepath.Join(dir, "part 1.link.srt")); err != nil {
		t.Fatal(err)
	}
	want := []sidecar{{"Part 1.EN.forced.SRT", "en.forced"}, {"part 1.de.ass", "de"}, {"part 1.srt", ""}}
	if got := findSidecars(root, "films/part 1.mkv"); !slices.Equal(got, want) {
		t.Errorf("findSidecars = %+v, want %+v", got, want)
	}
	if got := findSidecars(root, "nowhere/x.mkv"); got == nil || len(got) != 0 {
		t.Errorf("missing directory = %#v, want an empty list", got)
	}
}

func TestSubtitleWindow(t *testing.T) {
	for _, c := range []struct{ t, dur, start, end float64 }{
		{0, 1000, 0, 120},
		{119.9, 1000, 0, 120},
		{120, 1000, 120, 240},
		{990, 1000, 960, 1000},
		{5000, 1000, 0, 120}, // past the end
		{-3, 1000, 0, 120},
		{300, 0, 240, 360}, // unknown duration
	} {
		if start, end := subtitleWindow(c.t, c.dur); start != c.start || end != c.end {
			t.Errorf("subtitleWindow(%v, %v) = %v, %v, want %v, %v", c.t, c.dur, start, end, c.start, c.end)
		}
	}
}
