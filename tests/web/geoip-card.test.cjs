const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

const source = readFileSync(resolve(__dirname, '../../web/js/app.js'), 'utf8');
const start = source.indexOf('function geoipDatabaseLine');
const end = source.indexOf('async function loadGeoipStatus');
assert.ok(start >= 0 && end > start, 'GeoIP card helpers are missing');
const helpers = source.slice(start, end);

function render(status) {
  const elements = Object.fromEntries(
    ['geoip-flag', 'geoip-country', 'geoip-db', 'geoip-update-btn', 'geoip-error'].map((id) => [
      id, { id, textContent: '', title: '', classList: { toggle() {} } },
    ]),
  );
  const context = vm.createContext({
    document: { getElementById: (id) => elements[id] || null },
    paintCountryFlag() {},
    countryName: (code) => code,
    renderServerLocation() {},
  });
  vm.runInContext(helpers, context);
  vm.runInContext(`renderGeoipCard(${JSON.stringify(status)})`, context);
  return elements;
}

test('the visible GeoIP line matches the Android Server Location line and carries the date', () => {
  const elements = render({
    available: true,
    country: 'DE',
    database_date: '30.11.2026',
  });
  const expected = 'GeoIP database: 30.11.2026 · updates daily';
  assert.equal(elements['geoip-db'].textContent, expected);
  assert.equal(elements['geoip-db'].title, expected);
  assert.equal(elements['geoip-update-btn'].title, expected);
});

test('an unavailable database uses the same visible wording as Android', () => {
  const elements = render({ available: false });
  const expected = 'GeoIP database: not downloaded yet';
  assert.equal(elements['geoip-db'].textContent, expected);
  assert.equal(elements['geoip-update-btn'].title, expected);
});

test('a blank date and a missing status use Android’s fallback wording', () => {
  assert.equal(render({ available: true })['geoip-db'].textContent, 'GeoIP database: date unknown · updates daily');
  assert.equal(render(null)['geoip-db'].textContent, 'GeoIP database: checking…');
});
