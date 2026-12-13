package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// 设置页选了保存根目录后 paths.* 是正斜杠绝对路径:根目录回显与已下载列表都要按绝对路径处理
func TestSaveRootAbsolute(t *testing.T) {
	raw := []byte("paths:\n  alac: \"AM-Lossless\" # 无损\n  atmos: \"AM-Atmos\"\n")
	root := filepath.ToSlash(t.TempDir())
	oldDir := amdlDir
	amdlDir = t.TempDir() // 未选根目录时相对路径落在 amdl 目录下
	defer func() { amdlDir = oldDir }()

	if got := saveRoot(raw); got != filepath.ToSlash(amdlDir) {
		t.Errorf("未选根目录 saveRoot = %q; want %q", got, amdlDir)
	}
	abs := setCfgMap(raw, map[string]string{
		"paths.alac":  `"` + root + `/AM-Lossless"`,
		"paths.atmos": `"` + root + `/AM-Atmos"`,
	})
	if got := saveRoot(abs); got != root {
		t.Errorf("已选根目录 saveRoot = %q; want %q", got, root)
	}

	album := filepath.Join(root, "AM-Lossless", "歌手", "专辑")
	if err := os.MkdirAll(album, 0755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(album, "01. 歌.flac"), []byte("x"), 0644)
	state.Store(&configState{raw: abs})
	rec := httptest.NewRecorder()
	handleLibrary(rec, nil)
	var libs []LibRoot
	if err := json.Unmarshal(rec.Body.Bytes(), &libs); err != nil {
		t.Fatalf("已下载列表解析失败: %v\n%s", err, rec.Body.String())
	}
	if len(libs) != 1 || len(libs[0].Albums) != 1 || libs[0].Albums[0].Dir != filepath.Join("歌手", "专辑") ||
		len(libs[0].Albums[0].Files) != 1 {
		t.Errorf("已下载列表 = %s; want 1 个根目录含 1 张专辑 1 个文件", rec.Body.String())
	}
	if !strings.Contains(string(abs), `alac: "`+root+`/AM-Lossless" # 无损`) {
		t.Errorf("改写绝对路径后注释应保留:\n%s", abs)
	}
}

func TestSearchScore(t *testing.T) {
	cases := []struct {
		item SearchItem
		term string
		want int
	}{
		{SearchItem{Kind: "artist", Title: "Radiohead"}, "radiohead", 50},  // 精确歌手 → 最前
		{SearchItem{Kind: "artist", Title: "Radiohead"}, "Radiohead ", 50}, // 忽略大小写与首尾空白
		{SearchItem{Kind: "artist", Title: "The Beatles"}, "beatles", 50},  // 去冠词后精确匹配
		{SearchItem{Kind: "artist", Title: "The Beatles"}, "the beatles", 50},
		{SearchItem{Kind: "song", Title: "Creep", Artist: "Radiohead"}, "creep", 40},
		{SearchItem{Kind: "album", Title: "OK Computer", Artist: "Radiohead"}, "ok computer", 40},
		{SearchItem{Kind: "song", Title: "Creep", Artist: "Radiohead"}, "radiohead", 35},
		{SearchItem{Kind: "album", Title: "OK Computer OK"}, "ok", 30}, // 前缀
		{SearchItem{Kind: "album", Title: "OK Computer", Artist: "Radiohead"}, "computer", 10},
		{SearchItem{Kind: "playlist", Title: "Now Playing: Radiohead"}, "radiohead", 10},
		{SearchItem{Kind: "artist", Title: "Radiohead"}, "beatles", 0},
	}
	for _, c := range cases {
		if got := searchScore(c.item, c.term); got != c.want {
			t.Errorf("searchScore(%s/%q, %q) = %d; want %d",
				c.item.Kind, c.item.Title, c.term, got, c.want)
		}
	}
	// 精确命中的歌手最前,该歌手的歌曲其次(压过前缀命中的歌单);同分保持原相对顺序
	items := []SearchItem{
		{Kind: "song", Title: "Creep", Artist: "Radiohead"},
		{Kind: "playlist", Title: "Radiohead Essentials"},
		{Kind: "artist", Title: "Radiohead"},
		{Kind: "song", Title: "Let Down", Artist: "Radiohead"},
	}
	sort.SliceStable(items, func(i, j int) bool { return searchScore(items[i], "radiohead") > searchScore(items[j], "radiohead") })
	order := []string{items[0].Kind, items[1].Kind, items[2].Kind, items[3].Kind}
	want := []string{"artist", "song", "song", "playlist"}
	for i := range want {
		if order[i] != want[i] {
			t.Errorf("重排后顺序 = %v; want %v", order, want)
		}
	}
}

func TestParseTrackHeader(t *testing.T) {
	cases := []struct {
		line   string
		num    int
		name   string
		isHead bool
	}{
		{"Track 3 of 12: songs — Yesterday", 3, "Yesterday", true},
		{"Track 3 of 12: songs", 3, "", true}, // 旧版 amdl 无曲名
		{"Track 12 of 34: music-videos — Mono", 12, "Mono", true},
		{"Track 5 of 34:", 0, "", false}, // Debug 枚举行
		{"Queue 1 of 1: Playlist", 0, "", false},
		{"Decrypting... 42%", 0, "", false},
		{"01 - Some Song", 0, "", false},
	}
	for _, c := range cases {
		num, name, ok := parseTrackHeader(c.line)
		if ok != c.isHead || num != c.num || name != c.name {
			t.Errorf("parseTrackHeader(%q) = %d,%q,%v; want %d,%q,%v",
				c.line, num, name, ok, c.num, c.name, c.isHead)
		}
	}
}

func TestClassifyTrackLine(t *testing.T) {
	cases := []struct {
		line string
		want int
	}{
		{"Unavailable", trkWarn},
		{"Failed to dl aac-lc via lite-server: Unavailable", trkWarn},
		{"⚠ Failed to extract info from manifest: bad manifest", trkWarn},
		{"⚠ Failed to fix ALAC: x", trkWarn},
		{"⚠ Failed to write tags in media: x", trkWarn},
		{"Unavailable, trying to dl aac-lc", trkNone},
		{"Failed to dl aac-lc via lite-server: timeout", trkErr},
		{"Failed to extract quality from manifest.\nbad manifest", trkErr},
		{"Failed to get album data for playlist track: x", trkErr},
		{"aac-lc download requires lite-server, but it is not configured", trkErr},
		{"Failed to run v4: decrypt error", trkErr},
		{"Defragment failed: eof", trkErr},
		{"Error deleting file: cover.jpg", trkErr},
		{"MV mux failed: x", trkErr},
		{"⚠ Failed to dl MV: music video response contains no data", trkErr},
		{"Track already exists locally.", trkNone},
		{"Converted track already exists locally.", trkNone},
		{"MV already exists locally.", trkNone},
		{"No lyrics available for this song", trkNone},
		{"Failed to write cover.", trkNone},
		{"Conversion failed: x", trkNone},
	}
	for _, c := range cases {
		if got := classifyTrackLine(c.line); got != c.want {
			t.Errorf("classifyTrackLine(%q) = %d; want %d", c.line, got, c.want)
		}
	}
}

func TestNewJobAndLiveURL(t *testing.T) {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	jobs, jobOrder, jobSeq = map[int]*Job{}, nil, 0

	j1 := newJobLocked("alac", "歌 A", "u1")
	if j1.Status != "queued" || len(jobs) != 1 || len(jobOrder) != 1 {
		t.Fatalf("newJobLocked 登记失败: %+v jobs=%d order=%d", j1, len(jobs), len(jobOrder))
	}
	if !liveURLLocked("u1") {
		t.Error("排队中任务的 URL 应视为已存在")
	}
	if liveURLLocked("u2") {
		t.Error("未入队 URL 不应视为已存在")
	}

	j1.Status = "done" // 结束的任务不再占位
	if liveURLLocked("u1") {
		t.Error("已结束任务的 URL 不应视为已存在")
	}

	j2 := newJobLocked("alac", "歌 B", "u2")
	if j2.ID == j1.ID || len(jobOrder) != 2 {
		t.Fatalf("新任务 ID/顺序错误: j1=%d j2=%d order=%v", j1.ID, j2.ID, jobOrder)
	}
}
