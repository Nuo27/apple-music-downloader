package main

import (
	"sort"
	"testing"
)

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
