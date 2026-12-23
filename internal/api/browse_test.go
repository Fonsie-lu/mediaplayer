package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"mediaplayer/internal/config"
)

func names(e []FileEntry) []string {
	out := make([]string, len(e))
	for i := range e {
		out[i] = e[i].Name
	}
	return out
}

func TestSortEntriesFoldersFirst(t *testing.T) {
	e := []FileEntry{
		{Name: "b.mkv", Ctime: 2},
		{Name: "dir", IsDir: true, Ctime: 1},
		{Name: "a.mkv", Ctime: 3},
	}
	sortEntries(e, "ctime_desc")
	got := names(e)
	want := []string{"dir", "a.mkv", "b.mkv"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ctime_desc: got %v, want %v", got, want)
		}
	}
}

func TestSortEntriesNameCaseInsensitive(t *testing.T) {
	e := []FileEntry{
		{Name: "Zebra.mkv"},
		{Name: "apple.mkv"},
		{Name: "Mango.mkv"},
	}
	sortEntries(e, "name_asc")
	got := names(e)
	want := []string{"apple.mkv", "Mango.mkv", "Zebra.mkv"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("name_asc: got %v, want %v", got, want)
		}
	}
}

func TestClassify(t *testing.T) {
	if classify("x", true) != "folder" {
		t.Error("dir should be folder")
	}
	if classify("a.MKV", false) != "video" {
		t.Error("extension match should be case-insensitive")
	}
	if classify("a.vid", false) != "video" {
		t.Error("vid should be video")
	}
	if classify("a.txt", false) != "other" {
		t.Error("txt should be other")
	}
}

// The comparator has six branches and the two tests above cover two of them;
// this pins the rest, including that an unknown key falls back to ctime_desc.
func TestSortEntriesAllKeys(t *testing.T) {
	// Name, size and ctime order the three files differently on purpose: with
	// one shared ordering, a branch reading the wrong field would still pass.
	// The directory is in every case because folders-first outranks the key.
	base := []FileEntry{
		{Name: "dir", IsDir: true, Size: 4096, Ctime: 5},
		{Name: "b.mkv", Size: 30, Ctime: 3},
		{Name: "C.mkv", Size: 10, Ctime: 1},
		{Name: "a.mkv", Size: 20, Ctime: 2},
	}
	cases := map[string][]string{
		"name_asc":   {"dir", "a.mkv", "b.mkv", "C.mkv"},
		"name_desc":  {"dir", "C.mkv", "b.mkv", "a.mkv"},
		"size_asc":   {"dir", "C.mkv", "a.mkv", "b.mkv"},
		"size_desc":  {"dir", "b.mkv", "a.mkv", "C.mkv"},
		"ctime_asc":  {"dir", "C.mkv", "a.mkv", "b.mkv"},
		"ctime_desc": {"dir", "b.mkv", "a.mkv", "C.mkv"},
		"":           {"dir", "b.mkv", "a.mkv", "C.mkv"}, // unknown = ctime_desc
	}
	for by, want := range cases {
		e := append([]FileEntry(nil), base...)
		sortEntries(e, by)
		if got := names(e); !slices.Equal(got, want) {
			t.Errorf("sort %q: got %v, want %v", by, got, want)
		}
	}
}

// A symlinked folder inside the mount must list — and therefore open — as a
// folder; a link leaving the mount keeps the link's own info rather than
// reporting on a host file the mount was never meant to expose.
func TestBrowseFollowsInMountSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(filepath.Join(root, "real"), 0o755))
	must(os.WriteFile(filepath.Join(root, "film.mkv"), make([]byte, 1000), 0o644))
	must(os.WriteFile(filepath.Join(outside, "secret.mkv"), make([]byte, 5000), 0o644))
	must(os.Symlink("real", filepath.Join(root, "linkdir")))
	must(os.Symlink("film.mkv", filepath.Join(root, "linkfilm.mkv")))
	must(os.Symlink(filepath.Join(outside, "secret.mkv"), filepath.Join(root, "escape.mkv")))

	h := &Handler{Cfg: config.New(config.Snapshot{Mounts: []config.Mount{{Name: "m", Path: root}}})}
	rec := httptest.NewRecorder()
	h.browse(rec, httptest.NewRequest("GET", "/api/browse?mount=0&path=", nil))
	var res struct{ Entries []FileEntry }
	must(json.Unmarshal(rec.Body.Bytes(), &res))
	byName := map[string]FileEntry{}
	for _, e := range res.Entries {
		byName[e.Name] = e
	}

	if e := byName["linkdir"]; !e.IsDir || e.Kind != "folder" {
		t.Errorf("linkdir = %+v, want a folder", e)
	}
	if e := byName["linkfilm.mkv"]; e.Size != 1000 {
		t.Errorf("linkfilm.mkv size = %d, want the target's 1000", e.Size)
	}
	if e := byName["escape.mkv"]; e.Size == 5000 {
		t.Error("escape.mkv reports the size of a file outside the mount")
	}
	if names(res.Entries)[0] != "linkdir" {
		t.Errorf("order = %v, want the linked folder sorted with the folders", names(res.Entries))
	}
}

// A directory that no longer exists is a 404, which is what tells the page its
// remembered location is gone; anything else that fails to list stays a 500.
func TestBrowseMissingDirectoryIs404(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	h := &Handler{Cfg: config.New(config.Snapshot{Mounts: []config.Mount{{Name: "m", Path: root}}})}
	for path, want := range map[string]int{
		"":         http.StatusOK,
		"gone":     http.StatusNotFound,
		"file.txt": http.StatusInternalServerError, // not a directory
	} {
		rec := httptest.NewRecorder()
		h.browse(rec, httptest.NewRequest("GET", "/api/browse?mount=0&path="+path, nil))
		if rec.Code != want {
			t.Errorf("browse %q: status %d, want %d", path, rec.Code, want)
		}
	}
}
