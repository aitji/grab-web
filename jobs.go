package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func sha1sum(s string) []byte { h := sha1.Sum([]byte(s)); return h[:] }

var (
	sbAll   = []string{"sponsor", "selfpromo", "interaction", "intro", "outro", "preview", "filler", "music_offtopic"}
	resAll  = []int{4320, 2160, 1440, 1080, 720, 480, 360, 240, 144}
	langsRe = regexp.MustCompile(`^[A-Za-z0-9_.*,-]{1,40}$`)
	alangRe = regexp.MustCompile(`^[a-z]{2,3}$`)
	timeRe  = regexp.MustCompile(`^\d{1,2}(:\d{1,2}){0,2}(\.\d+)?$`)
	badName = regexp.MustCompile("[\x00-\x1f\x7f/\\\\:*?\"<>|]")
)

type Opts struct {
	mode, container, afmt, aq, track, abr, alang string
	res, fps                                     int
	h264, lower, playlist, thumb, meta, subs     bool
	est                                          []float64
	name, space, langs, from, to                 string
	sb                                           []string
}

func inList(v string, list ...string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
func pick(v any, d string, list ...string) string {
	if s, ok := v.(string); ok && inList(s, list...) {
		return s
	}
	return d
}
func toNum(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f
	case bool:
		if x {
			return 1
		}
	}
	return 0
}
func toStr(v any) string { s, _ := v.(string); return s }

func cleanName(s string) string {
	s = badName.ReplaceAllString(s, "_")
	s = strings.TrimLeft(s, ".")
	s = clip(strings.TrimSpace(s), 150)
	return strings.ReplaceAll(s, "%", "%%")
}
func cleanTime(s string) string {
	s = strings.TrimSpace(s)
	if timeRe.MatchString(s) {
		return s
	}
	return ""
}

func parseOpts(b map[string]any) *Opts {
	o := &Opts{}
	o.mode = pick(b["mode"], "av", "av", "audio", "video", "split")
	for _, r := range resAll {
		if float64(r) == toNum(b["res"]) {
			o.res = r
		}
	}
	o.container = pick(b["container"], "mp4", "mp4", "mkv", "webm")
	o.h264 = truthy(b["h264"])
	for _, f := range []int{60, 30, 24, 15} {
		if float64(f) == toNum(b["fps"]) {
			o.fps = f
		}
	}
	af := toStr(b["afmt"])
	if af == "ogg" {
		af = "vorbis"
	}
	o.afmt = pick(af, "mp3", "mp3", "m4a", "opus", "aac", "vorbis", "flac", "alac", "wav", "best")
	o.aq = pick(b["aq"], "best", "best", "good", "medium", "small")
	o.track = pick(b["track"], "m4a", "m4a", "opus", "any")
	o.abr = pick(b["abr"], "best", "best", "std", "low")
	if a := toStr(b["alang"]); alangRe.MatchString(a) {
		o.alang = a
	}
	if est, ok := b["est"].([]any); ok {
		for i, x := range est {
			if i >= 2 {
				break
			}
			if f := toNum(x); f > 0 && f < 5e11 {
				o.est = append(o.est, f)
			}
		}
	}
	o.name = cleanName(toStr(b["name"]))
	o.lower = truthy(b["lower"])
	o.space = pick(b["space"], "", "_", "-")
	o.playlist = truthy(b["playlist"])
	o.thumb = truthy(b["thumb"])
	o.meta = b["meta"] != false
	o.subs = truthy(b["subs"])
	o.langs = "en"
	if l := toStr(b["langs"]); langsRe.MatchString(l) {
		o.langs = l
	}
	seen := map[string]bool{}
	if l, ok := b["sb"].([]any); ok {
		for _, x := range l {
			if s := toStr(x); inList(s, sbAll...) && !seen[s] {
				seen[s] = true
				o.sb = append(o.sb, s)
			}
		}
	}
	o.from, o.to = cleanTime(toStr(b["from"])), cleanTime(toStr(b["to"]))
	if o.container == "webm" {
		o.track = "opus"
	}
	return o
}


const (
	dlT = "download:@@D|%(progress.status)s|%(progress.downloaded_bytes)s|%(progress.total_bytes)s|%(progress.total_bytes_estimate)s|%(progress.speed)s|%(progress.eta)s|%(info.playlist_index)s|%(info.n_entries)s"
	ppT = "postprocess:@@P|%(progress.postprocessor)s|%(progress.status)s"
)

var (
	lossyKbps = map[string]int{"best": 256, "good": 192, "medium": 128, "small": 64}
	copyExt   = map[string]string{"m4a": "[ext=m4a]", "aac": "[ext=m4a]", "opus": "[acodec=opus]"}
	trackExt  = map[string]string{"m4a": "[ext=m4a]", "opus": "[acodec=opus]", "any": ""}
	tokRe     = regexp.MustCompile(`\{([a-z]+)\}`)
	nameKeyRe = regexp.MustCompile(`\{(title|uploader|channel|id)\}`)
	litRe     = regexp.MustCompile(`[\s._-]`)
)

func kbpsOf(o *Opts) int {
	if o.afmt == "mp3" && o.aq == "best" {
		return 320
	}
	if k := lossyKbps[o.aq]; k != 0 {
		return k
	}
	return 256
}

func audioSel(o *Opts, c string) string {
	l := ""
	if o.alang != "" {
		l = "[language^=" + o.alang + "]"
	}
	var u []string
	seen := map[string]bool{}
	for _, x := range []string{"ba" + c + l, "ba" + l, "ba" + c, "ba"} {
		if !seen[x] {
			seen[x] = true
			u = append(u, x)
		}
	}
	if len(u) > 1 {
		return "(" + strings.Join(u, "/") + ")"
	}
	return u[0]
}

func nameTemplate(o *Opts, pl bool) string {
	t := o.name
	if t != "" && !nameKeyRe.MatchString(t) {
		lit := litRe.ReplaceAllString(tokRe.ReplaceAllString(t, ""), "")
		if lit == "" {
			t += " {id}"
		}
	}
	tok := map[string]string{
		"title": "%(title)s", "uploader": "%(uploader,channel|unknown)s",
		"channel": "%(channel,uploader|unknown)s", "id": "%(id)s",
		"date": "%(upload_date|)s", "res": "%(height&{}p|)s",
	}
	if pl {
		tok["index"] = "%(playlist_index)03d"
	} else {
		tok["index"] = ""
	}
	base := "%(title)s"
	if t != "" {
		base = tokRe.ReplaceAllStringFunc(t, func(m string) string {
			if v, ok := tok[m[1:len(m)-1]]; ok {
				return v
			}
			return m
		})
	}
	if pl && !strings.Contains(t, "{index}") {
		return "%(playlist_index)03d - " + base
	}
	if base = strings.TrimSpace(base); base != "" {
		return base
	}
	return "%(title)s"
}

type Run struct {
	streams int
	args    []string
}

func cat(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}
func sl(s ...string) []string { return s }

func buildRuns(j *Job, prof Prof) []Run {
	o, pl := j.o, j.playlist
	dir := strings.ReplaceAll(j.dir, "%", "%%")
	conc := prof.conc
	if conc == 0 {
		conc = cfg.Fragments
	}
	common := cat(baseArgs(j.dir, prof),
		sl("--newline", "--no-mtime", "--concurrent-fragments", strconv.Itoa(conc),
			"-S", "lang,quality,res,fps,hdr:12,vcodec,channels,acodec,proto",
		"--fragment-retries", "10", "--retry-sleep", "fragment:exp=1:15", "--retry-sleep", "http:exp=1:15"))
	if prof.ffmpegHls {
		common = append(common, "--downloader", "m3u8:ffmpeg")
	} else {
		common = append(common, "--abort-on-unavailable-fragments")
	}
	common = append(common, "--trim-filenames", "160")
	if pl {
		common = append(common, "--yes-playlist", "--playlist-end", strconv.Itoa(cfg.MaxPlaylist), "--ignore-errors")
	} else {
		common = append(common, "--no-playlist")
	}
	reuse := prof.reuse && j.infoFile != ""
	if reuse {
		common = append(common, "--load-info-json", j.infoFile)
	}
	common = append(common, "--progress-template", dlT, "--progress-template", ppT)

	var ex []string
	if o.meta {
		ex = append(ex, "--embed-metadata")
	}
	if len(o.sb) > 0 {
		ex = append(ex, "--sponsorblock-remove", strings.Join(o.sb, ","))
	}
	if (o.from != "" || o.to != "") && !pl {
		f, t := o.from, o.to
		if f == "" {
			f = "0"
		}
		if t == "" {
			t = "inf"
		}
		ex = append(ex, "--download-sections", "*"+f+"-"+t)
	}
	nameBase := nameTemplate(o, pl)
	out := func(suffix string) []string { return sl("-o", dir+"/"+nameBase+suffix+".%(ext)s") }
	var end []string
	if !reuse {
		end = sl("--", j.url)
	}
	thumb := sl("--embed-thumbnail", "--convert-thumbnails", "jpg")

	v := "bestvideo"
	if o.res != 0 {
		v += fmt.Sprintf("[height<=%d]", o.res)
	}
	if o.fps != 0 {
		v += fmt.Sprintf("[fps<=%d]", o.fps)
	}
	var vcs []string
	switch {
	case o.h264:
		vcs = []string{v + "[vcodec^=avc1]"}
	case o.container == "webm":
		vcs = []string{v + "[vcodec^=vp09]", v + "[vcodec^=av01]"}
	default:
		vcs = []string{v}
	}
	vc := vcs[0]
	if len(vcs) > 1 {
		vc = "(" + strings.Join(vcs, "/") + ")"
	}
	ba := audioSel(o, trackExt[o.track])
	capSel := "b"
	if o.res != 0 {
		capSel = fmt.Sprintf("b[height<=%d]", o.res)
	}
	vOnly := strings.Join(vcs, "/") + "/" + v + "/bv*/" + capSel
	merge := o.container + "/mkv"
	loose := j.loose
	vLoose := "bv*"
	if o.res != 0 {
		vLoose = fmt.Sprintf("bv*[height<=%d]", o.res)
	}
	if loose {
		vOnly = vLoose + "/" + capSel + "/bv*/b"
	}

	switch o.mode {
	case "audio":
		lossless := inList(o.afmt, "flac", "wav", "alac", "best")
		sel := audioSel(o, copyExt[o.afmt]) + "/b"
		if loose {
			sel = "ba/b"
		}
		a := cat(common, ex, sl("-f", sel, "-x", "--audio-format", o.afmt))
		if !lossless {
			a = append(a, "--audio-quality", strconv.Itoa(kbpsOf(o)))
		}
		if o.thumb && o.afmt != "wav" {
			a = append(a, thumb...)
		}
		return []Run{{1, cat(a, out(""), end)}}
	case "av":
		f := vc + "+" + ba + "/" + v + "+" + ba + "/" + v + "+ba/bv*+ba/" + capSel
		if loose {
			f = vLoose + "+ba/" + capSel + "/bv*+ba/b"
		}
		a := cat(common, ex, sl("-f", f, "--merge-output-format", merge))
		if o.subs {
			a = append(a, "--write-subs", "--write-auto-subs", "--sub-langs", o.langs, "--embed-subs")
		}
		if o.thumb {
			a = append(a, thumb...)
		}
		return []Run{{2, cat(a, out(""), end)}}
	case "video":
		a := cat(common, ex, sl("-f", vOnly, "--remux-video", o.container))
		if o.thumb {
			a = append(a, thumb...)
		}
		return []Run{{1, cat(a, out(""), end)}}
	}
	af := ba + "/ba/b"
	if loose {
		af = "ba/b"
	}
	afmt := "m4a"
	switch o.track {
	case "opus":
		afmt = "opus"
	case "any":
		afmt = "best"
	}
	a2 := cat(common, ex, sl("-f", af, "-x", "--audio-format", afmt))
	if o.track != "any" {
		a2 = append(a2, "--audio-quality", "256")
	}
	return []Run{
		{1, cat(common, ex, sl("-f", vOnly, "--remux-video", o.container), out("_video"), end)},
		{1, cat(a2, out("_audio"), end)},
	}
}

type File struct {
	name string
	size int64
	done bool
}

type Job struct {
	id       string
	o        *Opts
	url      string
	dir      string
	playlist bool

	status, stage, phase string
	infoFile             string
	slots, slotBase      int
	hints                []float64
	real                 map[int]float64
	pct                  float64
	speed, eta           *float64
	item, n              int
	run, runs, stageN    int
	err                  string
	errLine              string
	errs                 []string
	tail                 []string
	files                []*File
	inflight             int
	touch, doneAt        time.Time
	startedAt, endedAt   time.Time
	cancelled, timedOut  bool
	cookies, loose       bool
	proc                 *os.Process
}

var (
	mu      sync.Mutex
	jobs    = map[string]*Job{}
	running int
)

type fileView struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Done bool   `json:"done"`
	URL  string `json:"url"`
}
type jobView struct {
	ID        string     `json:"id"`
	Status    string     `json:"status"`
	Stage     string     `json:"stage"`
	Phase     string     `json:"phase"`
	Pct       float64    `json:"pct"`
	Speed     *float64   `json:"speed"`
	Eta       *float64   `json:"eta"`
	Item      int        `json:"item"`
	N         int        `json:"n"`
	Error     *string    `json:"error"`
	ExpiresIn *int       `json:"expiresIn"`
	Files     []fileView `json:"files"`
	Zip       *string    `json:"zip"`
}

func deadline(j *Job) time.Time {
	if len(j.files) > 0 {
		all := true
		for _, f := range j.files {
			all = all && f.done
		}
		if all {
			return j.doneAt.Add(cfg.Grace)
		}
	}
	return j.touch.Add(cfg.TTL)
}

func view(j *Job) jobView {
	v := jobView{ID: j.id, Status: j.status, Stage: j.stage, Phase: j.phase,
		Pct: math.Round(j.pct*10) / 10, Speed: j.speed, Eta: j.eta, Item: j.item, N: j.n,
		Files: []fileView{}}
	if j.err != "" {
		v.Error = &j.err
	}
	if j.status == "ready" && j.inflight == 0 {
		v.ExpiresIn = ptr(max(0, int(math.Ceil(time.Until(deadline(j)).Seconds()))))
	}
	if j.status == "ready" {
		for i, f := range j.files {
			v.Files = append(v.Files, fileView{f.name, f.size, f.done, fmt.Sprintf("/dl/%s/%d", j.id, i)})
		}
		if hasZip && len(j.files) > 1 {
			z := "/dl/" + j.id + "/all.zip"
			v.Zip = &z
		}
	}
	return v
}

func afterDelivery(j *Job) {
	j.touch = time.Now()
	if j.doneAt.IsZero() && len(j.files) > 0 {
		all := true
		for _, f := range j.files {
			all = all && f.done
		}
		if all {
			j.doneAt = time.Now()
		}
	}
}

func rmDir(dir string) { go os.RemoveAll(dir) }

func endJob(j *Job, status string) {
	j.status = status
	j.endedAt = time.Now()
}

func createJob(u *urlInfo, o *Opts) (string, bool) {
	mu.Lock()
	defer mu.Unlock()
	live := 0
	for _, j := range jobs {
		if j.status == "queued" || j.status == "running" || j.status == "ready" {
			live++
		}
	}
	if live >= cfg.MaxLive {
		return "", false
	}
	b := make([]byte, 12)
	rand.Read(b)
	id := hex.EncodeToString(b)
	dir := filepath.Join(cfg.Work, "j-"+id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		warn("cannot create job dir:", err)
		return "", false
	}
	jobs[id] = &Job{
		id: id, o: o, url: u.href, dir: dir, playlist: o.playlist || u.listOnly,
		status: "queued", stage: "queued", phase: "queued", slots: 1, runs: 1,
		real: map[int]float64{}, touch: time.Now(),
	}
	wakeHk()
	pump()
	return id, true
}

func pump() {
	for _, j := range jobs {
		if running >= cfg.Concurrent {
			break
		}
		if j.status == "queued" {
			running++
			j.status = "running"
			j.stage = "starting"
			j.phase = "prep"
			j.startedAt = time.Now()
			go start(j)
		}
	}
}

func cancel(j *Job) {
	j.cancelled = true
	killTree(j.proc, syscall.SIGTERM)
	j.stage = "removed"
	endJob(j, "gone")
	rmDir(j.dir)
}

var (
	hkMu    sync.Mutex
	hkTimer *time.Timer
)

func wakeHk() {
	hkMu.Lock()
	defer hkMu.Unlock()
	if hkTimer == nil {
		hkTimer = time.AfterFunc(2*time.Second, housekeep)
	}
}

func housekeep() {
	now := time.Now()
	cm.Lock()
	for k, e := range infoCache {
		if now.Sub(e.t) > cfg.InfoTTL {
			dropRaw(e)
			delete(infoCache, k)
		}
	}
	cacheLeft := len(infoCache)
	cm.Unlock()

	mu.Lock()
	busy := false
	for id, j := range jobs {
		switch {
		case j.status == "ready" && j.inflight == 0 && !now.Before(deadline(j)):
			j.stage = "removed"
			endJob(j, "expired")
			rmDir(j.dir)
		case j.status == "running" && now.Sub(j.startedAt) > cfg.JobTimeout:
			j.timedOut = true
			killTree(j.proc, syscall.SIGKILL)
		case !j.endedAt.IsZero() && now.Sub(j.endedAt) > 10*time.Minute:
			delete(jobs, id)
		}
	}
	for _, j := range jobs {
		busy = busy || j.status == "running" || j.status == "queued"
	}
	left := len(jobs)
	mu.Unlock()

	hkMu.Lock()
	defer hkMu.Unlock()
	hkTimer = nil
	if left > 0 || cacheLeft > 0 {
		d := 5 * time.Minute
		if busy {
			d = 2 * time.Second
		}
		hkTimer = time.AfterFunc(d, housekeep)
	}
}

func numOf(v string) (float64, bool) {
	if v == "NA" || v == "None" || v == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	return f, true
}

var ppLabel = map[string]string{
	"Merger": "merging", "ExtractAudio": "converting audio", "VideoRemuxer": "remuxing",
	"VideoConvertor": "converting", "EmbedThumbnail": "embedding cover", "Metadata": "writing tags",
	"FFmpegMetadata": "writing tags", "ModifyChapters": "cutting sponsors", "SponsorBlock": "looking up sponsors",
	"EmbedSubtitle": "embedding subs", "FFmpegEmbedSubtitle": "embedding subs", "MoveFiles": "finishing",
}

var prep = []struct {
	re    *regexp.Regexp
	stage string
}{
	{regexp.MustCompile(`(?i)Solving JS challenge|n.?challenge|player signature`), "unlocking streams"},
	{regexp.MustCompile(`(?i)\[youtube\].*(Extracting URL|Downloading webpage)`), "reading video page"},
	{regexp.MustCompile(`(?i)\[youtube\].*Downloading .*(player|API JSON|iframe)`), "asking youtube"},
	{regexp.MustCompile(`(?i)Downloading (m3u8|mpd|manifest)`), "reading streams"},
	{regexp.MustCompile(`(?i)\[SponsorBlock\]`), "looking up sponsors"},
	{regexp.MustCompile(`(?i)^\[info\].*Downloading \d+ format|^\[download\] Destination`), "starting download"},
}

var camel = regexp.MustCompile(`([a-z])([A-Z])`)

const dlShare = 96.0

func onLine(j *Job, run Run, line string) {
	mu.Lock()
	defer mu.Unlock()
	switch {
	case strings.HasPrefix(line, "@@D|"):
		f := strings.Split(line, "|")
		for len(f) < 9 {
			f = append(f, "")
		}
		st := f[1]
		dl, hasD := numOf(f[2])
		tot, hasT := numOf(f[3])
		if !hasT || tot == 0 {
			tot, hasT = numOf(f[4])
		}
		hasT = hasT && tot != 0
		item := 1
		if x, ok := numOf(f[7]); ok && x != 0 {
			item = int(x)
		}
		if item != j.item {
			j.item = item
			j.stageN = 0
		}
		if x, ok := numOf(f[8]); ok && x != 0 {
			j.n = int(x)
		}
		fin := st == "finished"
		slot := j.slotBase + min(j.stageN, run.streams-1)
		if fin {
			if hasD && dl != 0 {
				j.real[slot] = dl
			} else if hasT {
				j.real[slot] = tot
			}
			j.stageN = min(j.stageN+1, run.streams)
		}
		var frac float64
		if j.hints != nil {
			cur := j.slotBase + j.stageN
			done, all := 0.0, 0.0
			for k := 0; k < j.slots; k++ {
				var e float64
				if r, ok := j.real[k]; k == cur && hasT {
					e = tot
				} else if ok {
					e = r
				} else {
					e = j.hints[k]
				}
				all += e
				if k < cur {
					done += e
				} else if k == cur && !fin && hasD {
					done += math.Min(dl, e)
				}
			}
			if all > 0 {
				frac = done / all
			}
		} else {
			fr := 0.0
			if !fin && hasT && hasD {
				fr = math.Min(1, dl/tot)
			}
			stream := math.Min(0.99, (float64(j.stageN)+fr)/float64(run.streams))
			items := float64(max(j.n, 1))
			frac = (float64(j.run) + (float64(item-1)+stream)/items) / float64(j.runs)
		}
		j.pct = math.Max(j.pct, math.Min(dlShare, frac*dlShare))
		j.speed, j.eta = nil, nil
		if !fin {
			if s, ok := numOf(f[5]); ok {
				j.speed = &s
			}
			if e, ok := numOf(f[6]); ok {
				j.eta = &e
			}
		}
		j.stage, j.phase = "downloading", "dl"
	case strings.HasPrefix(line, "@@P|"):
		f := strings.Split(line, "|")
		for len(f) < 3 {
			f = append(f, "")
		}
		if f[2] == "started" {
			if l, ok := ppLabel[f[1]]; ok {
				j.stage = l
			} else {
				j.stage = strings.ToLower(camel.ReplaceAllString(f[1], "$1 $2"))
			}
			j.speed, j.eta = nil, nil
			j.phase = "post"
		}
	case errStart.MatchString(line):
		if l := lastError(line); l != "" {
			j.errLine = l
		}
		j.errs = append(j.errs, cleanErr(line))
		if len(j.errs) > 30 {
			j.errs = j.errs[1:]
		}
	case j.phase == "prep":
		for _, p := range prep {
			if p.re.MatchString(line) {
				j.stage = p.stage
				break
			}
		}
	}
	if line != "" && !strings.HasPrefix(line, "@@") {
		j.tail = append(j.tail, line)
		if len(j.tail) > 25 {
			j.tail = j.tail[1:]
		}
	}
}

func splitCRLF(data []byte, atEOF bool) (int, []byte, error) {
	for i, b := range data {
		if b == '\r' || b == '\n' {
			return i + 1, data[:i], nil
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func runOne(j *Job, run Run) (int, error) {
	mu.Lock()
	j.stageN, j.item = 0, 0
	if j.cancelled {
		mu.Unlock()
		return -1, nil
	}
	mu.Unlock()
	cmd := exec.Command(cfg.Ytdlp, run.args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	so, _ := cmd.StdoutPipe()
	se, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		return -1, err
	}
	mu.Lock()
	j.proc = cmd.Process
	if j.cancelled {
		killTree(j.proc, syscall.SIGTERM)
	}
	mu.Unlock()
	var wg sync.WaitGroup
	for _, r := range []io.Reader{so, se} {
		wg.Add(1)
		go func(r io.Reader) {
			defer wg.Done()
			sc := bufio.NewScanner(r)
			sc.Buffer(make([]byte, 64*1024), 1<<20)
			sc.Split(splitCRLF)
			for sc.Scan() {
				if l := strings.TrimSpace(sc.Text()); l != "" {
					onLine(j, run, l)
				}
			}
			io.Copy(io.Discard, r)
		}(r)
	}
	wg.Wait()
	err := cmd.Wait()
	mu.Lock()
	j.proc = nil
	mu.Unlock()
	if err == nil {
		return 0, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), nil
	}
	return -1, err
}

var junkRe = regexp.MustCompile(`(?i)\.(part|ytdl|temp|tmp)$|\.part-Frag\d+`)

func collect(dir string) []*File {
	ents, _ := os.ReadDir(dir)
	var names []string
	for _, e := range ents {
		if n := e.Name(); !strings.HasPrefix(n, ".") && !junkRe.MatchString(n) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	var files []*File
	for _, n := range names {
		if st, err := os.Stat(filepath.Join(dir, n)); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			files = append(files, &File{name: n, size: st.Size()})
		}
	}
	return files
}

func attempts() []Prof {
	return []Prof{
		{name: "fast", conc: cfg.Fragments, reuse: true},
		{name: "safe", conc: 1},
		{name: "ffmpeg", conc: 1, ffmpegHls: true},
	}
}

func scrub(dir string, keep map[string]bool, playlist bool) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, ".") {
			continue
		}

		if junkRe.MatchString(n) || (!playlist && !keep[n]) {
			os.RemoveAll(filepath.Join(dir, n))
		}
	}
}

func runWithRetry(j *Job, r int) error {
	keep := map[string]bool{}
	if ents, err := os.ReadDir(j.dir); err == nil {
		for _, e := range ents {
			if !strings.HasPrefix(e.Name(), ".") {
				keep[e.Name()] = true
			}
		}
	}
	mu.Lock()
	pct0 := j.pct
	if needsCookies(j.url) && hasCookies() {
		j.cookies = true
	}
	mu.Unlock()
	ladder := attempts()
	best := ""
	redo := false
	for a := 0; a < len(ladder); a++ {
		prof := ladder[a]
		mu.Lock()
		if j.cancelled {
			mu.Unlock()
			return nil
		}
		prof.cookies = j.cookies
		mu.Unlock()
		if err := os.MkdirAll(j.dir, 0o700); err != nil {
			return fmt.Errorf("work folder is not writable")
		}
		mu.Lock()
		if a > 0 || redo {
			mu.Unlock()
			scrub(j.dir, keep, j.playlist)
			mu.Lock()
			redo = false
			j.pct = pct0
			j.speed, j.eta = nil, nil
			j.tail = append(j.tail, fmt.Sprintf("--- retry %d/%d (%s) ---", a+1, len(ladder), prof.name))
		}
		j.errs, j.errLine, j.phase = nil, "", "prep"
		if a > 0 {
			j.stage = fmt.Sprintf("retrying (%d/%d)", a+1, len(ladder))
		} else {
			j.stage = "starting"
		}
		mu.Unlock()

		run := buildRuns(j, prof)[r]
		code, rerr := runOne(j, run)

		mu.Lock()
		if rerr != nil {
			j.errs = append(j.errs, rerr.Error())
		}
		cancelled, timedOut := j.cancelled, j.timedOut
		errs := strings.Join(j.errs, "\n")
		usedCookies := j.cookies
		mu.Unlock()
		if cancelled {
			return nil
		}
		if code == 0 && rerr == nil {
			return nil
		}
		if timedOut {
			return fmt.Errorf("timed out after %d min, the download was too slow", int(cfg.JobTimeout.Minutes()))
		}
		if j.playlist && len(collect(j.dir)) > 0 {
			return nil
		}
		x := explain(errs)
		if x.msg != "" && (best == "" || !x.retry) {
			best = x.msg
		}
		reason := x.msg
		if reason == "" {
			reason = fmt.Sprintf("exit %d", code)
		}
		warn(fmt.Sprintf("job %s attempt %d/%d (%s) failed: %s", j.id[:6], a+1, len(ladder), prof.name, reason))
		login := needsLogin.MatchString(errs)
		if !usedCookies && hasCookies() && login {
			mu.Lock()
			j.cookies = true
			mu.Unlock()
			markCookies(j.url)
			redo = true
			a--
			continue
		}
		if !x.retry {
			msg := x.msg
			if usedCookies && login {
				msg += " (cookies.txt was used, it may be expired)"
			}
			return fmt.Errorf("%s", msg)
		}
		if x.loose {
			mu.Lock()
			j.loose = true
			mu.Unlock()
		}
		if a+1 < len(ladder) {
			time.Sleep(time.Duration(1500*(a+1)) * time.Millisecond)
		}
	}
	if best == "" {
		best = "download failed (exit unknown), see server log"
	}
	return fmt.Errorf("%s", best)
}

func start(j *Job) {
	defer func() {
		if r := recover(); r != nil {
			mu.Lock()
			if !j.cancelled {
				j.err = fmt.Sprint("internal error: ", r)
				j.stage, j.phase = "failed", "done"
				endJob(j, "error")
				rmDir(j.dir)
			}
			mu.Unlock()
			warn("job", j.id[:6], "panic:", r)
		}
		mu.Lock()
		if j.cancelled {
			rmDir(j.dir)
		}
		running--
		pump()
		mu.Unlock()
	}()

	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if j.cancelled {
			return
		}
		warn("job "+j.id[:6]+" failed:", err.Error())
		if len(j.tail) > 0 {
			fmt.Println("      " + strings.Join(j.tail, "\n      "))
		}
		j.err = err.Error()
		j.stage, j.phase = "failed", "done"
		endJob(j, "error")
		rmDir(j.dir)
	}

	info := rawFor(j)
	mu.Lock()
	if j.cancelled {
		mu.Unlock()
		return
	}
	j.infoFile = info
	j.stage = "starting"
	mu.Unlock()

	runs := buildRuns(j, attempts()[0])
	mu.Lock()
	j.runs = len(runs)
	j.slots = 0
	for _, r := range runs {
		j.slots += r.streams
	}
	if !j.playlist && j.slots > 1 && len(j.o.est) == j.slots {
		j.hints = j.o.est
	}
	mu.Unlock()

	base := 0
	for r := range runs {
		mu.Lock()
		if j.cancelled {
			mu.Unlock()
			return
		}
		j.run, j.slotBase = r, base
		base += runs[r].streams
		mu.Unlock()
		if err := runWithRetry(j, r); err != nil {
			fail(err)
			return
		}
	}
	mu.Lock()
	if j.cancelled {
		mu.Unlock()
		return
	}
	mu.Unlock()
	files := collect(j.dir)
	if len(files) == 0 {
		fail(fmt.Errorf("finished but no file was produced"))
		return
	}
	mu.Lock()
	j.files = files
	mu.Unlock()
	lowerFps(j)
	if cancelledJob(j) {
		return
	}
	recode(j)
	if cancelledJob(j) {
		return
	}
	restyle(j)

	mu.Lock()
	defer mu.Unlock()
	if j.cancelled {
		return
	}
	j.pct, j.phase, j.stage = 100, "done", "ready"
	j.speed, j.eta = nil, nil
	j.touch = time.Now()
	endJob(j, "ready")
	j.endedAt = time.Time{}
}

func cancelledJob(j *Job) bool {
	mu.Lock()
	defer mu.Unlock()
	return j.cancelled
}

func rawFor(j *Job) string {
	if j.playlist {
		return ""
	}
	key := keyOf(j.url, false)
	cm.Lock()
	hit := infoCache[key]
	fresh := hit != nil && hit.raw != "" && time.Since(hit.t) < cfg.InfoTTL
	var f *flight
	if !fresh {
		f = flights[key]
	}
	cm.Unlock()
	if !fresh {
		if f == nil {
			return ""
		}
		mu.Lock()
		j.stage = "reading video page"
		mu.Unlock()
		<-f.done
		if f.err != nil {
			return ""
		}
		cm.Lock()
		hit = infoCache[key]
		cm.Unlock()
	}
	if hit == nil || hit.raw == "" {
		return ""
	}
	dst := filepath.Join(j.dir, ".info.json")
	b, err := os.ReadFile(hit.raw)
	if err != nil || os.WriteFile(dst, b, 0o600) != nil {
		return ""
	}
	return dst
}

var (
	lowerKbps = map[string]int{"good": 192, "medium": 128, "small": 64}
	brKbps    = map[string]int{"std": 128, "low": 64}
	encoders  = map[string]string{"aac": "aac", "opus": "libopus", "vorbis": "libvorbis", "mp3": "libmp3lame"}
)

func targetKbps(o *Opts) int {
	switch o.mode {
	case "audio":
		if copyExt[o.afmt] != "" {
			return lowerKbps[o.aq]
		}
		return 0
	case "video":
		return 0
	}
	return brKbps[o.abr]
}

func ffprobe(args ...string) []byte {
	out, err := exec.Command("ffprobe", args...).Output()
	if err != nil {
		return nil
	}
	return out
}

func probeAudio(file string) (codec string, kbps float64, ok bool) {
	out := ffprobe("-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name,bit_rate", "-of", "json", file)
	var r struct {
		Streams []struct {
			Codec string `json:"codec_name"`
			BR    string `json:"bit_rate"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &r) != nil || len(r.Streams) == 0 {
		return "", 0, false
	}
	br, _ := strconv.ParseFloat(r.Streams[0].BR, 64)
	return r.Streams[0].Codec, br / 1000, true
}

func probeVideo(file string) (codec string, fps, kbps float64, ok bool) {
	out := ffprobe("-v", "error", "-select_streams", "v:0", "-show_entries",
		"stream=codec_name,avg_frame_rate,bit_rate:format=duration,size", "-of", "json", file)
	var raw struct {
		Streams []map[string]any `json:"streams"`
		Format  map[string]any   `json:"format"`
	}
	if json.Unmarshal(out, &raw) != nil || len(raw.Streams) == 0 {
		return "", 0, 0, false
	}
	s := raw.Streams[0]
	if p := strings.SplitN(toStr(s["avg_frame_rate"]), "/", 2); len(p) == 2 {
		a, _ := strconv.ParseFloat(p[0], 64)
		b, _ := strconv.ParseFloat(p[1], 64)
		if b != 0 {
			fps = a / b
		}
	}
	dur, _ := strconv.ParseFloat(toStr(raw.Format["duration"]), 64)
	size, _ := strconv.ParseFloat(toStr(raw.Format["size"]), 64)
	br, _ := strconv.ParseFloat(toStr(s["bit_rate"]), 64)
	kbps = br / 1000
	if kbps == 0 && dur > 0 {
		kbps = math.Max(100, size*8/dur/1000-128)
	}
	return toStr(s["codec_name"]), fps, kbps, true
}

func ffmpeg(j *Job, args ...string) int {
	cmd := exec.Command("ffmpeg", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if cmd.Start() != nil {
		return 1
	}
	mu.Lock()
	j.proc = cmd.Process
	mu.Unlock()
	err := cmd.Wait()
	mu.Lock()
	j.proc = nil
	mu.Unlock()
	if err != nil {
		return 1
	}
	return 0
}

func fileList(j *Job) []*File {
	mu.Lock()
	defer mu.Unlock()
	return append([]*File(nil), j.files...)
}

func swapIn(j *Job, f *File, tmp, src string) {
	st, err := os.Stat(tmp)
	if err == nil && st.Size() > 0 && os.Rename(tmp, src) == nil {
		mu.Lock()
		f.size = st.Size()
		mu.Unlock()
		return
	}
	os.Remove(tmp)
}

func setPost(j *Job, stage string) {
	mu.Lock()
	j.phase, j.stage = "post", stage
	j.speed, j.eta = nil, nil
	mu.Unlock()
}

func recode(j *Job) {
	k := targetKbps(j.o)
	if k == 0 {
		return
	}
	setPost(j, "lowering audio bitrate")
	vid := regexp.MustCompile(`_video\.[^.]+$`)
	for _, f := range fileList(j) {
		if cancelledJob(j) {
			return
		}
		if j.o.mode == "split" && vid.MatchString(f.name) {
			continue
		}
		src := filepath.Join(j.dir, f.name)
		codec, kb, ok := probeAudio(src)
		enc := encoders[codec]
		if !ok || enc == "" || (kb != 0 && kb <= float64(k)*1.1) {
			continue
		}
		tmp := filepath.Join(j.dir, ".rc"+filepath.Ext(f.name))
		code := ffmpeg(j, "-y", "-v", "error", "-i", src, "-map", "0", "-c", "copy",
			"-c:a", enc, "-b:a", fmt.Sprintf("%dk", k), "-map_metadata", "0", tmp)
		if code == 0 {
			swapIn(j, f, tmp, src)
		} else {
			os.Remove(tmp)
		}
	}
}

func lowerFps(j *Job) {
	capFps := float64(j.o.fps)
	if capFps == 0 || j.o.mode == "audio" {
		return
	}
	setPost(j, "lowering framerate")
	aud := regexp.MustCompile(`_audio\.[^.]+$`)
	for _, f := range fileList(j) {
		if cancelledJob(j) {
			return
		}
		if j.o.mode == "split" && aud.MatchString(f.name) {
			continue
		}
		src := filepath.Join(j.dir, f.name)
		codec, fps, kbps, ok := probeVideo(src)
		if !ok || fps == 0 || kbps == 0 || fps <= capFps*1.05 {
			continue
		}
		webm := strings.ToLower(filepath.Ext(f.name)) == ".webm"
		factor := 1.3
		if webm || codec == "h264" {
			factor = 1
		}
		kb := int(math.Max(100, math.Round(kbps*math.Pow(capFps/fps, 0.7)*factor)))
		var enc []string
		if webm {
			enc = sl("-c:v:0", "libvpx-vp9", "-b:v:0", fmt.Sprintf("%dk", kb), "-deadline", "realtime", "-cpu-used", "8", "-row-mt", "1")
		} else {
			enc = sl("-c:v:0", "libx264", "-preset", "veryfast", "-b:v:0", fmt.Sprintf("%dk", kb),
				"-maxrate:v:0", fmt.Sprintf("%dk", int(math.Round(float64(kb)*1.5))),
				"-bufsize:v:0", fmt.Sprintf("%dk", kb*2), "-pix_fmt", "yuv420p")
		}
		tmp := filepath.Join(j.dir, ".fr"+filepath.Ext(f.name))
		code := ffmpeg(j, cat(sl("-y", "-v", "error", "-i", src, "-map", "0", "-c", "copy",
			"-filter:v:0", fmt.Sprintf("fps=%d", j.o.fps)), enc, sl("-map_metadata", "0", tmp))...)
		if code == 0 {
			swapIn(j, f, tmp, src)
		} else {
			os.Remove(tmp)
		}
	}
}

var spaces = regexp.MustCompile(`\s+`)

func restyle(j *Job) {
	lower, space := j.o.lower, j.o.space
	if !lower && space == "" {
		return
	}
	for _, f := range fileList(j) {
		ext := filepath.Ext(f.name)
		stem := strings.TrimSuffix(f.name, ext)
		if space != "" {
			stem = spaces.ReplaceAllString(stem, space)
		}
		if lower {
			stem = strings.ToLower(stem)
		}
		next := stem + ext
		if stem == "" || next == f.name {
			continue
		}
		if _, err := os.Stat(filepath.Join(j.dir, next)); err == nil {
			continue
		}
		if os.Rename(filepath.Join(j.dir, f.name), filepath.Join(j.dir, next)) == nil {
			mu.Lock()
			f.name = next
			mu.Unlock()
		}
	}
}
