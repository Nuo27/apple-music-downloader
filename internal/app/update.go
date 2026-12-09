package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	ampapi "amdl/internal/amp-api"
	"amdl/internal/media/lyrics"
	"amdl/internal/model"
	"github.com/itouakirai/go-mp4tag"
)

var (
	errUpToDate = errors.New("already up to date")
	errNoMatch  = errors.New("no Apple Music match")
)

// audioTags is the tag subset library matching needs, normalized across
// containers.
type audioTags struct {
	title, artist, album, isrc string
	lyrics                     string
}

// UpdateLibrary walks dir and brings every .m4a/.flac file in line with the
// current config and Apple Music metadata, comparing first and touching only
// what differs — audio is never re-downloaded:
//
//   - leftover ALAC .m4a (failed tagging/conversion) is converted to the
//     configured format in place and then fully refreshed;
//   - .flac gets tag diffs patched, word-by-word lyrics (sidecar + embedded)
//     brought up to date, and missing covers (folder + embedded) filled in;
//   - lossy .m4a (Atmos/AAC) gets sidecar lyrics and folder covers only —
//     m4a tag rewriting would drop sort tags mp4tag cannot read back.
//
// The walk is idempotent: a second run without changes is a full no-op.
func (r *Runner) UpdateLibrary(dir, token string) error {
	if dir == "" {
		dir = "."
	}

	var files []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(entry.Name()), ".amdl-tmp.flac") {
			return nil
		}
		if ext := strings.ToLower(filepath.Ext(path)); ext == ".m4a" || ext == ".flac" {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(files) == 0 {
		fmt.Println("No .m4a/.flac files found under", dir)
		return nil
	}

	albumCache := map[string]ampapi.AlbumRespData{}
	var changed, upToDate, unmatched, errored int
	for i, path := range files {
		fmt.Printf("[Update %d/%d] %s\n", i+1, len(files), filepath.Base(path))
		switch err := r.updateFile(path, token, albumCache); {
		case err == nil:
			changed++
		case errors.Is(err, errUpToDate):
			upToDate++
		case errors.Is(err, errNoMatch):
			unmatched++
		default:
			fmt.Println(" ", err)
			errored++
		}
	}

	fmt.Printf("Update finished: %d/%d updated | %d up to date | %d unmatched | %d errors\n",
		changed, len(files), upToDate, unmatched, errored)
	// 有失败就以非零码退出,webui 的 update 任务靠子进程退出码判定成败
	if errored > 0 {
		return fmt.Errorf("%d/%d files failed", errored, len(files))
	}
	return nil
}

// convertTarget returns the conversion format that applies to in-library
// files, or "" when post-download conversion is off. "copy" produces no new
// format and is treated as off.
func (r *Runner) convertTarget() string {
	if !r.Config.Convert.AfterDownload {
		return ""
	}
	f := strings.ToLower(r.Config.Convert.Format)
	if f == "" || f == "copy" {
		return ""
	}
	return f
}

func (r *Runner) updateFile(path, token string, albumCache map[string]ampapi.AlbumRespData) error {
	probe, err := probeAudio(path, r.Config.Convert.FFmpegPath)
	if err != nil {
		return fmt.Errorf("probe: %w", err)
	}

	if strings.EqualFold(filepath.Ext(path), ".m4a") && probe.codec != "alac" {
		return r.updateSidecars(path, token, probe)
	}

	target := r.convertTarget()
	if strings.EqualFold(filepath.Ext(path), ".m4a") {
		if target == "" {
			// 转换未开启:遗留 ALAC m4a 只补伴随文件
			return r.updateSidecars(path, token, probe)
		}
		out, err := r.convertInPlace(path, target)
		if err != nil {
			return fmt.Errorf("convert: %w", err)
		}
		if target != "flac" {
			// 非 FLAC 目标不走标签重建,只补伴随文件(新文件需重新探测)
			outProbe, err := probeAudio(out, r.Config.Convert.FFmpegPath)
			if err != nil {
				return fmt.Errorf("probe: %w", err)
			}
			return r.updateSidecars(out, token, outProbe)
		}
		if probe, err = probeAudio(out, r.Config.Convert.FFmpegPath); err != nil {
			return fmt.Errorf("probe: %w", err)
		}
		path = out
	}
	return r.updateFlac(path, probe, token, albumCache)
}

// convertInPlace transcodes a leftover ALAC .m4a to target without touching
// the network, preserving the original mtime, and removes the source when the
// config says so.
func (r *Runner) convertInPlace(m4aPath, target string) (string, error) {
	out := strings.TrimSuffix(m4aPath, filepath.Ext(m4aPath)) + "." + target
	args, err := r.buildFFmpegArgs(r.Config.Convert.FFmpegPath, m4aPath, out, target, r.Config.Convert.ExtraArgs)
	if err != nil {
		return "", err
	}
	fmt.Println("  converting leftover ALAC m4a ->", target)
	cmd := hideConsole(exec.Command(r.Config.Convert.FFmpegPath, args...))
	if err := cmd.Run(); err != nil {
		os.Remove(out)
		return "", err
	}
	if !r.Config.Convert.KeepOriginal {
		if err := os.Remove(m4aPath); err != nil {
			fmt.Println("  remove m4a failed:", err)
		}
	}
	fmt.Println("  converted:", filepath.Base(out))
	return out, nil
}

// updateFlac compares one FLAC file against the API and patches what differs:
// tags, embedded lyrics, embedded cover — all in a single stream-copy remux
// when needed — plus sidecar lyrics and the folder cover.
func (r *Runner) updateFlac(path string, probe probeAudioResult, token string, albumCache map[string]ampapi.AlbumRespData) error {
	base := strings.TrimSuffix(path, filepath.Ext(path))
	dir := filepath.Dir(path)
	sidecar := base + "." + r.Config.Metadata.Lyrics.Format
	sidecarText, err := os.ReadFile(sidecar)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read sidecar: %w", err)
	}

	audio := matchableTags(path, probe.tags)
	songID, err := r.resolveSongID(audio, token)
	if err != nil && !errors.Is(err, errNoMatch) {
		// 网络/鉴权故障不是"匹配不上",原样上报,别让 API 故障被统计成 unmatched
		return fmt.Errorf("resolve song: %w", err)
	}
	if err != nil {
		songID, err = r.resolveSongViaSibling(path, token)
		if err != nil {
			return fmt.Errorf("%w: %s — %s", errNoMatch, audio.artist, audio.title)
		}
	}
	manifest, err := ampapi.GetSongResp(r.Config.General.Storefront, songID, r.Config.General.Language, token)
	if err != nil {
		return fmt.Errorf("get song response: %w", err)
	}
	song := manifest.Data[0]
	albumId := ""
	if len(song.Relationships.Albums.Data) > 0 {
		albumId = song.Relationships.Albums.Data[0].ID
	}
	if albumId == "" {
		return errors.New("no album for song " + songID)
	}
	album, ok := albumCache[albumId]
	if !ok {
		// 专辑数据按 albumId 获取,与 ripAlbum 完全同源
		a := model.NewAlbum(r.Config.General.Storefront, albumId)
		if err := a.GetResp(token, r.Config.General.Language); err != nil {
			return fmt.Errorf("get album response: %w", err)
		}
		album = a.Resp.Data[0]
		albumCache[albumId] = album
	}

	lrc := r.currentLyrics(string(sidecarText), probe.tags["lyrics"])
	if lrc == "" || r.Flags.ForceLyrics {
		if fetched, err := r.fetchLyrics(songID, token); err == nil {
			lrc = fetched
		} else {
			r.reportLyricsError(err)
		}
	}

	desired := r.desiredFlacTags(song, album, lrc)
	diffs := tagDiffs(probe.tags, desired)

	needEmbedCover := r.Config.Metadata.Artwork.Embed && !probe.hasPic
	coverMissing := !dirHasCover(dir)
	var covPath string
	if coverMissing || needEmbedCover {
		// writeCover 复用已存在的封面文件,同时作为内嵌来源
		if p, err := r.writeCover(dir, "cover", album.Attributes.Artwork.URL); err != nil {
			fmt.Println("  download cover failed:", err)
		} else {
			covPath = p
		}
	}

	changed := false
	attach := ""
	if needEmbedCover && covPath != "" {
		attach = covPath
	}
	if len(diffs) > 0 || attach != "" {
		// 只传差异键:未变的键由 -map_metadata 0 原样保留,命令行也
		// 不会被整份歌词撑爆(ponytail: >30K 字符的超长歌词仍是命令行
		// 上限,遇到再换 ffmetadata 文件输入)
		patch := make(map[string]string, len(diffs))
		for _, k := range diffs {
			patch[k] = desired[k]
		}
		if err := remuxFlac(path, patch, attach, r.Config.Convert.FFmpegPath); err != nil {
			return fmt.Errorf("rewrite tags: %w", err)
		}
		fmt.Printf("  tags updated: %s\n", strings.Join(diffs, ", "))
		changed = true
	}
	if coverMissing && covPath != "" {
		fmt.Println("  cover saved:", filepath.Base(covPath))
		changed = true
	}
	if r.writeLyricsSidecars(base, lrc) {
		changed = true
	}

	if !changed {
		return errUpToDate
	}
	return nil
}

// updateSidecars handles files whose embedded content must stay untouched
// (lossy m4a): sidecar lyrics and the folder cover only.
func (r *Runner) updateSidecars(path, token string, probe probeAudioResult) error {
	base := strings.TrimSuffix(path, filepath.Ext(path))
	dir := filepath.Dir(path)
	sidecar := base + "." + r.Config.Metadata.Lyrics.Format
	sidecarText, err := os.ReadFile(sidecar)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read sidecar: %w", err)
	}

	coverMissing := !dirHasCover(dir)
	wantLyrics := r.Config.Metadata.Lyrics.SaveFile || r.Config.Metadata.Lyrics.SaveBasic
	if !wantLyrics && !coverMissing {
		return errUpToDate
	}

	lrc := r.currentLyrics(string(sidecarText), probe.tags["lyrics"])
	needLyrics := wantLyrics && (lrc == "" || r.Flags.ForceLyrics)
	if !needLyrics && !coverMissing {
		return errUpToDate
	}

	audio := matchableTags(path, probe.tags)
	songID, err := r.resolveSongID(audio, token)
	if err != nil && !errors.Is(err, errNoMatch) {
		return fmt.Errorf("resolve song: %w", err)
	}
	if err != nil {
		songID, err = r.resolveSongViaSibling(path, token)
		if err != nil {
			return fmt.Errorf("%w: %s — %s", errNoMatch, audio.artist, audio.title)
		}
	}

	if needLyrics {
		if fetched, err := r.fetchLyrics(songID, token); err == nil {
			lrc = fetched
		} else {
			r.reportLyricsError(err)
		}
	}

	changed := false
	if coverMissing {
		manifest, err := ampapi.GetSongResp(r.Config.General.Storefront, songID, r.Config.General.Language, token)
		if err != nil {
			return fmt.Errorf("get song response: %w", err)
		}
		albumId := ""
		if len(manifest.Data[0].Relationships.Albums.Data) > 0 {
			albumId = manifest.Data[0].Relationships.Albums.Data[0].ID
		}
		if albumId == "" {
			return errors.New("no album for song " + songID)
		}
		a := model.NewAlbum(r.Config.General.Storefront, albumId)
		if err := a.GetResp(token, r.Config.General.Language); err != nil {
			return fmt.Errorf("get album response: %w", err)
		}
		if p, err := r.writeCover(dir, "cover", a.Resp.Data[0].Attributes.Artwork.URL); err != nil {
			fmt.Println("  download cover failed:", err)
		} else {
			fmt.Println("  cover saved:", filepath.Base(p))
			changed = true
		}
	}
	if r.writeLyricsSidecars(base, lrc) {
		changed = true
	}
	if !changed {
		return errUpToDate
	}
	return nil
}

// currentLyrics picks the best local word-by-word source between the sidecar
// and the embedded lyrics, so a fetch is only needed when neither qualifies.
func (r *Runner) currentLyrics(sidecar, embedded string) string {
	if r.Config.Metadata.Lyrics.Format != "lrc" {
		if sidecar != "" {
			return sidecar
		}
		return embedded
	}
	if lyrics.HasWordTags(sidecar) {
		return sidecar
	}
	if lyrics.HasWordTags(embedded) {
		return embedded
	}
	return ""
}

func (r *Runner) fetchLyrics(songID, token string) (string, error) {
	return lyrics.Get(songID, r.Config.Metadata.Lyrics.Type, r.Config.General.Language,
		r.Config.Metadata.Lyrics.Format, r.Config.General.LiteServer, r.Config.Metadata.Lyrics.Extra)
}

func (r *Runner) reportLyricsError(err error) {
	if errors.Is(err, lyrics.ErrLyricsNotFound) {
		fmt.Println("  no lyrics available for this song")
		return
	}
	fmt.Println("  fetch lyrics failed:", err)
}

// writeLyricsSidecars brings the .lrc / .basic.lrc files next to base up to
// date with lrc, respecting the save-file / save-basic config. Reports whether
// anything was written.
func (r *Runner) writeLyricsSidecars(base, lrc string) bool {
	changed := false
	if r.Config.Metadata.Lyrics.SaveFile && lrc != "" {
		sidecar := base + "." + r.Config.Metadata.Lyrics.Format
		old, err := os.ReadFile(sidecar)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			fmt.Println("  read lyrics sidecar failed:", err)
		} else if string(old) != lrc {
			if err := r.writeLyrics(filepath.Dir(base), filepath.Base(sidecar), lrc); err != nil {
				fmt.Println("  write lyrics failed:", err)
			} else {
				fmt.Println("  lyrics sidecar updated")
				changed = true
			}
		}
	}
	if r.Config.Metadata.Lyrics.SaveBasic && lrc != "" {
		if basic := lyrics.StripWordTags(lrc); basic != lrc {
			basicPath := base + ".basic.lrc"
			old, err := os.ReadFile(basicPath)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				fmt.Println("  read basic lyrics failed:", err)
			} else if string(old) != basic {
				if err := r.writeLyrics(filepath.Dir(base), filepath.Base(basicPath), basic); err != nil {
					fmt.Println("  write basic lyrics failed:", err)
				} else {
					fmt.Println("  basic lyrics sidecar updated")
					changed = true
				}
			}
		}
	}
	return changed
}

// desiredFlacTags builds the Vorbis comments a fresh album download would
// carry, mirroring writeMP4Tags' album branch. Keys use ffmpeg canonical
// names so the result reads back equal through ffprobe; empty values are
// omitted like mp4tag does.
func (r *Runner) desiredFlacTags(song ampapi.SongRespData, album ampapi.AlbumRespData, lrc string) map[string]string {
	a := song.Attributes
	al := album.Attributes
	discTotal := 0
	if n := len(album.Relationships.Tracks.Data); n > 0 {
		discTotal = album.Relationships.Tracks.Data[n-1].Attributes.DiscNumber
	}
	m := map[string]string{
		"title":        a.Name,
		"artist":       a.ArtistName,
		"album":        a.AlbumName,
		"album_artist": al.ArtistName,
		"composer":     a.ComposerName,
		"genre":        firstGenre(a.GenreNames),
		"track":        fmt.Sprintf("%d/%d", a.TrackNumber, al.TrackCount),
		"date":         al.ReleaseDate,
		"copyright":    al.Copyright,
		"ISRC":         a.Isrc,
		"UPC":          al.Upc,
		"PERFORMER":    a.ArtistName,
		"RELEASETIME":  a.ReleaseDate,
		"LABEL":        al.RecordLabel,
	}
	if discTotal > 0 {
		m["disc"] = fmt.Sprintf("%d/%d", a.DiscNumber, discTotal)
	}
	if r.Config.Metadata.Tags.SortOrder {
		m["sort_name"] = a.Name
		m["sort_artist"] = a.ArtistName
		m["sort_composer"] = a.ComposerName
		m["sort_album"] = a.AlbumName
		m["sort_album_artist"] = al.ArtistName
	}
	if r.Config.Metadata.Lyrics.Embed && lrc != "" {
		m["lyrics"] = lrc
	}
	for k, v := range m {
		if strings.TrimSpace(v) == "" {
			delete(m, k)
		}
	}
	return m
}

// tagDiffs returns the desired keys whose current value differs. Keys are
// compared case-insensitively; tags the tool doesn't manage (e.g. ReplayGain)
// are never reported.
func tagDiffs(current map[string]string, desired map[string]string) []string {
	var diffs []string
	for k, want := range desired {
		if cur, ok := current[strings.ToLower(k)]; !ok || strings.TrimSpace(cur) != strings.TrimSpace(want) {
			diffs = append(diffs, k)
		}
	}
	sort.Strings(diffs)
	return diffs
}

// remuxFlac stream-copies path into a fresh FLAC with the given Vorbis
// comments overriding what is there; every other tag survives untouched.
// When coverPath is set the picture is attached as the embedded cover. The
// original mtime is preserved.
func remuxFlac(path string, meta map[string]string, coverPath, ffmpegPath string) error {
	tmp := path + ".amdl-tmp.flac"
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return err
	}
	args := []string{"-y", "-loglevel", "error"}
	if coverPath != "" {
		args = append(args, "-i", path, "-i", coverPath,
			"-map", "0:a", "-map", "1:v", "-c", "copy", "-disposition:v:0", "attached_pic",
			"-map_metadata", "0", "-map_metadata:s:a:0", "0:s:a:0")
	} else {
		args = append(args, "-i", path, "-map", "0", "-c", "copy", "-disposition:v", "attached_pic",
			"-map_metadata", "0")
	}
	keys := make([]string, 0, len(meta))
	for k := range meta {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "-metadata", k+"="+meta[k])
	}
	args = append(args, tmp)
	cmd := hideConsole(exec.Command(ffmpegPath, args...))
	if err := cmd.Run(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	// 不恢复旧 mtime:播放器(foobar 等)靠 mtime 判断是否重读标签,
	// 内容已变而 mtime 不变会让它们一直显示缓存的旧标签
	return nil
}

// probeAudioResult is the ffprobe view of one audio file: every container
// tag with lowercased keys, the first audio stream's codec, and whether an
// attached picture stream exists.
type probeAudioResult struct {
	tags   map[string]string
	codec  string
	hasPic bool
}

func probeAudio(path, ffmpegPath string) (probeAudioResult, error) {
	probePath, err := probePathFor(ffmpegPath)
	if err != nil {
		return probeAudioResult{}, err
	}
	out, err := hideConsole(exec.Command(probePath, "-v", "error", "-show_format", "-show_streams", "-of", "json", path)).Output()
	if err != nil {
		return probeAudioResult{}, err
	}
	var parsed struct {
		Streams []struct {
			CodecType   string `json:"codec_type"`
			CodecName   string `json:"codec_name"`
			Disposition struct {
				AttachedPic int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
		Format struct {
			Tags map[string]string `json:"tags"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return probeAudioResult{}, err
	}
	res := probeAudioResult{tags: make(map[string]string, len(parsed.Format.Tags))}
	for k, v := range parsed.Format.Tags {
		res.tags[strings.ToLower(k)] = v
	}
	for _, s := range parsed.Streams {
		if res.codec == "" && s.CodecType == "audio" {
			res.codec = s.CodecName
		}
		if s.CodecType == "video" && s.Disposition.AttachedPic == 1 {
			res.hasPic = true
		}
	}
	return res, nil
}

func audioTagsFromMap(tags map[string]string) audioTags {
	return audioTags{
		title:  tags["title"],
		artist: tags["artist"],
		album:  tags["album"],
		isrc:   tags["isrc"],
		lyrics: tags["lyrics"],
	}
}

// titleFromPath strips directory, extension and any leading "NN. " track
// prefix from a file path, leaving the bare song title.
func titleFromPath(path string) string {
	title := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if i := strings.Index(title, ". "); i >= 0 {
		title = title[i+2:]
	}
	return title
}

// matchableTags returns the tags used for online matching. Files left behind
// by a tag-write failure carry no tags at all, so the title/artist are
// recovered from the artist/album/NN. title layout.
func matchableTags(path string, tags map[string]string) audioTags {
	audio := audioTagsFromMap(tags)
	if audio.title != "" || audio.artist != "" {
		return audio
	}
	// 专辑名不参与还原:文件夹名可能带 [E]/音质等模板后缀,匹配过严
	audio.title = titleFromPath(path)
	audio.artist = filepath.Base(filepath.Dir(filepath.Dir(path)))
	return audio
}

// resolveSongViaSibling rescues fully untagged files: a tagged track from the
// same folder locates the album (its ISRC names the recording, its album tag
// disambiguates the release), and the title recovered from the file name is
// matched exactly against the album tracklist — the same scan fixPlaylistFile
// uses. Returns errNoMatch when no sibling can bridge the gap.
func (r *Runner) resolveSongViaSibling(path, token string) (string, error) {
	title := titleFromPath(path)
	if title == "" {
		return "", errNoMatch
	}
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", errNoMatch
	}
	self := strings.ToLower(filepath.Base(path))
	for _, e := range entries {
		if e.IsDir() || strings.EqualFold(e.Name(), self) {
			continue
		}
		switch strings.ToLower(filepath.Ext(e.Name())) {
		case ".flac", ".m4a":
		default:
			continue
		}
		sib, err := probeAudio(filepath.Join(dir, e.Name()), r.Config.Convert.FFmpegPath)
		if err != nil {
			continue
		}
		sibTags := audioTagsFromMap(sib.tags)
		if sibTags.isrc == "" {
			continue
		}
		songs, err := ampapi.SongsByISRC(r.Config.General.Storefront, sibTags.isrc, r.Config.General.Language, token)
		if err != nil || len(songs) == 0 {
			continue
		}
		songID := songs[0].ID
		for _, s := range songs {
			if sibTags.album == "" || strings.EqualFold(s.Attributes.AlbumName, sibTags.album) {
				songID = s.ID
				break
			}
		}
		manifest, err := ampapi.GetSongResp(r.Config.General.Storefront, songID, r.Config.General.Language, token)
		if err != nil || len(manifest.Data) == 0 || len(manifest.Data[0].Relationships.Albums.Data) == 0 {
			continue
		}
		albumId := manifest.Data[0].Relationships.Albums.Data[0].ID
		a := model.NewAlbum(r.Config.General.Storefront, albumId)
		if err := a.GetResp(token, r.Config.General.Language); err != nil {
			continue
		}
		for _, t := range a.Resp.Data[0].Relationships.Tracks.Data {
			if strings.EqualFold(strings.TrimSpace(t.Attributes.Name), strings.TrimSpace(title)) {
				return t.ID, nil
			}
		}
	}
	return "", errNoMatch
}

// dirHasCover reports whether dir already holds an album cover file.
func dirHasCover(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := strings.ToLower(e.Name())
		if strings.HasPrefix(name, "cover.") || name == "folder.jpg" {
			return true
		}
	}
	return false
}

// resolveSongID maps a file's tags back to an Apple Music song ID. ISRC
// identifies the recording exactly, but the same recording appears on many
// albums (singles, compilations), so among ISRC hits the album is verified
// when known — otherwise the file would be retagged to a wrong release.
// Name search is the fallback.
func (r *Runner) resolveSongID(tags audioTags, token string) (string, error) {
	if tags.isrc != "" {
		songs, err := ampapi.SongsByISRC(r.Config.General.Storefront, tags.isrc, r.Config.General.Language, token)
		if err == nil {
			var fallback string
			for _, song := range songs {
				if tags.title != "" && !strings.EqualFold(strings.TrimSpace(song.Attributes.Name), strings.TrimSpace(tags.title)) {
					continue
				}
				if tags.album != "" && song.Attributes.AlbumName != "" {
					if !strings.EqualFold(strings.TrimSpace(song.Attributes.AlbumName), strings.TrimSpace(tags.album)) {
						if fallback == "" {
							fallback = song.ID
						}
						continue
					}
				}
				return song.ID, nil
			}
			if fallback != "" {
				return fallback, nil
			}
		}
	}

	if tags.title == "" || tags.artist == "" {
		return "", errNoMatch
	}
	term := strings.TrimSpace(tags.artist + " " + tags.title)
	resp, err := ampapi.Search(r.Config.General.Storefront, term, "songs", r.Config.General.Language, token, 10, 0)
	if err != nil {
		return "", err
	}
	if resp.Results.Songs == nil {
		return "", errNoMatch
	}
	for _, song := range resp.Results.Songs.Data {
		if !strings.EqualFold(strings.TrimSpace(song.Attributes.Name), strings.TrimSpace(tags.title)) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(song.Attributes.ArtistName), strings.TrimSpace(tags.artist)) {
			continue
		}
		if tags.album != "" && song.Attributes.AlbumName != "" &&
			!strings.EqualFold(strings.TrimSpace(song.Attributes.AlbumName), strings.TrimSpace(tags.album)) {
			continue
		}
		return song.ID, nil
	}
	return "", errNoMatch
}

func readAudioTags(path, ffmpegPath string) (audioTags, error) {
	if strings.EqualFold(filepath.Ext(path), ".flac") {
		return readFlacTags(path, ffmpegPath)
	}

	mp4, err := mp4tag.Open(path)
	if err != nil {
		return audioTags{}, err
	}
	t, err := mp4.Read()
	mp4.Close()
	if err != nil {
		return audioTags{}, err
	}
	return audioTags{
		title:  t.Title,
		artist: t.Artist,
		album:  t.Album,
		isrc:   t.Custom["ISRC"],
		lyrics: t.Lyrics,
	}, nil
}

func readFlacTags(path, ffmpegPath string) (audioTags, error) {
	probe, err := probeAudio(path, ffmpegPath)
	if err != nil {
		return audioTags{}, err
	}
	return audioTagsFromMap(probe.tags), nil
}

// probePathFor locates ffprobe next to the configured ffmpeg, falling back
// to PATH when ffmpeg itself comes from PATH.
func probePathFor(ffmpegPath string) (string, error) {
	exe, err := exec.LookPath(ffmpegPath)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(exe), "ffprobe"+filepath.Ext(exe)), nil
}
