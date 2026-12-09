package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	ampapi "amdl/internal/amp-api"
	"amdl/internal/model"
)

var errFixConflict = errors.New("target already exists")

// songToTrackData 把 SongRespData 转成 Track.Resp 使用的 TrackRespData,
// 两者 JSON 同形,往返序列化最省事也最不容易漏字段。
func songToTrackData(song ampapi.SongRespData) (ampapi.TrackRespData, error) {
	raw, err := json.Marshal(song)
	if err != nil {
		return ampapi.TrackRespData{}, err
	}
	var out ampapi.TrackRespData
	if err := json.Unmarshal(raw, &out); err != nil {
		return ampapi.TrackRespData{}, err
	}
	return out, nil
}

// FixPlaylists 重建歌单方式下载的文件:按 Apple 曲目数据把每个文件重新
// 嵌入其所属专辑封面,并移动到与专辑下载完全一致的 歌手/专辑/编号.曲名
// 位置;同名歌词 sidecar 一并迁移。收尾清除只剩歌单产物(封面/m3u)的目录。
func (r *Runner) FixPlaylists(dir, token string) error {
	if dir == "" {
		dir = "."
	}
	var files []string
	var skippedOther int
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".flac":
			files = append(files, path)
		case ".m4a":
			skippedOther++
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(files) == 0 {
		fmt.Println("No .flac files found under", dir)
		return nil
	}

	var fixed, conflicts, unmatched, errored int
	var conflictList []string
	for i, path := range files {
		fmt.Printf("[Fix %d/%d] %s\n", i+1, len(files), filepath.Base(path))
		switch err := r.fixPlaylistFile(path, token); {
		case err == nil:
			fixed++
		case errors.Is(err, errFixConflict):
			conflicts++
			conflictList = append(conflictList, err.Error())
		case errors.Is(err, errNoMatch):
			unmatched++
		default:
			fmt.Println(" ", err)
			errored++
		}
	}

	fmt.Printf("Fix finished: %d/%d fixed | %d conflicts | %d unmatched | %d errors | %d non-flac skipped\n",
		fixed, len(files), conflicts, unmatched, errored, skippedOther)
	for _, c := range conflictList {
		fmt.Println("  [conflict]", c)
	}
	r.cleanPlaylistDirs(dir)
	// 有失败就以非零码退出,webui 的任务靠子进程退出码判定成败
	if errored > 0 {
		return fmt.Errorf("%d/%d files failed", errored, len(files))
	}
	return nil
}

// fixPlaylistFile 处理单个文件:解析曲目 → 定位专辑 → 换封面 → 迁移。
func (r *Runner) fixPlaylistFile(path, token string) error {
	tags, err := readAudioTags(path, r.Config.Convert.FFmpegPath)
	if err != nil {
		return fmt.Errorf("read tags: %w", err)
	}
	songID, err := r.resolveSongID(tags, token)
	if err != nil && !errors.Is(err, errNoMatch) {
		// 网络/鉴权故障不是"匹配不上",原样上报,别让 API 故障被统计成 unmatched
		return fmt.Errorf("resolve song: %w", err)
	}
	if err != nil {
		return fmt.Errorf("%w: %s — %s", errNoMatch, tags.artist, tags.title)
	}
	manifest, err := ampapi.GetSongResp(r.Config.General.Storefront, songID, r.Config.General.Language, token)
	if err != nil {
		return fmt.Errorf("get song response: %w", err)
	}
	songData, err := songToTrackData(manifest.Data[0])
	if err != nil {
		return err
	}
	albumId := ""
	if len(manifest.Data[0].Relationships.Albums.Data) > 0 {
		albumId = manifest.Data[0].Relationships.Albums.Data[0].ID
	}
	if albumId == "" {
		return errors.New("no album for song " + songID)
	}
	// 专辑数据按 albumId 获取,与 ripAlbum/ripPlaylistTrack 完全同源;
	// 歌曲Href的/albums集合与 GetSongResp 的 albums[0] 排序可能指向不同版本
	album := model.NewAlbum(r.Config.General.Storefront, albumId)
	if err := album.GetResp(token, r.Config.General.Language); err != nil {
		return fmt.Errorf("get album response: %w", err)
	}
	track := model.Track{Resp: songData, Language: r.Config.General.Language, AlbumData: album.Resp.Data[0]}

	// 目标目录与文件名:与 ripAlbum/ripTrack 相同的渲染方式
	singerFolder := filepath.Join(r.Config.Paths.Alac,
		forbiddenNames.ReplaceAllString(r.artistFolderName(track.AlbumData), "_"))
	tagString := r.albumTagSuffix(track.AlbumData)
	// ponytail: album/song 命名的 quality 占位传空串——模板用 {Quality} 时
	// 修复路径会与下载路径(ripAlbum 按 m3u8 实测音质)分歧;需要时照
	// ripAlbum 的 strings.Contains 门控 + extractMedia 逻辑补齐
	albumFolderName := r.albumFolderName(track.AlbumData, albumId, "", "ALAC", tagString)
	albumFolder, err := r.prepareCollectionFolder(singerFolder, albumFolderName)
	if err != nil {
		return fmt.Errorf("create album folder: %w", err)
	}
	// 曲目编号与 ripAlbum 一致:取歌曲在专辑曲目列表中的位置(i+1),
	// 而非歌曲元数据里的 TrackNumber——特别版/精选辑两者会不一致
	taskNum := songData.Attributes.TrackNumber
	for i, t := range track.AlbumData.Relationships.Tracks.Data {
		if t.ID == songID {
			taskNum = i + 1
			break
		}
	}
	nameTrack := model.Track{ID: songID, TaskNum: taskNum, Codec: "ALAC", Resp: songData}
	fileName := forbiddenNames.ReplaceAllString(r.songFileName(&nameTrack, "", tagString), "_")
	target := filepath.Join(albumFolder, fileName+".flac")
	if sameFile, _ := fileExists(target); sameFile {
		return fmt.Errorf("%w: %s", errFixConflict, target)
	}

	// 专辑封面:落在专辑目录(与专辑下载一致),同时作为内嵌来源
	covPath, err := r.writeCover(albumFolder, "cover", track.AlbumData.Attributes.Artwork.URL)
	if err != nil {
		return fmt.Errorf("download cover: %w", err)
	}

	// 不恢复旧 mtime:重封装后内容已变(嵌入封面),播放器靠 mtime 判断
	// 是否重读标签,与 update.go remuxFlac 同一约定
	tmp := filepath.Join(albumFolder, fileName+".amdl-tmp.flac")
	_ = os.Remove(tmp)
	args := []string{"-y", "-loglevel", "error", "-i", path, "-i", covPath,
		"-map", "0:a", "-map", "1:v", "-c", "copy", "-disposition:v:0", "attached_pic",
		"-map_metadata", "0", "-map_metadata:s:a:0", "0:s:a:0", tmp}
	cmd := hideConsole(exec.Command(r.Config.Convert.FFmpegPath, args...))
	if out, err := cmd.CombinedOutput(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("remux cover: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("move: %w", err)
	}

	// 同名歌词 sidecar 跟随迁移(直接按名检查,不走 glob——曲名里的
	// 方括号会被当作 glob 元字符导致漏迁)
	oldBase := strings.TrimSuffix(path, filepath.Ext(path))
	newBase := strings.TrimSuffix(target, filepath.Ext(target))
	for _, suffix := range []string{"." + r.Config.Metadata.Lyrics.Format, ".basic.lrc"} {
		if _, err := os.Stat(oldBase + suffix); err == nil {
			if err := os.Rename(oldBase+suffix, newBase+suffix); err != nil {
				fmt.Println("  move sidecar failed:", err)
			}
		}
	}
	if err := os.Remove(path); err != nil {
		fmt.Println("  remove original failed:", err)
	}
	fmt.Println("  →", target)
	return nil
}

// cleanPlaylistDirs 删除只剩歌单产物(cover/folder 图、m3u)的目录,自底向上,
// 根目录本身清空后也一并删除。含任何其他文件的目录保持原样。
func (r *Runner) cleanPlaylistDirs(dir string) {
	var removeIfArtifactOnly func(path string) bool
	removeIfArtifactOnly = func(path string) bool {
		entries, err := os.ReadDir(path)
		if err != nil {
			return false
		}
		for _, e := range entries {
			if e.IsDir() {
				if !removeIfArtifactOnly(filepath.Join(path, e.Name())) {
					return false
				}
				continue
			}
			name := e.Name()
			if strings.EqualFold(name, "cover.jpg") || strings.EqualFold(name, "folder.jpg") {
				continue
			}
			switch strings.ToLower(filepath.Ext(name)) {
			case ".m3u", ".m3u8":
				continue
			}
			return false
		}
		if err := os.RemoveAll(path); err != nil {
			fmt.Println("  remove dir failed:", path, err)
			return false
		}
		fmt.Println("  removed dir:", path)
		return true
	}
	removeIfArtifactOnly(dir)
}
