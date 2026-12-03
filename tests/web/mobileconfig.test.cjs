const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { resolve } = require('node:path');
const { test } = require('node:test');
const vm = require('node:vm');

const source = readFileSync(resolve(__dirname, '../../web/js/app.js'), 'utf8');

// Pull the real generator out of app.js instead of copying its plist here, so the
// test follows the exporter the dashboard actually downloads.
function extractFunction(name) {
  const start = source.indexOf(`function ${name}(`);
  if (start < 0) throw new Error(`could not find ${name} in web/js/app.js`);
  const open = source.indexOf('{', start);
  let depth = 0;
  for (let i = open; i < source.length; i += 1) {
    if (source[i] === '{') depth += 1;
    if (source[i] === '}') {
      depth -= 1;
      if (depth === 0) return source.slice(start, i + 1);
    }
  }
  throw new Error(`could not find the end of ${name}`);
}

const generator = [
  extractFunction('profileHost'),
  extractFunction('escapeXml'),
  extractFunction('uuid'),
  extractFunction('buildMobileconfig'),
].join('\n\n');

function build(transport, endpoint) {
  const config = {
    tls: { dot_domain: 'dns.example.com' },
    server: { public_ip: '203.0.113.10' },
    transports: { doh_port: 8443, dot_port: 853 },
  };
  const context = vm.createContext({
    window: { __hdns: { getConfig: () => config } },
    crypto: { randomUUID: () => '00000000-0000-4000-8000-000000000000' },
    Math,
  });
  vm.runInContext(
    `${generator}\nthis.profile = buildMobileconfig(${JSON.stringify(transport)}, ${JSON.stringify(endpoint)});`,
    context,
  );
  return context.profile;
}

function payloadTypes(xml) {
  return [...xml.matchAll(/<key>PayloadType<\/key>\s*<string>([^<]+)<\/string>/g)].map((m) => m[1]);
}

for (const transport of ['doh', 'dot']) {
  test(`the ${transport} profile uses Apple's dnsSettings payload identifier`, () => {
    const endpoint = transport === 'doh'
      ? 'https://dns.example.com:8443/dns-query'
      : 'tls://dns.example.com:853';
    const xml = build(transport, endpoint);

    assert.deepEqual(payloadTypes(xml), [
      'com.apple.dnsSettings.managed',
      'Configuration',
    ]);
    assert.ok(!xml.includes('com.apple.dns.managed'), 'the obsolete DNS payload identifier is still emitted');
    assert.match(xml, /<key>DNSSettings<\/key>/);
    assert.match(xml, new RegExp(`<string>${transport === 'doh' ? 'HTTPS' : 'TLS'}</string>`));
  });
}

test('the DoH payload carries the HTTPS endpoint and server name', () => {
  const xml = build('doh', 'https://dns.example.com:8443/dns-query');
  assert.match(xml, /<key>ServerURL<\/key>\s*<string>https:\/\/dns\.example\.com:8443\/dns-query<\/string>/);
  assert.match(xml, /<key>ServerNames<\/key>\s*<array>\s*<string>dns\.example\.com<\/string>/);
});

test('the DoT payload carries the TLS host and server name', () => {
  const xml = build('dot', 'tls://dns.example.com:853');
  assert.match(xml, /<key>ServerAddresses<\/key>\s*<array>\s*<string>dns\.example\.com<\/string>/);
  assert.match(xml, /<key>ServerNames<\/key>\s*<array>\s*<string>dns\.example\.com<\/string>/);
});
