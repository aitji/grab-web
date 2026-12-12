package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	errPrefix = regexp.MustCompile(`(?i)^ERROR:\s*(\[[^\]]+\]\s*[\w-]*:?\s*)?`)
	errStart  = regexp.MustCompile(`(?i)^ERROR:`)
)

func errLines(t string) []string {
	var out []string
	for _, l := range strings.Split(t, "\n") {
		if l = strings.TrimSpace(l); errStart.MatchString(l) {
			out = append(out, l)
		}
	}
	return out
}

func cleanErr(l string) string {
	return clip(errPrefix.ReplaceAllString(l, ""), 300)
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func lastError(t string) string {
	if l := errLines(t); len(l) > 0 {
		return cleanErr(l[len(l)-1])
	}
	return ""
}

type rule struct {
	re    *regexp.Regexp
	msg   string
	loose bool
}

func rules(list [][3]string) []rule {
	var out []rule
	for _, x := range list {
		out = append(out, rule{regexp.MustCompile("(?i)" + x[0]), x[1], x[2] == "loose"})
	}
	return out
}

var fatalRules = rules([][3]string{
	{`sign in to confirm|not a bot`, "youtube wants a login (bot check). put a cookies.txt in ~/cookies.txt and try again", ""},
	{`confirm your age|age-restricted|inappropriate for some users`, "age-restricted video, needs a cookies.txt from a logged-in account", ""},
	{`private video|members-only|members only|join this channel`, "this video is private or members-only", ""},
	{`not available in your country|geo.?restrict|blocked.*(country|region)`, "this video is blocked in your region", ""},
	{`premieres in|live event will begin|will begin in`, "this video hasn't started yet (premiere / scheduled live)", ""},
	{`video unavailable|not available|has been removed|terminated|no longer available|does not exist|copyright`, "this video is unavailable (removed, private or blocked)", ""},
	{`unsupported url|not a valid url|no suitable extractor`, "that link isn't supported", ""},
	{`no space left|ENOSPC|disk quota`, "storage is full, free some space", ""},
	{`permission denied|EACCES|read-only file system`, "no permission to write in the work folder", ""},
	{`ffmpeg.*(not found|not installed)|ffprobe.*not found|ENOENT.*(ffmpeg|yt-dlp)|executable file not found|no such file or directory: .(yt-dlp|ffmpeg)`, "yt-dlp / ffmpeg could not start (pkg install yt-dlp ffmpeg)", ""},
})

var softRules = rules([][3]string{
	{`requested format.*not available`, "no stream matches those options, try another quality / format", "loose"},
	{`too many requests|HTTP Error 429`, "rate limited by the site, wait a few minutes and retry", ""},
	{`HTTP Error 403|forbidden`, "the site refused the download (403), retry or add a cookies.txt", ""},
	{`network is unreachable|name or service not known|getaddrinfo|temporary failure in name resolution|no address associated`, "no internet connection", ""},
	{`unable to extract|nsig|n.?challenge|signature|please report`, "youtube changed something, update yt-dlp (pip install -U yt-dlp)", ""},
	{`did not get any data blocks|fragment|\[Errno 2\]|incompleteread|connection (reset|aborted|broken)|timed? ?out|HTTP Error 5\d\d|unable to download (video|webpage)|transporterror|ssl|eof occurred`, "the stream kept dropping pieces (flaky connection or the site throttled us)", ""},
})

type verdict struct {
	msg   string
	retry bool
	loose bool
}

func explain(t string) verdict {
	for _, r := range fatalRules {
		if r.re.MatchString(t) {
			return verdict{msg: r.msg}
		}
	}
	for _, r := range softRules {
		if r.re.MatchString(t) {
			return verdict{msg: r.msg, retry: true, loose: r.loose}
		}
	}
	last := ""
	for _, l := range strings.Split(t, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			last = l
		}
	}
	return verdict{msg: clip(last, 300), retry: true}
}

var needsLogin = regexp.MustCompile(`(?i)sign in to confirm|not a bot|confirm your age|age-restricted|inappropriate for some users|private video|members-only|members only|join this channel|login required|log in|authentication`)

var (
	cookieMu    sync.Mutex
	needCookies = map[string]bool{}
)

func hasCookies() bool { _, err := os.Stat(cfg.Cookies); return err == nil }
func needsCookies(href string) bool {
	cookieMu.Lock()
	defer cookieMu.Unlock()
	return needCookies[href]
}
func markCookies(href string) {
	cookieMu.Lock()
	needCookies[href] = true
	cookieMu.Unlock()
}

func killTree(p *os.Process, sig syscall.Signal) {
	if p == nil {
		return
	}
	if syscall.Kill(-p.Pid, sig) != nil {
		p.Signal(sig)
	}
}

func newCmd(ctx context.Context, name string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, name, args...)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { killTree(c.Process, syscall.SIGKILL); return nil }
	c.WaitDelay = 2 * time.Second
	return c
}

type Prof struct {
	name      string
	conc      int
	reuse     bool
	ffmpegHls bool
	client    string
	skip      string
	cookies   bool
}

func baseArgs(dir string, p Prof) []string {
	var a []string
	if p.cookies && hasCookies() {
		t := filepath.Join(dir, ".cookies.txt")
		if b, err := os.ReadFile(cfg.Cookies); err == nil && os.WriteFile(t, b, 0o600) == nil {
			a = append(a, "--cookies", t)
		}
	}
	client := p.client
	if client == "" {
		client = cfg.Client
	}
	yt := "youtube:player_client=" + client
	if p.skip != "" {
		yt += ";skip=" + p.skip
	}
	return append(a,
		"--extractor-args", yt,
		"--no-colors",
		"--socket-timeout", "30",
		"--retries", "10",
		"--extractor-retries", "3",
	)
}

var infoFast = []string{
	"--socket-timeout", "10",
	"--retries", "2",
	"--extractor-retries", "1",
	"--skip-download",
	"--no-write-comments",
}

type infoRes struct {
	v   map[string]any
	raw string
}

type infoErr struct {
	msg   string
	retry bool
	login bool
}

func (e *infoErr) Error() string { return e.msg }

type capWriter struct {
	buf   bytes.Buffer
	limit int
	over  bool
}

func (c *capWriter) Write(b []byte) (int, error) {
	if c.buf.Len()+len(b) > c.limit {
		c.over = true
		return 0, io.ErrShortWrite
	}
	return c.buf.Write(b)
}

func info(u *urlInfo, playlist, cookies bool, client string) (*infoRes, error) {
	dir, err := os.MkdirTemp(cfg.Work, "i-")
	if err != nil {
		return nil, &infoErr{msg: "work folder is not writable", retry: false}
	}
	defer os.RemoveAll(dir)
	args := append(baseArgs(dir, Prof{cookies: cookies, client: client, skip: "translated_subs"}), "--no-warnings", "-J")
	args = append(args, infoFast...)
	if playlist {
		args = append(args, "--flat-playlist", "--yes-playlist")
	} else {
		args = append(args, "--no-playlist")
	}
	args = append(args, "--", u.href)

	ctx, stop := context.WithTimeout(context.Background(), 25*time.Second)
	defer stop()
	cmd := newCmd(ctx, cfg.Ytdlp, args...)
	out := &capWriter{limit: 40e6}
	var errb bytes.Buffer
	cmd.Stdout = out
	cmd.Stderr = &errb
	runErr := cmd.Run()
	timedOut := ctx.Err() == context.DeadlineExceeded
	if runErr != nil {
		el := errLines(errb.String())
		for i := range el {
			el[i] = cleanErr(el[i])
		}
		joined := strings.Join(el, "\n")
		if _, ok := runErr.(*exec.Error); ok {
			joined = "ENOENT yt-dlp"
		}
		x := explain(joined)
		msg := x.msg
		if timedOut {
			msg = "timed out reading that link (slow or blocked)"
		} else if msg == "" {
			msg = "could not read that link"
		}
		return nil, &infoErr{msg: msg, retry: timedOut || x.retry, login: needsLogin.MatchString(joined)}
	}
	var raw map[string]any
	if json.Unmarshal(out.buf.Bytes(), &raw) != nil {
		return nil, &infoErr{msg: "unexpected yt-dlp output", retry: true}
	}
	v := shape(raw, u)
	res := &infoRes{v: v}
	if v["kind"] == "video" {
		f := rawFile(keyOf(u.href, playlist))
		if os.WriteFile(f, out.buf.Bytes(), 0o600) == nil {
			res.raw = f
		}
	}
	return res, nil
}

func infoRetry(u *urlInfo, playlist bool) (*infoRes, error) {
	withC := needsCookies(u.href)
	r, err := info(u, playlist, withC, "")
	if err != nil && cfg.Client != "default" && !err.(*infoErr).login {
		r, err = info(u, playlist, withC, "default")
	}
	if err == nil {
		return r, nil
	}
	e := err.(*infoErr)
	if e.login && !withC && hasCookies() {
		markCookies(u.href)
		return info(u, playlist, true, "")
	}
	if !e.retry {
		if e.login && withC {
			e.msg += " (cookies.txt was used, it may be expired)"
		}
		return nil, e
	}
	time.Sleep(300 * time.Millisecond)
	return info(u, playlist, withC, "")
}

func keyOf(href string, playlist bool) string {
	if playlist {
		return href + "|1"
	}
	return href + "|0"
}

func rawFile(key string) string {
	return filepath.Join(cfg.Work, fmt.Sprintf("raw-%x.json", sha1sum(key)[:8]))
}

type cacheEntry struct {
	t   time.Time
	v   map[string]any
	raw string
}
type flight struct {
	done chan struct{}
	v    map[string]any
	err  error
}

var (
	cm        sync.Mutex
	infoCache = map[string]*cacheEntry{}
	flights   = map[string]*flight{}
)

func dropRaw(e *cacheEntry) {
	if e != nil && e.raw != "" {
		go os.Remove(e.raw)
	}
}

func putInfo(key string, r *infoRes) {
	dropRaw(infoCache[key])
	delete(infoCache, key)
	infoCache[key] = &cacheEntry{t: time.Now(), v: r.v, raw: r.raw}
	for len(infoCache) > 30 {
		var oldK string
		var oldT time.Time
		for k, e := range infoCache {
			if oldK == "" || e.t.Before(oldT) {
				oldK, oldT = k, e.t
			}
		}
		dropRaw(infoCache[oldK])
		delete(infoCache, oldK)
	}
}

func cachedInfo(u *urlInfo, playlist bool) (map[string]any, error) {
	key := keyOf(u.href, playlist)
	cm.Lock()
	if hit := infoCache[key]; hit != nil && time.Since(hit.t) < cfg.InfoTTL {
		cm.Unlock()
		return hit.v, nil
	}
	f := flights[key]
	if f == nil {
		f = &flight{done: make(chan struct{})}
		flights[key] = f
		go func() {
			r, err := infoRetry(u, playlist)
			cm.Lock()
			if err == nil {
				putInfo(key, r)
				f.v = r.v
			}
			f.err = err
			delete(flights, key)
			cm.Unlock()
			if err == nil {
				wakeHk()
			}
			close(f.done)
		}()
	}
	cm.Unlock()
	<-f.done
	return f.v, f.err
}

type peekEntry struct {
	t time.Time
	v map[string]any
}

var (
	pm        sync.Mutex
	peekCache = map[string]*peekEntry{}
)

func peek(u *urlInfo) map[string]any {
	if u.yt == "" {
		return nil
	}
	pm.Lock()
	if h := peekCache[u.yt]; h != nil && time.Since(h.t) < time.Hour {
		pm.Unlock()
		return h.v
	}
	pm.Unlock()
	var v map[string]any
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	req, _ := http.NewRequestWithContext(ctx, "GET",
		"https://www.youtube.com/oembed?format=json&url="+url.QueryEscape("https://www.youtube.com/watch?v="+u.yt), nil)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == 200 {
			var j map[string]any
			if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&j) == nil {
				v = map[string]any{
					"title":     nilIfEmpty(str(j, "title")),
					"uploader":  nilIfEmpty(str(j, "author_name")),
					"thumbnail": "https://i.ytimg.com/vi/" + u.yt + "/mqdefault.jpg",
				}
			}
		}
	}
	pm.Lock()
	peekCache[u.yt] = &peekEntry{time.Now(), v}
	if len(peekCache) > 200 {
		for k := range peekCache {
			delete(peekCache, k)
			break
		}
	}
	pm.Unlock()
	return v
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}
func fnum(m map[string]any, k string) float64 {
	f, _ := m[k].(float64)
	return f
}
func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
func nilIfZero(f float64) any {
	if f == 0 {
		return nil
	}
	return f
}
func asMap(x any) map[string]any { m, _ := x.(map[string]any); return m }

func thumbOf(e map[string]any) any {
	if e == nil {
		return nil
	}
	if t := str(e, "thumbnail"); t != "" {
		return t
	}
	if ts, _ := e["thumbnails"].([]any); len(ts) > 0 {
		if t := str(asMap(ts[len(ts)-1]), "url"); t != "" {
			return t
		}
	}
	return nil
}

func codecOf(c string) string {
	if c == "" || c == "none" {
		return ""
	}
	return strings.SplitN(c, ".", 2)[0]
}

func firstStr(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if s := str(m, k); s != "" {
			return s
		}
	}
	return nil
}

const hlsAverage = 0.65
func shape(j map[string]any, u *urlInfo) map[string]any {
	base := map[string]any{"hasList": u.hasList, "listOnly": u.listOnly}
	set := func(kv map[string]any) map[string]any {
		for k, v := range base {
			kv[k] = v
		}
		return kv
	}
	if str(j, "_type") == "playlist" {
		var entries []map[string]any
		raw, _ := j["entries"].([]any)
		for _, e := range raw {
			if m := asMap(e); m != nil {
				entries = append(entries, m)
			}
		}
		var first map[string]any
		if len(entries) > 0 {
			first = entries[0]
		}
		return set(map[string]any{
			"kind": "playlist", "title": nilIfEmpty(str(j, "title")),
			"uploader": firstStr(j, "uploader", "channel"), "count": len(entries),
			"max": cfg.MaxPlaylist, "thumbnail": thumbOf(first),
		})
	}
	dur := fnum(j, "duration")
	type fmtT struct {
		h, r, s, b float64
		v, a, l    string
		x, hls     bool
	}
	var all []fmtT
	fl, _ := j["formats"].([]any)
	for _, x := range fl {
		f := asMap(x)
		if f == nil || str(f, "ext") == "mhtml" {
			continue
		}
		s := fnum(f, "filesize")
		exact := s > 0
		hls := strings.HasPrefix(str(f, "protocol"), "m3u8")
		if s == 0 && !hls {
			s = fnum(f, "filesize_approx")
		}
		if s == 0 && fnum(f, "tbr") > 0 && dur > 0 {
			s = fnum(f, "tbr") * 125 * dur
			if hls {
				s *= hlsAverage
			}
			s = math.Round(s)
		}
		b := fnum(f, "tbr")
		if b == 0 {
			b = fnum(f, "vbr")
		}
		if b == 0 {
			b = fnum(f, "abr")
		}
		lang := strings.ToLower(regexp.MustCompile(`[-_]`).Split(str(f, "language"), 2)[0])
		all = append(all, fmtT{fnum(f, "height"), fnum(f, "fps"), s, b,
			codecOf(str(f, "vcodec")), codecOf(str(f, "acodec")), lang, exact, hls})
	}
	seen := map[float64]bool{}
	heights := []float64{}
	for _, f := range all {
		if f.v != "" && f.h != 0 && !seen[f.h] {
			seen[f.h] = true
			heights = append(heights, f.h)
		}
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(heights)))
	kind := func(f fmtT) string {
		if f.v != "" {
			return fmt.Sprint(f.h, f.r, f.v, f.a != "")
		}
		return "a" + f.a + f.l
	}
	direct := map[string]bool{}
	for _, f := range all {
		if !f.hls {
			direct[kind(f)] = true
		}
	}
	vf := []map[string]any{}
	af := []map[string]any{}
	mf := []map[string]any{}
	langSeen := map[string]bool{}
	langs := []string{}
	for _, f := range all {
		if f.hls && direct[kind(f)] {
			continue
		}
		if f.v != "" && f.h != 0 {
			m := map[string]any{"h": f.h, "r": f.r, "c": f.v, "s": f.s, "b": f.b, "x": f.x}
			if f.a == "" {
				vf = append(vf, m)
			} else {
				mf = append(mf, m)
			}
		}
		if f.a != "" && f.v == "" {
			af = append(af, map[string]any{"c": f.a, "s": f.s, "b": f.b, "l": f.l, "x": f.x})
			if f.l != "" && !langSeen[f.l] {
				langSeen[f.l] = true
				langs = append(langs, f.l)
			}
		}
	}
	if len(langs) <= 1 {
		langs = []string{}
	}
	live, _ := j["is_live"].(bool)
	return set(map[string]any{
		"kind": "video", "id": nilIfEmpty(str(j, "id")), "date": nilIfEmpty(str(j, "upload_date")),
		"title": nilIfEmpty(str(j, "title")), "uploader": firstStr(j, "uploader", "channel"),
		"duration": nilIfZero(dur), "thumbnail": nilIfEmpty(str(j, "thumbnail")),
		"heights": heights, "vf": vf, "af": af, "mf": mf, "langs": langs, "live": live,
	})
}
