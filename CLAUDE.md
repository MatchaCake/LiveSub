# CLAUDE.md — LiveSub

## Overview
Real-time Bilibili live stream translator. One Docker container per streamer. Captures audio via ffmpeg, transcribes with DeepSeek ASR (primary since 2026-12-02; Google Cloud STT one config line away, Apple on-device as backup), translates to multiple languages with Gemini, sends translated danmaku to Bilibili via bot pool. Web control panel with multi-user auth.

## Module
`github.com/christian-lee/livesub`

## Architecture
```
Agent (per streamer):
  ffmpeg (PCM) → STT (DeepSeek ASR | Google; Apple backup) → Translation Fan-out (Gemini) → Controller

Controller:
  Receives multi-lang Translation → routes to Outputs → Bot Pool

Bot Pool:
  BilibiliBot (danmaku sender) — future: YouTubeBot, TwitchBot
                              ↓
                       Transcript CSV
```

### 3-Layer Design
1. **Agent** — Captures audio stream, runs STT, fans out to multi-language translation, submits to Controller
2. **Controller** — Receives translations, routes to correct bots per output config, manages per-output ordering & pause
3. **Bot Pool** — Platform-specific senders (BilibiliBot), pooled and reusable

### Key Packages
- `cmd/livesub/main.go` — Pipeline orchestration, hot reload, stream lifecycle
- `internal/agent/` — Agent pipeline (STT → translate → submit)
- `internal/bot/` — Bot interface, BilibiliBot, Pool (uses `github.com/MatchaCake/bilibili_dm_lib`)
- `internal/controller/` — Translation routing, ordered sender, pause control
- `internal/audio/` — ffmpeg capture (`capture.go`), Bilibili stream URL fetch (`bilibili.go`)
- `internal/stt/` — `deepseek.go` DeepSeek ASR primary (whole-file API) + `segmenter.go` (cuts live audio at pauses); `google.go` Google Cloud STT streaming client; `apple.go` backup recognizer client, `failover.go` switch policy + Google probe
- `tools/apple-stt-server/` — the backup recognizer service on the Mac mini (Swift + node front, own README)
- `cmd/sttbench/` — compare recognizers on recorded audio (`bench`, providers google/apple/deepseek), show DeepSeek segmentation offline (`segments`), rehearse failover (`drill`); never touches Bilibili
- `internal/translate/` — Gemini translation client (target lang per-call)
- `internal/web/` — HTTP server, auth, control panel, admin panel
- `internal/auth/` — SQLite user/session/account management, Bilibili QR login
- `internal/transcript/` — Multi-language CSV transcript logging
- `internal/config/` — YAML config with fsnotify hot reload

### Concurrency Model
- One goroutine for Agent pipeline (STT + translation fan-out)
- Controller runs ordered sender per output
- Translation fan-out: parallel goroutines translate to N languages from single STT result
- Per-output ordered sender (sequence numbers + pending map) preserves subtitle order
- `sync.Mutex` protects active stream state
- `sync.RWMutex` in Controller, Bot Pool
- SQLite with `MaxOpenConns(1)` + WAL mode + busy_timeout

### Web UI
- Login page, control panel (streamer card with output cards), admin panel
- i18n: zh/en/ja with localStorage persistence
- Output cards: platform, target_lang, bot assignment, last text, pause/resume
- Admin: user management, Bilibili QR login, audit log

## Config
`configs/config.yaml` — Per-streamer config: STT credentials, Gemini API key, outputs (platform + lang + bot), bots, web port, auth

## Translation model chain (2026-10-14)

Current: **`gemini-3.8-flash`** → fallback `gemini-3.7-flash` → `gemini-3.6-flash`,
set in server-side `configs/config.yaml`:

```yaml
translation:
    model: gemini-3.8-flash
    fallback_models: [gemini-3.7-flash, gemini-3.6-flash]
```

`internal/translate` tries the chain in order per line. Any failure (error, 10s
per-attempt timeout, 429/503, 404 unknown model) puts that model on a 30s cooldown
and the next one is tried; cooling models are moved to the back, not removed.
Rejected output (see "Translation prompt & output checks") also falls through to the
next model. Every call sends
`thinkingBudget: 0` (a model that rejects it is remembered and called without it).
Measured 2026-10-14 on the line below, thinking off: 3.8 1.64s / 3.7 1.95s /
3.6 1.41s, all render 「少し」 as "差一点". With thinking on (SDK default) the same
models take 6–19s — never deploy a 3.x model without `thinkingBudget: 0`.
The model in use is logged at Info as `translate model active` whenever it changes.
The translator is built at startup: model changes need a service restart.

## Translation prompt & output checks (2026-11-11)

The prompt lives in `internal/translate/prompt.go` (hard-coded: changing it needs a
deploy, it is not hot-reloadable). For Chinese targets it forbids romanization:
proper nouns use their Chinese name, kanji names keep their characters (平成 → 平成,
聖闘士星矢 → 圣斗士星矢), katakana is translated by meaning, and a name with no
Chinese form stays in the source script. The 2026-02 rule "output proper nouns as
romaji" is gone for Chinese — it put Heisei / Saint Seiya / Itoman / Danchou into
10–20% of all subtitle lines on every stream since February (not a model regression:
3.8/3.7/3.6 all obeyed it). Non-Chinese targets keep the old rule.

Measured 2026-11-11 on 48 real lines from that night (thinking off, same key):
lines containing Latin words absent from the source — old prompt 3.8: 32/48; new
prompt 3.8: 4/48, 3.7: 2/48, 3.6: 2/48 (what remains is English like "Fire Bomber").
Latency p50/p90: 3.8 old 2.14/2.98s → new 2.06/2.73s; 3.7 new 2.00/2.70s; 3.6 new
1.17/1.53s. 3.6 is the fastest but the least faithful (drops or rewrites names,
invents words), so the order stays 3.8 → 3.7 → 3.6.

`internal/translate/quality.go` rejects a reply and tries the next model when it is
(a) still in the source language or pure Latin for a non-Latin source, (b) Chinese
containing a Hepburn-romanized Japanese word (`isHepburn`; English titles such as
"SLAM DUNK" are not valid Hepburn and pass), or (c) model commentary — longer than
3×source+20 runes (2026-11-07: 「櫓が？」 came back as 700 runes of "Depending on
context… Let's choose…" and went out as ~40 danmaku; the rule has zero false
positives on 63k historical lines). If every model is rejected the first (a)/(b)
answer is still sent; commentary never is. Logged as `translation rejected, trying
next model reason=…`.

## Danmaku splitting

`splitWithWrap` never cuts inside a run of Latin letters / digits / ASCII punctuation
(`Heisei`, `2.5`, `1,000`, `21:30`, `OK!!`): the whole token moves to the next danmaku.
Only a token longer than one danmaku is cut.

## Outputs with dead accounts (2026-11-11)

An account is dead when it is absent from the bot pool or blanked (cookie expired).
`controller.AccountHealth` is the single definition; `sendMessage` rotates over the
usable accounts only, and a `-101` hands the chunk to the next account. An output
with no usable account sends nothing: it logs ONE error when that starts (and one
info when it recovers) instead of a `bot not found` WARN per line, and the panel
shows a red 「无可用账号」 badge on the output card, live or offline (`usable_bots` /
`dead_bots` / `no_accounts` in `/api/status`). Partially dead pools show
「N 个账号失效」. Nothing is auto-paused: after a QR re-scan the output resumes by itself.

## STT stream rotation

Google ends a streaming session after ~305s; the agent reconnects immediately. The
`io.EOF` the audio sender gets at that moment is expected (Debug). What the cut-off
used to lose was the utterance in progress, which exists only as interim results:
`stt.receive` now emits that last interim hypothesis as a final result when the
stream ends with an error (not on audio EOF, not on shutdown).

## STT language lock (2026-11-11) — "subtitles frozen for five minutes"

With `alt_langs` set, Google picks ONE language per streaming session from the first
audio it hears, and never changes it. In a week of logs 31 of 273 streams came up as
`cmn-hans-cn` for Japanese speakers (music/singing when the stream started — i.e. at a
rotation) and none of them ever produced a `ja-jp` result: until the ~305s limit they
emit only empty finals (`conf=0 text=""`, every 30–60s) plus the odd line of confident
nonsense (conf 0.9), which — being "already Chinese" — skips translation and goes to
the room as a subtitle. Viewers see subtitles stop for five minutes.

- Watchdog (`internal/stt`, `ErrLanguageLock`): a stream with no primary-language final
  is ended at its Nth empty alternative-language final and reconnected at once, so the
  language is detected again. `LockGuard` (per pipeline) sets N = 1, 2, 3 for
  consecutive locked streams and then sits one stream out (`maxLockRebuilds`), so a
  long stretch of music — or a streamer really speaking the alternative language —
  cannot cause a reconnect loop. Healthy streams are never touched: their empty finals
  are in the primary language. Logged as WARN `STT stream locked onto alternative
  language…`. It only shortens an outage (first empty final arrives 10–60s into the
  stream); it cannot prevent the lock, and nonsense emitted before that final still
  goes out. STT confidence cannot tell that nonsense from real speech.
- The actual cure is not listing a language the streamer does not speak: prefer
  `alt_langs: []` for Japanese-only streamers. Note `alt_langs` is read when the
  pipeline starts — a config hot reload does not reach a running stream.

## STT primary: DeepSeek ASR (2026-12-02)

`stt.provider: deepseek` makes DeepSeek's speech-to-text tool API the primary recognizer
(`POST https://api.deepseek.com/v1/tools/asr`, docs https://api-docs.deepseek.com/guides/asr/).
Note: https://api-docs.deepseek.com/api/tts/ is the opposite direction (text → speech) and is
not used. Google's credentials stay in the config; **switch back = `provider: google`**. Both
are read when a stream starts (a running stream keeps its recognizer). The Apple backup and
the failover policy below apply unchanged to whichever is primary.

```yaml
stt:
    provider: deepseek                 # google | deepseek
    credentials: /…/configs/google-credentials.json   # kept for switching back
    deepseek:
        api_key_file: deepseek-api-key # relative to the config; root 0600 on the NAS. Else $DEEPSEEK_API_KEY
        # max_segment_sec: 15   pause_ms: 500   timeout_sec: 10   max_inflight: 2   fail_after: 3  (defaults)
    fallback: { … apple, unchanged … }
```

The API is **not streaming**: one request = one whole WAV (≤ 120 s, ≤ 8 MiB) → full transcript,
no interim results, no timestamps, no language parameter (auto-detected; 21 languages incl. ja,
zh, yue, en). So `internal/stt/segmenter.go` cuts the live audio into utterances and each one is
uploaded on its own:
- A segment ends at a **pause** (500 ms below the noise floor + 8 dB, after ≥ 300 ms of voice),
  or at **15 s** non-stop (singing, talking over music) — then cut at the quietest 100 ms of the
  last 3 s and the rest carried over. Segments are **contiguous, never overlapping**: without
  timestamps overlapping transcripts can't be merged reliably. Quiet audio with no voice is not
  sent (300 ms pre-roll kept). Paused outputs (no audio for 1.5 s) flush the buffered line.
- Why pauses and not fixed windows (measured with the local Apple recognizer, free): transcribing
  pause-cut segments vs the whole file differs by 4.8 % / 5.8 % on two talk samples (same char
  count); fixed 6 s windows 9.3 % / 6.3 % and lose ~6 % of the characters at the cuts.
- Bounded: 10 s per request, 1 retry (429/5xx/connection errors only, never after a timeout),
  ≤ 2 requests in flight per stream, > 3 waiting segments → the oldest is dropped (WARN
  `DeepSeek ASR too slow, dropped a segment`). Results are emitted in audio order.
- Failure → failover: 3 failed segments in a row (1 if none succeeded yet in this stream), or
  401/402/403 (bad key / **no balance**: `Insufficient Balance`) end the stream with an error that
  counts like a failed Google stream, so the Apple backup takes over after the usual run; the
  prober sends 1 s of silence to DeepSeek every 60 s (billed as 1 s) and 2 good probes switch back.
  **When the balance runs out, streams go to the Apple backup, not to Google** — top up, or set
  `provider: google`.
- Results carry the streamer's `source_lang` (like the backup). DeepSeek writes Chinese when the
  streamer speaks Chinese (thanks to viewers, mixed zh/ja clips) and renders some laughs /
  exclamations as 哈哈 / 啊 — they go through translation like any line.
- Key: only from `api_key_file` / `$DEEPSEEK_API_KEY`, sent only in the Authorization header;
  errors carry status + DeepSeek's message, never the key; audio is never logged.
- Startup logs `STT setup primary=deepseek effective=deepseek key=ok backup_enabled=true`; each
  stream logs `STT primary configured provider=deepseek` (and `STT backup configured`). With the key
  file missing/empty a stream logs ERROR and runs on Google.

Measured 2026-12-02 (same audio as the Apple comparison below, 向日葵 3D Live replay, ja-JP;
"divergence" = CER against Google, numerals normalized, Google is not ground truth):

| sample | DeepSeek vs Google | Apple vs Google | DeepSeek vs Apple |
|---|---|---|---|
| talk 1 / talk 2 (3 min each) | 23 % / 16 % | 17 % / 15 % | 19 % / 13 % |
| superchat names | 34 % (all three garble names) | 28 % | 27 % |
| singing (2 min) | 47 % (worse than Google: 「朝まで踊ろう」→「朝まであたらわ」) | 37 % | 38 % |
| mixed zh/ja clip with a child | transcribes both languages (Google, ja-JP only, got 177 chars, DeepSeek 321; the Chinese is real — Apple zh-CN hears the same) | — | — |

Reading talk 2 side by side, DeepSeek is as good as Google (it also got 「3Dライブ」 and a remark
about the temperature that both others missed). At real-time pace on 60 s of talk: text arrives
0.7–1.9 s (p50 1.2 s) after a segment closes, i.e. ≈ 1.7 s after the speaker stops (Google final
≈ 0.8 s); but lines are shorter (11 vs 7 per minute), so the **average delay per character is the
same, p50 4.0 s for both**. A 90 s file is recognized in 2.3–5 s. NAS → api.deepseek.com: TLS
65 ms. Rate limit: 50 requests in flight per account (3 rooms × 2 = 6).

Cost: $0.116 per hour of audio ($0.058 limited-time price), billed per second, each request rounded
up to a whole second — with ~11 segments a minute that is ≈ +9 %, and ~97 % of the audio is sent:
**≈ $0.12 per stream-hour (≈ ¥0.85), ≈ $0.06 at the limited-time price.** The ¥50 balance
of 2026-12-02 covers ≈ 55–115 stream-hours.

Rehearse / compare: `sttbench segments -pcm a.pcm` (offline, free) shows the cuts;
`sttbench bench -pcm a.pcm -providers deepseek[,google,apple] -deepseek-key-file …` runs the real
client at real-time pace (billed).

## STT backup: Apple on-device recognizer (2026-11-30)

The primary is Google or (since 2026-12-02) DeepSeek; below, "Google" means whichever is primary.
`stt.fallback` adds a **backup** that is used only while the primary
is down: Apple's on-device SpeechAnalyzer (`SpeechTranscriber`) on the Mac mini, served by
`tools/apple-stt-server` (WebSocket, `ws://192.168.1.211:8790/v1/stream`, shared secret; see its
README). **Off unless `enabled: true`.** Read when a pipeline starts (like `alt_langs`).

```yaml
stt:
    provider: google
    credentials: google-credentials.json
    fallback:
        enabled: true
        provider: apple
        url: ws://192.168.1.211:8790/v1/stream
        secret_file: apple-stt-secret      # relative to the config; root 0600 on the NAS
        # engine: transcriber   fail_threshold: 3   fail_min_sec: 20   fail_window_sec: 60   probe_interval_sec: 60
        # recover_after: 2   backup_cooldown_sec: 120   segment_sec: 300   (defaults)
```

Switching (`internal/agent/stt_loop.go`, policy in `internal/stt/failover.go`):
- To the backup only after **3 consecutive failed Google streams spanning ≥ 20 s** (a burst
  of fast 429/503s is not an outage), or Google failing for **≥ 60 s** with ≥ 2 failures.
  305 s rotations, language-lock rebuilds and a stream that ran > 1 min count as healthy;
  failures while every output is paused / `Audio Timeout` don't count. Logged WARN
  `primary STT unavailable, switching to backup recognizer primary=…` (before 2026-12-02: `Google STT unavailable…`).
- Google unreachable used to hang silently: the client library waits for a connection
  (default timeout 5000 s), so `StreamingRecognize` never returned and nothing reconnected.
  Now a stream that does not open within 15 s, or whose audio `Send` blocks for 20 s (dead
  connection), ends with `stt.ErrGoogleStalled` ("Google not responding") and counts as a failure.
- One goroutine (`audioPump`) reads the pipeline audio; each stream reads a view that is closed
  when the stream ends, so a feeder goroutine that outlives its stream (blocked while paused)
  can never take audio meant for the next stream.
- While on the backup a prober opens a real Google stream with 0.5 s of silence every 60 s;
  **2 good probes in a row** end the backup stream gracefully (finals flushed) and Google
  resumes: WARN `primary STT recovered, switching back from backup recognizer`. (DeepSeek primary: the probe
  is 1 s of silence sent to the ASR API.)
- Backup unreachable (Mac mini off/rebooting, wrong secret …): ERROR `backup STT failed, going
  back to retrying the primary`; the loop retries Google exactly as without a backup and leaves the
  backup alone for 120 s. The pipeline never stops because of the backup.
- Backup results: one language only (the streamer's `source_lang`; no `alt_langs`, so no
  language lock), confidence 0, lowercase language code like Google (`ja-jp`). Backup streams
  are cut every 5 min and after 60 s without audio (paused) — both reconnect at once.

Quality (measured 2026-11-30 on 向日葵 5th-anniversary 3D Live replay, ja-JP, real-time pace,
same audio to both at once; "divergence" = CER of Apple against Google, Google is not ground truth):

| sample (3 min) | Apple transcriber vs Google | Apple dictation vs Google |
|---|---|---|
| talk 1 / talk 2 | 17 % / 15 % | 28 % / 28 % |
| superchat name reading | 28 % (names garbled, as are Google's) | 32 % |
| singing (2 min) | 37 % | 68 % |
| noisy clip, child voice | both nonsense; Apple emits ~2× more text | — |

Final latency (speech end → final) p50 Google 0.75 s, transcriber 0.6–0.8 s; sentence length
p50 Google 9 s, transcriber 11–12 s. Talk translates to readable Chinese; names and noisy
segments are worse than Google, and on noise Apple produces more confident junk. Dictation
(default preset) held a final for 60–150 s and is less accurate — use `transcriber`; `fast=1`
(set by LiveSub) is required. Cost on the Mac: ≈ 3–4 % of one core and ≈ 50–75 MB per stream
(system XPC `localspeechrecognition`), nothing while idle besides the node front (~50 MB).

Rehearse without Bilibili: `sttbench drill` (cmd/sttbench) runs the real loop on a file with
Google pointed at a refused endpoint for the first N seconds; `sttbench bench` compares providers.

## Translation model selection (measured 2026-07-26, historical)

Then-current: **`gemini-3.1-flash-lite`**. Live subtitles are a sub-second, non-reasoning
workload — pick on latency first, then on idiom accuracy. Benchmarked on a real
failing line (`守ると見せかけて 私は攻める。あ 待って待って登れなかった。少し。`):

| model | latency | verdict |
|---|---|---|
| `gemini-3.1-flash-lite` | **0.78s** | **current** — fastest, and the only one that renders 「少し」 correctly as "差一点" |
| `gemini-3.5-flash-lite` | 0.80s | ok, but mistranslates the trailing 「少し」 as "稍微等下" |
| `gemini-3.5-flash` | 0.88s | usable **only with `thinkingConfig.thinkingBudget = 0`**; same 「少し」 miss |
| `gemini-3.6-flash` | 2.35s | rejected `thinkingBudget: 0` (HTTP 400) at the time; accepts it as of 2026-10-14 |
| `gemini-2.5-flash-lite` | — | previous default; retired after the 2026-07-26 degeneration incident |

Gotcha that makes a good model look broken: 3.x are reasoning models. With a small
`maxOutputTokens` (e.g. 200) the thinking budget eats the whole allowance and you get
`finishReason: MAX_TOKENS` with a truncated answer or a leaked draft
("Drafting translations (aiming for…"). That is a *budget* symptom, not model quality —
set `thinkingBudget: 0` (where supported) before judging a model.

**Never trust raw model output on the wire.** Any model can fall into a token-repetition
loop on low-confidence STT input; `internal/controller` drops degenerate output before
sending (see `degenerate_test.go` for the incident payload).

Meaningless lines are filtered too (`internal/controller/junk.go`, 2026-10-22): before
translation the agent drops empty STT results, pure punctuation, lone particle fragments
(「た。」「と。」…) and Google STT placeholders (`Unitelligible。` (sic), `Foreign speech`,
which arrive with 0.8–0.9 confidence and, being detected as Mandarin, used to bypass
translation straight into the room). Before queueing, the controller drops
punctuation-only text, bracketed annotations (`（嚼 嚼 / 咬 咬）`, `[音乐]`) and model
refusals; the splitter no longer sends a lone `。` tail. STT confidence is intentionally
not used — real speech often scores 0–0.2.

## Bilibili cookie auto-refresh (2026-10-28)

`internal/auth/refresh.go` runs Bilibili's official web cookie refresh (same flow as
bili-digest `refresh.py`): cookie/info → correspond (RSA-OAEP-SHA256 `refresh_<ms>`)
→ cookie/refresh → nav verify (isLogin + same mid) → write → hot-swap → confirm/refresh.
- `refresh_token` comes from the QR poll response and lives in `bili_accounts.refresh_token`
  in `configs/users.db` next to the cookies (plain SQLite; the store chmods
  users.db/-wal/-shm to 0600 on open). Accounts added before this have no token:
  re-scan once to enable auto-refresh (panel column 自动续期 shows 缺 refresh_token).
- The old row is untouched until the new cookie passed nav; the write is a CAS on the
  old SESSDATA. `OnPersisted` hot-swaps the bot pool and restarts danmaku listeners that
  used the account *before* confirm invalidates the old cookie. Per-account mutex
  serializes the 6h health check and the admin button (`POST /api/admin/bili-account/refresh?id=&force=1`).
- No notification channel exists: failures are logged at Error with the failed step and
  stored in `refresh_status`/`refresh_error` (shown in the admin panel). Never log cookie
  or token values; `RefreshError` details are step + HTTP status / API code only.

## Dependencies
- `github.com/MatchaCake/bilibili_dm_lib` — Danmaku sending
- `github.com/MatchaCake/bilibili_stream_lib` — Stream monitoring & audio capture
- `cloud.google.com/go/speech` — Google STT (DeepSeek ASR is plain HTTPS, no SDK)
- `google.golang.org/genai` — Gemini
- `github.com/mattn/go-sqlite3` — SQLite
- `github.com/fsnotify/fsnotify` — Config hot reload
- ffmpeg (system binary)

## Build & Deploy
```bash
go build -o livesub ./cmd/livesub
# Docker (one container per streamer):
docker build -t livesub .
docker run -v ./configs:/app/configs livesub
```

## Data
- `configs/users.db` — SQLite (users, sessions, accounts, audit)
- `configs/transcripts/` — CSV per stream session (5 columns: time, source_lang, source, target_lang, translated)

## Git
- Author: MatchaCake <MatchaCake@users.noreply.github.com>
- No Co-Authored-By lines
