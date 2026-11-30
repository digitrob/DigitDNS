const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');

const root = resolve(__dirname, '../..');
const html = readFileSync(resolve(root, 'web/index.html'), 'utf8');
const js = readFileSync(resolve(root, 'web/js/app.js'), 'utf8');
const css = readFileSync(resolve(root, 'web/css/style.css'), 'utf8');

function sniCard() {
  const start = html.indexOf('<div data-dash-card="sni"');
  assert.ok(start >= 0, 'the SNI Proxy card is missing');
  const end = html.indexOf('<!-- Card 4:', start);
  return html.slice(start, end > start ? end : start + 2500);
}

test('the relay card keeps the original SNI Proxy labels', () => {
  const card = sniCard();

  assert.match(card, />SNI Proxy</, 'the card title must stay SNI Proxy');
  assert.match(card, /id="stat-proxy-active"[^>]*>0</, 'the headline must be the live relay gauge');
  assert.match(card, />relays</, 'the headline must be labelled relays');
  assert.match(card, /id="stat-proxy-total-label">Total</, 'the range total must be labelled Total');
  assert.doesNotMatch(card, /Active now:/, 'the card must not add an Active now line');
  assert.doesNotMatch(card, /active TCP relays/, 'the card still says active TCP relays');
  assert.doesNotMatch(card, /TCP connections:/, 'the card still says TCP connections');
});

test('the relay card tooltips say what the counters do and do not count', () => {
  const card = sniCard();

  assert.match(card, /Proxied Connections — successful SNI\/TCP relays for domains routed as Proxy by this deployment\./);
  assert.match(card, /Successful SNI\/TCP relay connections for the selected history range — refused and unreadable connections are excluded; not DNS queries answered\./);
  assert.match(card, /Live successful SNI\/TCP relays — open relay connections right now, not a range total\./);
});

test('the web card reads the relay counters the server publishes', () => {
  assert.match(js, /setTxt\('stat-proxy-active', count\(data\.active_proxy_conns\)\);/);
  assert.match(js, /summary\.relay_connections/);
  assert.match(js, /renderProxyDrops\(summary, range\)/);
});

test('narrow metric cards stack their range meta column', () => {
  assert.match(html, /metric-card-row-split/);
  assert.match(html, /metric-card-meta/);
  assert.match(css, /@container \(max-width: 260px\)/);
  assert.match(css, /\.metric-card-meta > div \{\s*white-space: normal;/);
});

test('the metric cards paint totals from the selected history range', () => {
  assert.match(js, /function renderRangeMetrics\(summary\)/);
  assert.match(js, /summary\.queries/);
  assert.match(js, /summary\.cache_hit_pct/);
  assert.match(js, /summary\.proxy_bytes_sent/);
  assert.match(js, /summary\.rate_limited/);
});

test('renderProxyDrops tooltips keep the TCP-versus-DNS distinction explicit', () => {
  const start = js.indexOf("function renderProxyDrops(data, periodLabel = '') {");
  assert.ok(start >= 0, 'renderProxyDrops is missing');
  const end = js.indexOf('\n// The trash icon as inline SVG.', start);
  const fn = js.slice(start, end > start ? end : start + 6000);

  assert.match(fn, /not DNS queries answered; cached DNS answers are not represented here/);
  assert.match(fn, /registered clients/);
  assert.match(fn, /Anonymous scanner probes are excluded/);
  assert.match(fn, /self-dial .* excluded/);
});
