# CLAUDE.md — LiveSub

## Overview
Real-time Bilibili live stream translator. One Docker container per streamer. Captures audio via ffmpeg, transcribes with DeepSeek ASR (primary since 2026-12-02; Google Cloud STT stands in while DeepSeek is down and is one config line away, Apple on-device as last backup), translates with DeepSeek-V4.1-Flash (primary since 2026-12-03; the Gemini model chain stands in per line and while DeepSeek is down, one config line away), sends translated danmaku to Bilibili via bot pool. Web control panel with multi-user auth.

## Module
`github.com/christian-lee/livesub`

## Architecture
```
Agent (per streamer):
  ffmpeg (PCM) → STT (DeepSeek ASR | Google; Apple backup) → Translation Fan-out (DeepSeek | Gemini; Gemini behind DeepSeek) → Controller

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
- `internal/controller/` — Translation routing, ordered sender, pause control; `junk.go` / `filler.go` line filters
- `internal/streamurl/` — Bilibili stream URL with fallbacks (legacy → v2 → room accounts), plain-words reasons
- `internal/health/` — per-room pipeline state (panel hint, `/healthz` for the Mac alert job)
- ffmpeg capture and the live monitor come from `bilibili_stream_lib`
- `internal/stt/` — `deepseek.go` DeepSeek ASR primary (whole-file API, balance query) + `segmenter.go` (cuts live audio at pauses); `google.go` Google Cloud STT streaming client; `apple.go` backup recognizer client, `failover.go` switch policy + Google probe
- `internal/agent/stt_loop.go` — recognizer chain DeepSeek → Google → Apple (switching, probing, graceful hand-over)
- `tools/apple-stt-server/` — the backup recognizer service on the Mac mini (Swift + node front, own README)
- `cmd/sttbench/` — compare recognizers on recorded audio (`bench`, providers google/apple/deepseek), show DeepSeek segmentation offline (`segments`), rehearse failover (`drill`); never touches Bilibili
- `internal/translate/` — `Translator` interface; `gemini.go` Gemini model chain, `deepseek.go` DeepSeek chat client, `failover.go` DeepSeek primary + Gemini stand-in (target lang per-call); `cmd/livesub/translate_setup.go` picks one per room (`livesub translate-test`)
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

## Translation primary: DeepSeek (2026-12-03)

`translation.provider: deepseek` makes **DeepSeek-V4.1-Flash** the translator (`POST
https://api.deepseek.com/chat/completions`, model id **`deepseek-flash`** — the API name; "DeepSeek-V4.1-Flash"
is the version, docs https://api-docs.deepseek.com/quick_start/pricing). **Switch back = `provider: gemini`**
(read for **every line** from the hot-reloaded config — reaches rooms that are already live, no restart; WARN
`translate provider changed for a running room (config)`). Per room: `streamers[].translation_provider:
gemini|deepseek` (config.yaml only; the panel form keeps it). Key: **the speech recognizer's**
(`stt.deepseek.api_key_file` / `$DEEPSEEK_API_KEY`), re-read at most every 30 s — one key, one file; never in logs
or errors (DeepSeek's 401 text quotes a masked key tail: replaced by `[key]`). A new key after a refused key / no
balance is probed with the next line instead of after 10 min.

```yaml
translation:
    provider: deepseek            # gemini = the old behaviour, exactly
    api_key: …                    # Gemini, now the stand-in
    model: gemini-3.8-flash
    fallback_models: [gemini-3.7-flash, gemini-3.6-flash]
    # deepseek: { model: deepseek-flash, timeout_sec: 4, fail_after: 3, probe_sec: 60, balance_probe_sec: 600 }  (defaults; read at startup)
```

- **Thinking is ON by default** on `deepseek-flash` (`/models`: effort default `high`): every request sends
  `thinking: {type: disabled}`. `max_tokens` = 2×source runes + 64 (≤ 1024); `finish_reason: length` = failure.
  Only `finish_reason: stop` is accepted
  (`content_filter`, `insufficient_system_resource`, `aborted` = partial text = failure). Not streamed (the line is
  needed whole). A `<think>…</think>` block in the content is stripped; an unclosed one,
  or empty output, is a failure. `reasoning_content` is never read.
- **Prompt:** the same text as Gemini's (`instructions()` in prompt.go), but as a **system** message with the line
  alone as the **user** message. In one user turn (Gemini's layout) DeepSeek answered 「Never.」 with "The source
  text for translation is missing—only the instructions were provided…" (1 of 177 lines) and romanized more
  katakana (Pabron, Tadashikaru, Kasan, Matryoshka, Emblem, Banpabu: 6 → 2 of the 31 problem lines, retested).
- **Every reply goes through `checkResult`** (quality.go: source language / romaji / commentary): rejected → that
  line is translated by Gemini (a rejected-but-`keep` DeepSeek reply is still sent if Gemini fails too). On the
  177-line sample 4 replies would have been rejected (3 romaji, 1 commentary). Not counted as an outage.
- **Failover** (`internal/translate/failover.go`, one instance shared by all rooms = one account):
  - A failed DeepSeek call (error, **4 s timeout**, 429, 5xx, empty) → **that line goes to Gemini** (no line lost;
    worst case 4 s + Gemini). WARN `translate: deepseek failed, this line goes to gemini … failures=1/3`.
  - **3 failures in a row**, or **at once on 402 (no balance) / 401 / 403 (key refused)** → every line goes straight
    to Gemini: WARN `translate switched provider from=deepseek to=gemini reason="3 failures in a row"` (or
    `"no balance (HTTP 402)"`, `"key refused (HTTP 401)"`).
  - **Coming back:** the first line after 60 s is a probe (DeepSeek first, Gemini if it fails); one good probe →
    WARN `translate switched provider from=gemini to=deepseek reason="deepseek recovered" after=…`. A failed probe
    doubles the wait (≤ 10 min), so does failing again within 5 min of coming back. Out of balance / key refused:
    every 10 min, first the free `GET /user/balance` — no billed call while it says `is_available: false`, except a
    real probe once an hour and whenever the balance check itself fails. Probes: INFO `translate probe: staying on
    gemini provider=deepseek err=… next_probe=…`. Only one probe in flight; the other lines go to Gemini.
  - A cancelled line (stream ending) counts as nothing.
- **Logs:** startup `translate setup provider=deepseek effective=deepseek model=deepseek-flash key=ok backup=gemini
  backup_models=[…]` (+ `room_<name>=gemini` for pinned rooms); each room going live `translate provider configured
  name=… provider=deepseek model=deepseek-flash backup=gemini … on_backup_now=false`. Key missing → ERROR
  `translation provider is deepseek but its API key is unavailable; using Gemini`.
- **Check a deployment without a live room:** `docker exec livesub livesub translate-test
  /home/christian-lee/Projects/livesub/configs/config.yaml 团长 'テストです。'` — same config, same choice, same
  failover; prints who translated it (deepseek / gemini standing in), latency and the translation (billed, < ¥0.001).

Measured 2026-12-03 (Mac → official API, 12:30–12:50 Beijing = off-peak; 177 real lines: every 6th line of the
2026-12-02 团长 stream (DeepSeek ASR, lots of singing, zh/ja/en/ko mixed) + 20 lines of 2026-11-22; the Gemini
translations are what went out on those nights):

| | DeepSeek `deepseek-flash` | Gemini `gemini-3.8-flash` (thinkingBudget 0) |
|---|---|---|
| line latency p50 / p95 / max | **0.48 / 0.77 / 1.3 s** (first token 0.26 / 0.54 s) | 2.44 / 5.12 / 16.8 s (30 lines; first token 2.2 / 5.1 s) |
| failures | 0 / 240 calls | 85 failed calls (504 DEADLINE_EXCEEDED, 10 s each) on 936 lines on 2026-12-02 |
| quality (read line by line) | equal on ~150 / 177; worse on ~15 (katakana names romanized or garbled — fewer with the system-message layout —, misread garbled ASR / lyrics: アイロに → 熨斗, 振り返して → 回头看); better on ~5 (ニトリ → 宜得利 where Gemini said 宜家; 年長いくつ → 你多大年纪) | |
| commentary / refusal / thinking leaked | 1 (「Never.」, fixed by the system message), 0, 0 | 0 |

Cost (per 1M tokens, CNY; peak = weekdays 9–12 and 14–18 Beijing, off-peak half): input ¥2 (cache hit ¥0.04),
output ¥8. A line is ≈ 235 input + 13 output tokens; a stream makes ≈ 450 lines/hour → **≈ ¥0.13 per
stream-hour off-peak (21:00 streams), ¥0.26 at peak**. Gemini 3.8 Flash ($0.75 in / $3.75 out until 2026-12-31,
double from 2027-01-01) ≈ $0.12 (≈ ¥0.8) per stream-hour. With DeepSeek ASR (≈ ¥0.4/h at its limited-time price)
the one balance pays ≈ ¥0.55 per stream-hour (≈ ¥1 after the ASR offer ends); 25–35 stream-hours a month ≈ ¥15–20.

## Translation model chain (2026-10-14)

Gemini: the primary with `translation.provider: gemini`, else the stand-in behind DeepSeek (above).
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
are read when a stream starts (a running stream keeps its recognizer). With DeepSeek primary,
Google stands in while DeepSeek is down and Apple is the last backup (see "STT recognizer chain").

```yaml
stt:
    provider: deepseek                 # google | deepseek
    credentials: /…/configs/google-credentials.json   # kept for switching back
    deepseek:
        api_key_file: deepseek-api-key # relative to the config; root 0600 on the NAS. Else $DEEPSEEK_API_KEY
        # max_segment_sec: 15   pause_ms: 500   timeout_sec: 10   max_inflight: 2   fail_after: 3  (defaults)
        # google_fallback: true   balance_probe_sec: 600                                       (defaults)
    # filler_filter: { enabled: true, extra: [], keep: [] }                                    (defaults)
    fallback: { … apple, unchanged … }
streamers:
    - name: …
      # stt_provider: google   # pin this room's recognizer (e.g. lots of singing); empty = stt.provider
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
- Failure → failover: 3 failed segments in a row (1 if none succeeded yet in this stream) end the
  stream with an error that counts like a failed Google stream; 401/402/403 (bad key / **no
  balance**: `Insufficient Balance`) switch **at once** (no failure run). Where to: see "STT
  recognizer chain" below — Google first, then the Apple backup.
- Results carry the streamer's `source_lang` (like the backup). DeepSeek writes Chinese when the
  streamer speaks Chinese (thanks to viewers, mixed zh/ja clips) — and sometimes for Japanese
  audio (「哦，对。」 for 「あ、そう」, measured 2026-12-02). Laughs / exclamations come back as
  哈哈 / 啊 / えー lines: dropped by the filler filter (below).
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

## STT recognizer chain: DeepSeek → Google → Apple (2026-12-02)

With `provider: deepseek` a stream uses, in this order, the first recognizer that works:
**DeepSeek → Google → Apple backup**. Google is in the chain when its credentials file
(`stt.credentials` / `$GOOGLE_APPLICATION_CREDENTIALS`) is readable and `stt.deepseek.google_fallback`
is not `false`; Apple when `stt.fallback` is active. With `provider: google` (or a room pinned to
google) it is **Google → Apple**, exactly as before. Code: `internal/agent/stt_loop.go` (`runTiers`:
each tier is the old reconnect loop; while a tier is down the tier below runs and the tier is probed).

- **At stream start** (each pipeline) the free balance endpoint is asked first (3 s timeout): only an
  explicit `is_available: false` makes the stream start on Google right away, with no audio spent on
  a refused segment (WARN `STT precheck: DeepSeek balance used up, starting on the next recognizer`).
  Any error (network, proxy, 401 on that path) changes nothing. Running out *mid-stream* costs the
  one refused segment (usually 2–6 s, ≤ 15 s). With a custom `stt.deepseek.url` the balance URL is
  the same host and path prefix + `/user/balance` (or set `balance_url`).
- **Leaving DeepSeek:** no balance (402) or key refused (401/403) → at once; otherwise the usual run
  (3 failed streams spanning ≥ 20 s, or failing for ≥ 60 s with ≥ 2 failures). **Leaving Google**
  (when it is standing in): the same rule → Apple. Apple failing → back to retrying the tier above
  it, Apple left alone for 120 s (unchanged).
- **Coming back:** the tier that was left is probed in the background — DeepSeek 1 s of silence
  every 60 s, 2 good probes; Google 0.5 s of silence every 60 s, 2 good probes. **No balance:**
  probed every **10 min** (`balance_probe_sec`), and first with the free `GET /user/balance`: no ASR
  request while it says `is_available: false` — except a real probe once an hour anyway, and always
  when the balance check itself fails (a 402 is not billed; a broken balance API must not keep
  DeepSeek off for good). One good ASR probe switches back. While DeepSeek is down and Google is standing in, Google can itself fall to
  Apple and come back; DeepSeek recovering ends whichever is running. Each new DeepSeek outage gives
  Google a clean start (its failures from an earlier episode are forgotten). Without the Apple backup
  a Google that cannot start backs off and retries (it never ends the pipeline).
- Probe timing lives on the Agent's switch state, so a pipeline restart (ffmpeg/CDN reconnect) does
  not push the next probe back; the same route taken again after a restart is logged at Info
  (`STT still on the lower recognizer (pipeline restarted)`), not as a new switch. A recognizer that
  fails again within 5 min of coming back is probed half as often each time (≤ 10 min) — no flapping.
- Known limit: with every output paused, an Apple stream only notices a recovery when the server
  ends the idle stream (≤ 60 s); nothing is lost (nothing is being sent while paused).
- **No lost lines:** the running stream is ended by closing its audio view — the recognizer sees the
  end of its audio and flushes (Google: finals for what it heard; Apple: `end`), and only then the
  next one starts. A stream that does not end within 10 s (`stopGrace`) is cancelled. The prober,
  the stop watcher and the merged stop channel all end with the tier (`TestTierSwitchingLeaksNoGoroutines`).
- **Logs — one line per switch** (WARN): `STT switched recognizer name=… from=deepseek to=google
  reason="no balance (HTTP 402)" last_err=…`, `… from=google to=apple reason="3 failures in a row"`,
  `… from=google to=deepseek reason="deepseek recovered" after=…`. Probes: INFO `STT probe failed,
  staying on the lower recognizer recognizer=deepseek err="balance still used up" next_probe=10m0s`.
  Startup: `STT setup … google_secondary=true chain="deepseek > google > apple"` (+ `room_<name>=google`
  for pinned rooms); each stream `STT secondary configured provider=google behind=deepseek`.
- Cost of standing in: Google ≈ $2 per stream-hour while it runs (its old price) — only while DeepSeek
  is down.

**Per-room recognizer:** `streamers[].stt_provider: google|deepseek` overrides `stt.provider` for that
room (read when the room goes live). For rooms that sing a lot — DeepSeek is worse than Google at
singing (47 % vs 37 % divergence on the 2026-12-02 sample). No room has one by default. It is a
config.yaml-only setting: the panel's streamer form does not show it, and saving that form keeps it
(so does `alt_langs` since 2026-12-02 — the form never sent it, and every panel edit used to wipe it).

**Balance alert** (Mac mini, not LiveSub): launchd `com.matchacake.livesub-deepseek-balance` runs
`~/worker-runs/bin/jobs/livesub-deepseek-balance.py` hourly (through `quiet-job.py`). It reads the key
from the Mac keychain (`-a happyclaw -s livesub-deepseek-api-key`; keep it the same as the NAS key
file), asks `GET https://api.deepseek.com/user/balance` (free), and messages the **ops alert bot**
(via `notify-report.py`, `NOTIFY_SERVICES=chris-ops-alert-telegram-bot`): below **¥10** (≈ 18
stream-hours at ¥0.55 = ASR ¥0.4 + translation ¥0.13+; the same balance pays for translation since 2026-12-03) once, then at most once a day, reset when the balance is back above; used up →
one message, and one more when LiveSub has really switched a room away for lack of balance (it greps
the NAS log for the switch line over `ssh nas-admin`); key refused or 6 h of failed checks → once a
day. `--dry-run`, `--test`; threshold `--threshold` / `$LIVESUB_DS_THRESHOLD`. State
`~/Library/Application Support/livesub-deepseek-balance/state.json`, log
`~/Library/Logs/livesub-deepseek-balance/check.log`. Stop: `launchctl bootout gui/$(id -u)/com.matchacake.livesub-deepseek-balance`.

**Filler filter** (`internal/controller/filler.go`, DeepSeek results only): a DeepSeek line that is
*nothing but* fillers / laughter is dropped before translation (log `skipping junk STT reason="filler
only"`). After removing punctuation, spaces, ー/〜 and small っ (katakana folded to hiragana): built-in
fillers ja あ え お ん わ へ ほ ふ は ひ (alone or 3+ times; doubled only お ふ へ ひ は ほ わ — ええ/ああ mean
"yes", んん "no"; never combined with others: あお, えん, あほ are words), うん えと ええと あのう へえ はあ ふう
わあ おや あら; zh 啊 嗯 呃 额 哦 噢 喔 唔 哇 呀 诶 欸 哎 唉 哼 啦 哎呀 哎哟 嗯哼 哈哈 呵呵 嘿嘿 嘻嘻 (哈 呵 嘿 嘻
only as laughs: 嘻哈 is kept); en ah(h) oh(h) uh(h) um(m) hm(mm) mm(m) eh ha heh hehe huh — or several
of them (うんうん, 啊哈哈); laughter あはは/えへへ/うふふ/ははは at any length; う/ら/w 3+ times (ううう,
ららら, www). Text is NFKC-normalized first (ｗｗｗ, ﾊﾊﾊ). Never: はい, ええ, ああ, ううん, いや, よいしょ, あの,
まあ, 好, 对对对, 何何, ママママ, ララ — any line with one real word in it is kept whole.
Config `stt.filler_filter`: `enabled: false` turns it off; `extra: [よいしょ]` adds words; `keep: [うん]`
takes built-ins out. Read when a room goes live. Google results never go through it (Google does not
write laughs out, and had no such filter); nor do Apple backup results.
Replay 2026-12-02: on 74,817 real source lines (134 transcripts, Google era) it would drop 307
(0.41 %): うん 106 (all sent as 「嗯。」), え 25, あー 22, は 22, えーっと 18, あ 16, えー 14 … laughs, ららら;
no line with content (checked every distinct line). An earlier version also dropped 对对对 / 何 何？ /
ママ ママ, and the review found ええ / 嘻哈 — the rules above exclude them now. DeepSeek's own lines:
on 10 short segments (≤ 2.6 s) laughter and noise came back as **empty text** (already skipped); in
its whole-file transcripts 23 of 266 clauses were pure fillers (啊, 嘿嘿嘿, 哈哈哈哈哈, うん, あ …).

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
  `STT switched recognizer from=google to=apple reason=…` (until 2026-12-02 `primary STT unavailable,
  switching to backup recognizer`; before that `Google STT unavailable…`).
- Google unreachable used to hang silently: the client library waits for a connection
  (default timeout 5000 s), so `StreamingRecognize` never returned and nothing reconnected.
  Now a stream that does not open within 15 s, or whose audio `Send` blocks for 20 s (dead
  connection), ends with `stt.ErrGoogleStalled` ("Google not responding") and counts as a failure.
- One goroutine (`audioPump`) reads the pipeline audio; each stream reads a view that is closed
  when the stream ends, so a feeder goroutine that outlives its stream (blocked while paused)
  can never take audio meant for the next stream.
- While on the backup a prober opens a real Google stream with 0.5 s of silence every 60 s;
  **2 good probes in a row** end the backup stream gracefully (finals flushed) and Google
  resumes: WARN `STT switched recognizer from=apple to=google reason="google recovered"`. (DeepSeek: see
  the recognizer chain above.)
- Backup unreachable (Mac mini off/rebooting, wrong secret …): ERROR `backup STT failed, going
  back to retrying the recognizer above it`; the loop retries Google exactly as without a backup and leaves the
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

## Stream URL: fallbacks, retry pacing, "no subtitles" alert (2026-12-04)

**Incident:** 团长 (room 21396545) 2026-12-04 20:04–22:33, title 「【B限】Content Warning」: no subtitles for the
whole stream. Every 30 s, 303 times: `get stream url: api error 19001012: 调用bvc-play-url-one出错`. Cause: the
only request we made was the **legacy `room/v1/Room/playUrl`** (bilibili_stream_lib, anonymous, FLV only), and
Bilibili now serves some streams **only as HLS-fMP4** (no FLV, no TS) — the legacy request then answers 19001012
although `get_info` says live. Reproduced the same night on another live 虚拟Gamer room (22886883): legacy →
19001012, `getRoomPlayInfo` v2 → `http_hls/fmp4` avc/hevc/av1 only; ffmpeg 5.1 in the container reads its audio.
Same as https://github.com/DcC176/replay-radio/issues/1 (2026-11) and blrec #169. 「B限」 = Bilibili-only, not a
viewing restriction (the 19:00 「【B限】配音剧」 stream of the same room had FLV and worked anonymously). 19001012
is also what the legacy request answers for every offline room. `all_special_types: [50]` is on ordinary rooms too.

**`internal/streamurl`** (replaces `stream.GetStreamURL`; the monitor and the ffmpeg capture still come from
bilibili_stream_lib), in order, each step only if the previous failed:
1. legacy `playUrl`, anonymous — unchanged, so streams that always worked take the same path;
2. `xlive/web-room/v2/index/getRoomPlayInfo` anonymous, `protocol=0,1&format=0,1,2&codec=0,1&qn=0&platform=web&ptype=8&dolby=5&panorama=1`
   (no WBI signature needed as of 2026-12-04); picks FLV > HLS-TS > HLS-fMP4, AVC > HEVC > other, a non-`mcdn`
   host; URL = host + base_url + extra;
3. the room's own output accounts (config order, usable ones, ≤ 2): v2 then legacy with `SESSDATA` — for
   login-only streams. The cookie is only a request header; errors/logs carry step + code + message only.
Stops early on rate limiting (-352/-412/-509/-799, HTTP 412/429), and before the cookie step on "offline" /
network errors. Locked, password (`encrypted && !pwd_verified`) and hidden rooms → kind `restricted` ("有观看限制").
Kinds: `no_play_url`, `restricted`, `rate_limited`, `network`, `offline`, `other`; `(*Error).Reason()` is the
Chinese one-liner used by the panel and the alert.

**Retry pacing** (`internal/agent/start.go`): stream-URL failures wait **10 s, 30 s, 1, 2, 4, then 5 min**
(was 1 s doubling to 30 s for everything: 303 requests in 2.5 h → ~35). Other pipeline failures (ffmpeg/CDN 404,
STT) keep 1 s → 30 s. Logs: WARN `cannot get stream URL reason=… kind=… code=… tried="…"` on the first failure
and whenever kind/code changes, INFO `still cannot get stream URL failures=N down_for=… retry_in=…` otherwise,
ERROR `room is live but its audio cannot be fetched` once at 3 min, WARN `got stream URL again after_failures=N`.
A URL found by a fallback step logs INFO `got stream URL via="v2 anon" format=fmp4 codec=avc failed_first="v1 anon: 19001012 …"`.
**Telling causes apart next time:** `kind=no_play_url` + `v2 anon: … playurl_info is null` = Bilibili gives no
stream to anyone we have (login/fan-only or Bilibili-side); `kind=restricted` = locked/password/hidden;
`kind=rate_limited` = our IP/requests refused (check other rooms); `kind=offline` = monitor lag.
HLS note: an fMP4 stream adds a few seconds of latency, and its signed playlist URL can expire after ~1 h —
ffmpeg then exits and the pipeline restarts with a fresh URL in about a second (healthy runs reset the backoff).

**Health** (`internal/health`): per room `offline | starting | running | failing`; running = audio flowing and
the pipeline ≥ 20 s old (checked every second); a running pipeline with **no audio for 60 s** (ffmpeg alive, CDN
silent) is reported `failing` / `stalled` (WARN `audio stalled`) until audio comes back — it is not restarted for
that; `stuck` = live and not running for **≥ 3 min**. Panel: red line under the live badge (「⛔ 没有字幕：<reason>
(已持续 N 分钟, M 次尝试, 下次重试 …)」). **`GET /healthz`** (no login, LAN only: 404 for any request carrying
`X-Forwarded-For` / `Cf-Connecting-Ip` / `Cf-Ray` / `Cdn-Loop` / `X-Real-Ip` / `Forwarded` … or from a public address; 503 when a room is
stuck) returns every configured room's state, reason, code, failures, next try.

**Alert** (Mac mini, not LiveSub — no bot token on the NAS): launchd `com.matchacake.livesub-pipeline-watch`
runs `~/worker-runs/bin/jobs/livesub-pipeline-watch.py` every minute: reads `http://192.168.1.111:8899/healthz`,
messages the **ops alert bot** (`notify-report.py`, `NOTIFY_SERVICES=chris-ops-alert-telegram-bot`): one message
when a room is stuck (per stream session and reason kind; a changed reason may send one more; ≤ 4 per session,
recoveries included), one when it recovers, one when the room goes offline still stuck; `/healthz` unreachable for
10 min → one message, one when back. A LiveSub restart mid-stream starts over silently. `--dry-run` prints and
changes nothing. State `~/Library/Application Support/livesub-pipeline-watch/state.json`, log
`~/Library/Logs/livesub-pipeline-watch/check.log`; tests `~/worker-runs/livesub-playurl-fix/tests/test_pipeline_watch.py`
(`/usr/bin/python3` is 3.9: keep the script 3.9-compatible).

**Check a deployment without a live room of ours:** `docker exec livesub livesub stream-test [--skip-legacy]
[--seconds N] <room_id>` — any live room: prints each step tried, the URL's step/format/codec and reads N s of
audio with the same ffmpeg capture (anonymous steps only; no STT, no translation, no danmaku).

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
- `github.com/MatchaCake/bilibili_stream_lib` — Stream monitoring & audio capture (its `GetStreamURL` is no longer used: see Stream URL)
- `cloud.google.com/go/speech` — Google STT (DeepSeek ASR is plain HTTPS, no SDK)
- `google.golang.org/genai` — Gemini (DeepSeek translation is plain HTTPS, no SDK)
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
