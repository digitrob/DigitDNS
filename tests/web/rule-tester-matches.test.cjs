const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

const root = resolve(__dirname, '../..');
const source = readFileSync(resolve(root, 'web/js/app.js'), 'utf8');
const html = readFileSync(resolve(root, 'web/index.html'), 'utf8');

// Run the real renderer and fetch code, not a hand-written copy of the answer.
const start = source.indexOf('function filterTestActionTone(action) {');
const end = source.indexOf('// -----------------------------------------------------------------------------\n// AdGuard Upstream List Import', start);
assert.ok(start > 0 && end > start, 'rule tester renderer not found in web/js/app.js');
const code = source.slice(start, end);

const escapeEntities = {
  '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
};

async function runTest(payload, qtype) {
  const out = {
    className: '',
    innerHTML: '',
    textContent: '',
    classList: { remove() {} },
  };
  const fields = {
    'filter-test-input': { value: 'ads.example.com' },
    'filter-test-result': out,
    'filter-test-btn': { disabled: false },
    'filter-test-qtype': { value: qtype },
  };
  let requestedURL = '';
  const context = vm.createContext({
    authToken: 'test-token',
    document: { getElementById: (id) => fields[id] || null },
    api: (path) => 'https://panel.invalid' + path,
    fetch: async (url) => {
      requestedURL = url;
      return { ok: true, json: async () => payload };
    },
    errorMessage: async (_res, fallback) => fallback,
    escapeHTML: (value) => String(value).replace(/[&<>"']/g, (c) => escapeEntities[c]),
    encodeURIComponent,
  });
  vm.runInContext(code, context);
  await vm.runInContext('testFilterRule()', context);
  return { out, requestedURL };
}

test('the rule tester offers A/AAAA/TXT/MX/ANY and defaults to A', () => {
  const select = html.match(/<select id="filter-test-qtype"[\s\S]*?<\/select>/);
  assert.ok(select, 'web/index.html has no qtype selector');
  for (const type of ['A', 'AAAA', 'TXT', 'MX', 'ANY']) {
    assert.match(select[0], new RegExp(`value="${type}"`), `missing qtype ${type}`);
  }
  assert.match(select[0], /value="A" selected/, 'A must be the default query type');
  assert.match(source, /\/api\/filter\/test\?domain=' \+ encodeURIComponent\(domain\) \+ '&qtype='/,
    'testFilterRule must send the selected qtype');
});

test('a single match stays compact, including against an old-server payload', async () => {
  const { out, requestedURL } = await runTest({
    domain: 'ads.example.com',
    action: 'DIRECT',
    rule: 'Direct',
    pattern: '',
    qtype: 'A',
  }, 'A');

  assert.match(requestedURL, /[?&]qtype=A$/, 'the tester must send qtype=A by default');
  assert.doesNotMatch(out.className, /space-y/, 'one match must keep the one-line layout');
  assert.match(out.innerHTML, /DIRECT/);
  assert.match(out.innerHTML, /no rule matched/);
  assert.match(out.innerHTML, />A<\/span>/, 'the query type should be visible in the answer');
});

test('a conflict renders every matching list by priority with the details', async () => {
  const payload = {
    domain: 'ads.example.com',
    action: 'BLOCK',
    rule: 'Custom Blocked',
    pattern: 'ads.example.com',
    source: 'custom_blocked',
    qtype: 'AAAA',
    engine: true,
    custom_record: 'A 192.0.2.7',
    allow_source: 'Allowlist',
    allow_pattern: '*.example.com',
    suppressed_source: 'Custom Direct',
    suppressed_pattern: 'ads.example.com',
    conflict: 'Block and Direct both match; Block wins by priority.',
    matches: [
      { action: 'DIRECT', rule: 'Custom Direct', pattern: 'ads.example.com', source: 'custom_direct', priority: 80 },
      { action: 'BLOCK', rule: 'Custom Blocked', pattern: 'ads.example.com', source: 'custom_blocked', priority: 10 },
    ],
  };
  const { out, requestedURL } = await runTest(payload, 'AAAA');

  assert.match(requestedURL, /[?&]qtype=AAAA$/, 'the selected query type must reach the API');
  assert.match(out.className, /space-y/, 'a conflict needs the expanded layout');
  assert.match(out.innerHTML, /All matching lists \(highest priority first\)/);

  const first = out.innerHTML.indexOf('priority 10');
  const second = out.innerHTML.indexOf('priority 80');
  assert.ok(first > 0 && second > first, 'lower priority numbers must render first');
  const winner = out.innerHTML.indexOf('winner');
  assert.ok(winner > first && winner < second, 'the winning match must be the first one');

  assert.match(out.innerHTML, /Conflict: Block and Direct both match; Block wins by priority\./);
  assert.match(out.innerHTML, /Custom record: A 192\.0\.2\.7/);
  assert.match(out.innerHTML, /Allowed by: Allowlist \(\*\.example\.com\)/);
  assert.match(out.innerHTML, /Suppressed by: Custom Direct \(ads\.example\.com\)/);
  assert.match(out.innerHTML, />AAAA<\/span>/);
});

test('backend text is escaped before it becomes tester markup', async () => {
  const { out } = await runTest({
    domain: 'ads.example.com',
    action: 'BLOCK',
    rule: 'Custom Blocked',
    qtype: 'A',
    conflict: '<img src=x onerror=alert(1)>',
    matches: [
      { action: 'BLOCK', rule: '<script>bad()</script>', pattern: '', source: 'custom_blocked', priority: 1 },
    ],
  }, 'A');

  assert.doesNotMatch(out.innerHTML, /<img|<script/);
  assert.match(out.innerHTML, /&lt;img src=x onerror=alert\(1\)&gt;/);
  assert.match(out.innerHTML, /&lt;script&gt;bad\(\)&lt;\/script&gt;/);
});
