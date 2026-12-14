package main

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed public
var embedded embed.FS

type Config struct {
	Port        string
	Host        string
	Work        string
	Ytdlp       string
	Cookies     string
	Client      string
	Token       string
	PublicDir   string
	AnySite     bool
	AnyIP       bool
	Concurrent  int
	MaxLive     int
	MaxPlaylist int
	Fragments   int
	MaxSSE      int
	TTL         time.Duration
	Grace       time.Duration
	JobTimeout  time.Duration
	InfoTTL     time.Duration
	SleepAfter  time.Duration
	SSEIdle     time.Duration
}

var cfg Config

func envStr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func envInt(k string, d int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil && n != 0 {
		return n
	}
	return d
}

func envFlag(k string) bool {
	v, ok := os.LookupEnv(k)
	return !ok || v == "1"
}

func loadConfig() {
	home, _ := os.UserHomeDir()
	cfg = Config{
		Port:        envStr("PORT", "8787"),
		Host:        envStr("HOST", "0.0.0.0"),
		Work:        envStr("WORK_DIR", filepath.Join(os.TempDir(), "grabpy")),
		Ytdlp:       envStr("YTDLP", "yt-dlp"),
		Cookies:     envStr("COOKIES_FILE", filepath.Join(home, "cookies.txt")),
		Client:      envStr("PLAYER_CLIENT", "web_embedded"),
		Token:       os.Getenv("TOKEN"),
		PublicDir:   os.Getenv("PUBLIC_DIR"),
		AnySite:     envFlag("ANY_SITE"),
		AnyIP:       envFlag("ALLOW_ANY_IP"),
		Concurrent:  envInt("MAX_CONCURRENT", 2),
		MaxLive:     envInt("MAX_JOBS", 25),
		MaxPlaylist: envInt("MAX_PLAYLIST", 50),
		Fragments:   max(1, envInt("FRAGMENTS", 4)),
		MaxSSE:      envInt("MAX_SSE", 20),
		TTL:         time.Duration(envInt("TTL_MIN", 15)) * time.Minute,
		Grace:       time.Duration(envInt("GRACE_SEC", 90)) * time.Second,
		JobTimeout:  time.Duration(envInt("JOB_TIMEOUT_MIN", 90)) * time.Minute,
		InfoTTL:     time.Duration(envInt("INFO_TTL_MIN", 10)) * time.Minute,
		SleepAfter:  time.Duration(envInt("SLEEP_MIN", 30)) * time.Minute,
		SSEIdle:     time.Duration(envInt("SSE_IDLE_MIN", 10)) * time.Minute,
	}
}

func say(a ...any)  { fmt.Println(append([]any{" "}, a...)...) }
func warn(a ...any) { fmt.Println(append([]any{"  [!]"}, a...)...) }

func has(cmd string, args ...string) string {
	out, err := exec.Command(cmd, args...).CombinedOutput()
	if err != nil && len(out) == 0 {
		return ""
	}
	if _, ok := err.(*exec.Error); ok {
		return ""
	}
	return strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
}

var (
	ytdlpV  string
	ffmpegV string
	hasZip  bool
)

var mimes = map[string]string{
	".html": "text/html; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".svg":  "image/svg+xml",
	".json": "application/json",
	".mp4":  "video/mp4",
	".mkv":  "video/x-matroska",
	".webm": "video/webm",
	".m4a":  "audio/mp4",
	".mp3":  "audio/mpeg",
	".opus": "audio/ogg",
	".aac":  "audio/aac",
	".ogg":  "audio/ogg",
	".flac": "audio/flac",
	".wav":  "audio/wav",
	".zip":  "application/zip",
}

func send(w http.ResponseWriter, code int, body, ctype string) {
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	io.WriteString(w, body)
}
func text(w http.ResponseWriter, code int, body string) {
	send(w, code, body, "text/plain; charset=utf-8")
}
func jsonOut(w http.ResponseWriter, code int, v any) {
	b, _ := json.Marshal(v)
	send(w, code, string(b), "application/json")
}
func errOut(w http.ResponseWriter, code int, msg string) {
	jsonOut(w, code, map[string]any{"error": msg})
}

func readBody(r *http.Request) (map[string]any, error) {
	b, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 16*1024))
	if err != nil {
		return nil, fmt.Errorf("body too large")
	}
	m := map[string]any{}
	if len(strings.TrimSpace(string(b))) == 0 {
		return m, nil
	}
	if json.Unmarshal(b, &m) != nil {
		return nil, fmt.Errorf("bad json")
	}
	return m, nil
}

func safeEq(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func privateIP(raw string) bool {
	s := strings.ToLower(raw)
	s = strings.TrimPrefix(s, "::ffff:")
	if i := strings.Index(s, "%"); i >= 0 {
		s = s[:i]
	}
	ip := net.ParseIP(s)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		return v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127
	}
	return false
}

var (
	ytHost   = regexp.MustCompile(`(?i)(^|\.)(youtube\.com|youtu\.be|youtube-nocookie\.com)$`)
	youtuBe  = regexp.MustCompile(`(?i)(^|\.)youtu\.be$`)
	schemeRe = regexp.MustCompile(`(?i)^[a-z]+://`)
	shortRe  = regexp.MustCompile(`^/(?:shorts|live|embed|v)/([\w-]{11})`)
	pathVid  = regexp.MustCompile(`^/(shorts|live|embed)/`)
	idRe     = regexp.MustCompile(`^[\w-]{11}$`)
)

type urlInfo struct {
	href     string
	hasList  bool
	listOnly bool
	yt       string
}

func parseURL(raw any) *urlInfo {
	s, _ := raw.(string)
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 2000 {
		return nil
	}
	if !schemeRe.MatchString(s) {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil
	}
	host := u.Hostname()
	if !cfg.AnySite && !ytHost.MatchString(host) {
		return nil
	}
	q := u.Query()
	hasList := q.Has("list")
	hasVideo := q.Has("v") || (youtuBe.MatchString(host) && len(u.Path) > 1) || pathVid.MatchString(u.Path)
	yt := ""
	if ytHost.MatchString(host) {
		yt = q.Get("v")
		if yt == "" && youtuBe.MatchString(host) {
			yt = strings.SplitN(strings.TrimPrefix(u.Path, "/"), "/", 2)[0]
		}
		if yt == "" {
			if m := shortRe.FindStringSubmatch(u.Path); m != nil {
				yt = m[1]
			}
		}
		if yt != "" && !idRe.MatchString(yt) {
			yt = ""
		}
	}
	return &urlInfo{href: u.String(), hasList: hasList, listOnly: hasList && !hasVideo, yt: yt}
}

var idsRe = regexp.MustCompile(`^[0-9a-f]{24}$`)
func parseIDs(r *http.Request) []string {
	var out []string
	for _, x := range strings.Split(r.URL.Query().Get("ids"), ",") {
		if idsRe.MatchString(x) && len(out) < 40 {
			out = append(out, x)
		}
	}
	return out
}

var (
	dlRe  = regexp.MustCompile(`^/dl/([0-9a-f]{24})/(\d+|all\.zip)$`)
	jobRe = regexp.MustCompile(`^/api/jobs/([0-9a-f]{24})$`)
)

func route(w http.ResponseWriter, r *http.Request) {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if !cfg.AnyIP && !privateIP(ip) {
		text(w, 403, "LAN / tailscale only")
		return
	}
	p := r.URL.Path
	touchActivity()

	if cfg.Token != "" {
		q := r.URL.Query()
		if tk := q.Get("token"); tk != "" && safeEq(tk, cfg.Token) {
			q.Del("token")
			loc := p
			if enc := q.Encode(); enc != "" {
				loc += "?" + enc
			}
			w.Header().Set("Set-Cookie", "gt="+url.QueryEscape(cfg.Token)+"; Path=/; HttpOnly; SameSite=Lax; Max-Age=31536000")
			w.Header().Set("Location", loc)
			w.WriteHeader(302)
			return
		}
		given := ""
		if c, err := r.Cookie("gt"); err == nil {
			given, _ = url.QueryUnescape(c.Value)
		}
		if given == "" || !safeEq(given, cfg.Token) {
			text(w, 401, "locked. open the page once with ?token=YOUR_TOKEN")
			return
		}
	}

	get := r.Method == http.MethodGet || r.Method == http.MethodHead
	if !get {
		if o := r.Header.Get("Origin"); o != "" {
			ou, err := url.Parse(o)
			if err != nil || ou.Host != r.Host {
				errOut(w, 403, "bad origin")
				return
			}
		}
	}

	switch {
	case p == "/api/config" && r.Method == "GET":
		_, cerr := os.Stat(cfg.Cookies)
		jsonOut(w, 200, map[string]any{
			"ytdlp": ytdlpV, "ffmpeg": ffmpegV != "", "zip": hasZip, "anySite": cfg.AnySite,
			"maxPlaylist": cfg.MaxPlaylist, "ttlMin": int(cfg.TTL.Minutes() + .5),
			"graceSec": int(cfg.Grace.Seconds() + .5), "cookies": cerr == nil,
		})
		return

	case p == "/api/quick" && r.Method == "POST":
		quickMP4(w, r)
		return

	case p == "/api/info" && r.Method == "POST":
		b, err := readBody(r)
		if err != nil {
			errOut(w, 400, err.Error())
			return
		}
		u := parseURL(b["url"])
		if u == nil {
			if cfg.AnySite {
				errOut(w, 400, "that doesn't look like a valid link")
			} else {
				errOut(w, 400, "only youtube links are allowed (set ANY_SITE=1 to lift this)")
			}
			return
		}
		v, err := cachedInfo(u, truthy(b["playlist"]) || u.listOnly)
		if err != nil {
			errOut(w, 502, err.Error())
			return
		}
		jsonOut(w, 200, v)
		return

	case p == "/api/peek" && r.Method == "POST":
		b, err := readBody(r)
		if err != nil {
			errOut(w, 400, err.Error())
			return
		}
		u := parseURL(b["url"])
		if u == nil {
			errOut(w, 400, "invalid link")
			return
		}
		if v := peek(u); v != nil {
			jsonOut(w, 200, v)
		} else {
			jsonOut(w, 200, map[string]any{})
		}
		return

	case p == "/api/events" && r.Method == "GET":
		sseServe(w, r, parseIDs(r))
		return

	case p == "/api/jobs" && r.Method == "POST":
		b, err := readBody(r)
		if err != nil {
			errOut(w, 400, err.Error())
			return
		}
		u := parseURL(b["url"])
		if u == nil {
			errOut(w, 400, "invalid link")
			return
		}
		id, ok := createJob(u, parseOpts(b))
		if !ok {
			errOut(w, 429, "server is full, try again in a bit")
			return
		}
		jsonOut(w, 200, map[string]any{"id": id})
		return

	case p == "/api/status" && r.Method == "GET":
		out := map[string]any{}
		mu.Lock()
		for _, id := range parseIDs(r) {
			if j := jobs[id]; j != nil {
				out[id] = view(j)
			} else {
				out[id] = nil
			}
		}
		mu.Unlock()
		jsonOut(w, 200, out)
		return
	}

	if m := jobRe.FindStringSubmatch(p); m != nil && r.Method == "DELETE" {
		mu.Lock()
		if j := jobs[m[1]]; j != nil && j.status != "gone" && j.status != "expired" {
			cancel(j)
		}
		mu.Unlock()
		jsonOut(w, 200, map[string]any{"ok": true})
		return
	}

	if m := dlRe.FindStringSubmatch(p); m != nil && get {
		serveDownload(w, r, m[1], m[2])
		return
	}

	if get {
		serveStatic(w, r, p)
		return
	}
	text(w, 404, "not found")
}

func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	}
	return false
}

func publicFS() fs.FS {
	if cfg.PublicDir != "" {
		return os.DirFS(cfg.PublicDir)
	}
	sub, _ := fs.Sub(embedded, "public")
	return sub
}

func serveStatic(w http.ResponseWriter, r *http.Request, p string) {
	rel := strings.TrimPrefix(path.Clean("/"+p), "/")
	if rel == "" {
		rel = "index.html"
	}
	f, err := publicFS().Open(rel)
	if err != nil {
		text(w, 404, "not found")
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.IsDir() {
		text(w, 404, "not found")
		return
	}
	ct := mimes[strings.ToLower(path.Ext(rel))]
	if ct == "" {
		ct = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(200)
	if r.Method != http.MethodHead {
		io.Copy(w, f)
	}
}

func dispo(name string) string {
	var ascii strings.Builder
	for _, b := range []byte(name) {
		if b < 0x20 || b > 0x7e || b == '"' || b == '\\' {
			ascii.WriteByte('_')
		} else {
			ascii.WriteByte(b)
		}
	}
	var enc strings.Builder
	for _, b := range []byte(name) {
		if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.IndexByte("-_.!~", b) >= 0 {
			enc.WriteByte(b)
		} else {
			fmt.Fprintf(&enc, "%%%02X", b)
		}
	}
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, ascii.String(), enc.String())
}

type countWriter struct {
	http.ResponseWriter
	n int64
}

func (c *countWriter) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n += int64(n)
	return n, err
}
func (c *countWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func serveDownload(w http.ResponseWriter, r *http.Request, id, which string) {
	mu.Lock()
	j := jobs[id]
	if j == nil || j.status != "ready" {
		mu.Unlock()
		text(w, 404, "gone: this file was already cleaned up")
		return
	}
	if which == "all.zip" {
		if !hasZip || len(j.files) < 2 {
			mu.Unlock()
			text(w, 404, "no zip")
			return
		}
		names := make([]string, len(j.files))
		for i, f := range j.files {
			names[i] = f.name
		}
		j.inflight++
		dir := j.dir
		mu.Unlock()
		serveZip(w, r, j, dir, names)
		return
	}
	idx, _ := strconv.Atoi(which)
	if idx >= len(j.files) {
		mu.Unlock()
		text(w, 404, "no such file")
		return
	}
	f := j.files[idx]
	full := filepath.Join(j.dir, f.name)
	j.inflight++
	mu.Unlock()

	var sent int64
	defer func() {
		mu.Lock()
		j.inflight--
		if sent == f.size && sent > 0 {
			f.done = true
		}
		afterDelivery(j)
		mu.Unlock()
	}()

	file, err := os.Open(full)
	if err != nil {
		text(w, 404, "no such file")
		return
	}
	defer file.Close()
	ct := mimes[strings.ToLower(filepath.Ext(f.name))]
	if ct == "" {
		ct = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Content-Disposition", dispo(f.name))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	cw := &countWriter{ResponseWriter: w}
	http.ServeContent(cw, r, f.name, time.Time{}, file)
	sent = cw.n
}

func serveZip(w http.ResponseWriter, r *http.Request, j *Job, dir string, names []string) {
	zipOK := false
	sentAll := false
	defer func() {
		mu.Lock()
		j.inflight--
		if zipOK && sentAll {
			for _, f := range j.files {
				f.done = true
			}
		}
		afterDelivery(j)
		mu.Unlock()
	}()
	base := strings.TrimSuffix(names[0], filepath.Ext(names[0]))
	if rs := []rune(base); len(rs) > 80 {
		base = string(rs[:80])
	}
	if base == "" {
		base = "grab"
	}
	h := w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", dispo(base+".zip"))
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(200)
	if r.Method == http.MethodHead {
		return
	}
	args := []string{"-0", "-q", "-X", "-"}
	for _, n := range names {
		args = append(args, "./"+n)
	}
	cmd := exec.CommandContext(r.Context(), "zip", args...)
	cmd.Dir = dir
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return
	}
	_, cerr := io.Copy(w, out)
	werr := cmd.Wait()
	zipOK = werr == nil
	sentAll = cerr == nil
}

var sseCount int32

func sseServe(w http.ResponseWriter, r *http.Request, ids []string) {
	if atomic.AddInt32(&sseCount, 1) > int32(cfg.MaxSSE) {
		atomic.AddInt32(&sseCount, -1)
		errOut(w, 503, "too many open streams")
		return
	}
	defer atomic.AddInt32(&sseCount, -1)

	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store, no-transform")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)

	write := func(s string) bool {
		rc.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if _, err := io.WriteString(w, s); err != nil {
			return false
		}
		rc.Flush()
		return true
	}
	if !write(": "+strings.Repeat(" ", 2048)+"\nretry: 2000\n\n") || !write("event: hello\ndata: 1\n\n") {
		return
	}
	last := map[string]string{}
	lastWrite := time.Now()
	lastBusy := time.Now()
	for {
		mu.Lock()
		active := false
		type ev struct{ id, sig, body string }
		var evs []ev
		for _, id := range ids {
			var body, sig string
			if j := jobs[id]; j != nil {
				v := view(j)
				b, _ := json.Marshal(v)
				body = string(b)
				if v.ExpiresIn != nil {
					v.ExpiresIn = ptr(int(time.Now().Unix() / 5))
				}
				sb, _ := json.Marshal(v)
				sig = string(sb)
				if j.status == "queued" || j.status == "running" {
					active = true
				}
			} else {
				body = `{"id":"` + id + `","missing":true}`
				sig = body
			}
			if last[id] != sig {
				last[id] = sig
				evs = append(evs, ev{id, sig, body})
			}
		}
		mu.Unlock()
		if active {
			lastBusy = time.Now()
		} else if cfg.SSEIdle > 0 && time.Since(lastBusy) > cfg.SSEIdle {
			write("event: bye\ndata: idle\n\n")
			return
		}
		for _, e := range evs {
			if !write("event: job\ndata: " + e.body + "\n\n") {
				return
			}
			lastWrite = time.Now()
		}
		if time.Since(lastWrite) > 10*time.Second {
			if !write(fmt.Sprintf("event: ping\ndata: %d\n\n", time.Now().UnixMilli())) {
				return
			}
			lastWrite = time.Now()
		}
		d := 1500 * time.Millisecond
		if active {
			d = 250 * time.Millisecond
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(d):
		}
	}
}

func ptr[T any](v T) *T { return &v }

func main() {
	loadConfig()
	ytdlpV = has(cfg.Ytdlp, "--version")
	ffmpegV = has("ffmpeg", "-version")
	hasZip = has("zip", "-v") != ""
	var missing []string
	if ytdlpV == "" {
		missing = append(missing, "yt-dlp")
	}
	if ffmpegV == "" {
		missing = append(missing, "ffmpeg")
	}
	if len(missing) > 0 {
		warn("Missing: " + strings.Join(missing, " "))
		say("Termux : pkg install " + strings.Join(missing, " "))
		say("Debian : sudo apt install ffmpeg && pipx install yt-dlp")
		os.Exit(1)
	}

	os.RemoveAll(cfg.Work)
	if err := os.MkdirAll(cfg.Work, 0o700); err != nil {
		warn("cannot create work dir:", err)
		os.Exit(1)
	}

	srv := &http.Server{
		Addr:              net.JoinHostPort(cfg.Host, cfg.Port),
		Handler:           http.HandlerFunc(route),
		ReadHeaderTimeout: 15 * time.Second,
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		warn("cannot listen:", err)
		os.Exit(1)
	}

	fmt.Println()
	say("aitji grab-web (go)")
	say("yt-dlp  > " + ytdlpV)
	ff := strings.Fields(strings.TrimPrefix(ffmpegV, "ffmpeg version "))
	if len(ff) > 0 {
		say("ffmpeg  > " + ff[0])
	}
	if hasZip {
		say("zip     > yes")
	} else {
		say("zip     > no (multi-file zip disabled)")
	}
	say("work    > " + cfg.Work + "  (wiped on start / exit)")
	if _, err := os.Stat(cfg.Cookies); err == nil {
		say("cookies > " + cfg.Cookies + "  (only used when a link needs a login)")
	}
	acc := "private ranges + tailscale only"
	if cfg.AnyIP {
		acc = "ANY IP"
	}
	if cfg.Token != "" {
		acc += " + token"
	}
	say("access  > " + acc)
	fmt.Println()
	say("open:")
	say("  http://localhost:" + cfg.Port)
	if ifs, err := net.Interfaces(); err == nil {
		for _, in := range ifs {
			addrs, _ := in.Addrs()
			for _, a := range addrs {
				ipn, ok := a.(*net.IPNet)
				if !ok || ipn.IP.To4() == nil || ipn.IP.IsLoopback() {
					continue
				}
				kind := in.Name
				if ipn.IP.To4()[0] == 100 || strings.Contains(strings.ToLower(in.Name), "tailscale") {
					kind = "tailscale"
				}
				say(fmt.Sprintf("  http://%s:%s   (%s)", ipn.IP, cfg.Port, kind))
			}
		}
	}
	fmt.Println()

	initSleep()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		mu.Lock()
		for cmd := range quickCommands {
			killTree(cmd.Process, syscall.SIGTERM)
		}
		for _, j := range jobs {
			killTree(j.proc, syscall.SIGTERM)
		}
		mu.Unlock()
		os.RemoveAll(cfg.Work)
		os.Exit(0)
	}()

	if err := srv.Serve(ln); err != nil {
		warn("server stopped:", err)
	}
}
