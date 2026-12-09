package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"
)

func TestAnalyzePlaylistAndQual(t *testing.T) {
	raw, err := os.ReadFile("../config.yaml")
	if err != nil {
		t.Skip("需要本地 config.yaml 才能跑真实 API 验证")
	}
	loadConfig(raw)

	analyze := func(url string) Analysis {
		t.Helper()
		rr := httptest.NewRecorder()
		handleAnalyze(rr, httptest.NewRequest("GET", "/api/analyze?url="+url, nil))
		if rr.Code != 200 {
			t.Fatalf("analyze %s: %d %s", url, rr.Code, rr.Body.String())
		}
		var a Analysis
		if err := json.Unmarshal(rr.Body.Bytes(), &a); err != nil {
			t.Fatal(err)
		}
		return a
	}

	// 公开歌单:分页后应拿到全部曲目,且带音质标签
	a := analyze("https%3A%2F%2Fmusic.apple.com%2Fau%2Fplaylist%2F%25E6%2597%25A5%25E8%25AA%259E%2Fpl.u-zPyLmV6IZP4m8P9")
	if a.Type != "playlist" {
		t.Fatalf("type = %s", a.Type)
	}
	// 歌单内容会变,只验证分页:曲目数必须远超一页(100)
	if len(a.Tracks) <= 100 {
		t.Errorf("tracks = %d, 分页未跟进?(应超过一页 100 首)", len(a.Tracks))
	}
	quals := map[string]int{}
	enriched := 0
	for _, tr := range a.Tracks {
		if tr.Qual == "" {
			t.Errorf("track %s (%s) 无音质标签", tr.ID, tr.Title)
		}
		quals[tr.Qual]++
		if tr.AlbumID != "" && tr.ArtistID != "" && tr.AlbumName != "" {
			enriched++
		}
	}
	if enriched == 0 {
		t.Errorf("歌单曲目均缺专辑/歌手补全信息")
	}
	t.Logf("playlist %d 首,音质分布 %v,补全 %d 首", len(a.Tracks), quals, enriched)

	// 私人歌单:曲目应带 albumId + 音质标签
	b := analyze("https%3A%2F%2Fmusic.apple.com%2Fau%2Flibrary%2Fplaylist%2Fp.aJe00MzcEoqQ5ok")
	if b.Type != "library-playlist" {
		t.Fatalf("type = %s", b.Type)
	}
	for _, tr := range b.Tracks {
		if tr.AlbumID == "" {
			t.Errorf("私人歌单曲目 %s 缺 albumId", tr.Title)
		}
	}
	t.Logf("私人歌单 %d 首, 首曲 qual=%q", len(b.Tracks), b.Tracks[0].Qual)

	// 专辑:音质标签
	c := analyze("https%3A%2F%2Fmusic.apple.com%2Fau%2Falbum%2Fx%2F1472726420")
	if c.Type != "album" || len(c.Tracks) == 0 {
		t.Fatalf("album analyze 异常: type=%s tracks=%d", c.Type, len(c.Tracks))
	}
	t.Logf("专辑 %d 首, 首曲 qual=%q", len(c.Tracks), c.Tracks[0].Qual)

	// 歌手:全部歌曲按热门度排序(翻页)+ 专辑列表 + 头图;
	// 本地 config.yaml 的 webui.region=cn 只覆盖显示名(ISRC/发行日匹配),
	// 数据地区仍是链接的 au,下载也走 au
	d := analyze("https%3A%2F%2Fmusic.apple.com%2Fau%2Fartist%2Fx%2F300117743")
	if d.Type != "artist" {
		t.Fatalf("type = %s", d.Type)
	}
	if d.Storefront != "au" {
		t.Errorf("storefront = %s, 名称本地化不应改变数据地区", d.Storefront)
	}
	totalItems := 0
	for _, s := range d.Sections {
		for i := 1; i < len(s.Items); i++ {
			if s.Items[i-1].Date < s.Items[i].Date {
				t.Errorf("分区 %s 未按时间从新到旧: %q 后于 %q", s.Key, s.Items[i-1].Date, s.Items[i].Date)
			}
		}
		totalItems += len(s.Items)
	}
	if totalItems == 0 {
		t.Errorf("歌手页无发行")
	}
	if len(d.Tracks) <= 100 {
		t.Errorf("热门歌曲仅 %d 首(top-songs 翻页未跟进?)", len(d.Tracks))
	}
	if d.Tracks[0].AlbumName == "" {
		t.Errorf("热门歌曲缺专辑名")
	}
	if d.Art == "" {
		t.Errorf("歌手页缺头图")
	}
	cjk := func(s string) bool {
		for _, r := range s {
			if r >= 0x4e00 && r <= 0x9fff {
				return true
			}
		}
		return false
	}
	if d.Title != "周杰伦" {
		t.Errorf("歌手名未本地化: %q", d.Title)
	}
	if !cjk(d.Tracks[0].Title) {
		t.Errorf("首曲未本地化: %q", d.Tracks[0].Title)
	}
	cnAlbs := 0
	for _, s := range d.Sections {
		for _, it := range s.Items {
			if cjk(it.Title) {
				cnAlbs++
			}
		}
	}
	if cnAlbs == 0 {
		t.Errorf("专辑名均未本地化")
	}
	for _, tr := range d.Tracks {
		if tr.ArtistID != "300117743" {
			t.Errorf("热门歌曲 %s 缺歌手 ID", tr.Title)
			break
		}
	}
	t.Logf("歌手 %q storefront=%s, 分区 %d 个/发行 %d 条(中文 %d), 歌曲 %d 首, 首曲 %q(%q)",
		d.Title, d.Storefront, len(d.Sections), totalItems, cnAlbs, len(d.Tracks), d.Tracks[0].Title, d.Tracks[0].AlbumName)

	// 专辑页名称本地化:au 专辑(七里香)标题与曲名优先中文,数据/下载地区仍 au
	e := analyze("https%3A%2F%2Fmusic.apple.com%2Fau%2Falbum%2Fx%2F1721450027")
	if e.Type != "album" {
		t.Fatalf("album type = %s", e.Type)
	}
	if e.Storefront != "au" {
		t.Errorf("专辑 storefront = %s", e.Storefront)
	}
	if e.Title != "七里香" {
		t.Errorf("专辑名未本地化: %q", e.Title)
	}
	cnTrk := 0
	for _, tr := range e.Tracks {
		if cjk(tr.Title) {
			cnTrk++
		}
	}
	if cnTrk == 0 {
		t.Errorf("专辑曲目名均未本地化")
	}
	t.Logf("专辑 %q(%q) %d 首, 中文曲名 %d", e.Title, e.Artist, len(e.Tracks), cnTrk)
}
