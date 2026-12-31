#!/usr/bin/env node
// Reads the live Gemini session cookies from the project-local Chrome profile
// via the Chrome DevTools Protocol (includes HttpOnly cookies such as
// __Secure-1PSID), updates .env, and hot-pushes them to the running server.

import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const projectDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const envPath = path.join(projectDir, '.env');
const debugPort = process.env.CHROME_DEBUG_PORT || '9222';

function parseEnv(text) {
  const out = {};
  for (const line of text.split('\n')) {
    const m = line.match(/^([A-Z0-9_]+)=(.*)$/);
    if (m) out[m[1]] = m[2];
  }
  return out;
}

function setEnvLine(text, key, value) {
  const line = `${key}=${value}`;
  const re = new RegExp(`^${key}=.*$`, 'm');
  if (re.test(text)) return text.replace(re, line);
  return text.endsWith('\n') ? text + line + '\n' : text + '\n' + line + '\n';
}

async function cdpCall(wsUrl, method, params = {}) {
  const ws = new WebSocket(wsUrl);
  await new Promise((resolve, reject) => {
    ws.onopen = resolve;
    ws.onerror = reject;
  });
  const result = await new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('CDP call timed out')), 15000);
    ws.onmessage = (ev) => {
      const msg = JSON.parse(ev.data);
      if (msg.id === 1) {
        clearTimeout(timer);
        if (msg.error) reject(new Error(msg.error.message));
        else resolve(msg.result);
      }
    };
    ws.send(JSON.stringify({ id: 1, method, params }));
  });
  ws.close();
  return result;
}

const targets = await (await fetch(`http://127.0.0.1:${debugPort}/json/list`)).json();
let page = targets.find((t) => t.type === 'page' && t.url.includes('gemini.google.com/app'));
if (!page) page = targets.find((t) => t.type === 'page' && t.url.includes('gemini.google.com'));
if (!page) {
  throw new Error('No Gemini tab in debug Chrome. Open https://gemini.google.com in the project Chrome profile and sign in first.');
}

const { cookies } = await cdpCall(page.webSocketDebuggerUrl, 'Network.getCookies', {
  urls: ['https://gemini.google.com/'],
});
const header = cookies.map((c) => `${c.name}=${c.value}`).join('; ');
const names = new Set(cookies.map((c) => c.name));
if (!names.has('__Secure-1PSID') || !names.has('__Secure-1PSIDTS')) {
  throw new Error('Gemini cookies missing __Secure-1PSID or __Secure-1PSIDTS — sign in to Gemini in the Chrome window first.');
}

const urlMatch = page.url.match(/\/u\/(\d+)\//);
const authUser = urlMatch ? urlMatch[1] : '';

let envText = fs.readFileSync(envPath, 'utf8');
envText = setEnvLine(envText, 'GEMINI_COOKIES', header);
envText = setEnvLine(envText, 'GEMINI_AUTH_USER', authUser);
fs.writeFileSync(envPath, envText, { mode: 0o600 });
fs.chmodSync(envPath, 0o600);

console.log(`Updated .env GEMINI_COOKIES (${cookies.length} cookies, auth_user=${authUser || '0'}).`);

const env = parseEnv(fs.readFileSync(envPath, 'utf8'));
if (!process.env.SKIP_PUSH) {
  const port = env.PORT || '4981';
  const res = await fetch(`http://127.0.0.1:${port}/admin/cookies`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      Authorization: `Bearer ${env.API_KEY}`,
    },
    body: JSON.stringify({ cookies: header, auth_user: authUser || null }),
  });
  const body = await res.text();
  console.log(`Hot-push to server: HTTP ${res.status} ${body.slice(0, 300)}`);
}
