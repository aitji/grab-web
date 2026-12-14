package main

import (
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

var (
	lastActive atomic.Int64
	asleep     atomic.Bool
	sleepMu    sync.Mutex
	sleepTimer *time.Timer
)

func touchActivity() {
	lastActive.Store(time.Now().UnixNano())
	if asleep.CompareAndSwap(true, false) {
		debug.SetGCPercent(100)
		say("awake")
	}
	armSleep(cfg.SleepAfter)
}

func armSleep(d time.Duration) {
	if cfg.SleepAfter <= 0 {
		return
	}
	sleepMu.Lock()
	defer sleepMu.Unlock()
	if sleepTimer == nil {
		sleepTimer = time.AfterFunc(d, trySleep)
	} else if !asleep.Load() {
		sleepTimer.Reset(d)
	}
}

func busyNow() bool {
	if atomic.LoadInt32(&sseCount) > 0 {
		return true
	}
	mu.Lock()
	defer mu.Unlock()
	if len(quickCommands) > 0 {
		return true
	}
	for _, j := range jobs {
		if j.status == "queued" || j.status == "running" || j.status == "ready" || j.inflight > 0 {
			return true
		}
	}
	return false
}

func trySleep() {
	idle := time.Since(time.Unix(0, lastActive.Load()))
	if idle < cfg.SleepAfter || busyNow() {
		armSleep(cfg.SleepAfter)
		return
	}
	cm.Lock()
	for k, e := range infoCache {
		dropRaw(e)
		delete(infoCache, k)
	}
	cm.Unlock()
	pm.Lock()
	peekCache = map[string]*peekEntry{}
	pm.Unlock()
	cookieMu.Lock()
	needCookies = map[string]bool{}
	cookieMu.Unlock()

	asleep.Store(true)
	debug.SetGCPercent(10)
	debug.FreeOSMemory()
	say("deep sleep (idle " + cfg.SleepAfter.String() + "), wakes on next request")
}

func initSleep() {
	if cfg.SleepAfter <= 0 {
		return
	}
	lastActive.Store(time.Now().UnixNano())
	armSleep(cfg.SleepAfter)
}
