'use strict'

const http = require('http'),
    fs = require('fs'),
    path = require('path'),
    os = require('os'),
    net = require('net'),
    crypto = require('crypto')
const { spawn, spawnSync } = require('child_process')
const env = process.env

const CFG = {
    port: +env.PORT || 8787,
    host: env.HOST || '0.0.0.0',
    work: env.WORK_DIR || path.join(os.tmpdir(), 'grabpy'),
    ytdlp: env.YTDLP || 'yt-dlp',
    cookies: env.COOKIES_FILE || path.join(os.homedir(), 'cookies.txt'),
    client: env.PLAYER_CLIENT || 'web_embedded',
    token: env.TOKEN || '',
    anySite: (env.ANY_SITE ?? '1') === '1',
    anyIp: (env.ALLOW_ANY_IP ?? '1') === '1',
    concurrent: +env.MAX_CONCURRENT || 2,
    fragments: Math.max(1, +env.FRAGMENTS || 4),
    maxLive: +env.MAX_JOBS || 25,
    maxPlaylist: +env.MAX_PLAYLIST || 50,
    ttl: (+env.TTL_MIN || 15) * 60e3,
    grace: (+env.GRACE_SEC || 90) * 1e3,
    jobTimeout: (+env.JOB_TIMEOUT_MIN || 90) * 60e3,
    infoTtl: (+env.INFO_TTL_MIN || 10) * 60e3,
    maxSse: +env.MAX_SSE || 20,
}

const say = (...a) => console.log(' ', ...a)
const warn = (...a) => console.log('  [!]', ...a)

const has = (cmd, args = ['-version']) => {
    const r = spawnSync(cmd, args, { encoding: 'utf8' })
    return r.error ? null : (r.stdout || r.stderr || '').split('\n')[0].trim()
}
const YTDLP_V = has(CFG.ytdlp, ['--version'])
const FFMPEG_V = has('ffmpeg')
const HAS_ZIP = !!has('zip', ['-v'])
{
    const missing = []
    if (!YTDLP_V) missing.push('yt-dlp')
    if (!FFMPEG_V) missing.push('ffmpeg')
    if (missing.length) {
        warn('Missing: ' + missing.join(' '))
        say('Termux : pkg install ' + missing.join(' '))
        say('Debian : sudo apt install ffmpeg && pipx install yt-dlp')
        process.exit(1)
    }
}

fs.rmSync(CFG.work, { recursive: true, force: true })
fs.mkdirSync(CFG.work, { recursive: true, mode: 0o700 })

const MIME = {
    '.html': 'text/html; charset=utf-8',
    '.css': 'text/css; charset=utf-8',
    '.js': 'text/javascript; charset=utf-8',
    '.svg': 'image/svg+xml',
    '.json': 'application/json',
    '.mp4': 'video/mp4',
    '.mkv': 'video/x-matroska',
    '.webm': 'video/webm',
    '.m4a': 'audio/mp4',
    '.mp3': 'audio/mpeg',
    '.opus': 'audio/ogg',
    '.aac': 'audio/aac',
    '.ogg': 'audio/ogg',
    '.flac': 'audio/flac',
    '.wav': 'audio/wav',
    '.zip': 'application/zip',
}

const send = (
    res,
    code,
    body,
    type = 'text/plain; charset=utf-8',
    extra = {},
) => {
    res.writeHead(code, {
        'Content-Type': type,
        'Cache-Control': 'no-store',
        'X-Content-Type-Options': 'nosniff',
        ...extra,
    })
    res.end(body)
}
const json = (res, code, obj) =>
    send(res, code, JSON.stringify(obj), 'application/json')
const readBody = (req, limit = 16 * 1024) =>
    new Promise((ok, no) => {
        let s = ''
        req.on('data', (d) => {
            s += d
            if (s.length > limit) {
                no(new Error('body too large'))
                req.destroy()
            }
        })
        req.on('end', () => {
            try {
                ok(s ? JSON.parse(s) : {})
            } catch {
                no(new Error('bad json'))
            }
        })
        req.on('error', no)
    })

const safeEq = (a, b) => {
    const A = Buffer.from(String(a)),
        B = Buffer.from(String(b))
    return A.length === B.length && crypto.timingSafeEqual(A, B)
}

function privateIp(raw) {
    const ip = String(raw || '')
        .replace(/^::ffff:/i, '')
        .split('%')[0]
        .toLowerCase()
    if (ip === '::1') return true
    if (net.isIPv4(ip)) {
        const [a, b] = ip.split('.').map(Number)
        return (
            a === 127 ||
            a === 10 ||
            (a === 172 && b >= 16 && b <= 31) ||
            (a === 192 && b === 168) ||
            (a === 100 && b >= 64 && b <= 127) ||
            (a === 169 && b === 254)
        )
    }
    return ip.startsWith('fe80:') || ip.startsWith('fc') || ip.startsWith('fd')
}

const YT_HOST = /(^|\.)(youtube\.com|youtu\.be|youtube-nocookie\.com)$/i
function parseUrl(raw) {
    let s = String(raw || '').trim()
    if (!s || s.length > 2000) return null
    if (!/^[a-z]+:\/\//i.test(s)) s = 'https://' + s

    let u
    try {
        u = new URL(s)
    } catch {
        return null
    }

    if (!/^https?:$/.test(u.protocol)) return null
    if (!CFG.anySite && !YT_HOST.test(u.hostname)) return null
    const hasList = u.searchParams.has('list')
    const hasVideo =
        u.searchParams.has('v') ||
        (/(^|\.)youtu\.be$/i.test(u.hostname) && u.pathname.length > 1) ||
        /^\/(shorts|live|embed)\//.test(u.pathname)
    let yt = null
    if (YT_HOST.test(u.hostname)) {
        const m = /^\/(?:shorts|live|embed|v)\/([\w-]{11})/.exec(u.pathname)
        yt =
            u.searchParams.get('v') ||
            (/(^|\.)youtu\.be$/i.test(u.hostname)
                ? u.pathname.slice(1).split('/')[0]
                : '') ||
            (m && m[1]) ||
            null
        if (yt && !/^[\w-]{11}$/.test(yt)) yt = null
    }
    return {
        href: u.href,
        hasList,
        listOnly: hasList && !hasVideo,
        yt,
    }
}

const errLines = (text) =>
    String(text || '')
        .split('\n')
        .map((x) => x.trim())
        .filter((x) => /^ERROR:/i.test(x))
const cleanErr = (l) =>
    l.replace(/^ERROR:\s*(\[[^\]]+\]\s*[\w-]*:?\s*)?/i, '').slice(0, 300)
const lastError = (text) => {
    const l = errLines(text).pop()
    return l ? cleanErr(l) : ''
}

const FATAL = [
    [
        /sign in to confirm|not a bot/i,
        'youtube wants a login (bot check). put a cookies.txt in ~/cookies.txt and try again',
    ],
    [
        /confirm your age|age-restricted|inappropriate for some users/i,
        'age-restricted video, needs a cookies.txt from a logged-in account',
    ],
    [
        /private video|members-only|members only|join this channel/i,
        'this video is private or members-only',
    ],
    [
        /not available in your country|geo.?restrict|blocked.*(country|region)/i,
        'this video is blocked in your region',
    ],
    [
        /premieres in|live event will begin|will begin in/i,
        "this video hasn't started yet (premiere / scheduled live)",
    ],
    [
        /video unavailable|not available|has been removed|terminated|no longer available|does not exist|copyright/i,
        'this video is unavailable (removed, private or blocked)',
    ],
    [
        /unsupported url|not a valid url|no suitable extractor/i,
        "that link isn't supported",
    ],
    [/no space left|ENOSPC|disk quota/i, 'storage is full, free some space'],
    [
        /permission denied|EACCES|read-only file system/i,
        'no permission to write in the work folder',
    ],
    [
        /ffmpeg.*(not found|not installed)|ffprobe.*not found|ENOENT.*(ffmpeg|yt-dlp)|spawn .* ENOENT/i,
        'yt-dlp / ffmpeg could not start (pkg install yt-dlp ffmpeg)',
    ],
]

const SOFT = [
    [
        /requested format.*not available/i,
        'no stream matches those options, try another quality / format',
        true,
    ],
    [
        /too many requests|HTTP Error 429/i,
        'rate limited by the site, wait a few minutes and retry',
    ],
    [
        /HTTP Error 403|forbidden/i,
        'the site refused the download (403), retry or add a cookies.txt',
    ],
    [
        /network is unreachable|name or service not known|getaddrinfo|temporary failure in name resolution|no address associated/i,
        'no internet connection',
    ],
    [
        /unable to extract|nsig|n.?challenge|signature|please report/i,
        'youtube changed something, update yt-dlp (pip install -U yt-dlp)',
    ],
    [
        /did not get any data blocks|fragment|\[Errno 2\]|incompleteread|connection (reset|aborted|broken)|timed? ?out|HTTP Error 5\d\d|unable to download (video|webpage)|transporterror|ssl|eof occurred/i,
        'the stream kept dropping pieces (flaky connection or the site throttled us)',
    ],
]
function explain(text) {
    const t = String(text || '')
    for (const [re, msg] of FATAL) if (re.test(t)) return { msg, retry: false }
    for (const [re, msg, loose] of SOFT)
        if (re.test(t)) return { msg, retry: true, loose: !!loose }
    const last =
        t
            .split('\n')
            .filter((x) => x.trim())
            .pop() || ''
    return { msg: last.trim().slice(0, 300), retry: true }
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
const killTree = (p, sig = 'SIGTERM') => {
    if (!p) return
    try {
        process.kill(-p.pid, sig)
    } catch {
        try {
            p.kill(sig)
        } catch {}
    }
}

const JUNK = /\.(part|ytdl|temp|tmp)$|\.part-Frag\d+|\.ytdl$/i
const hasCookies = () => fs.existsSync(CFG.cookies)
const NEEDS_LOGIN =
    /sign in to confirm|not a bot|confirm your age|age-restricted|inappropriate for some users|private video|members-only|members only|join this channel|login required|log in|authentication/i
const needCookies = new Set()

function baseArgs(dir, prof = {}) {
    const a = []
    if (prof.cookies && hasCookies()) {
        const t = path.join(dir, '.cookies.txt')
        try {
            fs.copyFileSync(CFG.cookies, t)
            a.push('--cookies', t)
        } catch {}
    }
    a.push(
        '--extractor-args',
        `youtube:player_client=${prof.client || CFG.client}`,
        '--no-colors',
        '--socket-timeout',
        '30',
        '--retries',
        '10',
        '--extractor-retries',
        '3',
    )
    return a
}

const keyOf = (href, playlist) => href + '|' + (playlist ? 1 : 0)
const rawFile = (key) =>
    path.join(
        CFG.work,
        'raw-' +
            crypto.createHash('sha1').update(key).digest('hex').slice(0, 16) +
            '.json',
    )

function info(u, playlist, cookies = false) {
    return new Promise((ok, no) => {
        const dir = fs.mkdtempSync(path.join(CFG.work, 'i-'))
        const args = [
            ...baseArgs(dir, { cookies }),
            '--no-warnings',
            '-J',
            ...(playlist
                ? ['--flat-playlist', '--yes-playlist']
                : ['--no-playlist']),
            '--',
            u.href,
        ]
        const p = spawn(CFG.ytdlp, args, {
            stdio: ['ignore', 'pipe', 'pipe'],
        })
        let out = '',
            err = ''
        let timedOut = false
        const t = setTimeout(() => {
            timedOut = true
            p.kill('SIGKILL')
        }, 60e3)
        p.stdout.on('data', (d) => {
            out += d
            if (out.length > 40e6) p.kill('SIGKILL')
        })
        p.stderr.on('data', (d) => {
            err += d
        })
        p.on('error', (e) => {
            clearTimeout(t)
            no(e)
        })
        p.on('close', (code) => {
            clearTimeout(t)
            fs.rm(dir, { recursive: true, force: true }, () => {})
            if (code !== 0) {
                const x = explain(errLines(err).map(cleanErr).join('\n'))
                const e = new Error(
                    timedOut
                        ? 'timed out reading that link (slow or blocked)'
                        : x.msg || 'could not read that link',
                )
                e.retry = timedOut || x.retry
                e.login = NEEDS_LOGIN.test(errLines(err).join('\n'))
                return no(e)
            }
            let v
            try {
                v = shape(JSON.parse(out), u)
            } catch {
                return no(new Error('unexpected yt-dlp output'))
            }
            if (v.kind !== 'video') return ok({ v, raw: null })
            const f = rawFile(keyOf(u.href, playlist))
            fs.writeFile(f, out, (e) => ok({ v, raw: e ? null : f }))
        })
    })
}

async function infoRetry(u, playlist) {
    const withC = needCookies.has(u.href)
    try {
        return await info(u, playlist, withC)
    } catch (e) {
        if (e.login && !withC && hasCookies()) {
            needCookies.add(u.href)
            return info(u, playlist, true)
        }
        if (e.retry === false) {
            if (e.login && withC)
                e.message += ' (cookies.txt was used, it may be expired)'
            throw e
        }
        await sleep(1200)
        return info(u, playlist, withC)
    }
}

const infoCache = new Map()
const flights = new Map()
const dropRaw = (e) => e && e.raw && fs.rm(e.raw, { force: true }, () => {})
function putInfo(key, r) {
    dropRaw(infoCache.get(key))
    infoCache.delete(key)
    infoCache.set(key, { t: Date.now(), v: r.v, raw: r.raw })
    wakeHk()
    while (infoCache.size > 30) {
        const k = infoCache.keys().next().value
        dropRaw(infoCache.get(k))
        infoCache.delete(k)
    }
}
function cachedInfo(u, playlist) {
    const key = keyOf(u.href, playlist)
    const hit = infoCache.get(key)
    if (hit && Date.now() - hit.t < CFG.infoTtl) return Promise.resolve(hit.v)
    let f = flights.get(key)
    if (!f) {
        f = infoRetry(u, playlist)
            .then((r) => {
                putInfo(key, r)
                return r.v
            })
            .finally(() => flights.delete(key))
        flights.set(key, f)
    }
    return f
}

const peekCache = new Map()
async function peek(u) {
    if (!u.yt || typeof fetch !== 'function') return null
    const hit = peekCache.get(u.yt)
    if (hit && Date.now() - hit.t < 3600e3) return hit.v
    let v = null
    try {
        const r = await fetch(
            'https://www.youtube.com/oembed?format=json&url=' +
                encodeURIComponent('https://www.youtube.com/watch?v=' + u.yt),
            { signal: AbortSignal.timeout(5000) },
        )
        if (r.ok) {
            const j = await r.json()
            v = {
                title: j.title || null,
                uploader: j.author_name || null,
                thumbnail: `https://i.ytimg.com/vi/${u.yt}/mqdefault.jpg`,
            }
        }
    } catch {}
    peekCache.set(u.yt, { t: Date.now(), v })
    if (peekCache.size > 200) peekCache.delete(peekCache.keys().next().value)
    return v
}

async function rawFor(j) {
    if (j.playlist) return null
    const key = keyOf(j.url, false)
    let hit = infoCache.get(key)
    if (!(hit && hit.raw && Date.now() - hit.t < CFG.infoTtl)) {
        const f = flights.get(key)
        if (!f) return null
        j.stage = 'reading video page'
        try {
            await f
        } catch {
            return null
        }
        hit = infoCache.get(key)
    }
    if (!hit || !hit.raw) return null
    const dst = path.join(j.dir, '.info.json')
    try {
        await fs.promises.copyFile(hit.raw, dst)
        return dst
    } catch {
        return null
    }
}
const thumbOf = (e) =>
    (e &&
        (e.thumbnail ||
            (e.thumbnails &&
                e.thumbnails.length &&
                e.thumbnails[e.thumbnails.length - 1].url))) ||
    null
const codecOf = (c) => (c && c !== 'none' ? String(c).split('.')[0] : '')
function shape(j, u) {
    const base = {
        hasList: u.hasList,
        listOnly: u.listOnly,
    }
    if (j._type === 'playlist') {
        const e = (j.entries || []).filter(Boolean)
        return {
            ...base,
            kind: 'playlist',
            title: j.title,
            uploader: j.uploader || j.channel || null,
            count: e.length,
            max: CFG.maxPlaylist,
            thumbnail: thumbOf(e[0]),
        }
    }
    const dur = j.duration || 0
    const sizeOf = (f) =>
        f.filesize ||
        f.filesize_approx ||
        (f.tbr && dur ? Math.round(f.tbr * 125 * dur) : 0)
    const all = (j.formats || [])
        .filter((f) => f.ext !== 'mhtml')
        .map((f) => ({
            h: f.height || 0,
            r: f.fps || 0,
            v: codecOf(f.vcodec),
            a: codecOf(f.acodec),
            s: sizeOf(f),
            b: f.tbr || f.vbr || f.abr || 0,
            l: String(f.language || '')
                .split(/[-_]/)[0]
                .toLowerCase(),
        }))
    const heights = [
        ...new Set(all.filter((f) => f.v && f.h).map((f) => f.h)),
    ].sort((a, b) => b - a)
    const vf = all
        .filter((f) => f.v && !f.a && f.h)
        .map((f) => ({
            h: f.h,
            r: f.r,
            c: f.v,
            s: f.s,
            b: f.b,
        }))
    const af = all
        .filter((f) => f.a && !f.v)
        .map((f) => ({
            c: f.a,
            s: f.s,
            b: f.b,
            l: f.l,
        }))
    const langs = [...new Set(af.map((f) => f.l).filter(Boolean))]
    return {
        ...base,
        kind: 'video',
        id: j.id || null,
        date: j.upload_date || null,
        title: j.title,
        uploader: j.uploader || j.channel || null,
        duration: j.duration || null,
        thumbnail: j.thumbnail || null,
        heights,
        vf,
        af,
        langs: langs.length > 1 ? langs : [],
        live: !!j.is_live,
    }
}

const jobs = new Map()
let running = 0
const SB = [
    'sponsor',
    'selfpromo',
    'interaction',
    'intro',
    'outro',
    'preview',
    'filler',
    'music_offtopic',
]
const RES = [4320, 2160, 1440, 1080, 720, 480, 360, 240, 144]
const cleanName = (s) =>
    String(s || '')
        .replace(/[\x00-\x1f\x7f/\\:*?"<>|]/g, '_')
        .replace(/^\.+/, '')
        .trim()
        .slice(0, 150)
        .replace(/%/g, '%%')
const cleanTime = (s) =>
    /^\d{1,2}(:\d{1,2}){0,2}(\.\d+)?$/.test(String(s || '').trim())
        ? String(s).trim()
        : ''

function parseOpts(b) {
    const pick = (v, list, d) => (list.includes(v) ? v : d)
    const o = {
        mode: pick(b.mode, ['av', 'audio', 'video', 'split'], 'av'),
        res: RES.includes(+b.res) ? +b.res : 0,
        container: pick(b.container, ['mp4', 'mkv', 'webm'], 'mp4'),
        h264: !!b.h264,
        fps: [60, 30, 24, 15].includes(+b.fps) ? +b.fps : 0,
        afmt:
            {
                ogg: 'vorbis',
            }[b.afmt] ||
            pick(
                b.afmt,
                [
                    'mp3',
                    'm4a',
                    'opus',
                    'aac',
                    'vorbis',
                    'flac',
                    'alac',
                    'wav',
                    'best',
                ],
                'mp3',
            ),
        aq: pick(b.aq, ['best', 'good', 'medium', 'small'], 'best'),
        track: pick(b.track, ['m4a', 'opus', 'any'], 'm4a'),
        abr: pick(b.abr, ['best', 'std', 'low'], 'best'),
        alang: /^[a-z]{2,3}$/.test(b.alang || '') ? b.alang : '',
        est: (Array.isArray(b.est) ? b.est.slice(0, 2) : [])
            .map(Number)
            .filter((x) => isFinite(x) && x > 0 && x < 5e11),
        name: cleanName(b.name),
        lower: !!b.lower,
        space: pick(b.space, ['_', '-'], ''),
        playlist: !!b.playlist,
        thumb: !!b.thumb,
        meta: b.meta !== false,
        subs: !!b.subs,
        langs: /^[A-Za-z0-9_.*,-]{1,40}$/.test(b.langs || '') ? b.langs : 'en',
        sb: [
            ...new Set(
                Array.isArray(b.sb) ? b.sb.filter((x) => SB.includes(x)) : [],
            ),
        ],
        from: cleanTime(b.from),
        to: cleanTime(b.to),
    }
    if (o.container === 'webm') o.track = 'opus'
    return o
}

const DL_T =
    'download:@@D|%(progress.status)s|%(progress.downloaded_bytes)s|%(progress.total_bytes)s|%(progress.total_bytes_estimate)s|%(progress.speed)s|%(progress.eta)s|%(info.playlist_index)s|%(info.n_entries)s'
const PP_T = 'postprocess:@@P|%(progress.postprocessor)s|%(progress.status)s'

const LOSSY_KBPS = { best: 256, good: 192, medium: 128, small: 64 }
const kbpsOf = (o) =>
    o.afmt === 'mp3' && o.aq === 'best' ? 320 : LOSSY_KBPS[o.aq] || 256
const COPY_EXT = { m4a: '[ext=m4a]', aac: '[ext=m4a]', opus: '[acodec=opus]' }
const TRACK_EXT = { m4a: '[ext=m4a]', opus: '[acodec=opus]', any: '' }
function audioSel(o, c = '') {
    const l = o.alang ? `[language^=${o.alang}]` : ''
    const chain = [`ba${c}${l}`, `ba${l}`, `ba${c}`, 'ba']
    const u = [...new Set(chain)]
    return u.length > 1 ? `(${u.join('/')})` : u[0]
}

const NAME_TOK = {
    title: () => '%(title)s',
    uploader: () => '%(uploader,channel|unknown)s',
    channel: () => '%(channel,uploader|unknown)s',
    id: () => '%(id)s',
    date: () => '%(upload_date|)s',
    res: () => '%(height&{}p|)s',
    index: (pl) => (pl ? '%(playlist_index)03d' : ''),
}
function nameTemplate(o, pl) {
    let t = o.name
    if (t && !/\{(title|uploader|channel|id)\}/.test(t)) {
        const lit = t.replace(/\{[a-z]+\}/g, '').replace(/[\s._-]/g, '')
        if (!lit) t += ' {id}'
    }
    const expand = (x) =>
        x.replace(/\{([a-z]+)\}/g, (m, k) =>
            NAME_TOK[k] ? NAME_TOK[k](pl) : m,
        )
    const base = t ? expand(t) : '%(title)s'
    if (pl && !/\{index\}/.test(t)) return '%(playlist_index)03d - ' + base
    return base.trim() || '%(title)s'
}

function buildRuns(j, prof = {}) {
    const o = j.o,
        dir = j.dir.replace(/%/g, '%%'),
        pl = j.playlist
    const common = [
        ...baseArgs(j.dir, { ...prof, cookies: j.cookies }),
        '--newline',
        '--no-mtime',
        '--concurrent-fragments',
        String(prof.conc || CFG.fragments),
        '--fragment-retries',
        '10',
        '--retry-sleep',
        'fragment:exp=1:15',
        '--retry-sleep',
        'http:exp=1:15',
        ...(prof.ffmpegHls
            ? ['--downloader', 'm3u8:ffmpeg']
            : ['--abort-on-unavailable-fragments']),
        '--trim-filenames',
        '160',
        pl ? '--yes-playlist' : '--no-playlist',
        ...(pl
            ? ['--playlist-end', String(CFG.maxPlaylist), '--ignore-errors']
            : []),
        ...(prof.reuse && j.infoFile ? ['--load-info-json', j.infoFile] : []),
        '--progress-template',
        DL_T,
        '--progress-template',
        PP_T,
    ]
    const ex = []
    if (o.meta) ex.push('--embed-metadata')
    if (o.sb.length) ex.push('--sponsorblock-remove', o.sb.join(','))
    if ((o.from || o.to) && !pl)
        ex.push('--download-sections', `*${o.from || '0'}-${o.to || 'inf'}`)
    const nameBase = nameTemplate(o, pl)
    const out = (suffix) => ['-o', `${dir}/${nameBase}${suffix}.%(ext)s`]
    const end = prof.reuse && j.infoFile ? [] : ['--', j.url]
    const thumb = ['--embed-thumbnail', '--convert-thumbnails', 'jpg']

    const v =
        (o.res ? `bestvideo[height<=${o.res}]` : 'bestvideo') +
        (o.fps ? `[fps<=${o.fps}]` : '')
    const vcs = o.h264
        ? [`${v}[vcodec^=avc1]`]
        : o.container === 'webm'
          ? [`${v}[vcodec^=vp09]`, `${v}[vcodec^=av01]`]
          : [v]
    const vc = vcs.length > 1 ? `(${vcs.join('/')})` : vcs[0]
    const ba = audioSel(o, TRACK_EXT[o.track])
    const cap = o.res ? `b[height<=${o.res}]` : 'b'
    const vOnlyFmt = `${vcs.join('/')}/${v}/bv*/${cap}`
    const merge = `${o.container}/mkv`
    const L = j.loose
    const vLoose = o.res ? `bv*[height<=${o.res}]` : 'bv*'

    if (o.mode === 'audio') {
        const lossless = ['flac', 'wav', 'alac', 'best'].includes(o.afmt)
        const copy = COPY_EXT[o.afmt] || ''
        const sel = audioSel(o, copy)
        return [
            {
                streams: 1,
                args: [
                    ...common,
                    ...ex,
                    '-f',
                    L ? 'ba/b' : `${sel}/b`,
                    '-x',
                    '--audio-format',
                    o.afmt,
                    ...(lossless ? [] : ['--audio-quality', String(kbpsOf(o))]),
                    ...(o.thumb && o.afmt !== 'wav' ? thumb : []),
                    ...out(''),
                    ...end,
                ],
            },
        ]
    }
    if (o.mode === 'av') {
        return [
            {
                streams: 2,
                args: [
                    ...common,
                    ...ex,
                    '-f',
                    L
                        ? `${vLoose}+ba/${cap}/bv*+ba/b`
                        : `${vc}+${ba}/${v}+${ba}/${v}+ba/bv*+ba/${cap}`,
                    '--merge-output-format',
                    merge,
                    ...(o.subs
                        ? [
                              '--write-subs',
                              '--write-auto-subs',
                              '--sub-langs',
                              o.langs,
                              '--embed-subs',
                          ]
                        : []),
                    ...(o.thumb ? thumb : []),
                    ...out(''),
                    ...end,
                ],
            },
        ]
    }
    if (o.mode === 'video') {
        return [
            {
                streams: 1,
                args: [
                    ...common,
                    ...ex,
                    '-f',
                    L ? `${vLoose}/${cap}/bv*/b` : vOnlyFmt,
                    '--remux-video',
                    o.container,
                    ...(o.thumb ? thumb : []),
                    ...out(''),
                    ...end,
                ],
            },
        ]
    }

    return [
        {
            streams: 1,
            args: [
                ...common,
                ...ex,
                '-f',
                L ? `${vLoose}/${cap}/bv*/b` : vOnlyFmt,
                '--remux-video',
                o.container,
                ...out('_video'),
                ...end,
            ],
        },
        {
            streams: 1,
            args: [
                ...common,
                ...ex,
                '-f',
                L ? 'ba/b' : `${ba}/ba/b`,
                '-x',
                '--audio-format',
                o.track === 'opus'
                    ? 'opus'
                    : o.track === 'any'
                      ? 'best'
                      : 'm4a',
                ...(o.track === 'any' ? [] : ['--audio-quality', '256']),
                ...out('_audio'),
                ...end,
            ],
        },
    ]
}

const PP_LABEL = {
    Merger: 'merging',
    ExtractAudio: 'converting audio',
    VideoRemuxer: 'remuxing',
    VideoConvertor: 'converting',
    EmbedThumbnail: 'embedding cover',
    Metadata: 'writing tags',
    FFmpegMetadata: 'writing tags',
    ModifyChapters: 'cutting sponsors',
    SponsorBlock: 'looking up sponsors',
    EmbedSubtitle: 'embedding subs',
    FFmpegEmbedSubtitle: 'embedding subs',
    MoveFiles: 'finishing',
}
const num = (v) => {
    const x = Number(v)
    return v !== 'NA' && v !== 'None' && v !== '' && isFinite(x) ? x : null
}

const PREP = [
    [
        /Solving JS challenge|n.?challenge|player signature/i,
        'unlocking streams',
    ],
    [
        /\[youtube\].*(Extracting URL|Downloading webpage)/i,
        'reading video page',
    ],
    [/\[youtube\].*Downloading .*(player|API JSON|iframe)/i, 'asking youtube'],
    [/Downloading (m3u8|mpd|manifest)/i, 'reading streams'],
    [/\[SponsorBlock\]/i, 'looking up sponsors'],
    [
        /^\[info\].*Downloading \d+ format|^\[download\] Destination/i,
        'starting download',
    ],
]
const DL_SHARE = 96
function onLine(j, run, line) {
    if (line.startsWith('@@D|')) {
        const [, st, dl, tot, est, spd, eta, idx, n] = line.split('|')
        const item = num(idx) || 1
        if (item !== j.item) {
            j.item = item
            j.stageN = 0
        }
        if (num(n)) j.n = num(n)
        const fin = st === 'finished'
        const total = num(tot) || num(est),
            d = num(dl)
        const slot = j.slotBase + Math.min(j.stageN, run.streams - 1)
        if (fin) {
            if (d || total) j.real[slot] = d || total
            j.stageN = Math.min(j.stageN + 1, run.streams)
        }

        let frac
        if (j.hints) {
            const cur = j.slotBase + j.stageN
            let done = 0,
                all = 0
            for (let k = 0; k < j.slots; k++) {
                const e = k === cur && total ? total : (j.real[k] ?? j.hints[k])
                all += e
                done +=
                    k < cur
                        ? e
                        : k === cur
                          ? Math.min(fin ? 0 : (d ?? 0), e)
                          : 0
            }
            frac = all ? done / all : 0
        } else {
            const f = !fin && total && d != null ? Math.min(1, d / total) : 0
            const stream = Math.min(0.99, (j.stageN + f) / run.streams)
            const itemsN = j.n || 1
            frac = (j.run + (item - 1 + stream) / itemsN) / j.runs
        }
        j.pct = Math.max(j.pct, Math.min(DL_SHARE, frac * DL_SHARE))
        j.speed = fin ? null : num(spd)
        j.eta = fin ? null : num(eta)
        j.stage = 'downloading'
        j.phase = 'dl'
    } else if (line.startsWith('@@P|')) {
        const [, name, st] = line.split('|')
        if (st === 'started') {
            j.stage =
                PP_LABEL[name] ||
                String(name)
                    .replace(/([a-z])([A-Z])/g, '$1 $2')
                    .toLowerCase()
            j.speed = j.eta = null
            j.phase = 'post'
        }
    } else if (/^ERROR:/i.test(line)) {
        j.errLine = lastError(line) || j.errLine
        j.errs.push(cleanErr(line))
        if (j.errs.length > 30) j.errs.shift()
    } else if (j.phase === 'prep') {
        const hit = PREP.find(([re]) => re.test(line))
        if (hit) j.stage = hit[1]
    }
    if (line && !line.startsWith('@@')) {
        j.tail.push(line)
        if (j.tail.length > 25) j.tail.shift()
    }
}

function runOne(j, run) {
    return new Promise((ok, no) => {
        j.stageN = 0
        j.item = 0
        const p = spawn(CFG.ytdlp, run.args, {
            stdio: ['ignore', 'pipe', 'pipe'],
            detached: true,
        })
        j.proc = p
        let buf = ''
        const feed = (d) => {
            buf += d
            let i
            while ((i = buf.search(/\r|\n/)) >= 0) {
                const l = buf.slice(0, i).trim()
                buf = buf.slice(i + 1)
                if (l) onLine(j, run, l)
            }
        }
        p.stdout.on('data', feed)
        p.stderr.on('data', feed)
        p.on('error', no)
        p.on('close', (code, sig) => {
            j.proc = null
            if (buf.trim()) onLine(j, run, buf.trim())
            ok(code ?? (sig ? 'signal ' + sig : -1))
        })
    })
}

async function collect(dir) {
    const names = (await fs.promises.readdir(dir))
        .filter((n) => !n.startsWith('.') && !JUNK.test(n))
        .sort()
    const files = []
    for (const name of names) {
        const st = await fs.promises
            .stat(path.join(dir, name))
            .catch(() => null)
        if (st && st.isFile() && st.size > 0)
            files.push({
                name,
                size: st.size,
                done: false,
            })
    }
    return files
}

const LOWER_KBPS = { good: 192, medium: 128, small: 64 }
const BR_KBPS = { std: 128, low: 64 }
const targetKbps = (o) =>
    o.mode === 'audio'
        ? COPY_EXT[o.afmt]
            ? LOWER_KBPS[o.aq] || 0
            : 0
        : o.mode === 'video'
          ? 0
          : BR_KBPS[o.abr] || 0
const ENC = {
    aac: 'aac',
    opus: 'libopus',
    vorbis: 'libvorbis',
    mp3: 'libmp3lame',
}

function probeAudio(file) {
    return new Promise((ok) => {
        const p = spawn(
            'ffprobe',
            [
                '-v',
                'error',
                '-select_streams',
                'a:0',
                '-show_entries',
                'stream=codec_name,bit_rate',
                '-of',
                'json',
                file,
            ],
            { stdio: ['ignore', 'pipe', 'ignore'] },
        )
        let out = ''
        p.stdout.on('data', (d) => (out += d))
        p.on('error', () => ok(null))
        p.on('close', () => {
            try {
                const s = JSON.parse(out).streams[0]
                ok({ codec: s.codec_name, kbps: (+s.bit_rate || 0) / 1000 })
            } catch {
                ok(null)
            }
        })
    })
}
function ffmpeg(j, args) {
    return new Promise((ok) => {
        const p = spawn('ffmpeg', args, { stdio: 'ignore' })
        j.proc = p
        p.on('error', () => {
            j.proc = null
            ok(1)
        })
        p.on('close', (code) => {
            j.proc = null
            ok(code)
        })
    })
}
async function recode(j) {
    const k = targetKbps(j.o)
    if (!k) return
    j.phase = 'post'
    j.stage = 'lowering audio bitrate'
    j.speed = j.eta = null
    for (const f of j.files) {
        if (j.cancelled) return
        if (j.o.mode === 'split' && /_video\.[^.]+$/.test(f.name)) continue
        const src = path.join(j.dir, f.name)
        const a = await probeAudio(src)
        if (!a || !ENC[a.codec] || (a.kbps && a.kbps <= k * 1.1)) continue
        const tmp = path.join(j.dir, '.rc' + path.extname(f.name))
        const code = await ffmpeg(j, [
            '-y',
            '-v',
            'error',
            '-i',
            src,
            '-map',
            '0',
            '-c',
            'copy',
            '-c:a',
            ENC[a.codec],
            '-b:a',
            k + 'k',
            '-map_metadata',
            '0',
            tmp,
        ])
        const st =
            code === 0 ? await fs.promises.stat(tmp).catch(() => null) : null
        if (st && st.size > 0) {
            await fs.promises.rename(tmp, src).catch(() => {})
            f.size = st.size
        } else fs.rm(tmp, { force: true }, () => {})
    }
}

function probeVideo(file) {
    return new Promise((ok) => {
        const p = spawn(
            'ffprobe',
            [
                '-v',
                'error',
                '-select_streams',
                'v:0',
                '-show_entries',
                'stream=codec_name,avg_frame_rate,bit_rate:format=duration,size',
                '-of',
                'json',
                file,
            ],
            { stdio: ['ignore', 'pipe', 'ignore'] },
        )
        let out = ''
        p.stdout.on('data', (d) => (out += d))
        p.on('error', () => ok(null))
        p.on('close', () => {
            try {
                const j = JSON.parse(out),
                    s = j.streams[0]
                const [a, b] = String(s.avg_frame_rate).split('/').map(Number)
                const fps = b ? a / b : 0
                const dur = +j.format.duration || 0
                const kbps =
                    (+s.bit_rate || 0) / 1000 ||
                    (dur
                        ? Math.max(100, (+j.format.size * 8) / dur / 1000 - 128)
                        : 0)
                ok({ codec: s.codec_name, fps, kbps })
            } catch {
                ok(null)
            }
        })
    })
}
async function lowerFps(j) {
    const cap = j.o.fps
    if (!cap || j.o.mode === 'audio') return
    j.phase = 'post'
    j.stage = 'lowering framerate'
    j.speed = j.eta = null
    for (const f of j.files) {
        if (j.cancelled) return
        if (j.o.mode === 'split' && /_audio\.[^.]+$/.test(f.name)) continue
        const src = path.join(j.dir, f.name)
        const v = await probeVideo(src)
        if (!v || !v.fps || !v.kbps || v.fps <= cap * 1.05) continue
        const webm = path.extname(f.name).toLowerCase() === '.webm'
        const factor = webm || v.codec === 'h264' ? 1 : 1.3
        const kb = Math.max(
            100,
            Math.round(v.kbps * (cap / v.fps) ** 0.7 * factor),
        )
        const enc = webm
            ? [
                  '-c:v:0',
                  'libvpx-vp9',
                  '-b:v:0',
                  kb + 'k',
                  '-deadline',
                  'realtime',
                  '-cpu-used',
                  '8',
                  '-row-mt',
                  '1',
              ]
            : [
                  '-c:v:0',
                  'libx264',
                  '-preset',
                  'veryfast',
                  '-b:v:0',
                  kb + 'k',
                  '-maxrate:v:0',
                  Math.round(kb * 1.5) + 'k',
                  '-bufsize:v:0',
                  kb * 2 + 'k',
                  '-pix_fmt',
                  'yuv420p',
              ]
        const tmp = path.join(j.dir, '.fr' + path.extname(f.name))
        const code = await ffmpeg(j, [
            '-y',
            '-v',
            'error',
            '-i',
            src,
            '-map',
            '0',
            '-c',
            'copy',
            '-filter:v:0',
            'fps=' + cap,
            ...enc,
            '-map_metadata',
            '0',
            tmp,
        ])
        const st =
            code === 0 ? await fs.promises.stat(tmp).catch(() => null) : null
        if (st && st.size > 0) {
            await fs.promises.rename(tmp, src).catch(() => {})
            f.size = st.size
        } else fs.rm(tmp, { force: true }, () => {})
    }
}

async function restyle(j) {
    const { lower, space } = j.o
    if (!lower && !space) return
    for (const f of j.files) {
        const ext = path.extname(f.name)
        let stem = f.name.slice(0, f.name.length - ext.length)
        if (space) stem = stem.replace(/\s+/g, space)
        if (lower) stem = stem.toLowerCase()
        const next = stem + ext
        if (!stem || next === f.name) continue
        try {
            if (fs.existsSync(path.join(j.dir, next))) continue
            await fs.promises.rename(
                path.join(j.dir, f.name),
                path.join(j.dir, next),
            )
            f.name = next
        } catch {}
    }
}

const rmDir = (j) => fs.rm(j.dir, { recursive: true, force: true }, () => {})
const end = (j, status) => {
    j.status = status
    j.endedAt = Date.now()
}

const ATTEMPTS = [
    { name: 'fast', conc: CFG.fragments, reuse: true },
    { name: 'safe', conc: 1, reuse: false },
    { name: 'ffmpeg', conc: 1, reuse: false, ffmpegHls: true },
]

async function scrub(dir, keep, playlist) {
    for (const n of await fs.promises.readdir(dir).catch(() => [])) {
        if (n.startsWith('.')) continue
        if (JUNK.test(n) || (!playlist && !keep.has(n)))
            await fs.promises
                .rm(path.join(dir, n), { recursive: true, force: true })
                .catch(() => {})
    }
}

async function runWithRetry(j, r) {
    const keep = new Set(
        (await fs.promises.readdir(j.dir).catch(() => [])).filter(
            (n) => !n.startsWith('.'),
        ),
    )
    const pct0 = j.pct
    let best = ''
    let redo = false
    if (needCookies.has(j.url) && hasCookies()) j.cookies = true
    for (let a = 0; a < ATTEMPTS.length; a++) {
        if (j.cancelled) return
        const prof = ATTEMPTS[a]
        await fs.promises.mkdir(j.dir, { recursive: true, mode: 0o700 })
        if (a || redo) {
            redo = false
            await scrub(j.dir, keep, j.playlist)
            j.pct = pct0
            j.speed = j.eta = null
            j.tail.push(
                '--- retry ' +
                    (a + 1) +
                    '/' +
                    ATTEMPTS.length +
                    ' (' +
                    prof.name +
                    ') ---',
            )
        }
        j.errs = []
        j.errLine = ''
        j.phase = 'prep'
        j.stage = a ? `retrying (${a + 1}/${ATTEMPTS.length})` : 'starting'
        const run = buildRuns(j, prof)[r]
        let code
        try {
            code = await runOne(j, run)
        } catch (e) {
            code = -1
            j.errs.push(String(e.message || e))
        }
        if (j.cancelled) return
        if (code === 0) return
        if (j.timedOut)
            throw new Error(
                'timed out after ' +
                    Math.round(CFG.jobTimeout / 60e3) +
                    ' min, the download was too slow',
            )
        if (j.playlist && (await collect(j.dir)).length) return
        const x = explain(j.errs.join('\n'))
        if (x.msg && (!best || !x.retry)) best = x.msg
        warn(
            `job ${j.id.slice(0, 6)} attempt ${a + 1}/${ATTEMPTS.length} (${prof.name}) failed:`,
            x.msg || 'exit ' + code,
        )
        if (!j.cookies && hasCookies() && NEEDS_LOGIN.test(j.errs.join('\n'))) {
            j.cookies = true
            needCookies.add(j.url)
            redo = true
            a--
            continue
        }
        if (!x.retry)
            throw new Error(
                x.msg +
                    (j.cookies && NEEDS_LOGIN.test(j.errs.join('\n'))
                        ? ' (cookies.txt was used, it may be expired)'
                        : ''),
            )
        if (x.loose) j.loose = true
        if (a + 1 < ATTEMPTS.length) await sleep(1500 * (a + 1))
    }
    throw new Error(best || 'download failed (exit unknown), see server log')
}

async function start(j) {
    running++
    j.status = 'running'
    j.stage = 'starting'
    j.phase = 'prep'
    j.startedAt = Date.now()
    try {
        j.infoFile = await rawFor(j)
        if (j.cancelled) return
        j.stage = 'starting'
        const runs = buildRuns(j, ATTEMPTS[0])
        j.runs = runs.length
        j.slots = runs.reduce((a, r) => a + r.streams, 0)
        j.hints =
            !j.playlist && j.slots > 1 && j.o.est.length === j.slots
                ? j.o.est
                : null
        let base = 0
        for (let r = 0; r < runs.length; r++) {
            if (j.cancelled) return
            j.run = r
            j.slotBase = base
            base += runs[r].streams
            await runWithRetry(j, r)
            if (j.cancelled) return
        }
        j.files = await collect(j.dir)
        if (!j.files.length)
            throw new Error('finished but no file was produced')
        await lowerFps(j)
        if (j.cancelled) return
        await recode(j)
        if (j.cancelled) return
        await restyle(j)
        j.pct = 100
        j.phase = 'done'
        j.stage = 'ready'
        j.speed = j.eta = null
        j.touch = Date.now()
        end(j, 'ready')
        j.endedAt = 0
    } catch (e) {
        if (!j.cancelled) {
            warn('job ' + j.id.slice(0, 6) + ' failed:', e.message)
            if (j.tail.length)
                console.log(j.tail.map((x) => '      ' + x).join('\n'))
            j.error = e.message
            j.stage = 'failed'
            j.phase = 'done'
            end(j, 'error')
            rmDir(j)
        }
    } finally {
        if (j.cancelled) rmDir(j)
        running--
        pump()
    }
}

function pump() {
    for (const j of jobs.values()) {
        if (running >= CFG.concurrent) break
        if (j.status === 'queued') start(j)
    }
}

function createJob(u, o) {
    const id = crypto.randomBytes(12).toString('hex')
    const dir = path.join(CFG.work, 'j-' + id)
    fs.mkdirSync(dir, { mode: 0o700 })
    const j = {
        id,
        o,
        url: u.href,
        dir,
        playlist: o.playlist || u.listOnly,
        status: 'queued',
        stage: 'queued',
        phase: 'queued',
        infoFile: null,
        slots: 1,
        slotBase: 0,
        hints: null,
        real: {},
        pct: 0,
        speed: null,
        eta: null,
        item: 0,
        n: 0,
        run: 0,
        runs: 1,
        stageN: 0,
        error: null,
        errLine: '',
        errs: [],
        cookies: false,
        loose: false,
        timedOut: false,
        tail: [],
        files: [],
        inflight: 0,
        touch: Date.now(),
        doneAt: 0,
        endedAt: 0,
        cancelled: false,
        proc: null,
    }
    jobs.set(id, j)
    wakeHk()
    if (sseTimer) {
        clearTimeout(sseTimer)
        sseTimer = setTimeout(sseTick, 250)
    }
    pump()
    return j
}

function cancel(j) {
    j.cancelled = true
    killTree(j.proc, 'SIGTERM')
    j.stage = 'removed'
    end(j, 'gone')
    rmDir(j)
}

const deadline = (j) =>
    j.files.length && j.files.every((f) => f.done)
        ? j.doneAt + CFG.grace
        : j.touch + CFG.ttl
function view(j) {
    let expiresIn = null
    if (j.status === 'ready' && j.inflight === 0)
        expiresIn = Math.max(0, Math.ceil((deadline(j) - Date.now()) / 1000))
    return {
        id: j.id,
        status: j.status,
        stage: j.stage,
        phase: j.phase,
        pct: Math.round(j.pct * 10) / 10,
        speed: j.speed,
        eta: j.eta,
        item: j.item,
        n: j.n,
        error: j.error,
        expiresIn,
        files:
            j.status === 'ready'
                ? j.files.map((f, i) => ({
                      name: f.name,
                      size: f.size,
                      done: f.done,
                      url: `/dl/${j.id}/${i}`,
                  }))
                : [],
        zip:
            j.status === 'ready' && HAS_ZIP && j.files.length > 1
                ? `/dl/${j.id}/all.zip`
                : null,
    }
}

let hkTimer = null
function housekeep() {
    hkTimer = null
    const now = Date.now()
    for (const [k, e] of infoCache)
        if (now - e.t > CFG.infoTtl) {
            dropRaw(e)
            infoCache.delete(k)
        }
    for (const j of jobs.values()) {
        if (j.status === 'ready' && j.inflight === 0 && now >= deadline(j)) {
            j.stage = 'removed'
            end(j, 'expired')
            rmDir(j)
        } else if (
            j.status === 'running' &&
            now - j.startedAt > CFG.jobTimeout
        ) {
            j.timedOut = true
            killTree(j.proc, 'SIGKILL')
        } else if (j.endedAt && now - j.endedAt > 10 * 60e3) jobs.delete(j.id)
    }
    if (jobs.size || infoCache.size) {
        const busy = [...jobs.values()].some(
            (j) => j.status === 'running' || j.status === 'queued',
        )
        hkTimer = setTimeout(housekeep, busy ? 2000 : 5 * 60e3)
        hkTimer.unref()
    }
}
const wakeHk = () => {
    if (hkTimer) return
    hkTimer = setTimeout(housekeep, 2000)
    hkTimer.unref()
}

const subs = new Set()
let sseTimer = null
const sseSend = (sub, ev, data) => {
    sub.res.write(`event: ${ev}\ndata: ${data}\n\n`)
    sub.at = Date.now()
}
const sigOf = (v) =>
    JSON.stringify({
        ...v,
        expiresIn: v.expiresIn == null ? null : Math.floor(Date.now() / 5000),
    })
function sseTick() {
    const now = Date.now()
    for (const sub of subs) {
        if (sub.res.destroyed) {
            subs.delete(sub)
            continue
        }
        if (sub.res.writableLength > 256e3) continue
        for (const id of sub.ids) {
            const j = jobs.get(id)
            const v = j ? view(j) : { id, missing: true }
            const sig = sigOf(v)
            if (sub.last.get(id) === sig) continue
            sub.last.set(id, sig)
            sseSend(sub, 'job', JSON.stringify(v))
        }
        if (now - sub.at > 10e3) sseSend(sub, 'ping', now)
    }
    if (!subs.size) return (sseTimer = null)
    const active = [...subs].some((sub) =>
        sub.ids.some((id) => {
            const j = jobs.get(id)
            return j && (j.status === 'queued' || j.status === 'running')
        }),
    )
    sseTimer = setTimeout(sseTick, active ? 250 : 1500)
}
function sseOpen(req, res, ids) {
    if (subs.size >= CFG.maxSse)
        return json(res, 503, { error: 'too many open streams' })
    req.socket.setNoDelay(true)
    req.socket.setKeepAlive(true)
    res.writeHead(200, {
        'Content-Type': 'text/event-stream; charset=utf-8',
        'Cache-Control': 'no-store, no-transform',
        Connection: 'keep-alive',
        'X-Accel-Buffering': 'no',
    })
    res.write(': ' + ' '.repeat(2048) + '\nretry: 2000\n\n')
    const sub = { res, ids, last: new Map(), at: Date.now() }
    subs.add(sub)
    const gone = () => subs.delete(sub)
    req.on('close', gone)
    res.on('error', gone)
    sseSend(sub, 'hello', '1')
    clearTimeout(sseTimer)
    sseTick()
}

const dispo = (name) => {
    const ascii = name.replace(/[^\x20-\x7e]/g, '_').replace(/["\\]/g, '_')
    return `attachment; filename="${ascii}"; filename*=UTF-8''${encodeURIComponent(name).replace(/['()*]/g, (c) => '%' + c.charCodeAt(0).toString(16).toUpperCase())}`
}

function afterDelivery(j) {
    j.touch = Date.now()
    if (j.files.every((f) => f.done) && !j.doneAt) j.doneAt = Date.now()
}

function serveFile(req, res, j, f) {
    const full = path.join(j.dir, f.name)
    const size = f.size
    let start = 0,
        endB = size - 1,
        code = 200
    const m = /^bytes=(\d*)-(\d*)$/.exec(req.headers.range || '')
    if (m && (m[1] || m[2])) {
        if (m[1]) {
            start = +m[1]
            if (m[2]) endB = Math.min(+m[2], size - 1)
        } else {
            start = Math.max(0, size - +m[2])
        }
        if (start > endB || start >= size) {
            res.writeHead(416, {
                'Content-Range': `bytes */${size}`,
            })
            return res.end()
        }
        code = 206
    }
    const headers = {
        'Content-Type':
            MIME[path.extname(f.name).toLowerCase()] ||
            'application/octet-stream',
        'Content-Length': endB - start + 1,
        'Accept-Ranges': 'bytes',
        'Content-Disposition': dispo(f.name),
        'Cache-Control': 'no-store',
        'X-Content-Type-Options': 'nosniff',
    }
    if (code === 206)
        headers['Content-Range'] = `bytes ${start}-${endB}/${size}`
    res.writeHead(code, headers)
    if (req.method === 'HEAD') return res.end()
    j.inflight++
    const rs = fs.createReadStream(full, {
        start,
        end: endB,
    })
    let released = false
    const release = (ok) => {
        if (released) return
        released = true
        j.inflight--
        if (ok && endB === size - 1) f.done = true
        afterDelivery(j)
    }
    rs.on('error', () => {
        release(false)
        res.destroy()
    })
    res.on('finish', () => release(true))
    res.on('close', () => release(false))
    rs.pipe(res)
}

function serveZip(req, res, j) {
    const name =
        (j.files[0].name.replace(/\.[^.]+$/, '').slice(0, 80) || 'grab') +
        '.zip'
    res.writeHead(200, {
        'Content-Type': 'application/zip',
        'Content-Disposition': dispo(name),
        'Cache-Control': 'no-store',
    })
    if (req.method === 'HEAD') return res.end()
    j.inflight++
    const z = spawn(
        'zip',
        ['-0', '-q', '-X', '-', ...j.files.map((f) => './' + f.name)],
        {
            cwd: j.dir,
            stdio: ['ignore', 'pipe', 'ignore'],
        },
    )
    let zipOk = false,
        sent = false,
        released = false,
        marked = false
    const mark = () => {
        if (marked || !zipOk || !sent) return
        marked = true
        j.files.forEach((f) => {
            f.done = true
        })
        afterDelivery(j)
    }
    z.on('close', (code) => {
        zipOk = code === 0
        mark()
    })
    z.stdout.pipe(res)
    res.on('finish', () => {
        sent = true
        mark()
    })
    res.on('close', () => {
        if (released) return
        released = true
        if (!zipOk) z.kill('SIGKILL')
        j.inflight--
        afterDelivery(j)
    })
}

const PUB = path.join(__dirname, 'public')
async function route(req, res) {
    const ip = req.socket.remoteAddress
    if (!CFG.anyIp && !privateIp(ip))
        return send(res, 403, 'LAN / tailscale only')

    const u = new URL(req.url, 'http://x')
    const p = u.pathname

    if (CFG.token) {
        const tk = u.searchParams.get('token')
        if (tk && safeEq(tk, CFG.token)) {
            u.searchParams.delete('token')
            res.writeHead(302, {
                'Set-Cookie': `gt=${encodeURIComponent(CFG.token)}; Path=/; HttpOnly; SameSite=Lax; Max-Age=31536000`,
                Location: u.pathname + (u.search || ''),
            })
            return res.end()
        }
        const c = /(?:^|;\s*)gt=([^;]+)/.exec(req.headers.cookie || '')
        let given = ''
        try {
            given = c ? decodeURIComponent(c[1]) : ''
        } catch {}
        if (!given || !safeEq(given, CFG.token))
            return send(
                res,
                401,
                'locked. open the page once with ?token=YOUR_TOKEN',
            )
    }

    if (req.method !== 'GET' && req.method !== 'HEAD') {
        const o = req.headers.origin
        if (o) {
            let h = ''
            try {
                h = new URL(o).host
            } catch {}
            if (h !== req.headers.host)
                return json(res, 403, {
                    error: 'bad origin',
                })
        }
    }

    if (p === '/api/config' && req.method === 'GET') {
        return json(res, 200, {
            ytdlp: YTDLP_V,
            ffmpeg: !!FFMPEG_V,
            zip: HAS_ZIP,
            anySite: CFG.anySite,
            maxPlaylist: CFG.maxPlaylist,
            ttlMin: Math.round(CFG.ttl / 60e3),
            graceSec: Math.round(CFG.grace / 1e3),
            cookies: fs.existsSync(CFG.cookies),
        })
    }

    if (p === '/api/info' && req.method === 'POST') {
        let b
        try {
            b = await readBody(req)
        } catch (e) {
            return json(res, 400, {
                error: e.message,
            })
        }
        const url = parseUrl(b.url)
        if (!url)
            return json(res, 400, {
                error: CFG.anySite
                    ? "that doesn't look like a valid link"
                    : 'only youtube links are allowed (set ANY_SITE=1 to lift this)',
            })
        try {
            return json(
                res,
                200,
                await cachedInfo(url, !!b.playlist || url.listOnly),
            )
        } catch (e) {
            return json(res, 502, {
                error: e.message,
            })
        }
    }

    if (p === '/api/peek' && req.method === 'POST') {
        let b
        try {
            b = await readBody(req)
        } catch (e) {
            return json(res, 400, { error: e.message })
        }
        const url = parseUrl(b.url)
        if (!url) return json(res, 400, { error: 'invalid link' })
        return json(res, 200, (await peek(url)) || {})
    }

    if (p === '/api/events' && req.method === 'GET') {
        const ids = (u.searchParams.get('ids') || '')
            .split(',')
            .filter((x) => /^[0-9a-f]{24}$/.test(x))
            .slice(0, 40)
        return sseOpen(req, res, ids)
    }

    if (p === '/api/jobs' && req.method === 'POST') {
        let b
        try {
            b = await readBody(req)
        } catch (e) {
            return json(res, 400, {
                error: e.message,
            })
        }
        const url = parseUrl(b.url)
        if (!url)
            return json(res, 400, {
                error: 'invalid link',
            })
        if (
            [...jobs.values()].filter((j) =>
                ['queued', 'running', 'ready'].includes(j.status),
            ).length >= CFG.maxLive
        )
            return json(res, 429, {
                error: 'server is full, try again in a bit',
            })
        return json(res, 200, {
            id: createJob(url, parseOpts(b)).id,
        })
    }

    if (p === '/api/status' && req.method === 'GET') {
        const ids = (u.searchParams.get('ids') || '')
            .split(',')
            .filter((x) => /^[0-9a-f]{24}$/.test(x))
            .slice(0, 40)
        const out = {}
        for (const id of ids) out[id] = jobs.has(id) ? view(jobs.get(id)) : null
        return json(res, 200, out)
    }

    let m = /^\/api\/jobs\/([0-9a-f]{24})$/.exec(p)
    if (m && req.method === 'DELETE') {
        const j = jobs.get(m[1])
        if (j && j.status !== 'gone' && j.status !== 'expired') cancel(j)
        return json(res, 200, {
            ok: true,
        })
    }

    m = /^\/dl\/([0-9a-f]{24})\/(\d+|all\.zip)$/.exec(p)
    if (m && (req.method === 'GET' || req.method === 'HEAD')) {
        const j = jobs.get(m[1])
        if (!j || j.status !== 'ready')
            return send(res, 404, 'gone: this file was already cleaned up')
        if (m[2] === 'all.zip')
            return HAS_ZIP && j.files.length > 1
                ? serveZip(req, res, j)
                : send(res, 404, 'no zip')
        const f = j.files[+m[2]]
        return f ? serveFile(req, res, j, f) : send(res, 404, 'no such file')
    }

    if (req.method === 'GET' || req.method === 'HEAD') {
        const rel =
            p === '/' ? 'index.html' : decodeURIComponent(p).replace(/^\/+/, '')
        const full = path.normalize(path.join(PUB, rel))
        if (
            full.startsWith(PUB + path.sep) &&
            fs.existsSync(full) &&
            fs.statSync(full).isFile()
        ) {
            const type =
                MIME[path.extname(full).toLowerCase()] ||
                'application/octet-stream'
            res.writeHead(200, {
                'Content-Type': type,
                'Cache-Control': 'no-cache',
                'X-Content-Type-Options': 'nosniff',
            })
            return req.method === 'HEAD'
                ? res.end()
                : fs.createReadStream(full).pipe(res)
        }
    }
    send(res, 404, 'not found')
}

const server = http.createServer((req, res) => {
    route(req, res).catch((e) => {
        console.error(e)
        if (!res.headersSent)
            json(res, 500, {
                error: 'server error',
            })
        else res.destroy()
    })
})
server.requestTimeout = 0

server.listen(CFG.port, CFG.host, () => {
    console.log()
    say('aitji grab-web')
    say('yt-dlp  > ' + YTDLP_V)
    say('ffmpeg  > ' + FFMPEG_V.replace(/^ffmpeg version\s+/, '').split(' ')[0])
    say('zip     > ' + (HAS_ZIP ? 'yes' : 'no (multi-file zip disabled)'))
    say('work    > ' + CFG.work + '  (wiped on start / exit)')
    if (fs.existsSync(CFG.cookies)) say('cookies  > ' + CFG.cookies)
    say(
        'access  > ' +
            (CFG.anyIp ? 'ANY IP' : 'private ranges + tailscale only') +
            (CFG.token ? ' + token' : ''),
    )
    console.log()
    say('open:')
    say('  http://localhost:' + CFG.port)
    try {
        for (const [name, list] of Object.entries(os.networkInterfaces()))
            for (const a of list || [])
                if (a.family === 'IPv4' && !a.internal)
                    say(
                        `  http://${a.address}:${CFG.port}   (${/^100\./.test(a.address) || /tailscale/i.test(name) ? 'tailscale' : name})`,
                    )
    } catch {
        say('  (could not list addresses, use your tailscale IP)')
    }
    console.log()
})

function shutdown() {
    for (const j of jobs.values()) killTree(j.proc, 'SIGTERM')
    try {
        fs.rmSync(CFG.work, {
            recursive: true,
            force: true,
        })
    } catch {}
    process.exit(0)
}
process.on('uncaughtException', (e) => warn('uncaught:', e && e.stack))
process.on('unhandledRejection', (e) => warn('unhandled:', e && e.stack))
process.on('SIGINT', shutdown)
process.on('SIGTERM', shutdown)
