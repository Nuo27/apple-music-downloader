package app

import (
	"testing"

	"amdl/internal/amp-api"
	"amdl/internal/config"
	"amdl/internal/model"
)

func testAlbum(artist, name string) ampapi.AlbumRespData {
	var a ampapi.AlbumRespData
	a.Attributes.ArtistName = artist
	a.Attributes.Name = name
	return a
}

func namingRunner() *Runner {
	return NewRunner(config.ConfigSet{Paths: config.PathsConfig{
		LimitMax:     200,
		ArtistFolder: "{UrlArtistName}",
		AlbumFolder:  "{AlbumName}",
		SongFile:     "{SongNumer}. {SongName}",
	}})
}

func TestArtistFolderName(t *testing.T) {
	r := namingRunner()
	album := testAlbum("Sung Si Kyung", "The First")
	if got := r.artistFolderName(album); got != "Sung Si Kyung" {
		t.Errorf("artistFolderName = %q, want %q", got, "Sung Si Kyung")
	}
	r.Config.Paths.ArtistFolder = ""
	if got := r.artistFolderName(album); got != "" {
		t.Errorf("artistFolderName with empty template = %q, want empty", got)
	}
}

func TestAlbumFolderName(t *testing.T) {
	r := namingRunner()
	album := testAlbum("Sung Si Kyung", "The First")
	if got := r.albumFolderName(album, "123", "", "ALAC", ""); got != "The First" {
		t.Errorf("albumFolderName = %q, want %q", got, "The First")
	}
	r.Config.Paths.AlbumFolder = "{ArtistName} - {AlbumName}"
	if got := r.albumFolderName(album, "123", "", "ALAC", ""); got != "Sung Si Kyung - The First" {
		t.Errorf("albumFolderName = %q, want %q", got, "Sung Si Kyung - The First")
	}
}

func TestSongFileName(t *testing.T) {
	r := namingRunner()
	track := &model.Track{ID: "42", TaskNum: 7, Codec: "ALAC"}
	track.Resp.Attributes.ArtistName = "Sung Si Kyung"
	track.Resp.Attributes.Name = "It's You"
	track.Resp.Attributes.TrackNumber = 7
	track.Resp.Attributes.DiscNumber = 1
	if got := r.songFileName(track, "", ""); got != "07. It's You" {
		t.Errorf("songFileName = %q, want %q", got, "07. It's You")
	}
}

// 命名与 forbiddenNames 清洗共同决定最终路径:非法字符替换为下划线。
func TestSongFileNameSanitized(t *testing.T) {
	r := namingRunner()
	track := &model.Track{TaskNum: 2, Codec: "ALAC"}
	track.Resp.Attributes.Name = `a/b:c`
	if got := forbiddenNames.ReplaceAllString(r.songFileName(track, "", ""), "_"); got != `02. a_b_c` {
		t.Errorf("sanitized name = %q, want %q", got, `02. a_b_c`)
	}
}

func TestAlbumTagSuffix(t *testing.T) {
	r := namingRunner()
	r.Config.Paths.AppleMaster = "[M]"
	r.Config.Paths.Explicit = "[E]"
	r.Config.Paths.Clean = "[C]"

	album := testAlbum("A", "X")
	album.Attributes.IsAppleDigitalMaster = true
	album.Attributes.ContentRating = "explicit"
	if got := r.albumTagSuffix(album); got != "[M] [E]" {
		t.Errorf("albumTagSuffix = %q, want %q", got, "[M] [E]")
	}
}
