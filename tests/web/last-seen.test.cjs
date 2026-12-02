const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

// The roster and the detail card share this formatter. Lift it from the shipped
// script instead of reimplementing the boundaries here.
const source = readFileSync(resolve(__dirname, '../../web/js/app.js'), 'utf8');
const from = source.indexOf('function formatLastSeen(');
const to = source.indexOf('\nasync function renderClientAssignList');
if (from < 0 || to < 0 || to <= from) {
  throw new Error('could not find formatLastSeen in web/js/app.js');
}
const context = vm.createContext({});
vm.runInContext(source.slice(from, to), context);
const format = vm.runInContext('formatLastSeen', context);

const base = Date.UTC(2026, 11, 2, 12, 0, 0);

test('a missing or zero timestamp is Never', () => {
  assert.equal(format('', base), 'Never');
  assert.equal(format(null, base), 'Never');
  assert.equal(format('0001-01-01T00:00:00Z', base), 'Never');
  assert.equal(format('not a date', base), 'Never');
});

test('a query within the last minute is just now', () => {
  assert.equal(format(new Date(base - 30_000).toISOString(), base), 'just now');
  assert.equal(format(new Date(base).toISOString(), base), 'just now');
});

test('minutes, hours and days roll over at the right boundary', () => {
  assert.equal(format(new Date(base - 59 * 60_000).toISOString(), base), '59m ago');
  assert.equal(format(new Date(base - 60 * 60_000).toISOString(), base), '1h ago');
  assert.equal(format(new Date(base - (24 * 60 - 1) * 60_000).toISOString(), base), '23h ago');
  assert.equal(format(new Date(base - 24 * 60 * 60_000).toISOString(), base), '1d ago');
});

test('a future timestamp from clock skew does not print a negative age', () => {
  assert.equal(format(new Date(base + 120_000).toISOString(), base), 'just now');
});
