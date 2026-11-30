const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

const root = resolve(__dirname, '../..');
const source = readFileSync(resolve(root, 'web/js/app.js'), 'utf8');

function extractFunction(name) {
  const start = source.indexOf(`function ${name}(`);
  assert.ok(start >= 0, `missing function ${name}`);
  const open = source.indexOf('{', start);
  assert.ok(open >= 0, `missing body for ${name}`);
  let depth = 0;
  for (let i = open; i < source.length; i += 1) {
    if (source[i] === '{') depth += 1;
    else if (source[i] === '}') {
      depth -= 1;
      if (depth === 0) return source.slice(start, i + 1);
    }
  }
  throw new Error(`unterminated function ${name}`);
}

const code = [
  extractFunction('isPrivateIPv4'),
  extractFunction('isPrivateIPv6'),
  extractFunction('isPrivateReverseDomain'),
].join('\n');
const context = vm.createContext({});
vm.runInContext(code, context);

function reverseIPv6(addr) {
  const [left, right = ''] = addr.split('::');
  const leftGroups = left ? left.split(':') : [];
  const rightGroups = right ? right.split(':') : [];
  const missing = 8 - leftGroups.length - rightGroups.length;
  const expanded = [
    ...leftGroups,
    ...Array.from({ length: missing }, () => '0'),
    ...rightGroups,
  ].map((group) => group.padStart(4, '0'));
  const hex = expanded.join('');
  return hex.split('').reverse().join('.') + '.ip6.arpa';
}

test('private reverse-DNS names are recognised', () => {
  const cases = [
    ['1.2.168.192.in-addr.arpa', true],
    ['117.195.68.100.in-addr.arpa', true],
    ['1.0.0.127.in-addr.arpa', true],
    ['4.4.8.8.in-addr.arpa', false],
    [reverseIPv6('fd12:3456::1'), true],
    [reverseIPv6('2606:4700::1111'), false],
  ];
  for (const [domain, want] of cases) {
    assert.equal(context.isPrivateReverseDomain(domain), want, domain);
  }
});

test('the live-log filter reads and persists the switch', () => {
  assert.match(source, /hideLanReverse: streamHideLAN/);
  assert.match(source, /localStorage\.getItem\('digitdns_stream_hide_lan'\)/);
  assert.match(source, /localStorage\.setItem\('digitdns_stream_hide_lan'/);
  assert.match(source, /if \(f\.hideLanReverse && isPrivateReverseDomain\(q\.domain\)\) return false;/);
});
