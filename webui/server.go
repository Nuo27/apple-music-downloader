package main

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/getlantern/systray"
	"golang.org/x/sys/windows"
)

//go:embed index.html
var indexHTML []byte

//go:embed tray.ico
var trayIcon []byte

type config struct {
	liteServer, mediaToken, storefront, language string
	webuiRegion                                  string
	port                                         int
	confirmExit                                  bool
}

// configState 是一次配置读取的不可变快照。保存配置时整体 Store 新快照,
// 各 handler 无锁读取,避免热更新全局结构体的数据竞态(读侧拿副本,永远完整)。
type configState struct {
	cfg config
	raw []byte
}

var state atomic.Pointer[configState]

func stNow() configState { return *state.Load() }

var (
	configPath string
	amdlDir    string
	amdlPath   string
	webCfg     string
	listener   net.Listener

	tokMu  sync.Mutex
	tokVal string
	tokAt  time.Time

	jobsMu   sync.Mutex
	jobs     = map[int]*Job{}
	jobOrder []int
	jobSeq   int
	// ponytail: 单曲任务一次可入队数百首,缓冲太小会阻塞 handler;指针缓冲内存可忽略,过万再换无界队列
	jobQueue = make(chan *Job, 10000)
)

type Job struct {
	ID       int           `json:"id"`
	Title    string        `json:"title"`
	Mode     string        `json:"mode"`
	URLs     []string      `json:"urls"`
	Status   string        `json:"status"` // queued running done error rate_limited canceled
	Track    int           `json:"track"`
	Total    int           `json:"total"`
	Pct      int           `json:"pct"`
	Error    string        `json:"error,omitempty"`
	RetryAt  int64         `json:"retryAt,omitempty"`
	Warn     int           `json:"warn,omitempty"`
	Results  []TrackResult `json:"results,omitempty"`
	Log      []string      `json:"log,omitempty"`
	LogTotal int           `json:"logTotal"`

	cmd             *exec.Cmd
	lastWasProgress bool // 进度帧原地覆盖上一条,模拟终端 \r 行为
}

// 曲目结果,随 Job 存于内存,进程关闭即清理
type TrackResult struct {
	Num    int    `json:"num"`
	Name   string `json:"name"`
	Status string `json:"status"` // ok / warn / error / pending
	Reason string `json:"reason,omitempty"`
}

// initJobObject 把本进程放进 KILL_ON_JOB_CLOSE 的 JobObject:webui 无论怎么退出
// (托盘退出/网页关闭/taskkill 强杀/崩溃),amdl/ffmpeg/wrapper 子进程树都被内核一并回收。
// BREAKAWAY_OK 允许 /api/restart 派生的新进程脱离本 Job 独立存活。
func initJobObject() {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		log.Println("JobObject 创建失败:", err)
		return
	}
	// 386/WOW64 下 x/sys 的 BASIC 结构体布局不被本机接受(web.log 里长期报
	// "参数不正确");EXTENDED 是等价超集且布局正确,经本机探针实测可用
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
	if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		log.Println("JobObject 设置失败:", err)
		return
	}
	if err := windows.AssignProcessToJobObject(h, windows.CurrentProcess()); err != nil {
		log.Println("JobObject 绑定失败:", err)
		return
	}
}

// shuttingDown 置位后 runJob 不再改写任务状态(关闭服务时任务已按未完成存盘)
var shuttingDown bool

type savedJob struct {
	ID     int      `json:"id"`
	Title  string   `json:"title"`
	Mode   string   `json:"mode"`
	URLs   []string `json:"urls"`
	Status string   `json:"status"`
}

func jobsFile() string { return filepath.Join(amdlDir, "jobs.json") }

// saveJobsLocked 把任务列表写到磁盘,启动时恢复未完成任务用;调用方需持有 jobsMu
func saveJobsLocked() {
	saved := make([]savedJob, 0, len(jobOrder))
	for _, id := range jobOrder {
		if j := jobs[id]; j != nil {
			saved = append(saved, savedJob{ID: j.ID, Title: j.Title, Mode: j.Mode, URLs: j.URLs, Status: j.Status})
		}
	}
	b, err := json.Marshal(saved)
	if err != nil {
		return
	}
	tmp := jobsFile() + ".tmp"
	if os.WriteFile(tmp, b, 0644) == nil {
		os.Rename(tmp, jobsFile())
	}
}

// restoreJobs 启动时读回未完成任务重新入队(amdl 对磁盘已有的曲目会自动跳过,
// 即歌曲级断点续传);已完成/出错/已取消的不恢复,从文件清理。
func restoreJobs() {
	b, err := os.ReadFile(jobsFile())
	if err != nil {
		return
	}
	var saved []savedJob
	if err := json.Unmarshal(b, &saved); err != nil {
		return
	}
	// worker 已在跑:恢复期间统一持锁写共享 map,落盘后解锁再入队,
	// 否则与 worker 的 saveJobsLocked 并发读写 jobs 会 fatal
	var restore []*Job
	n := 0
	jobsMu.Lock()
	for _, s := range saved {
		if s.Status != "queued" && s.Status != "running" && s.Status != "rate_limited" {
			continue
		}
		if s.ID > jobSeq {
			jobSeq = s.ID
		}
		j := &Job{ID: s.ID, Title: s.Title, Mode: s.Mode, URLs: s.URLs, Status: "queued"}
		jobs[j.ID] = j
		jobOrder = append(jobOrder, j.ID)
		restore = append(restore, j)
		n++
	}
	saveJobsLocked()
	jobsMu.Unlock()
	for _, j := range restore {
		jobQueue <- j
	}
	if n > 0 {
		log.Printf("已恢复 %d 个未完成任务", n)
	}
}

// amdl 曲目头行,如 "Track 3 of 12: songs — Song Name"(旧版无曲名后缀)
var reTrackHead = regexp.MustCompile(`^Track (\d+) of \d+: \S+(?: — (.+))?$`)

func parseTrackHeader(line string) (num int, name string, ok bool) {
	m := reTrackHead.FindStringSubmatch(line)
	if m == nil {
		return 0, "", false
	}
	num, _ = strconv.Atoi(m[1])
	return num, m[2], true
}

const (
	trkNone = iota
	trkWarn
	trkErr
)

// classifyTrackLine 判定一行 amdl 输出是否为当前曲目的失败行;
// ripTrack 所有致命路径都先打印再返回,故表中未命中的行均不影响曲目结果。
func classifyTrackLine(line string) int {
	switch {
	case line == "Unavailable",
		strings.HasPrefix(line, "Failed to dl aac-lc via lite-server: Unavailable"),
		strings.HasPrefix(line, "⚠ Failed to extract info from manifest:"),
		strings.HasPrefix(line, "⚠ Failed to fix ALAC:"),
		strings.HasPrefix(line, "⚠ Failed to write tags in media:"):
		return trkWarn
	case strings.HasPrefix(line, "Failed to dl aac-lc via lite-server:"),
		strings.HasPrefix(line, "Failed to extract quality from manifest"),
		strings.HasPrefix(line, "Failed to get album data for playlist track:"),
		strings.HasPrefix(line, "aac-lc download requires lite-server"),
		strings.HasPrefix(line, "Failed to run v4:"),
		strings.HasPrefix(line, "Defragment failed:"),
		strings.HasPrefix(line, "Error deleting file:"),
		strings.HasPrefix(line, "MV mux failed:"),
		strings.HasPrefix(line, "⚠ Failed to dl MV:"):
		return trkErr
	}
	return trkNone
}

// ---------- 小工具:在 map 切片混装的 JSON 里取值 ----------

func dig(v any, path ...any) any {
	for _, p := range path {
		switch t := p.(type) {
		case string:
			m, ok := v.(map[string]any)
			if !ok {
				return nil
			}
			v = m[t]
		case int:
			a, ok := v.([]any)
			if !ok || t < 0 || t >= len(a) {
				return nil
			}
			v = a[t]
		}
		if v == nil {
			return nil
		}
	}
	return v
}

func js(v any) string { x, _ := v.(string); return x }

// audioTraits -> 每曲音质标签,如 "Hi-Res · Atmos"、"无损"
func traitLabel(traits []any) string {
	has := func(s string) bool {
		for _, t := range traits {
			if js(t) == s {
				return true
			}
		}
		return false
	}
	label := "AAC"
	switch {
	case has("hi-res-lossless"):
		label = "Hi-Res"
	case has("lossless"):
		label = "无损"
	}
	if has("atmos") {
		label += " · Atmos"
	}
	return label
}
func jf(v any) float64 {
	x, _ := v.(float64)
	return x
}

var apiHeaders = map[string]string{
	"Origin":     "https://music.apple.com",
	"User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36",
}

// GUI 子系统下派生控制台子进程(cmd/taskkill)会闪黑窗,统一隐藏
func noWindow(c *exec.Cmd) *exec.Cmd {
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000 /* CREATE_NO_WINDOW */, HideWindow: true}
	return c
}

// 出站请求统一走带超时的 client:Apple API/CDN 挂住时 handler 不会永久阻塞
var httpClient = &http.Client{Timeout: 30 * time.Second}

func apiGet(url string, bearer, mut string) (any, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range apiHeaders {
		req.Header.Set(k, v)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if mut != "" {
		req.Header.Set("Media-User-Token", mut)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("Apple API %d: %.200s", resp.StatusCode, body)
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// ---------- Bearer token(与 amdl 相同的抓取方式) ----------

func getToken() (string, error) {
	tokMu.Lock()
	defer tokMu.Unlock()
	if tokVal != "" && time.Since(tokAt) < 20*time.Minute {
		return tokVal, nil
	}
	fetch := func(url string) (string, error) {
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("User-Agent", apiHeaders["User-Agent"])
		resp, err := httpClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b), nil
	}
	page, err := fetch("https://music.apple.com")
	if err != nil {
		return "", err
	}
	jsPath := regexp.MustCompile(`/assets/index~[^"]+\.js`).FindString(page)
	if jsPath == "" {
		return "", fmt.Errorf("index js not found")
	}
	jsBody, err := fetch("https://music.apple.com" + jsPath)
	if err != nil {
		return "", err
	}
	tok := regexp.MustCompile(`eyJ[A-Za-z0-9-_=]+\.[A-Za-z0-9-_=]+\.[A-Za-z0-9-_=]+`).FindString(jsBody)
	if tok == "" {
		return "", fmt.Errorf("token not found")
	}
	tokVal, tokAt = tok, time.Now()
	return tok, nil
}

// ---------- 分析 ----------

type Track struct {
	ID        string `json:"id"`
	AlbumID   string `json:"albumId,omitempty"`
	AlbumName string `json:"albumName,omitempty"`
	ArtistID  string `json:"artistId,omitempty"`
	Title     string `json:"title"`
	Artist    string `json:"artist"`
	TrackNo   int    `json:"trackNo"`
	DiscNo    int    `json:"discNo"`
	DurMs     int    `json:"durMs"`
	Qual      string `json:"qual,omitempty"`
	Art       string `json:"art,omitempty"`
	ISRC      string `json:"-"` // 跨地区名称匹配用
}

type AlbumBrief struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Year  string `json:"year"`
	Date  string `json:"date,omitempty"` // 发行日 YYYY-MM-DD,分区排序用
	Count int    `json:"count"`
	Art   string `json:"art"`
}

type AlbumSection struct {
	Key   string       `json:"key"` // full-albums singles live-albums compilations music-videos
	Items []AlbumBrief `json:"items"`
}

type Analysis struct {
	Type       string         `json:"type"` // song album playlist library-playlist mv station artist
	Title      string         `json:"title"`
	Artist     string         `json:"artist"`
	ArtistID   string         `json:"artistId,omitempty"`
	AlbumID    string         `json:"albumId,omitempty"`
	AlbumName  string         `json:"albumName,omitempty"`
	Art        string         `json:"art"`
	Year       string         `json:"year"`
	HiRes      bool           `json:"hiRes"`
	MaxQuality string         `json:"maxQuality"`
	Atmos      bool           `json:"atmos"`
	Storefront string         `json:"storefront"`
	URL        string         `json:"url"`
	Note       string         `json:"note,omitempty"`
	Tracks     []Track        `json:"tracks,omitempty"`
	Sections   []AlbumSection `json:"sections,omitempty"`
}

func artURL(raw string, size int) string {
	if raw == "" {
		return ""
	}
	return strings.ReplaceAll(raw, "{w}x{h}", strconv.Itoa(size)+"x"+strconv.Itoa(size))
}

// 通过 wrapper 的 m3u8 探测真实可用最高规格
func probeQuality(adamId string) (rate, bits int, atmos bool) {
	rate, bits = 44100, 16
	if adamId == "" || stNow().cfg.liteServer == "" {
		return
	}
	resp, err := httpClient.Get(stNow().cfg.liteServer + "/m3u8?adamId=" + adamId)
	if err != nil {
		return
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m3u8URL := js(dig(jsonAny(b), "data", "m3u8"))
	if m3u8URL == "" {
		return
	}
	resp2, err := httpClient.Get(m3u8URL)
	if err != nil {
		return
	}
	b2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	groups := regexp.MustCompile(`AUDIO="([^"]+)"`).FindAllStringSubmatch(string(b2), -1)
	best := 0
	for _, g := range groups {
		name := g[1]
		if strings.Contains(name, "atmos") || strings.Contains(name, "ec-3") {
			atmos = true
		}
		if m := regexp.MustCompile(`audio-alac-stereo-(\d+)-(\d+)`).FindStringSubmatch(name); m != nil {
			r, _ := strconv.Atoi(m[1])
			bi, _ := strconv.Atoi(m[2])
			if r*bi > best {
				best = r * bi
				rate, bits = r, bi
			}
		}
	}
	return
}

func jsonAny(b []byte) any {
	var v any
	json.Unmarshal(b, &v)
	return v
}

func qualityLabel(rate, bits int) string {
	kh := ""
	switch rate {
	case 44100:
		kh = "44.1"
	default:
		kh = fmt.Sprintf("%g", float64(rate)/1000)
	}
	return fmt.Sprintf("%d-bit · %s kHz", bits, kh)
}

type urlInfo struct {
	kind, id, trackParam, storefront string
}

func parseURL(raw string) urlInfo {
	u, err := urlParse(raw)
	if err != nil {
		return urlInfo{}
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	info := urlInfo{storefront: stNow().cfg.storefront}
	if len(segs) > 0 && len(segs[0]) == 2 {
		info.storefront = segs[0]
	}
	info.trackParam = u.Query().Get("i")
	switch {
	case regexp.MustCompile(`^album$`).MatchString(segsFirst(segs)):
		info.kind = "album"
		if m := regexp.MustCompile(`/(\d+)$`).FindStringSubmatch(u.Path); m != nil {
			info.id = m[1]
		}
	case strings.Contains(u.Path, "/song/"):
		info.kind = "song"
		if m := regexp.MustCompile(`/(\d+)$`).FindStringSubmatch(u.Path); m != nil {
			info.id = m[1]
		}
	case strings.Contains(u.Path, "/library/playlist/"):
		info.kind = "library-playlist"
		if m := regexp.MustCompile(`/(p\.[A-Za-z0-9_-]+)$`).FindStringSubmatch(u.Path); m != nil {
			info.id = m[1]
		}
	case strings.Contains(u.Path, "/playlist/"):
		info.kind = "playlist"
		if m := regexp.MustCompile(`/(pl\.[A-Za-z0-9_-]+)$`).FindStringSubmatch(u.Path); m != nil {
			info.id = m[1]
		}
	case strings.Contains(u.Path, "/music-video/"):
		info.kind = "mv"
		if m := regexp.MustCompile(`/(\d+)$`).FindStringSubmatch(u.Path); m != nil {
			info.id = m[1]
		}
	case strings.Contains(u.Path, "/station"):
		info.kind = "station"
	case strings.Contains(u.Path, "/artist/"):
		info.kind = "artist"
		if m := regexp.MustCompile(`/(\d+)$`).FindStringSubmatch(u.Path); m != nil {
			info.id = m[1]
		}
	}
	return info
}

// 拉取歌手页视图(如 full-albums / singles / top-songs)并翻页取完;拉取失败返回已取部分
func viewItems(api, artistID, view, tok, mut string) []any {
	var out []any
	for u := api + "/artists/" + artistID + "/view/" + view + "?limit=100"; u != ""; {
		ts, err := apiGet(u, tok, mut)
		if err != nil {
			break
		}
		out = append(out, digSlice(ts, "data")...)
		if n := js(dig(ts, "next")); n != "" {
			u = "https://amp-api.music.apple.com" + n
		} else {
			u = ""
		}
	}
	return out
}

func segsFirst(segs []string) string {
	if len(segs) > 1 {
		return segs[1]
	}
	return ""
}

func handleAnalyze(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("url")
	info := parseURL(raw)
	if info.kind == "" {
		jsonErr(w, 400, "无法识别的链接,支持: 专辑/歌曲/歌单/私有歌单/MV/电台/歌手")
		return
	}
	tok, err := getToken()
	if err != nil {
		jsonErr(w, 502, "获取 Apple token 失败: "+err.Error())
		return
	}
	api := "https://amp-api.music.apple.com/v1/catalog/" + info.storefront
	mut := stNow().cfg.mediaToken

	switch info.kind {
	case "album", "song":
		trackId := info.id
		albumId := info.id
		if info.kind == "album" && info.trackParam != "" {
			trackId = info.trackParam
			info.kind = "song"
		}
		if info.kind == "song" {
			v, err := apiGet(api+"/songs/"+trackId+"?include=albums", tok, mut)
			if err != nil {
				jsonErr(w, 502, err.Error())
				return
			}
			attrs := dig(v, "data", 0, "attributes")
			// include=albums 时专辑元数据内联在 relationship 里,歌手 ID 默认即有
			alb := dig(v, "data", 0, "relationships", "albums", "data", 0)
			albId, albName := js(dig(alb, "id")), js(dig(alb, "attributes", "name"))
			artId := js(dig(v, "data", 0, "relationships", "artists", "data", 0, "id"))
			rate, bits, atmos := probeQuality(trackId)
			writeJSON(w, Analysis{
				Type: "song", Title: js(dig(attrs, "name")), Artist: js(dig(attrs, "artistName")),
				ArtistID: artId, AlbumID: albId, AlbumName: albName,
				Art: artURL(js(dig(attrs, "artwork", "url")), 600), Storefront: info.storefront, URL: raw,
				HiRes: bits > 16, MaxQuality: qualityLabel(rate, bits), Atmos: atmos,
				Tracks: []Track{{ID: trackId, AlbumID: albId, AlbumName: albName, ArtistID: artId,
					Title:  js(dig(attrs, "name")),
					Artist: js(dig(attrs, "artistName")), DurMs: int(jf(dig(attrs, "durationInMillis")))}},
			})
			return
		}
		v, err := apiGet(api+"/albums/"+albumId+"?include=tracks&extend=extendedAssetUrls", tok, mut)
		if err != nil {
			jsonErr(w, 502, err.Error())
			return
		}
		attrs := dig(v, "data", 0, "attributes")
		albumArtist := js(dig(attrs, "artistName"))
		albumArtistId := js(dig(v, "data", 0, "relationships", "artists", "data", 0, "id"))
		albumName := js(dig(attrs, "name"))
		var tracks []Track
		for _, t := range digSlice(v, "data", 0, "relationships", "tracks", "data") {
			tracks = append(tracks, Track{
				ID: js(dig(t, "id")), AlbumID: albumId, AlbumName: albumName,
				Title:  js(dig(t, "attributes", "name")),
				Artist: js(dig(t, "attributes", "artistName")),
				// 专辑接口的内嵌曲目不带 relationships,同名曲目沿用专辑歌手 ID
				ArtistID: artistIdFor(js(dig(t, "attributes", "artistName")), albumArtist, albumArtistId),
				TrackNo:  int(jf(dig(t, "attributes", "trackNumber"))),
				DiscNo:   int(jf(dig(t, "attributes", "discNumber"))),
				DurMs:    int(jf(dig(t, "attributes", "durationInMillis"))),
				Qual:     traitLabel(digSlice(t, "attributes", "audioTraits")),
				Art:      artURL(js(dig(t, "attributes", "artwork", "url")), 64),
				ISRC:     js(dig(t, "attributes", "isrc")),
			})
		}
		rate, bits, atmos := 44100, 16, false
		if len(tracks) > 0 {
			rate, bits, atmos = probeQuality(tracks[0].ID)
		}
		out := Analysis{
			Type: "album", Title: albumName, Artist: albumArtist, ArtistID: albumArtistId, AlbumID: albumId,
			Art:   artURL(js(dig(attrs, "artwork", "url")), 600),
			Year:  yearOf(js(dig(attrs, "releaseDate"))),
			HiRes: bits > 16, MaxQuality: qualityLabel(rate, bits), Atmos: atmos,
			Storefront: info.storefront, URL: raw, Tracks: tracks,
		}
		locAlbumNames(&out, js(dig(attrs, "releaseDate"))+"|"+strconv.Itoa(int(jf(dig(attrs, "trackCount")))), tok, mut)
		writeJSON(w, out)

	case "playlist", "library-playlist":
		if info.kind == "library-playlist" && mut == "" {
			jsonErr(w, 400, "私有歌单需要先在 config.yaml 填写 media-user-token")
			return
		}
		var raw []any
		if info.kind == "playlist" {
			v, err := apiGet("https://amp-api.music.apple.com/v1/catalog/"+info.storefront+"/playlists/"+info.id+"?include=tracks&omit[resource]=autos", tok, mut)
			if err != nil {
				jsonErr(w, 502, err.Error())
				return
			}
			name := js(dig(v, "data", 0, "attributes", "name"))
			curator := js(dig(v, "data", 0, "attributes", "curatorName"))
			raw = digSlice(v, "data", 0, "relationships", "tracks", "data")
			// 曲目关系默认分页(每页100),跟进 next 拿完整歌单
			for next := js(dig(v, "data", 0, "relationships", "tracks", "next")); next != ""; next = js(dig(v, "next")) {
				v, err = apiGet("https://amp-api.music.apple.com"+next, tok, mut)
				if err != nil {
					break
				}
				raw = append(raw, digSlice(v, "data")...)
			}
			writePlaylist(w, info, name, curator, raw, tok, mut)
			return
		}
		// 私有歌单:library API + catalog 补专辑ID
		v, err := apiGet("https://amp-api.music.apple.com/v1/me/library/playlists/"+info.id+"/tracks?limit=100", tok, mut)
		if err != nil {
			jsonErr(w, 502, err.Error())
			return
		}
		raw = digSlice(v, "data")
		for js(dig(v, "next")) != "" {
			v, err = apiGet("https://amp-api.music.apple.com"+js(dig(v, "next")), tok, mut)
			if err != nil {
				break
			}
			raw = append(raw, digSlice(v, "data")...)
		}
		writePlaylist(w, info, "私人歌单", "", raw, tok, mut)

	case "mv":
		v, err := apiGet(api+"/music-videos/"+info.id, tok, mut)
		if err != nil {
			jsonErr(w, 502, err.Error())
			return
		}
		attrs := dig(v, "data", 0, "attributes")
		writeJSON(w, Analysis{Type: "mv", Title: js(dig(attrs, "name")), Artist: js(dig(attrs, "artistName")),
			Art: artURL(js(dig(attrs, "artwork", "url")), 600), Storefront: info.storefront, URL: raw,
			MaxQuality: "MV", Note: "音乐视频,规格由 amdl 参数决定"})

	case "station":
		writeJSON(w, Analysis{Type: "station", Title: "Apple Music 电台", Storefront: info.storefront,
			URL: raw, MaxQuality: "AAC 直播流", Note: "电台下载需要 media-user-token,输出为 AAC"})

	case "artist":
		v, err := apiGet(api+"/artists/"+info.id, tok, mut)
		if err != nil {
			jsonErr(w, 502, err.Error())
			return
		}
		// 分区:Apple 按发行类型分好的视图(专辑/单曲&EPs/现场/合辑/MV),每区按发行日从新到旧;
		// 名称本地化的匹配键(发行日|曲目数)在构建时顺带记录,地区间专辑 ID 不通用
		var sections []AlbumSection
		keySeen := map[string]bool{}
		keyDup := map[string]bool{}
		for _, view := range []string{"full-albums", "singles", "live-albums", "compilations", "music-videos"} {
			var items []AlbumBrief
			for _, a := range viewItems(api, info.id, view, tok, mut) {
				b := AlbumBrief{
					ID: js(dig(a, "id")), Title: js(dig(a, "attributes", "name")),
					Date:  js(dig(a, "attributes", "releaseDate")),
					Year:  yearOf(js(dig(a, "attributes", "releaseDate"))),
					Count: int(jf(dig(a, "attributes", "trackCount"))),
					Art:   artURL(js(dig(a, "attributes", "artwork", "url")), 300),
				}
				if view != "music-videos" {
					key := b.Date + "|" + strconv.Itoa(b.Count)
					if keySeen[key] {
						keyDup[key] = true
					}
					keySeen[key] = true
				}
				items = append(items, b)
			}
			sort.Slice(items, func(x, y int) bool { return items[x].Date > items[y].Date })
			if len(items) > 0 {
				sections = append(sections, AlbumSection{Key: view, Items: items})
			}
		}
		// 热门歌曲 = 歌手全部歌曲按热门度排序;attributes 自带 albumName。拉取失败不影响分区
		var tops []Track
		for _, s := range viewItems(api, info.id, "top-songs", tok, mut) {
			tops = append(tops, Track{
				ID: js(dig(s, "id")), AlbumName: js(dig(s, "attributes", "albumName")),
				ArtistID: info.id,
				Title:    js(dig(s, "attributes", "name")), Artist: js(dig(s, "attributes", "artistName")),
				DurMs: int(jf(dig(s, "attributes", "durationInMillis"))),
				Qual:  traitLabel(digSlice(s, "attributes", "audioTraits")),
				Art:   artURL(js(dig(s, "attributes", "artwork", "url")), 64),
				ISRC:  js(dig(s, "attributes", "isrc")),
			})
		}
		title := js(dig(v, "data", 0, "attributes", "name"))
		// 名称本地化:优先 名称优先地区目录(如 cn 中文歌名),按 ISRC/发行日匹配,
		// 无对应名称时回退链接地区原名;不影响曲目内容与下载地区
		if reg := stNow().cfg.webuiRegion; reg != "" && reg != info.storefront {
			regAPI := "https://amp-api.music.apple.com/v1/catalog/" + reg
			if av, err := apiGet(regAPI+"/artists/"+info.id+"?include=albums", tok, mut); err == nil {
				if n := js(dig(av, "data", 0, "attributes", "name")); n != "" {
					title = n
				}
				regAlb := map[string]string{}
				for _, a := range digSlice(av, "data", 0, "relationships", "albums", "data") {
					key := js(dig(a, "attributes", "releaseDate")) + "|" + strconv.Itoa(int(jf(dig(a, "attributes", "trackCount"))))
					regAlb[key] = js(dig(a, "attributes", "name"))
				}
				// MV 名称不做地区本地化:跨地区无稳定匹配键,回退链接地区原名
				for si := range sections {
					if sections[si].Key == "music-videos" {
						continue
					}
					for ii := range sections[si].Items {
						it := &sections[si].Items[ii]
						key := it.Date + "|" + strconv.Itoa(it.Count)
						if n, ok := regAlb[key]; ok && n != "" && !keyDup[key] {
							it.Title = n
						}
					}
				}
			}
			// 曲名:另一地区 top-songs 按 ISRC 对齐
			regNames := map[string][2]string{}
			for _, s := range viewItems(regAPI, info.id, "top-songs", tok, mut) {
				regNames[js(dig(s, "attributes", "isrc"))] = [2]string{
					js(dig(s, "attributes", "name")), js(dig(s, "attributes", "albumName"))}
			}
			for i := range tops {
				if n, ok := regNames[tops[i].ISRC]; ok && n[0] != "" {
					tops[i].Title = n[0]
					if n[1] != "" {
						tops[i].AlbumName = n[1]
					}
				}
			}
		}
		writeJSON(w, Analysis{Type: "artist", Title: title,
			Art:        artURL(js(dig(v, "data", 0, "attributes", "artwork", "url")), 1200),
			Storefront: info.storefront, URL: raw, Sections: sections, Tracks: tops})
	}
}

// 专辑页名称本地化:在 名称优先地区目录里按 发行日|曲目数 找同一张专辑
// (地区间专辑 ID 不通用),再用 ISRC 对齐曲名;无匹配回退原名
func locAlbumNames(a *Analysis, key, tok, mut string) {
	reg := stNow().cfg.webuiRegion
	if reg == "" || key == "" || a == nil || a.ArtistID == "" || a.AlbumID == "" {
		return
	}
	regAPI := "https://amp-api.music.apple.com/v1/catalog/" + reg
	av, err := apiGet(regAPI+"/artists/"+a.ArtistID+"?include=albums", tok, mut)
	if err != nil {
		return
	}
	cnId, dup := "", false
	for _, al := range digSlice(av, "data", 0, "relationships", "albums", "data") {
		k := js(dig(al, "attributes", "releaseDate")) + "|" + strconv.Itoa(int(jf(dig(al, "attributes", "trackCount"))))
		if k == key {
			if cnId != "" {
				dup = true
				break
			}
			cnId = js(dig(al, "id"))
		}
	}
	if cnId == "" || dup {
		return
	}
	cv, err := apiGet(regAPI+"/albums/"+cnId+"?include=tracks", tok, mut)
	if err != nil {
		return
	}
	if n := js(dig(cv, "data", 0, "attributes", "name")); n != "" {
		a.Title = n
	}
	if n := js(dig(cv, "data", 0, "attributes", "artistName")); n != "" {
		a.Artist = n
	}
	names := map[string]string{}
	for _, s := range digSlice(cv, "data", 0, "relationships", "tracks", "data") {
		names[js(dig(s, "attributes", "isrc"))] = js(dig(s, "attributes", "name"))
	}
	for i := range a.Tracks {
		if n, ok := names[a.Tracks[i].ISRC]; ok && n != "" {
			a.Tracks[i].Title = n
		}
	}
}

type SearchItem struct {
	Kind   string `json:"kind"` // song album playlist artist
	Title  string `json:"title"`
	Artist string `json:"artist,omitempty"`
	Art    string `json:"art,omitempty"`
	URL    string `json:"url"`
}

func handleSearch(w http.ResponseWriter, r *http.Request) {
	term := strings.TrimSpace(r.URL.Query().Get("term"))
	if term == "" {
		writeJSON(w, []SearchItem{})
		return
	}
	tok, err := getToken()
	if err != nil {
		jsonErr(w, 502, "获取 Apple token 失败: "+err.Error())
		return
	}
	// 联想下拉不传 limit 保持 12;Enter 搜索结果页传更大值
	limit := 12
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil {
		if n < 1 {
			n = 1
		} else if n > 30 {
			n = 30
		}
		limit = n
	}
	searchURL := "https://amp-api.music.apple.com/v1/catalog/" + stNow().cfg.storefront +
		"/search?term=" + url.QueryEscape(term) + "&types=songs,albums,playlists,artists&limit=" + strconv.Itoa(limit)
	if stNow().cfg.language != "" {
		searchURL += "&l=" + url.QueryEscape(stNow().cfg.language)
	}
	v, err := apiGet(searchURL, tok, stNow().cfg.mediaToken)
	if err != nil {
		jsonErr(w, 502, err.Error())
		return
	}
	var items []SearchItem
	for _, kt := range [][2]string{{"song", "songs"}, {"album", "albums"}, {"playlist", "playlists"}, {"artist", "artists"}} {
		for _, d := range digSlice(v, "results", kt[1], "data") {
			attr := dig(d, "attributes")
			u := js(dig(attr, "url"))
			if u == "" {
				continue
			}
			sub := js(dig(attr, "artistName"))
			if sub == "" {
				sub = js(dig(attr, "curatorName"))
			}
			items = append(items, SearchItem{
				Kind: kt[0], Title: js(dig(attr, "name")), Artist: sub,
				Art: artURL(js(dig(attr, "artwork", "url")), 100), URL: u,
			})
		}
	}
	if items == nil {
		items = []SearchItem{}
	}
	// 与搜索词匹配度重排:精确命中的歌手/歌名/专辑名排到最前,近似(前缀/包含)次之
	sort.SliceStable(items, func(i, j int) bool {
		return searchScore(items[i], term) > searchScore(items[j], term)
	})
	writeJSON(w, items)
}

func foldMatch(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// 比较用归一化:去首尾空白、小写、去开头冠词(The/A/An),
// 否则 "The Beatles" 无法精确匹配 "beatles"
func norm(s string) string {
	s = foldMatch(s)
	for _, a := range []string{"the ", "a ", "an "} {
		if strings.HasPrefix(s, a) && len(s) > len(a) {
			return s[len(a):]
		}
	}
	return s
}

// 精确匹配歌手名 > 歌名/专辑名精确 > 歌手名精确(歌曲/专辑条目) > 名称前缀 > 名称包含;
// 其余保持 API 原序
func searchScore(it SearchItem, term string) int {
	q := norm(term)
	name, sub := norm(it.Title), norm(it.Artist)
	switch {
	case it.Kind == "artist" && name == q:
		return 50
	case name == q:
		return 40
	case it.Kind != "artist" && sub == q:
		return 35
	case strings.HasPrefix(name, q):
		return 30
	case strings.Contains(name, q):
		return 10
	}
	return 0
}

// 歌单曲目统一走 catalog songs 批量补全(专辑/歌手 ID、专辑名);
// 歌单里的 MV 等非歌曲资源查不到,回退用原始 attributes。
func writePlaylist(w http.ResponseWriter, info urlInfo, name, curator string, rawTracks []any, tok, mut string) {
	enriched := map[string]Track{}
	var ids []string
	for _, t := range rawTracks {
		id := trackCatalogId(t)
		if id != "" {
			ids = append(ids, id)
		}
	}
	for i := 0; i < len(ids); i += 25 {
		end := min(i+25, len(ids))
		v, err := apiGet("https://amp-api.music.apple.com/v1/catalog/"+info.storefront+"/songs?ids="+strings.Join(ids[i:end], ",")+"&include=albums", tok, mut)
		if err != nil {
			continue
		}
		for _, s := range digSlice(v, "data") {
			alb := dig(s, "relationships", "albums", "data", 0)
			enriched[js(dig(s, "id"))] = Track{
				ID: js(dig(s, "id")), AlbumID: js(dig(alb, "id")), AlbumName: js(dig(alb, "attributes", "name")),
				ArtistID: js(dig(s, "relationships", "artists", "data", 0, "id")),
				Title:    js(dig(s, "attributes", "name")), Artist: js(dig(s, "attributes", "artistName")),
				DurMs: int(jf(dig(s, "attributes", "durationInMillis"))),
				Qual:  traitLabel(digSlice(s, "attributes", "audioTraits")),
				Art:   artURL(js(dig(s, "attributes", "artwork", "url")), 64),
			}
		}
	}
	var tracks []Track
	for _, t := range rawTracks {
		id := trackCatalogId(t)
		if tr, ok := enriched[id]; ok {
			tracks = append(tracks, tr)
			continue
		}
		attrs := dig(t, "attributes")
		tracks = append(tracks, Track{
			ID: id, Title: js(dig(attrs, "name")), Artist: js(dig(attrs, "artistName")),
			DurMs: int(jf(dig(attrs, "durationInMillis"))),
			Qual:  traitLabel(digSlice(attrs, "audioTraits")),
			Art:   artURL(js(dig(attrs, "artwork", "url")), 64),
		})
	}
	rate, bits := 44100, 16
	if len(tracks) > 0 && tracks[0].ID != "" {
		rate, bits, _ = probeQuality(tracks[0].ID)
	}
	title := name
	if title == "" {
		title = "歌单"
	}
	writeJSON(w, Analysis{Type: info.kind, Title: title, Artist: curator, URL: info2URL(info),
		Storefront: info.storefront, Tracks: tracks, HiRes: bits > 16, MaxQuality: qualityLabel(rate, bits),
		Art: firstArt(rawTracks)})
}

func firstArt(rawTracks []any) string {
	for _, t := range rawTracks {
		if u := artURL(js(dig(t, "attributes", "artwork", "url")), 600); u != "" {
			return u
		}
	}
	return ""
}

func info2URL(info urlInfo) string {
	if info.kind == "library-playlist" {
		return "https://music.apple.com/" + info.storefront + "/library/playlist/" + info.id
	}
	return "https://music.apple.com/" + info.storefront + "/playlist/x/" + info.id
}

func yearOf(date string) string {
	if len(date) >= 4 {
		return date[:4]
	}
	return ""
}

// 专辑接口的内嵌曲目无歌手 relationships,与专辑歌手同名时沿用专辑歌手 ID 供前端跳转
func artistIdFor(trackArtist, albumArtist, albumArtistId string) string {
	if trackArtist != "" && trackArtist == albumArtist {
		return albumArtistId
	}
	return ""
}

// 批量补全用的曲目 catalog ID:私人歌单条目的 id 是库 ID,须用 playParams.catalogId
func trackCatalogId(t any) string {
	id := js(dig(t, "attributes", "playParams", "catalogId"))
	if id == "" {
		id = js(dig(t, "id"))
	}
	return id
}

func digSlice(v any, path ...any) []any {
	a, _ := dig(v, path...).([]any)
	return a
}

// ---------- 下载任务 ----------

// liveURLLocked 判断 URL 是否已在排队/下载中;调用方需持有 jobsMu
func liveURLLocked(url string) bool {
	for _, id := range jobOrder {
		if j2 := jobs[id]; j2 != nil && (j2.Status == "queued" || j2.Status == "running") &&
			len(j2.URLs) > 0 && j2.URLs[0] == url {
			return true
		}
	}
	return false
}

// newJobLocked 建一个排队中的任务并登记;调用方需持有 jobsMu
func newJobLocked(mode, title string, urls ...string) *Job {
	jobSeq++
	j := &Job{ID: jobSeq, Title: title, Mode: mode, URLs: urls, Status: "queued"}
	jobs[j.ID] = j
	jobOrder = append(jobOrder, j.ID)
	return j
}

func handleDownload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title string   `json:"title"`
		Mode  string   `json:"mode"`
		URLs  []string `json:"urls"`
		// items: 按曲目逐个入队(部分勾选下载);urls: 一个任务跑完整组(整页/单曲/重试/更新)
		Items []struct {
			Title string `json:"title"`
			URL   string `json:"url"`
		} `json:"items"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
		(len(req.URLs) == 0 && len(req.Items) == 0) {
		jsonErr(w, 400, "参数错误")
		return
	}
	// 下载前先确认解密后端在线,避免白下载一半才报错
	if !backendOnline() {
		jsonErr(w, 503, "解密后端未在线,请点击右上角状态灯启动")
		return
	}
	jobsMu.Lock()
	var created []*Job
	skipped := 0
	if len(req.Items) > 0 {
		for _, it := range req.Items {
			if liveURLLocked(it.URL) {
				skipped++
				continue
			}
			created = append(created, newJobLocked(req.Mode, it.Title, it.URL))
		}
	} else {
		// 同一内容已在排队/下载中则拒绝重复入队
		if liveURLLocked(req.URLs[0]) {
			jobsMu.Unlock()
			jsonErr(w, 409, "该内容已在下载队列中")
			return
		}
		created = append(created, newJobLocked(req.Mode, req.Title, req.URLs...))
	}
	if len(created) == 0 {
		jobsMu.Unlock()
		jsonErr(w, 409, "所选内容已在下载队列中")
		return
	}
	saveJobsLocked()
	jobsMu.Unlock()
	for _, j := range created {
		jobQueue <- j
	}
	writeJSON(w, map[string]any{"id": created[0].ID, "skipped": skipped})
}

var (
	reErrSummary  = regexp.MustCompile(`Errors: (\d+)`)
	reWarnSummary = regexp.MustCompile(`Warnings: (\d+)`)
)

// 取消任务:排队中的直接标记,运行中的杀死 amdl 进程
// killTree 终止 amdl 及其全部子进程(ffmpeg 等):JobObject 兜底只在 webui
// 退出时生效,单任务取消若只杀主进程会遗留子进程继续解码写盘
func killTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	noWindow(exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid))).Start()
}

func handleJobCancel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonErr(w, 400, "参数错误")
		return
	}
	jobsMu.Lock()
	j := jobs[req.ID]
	if j == nil || (j.Status != "queued" && j.Status != "running") {
		jobsMu.Unlock()
		jsonErr(w, 409, "任务已结束")
		return
	}
	j.Status = "canceled"
	killTree(j.cmd)
	saveJobsLocked()
	jobsMu.Unlock()
	writeJSON(w, map[string]string{"status": "canceled"})
}

var (
	reTrack = regexp.MustCompile(`Track (\d+) of (\d+)`)
	rePct   = regexp.MustCompile(`(\d+)%`)
	reDone  = regexp.MustCompile(`Completed: (\d+)/(\d+)`)
	re500   = regexp.MustCompile(`code=500`)
)

func worker() {
	for j := range jobQueue {
		for {
			jobsMu.Lock()
			skip := j.Status == "canceled"
			jobsMu.Unlock()
			if !skip {
				runJob(j)
			}
			// 限流的任务等 RetryAt 自动重跑(单曲队列下不处理会连环失败);取消/关停则退出
			jobsMu.Lock()
			retry := j.Status == "rate_limited" && !shuttingDown
			jobsMu.Unlock()
			if !retry {
				break
			}
			waitRetry(j)
		}
	}
}

// waitRetry 睡到 RetryAt 为止,每 2 秒检查一次取消/关停
func waitRetry(j *Job) {
	for {
		jobsMu.Lock()
		stop := shuttingDown || j.Status != "rate_limited"
		due := time.Now().Unix() >= j.RetryAt
		jobsMu.Unlock()
		if stop || due {
			return
		}
		time.Sleep(2 * time.Second)
	}
}

func runJob(j *Job) {
	jobsMu.Lock()
	// worker 的取消检查与本行状态改写之间有窗口,取消可能恰好插进来,
	// 在锁内复查一次,避免被 running 覆盖
	if j.Status == "canceled" {
		jobsMu.Unlock()
		return
	}
	j.Status = "running"
	// 自动重跑同一任务前清掉上一轮的计数与结果
	j.Error, j.Warn, j.RetryAt = "", 0, 0
	j.Results, j.Track, j.Total, j.Pct = nil, 0, 0, 0
	j.Log = j.Log[:0]
	j.lastWasProgress = false
	saveJobsLocked()
	jobsMu.Unlock()

	// 启动恢复的任务可能在 wrapper 后端起来之前进入队列,等它上线再开跑
	for i := 0; i < 45 && !backendOnline(); i++ {
		time.Sleep(2 * time.Second)
	}
	if !backendOnline() {
		jobsMu.Lock()
		j.Status, j.Error = "error", "解密后端未在线"
		saveJobsLocked()
		jobsMu.Unlock()
		return
	}

	args := []string{"-c", filepath.Base(webCfg)}
	if j.Mode == "update" {
		// 曲库对比更新:URLs[0] 是音频目录,不走下载旗标
		args = append(args, "--update-library", j.URLs[0])
	} else {
		switch j.Mode {
		case "atmos":
			args = append(args, "--atmos")
		case "aac":
			args = append(args, "--aac")
		}
		args = append(args, j.URLs...)
	}
	cmd := exec.Command(amdlPath, args...)
	cmd.Dir = amdlDir
	// 无界面启动时避免每次下载闪出控制台窗口
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000 /* CREATE_NO_WINDOW */, HideWindow: true}

	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		jobsMu.Lock()
		j.Status, j.Error = "error", "启动 amdl 失败: "+err.Error()
		saveJobsLocked()
		jobsMu.Unlock()
		return
	}
	jobsMu.Lock()
	j.cmd = cmd
	// 取消也可能落在 Start 与此处之间:补杀进程树,状态由收尾逻辑处理
	canceledEarly := j.Status == "canceled"
	jobsMu.Unlock()
	if canceledEarly {
		killTree(cmd)
	}

	fails := 0
	errCount := 0
	warnCount := 0
	// 曲目结果追踪:按 "Track N of M" 头行分段,下一头行或汇总行到达时结算;
	// 无已知失败行即视为成功(aac-lc 路径无进度输出,不能依赖 Decrypting 判定)
	var cur TrackResult
	haveCur := false
	finishCur := func() {
		if !haveCur {
			return
		}
		if cur.Status == "pending" {
			cur.Status = "ok"
		}
		jobsMu.Lock()
		j.Results = append(j.Results, cur)
		jobsMu.Unlock()
		haveCur = false
	}
	// amdl 进度条用 \r 原地刷新,必须同时按 \r 和 \n 分帧
	splitProgress := func(data []byte, atEOF bool) (int, []byte, error) {
		if atEOF && len(data) == 0 {
			return 0, nil, nil
		}
		if i := bytes.IndexByte(data, '\r'); i >= 0 {
			return i + 1, data[:i], nil
		}
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			return i + 1, data[:i], nil
		}
		if atEOF {
			return len(data), data, nil
		}
		return 0, nil, nil
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	sc.Split(splitProgress)
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		for sc.Scan() {
			line := sc.Text()
			if len(line) == 0 {
				continue
			}
			if num, name, isHead := parseTrackHeader(line); isHead {
				finishCur()
				cur = TrackResult{Num: num, Name: name, Status: "pending"}
				haveCur = true
			} else if haveCur {
				switch classifyTrackLine(line) {
				case trkWarn:
					cur.Status, cur.Reason = "warn", line
				case trkErr:
					cur.Status, cur.Reason = "error", line
				}
			}
			if reDone.MatchString(line) {
				finishCur()
			}
			jobsMu.Lock()
			isProg := strings.Contains(line, "Decrypting") && strings.Contains(line, "%")
			if isProg && j.lastWasProgress && len(j.Log) > 0 {
				j.Log[len(j.Log)-1] = line
			} else {
				j.Log = append(j.Log, line)
				if len(j.Log) > 200 {
					j.Log = j.Log[len(j.Log)-200:]
				}
			}
			j.lastWasProgress = isProg
			if m := reTrack.FindStringSubmatch(line); m != nil {
				j.Track, _ = strconv.Atoi(m[1])
				j.Total, _ = strconv.Atoi(m[2])
				j.Pct = 0
			} else if ms := rePct.FindAllStringSubmatch(line, -1); len(ms) > 0 {
				j.Pct, _ = strconv.Atoi(ms[len(ms)-1][1])
			}
			if reDone.MatchString(line) {
				j.Pct = 100
			}
			if m := reErrSummary.FindStringSubmatch(line); m != nil {
				errCount, _ = strconv.Atoi(m[1])
			}
			if m := reWarnSummary.FindStringSubmatch(line); m != nil {
				warnCount, _ = strconv.Atoi(m[1])
			}
			jobsMu.Unlock()
			if re500.MatchString(line) {
				fails++
				if fails >= 4 {
					jobsMu.Lock()
					if j.Status == "running" {
						j.Status = "rate_limited"
						j.RetryAt = time.Now().Add(5 * time.Minute).Unix()
						j.Error = "Apple 密钥接口限流"
						saveJobsLocked()
					}
					jobsMu.Unlock()
					cmd.Process.Kill()
					return
				}
			}
		}
	}()
	// 等扫描协程读完管道再 Wait:Wait 会关闭读端,抢跑会丢掉末尾的
	// Completed/Warnings/Errors 汇总行,把有失败的任务误判成 done;
	// 顺带建立了 errCount/warnCount 的 happens-before
	<-scanDone
	err := cmd.Wait()
	jobsMu.Lock()
	defer jobsMu.Unlock()
	if shuttingDown || j.Status == "canceled" {
		return
	}
	if j.Status == "rate_limited" {
		return
	}
	if err != nil && j.Pct < 100 {
		j.Status, j.Error = "error", "amdl 异常退出: "+err.Error()
		saveJobsLocked()
		return
	}
	if errCount > 0 {
		j.Status = "error"
		j.Error = fmt.Sprintf("%d 首曲目失败，展开曲目列表查看详情", errCount)
		saveJobsLocked()
		return
	}
	if warnCount > 0 {
		j.Warn = warnCount
	}
	j.Status = "done"
	saveJobsLocked()
}

func handleJobs(w http.ResponseWriter, r *http.Request) {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	out := make([]Job, 0, len(jobOrder))
	for _, id := range jobOrder {
		j := jobs[id]
		cp := *j
		cp.LogTotal = len(cp.Log)
		if len(cp.Log) > 40 {
			cp.Log = cp.Log[len(cp.Log)-40:]
		}
		out = append(out, cp)
	}
	writeJSON(w, out)
}

var (
	backendMu    sync.Mutex
	backendLogMu sync.Mutex
	backendLog   []string
	backendCmd   *exec.Cmd
	backendDone  bool
)

// 无窗口拉起 wrapper 后端,输出进管道供前端实时查看
func startBackend(dir string) bool {
	exe := filepath.Join(dir, "wrapper-lite-qemu.exe")
	if _, err := os.Stat(exe); err != nil {
		return false
	}
	cmd := exec.Command(exe)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000 /* CREATE_NO_WINDOW */, HideWindow: true}
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return false
	}
	backendLogMu.Lock()
	backendLog = []string{"[webui] wrapper 后端已由本进程启动,日志捕获中..."}
	backendDone = false
	backendCmd = cmd
	backendLogMu.Unlock()
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 1024*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			backendLogMu.Lock()
			backendLog = append(backendLog, line)
			if len(backendLog) > 500 {
				backendLog = backendLog[len(backendLog)-500:]
			}
			backendLogMu.Unlock()
		}
		cmd.Wait()
		backendLogMu.Lock()
		backendDone = true
		backendLogMu.Unlock()
	}()
	return true
}

func backendStarted() bool {
	backendLogMu.Lock()
	defer backendLogMu.Unlock()
	return backendCmd != nil && !backendDone
}

func backendDirs() []string {
	return []string{
		filepath.Join(amdlDir, "..", "wrapper-lite", "win-pkg"),
		filepath.Join(amdlDir, "wrapper-lite", "win-pkg"),
	}
}

// adoptBackend 确保后端运行在本进程的管道之下。webui 重启或被强杀后遗留的
// 后端(以及手动 bat 启动的)没有日志管道,网页里抓不到日志,而且遗留的 QEMU
// 进程会不断堆积;一律杀掉重启接管。
func adoptBackend() {
	backendMu.Lock()
	defer backendMu.Unlock()
	if backendStarted() {
		return
	}
	stopWrapperProc()
	for i := 0; i < 30 && backendOnline(); i++ {
		time.Sleep(500 * time.Millisecond)
	}
	for _, dir := range backendDirs() {
		if startBackend(dir) {
			log.Printf("wrapper 后端已由本进程接管")
			return
		}
	}
	log.Printf("未找到 wrapper-lite\\win-pkg\\wrapper-lite-qemu.exe,后端未启动")
}

// 点击离线状态钮时拉起 wrapper 后端(无窗口,日志走 /api/backend/log)
func handleBackendStart(w http.ResponseWriter, r *http.Request) {
	backendMu.Lock()
	if backendStarted() {
		backendMu.Unlock()
		writeJSON(w, map[string]string{"status": "starting"})
		return
	}
	if backendOnline() {
		backendMu.Unlock()
		writeJSON(w, map[string]string{"status": "already_online"})
		return
	}
	started := false
	for _, dir := range backendDirs() {
		if startBackend(dir) {
			started = true
			break
		}
	}
	backendMu.Unlock()
	if !started {
		jsonErr(w, 500, "找不到 wrapper-lite\\win-pkg\\wrapper-lite-qemu.exe")
		return
	}
	writeJSON(w, map[string]string{"status": "started"})
}

func handleBackendLog(w http.ResponseWriter, r *http.Request) {
	backendLogMu.Lock()
	defer backendLogMu.Unlock()
	tail := backendLog
	if len(tail) > 80 {
		tail = tail[len(tail)-80:]
	}
	if tail == nil {
		tail = []string{}
	}
	writeJSON(w, map[string]any{"running": backendCmd != nil && !backendDone, "lines": tail})
}

func handleBackendStop(w http.ResponseWriter, r *http.Request) {
	noWindow(exec.Command("taskkill", "/F", "/T", "/IM", "wrapper-lite-qemu.exe")).Run()
	writeJSON(w, map[string]string{"status": "stopped"})
}

func backendOnline() bool {
	if stNow().cfg.liteServer == "" {
		return false
	}
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(stNow().cfg.liteServer + "/status")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 200
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	on := false
	regions := ""
	if stNow().cfg.liteServer != "" {
		client := http.Client{Timeout: 3 * time.Second}
		if resp, err := client.Get(stNow().cfg.liteServer + "/status"); err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				on = true
				var v any
				json.Unmarshal(b, &v)
				rs := digSlice(v, "data", "regions")
				parts := make([]string, 0, len(rs))
				for _, x := range rs {
					parts = append(parts, js(x))
				}
				regions = strings.Join(parts, ",")
			}
		}
	}
	writeJSON(w, map[string]any{"wrapperOnline": on, "regions": regions})
}

// ---------- 系统文件夹选择框 ----------

// 浏览器拿不到本机真实路径(File System Access API 只给句柄),而 amdl 需要目录路径,
// 所以由本进程调 Windows 的 IFileOpenDialog 选文件夹。纯 syscall,不依赖 cgo。

// comObj 是 COM 接口指针:首字段指向 vtable,方法函数按接口声明顺序排列。
// 序号不得超出对象自身接口的 vtable 长度
type comObj struct{ vtbl *[29]uintptr } // 29 = IFileOpenDialog 的方法总数

// call 按 vtable 序号调用 COM 方法,返回 32 位 HRESULT
func (o *comObj) call(idx int, args ...uintptr) uint32 {
	r1, _, _ := syscall.SyscallN(o.vtbl[idx], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	return uint32(r1)
}

var (
	procCoCreateInstance = windows.NewLazySystemDLL("ole32.dll").NewProc("CoCreateInstance")
	procForegroundWindow = windows.NewLazySystemDLL("user32.dll").NewProc("GetForegroundWindow")
	clsidFileOpenDialog  = windows.GUID{Data1: 0xDC1C5A9C, Data2: 0xE88A, Data3: 0x4DDE, Data4: [8]byte{0xA5, 0xA1, 0x60, 0xF8, 0x2A, 0x20, 0xAE, 0xF7}}
	iidFileOpenDialog    = windows.GUID{Data1: 0xD57C7288, Data2: 0xD4AD, Data3: 0x4768, Data4: [8]byte{0xBE, 0x02, 0x9D, 0x96, 0x95, 0x32, 0xD9, 0x60}}
)

// pickFolder 弹出系统文件夹选择框并返回所选目录;用户取消返回空串
func pickFolder(title string) (string, error) {
	// 对话框要求 STA 套间,且 COM 从初始化到释放必须固定在同一线程
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil && err != syscall.Errno(windows.S_FALSE) {
		return "", err
	}
	defer windows.CoUninitialize()

	var dlg *comObj
	hr, _, _ := procCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidFileOpenDialog)), 0,
		windows.CLSCTX_INPROC_SERVER, uintptr(unsafe.Pointer(&iidFileOpenDialog)), uintptr(unsafe.Pointer(&dlg)))
	if hr != 0 {
		return "", fmt.Errorf("CoCreateInstance: %#x", hr)
	}
	defer dlg.call(2) // Release

	var opts uint32
	dlg.call(10, uintptr(unsafe.Pointer(&opts)))                            // GetOptions
	dlg.call(9, uintptr(opts|0x20))                                         // SetOptions(FOS_PICKFOLDERS)
	dlg.call(17, uintptr(unsafe.Pointer(syscall.StringToUTF16Ptr(title)))) // SetTitle

	// 属主取当前前台窗口(即点了按钮的浏览器):对话框才会置顶,而不是压在页面后面
	owner, _, _ := procForegroundWindow.Call()
	if st := dlg.call(3, owner); st != 0 { // Show
		if st == 0x800704C7 { // HRESULT_FROM_WIN32(ERROR_CANCELLED):用户取消
			return "", nil
		}
		return "", fmt.Errorf("Show: %#x", st)
	}

	var item *comObj
	if st := dlg.call(20, uintptr(unsafe.Pointer(&item))); st != 0 { // GetResult
		return "", fmt.Errorf("GetResult: %#x", st)
	}
	defer item.call(2) // Release
	var p *uint16
	if st := item.call(5, 0x80058000, uintptr(unsafe.Pointer(&p))); st != 0 { // GetDisplayName(SIGDN_FILESYSPATH)
		return "", errors.New("所选位置不是磁盘文件夹(不能选「此电脑」或库),请选择具体目录")
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(p))
	return windows.UTF16PtrToString(p), nil
}

// 设置页「保存根目录 → 选择」;取消返回空路径
func handlePickFolder(w http.ResponseWriter, r *http.Request) {
	path, err := pickFolder("选择保存根目录")
	if err != nil {
		jsonErr(w, 500, "打开文件夹选择框失败: "+err.Error())
		return
	}
	// 统一正斜杠:config.yaml 双引号串里反斜杠是转义符,正斜杠原样存取
	writeJSON(w, map[string]string{"path": filepath.ToSlash(path)})
}

// ---------- 配置 / 资料库 / 清除 / 重启 ----------

func handleConfigGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]string{"yaml": string(stNow().raw)})
}

func writeWebConfig(raw []byte) {
	web := regexp.MustCompile(`(?m)^( *)(exit-on-error:\s*)false`).ReplaceAll(raw, []byte("${1}${2}true"))
	os.WriteFile(webCfg, web, 0644)
}

func handleJobsClear(w http.ResponseWriter, r *http.Request) {
	jobsMu.Lock()
	var keep []int
	for _, id := range jobOrder {
		if j := jobs[id]; j != nil && (j.Status == "queued" || j.Status == "running") {
			keep = append(keep, id)
		} else {
			delete(jobs, id)
		}
	}
	jobOrder = keep
	saveJobsLocked()
	jobsMu.Unlock()
	writeJSON(w, map[string]string{"status": "cleared"})
}

// ---------- 点位化配置读写(按缩进层级展开为 section.key) ----------

var reCfgLine = regexp.MustCompile(`^(\s*)([A-Za-z0-9_-]+):\s*(.*)$`)

func cfgScalar(v string) string {
	if i := strings.Index(v, " #"); i >= 0 {
		v = v[:i]
	}
	return strings.Trim(strings.TrimSpace(v), `"`)
}

func cfgMap(raw []byte) map[string]string {
	lines := strings.Split(string(raw), "\n")
	type lvl struct {
		indent int
		name   string
	}
	var stack []lvl
	out := map[string]string{}
	for _, ln := range lines {
		m := reCfgLine.FindStringSubmatch(ln)
		if m == nil {
			continue
		}
		indent, key, val := len(m[1]), m[2], strings.TrimSpace(m[3])
		for len(stack) > 0 && stack[len(stack)-1].indent >= indent {
			stack = stack[:len(stack)-1]
		}
		if val == "" || strings.HasPrefix(val, "#") {
			stack = append(stack, lvl{indent, key})
			continue
		}
		full := key
		if len(stack) > 0 {
			names := make([]string, 0, len(stack))
			for _, s := range stack {
				names = append(names, s.name)
			}
			full = strings.Join(names, ".") + "." + key
		}
		out[full] = cfgScalar(val)
	}
	return out
}

func setCfgMap(raw []byte, kv map[string]string) []byte {
	lines := strings.Split(string(raw), "\n")
	type lvl struct {
		indent int
		name   string
	}
	var stack []lvl
	for i, ln := range lines {
		m := reCfgLine.FindStringSubmatch(ln)
		if m == nil {
			continue
		}
		indent, key, val := len(m[1]), m[2], strings.TrimSpace(m[3])
		for len(stack) > 0 && stack[len(stack)-1].indent >= indent {
			stack = stack[:len(stack)-1]
		}
		if val == "" || strings.HasPrefix(val, "#") {
			stack = append(stack, lvl{indent, key})
			continue
		}
		full := key
		if len(stack) > 0 {
			names := make([]string, 0, len(stack))
			for _, s := range stack {
				names = append(names, s.name)
			}
			full = strings.Join(names, ".") + "." + key
		}
		nv, ok := kv[full]
		if !ok {
			continue
		}
		comment := ""
		if j := strings.Index(ln, " #"); j >= 0 {
			comment = ln[j:]
		}
		lines[i] = m[1] + key + ": " + nv + comment
		delete(kv, full)
	}
	return []byte(strings.Join(lines, "\n"))
}

var reCfgValue = regexp.MustCompile(`^"[^"\r\n]*"$|^(true|false|-?\d+)$`)

// dirAbs 把 paths.* 里的目录还原成实际位置:相对路径相对 amdl 所在目录
func dirAbs(dir string) string {
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(amdlDir, dir)
	}
	return dir
}

// saveRoot 是当前的保存根目录,即各保存目录的上一级
func saveRoot(raw []byte) string {
	return filepath.ToSlash(filepath.Dir(dirAbs(yamlStr(raw, "alac"))))
}

func handleConfigValuesGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"values": cfgMap(stNow().raw), "root": saveRoot(stNow().raw)})
}

func handleConfigValuesSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Values map[string]string `json:"values"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Values) == 0 {
		jsonErr(w, 400, "参数错误")
		return
	}
	for k, v := range req.Values {
		if !reCfgValue.MatchString(v) {
			jsonErr(w, 400, "非法值: "+k)
			return
		}
	}
	os.WriteFile(configPath+".bak", stNow().raw, 0644)
	out := setCfgMap(stNow().raw, req.Values)
	if len(req.Values) != 0 {
		keys := make([]string, 0)
		for k := range req.Values {
			keys = append(keys, k)
		}
		jsonErr(w, 400, "未知配置项: "+strings.Join(keys, ", "))
		return
	}
	if err := os.WriteFile(configPath, out, 0644); err != nil {
		jsonErr(w, 500, "写入失败: "+err.Error())
		return
	}
	loadConfig(out)
	writeWebConfig(out)
	writeJSON(w, map[string]string{"status": "saved"})
}

func handleRestart(w http.ResponseWriter, r *http.Request) {
	exe, _ := os.Executable()
	// 新进程必须脱离本进程的 JobObject,否则本进程退出时内核会连带杀掉它
	cmd := exec.Command(exe)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: 0x01000000 /* CREATE_BREAKAWAY_FROM_JOB */ | 0x08000000, /* CREATE_NO_WINDOW */
		HideWindow:    true,
	}
	// 先确认新进程拉起成功再应答并退出;忽略 Start 错误会让旧进程照常退出,
	// 服务彻底不可用。新进程的绑定循环会重试同一端口,前端无需换地址
	if err := cmd.Start(); err != nil {
		jsonErr(w, 500, "重启失败: "+err.Error())
		return
	}
	writeJSON(w, map[string]string{"status": "restarting"})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	listener.Close()
	os.Exit(0)
}

func stopWrapperProc() {
	noWindow(exec.Command("taskkill", "/F", "/T", "/IM", "wrapper-lite-qemu.exe")).Run()
}

// 网页关闭按钮:无任务直接退出;有未完成任务时,开启 confirm-exit 则要求前端
// 确认(force=1)后把任务按未完成存盘再退出,下次启动恢复,否则维持拒绝关闭
func handleShutdown(w http.ResponseWriter, r *http.Request) {
	jobsMu.Lock()
	var active []*Job
	for _, id := range jobOrder {
		if j := jobs[id]; j != nil && (j.Status == "queued" || j.Status == "running" || j.Status == "rate_limited") {
			active = append(active, j)
		}
	}
	jobsMu.Unlock()
	if len(active) > 0 && !stNow().cfg.confirmExit {
		jsonErr(w, 409, "有下载任务进行中,完成后可关闭")
		return
	}
	if len(active) > 0 && r.URL.Query().Get("force") != "1" {
		writeJSON(w, map[string]any{"status": "confirm", "active": len(active)})
		return
	}
	if len(active) > 0 {
		jobsMu.Lock()
		for _, j := range active {
			j.Status = "queued"
			if j.cmd != nil && j.cmd.Process != nil {
				j.cmd.Process.Kill()
			}
		}
		shuttingDown = true
		saveJobsLocked()
		jobsMu.Unlock()
	}
	writeJSON(w, map[string]string{"status": "shutting_down"})
	go func() {
		time.Sleep(400 * time.Millisecond)
		stopWrapperProc()
		listener.Close()
		os.Exit(0)
	}()
}

type LibFile struct {
	N  string  `json:"n"`
	MB float64 `json:"mb"`
}
type LibAlbum struct {
	Dir   string    `json:"dir"`
	Count int       `json:"count"`
	Size  int64     `json:"size"`
	Mod   int64     `json:"mod"`
	Files []LibFile `json:"files"`
}
type LibRoot struct {
	Name   string     `json:"name"`
	Dir    string     `json:"dir"`
	Size   int64      `json:"size"`
	Albums []LibAlbum `json:"albums"`
}

func handleLibrary(w http.ResponseWriter, r *http.Request) {
	dirs := []struct{ name, dir string }{
		{"ALAC 无损", yamlStr(stNow().raw, "alac")},
		{"Atmos 空间音频", yamlStr(stNow().raw, "atmos")},
		{"AAC", yamlStr(stNow().raw, "aac")},
		{"MV", yamlStr(stNow().raw, "mv")},
	}
	out := make([]LibRoot, 0, 4)
	for _, d := range dirs {
		if d.dir == "" {
			continue
		}
		root := dirAbs(d.dir)
		byDir := map[string]*LibAlbum{}
		filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			dirKey := filepath.Dir(rel)
			if dirKey == "." {
				return nil
			}
			info, err := e.Info()
			if err != nil {
				return nil
			}
			a := byDir[dirKey]
			if a == nil {
				a = &LibAlbum{Dir: dirKey, Mod: info.ModTime().Unix()}
				byDir[dirKey] = a
			}
			a.Count++
			a.Size += info.Size()
			if m := info.ModTime().Unix(); m > a.Mod {
				a.Mod = m
			}
			a.Files = append(a.Files, LibFile{N: e.Name(), MB: math.Round(float64(info.Size())/1048576*10) / 10})
			return nil
		})
		if len(byDir) == 0 {
			continue
		}
		lr := LibRoot{Name: d.name, Dir: d.dir}
		for _, a := range byDir {
			lr.Albums = append(lr.Albums, *a)
			lr.Size += a.Size
		}
		sort.Slice(lr.Albums, func(i, j int) bool { return lr.Albums[i].Mod > lr.Albums[j].Mod })
		out = append(out, lr)
	}
	writeJSON(w, out)
}

// ---------- HTTP 小件 ----------

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func urlParse(raw string) (*url.URL, error) {
	if !strings.HasPrefix(raw, "http") {
		raw = "https://" + raw
	}
	return url.Parse(raw)
}

// ---------- 启动 ----------

// requirePOST 只放行同源 POST:本服务监听 127.0.0.1 且无鉴权,浏览器里任何
// 网页都能对写接口盲打(fetch 发 text/plain 可绕过 CORS 预检);跨源一律拒绝。
func requirePOST(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host && o != "https://"+r.Host {
			http.Error(w, "cross-origin denied", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

func main() {
	exe, _ := os.Executable()
	dir := filepath.Dir(exe)
	// 无界面模式下日志写文件
	if lf, err := os.OpenFile(filepath.Join(dir, "web.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644); err == nil {
		log.SetOutput(lf)
	}
	// amdl.exe 与 config.yaml 在本目录或上级目录
	if _, err := os.Stat(filepath.Join(dir, "amdl.exe")); err == nil {
		amdlDir = dir
	} else if _, err := os.Stat(filepath.Join(dir, "..", "amdl.exe")); err == nil {
		amdlDir = filepath.Join(dir, "..")
	} else {
		log.Fatal("找不到 amdl.exe(应在 webui 目录或其上级)")
	}
	amdlPath = filepath.Join(amdlDir, "amdl.exe")

	configPath = filepath.Join(amdlDir, "config.yaml")
	raw, err := os.ReadFile(configPath)
	if err != nil {
		log.Fatal("读取 config.yaml 失败: ", err)
	}
	loadConfig(raw)
	webCfg = filepath.Join(amdlDir, "config.web.yaml")
	writeWebConfig(raw)

	initJobObject()
	go worker()
	restoreJobs()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})
	mux.HandleFunc("/api/status", handleStatus)
	mux.HandleFunc("/api/analyze", handleAnalyze)
	mux.HandleFunc("/api/search", handleSearch)
	mux.HandleFunc("/api/download", requirePOST(handleDownload))
	mux.HandleFunc("/api/jobs", handleJobs)
	mux.HandleFunc("/api/jobs/clear", requirePOST(handleJobsClear))
	mux.HandleFunc("/api/jobs/cancel", requirePOST(handleJobCancel))
	mux.HandleFunc("/api/backend/start", requirePOST(handleBackendStart))
	mux.HandleFunc("/api/backend/stop", requirePOST(handleBackendStop))
	mux.HandleFunc("/api/backend/log", handleBackendLog)
	mux.HandleFunc("/api/config", handleConfigGet)
	mux.HandleFunc("/api/config/values", handleConfigValuesGet)
	mux.HandleFunc("/api/config/values/save", requirePOST(handleConfigValuesSet))
	mux.HandleFunc("/api/pick-folder", requirePOST(handlePickFolder))
	mux.HandleFunc("/api/restart", requirePOST(handleRestart))
	mux.HandleFunc("/api/shutdown", requirePOST(handleShutdown))
	mux.HandleFunc("/api/library", handleLibrary)

	// 先在配置端口上重试几轮:/api/restart 的旧进程要等响应送达后才释放端口,
	// 新进程直接顺延 +1 会让前端停在旧端口上;仍被占用(如 8080 被别的程序
	// 长期占用)再顺延最多 5 个
	var ln net.Listener
	for i := 0; i < 5; i++ {
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", stNow().cfg.port)); err == nil {
			ln = l
			break
		}
		time.Sleep(400 * time.Millisecond)
	}
	for i := 1; ln == nil && i <= 5; i++ {
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", stNow().cfg.port+i)); err == nil {
			ln = l
		}
	}
	if ln == nil {
		log.Fatalf("%d-%d 端口都被占用", stNow().cfg.port, stNow().cfg.port+5)
	}
	listener = ln
	currentURL = fmt.Sprintf("http://127.0.0.1:%d", ln.Addr().(*net.TCPAddr).Port)
	log.Printf("amdl-web 已启动: %s (wrapper: %s)", currentURL, stNow().cfg.liteServer)
	noWindow(exec.Command("cmd", "/c", "start", "", currentURL)).Start()
	// 启动时接管后端:遗留/手动启动的一律重启为本进程管道下的实例
	go func() {
		time.Sleep(500 * time.Millisecond)
		adoptBackend()
	}()
	go func() {
		if err := http.Serve(ln, mux); err != nil {
			log.Printf("http: %v", err)
		}
	}()
	systray.Run(onTrayReady, onTrayExit)
}

var currentURL string

func onTrayReady() {
	systray.SetIcon(trayIcon)
	systray.SetTooltip("amdl · Apple Music")
	mOpen := systray.AddMenuItem("打开网页", "打开下载界面")
	mQuit := systray.AddMenuItem("退出", "停止服务并关闭后端")
	go func() {
		for range mOpen.ClickedCh {
			noWindow(exec.Command("cmd", "/c", "start", "", currentURL)).Start()
		}
	}()
	go func() {
		for range mQuit.ClickedCh {
			stopWrapperProc()
			systray.Quit()
		}
	}()
}

func onTrayExit() {
	// 兜底:无论从哪条路径退出 webui,都不遗留后端进程
	stopWrapperProc()
}

func loadConfig(raw []byte) {
	c := config{
		liteServer: yamlStr(raw, "lite-server"),
		mediaToken: yamlStr(raw, "media-user-token"),
		storefront: yamlStr(raw, "storefront"),
		language:   yamlStr(raw, "language"),
		port:       8080,
	}
	if c.liteServer == "" {
		c.liteServer = "http://127.0.0.1:12340"
	}
	if c.storefront == "" {
		c.storefront = "us"
	}
	if p, err := strconv.Atoi(strings.TrimSpace(cfgMap(raw)["webui.port"])); err == nil && p > 0 && p < 65536 {
		c.port = p
	}
	c.webuiRegion = strings.Trim(strings.TrimSpace(cfgMap(raw)["webui.region"]), `"`)
	c.confirmExit = cfgMap(raw)["webui.confirm-exit"] != "false"
	state.Store(&configState{cfg: c, raw: raw})
}

func yamlStr(b []byte, key string) string {
	m := regexp.MustCompile(`(?m)^\s*` + key + `:\s*"([^"]*)"`).FindSubmatch(b)
	if m == nil {
		return ""
	}
	return string(m[1])
}
