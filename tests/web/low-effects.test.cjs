const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');

const root = resolve(__dirname, '../..');
const css = readFileSync(resolve(root, 'web/css/style.css'), 'utf8');
const html = readFileSync(resolve(root, 'web/index.html'), 'utf8');
const js = readFileSync(resolve(root, 'web/js/app.js'), 'utf8');
const login = readFileSync(resolve(root, 'web/login.html'), 'utf8');

const baseTokens = css.match(/:root,\s*\[data-theme="dark"\]\s*\{([\s\S]*?)\n\}/)?.[1] ?? '';

test('effects are simplified everywhere with no toggle or saved preference', () => {
  assert.doesNotMatch(html, /digitdns_low_effects/);
  assert.doesNotMatch(html, /data-effects/);
  assert.doesNotMatch(html, /id="low-effects-toggle"/);
  assert.doesNotMatch(html, /Low FX/);
  assert.doesNotMatch(js, /digitdns_low_effects|lowEffectsEnabled|applyLowEffects|low-effects-toggle/);
  assert.doesNotMatch(css, /data-effects/);

  assert.match(baseTokens, /--scanline-opacity: 0;/);
  assert.match(baseTokens, /--page-wash-image: none;/);
  assert.match(baseTokens, /--edge-highlight: none;/);
  assert.match(baseTokens, /--icon-glow-sidebar: none;/);
  assert.match(baseTokens, /--icon-glow-mobile: none;/);
  assert.match(baseTokens, /--palette-blur: none;/);
  assert.match(baseTokens, /--card-shadow: none;/);
  assert.match(baseTokens, /--card-shadow-hover: none;/);
});

test('the expensive layers are removed for every theme', () => {
  assert.match(css, /body::before \{\s*display: none;\s*\}/);
  assert.match(css, /\.glass-panel::after \{\s*background: none;\s*\}/);
  assert.match(css, /\.panel-card::after \{\s*content: none;\s*\}/);
  assert.match(css, /\.backdrop-blur-md,\s*\.backdrop-blur-xl,\s*\.backdrop-blur-2xl \{[\s\S]*?backdrop-filter: none;/);
  assert.match(css, /\.blur \{\s*-webkit-filter: none;\s*filter: none;\s*\}/);
  assert.match(css, /\[class\*="shadow-cyan-"\] \{\s*box-shadow: none;\s*\}/);
  assert.match(css, /\.glass-panel\.shadow-2xl,\s*\.panel-card\.shadow-2xl \{\s*box-shadow: none;\s*\}/);
  // The old Grey-only gradient/inset highlight on the active item is gone too.
  assert.doesNotMatch(css, /\[data-theme="grey"\] \.sidebar-nav-item\.active \{[^}]*gradient/);
  assert.doesNotMatch(css, /\[data-theme="grey"\] \.sidebar-nav-item\.active \{[^}]*box-shadow: inset/);
});

test('low-effects keeps borders and focus rings', () => {
  assert.match(css, /border: 1px solid var\(--border-color\);/);
  assert.match(css, /:focus-visible \{[\s\S]{0,240}(outline|box-shadow)/);
});

test('the standalone login shows the full logo without cropped edges', () => {
  assert.match(login, /\.brand-logo img \{[\s\S]*?object-fit: contain;/);
  assert.match(login, /\.brand-logo \{[\s\S]*?padding: \.35rem;/);
  assert.match(login, /width="96" height="96" alt=""/, 'the full-width logo asset must stay in the document');
});

test('the standalone login is low-effects in every theme', () => {
  assert.doesNotMatch(login, /backdrop-filter/);
  assert.doesNotMatch(login, /radial-gradient/);
  assert.doesNotMatch(login, /linear-gradient/);
  // Only the focus indicator may use a box-shadow.
  const shadows = login.match(/box-shadow:/g) || [];
  assert.ok(shadows.length <= 2, `unexpected card shadows on the login page (${shadows.length})`);
  for (const line of login.split('\n')) {
    if (!line.includes('box-shadow:')) continue;
    assert.match(line, /focus/, `non-focus box-shadow left in login.html: ${line.trim()}`);
  }
});
