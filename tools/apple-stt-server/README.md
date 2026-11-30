# livesub-apple-stt — backup speech recognition on the Mac mini

LiveSub's backup STT: Apple's on-device **SpeechAnalyzer** (`SpeechTranscriber`, macOS 26+)
behind a small WebSocket service on the Mac mini. LiveSub (NAS, Docker) uses it only while
Google Cloud STT is down — see "STT backup" in the repo `CLAUDE.md`.

- **No authorization, no prompt.** SpeechAnalyzer modules are not covered by the
  `SFSpeechRecognizer` authorization flow; no microphone is used (audio comes from LiveSub);
  models are never downloaded by the service. Verified with the tccd log while running under
  launchd: no TCC request from these processes.
- **Network**: `front.js` (resident, run by `~/.local/node/bin/node`, launchd KeepAlive) listens
  on `192.168.1.211:8790` and the Tailscale address `:8790` — explicit addresses, LAN/Tailscale
  only, not on any Cloudflare tunnel. Per connection it starts `livesub-apple-stt serve` with
  pipes as stdin/stdout. Idle cost: one sleeping node process (~50 MB RSS, 0 % CPU).
- **Why node in front**: the Mac's application firewall is on. It silently drops data that an
  unknown program writes to a LAN socket — the ad-hoc-signed Swift binary, and also
  `/usr/bin/perl` / `/usr/bin/ruby` when launchd hands them an accepted socket
  (`socketfilterfw`: "Performing default drop action"; no prompt). Node.js is Developer ID
  signed ("automatically allow downloaded signed software" is on), the same way HappyClaw's
  node serves `*:4000`.
- **Auth**: `Authorization: Bearer <secret>`; the secret lives in the login keychain
  (account `happyclaw`, service `livesub-apple-stt`) and is read per session with
  `/usr/bin/security` (the item's creator, so no keychain prompt). On the NAS it is
  `configs/apple-stt-secret` (root, 0600). Never logged. The connection is plain `ws://`: the
  secret crosses the home LAN in clear (Tailscale is encrypted). Accepted because the service is
  LAN/Tailscale-only and carries public live-stream audio; the secret only gates use of the
  Mac's recognizer. Put TLS in front before ever exposing it further.
- **Limits**: 3 concurrent recognition sessions (flock slots; the 4th gets HTTP 503), 8 open
  connections; the request head must arrive within 10 s; a session ends after 60 s without
  audio or 2 h. Load per session is in the system
  XPC service `localspeechrecognition`: transcriber ≈ 3–4 % of one core and ≈ 50–75 MB per stream
  (dictation ≈ 25–30 %, ≈ 250 MB).

## Protocol

```
GET /healthz            → 200 {"ok":true,"service":"livesub-apple-stt","version":"1.0.0"}
GET /healthz?deep=1     → also checks the ja-JP model (503 if not installed)
GET /v1/stream?lang=ja-JP&engine=transcriber&fast=1   (WebSocket, Authorization: Bearer …)
  client → binary PCM s16le 16 kHz mono; text {"type":"end"} to finish
  server → {"type":"ready","engine":"transcriber/ja-JP+fast"}
           {"type":"interim","text":…,"start":s,"end":s}   volatile hypothesis (replaces the last)
           {"type":"final","text":…,"start":s,"end":s}     audio seconds since stream start
           {"type":"error","code":…,"message":…} | {"type":"done","reason":"end|idle|max_duration"}
```

`engine=transcriber` (default) beat `dictation` on every Japanese stream sample (15–17 % vs 28 %
divergence from Google on talk, see `CLAUDE.md`) and costs a tenth of the CPU. `fast=1` (fast /
frequent finalization) is what LiveSub sends; without it dictation holds a final for 60–150 s.

## Install / operate

```sh
cd tools/apple-stt-server
./install.sh                     # build → ~/Library/Application Support/livesub-apple-stt, load the agent
./install.sh --uninstall         # unload + remove the plist (binary and logs kept)
B="$HOME/Library/Application Support/livesub-apple-stt/bin/livesub-apple-stt"
"$B" status                      # which models are ready (ja-JP / zh-CN / en-US)
"$B" install-assets --lang ja-JP --engine transcriber   # download a model (no prompt, no audio)
"$B" selftest a.pcm --lang ja-JP --fast 1   # stream a file locally (16 kHz mono s16le), JSON lines
curl http://192.168.1.211:8790/healthz
launchctl kickstart -k gui/$(id -u)/com.matchacake.livesub-apple-stt   # restart
```

- LaunchAgent: `~/Library/LaunchAgents/com.matchacake.livesub-apple-stt.plist`
- Log: `~/Library/Logs/livesub-apple-stt/server.log` (one line per session; trimmed at 20 MB)
- Models are reserved per bundle id (`com.matchacake.livesub-apple-stt`, max 5 locales); a new
  language needs `install-assets` once.
- If the LAN/Tailscale address is not up when the agent starts, front.js retries the bind every 30 s.
- Unavailable while the Mac mini is off, asleep or rebooting (until login): LiveSub then simply
  keeps retrying Google, as it did before the backup existed.
