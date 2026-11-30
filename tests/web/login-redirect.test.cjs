const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');

const root = resolve(__dirname, '../..');
const html = readFileSync(resolve(root, 'web/index.html'), 'utf8');
const js = readFileSync(resolve(root, 'web/js/app.js'), 'utf8');
const login = readFileSync(resolve(root, 'web/login.html'), 'utf8');

test('the SPA has only a sign-in hand-off, not a second credential form', () => {
  assert.match(html, /id="login-modal"/);
  assert.doesNotMatch(html, /id="login-form"/);
  assert.doesNotMatch(html, /id="login-username"/);
  assert.doesNotMatch(html, /id="login-password"/);
  assert.doesNotMatch(html, /id="login-code"/);
  assert.match(html, /id="login-remember"[^>]*aria-hidden="true"/,
    'the legacy remember-me anchor must stay inert');
  assert.match(login, /id="login-form"/, 'the standalone page must keep the one canonical form');
});

test('every auth gate navigates to the standalone login route', () => {
  assert.match(js, /window\.location\.replace\(DASH_BASE \+ '\/login'\)/);
  assert.match(js, /function showLoginModal\(\) \{\s*redirectToLogin\(\);\s*\}/);
  assert.match(js, /if \(!authToken\) \{\s*redirectToLogin\(\);/);

  // Sign-out keeps the historical call name, but that name now redirects. No
  // other gate may use it, and no gate may reveal a modal credential form.
  const signOutStart = js.indexOf('async function signOut()');
  const signOutEnd = js.indexOf('// AUTH & BOOTSTRAP', signOutStart);
  assert.ok(signOutStart > 0 && signOutEnd > signOutStart, 'signOut not found');
  const signOut = js.slice(signOutStart, signOutEnd);
  assert.match(signOut, /showLoginModal\(\);/);
  assert.doesNotMatch(js.replace(signOut, ''), /showLoginModal\(\);/,
    '401/no-token handlers must call redirectToLogin directly');

  // No handler may reveal a credential form any more: the retained id is only
  // the brief "opening sign in" panel. The one inert remember-me checkbox is a
  // compatibility anchor for the legacy static contract, not a sign-in control.
  const start = html.indexOf('id="login-modal"');
  const end = html.indexOf('<!-- ADMIN CREDENTIAL CHANGE MODAL', start);
  const handoff = html.slice(start, end > start ? end : start + 1200);
  assert.doesNotMatch(handoff, /<form|placeholder=/);
  assert.doesNotMatch(handoff, /id="login-(username|password|code)"/);
  const inputs = handoff.match(/<input\b/g) || [];
  assert.equal(inputs.length, 1, 'the hand-off must not contain a credential form');
  assert.match(handoff, /<input[^>]*id="login-remember"[^>]*aria-hidden="true"[^>]*>/);
});

test('a safe dashboard return path survives the hand-off', () => {
  assert.match(js, /sessionStorage\.setItem\('digitdns_return_to', here\)/);
  assert.match(js, /here\.startsWith\(DASH_BASE \+ '\/'\) && !here\.startsWith\(DASH_BASE \+ '\/login'\)/);
  assert.match(login, /sessionStorage\.getItem\('digitdns_return_to'\)/);
  assert.match(login, /savedReturn\.indexOf\(BASE \+ '\/dash\/'\) === 0/);
  assert.match(login, /window\.location\.replace\(returnTo \+/);
});
