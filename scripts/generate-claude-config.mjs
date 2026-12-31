#!/usr/bin/env node
// Generates a Claude Code settings JSON for this Gemini Web → Claude API server.
// Usage: node scripts/generate-claude-config.mjs [--url http://127.0.0.1:4981] [--out claude-code.settings.json]

import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const projectDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const args = process.argv.slice(2);
function argValue(flag, fallback) {
  const i = args.indexOf(flag);
  return i >= 0 && args[i + 1] ? args[i + 1] : fallback;
}

const envText = fs.readFileSync(path.join(projectDir, '.env'), 'utf8');
const env = {};
for (const line of envText.split('\n')) {
  const m = line.match(/^([A-Z0-9_]+)=(.*)$/);
  if (m) env[m[1]] = m[2];
}
const apiKey = process.env.API_KEY || env.API_KEY;
if (!apiKey) throw new Error('API_KEY is not set in .env');

const port = env.PORT || '4981';
const baseUrl = argValue('--url', process.env.BASE_URL || `http://127.0.0.1:${port}`).replace(/\/$/, '');
const outPath = path.resolve(projectDir, argValue('--out', 'claude-code.settings.json'));

const mainModel = 'gemini-4-neon[1m]';
const settings = {
  $schema: 'https://json.schemastore.org/claude-code-settings.json',
  model: mainModel,
  autoCompactWindow: 900000,
  env: {
    ANTHROPIC_BASE_URL: baseUrl,
    ANTHROPIC_AUTH_TOKEN: apiKey,
    ANTHROPIC_MODEL: mainModel,
    ANTHROPIC_DEFAULT_OPUS_MODEL: mainModel,
    ANTHROPIC_DEFAULT_SONNET_MODEL: mainModel,
    ANTHROPIC_DEFAULT_HAIKU_MODEL: 'gemini-everyday-help',
    ANTHROPIC_SMALL_FAST_MODEL: 'gemini-everyday-help',
    CLAUDE_CODE_AUTO_COMPACT_WINDOW: '900000',
    CLAUDE_CODE_MAX_OUTPUT_TOKENS: '64000',
    MAX_THINKING_TOKENS: '16000',
  },
};

fs.writeFileSync(outPath, JSON.stringify(settings, null, 2) + '\n', { mode: 0o600 });
fs.chmodSync(outPath, 0o600);
console.log(`Wrote ${outPath} (base URL ${baseUrl}, mode 0600)`);
