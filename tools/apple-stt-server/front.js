// livesub-apple-stt network front (run by ~/.local/node/bin/node under launchd, KeepAlive).
//
// Why node: this Mac's application firewall silently drops data written to a LAN socket by
// any program it does not know — our ad-hoc-signed Swift binary, and even /usr/bin/perl or
// /usr/bin/ruby when launchd hands them an accepted socket (logged as "default drop action",
// no prompt). Node.js is Developer ID signed, and "automatically allow downloaded signed
// software" is on, so it may listen (HappyClaw's node already serves *:4000 the same way).
// This process only moves bytes: per connection it starts the recognizer
// (`livesub-apple-stt serve`, HTTP + WebSocket + Apple SpeechAnalyzer) with pipes as its
// stdin/stdout. Idle: one sleeping node process, no recognizer running.
//
//   node front.js --listen 192.168.1.211:8790 [--listen 100.x.y.z:8790] [--max-conns 8] -- <bin> serve [args]
'use strict';
const net = require('net');
const { spawn } = require('child_process');

const argv = process.argv.slice(2);
const dd = argv.indexOf('--');
if (dd < 0 || dd === argv.length - 1) { console.error('usage: front.js --listen host:port ... -- <bin> [args]'); process.exit(2); }
const opts = argv.slice(0, dd), child = argv.slice(dd + 1);
const listens = []; let maxConns = 8;
for (let i = 0; i < opts.length; i++) {
  if (opts[i] === '--listen') listens.push(opts[++i]);
  else if (opts[i] === '--max-conns') maxConns = parseInt(opts[++i], 10);
}
const log = (m) => process.stderr.write(`${new Date().toISOString()} [front ${process.pid}] ${m}\n`);
let active = 0;

function onConn(sock) {
  if (active >= maxConns) { log(`refusing ${sock.remoteAddress}: ${active} connections open`); sock.destroy(); return; }
  active++;
  sock.setNoDelay(true);
  const peer = (sock.remoteAddress || '-').replace(/^::ffff:/, '');
  const p = spawn(child[0], child.slice(1), { stdio: ['pipe', 'pipe', 'inherit'], env: { ...process.env, LIVESUB_STT_PEER: peer } });
  let done = false;
  const finish = () => { if (!done) { done = true; active--; } };
  sock.pipe(p.stdin);
  p.stdout.pipe(sock);
  p.stdin.on('error', () => {});
  sock.on('error', () => { p.stdin.destroy(); });
  sock.on('close', () => { if (!p.stdin.destroyed) p.stdin.end(); });
  p.on('error', (e) => { log(`spawn failed: ${e.message}`); sock.destroy(); finish(); });
  p.on('exit', (code, sig) => {
    if (code !== 0) log(`recognizer for ${peer} exited code=${code} signal=${sig || '-'}`);
    p.stdout.on('end', () => sock.end());
    finish();
  });
}

function listen(spec) {
  const i = spec.lastIndexOf(':');
  const host = spec.slice(0, i), port = parseInt(spec.slice(i + 1), 10);
  const srv = net.createServer(onConn);
  srv.on('error', (e) => {
    // e.g. EADDRNOTAVAIL at login before the LAN / Tailscale address is up: retry, don't die.
    log(`listen ${spec} failed: ${e.code || e.message}; retrying in 30s`);
    setTimeout(() => listen(spec), 30000);
  });
  srv.listen({ host, port, exclusive: true }, () => log(`listening on ${spec}`));
}
listens.forEach(listen);
process.on('SIGTERM', () => { log('SIGTERM, exiting'); process.exit(0); });
