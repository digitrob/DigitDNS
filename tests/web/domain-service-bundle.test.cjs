const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

// The bundle helpers are pure by design: lift the block between the parser and
// the DOM helpers and exercise it directly, the same way bulk-import.test.cjs
// exercises parseDomainList.
const source = readFileSync(resolve(__dirname, '../../web/js/app.js'), 'utf8');
const start = source.indexOf('function bundleNormalizeDomain');
const end = source.indexOf('function downloadJSONFile');
assert.ok(start > -1 && end > start, 'bundle helpers missing from app.js');
const helpers = source.slice(start, end);

function load() {
  const context = vm.createContext({});
  vm.runInContext(helpers, context);
  return context;
}

function clone(value) {
  return JSON.parse(JSON.stringify(value));
}

test('reads service metadata from a full config export', () => {
  const context = load();
  const exportJSON = JSON.stringify({
    format: 'digitdns-config',
    schema: 1,
    rules: {
      custom_proxied: ['api.example.com', '*.netflix.example'],
      custom_blocked: ['ads.example.com'],
      services: { netflix: 'Netflix' },
      service_icons: { netflix: 'https://icons.example/netflix.svg' },
      domain_services: { 'netflix.example': 'netflix' },
      custom_domain_added: { 'api.example.com': '2026-01-01T00:00:00Z' },
    },
  });
  const result = vm.runInContext(`domainBundleFromJSON(${JSON.stringify(exportJSON)}, 'proxied')`, context);
  assert.equal(result.text, 'api.example.com\n*.netflix.example');
  assert.deepEqual(JSON.parse(JSON.stringify(result.services.definitions)), { netflix: 'Netflix' });
  assert.deepEqual(JSON.parse(JSON.stringify(result.services.icons)), { netflix: 'https://icons.example/netflix.svg' });
  assert.deepEqual(JSON.parse(JSON.stringify(result.services.links)), { 'netflix.example': 'netflix' });
});

test('reads the compact selected-domain bundle', () => {
  const context = load();
  const bundle = {
    format: 'digitdns-domain-bundle',
    schema: 1,
    domains: { custom_proxied: ['bbc.example'], custom_blocked: [], custom_records: {} },
    services: {
      definitions: { bbc: 'BBC iPlayer' },
      icons: { bbc: 'https://icons.example/bbc.svg' },
      domain_links: { 'bbc.example': 'bbc' },
      added: { 'bbc.example': '2026-02-02T00:00:00Z' },
    },
  };
  const result = vm.runInContext(`domainBundleFromJSON(${JSON.stringify(JSON.stringify(bundle))}, 'proxied')`, context);
  assert.equal(result.text, 'bbc.example');
  assert.deepEqual(JSON.parse(JSON.stringify(result.services.definitions)), { bbc: 'BBC iPlayer' });
});

test('the Proxied import view includes paused domains and marks them as paused', () => {
  const context = load();
  const exportJSON = JSON.stringify({
    format: 'digitdns-config',
    schema: 1,
    rules: {
      custom_proxied: ['active.example'],
      custom_proxied_disabled: ['paused.example'],
      custom_blocked: [],
      custom_records: {},
      services: { paused: 'Paused Service' },
      service_icons: { paused: 'https://icons.example/paused.svg' },
      domain_services: { 'paused.example': 'paused' },
      custom_domain_added: { 'paused.example': '2026-04-04T00:00:00Z' },
    },
  });
  const result = vm.runInContext(`domainBundleFromJSON(${JSON.stringify(exportJSON)}, 'proxied')`, context);
  assert.equal(result.text, 'active.example\npaused.example');
  assert.deepEqual(JSON.parse(JSON.stringify(result.paused)), ['paused.example']);
  assert.deepEqual(JSON.parse(JSON.stringify(result.services.links)), { 'paused.example': 'paused' });
});

test('safe merge reuses exact service IDs and never overwrites names or icons', () => {
  const context = load();
  const rules = {
    services: { netflix: 'Netflix' },
    service_icons: {},
    domain_services: {},
    custom_domain_added: {},
  };
  const imported = {
    definitions: { netflix: 'Netflix', bbc: 'BBC iPlayer' },
    icons: { netflix: 'https://icons.example/wrong.svg', bbc: 'https://icons.example/bbc.svg' },
    links: { 'netflix.example': 'netflix', 'bbc.example': 'bbc' },
    added: { 'bbc.example': '2026-02-02T00:00:00Z' },
  };
  const result = vm.runInContext(
    `mergeImportedServiceMetadata(${JSON.stringify(rules)}, ${JSON.stringify(imported)}, ['netflix.example', 'bbc.example'])`,
    context,
  );
  const summary = JSON.parse(JSON.stringify(result));
  const merged = JSON.parse(JSON.stringify(result.rules));
  assert.equal(summary.servicesAdded, 1);
  assert.equal(summary.linksAdded, 2);
  assert.equal(summary.iconsAdded, 2); // Netflix had no icon; a filled blank is not an overwrite
  assert.equal(summary.remapped, 0);
  assert.equal(merged.services.netflix, 'Netflix');
  assert.equal(merged.service_icons.netflix, 'https://icons.example/wrong.svg');
  assert.equal(merged.domain_services['netflix.example'], 'netflix');
  assert.equal(merged.domain_services['bbc.example'], 'bbc');
  assert.equal(merged.custom_domain_added['bbc.example'], '2026-02-02T00:00:00Z');
});

test('safe merge renames conflicting IDs and keeps the existing service intact', () => {
  const context = load();
  const rules = {
    services: { netflix: 'My Netflix' },
    service_icons: { netflix: 'https://icons.example/mine.svg' },
    domain_services: {},
    custom_domain_added: {},
  };
  const imported = {
    definitions: { netflix: 'Netflix', bbc: 'BBC iPlayer' },
    icons: { netflix: 'https://icons.example/netflix.svg', bbc: 'https://icons.example/bbc.svg' },
    links: { 'netflix.example': 'netflix', 'bbc.example': 'bbc' },
    added: {},
  };
  const result = vm.runInContext(
    `mergeImportedServiceMetadata(${JSON.stringify(rules)}, ${JSON.stringify(imported)}, ['netflix.example', 'bbc.example'])`,
    context,
  );
  const summary = JSON.parse(JSON.stringify(result));
  const merged = JSON.parse(JSON.stringify(result.rules));
  assert.equal(summary.remapped, 1);
  assert.equal(merged.services.netflix, 'My Netflix');
  assert.equal(merged.service_icons.netflix, 'https://icons.example/mine.svg');
  assert.equal(merged.services['netflix-import'], 'Netflix');
  assert.equal(merged.service_icons['netflix-import'], 'https://icons.example/netflix.svg');
  assert.equal(merged.domain_services['netflix.example'], 'netflix-import');
});

test('selected export keeps only chosen domains and referenced services', () => {
  const context = load();
  const rules = {
    custom_proxied: ['keep.example', 'drop.example'],
    custom_proxied_disabled: [],
    custom_blocked: ['blocked.example'],
    custom_direct: [],
    custom_records: { 'keep.example': '203.0.113.9', 'drop.example': '203.0.113.10' },
    services: { keep: 'Keep Service', unused: 'Unused Service' },
    service_icons: { keep: 'https://icons.example/keep.svg', unused: 'https://icons.example/unused.svg' },
    domain_services: { 'keep.example': 'keep', 'drop.example': 'unused' },
    custom_domain_added: { 'keep.example': '2026-03-03T00:00:00Z' },
  };
  const bundle = JSON.parse(JSON.stringify(vm.runInContext(
    `buildSelectedDomainBundle(['keep.example'], ${JSON.stringify(rules)})`,
    context,
  )));
  assert.equal(bundle.format, 'digitdns-domain-bundle');
  assert.deepEqual(bundle.domains.custom_proxied, ['keep.example']);
  assert.deepEqual(bundle.domains.custom_blocked, []);
  assert.deepEqual(Object.keys(bundle.domains.custom_records), ['keep.example']);
  assert.deepEqual(Object.keys(bundle.services.definitions), ['keep']);
  assert.deepEqual(Object.keys(bundle.services.icons), ['keep']);
  assert.deepEqual(Object.keys(bundle.services.domain_links), ['keep.example']);
  assert.equal(bundle.services.added['keep.example'], '2026-03-03T00:00:00Z');
});

test('selected export carries paused domains with their service labels', () => {
  const context = load();
  const rules = {
    custom_proxied: ['active.example'],
    custom_proxied_disabled: ['paused.example', 'other.example'],
    custom_blocked: [],
    custom_direct: [],
    custom_records: {},
    services: { paused: 'Paused Service', other: 'Other Service' },
    service_icons: { paused: 'https://icons.example/paused.svg', other: 'https://icons.example/other.svg' },
    domain_services: { 'paused.example': 'paused', 'other.example': 'other' },
    custom_domain_added: { 'paused.example': '2026-05-05T00:00:00Z' },
  };
  const bundle = JSON.parse(JSON.stringify(vm.runInContext(
    `buildSelectedDomainBundle(['active.example', 'paused.example'], ${JSON.stringify(rules)})`,
    context,
  )));
  assert.deepEqual(bundle.domains.custom_proxied, ['active.example']);
  assert.deepEqual(bundle.domains.custom_proxied_disabled, ['paused.example']);
  assert.deepEqual(Object.keys(bundle.services.definitions), ['paused']);
  assert.deepEqual(Object.keys(bundle.services.icons), ['paused']);
  assert.deepEqual(Object.keys(bundle.services.domain_links), ['paused.example']);
  assert.equal(bundle.services.added['paused.example'], '2026-05-05T00:00:00Z');
});
