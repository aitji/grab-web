;(() => {
    'use strict'
    const $ = (s, r = document) => r.querySelector(s)
    const $$ = (s, r = document) => [...r.querySelectorAll(s)]
    const RES = [4320, 2160, 1440, 1080, 720, 480, 360, 240, 144]
    const RES_TAG = { 4320: '8k', 2160: '4k', 1440: '2k' }
    const store = {
        get(k, d) {
            try {
                const v = JSON.parse(localStorage.getItem(k))
                return v == null ? d : v
            } catch {
                return d
            }
        },
        set(k, v) {
            try {
                localStorage.setItem(k, JSON.stringify(v))
            } catch {}
        },
    }

    function h(tag, attrs, ...kids) {
        const e = document.createElement(tag)
        for (const [k, v] of Object.entries(attrs || {})) {
            if (v == null || v === false) continue
            if (k === 'class') e.className = v
            else if (k.startsWith('on')) e.addEventListener(k.slice(2), v)
            else e.setAttribute(k, v === true ? '' : v)
        }
        for (const c of kids.flat())
            if (c != null) e.append(c.nodeType ? c : document.createTextNode(c))
        return e
    }
    const bytes = (n) => {
        if (n == null) return ''
        const u = ['B', 'KB', 'MB', 'GB']
        let i = 0
        while (n >= 1024 && i < 3) {
            n /= 1024
            i++
        }
        return (n >= 100 || i === 0 ? Math.round(n) : n.toFixed(1)) + ' ' + u[i]
    }
    const clock = (s) => {
        s = Math.max(0, Math.round(s))
        const m = Math.floor(s / 60),
            r = s % 60
        return m + ':' + String(r).padStart(2, '0')
    }
    const dur = (s) => {
        s = Math.round(s || 0)
        const hh = Math.floor(s / 3600),
            mm = Math.floor((s % 3600) / 60),
            ss = s % 60
        return hh
            ? `${hh}:${String(mm).padStart(2, '0')}:${String(ss).padStart(2, '0')}`
            : `${mm}:${String(ss).padStart(2, '0')}`
    }
    const post = async (url, body) => {
        const r = await fetch(url, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(body),
        })
        const j = await r.json().catch(() => ({}))
        if (!r.ok)
            throw new Error(j.error || 'request failed (' + r.status + ')')
        return j
    }

    const el = {
        url: $('#url'),
        check: $('#check'),
        preview: $('#preview'),
        msg: $('#msg'),
        go: $('#go'),
        res: $('#res-chips'),
        plWrap: $('#pl-wrap'),
        pl: $('#playlist'),
        plText: $('#pl-text'),
        queue: $('#queue'),
        queueWrap: $('#queue-wrap'),
        foot: $('#foot'),
    }
    const val = (n) => {
        const e = $(`input[name="${n}"]:checked`)
        return e ? e.value : ''
    }
    const txt = (n) => ($(`input[name="${n}"]`).value || '').trim()
    const flag = (n) => $(`input[name="${n}"]`).checked

    let info = null,
        peekInfo = null,
        checkedUrl = '',
        checkSeq = 0,
        loadTimer = 0,
        langList = []

    const toSec = (s) => {
        const p = String(s || '')
            .trim()
            .split(':')
            .map(Number)
        if (!p.length || p.some((x) => !isFinite(x))) return null
        return p.reduce((a, x) => a * 60 + x, 0)
    }
    const VRANK = { av01: 0, vp09: 1, hev1: 2, hvc1: 2, avc1: 3 }
    function pickVideo() {
        const lim = val('res') === 'best' || !val('res') ? 1e9 : +val('res')
        let c = info.vf.filter((f) => f.h <= lim)
        if (flag('h264')) {
            const a = c.filter((f) => f.c.startsWith('avc1'))
            if (a.length) c = a
        }
        if (!c.length) return null
        const top = Math.max(...c.map((f) => f.h))
        return c
            .filter((f) => f.h === top)
            .sort(
                (a, b) =>
                    (VRANK[a.c.slice(0, 4)] ?? 9) -
                        (VRANK[b.c.slice(0, 4)] ?? 9) || b.s - a.s,
            )[0]
    }
    function pickAudio() {
        const t = val('container') === 'webm' ? 'opus' : val('track'),
            want = t === 'm4a' ? 'mp4a' : t === 'opus' ? 'opus' : ''
        let all = info.af.slice()
        const lang = val('alang')
        if (lang) {
            const x = all.filter((f) => f.l === lang)
            if (x.length) all = x
        }
        const cap = { std: 140, low: 80 }[val('abr')]
        if (cap) {
            const x = all.filter((f) => f.b && f.b <= cap)
            if (x.length) all = x
        }
        all.sort((a, b) => b.s - a.s)
        return all.find((f) => want && f.c.startsWith(want)) || all[0] || null
    }
    const KBPS = { best: 245, good: 190, medium: 130, small: 65 }
    const GUESS_V = {
        4320: 20000,
        2160: 12000,
        1440: 6500,
        1080: 3000,
        720: 1500,
        480: 700,
        360: 400,
        240: 250,
        144: 120,
    }
    const guessV = (h) => {
        const k = Object.keys(GUESS_V)
            .map(Number)
            .sort((a, b) => a - b)
        return GUESS_V[k.find((x) => h <= x) || 4320]
    }
    function sizeFor(f, span, dur, isVideo) {
        if (f && f.s) return { n: f.s * (span / dur), guess: false }
        if (f && f.b) return { n: f.b * 125 * span, guess: true }
        const kbps = isVideo ? guessV(f ? f.h : 720) : 128
        return { n: kbps * 125 * span, guess: true }
    }
    function estimate() {
        if (
            !info ||
            info.kind !== 'video' ||
            !info.duration ||
            (el.pl.checked && !el.plWrap.hidden)
        )
            return null
        const mode = val('mode'),
            dur = info.duration
        const from = toSec(txt('from')) || 0,
            to = toSec(txt('to'))
        const span = Math.max(
            1,
            Math.min(to || dur, dur) - Math.min(from, dur - 1),
        )
        const parts = []
        let guess = false
        const add = (r) => {
            parts.push(r.n)
            if (r.guess) guess = true
        }
        if (mode === 'audio') {
            const f = val('afmt'),
                a = pickAudio()
            if (f === 'wav') add({ n: span * 176400, guess: false })
            else if (f === 'flac') add({ n: span * 118750, guess: false })
            else if (
                a &&
                a.s &&
                ((f === 'm4a' && a.c.startsWith('mp4a')) ||
                    (f === 'opus' && a.c === 'opus') ||
                    f === 'best')
            )
                add({ n: a.s * (span / dur), guess: false })
            else
                add({
                    n: span * (KBPS[val('aq')] || 245) * 125,
                    guess: true,
                })
        } else {
            const v = pickVideo()
            add(sizeFor(v || { h: +val('res') || 1080 }, span, dur, true))
            if (mode === 'av' || mode === 'split')
                add(sizeFor(pickAudio(), span, dur, false))
        }
        parts.guess = guess
        return parts
    }
    function updateEst() {
        const p = estimate()
        $('#est').hidden = !p
        if (!p) return
        const total = p.reduce((a, b) => a + b, 0)
        $('#est').replaceChildren(
            p.guess ? 'roughly ' : 'about ',
            h('b', null, bytes(total)),
            p.length > 1 && val('mode') === 'split'
                ? ` (${bytes(p[0])} + ${bytes(p[1])})`
                : '',
        )
    }

    function sync() {
        const mode = val('mode')
        $$('[data-for]').forEach((e) => {
            let hid = !e.dataset.for.split(' ').includes(mode)
            if (e.id === 'lang-wrap' && !langList.length) hid = true
            e.hidden = hid
        })
        $('#webm-hint').hidden = val('container') !== 'webm' || mode === 'audio'
        const lossless = ['flac', 'wav', 'alac', 'best'].includes(val('afmt'))
        $('#aq-wrap').hidden = mode !== 'audio' || lossless
        $('#sb-wrap').hidden = !flag('sponsor')
        saveOpts()
        updateEst()
    }
    const OPT_RADIOS = [
        'mode',
        'container',
        'afmt',
        'aq',
        'track',
        'abr',
        'res',
    ]
    const OPT_BOOLS = ['h264', 'meta', 'thumb', 'sponsor', 'subs']
    const sbList = () => $$('input[name="sb"]:checked').map((e) => e.value)
    function saveOpts() {
        const o = { langs: txt('langs'), sb: sbList() }
        OPT_RADIOS.forEach((n) => (o[n] = val(n)))
        OPT_BOOLS.forEach((n) => (o[n] = flag(n)))
        store.set('grab.opts', o)
    }
    function restoreOpts() {
        const o = store.get('grab.opts', {})
        OPT_RADIOS.forEach((n) => {
            if (n === 'res') return
            const e = $(`input[name="${n}"][value="${o[n]}"]`)
            if (e) e.checked = true
        })
        OPT_BOOLS.forEach((n) => {
            if (n in o) $(`input[name="${n}"]`).checked = !!o[n]
        })
        if (o.langs) $('input[name="langs"]').value = o.langs
        if (Array.isArray(o.sb))
            $$('input[name="sb"]').forEach((e) => {
                e.checked = o.sb.includes(e.value)
            })
        wantRes = o.res || 'best'
    }
    let wantRes = 'best'

    function buildRes(heights) {
        const top = heights && heights.length ? Math.max(...heights) : 2160
        const have = RES.filter((r) => r <= top)
        const list = [
            'best',
            ...(have.length ? have : RES.filter((r) => r <= 2160)),
        ]
        const keep =
            list.includes(String(wantRes)) || list.includes(+wantRes)
                ? String(wantRes)
                : 'best'
        el.res.replaceChildren(
            ...list.map((r) =>
                h(
                    'label',
                    { class: 'chip' },
                    h('input', {
                        type: 'radio',
                        name: 'res',
                        value: r,
                        checked: String(r) === keep,
                        onchange: () => {
                            wantRes = r
                            saveOpts()
                        },
                    }),
                    h(
                        'span',
                        null,
                        r === 'best'
                            ? 'best'
                            : r + 'p' + (RES_TAG[r] ? ' · ' + RES_TAG[r] : ''),
                    ),
                ),
            ),
        )
    }

    const langName = (c) => {
        try {
            return (
                new Intl.DisplayNames(['en'], { type: 'language' }).of(c) || c
            )
        } catch {
            return c
        }
    }
    function buildLang(list) {
        langList = list || []
        $('#lang-chips').replaceChildren(
            ...(langList.length ? ['', ...langList] : []).map((c, i) =>
                h(
                    'label',
                    { class: 'chip' },
                    h('input', {
                        type: 'radio',
                        name: 'alang',
                        value: c,
                        checked: i === 0,
                    }),
                    h('span', null, c ? langName(c) : 'default'),
                ),
            ),
        )
        sync()
    }

    const say = (t, ok) => {
        el.msg.hidden = !t
        el.msg.textContent = t || ''
        el.msg.className = 'msg' + (ok ? ' ok' : '')
    }
    const looksLikeUrl = (s) =>
        /^(https?:\/\/)?[\w-]+(\.[\w-]+)+\S*$/i.test(s.trim())

    function showPeek(p) {
        peekInfo = p
        const t0 = Date.now()
        const load = h('div', { class: 'pv-load' }, 'loading formats...')
        clearInterval(loadTimer)
        loadTimer = setInterval(() => {
            load.textContent =
                'loading formats... ' +
                Math.round((Date.now() - t0) / 1000) +
                's'
        }, 1000)
        el.preview.replaceChildren(
            p.thumbnail
                ? h('img', {
                      src: p.thumbnail,
                      alt: '',
                      referrerpolicy: 'no-referrer',
                      onerror: (e) => (e.target.style.visibility = 'hidden'),
                  })
                : h('div', { class: 'thumb' }),
            h(
                'div',
                { style: 'min-width:0' },
                h('div', { class: 'pv-title' }, p.title || 'untitled'),
                h('div', { class: 'pv-sub' }, p.uploader || ''),
                load,
            ),
        )
    }

    async function checkLink() {
        const url = el.url.value.trim()
        if (!url) return say('paste a link first')
        if (!looksLikeUrl(url)) return say("that doesn't look like a link")
        say('')
        checkedUrl = url
        info = null
        peekInfo = null
        const seq = ++checkSeq
        clearInterval(loadTimer)
        el.preview.hidden = false
        el.preview.replaceChildren(
            h('div', { class: 'thumb skeleton-line' }),
            h(
                'div',
                { style: 'flex:1' },
                h('div', { class: 'skeleton-line' }),
                h('div', { class: 'skeleton-line', style: 'width:60%' }),
            ),
        )
        el.check.disabled = true
        post('/api/peek', { url })
            .then((p) => {
                if (seq === checkSeq && !info && p && p.title) showPeek(p)
            })
            .catch(() => {})
        try {
            const r = await post('/api/info', { url, playlist: el.pl.checked })
            if (seq !== checkSeq) return
            info = r
            showInfo()
        } catch (e) {
            if (seq !== checkSeq) return
            if (!peekInfo) el.preview.hidden = true
            say(e.message)
        } finally {
            if (seq === checkSeq) {
                clearInterval(loadTimer)
                el.check.disabled = false
            }
        }
    }

    function showInfo() {
        const i = info
        const sub =
            i.kind === 'playlist'
                ? `playlist · ${i.count} video${i.count === 1 ? '' : 's'}${i.count > i.max ? ` (first ${i.max})` : ''}`
                : [
                      i.uploader,
                      i.duration ? dur(i.duration) : null,
                      i.live ? 'LIVE' : null,
                  ]
                      .filter(Boolean)
                      .join(' · ')
        el.preview.replaceChildren(
            i.thumbnail
                ? h('img', {
                      src: i.thumbnail,
                      alt: '',
                      referrerpolicy: 'no-referrer',
                      onerror: (e) => (e.target.style.visibility = 'hidden'),
                  })
                : h('div', { class: 'thumb' }),
            h(
                'div',
                { style: 'min-width:0' },
                h('div', { class: 'pv-title' }, i.title || 'untitled'),
                h('div', { class: 'pv-sub' }, sub),
            ),
        )
        el.plWrap.hidden = !(i.hasList && !i.listOnly)
        if (i.listOnly) el.pl.checked = true
        el.plText.textContent = i.listOnly
            ? 'this link is a playlist, every video will be grabbed'
            : 'grab the whole playlist, not just this video'
        buildRes(i.kind === 'video' ? i.heights : null)
        buildLang(i.kind === 'video' ? i.langs : [])
        updateEst()
        if (i.live)
            say('this looks like a live stream, it may not finish', false)
    }

    const jobs = new Map()
    const saved = () =>
        store.set(
            'grab.jobs',
            [...jobs.values()].map((j) => j.meta),
        )

    function addJob(meta, fresh) {
        if (jobs.has(meta.id)) return
        const J = {
            meta,
            snap: null,
            sig: '',
            until: null,
            seen: false,
            anim: newAnim(),
        }
        const bar = h('i'),
            stage = h('span'),
            nums = h('span'),
            actions = h('div', { class: 'job-actions' }),
            clean = h('div', { class: 'job-clean' })
        J.ui = { bar, stage, nums, actions, clean }
        J.card = h(
            'article',
            { class: 'card job' },
            h(
                'div',
                { class: 'job-top' },
                meta.thumb
                    ? h('img', {
                          class: 'thumb',
                          src: meta.thumb,
                          alt: '',
                          referrerpolicy: 'no-referrer',
                          onerror: (e) => e.target.remove(),
                      })
                    : null,
                h(
                    'div',
                    { class: 'job-meta' },
                    h('div', { class: 'job-title' }, meta.title),
                    h('div', { class: 'job-sub' }, meta.sub),
                ),
                h(
                    'button',
                    {
                        class: 'x',
                        title: 'remove',
                        type: 'button',
                        onclick: () => dismiss(J, true),
                    },
                    '×',
                ),
            ),
            h('div', { class: 'bar' }, bar),
            h('div', { class: 'job-line' }, stage, nums),
            actions,
            clean,
        )
        jobs.set(meta.id, J)
        el.queue.prepend(J.card)
        el.queueWrap.hidden = false
        saved()
        if (fresh)
            J.card.scrollIntoView({ behavior: 'smooth', block: 'nearest' })
        reconnect()
    }

    async function dismiss(J, remote) {
        if (remote)
            fetch(`/api/jobs/${J.meta.id}`, { method: 'DELETE' }).catch(
                () => {},
            )
        J.card.remove()
        jobs.delete(J.meta.id)
        saved()
        el.queueWrap.hidden = jobs.size === 0
        reconnect()
    }

    function newAnim() {
        const t = performance.now()
        return {
            shown: 0,
            target: 0,
            tAt: t,
            rate: 0,
            samples: [],
            etaAt: null,
            spd: null,
            phase: 'queued',
            phaseAt: t,
            last: t,
        }
    }
    function feed(a, s, now) {
        if (s.phase !== a.phase) {
            if (a.phase === 'dl') {
                a.samples = []
                a.rate = 0
            }
            a.phase = s.phase
            a.phaseAt = now
        }
        if (s.phase !== 'dl') {
            a.etaAt = null
            a.spd = null
            return
        }
        a.samples.push([now, s.pct])
        while (a.samples.length > 2 && now - a.samples[0][0] > 5000)
            a.samples.shift()
        const f = a.samples[0],
            l = a.samples[a.samples.length - 1]
        if (l[0] - f[0] > 400) {
            const inst = (l[1] - f[1]) / ((l[0] - f[0]) / 1000)
            a.rate = a.rate ? a.rate * 0.5 + inst * 0.5 : inst
        }
        a.target = s.pct
        a.tAt = now
        if (s.speed) a.spd = a.spd ? a.spd * 0.7 + s.speed * 0.3 : s.speed
        const rem = a.rate > 0.01 ? (96 - s.pct) / a.rate : s.eta
        if (rem != null && isFinite(rem)) {
            const fin = Date.now() + rem * 1000
            a.etaAt = a.etaAt == null ? fin : a.etaAt * 0.85 + fin * 0.15
        }
    }
    function step(a, status, now) {
        const dt = Math.max(0, (now - a.last) / 1000)
        a.last = now
        if (status === 'error' || status === 'gone' || status === 'expired')
            return
        let goal = 0,
            tau = 0.35
        if (status === 'ready') {
            goal = 100
            tau = 0.15
        } else if (a.phase === 'dl') {
            goal = Math.min(
                96,
                a.target + a.rate * Math.min(2, (now - a.tAt) / 1000),
            )
        } else if (a.phase === 'post') {
            goal = 96 + 3 * (1 - Math.exp(-(now - a.phaseAt) / 8000))
        } else if (a.phase === 'prep') {
            goal = 4 * (1 - Math.exp(-(now - a.phaseAt) / 6000))
        }
        a.shown = Math.max(
            a.shown,
            a.shown + (goal - a.shown) * (1 - Math.exp(-dt / tau)),
        )
    }
    function paint(J) {
        const s = J.snap,
            a = J.anim,
            u = J.ui
        if (!s) return
        const live = s.status === 'queued' || s.status === 'running'
        u.bar.style.transform = `scaleX(${(s.status === 'ready' ? 100 : a.shown) / 100})`
        u.bar.parentNode.classList.toggle('busy', live && a.phase !== 'dl')
        let left = s.stage,
            right = ''
        if (s.status === 'queued') left = 'waiting for a free slot...'
        else if (s.status === 'running') {
            if (s.n > 1 && s.stage === 'downloading')
                left += ` ${s.item}/${s.n}`
            right = [
                a.spd ? bytes(a.spd) + '/s' : '',
                a.etaAt != null
                    ? 'eta ' + clock((a.etaAt - Date.now()) / 1000)
                    : '',
                Math.floor(a.shown) + '%',
            ]
                .filter(Boolean)
                .join(' · ')
        } else if (s.status === 'ready') left = 'ready'
        else if (s.status === 'error') left = ''
        else if (s.status === 'expired' || s.status === 'gone')
            left = 'removed from the server'
        const key = s.status === 'error' ? 'e|' + (s.error || '') : left
        if (key !== J.leftKey) {
            J.leftKey = key
            u.stage.replaceChildren(
                s.status === 'error'
                    ? h('span', { class: 'err' }, s.error || 'failed')
                    : left,
            )
        }
        if (right !== u.nums.textContent) u.nums.textContent = right
    }
    let raf = 0
    function loop(now) {
        raf = 0
        let again = false
        for (const J of jobs.values()) {
            const s = J.snap
            if (!s) continue
            step(J.anim, s.status, now)
            paint(J)
            if (
                s.status === 'queued' ||
                s.status === 'running' ||
                (s.status === 'ready' && J.anim.shown < 99.8)
            )
                again = true
        }
        if (again) raf = requestAnimationFrame(loop)
    }
    const kick = () => {
        if (!raf) raf = requestAnimationFrame(loop)
    }

    function render(J) {
        const s = J.snap,
            u = J.ui
        J.card.className = 'card job ' + (s.status || '')
        J.until = s.expiresIn != null ? Date.now() + s.expiresIn * 1000 : null
        paint(J)

        const sig = [
            s.status,
            s.files.map((f) => (f.done ? 1 : 0)).join(''),
        ].join('|')
        if (sig === J.sig) return
        J.sig = sig
        const acts = []
        if (s.status === 'queued' || s.status === 'running') {
            acts.push(
                h(
                    'button',
                    {
                        class: 'btn',
                        type: 'button',
                        onclick: () => dismiss(J, true),
                    },
                    'cancel',
                ),
            )
        } else if (s.status === 'ready') {
            for (const f of s.files)
                acts.push(
                    h(
                        'a',
                        {
                            class: 'btn btn-accent' + (f.done ? ' done' : ''),
                            href: f.url,
                            download: f.name,
                        },
                        h('span', null, f.name),
                        h('span', { class: 'faint' }, bytes(f.size)),
                    ),
                )
            if (s.zip)
                acts.push(
                    h(
                        'a',
                        { class: 'btn', href: s.zip, download: '' },
                        'all as .zip',
                    ),
                )
            acts.push(
                h(
                    'button',
                    {
                        class: 'btn',
                        type: 'button',
                        onclick: () => dismiss(J, true),
                    },
                    'delete now',
                ),
            )
        } else {
            acts.push(
                h(
                    'button',
                    {
                        class: 'btn',
                        type: 'button',
                        onclick: () => dismiss(J, false),
                    },
                    'dismiss',
                ),
            )
        }
        u.actions.replaceChildren(...acts)
    }

    function onSnap(id, s) {
        const J = jobs.get(id)
        if (!J) return
        if (s && s.missing) s = null
        const first = !J.seen
        J.seen = true
        if (!s || (first && ['expired', 'gone', 'error'].includes(s.status)))
            return dismiss(J, false)
        J.snap = s
        feed(J.anim, s, performance.now())
        render(J)
        kick()
    }

    let es = null,
        esKey = '',
        lastMsg = 0,
        usePoll = typeof EventSource === 'undefined',
        pollTimer = null,
        rt = null
    const closeES = () => {
        if (es) es.close()
        es = null
        esKey = ''
    }
    function connect() {
        const ids = [...jobs.keys()].sort()
        if (!ids.length) {
            closeES()
            return
        }
        if (usePoll) {
            clearTimeout(pollTimer)
            pollTimer = setTimeout(poll, 0)
            return
        }
        const key = ids.join(',')
        if (es && key === esKey) return
        closeES()
        esKey = key
        lastMsg = Date.now()
        const src = (es = new EventSource('/api/events?ids=' + key))
        let hello = false
        const helloT = setTimeout(() => {
            if (!hello && es === src) {
                closeES()
                usePoll = true
                connect()
            }
        }, 5000)
        src.addEventListener('hello', () => {
            hello = true
            clearTimeout(helloT)
            lastMsg = Date.now()
        })
        src.addEventListener('ping', () => (lastMsg = Date.now()))
        src.addEventListener('job', (e) => {
            lastMsg = Date.now()
            try {
                const v = JSON.parse(e.data)
                onSnap(v.id, v)
            } catch {}
        })
    }
    const reconnect = () => {
        clearTimeout(rt)
        rt = setTimeout(connect, 50)
    }
    setInterval(() => {
        if (es && Date.now() - lastMsg > 25000) {
            closeES()
            connect()
        }
    }, 5000)
    document.addEventListener('visibilitychange', () => {
        if (!document.hidden) {
            if (es && Date.now() - lastMsg > 15000) {
                closeES()
                connect()
            }
            kick()
        }
    })

    async function poll() {
        const ids = [...jobs.keys()]
        if (!usePoll || !ids.length) return
        let data = null
        try {
            data = await (
                await fetch('/api/status?ids=' + ids.join(','))
            ).json()
        } catch {
            pollTimer = setTimeout(poll, 3000)
            return
        }
        let busy = false
        for (const id of ids) {
            onSnap(id, data[id])
            const s = data[id]
            if (s && (s.status === 'queued' || s.status === 'running'))
                busy = true
        }
        pollTimer = setTimeout(poll, busy ? 1000 : 4000)
    }
    const tickClean = () => {
        for (const J of jobs.values()) {
            const s = J.snap
            if (!s || s.status !== 'ready') {
                J.ui.clean.textContent = ''
                continue
            }
            const all = s.files.length && s.files.every((f) => f.done)
            J.ui.clean.textContent =
                J.until == null
                    ? 'downloading...'
                    : (all
                          ? 'delivered, cleaning up in '
                          : 'auto-deletes in ') +
                      clock((J.until - Date.now()) / 1000)
        }
    }
    setInterval(tickClean, 1000)

    async function submit() {
        const url = el.url.value.trim()
        if (!url) return say('paste a link first')
        if (!looksLikeUrl(url)) return say("that doesn't look like a link")
        say('')
        el.go.disabled = true
        const mode = val('mode')
        const body = {
            url,
            mode,
            res: val('res') || 'best',
            container: val('container'),
            h264: flag('h264'),
            afmt: val('afmt'),
            aq: val('aq'),
            track: val('track'),
            abr: val('abr'),
            alang: val('alang'),
            est: (() => {
                const p = estimate()
                return p ? Array.from(p).map(Math.round) : []
            })(),
            name: txt('name'),
            from: txt('from'),
            to: txt('to'),
            meta: flag('meta'),
            thumb: flag('thumb'),
            sb: flag('sponsor') ? sbList() : [],
            subs: flag('subs') && mode === 'av',
            langs: txt('langs') || 'en',
            playlist:
                (el.pl.checked && !el.plWrap.hidden) ||
                !!(info && info.listOnly),
        }
        const pv = checkedUrl === url ? info || peekInfo : null
        const fresh = !!pv
        try {
            const { id } = await post('/api/jobs', body)
            const label = {
                av: 'video + audio',
                audio: body.afmt,
                video: 'video only',
                split: 'video + audio files',
            }[mode]
            const q =
                mode === 'audio'
                    ? ['flac', 'wav'].includes(body.afmt)
                        ? ''
                        : body.aq
                    : body.res === 'best'
                      ? 'best'
                      : body.res + 'p'
            addJob(
                {
                    id,
                    at: Date.now(),
                    thumb: fresh ? pv.thumbnail : null,
                    title: fresh
                        ? pv.title || url
                        : url.replace(/^https?:\/\//, ''),
                    sub: [label, q, body.playlist ? 'playlist' : '']
                        .filter(Boolean)
                        .join(' · '),
                },
                true,
            )
        } catch (e) {
            say(e.message)
        } finally {
            el.go.disabled = false
        }
    }

    el.check.addEventListener('click', checkLink)
    el.go.addEventListener('click', submit)
    el.url.addEventListener('keydown', (e) => {
        if (e.key === 'Enter') {
            e.preventDefault()
            checkLink()
        }
    })
    el.url.addEventListener('paste', () =>
        setTimeout(() => {
            if (looksLikeUrl(el.url.value)) checkLink()
        }, 30),
    )
    el.url.addEventListener('input', () => {
        if (el.url.value.trim() !== checkedUrl) {
            checkSeq++
            clearInterval(loadTimer)
            el.check.disabled = false
            peekInfo = null
            buildLang([])
            info = null
            el.preview.hidden = true
            el.plWrap.hidden = true
            say('')
            buildRes(null)
            updateEst()
        }
    })
    $('#panel').addEventListener('change', sync)
    $('#panel').addEventListener('input', (e) => {
        if (e.target.name === 'langs') saveOpts()
        updateEst()
    })

    restoreOpts()
    buildRes(null)
    sync()
    for (const m of store.get('grab.jobs', [])) addJob(m, false)

    fetch('/api/config')
        .then((r) => r.json())
        .then((c) => {
            el.foot.textContent = c.ffmpeg
                ? 'yt-dlp ' + c.ytdlp
                : 'ffmpeg missing'
        })
        .catch(() => {
            el.foot.textContent = 'server unreachable'
        })
})()
