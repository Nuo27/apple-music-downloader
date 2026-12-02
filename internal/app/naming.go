package app

import (
	"fmt"
	"strings"

	ampapi "amdl/internal/amp-api"
	"amdl/internal/model"
)

// 歌手/专辑/歌曲三级命名统一从这些函数渲染,下载路径与 --fix-playlists
// 修复共用,保证两种来源产出完全相同的目录与文件名。

// artistFolderName 渲染歌手子文件夹名(ArtistFolder 模板),未配置该段时返回空。
func (r *Runner) artistFolderName(album ampapi.AlbumRespData) string {
	if r.Config.Paths.ArtistFolder == "" {
		return ""
	}
	artistId := ""
	if len(album.Relationships.Artists.Data) > 0 {
		artistId = album.Relationships.Artists.Data[0].ID
	}
	name := strings.NewReplacer(
		"{UrlArtistName}", r.LimitString(album.Attributes.ArtistName),
		"{ArtistName}", r.LimitString(album.Attributes.ArtistName),
		"{ArtistId}", artistId,
	).Replace(r.Config.Paths.ArtistFolder)
	if strings.HasSuffix(name, ".") {
		name = strings.ReplaceAll(name, ".", "")
	}
	return strings.TrimSpace(name)
}

// albumFolderName 渲染专辑文件夹名(AlbumFolder 模板)。
func (r *Runner) albumFolderName(album ampapi.AlbumRespData, albumId, quality, codec, tag string) string {
	return strings.NewReplacer(
		"{ReleaseDate}", album.Attributes.ReleaseDate,
		"{ReleaseYear}", releaseYear(album.Attributes.ReleaseDate),
		"{ArtistName}", r.LimitString(album.Attributes.ArtistName),
		"{AlbumName}", r.LimitString(album.Attributes.Name),
		"{UPC}", album.Attributes.Upc,
		"{RecordLabel}", album.Attributes.RecordLabel,
		"{Copyright}", album.Attributes.Copyright,
		"{AlbumId}", albumId,
		"{Quality}", quality,
		"{Codec}", codec,
		"{Tag}", tag,
	).Replace(r.Config.Paths.AlbumFolder)
}

// songFileName 渲染歌曲文件名(SongFile 模板,不含扩展名)。
func (r *Runner) songFileName(track *model.Track, quality, tag string) string {
	return strings.NewReplacer(
		"{SongId}", track.ID,
		"{SongNumer}", fmt.Sprintf("%02d", track.TaskNum),
		"{ArtistName}", r.LimitString(track.Resp.Attributes.ArtistName),
		"{SongName}", r.LimitString(track.Resp.Attributes.Name),
		"{DiscNumber}", fmt.Sprintf("%0d", track.Resp.Attributes.DiscNumber),
		"{TrackNumber}", fmt.Sprintf("%0d", track.Resp.Attributes.TrackNumber),
		"{Quality}", quality,
		"{Tag}", tag,
		"{Codec}", track.Codec,
	).Replace(r.Config.Paths.SongFile)
}

// albumTagSuffix 渲染专辑级内容分级标记后缀(AppleMaster/Explicit/Clean 配置)。
func (r *Runner) albumTagSuffix(album ampapi.AlbumRespData) string {
	join := []string{}
	if album.Attributes.IsAppleDigitalMaster || album.Attributes.IsMasteredForItunes {
		if r.Config.Paths.AppleMaster != "" {
			join = append(join, r.Config.Paths.AppleMaster)
		}
	}
	if album.Attributes.ContentRating == "explicit" {
		if r.Config.Paths.Explicit != "" {
			join = append(join, r.Config.Paths.Explicit)
		}
	}
	if album.Attributes.ContentRating == "clean" {
		if r.Config.Paths.Clean != "" {
			join = append(join, r.Config.Paths.Clean)
		}
	}
	return strings.Join(join, " ")
}
