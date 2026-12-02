package app

import (
	"os"
	"path/filepath"
	"testing"

	ampapi "amdl/internal/amp-api"
	"amdl/internal/config"
)

func testRunner() *Runner {
	return NewRunner(config.ConfigSet{
		Metadata: config.MetadataConfig{
			Lyrics:  config.LyricsConfig{SaveFile: true, SaveBasic: true, Embed: true, Format: "lrc", Type: "syllable-lyrics"},
			Artwork: config.ArtworkConfig{Embed: true},
			Tags:    config.TagsConfig{SortOrder: true},
		},
	})
}

// songAlbumFixture mirrors a one-track single like JISOO — CLICK, including
// the tag layout the download+convert pipeline produces.
func songAlbumFixture(t *testing.T) (ampapi.SongRespData, ampapi.AlbumRespData) {
	t.Helper()
	var song ampapi.SongRespData
	song.ID = "s1"
	song.Attributes.Name = "CLICK"
	song.Attributes.ArtistName = "JISOO"
	song.Attributes.AlbumName = "CLICK - Single"
	song.Attributes.ComposerName = "JISOO"
	song.Attributes.GenreNames = []string{"K-Pop"}
	song.Attributes.TrackNumber = 1
	song.Attributes.DiscNumber = 1
	song.Attributes.Isrc = "USWB12503602"
	song.Attributes.ReleaseDate = "2026-09-04"

	var album ampapi.AlbumRespData
	album.Attributes.ArtistName = "JISOO"
	album.Attributes.TrackCount = 1
	album.Attributes.ReleaseDate = "2026-09-04"
	album.Attributes.Copyright = "℗ 2026 Warner Records Inc."
	album.Attributes.Upc = "054391222855"
	album.Attributes.RecordLabel = "Warner Records"
	album.Relationships.Tracks.Data = []ampapi.TrackRespData{{}}
	album.Relationships.Tracks.Data[0].Attributes.DiscNumber = 1
	return song, album
}

func TestDesiredFlacTags(t *testing.T) {
	r := testRunner()
	song, album := songAlbumFixture(t)

	got := r.desiredFlacTags(song, album, "[00:01.00]<00:01.00>hi")
	want := map[string]string{
		"title": "CLICK", "artist": "JISOO", "album": "CLICK - Single",
		"album_artist": "JISOO", "composer": "JISOO", "genre": "K-Pop",
		"track": "1/1", "disc": "1/1", "date": "2026-09-04",
		"copyright": "℗ 2026 Warner Records Inc.", "ISRC": "USWB12503602",
		"UPC": "054391222855", "PERFORMER": "JISOO", "RELEASETIME": "2026-09-04",
		"LABEL": "Warner Records", "lyrics": "[00:01.00]<00:01.00>hi",
		"sort_name": "CLICK", "sort_artist": "JISOO", "sort_composer": "JISOO",
		"sort_album": "CLICK - Single", "sort_album_artist": "JISOO",
	}
	if len(got) != len(want) {
		t.Fatalf("field count %d != %d: %v", len(got), len(want), got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestDesiredFlacTagsOmitsEmptyAndRespectsConfig(t *testing.T) {
	r := testRunner()
	r.Config.Metadata.Tags.SortOrder = false
	r.Config.Metadata.Lyrics.Embed = false
	song, album := songAlbumFixture(t)
	song.Attributes.ComposerName = ""
	album.Attributes.RecordLabel = ""

	got := r.desiredFlacTags(song, album, "lrc")
	for _, k := range []string{"composer", "label", "sort_name", "lyrics"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s should be omitted, got %q", k, got[k])
		}
	}
}

func TestTagDiffs(t *testing.T) {
	current := map[string]string{
		"title": "CLICK", "artist": "JISOO", "genre": "K-Pop ",
		"replaygain_track_gain": "-6.5 dB",
	}
	desired := map[string]string{
		"title": "CLICK", "artist": "JISOO ", "genre": "K-Pop", "isrc": "USWB12503602",
	}
	diffs := tagDiffs(current, desired)
	// artist differs only by trailing space → not a diff; isrc missing → diff;
	// replaygain_* not managed → never a diff
	if len(diffs) != 1 || diffs[0] != "isrc" {
		t.Fatalf("diffs = %v, want [isrc]", diffs)
	}
}

func TestTagDiffsCaseInsensitiveKeys(t *testing.T) {
	if d := tagDiffs(map[string]string{"lyrics": "x"}, map[string]string{"lyrics": "x"}); len(d) != 0 {
		t.Fatalf("lowercase match should be clean: %v", d)
	}
	if d := tagDiffs(map[string]string{"isrc": "x"}, map[string]string{"ISRC": "x"}); len(d) != 0 {
		t.Fatalf("case-insensitive key match should be clean: %v", d)
	}
	if d := tagDiffs(map[string]string{"ISRC": "x"}, map[string]string{"ISRC": "y"}); len(d) != 1 {
		t.Fatalf("value mismatch must diff: %v", d)
	}
}

func TestDirHasCover(t *testing.T) {
	dir := t.TempDir()
	if dirHasCover(dir) {
		t.Fatal("empty dir has no cover")
	}
	os.WriteFile(filepath.Join(dir, "cover.jpg"), nil, 0644)
	if !dirHasCover(dir) {
		t.Fatal("cover.jpg should count")
	}
	dir2 := t.TempDir()
	os.WriteFile(filepath.Join(dir2, "folder.jpg"), nil, 0644)
	if !dirHasCover(dir2) {
		t.Fatal("folder.jpg should count")
	}
}

func TestMatchableTagsPathFallback(t *testing.T) {
	path := filepath.Join("root", "JISOO", "CLICK - Single", "01. CLICK.m4a")
	got := matchableTags(path, map[string]string{})
	if got.title != "CLICK" || got.artist != "JISOO" {
		t.Fatalf("fallback = %q / %q, want CLICK / JISOO", got.title, got.artist)
	}
	if got.album != "" {
		t.Fatalf("album must stay empty for lenient matching, got %q", got.album)
	}

	tagged := map[string]string{"title": "CLICK", "artist": "JISOO", "isrc": "X"}
	got = matchableTags(path, tagged)
	if got.isrc != "X" || got.artist != "JISOO" {
		t.Fatalf("tagged file should use its tags, got %+v", got)
	}
}
