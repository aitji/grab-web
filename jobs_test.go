package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDownloadSkipsPendingFormatCheck(t *testing.T) {
	j := &Job{url: "https://example.com/video", dir: t.TempDir()}
	key := keyOf(j.url, false)
	f := &flight{done: make(chan struct{})}
	flights[key] = f
	defer delete(flights, key)
	defer close(f.done)

	result := make(chan string, 1)
	go func() { result <- rawFor(j) }()
	select {
	case path := <-result:
		if path != "" {
			t.Fatal("unexpected cached file", path)
		}
	case <-time.After(time.Second):
		t.Fatal("download waited for the pending format check")
	}
}

func TestDownloadKeepsCompletedFormatCheck(t *testing.T) {
	j := &Job{url: "https://example.com/video", dir: t.TempDir()}
	key := keyOf(j.url, false)
	raw := filepath.Join(t.TempDir(), "raw.json")
	if err := os.WriteFile(raw, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	ttl := cfg.InfoTTL
	cfg.InfoTTL = time.Minute
	defer func() { cfg.InfoTTL = ttl }()
	infoCache[key] = &cacheEntry{t: time.Now(), raw: raw}
	defer delete(infoCache, key)

	path := rawFor(j)
	if err := os.Remove(raw); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "{}" {
		t.Fatalf("job lost its cached metadata after eviction: %q, %v", b, err)
	}
}
