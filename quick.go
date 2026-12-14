package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
)

var quickCommands = map[*exec.Cmd]bool{}
func quickMP4(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if err := r.ParseForm(); err != nil {
		text(w, 400, "Could not read the link.")
		return
	}
	u := parseURL(r.PostForm.Get("url"))
	if u == nil || u.listOnly {
		text(w, 400, "Quick MP4 needs a single video link. Go back and use grab it for playlists.")
		return
	}
	dir, err := os.MkdirTemp(cfg.Work, "quick-")
	if err != nil {
		text(w, 500, "Could not create a download folder.")
		return
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithTimeout(r.Context(), cfg.JobTimeout)
	defer cancel()
	args := baseArgs(dir, Prof{cookies: needsCookies(u.href)})
	args = append(args, "--no-playlist", "--no-progress", "--no-simulate",
		"-f", "b[ext=mp4][protocol=https]/b[ext=mp4][protocol=http]",
		"-o", "-", "--", u.href)
	cmd := newCmd(ctx, cfg.Ytdlp, args...)
	cmd.Dir = dir
	mu.Lock()
	if running >= cfg.Concurrent || liveJobs() >= cfg.MaxLive {
		mu.Unlock()
		text(w, 429, "All download slots are busy. Go back and use grab it to queue this clip.")
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		mu.Unlock()
		text(w, 500, "Could not open the download stream.")
		return
	}
	defer stdout.Close()

	err = cmd.Start()
	if err == nil {
		quickCommands[cmd] = true
		running++
	}
	mu.Unlock()
	if err != nil {
		text(w, 502, "Could not start yt-dlp.")
		return
	}
	defer func() {
		mu.Lock()
		delete(quickCommands, cmd)
		running--
		pump()
		mu.Unlock()
	}()

	buf := make([]byte, 32*1024)
	n, _ := stdout.Read(buf)
	if n == 0 {
		cancel()
		cmd.Wait()
		text(w, 502, "Could not stream a combined MP4 for this link. Go back and use grab it for more formats and retries.")
		return
	}
	name := "video"
	if u.yt != "" {
		name = u.yt
	}
	w.Header().Set("Content-Disposition", dispo(name+".mp4"))
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	if deadline, ok := ctx.Deadline(); ok {
		rc.SetWriteDeadline(deadline)
	}
	_, err = w.Write(buf[:n])
	if err == nil {
		err = rc.Flush()
	}
	if err == nil {
		_, err = io.Copy(w, stdout)
	}
	if err != nil {
		cancel()
	}
	if waitErr := cmd.Wait(); waitErr != nil || err != nil {
		panic(http.ErrAbortHandler)
	}
}
