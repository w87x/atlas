#!/usr/bin/env node
// scripts/web-smoke.mjs — read-only headless-Chromium smoke of the atlas web UI.
//
// Why this exists: a Svelte render-time crash in the questions UI shipped through three builds
// because nothing exercised the real UI — only `npm run build`. This script boots the SPA in a
// real browser, collects every uncaught page error (pageerror) for the whole run — any render
// crash fails the smoke — and walks the pages that render asks, WITHOUT ever answering or
// submitting anything (only clicks nav items, the .pinrow strip and the modal's close ×).
//
// Usage:  node scripts/web-smoke.mjs http://192.168.88.2:7777
// Exit:   0 SMOKE PASSED · 1 SMOKE FAILED · 2 bad usage / playwright not found.
//
// Playwright resolution: a local install wins; otherwise the global npx cache on this Mac.
// If neither works: `npm i -g playwright` (then this script finds it via the fallback path).

const FALLBACKS = [
  '/Users/danil/.npm/_npx/e41f203b7505f1fb/node_modules/playwright/index.mjs', // global npx cache
];

async function loadPlaywright() {
  try { return await import('playwright'); } catch {}
  for (const p of FALLBACKS) { try { return await import(p); } catch {} }
  return null;
}

const url = process.argv[2];
if (!url || !/^https?:\/\//.test(url)) {
  console.error('usage: node scripts/web-smoke.mjs <http://host:port>');
  process.exit(2);
}

const pw = await loadPlaywright();
if (!pw) {
  console.error('playwright not found — install it with `npm i -g playwright` (or as a devDependency) and retry');
  process.exit(2);
}

let failed = false;
const pageErrors = [];
const ok = (name, extra) => console.log(`ok   ${name}${extra ? ` — ${extra}` : ''}`);
const fail = (name, why) => { failed = true; console.log(`FAIL ${name} — ${why}`); };

let browser = await pw.chromium.launch();
let page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
page.on('pageerror', (e) => pageErrors.push(e.message));

const sleep = (ms) => page.waitForTimeout(ms);
// poll fn (a locator predicate or plain boolean fn) until true or timeout
async function until(desc, fn, timeoutMs) {
  const end = Date.now() + timeoutMs;
  while (Date.now() < end) {
    if (await fn()) return;
    await sleep(300);
  }
  throw new Error(`timed out after ${Math.round(timeoutMs / 1000)}s waiting for ${desc}`);
}
const count = (sel) => page.locator(sel).count();
const text = (sel) => page.locator(sel).first().textContent().then((t) => (t || '').trim()).catch(() => '');

// read the first status event a fresh /ws client receives (the server pushes it on connect)
function serverStatus(timeoutMs = 20000) {
  return new Promise((resolve, reject) => {
    if (typeof WebSocket === 'undefined') return reject(new Error('node has no WebSocket'));
    const u = new URL(url); u.protocol = u.protocol === 'https:' ? 'wss:' : 'ws:'; u.pathname = '/ws';
    const ws = new WebSocket(u);
    const t = setTimeout(() => { try { ws.close(); } catch {} reject(new Error('no status event in time')); }, timeoutMs);
    ws.onmessage = (m) => {
      let d; try { d = JSON.parse(m.data); } catch { return; }
      if (d.event !== 'status') return;
      clearTimeout(t); ws.close();
      resolve({ version: d.data?.version, asks: d.data?.asks, setup: !!d.data?.setup, starting: !!d.data?.starting });
    };
    ws.onerror = () => { clearTimeout(t); reject(new Error('websocket failed')); };
  });
}

// ── 1. page loads ────────────────────────────────────────────────────────────
// network paths to a busy home server occasionally stall on the one big asset transfer the
// boot needs (downloads/backups stealing the wifi) — one fresh-browser retry, not two red flags
let response = null;
try {
  response = await page.goto(url, { waitUntil: 'domcontentloaded', timeout: 45000 });
  if (!response || !response.ok()) throw new Error(`HTTP ${response ? response.status() : '?'}`);
} catch (e) {
  try { // one fresh-browser retry after a backoff
    await browser.close();
    await new Promise((r) => setTimeout(r, 30000));
    browser = await pw.chromium.launch();
    page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
    page.on('pageerror', (e) => pageErrors.push(e.message));
    response = await page.goto(url, { waitUntil: 'domcontentloaded', timeout: 45000 });
    if (!response || !response.ok()) throw new Error(`HTTP ${response ? response.status() : '?'}`);
    ok('page loads (after one retry)', `first attempt stalled: ${e.message.split('\n')[0].slice(0, 90)}`);
  } catch (e2) {
    fail('page loads', e2.message);
  }
}
if (!failed) ok('page loads', `${response.status()} ${new URL(url).host}`);

// ── 2. SPA boots: brand header + nav ────────────────────────────────────────
if (!failed) {
  try {
    await until('SPA boot (brand header, nav)', async () => (await count('.brand')) >= 1 && (await count('.ni')) >= 10, 30000);
    const pg = await text('.pg');
    ok('SPA boots (brand header + nav)', `${await count('.ni')} nav items`);
  } catch (e) {
    fail('SPA boots (brand header + nav)', e.message);
  }
}

// ── 3. WebSocket connects, S.status arrives ─────────────────────────────────
if (!failed) {
  try {
    // splash gone + a status-bar LED rendered == the page's own /ws answered and S.status set
    await until('websocket connect + S.status', async () => (await count('.splash')) === 0 && (await count('.sb .led')) >= 1, 60000);
    ok('websocket connects, S.status arrives (status LEDs rendered)');
  } catch (e) {
    fail('websocket connects, S.status arrives', e.message);
  }
  try {
    const st = await serverStatus();
    ok('server pushes status over /ws', `v${st.version || '?'} · ${st.asks || 0} pending ask(s)${st.starting ? ' · starting' : ''}${st.setup ? ' · setup mode' : ''}`);
  } catch (e) {
    fail('server pushes status over /ws', e.message);
  }
}

// ── 4. chat page: pending-ask strip + modal (read-only) ──────────────────────
if (!failed) {
  try {
    let nav = page.locator('.ni[title="Chat"]');
    if (!(await nav.count())) nav = page.locator('.ni, button, a').filter({ hasText: /chat/i }).first();
    await nav.first().click({ timeout: 10000 });
    await until('chat page opens (.pg shows Chat)', async () => (await text('.pg')) === 'Chat', 15000);
    ok('chat page opens');
  } catch (e) {
    fail('chat page opens', e.message);
  }
}

if (!failed) {
  let sawAsk = false;
  try {
    // asks arrive with the runs.snapshot right after the status event; be patient, then give up quietly
    await until('an ask surface (strip .pinrow or modal .dlg) if one is pending', async () =>
      sawAsk = (await count('.pinrow')) > 0 || (await count('.dlg')) > 0, 12000);
  } catch { /* no pending ask right now — the check below is skipped */ }

  if (!sawAsk) {
    ok('chat page has no pending ask — strip/modal check skipped');
  } else {
    try {
      if (!(await count('.dlg')) && (await count('.pinrow'))) {
        await page.locator('.pinrow').first().click({ timeout: 10000 }); // "Answer" — only opens the form, never submits
      }
      await until('modal .dlg appears', async () => (await count('.dlg')) >= 1, 10000);
      let closed = 0;
      for (let guard = 0; (await count('.dlg')) > 0 && guard < 5; guard++) {
        const dlg = page.locator('.dlg').first();
        const txt = (await dlg.innerText()).trim();
        const qf = await dlg.locator('.qf').count();     // question form
        const ask = await dlg.locator('.ask').count();    // AskCard
        if (!txt) throw new Error('modal is empty');
        if (!qf && !ask) throw new Error(`modal has no question form (.qf) or AskCard (.ask) — got text "${txt.slice(0, 80)}"`);
        closed++;
        if (guard === 0) ok('pending ask opens a .dlg modal with visible content', `${qf ? 'question form' : 'AskCard'} · "${txt.split('\n')[0].slice(0, 60)}"`);
        await dlg.locator('.x').first().click({ timeout: 10000 }); // close; never submit
        await until('modal closes', async () => (await count('.dlg')) === 0, 8000);
      }
      // several asks may auto-open one after another — every one of them must have closed again
      if ((await count('.dlg')) > 0) throw new Error('modal did not close');
      ok('ask modal closed via ×', `${closed} modal(s), nothing answered or submitted`);
    } catch (e) {
      fail('pending ask modal (open, content, close)', e.message);
    }
  }
}

// ── 5. today page ───────────────────────────────────────────────────────────
if (!failed) {
  try {
    let nav = page.locator('.ni[title="Today"]');
    if (!(await nav.count())) nav = page.locator('.ni, button, a').filter({ hasText: /today/i }).first();
    await nav.first().click({ timeout: 10000 });
    await until('today page opens (.pg shows Today)', async () => (await text('.pg')) === 'Today', 15000);
    await sleep(1500); // let needs-attention rows render
    ok('today page renders');
  } catch (e) {
    fail('today page renders', e.message);
  }
}

// ── 6. the gate: zero page errors across idle + navigation ───────────────────
await sleep(1500); // catch any late crash from the last render flush
if (pageErrors.length === 0) {
  ok('zero page errors during idle + navigation (the regression gate)');
} else {
  fail('zero page errors during idle + navigation', `${pageErrors.length} uncaught page error(s):`);
  for (const e of pageErrors.slice(0, 5)) console.log(`       ${e.slice(0, 300)}`);
}

await browser.close();
console.log(failed ? 'SMOKE FAILED' : 'SMOKE PASSED');
process.exit(failed ? 1 : 0);
