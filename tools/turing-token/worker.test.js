'use strict';

const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const fs = require('node:fs').promises;
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');
const {
  createProductionSdk,
  createTokenService,
  handleRequest,
  loadProductionSdk,
  TokenError,
  windowsSdkEntry,
} = require('./worker');

const TEST_UID = 'uid-1';
const LOGIN_SCOPE_A = `login-${'a'.repeat(32)}`;
const LOGIN_SCOPE_B = `login-${'b'.repeat(32)}`;

function responseCapture() {
  return {
    statusCode: undefined,
    headers: undefined,
    body: '',
    headersSent: false,
    writeHead(statusCode, headers) {
      this.statusCode = statusCode;
      this.headers = headers;
      this.headersSent = true;
    },
    end(body) {
      this.body = body || '';
    },
    destroy() {},
  };
}

async function tempDir() {
  return fs.mkdtemp(path.join(os.tmpdir(), 'workbuddy-turing-test-'));
}

test('cache TTL returns the same token and refreshes at 60 seconds', async () => {
  const root = await tempDir();
  let clock = 0;
  let calls = 0;
  const service = createTokenService({
    handoffDir: root,
    now: () => clock,
    sdk: async () => `v3:test-${++calls}`,
  });

  assert.equal(await service.getToken({ uid: TEST_UID }), 'v3:test-1');
  assert.equal(await service.getToken({ uid: TEST_UID }), 'v3:test-1');
  clock = 59_999;
  assert.equal(await service.getToken({ uid: TEST_UID }), 'v3:test-1');
  clock = 60_000;
  assert.equal(await service.getToken({ uid: TEST_UID }), 'v3:test-2');
  assert.equal(calls, 2);
  await fs.rm(root, { recursive: true, force: true });
});

test('login scopes mint independently without completed-token cache', async () => {
  const root = await tempDir();
  let calls = 0;
  const service = createTokenService({
    handoffDir: root,
    sdk: async ({ uid }) => `v3:${uid}-${++calls}`,
  });

  assert.equal(await service.getToken({ uid: LOGIN_SCOPE_A }), `v3:${LOGIN_SCOPE_A}-1`);
  assert.equal(await service.getToken({ uid: LOGIN_SCOPE_A }), `v3:${LOGIN_SCOPE_A}-2`);
  assert.equal(await service.getToken({ uid: LOGIN_SCOPE_B }), `v3:${LOGIN_SCOPE_B}-3`);
  assert.equal(calls, 3);
  await fs.rm(root, { recursive: true, force: true });
});

test('concurrent requests for one login scope use one SDK call', async () => {
  const root = await tempDir();
  let calls = 0;
  let release;
  const service = createTokenService({
    handoffDir: root,
    sdk: () => {
      calls += 1;
      if (calls > 1) return 'v3:login-concurrent-2';
      return new Promise((resolve) => {
        release = () => resolve('v3:login-concurrent');
      });
    },
  });

  const first = service.getToken({ uid: LOGIN_SCOPE_A });
  const second = service.getToken({ uid: LOGIN_SCOPE_A });
  while (!release) await new Promise((resolve) => setImmediate(resolve));
  assert.equal(calls, 1);
  release();
  assert.deepEqual(await Promise.all([first, second]), ['v3:login-concurrent', 'v3:login-concurrent']);
  assert.equal(await service.getToken({ uid: LOGIN_SCOPE_A }), 'v3:login-concurrent-2');
  assert.equal(calls, 2);
  await fs.rm(root, { recursive: true, force: true });
});

test('concurrent token requests use one SDK call', async () => {
  const root = await tempDir();
  let calls = 0;
  let release;
  const service = createTokenService({
    handoffDir: root,
    sdk: () => {
      calls += 1;
      return new Promise((resolve) => {
        release = () => resolve('v3:concurrent');
      });
    },
  });

  const first = service.getToken({ uid: TEST_UID });
  const second = service.getToken({ uid: TEST_UID });
  while (!release) await new Promise((resolve) => setImmediate(resolve));
  assert.equal(calls, 1);
  release();
  assert.deepEqual(await Promise.all([first, second]), ['v3:concurrent', 'v3:concurrent']);
  await fs.rm(root, { recursive: true, force: true });
});

test('request validation rejects methods, query strings, unknown paths, and unsafe context headers', async () => {
  const root = await tempDir();
  const service = createTokenService({ handoffDir: root, sdk: async () => 'v3:unused' });
  const cases = [
    [{ method: 'POST', url: '/v1/token' }, 405, 'method_not_allowed'],
    [{ method: 'GET', url: '/v1/token?x=1' }, 400, 'invalid_request'],
    [{ method: 'GET', url: '/v1/other' }, 404, 'invalid_request'],
    [{ method: 'GET', url: '/v1/token', headers: { 'x-workbuddy-request-class': 'bad value' } }, 400, 'invalid_request'],
    [{ method: 'GET', url: '/v1/token', headers: { 'x-workbuddy-request-class': ['chat', 'vision'] } }, 400, 'invalid_request'],
  ];
  for (const [request, status, reason] of cases) {
    const response = responseCapture();
    await handleRequest(request, response, service);
    assert.equal(response.statusCode, status);
    assert.deepEqual(JSON.parse(response.body), status === 200 ? { token: 'v3:unused' } : { reason });
  }
  await fs.rm(root, { recursive: true, force: true });
});

test('request classes are cached independently and handoff paths are temporary', async () => {
  const root = await tempDir();
  const seen = [];
  const service = createTokenService({
    handoffDir: root,
    requestClasses: ['chat', 'vision'],
    sdk: async ({ handoffPath, requestClass }) => {
      seen.push({ handoffPath, requestClass });
      return `v3:${requestClass}`;
    },
  });
  assert.equal(await service.getToken({ uid: TEST_UID, requestClass: 'chat' }), 'v3:chat');
  assert.equal(await service.getToken({ uid: TEST_UID, requestClass: 'vision' }), 'v3:vision');
  assert.equal(seen.length, 2);
  assert.equal(seen[0].handoffPath.includes(path.basename(root)), true);
  assert.equal((await fs.stat(seen[0].handoffPath).catch(() => undefined)), undefined);
  await assert.rejects(service.getToken({ requestClass: 'other' }), /invalid_request/);
  assert.deepEqual(await fs.readdir(root), []);
  await fs.rm(root, { recursive: true, force: true });
});

test('SDK errors expose only a safe reason code', async () => {
  const root = await tempDir();
  const secret = 'TOKEN_SECRET_SHOULD_NOT_APPEAR';
  const service = createTokenService({
    handoffDir: root,
    sdk: async () => {
      throw new Error(secret);
    },
  });
  await assert.rejects(service.getToken({ uid: TEST_UID }), (error) => {
    assert.ok(error instanceof TokenError);
    assert.equal(error.reason, 'sdk_failed');
    assert.equal(error.message.includes(secret), false);
    return true;
  });
  const response = responseCapture();
  await handleRequest({
    method: 'GET',
    url: '/v1/token',
    headers: { 'x-workbuddy-account-uid': TEST_UID },
  }, response, service);
  assert.equal(response.body.includes(secret), false);
  assert.deepEqual(JSON.parse(response.body), { reason: 'sdk_failed' });
  await fs.rm(root, { recursive: true, force: true });
});

test('SDK timeout returns a safe timeout reason', async () => {
  const root = await tempDir();
  const service = createTokenService({
    handoffDir: root,
    requestTimeoutMs: 5,
    sdk: () => new Promise(() => {}),
  });
  const response = responseCapture();
  await handleRequest({
    method: 'GET',
    url: '/v1/token',
    headers: { 'x-workbuddy-account-uid': TEST_UID },
  }, response, service);
  assert.equal(response.statusCode, 504);
  assert.deepEqual(JSON.parse(response.body), { reason: 'timeout' });
  await fs.rm(root, { recursive: true, force: true });
});

test('official SDK shape is configured and called with device-info options', async () => {
  const root = await tempDir();
  const calls = [];
  const service = createTokenService({
    handoffDir: root,
    sdk: createProductionSdk({
      configure(...args) { calls.push({ type: 'configure', args }); },
      fetchDeviceToken(options) {
        calls.push({ type: 'fetch', options });
        return 'v3:official-shape';
      },
    }, { version: '5.13.2' }),
  });
  assert.equal(await service.getToken({ uid: TEST_UID, requestClass: 'chat' }), 'v3:official-shape');
  assert.deepEqual(calls[0], { type: 'configure', args: [109144, 'WorkBuddy', '5.13.2', false] });
  assert.equal(calls[1].type, 'fetch');
  assert.equal(calls[1].options.usingCachedMessage, true);
  assert.equal(calls[1].options.includesOutdatedMessage, true);
  assert.equal(calls[1].options.includesDeviceInfo, true);
  assert.equal(calls[1].options.timeoutMs, 10_000);
  assert.equal(windowsSdkEntry('Z:/opt/workbuddy-turing/turing-sdk'), 'Z:\\opt\\workbuddy-turing\\turing-sdk\\build\\Release\\turing_sdk.node');
  await fs.rm(root, { recursive: true, force: true });
});

test('UID is required and must be a safe context value', async () => {
  const root = await tempDir();
  const service = createTokenService({ handoffDir: root, sdk: async () => 'v3:unused' });
  await assert.rejects(service.getToken(), (error) => {
    assert.equal(error.reason, 'invalid_request');
    return true;
  });
  await assert.rejects(service.getToken({ uid: 'uid with spaces' }), /invalid_request/);
  const missing = responseCapture();
  await handleRequest({ method: 'GET', url: '/v1/token', headers: {} }, missing, service);
  assert.equal(missing.statusCode, 400);
  assert.deepEqual(JSON.parse(missing.body), { reason: 'invalid_request' });
  const invalid = responseCapture();
  await handleRequest({
    method: 'GET',
    url: '/v1/token',
    headers: { 'x-workbuddy-account-uid': 'uid with spaces' },
  }, invalid, service);
  assert.equal(invalid.statusCode, 400);
  assert.deepEqual(JSON.parse(invalid.body), { reason: 'invalid_request' });
  await fs.rm(root, { recursive: true, force: true });
});

test('different UIDs do not share cache or in-flight tokens', async () => {
  const root = await tempDir();
  let calls = 0;
  const service = createTokenService({
    handoffDir: root,
    sdk: async ({ uid }) => `v3:${uid}-${++calls}`,
  });
  assert.equal(await service.getToken({ uid: 'uid-a' }), 'v3:uid-a-1');
  assert.equal(await service.getToken({ uid: 'uid-b' }), 'v3:uid-b-2');
  assert.equal(await service.getToken({ uid: 'uid-a' }), 'v3:uid-a-1');
  assert.equal(calls, 2);
  await fs.rm(root, { recursive: true, force: true });
});

test('TURING_ACCOUNT_UID restricts normal scopes but allows login scopes', async () => {
  const root = await tempDir();
  const service = createTokenService({
    handoffDir: root,
    accountUid: 'uid-a',
    sdk: async ({ uid }) => `v3:${uid}`,
  });
  assert.equal(await service.getToken({ uid: 'uid-a' }), 'v3:uid-a');
  assert.equal(await service.getToken({ uid: LOGIN_SCOPE_A }), `v3:${LOGIN_SCOPE_A}`);
  await assert.rejects(service.getToken({ uid: 'uid-b' }), (error) => {
    assert.equal(error.reason, 'invalid_request');
    assert.equal(error.message.includes('uid-b'), false);
    return true;
  });
  await fs.rm(root, { recursive: true, force: true });
});

test('production SDK wrapper is preferred and supports default exports', async () => {
  const root = await tempDir();
  await fs.writeFile(path.join(root, 'index.cjs'), `module.exports = { default: {
    configure() {},
    fetchDeviceToken(options) { return 'v3:wrapper-' + options.uid; },
  } };`);
  const sdk = loadProductionSdk(root);
  const service = createTokenService({ handoffDir: root, sdk });
  assert.equal(await service.getToken({ uid: TEST_UID }), 'v3:wrapper-uid-1');
  await fs.rm(root, { recursive: true, force: true });
});

test('unsupported production SDK is rejected before token use', async () => {
  const root = await tempDir();
  let configured = false;
  const service = createTokenService({
    handoffDir: root,
    sdk: createProductionSdk({
      isSupported() { return false; },
      configure() { configured = true; },
      fetchDeviceToken() { return 'v3:should-not-use'; },
    }),
  });
  await assert.rejects(service.getToken({ uid: TEST_UID }), (error) => {
    assert.equal(error.reason, 'sdk_unavailable');
    return true;
  });
  assert.equal(configured, false);
  await fs.rm(root, { recursive: true, force: true });
});

test('production SDK receives UID and request context', async () => {
  const root = await tempDir();
  let received;
  const service = createTokenService({
    handoffDir: root,
    sdk: createProductionSdk({
      configure() {},
      fetchDeviceToken(options) {
        received = options;
        return 'v3:context';
      },
    }),
  });
  assert.equal(await service.getToken({ uid: TEST_UID, requestClass: 'chat' }), 'v3:context');
  assert.equal(received.uid, TEST_UID);
  assert.deepEqual(received.requestContext, {
    uid: TEST_UID,
    requestClass: 'chat',
    variant: 'cn',
    accountClass: 'consumer',
  });
  await fs.rm(root, { recursive: true, force: true });
});

test('TURING_TOKEN_AUDIT records only safe token metadata', async () => {
  const root = await tempDir();
  const previous = process.env.TURING_TOKEN_AUDIT;
  const records = [];
  process.env.TURING_TOKEN_AUDIT = 'true';
  try {
    const service = createTokenService({
      handoffDir: root,
      auditLogger: (record) => records.push(record),
      sdk: async () => 'v3:audit-token',
    });
    await service.getToken({ uid: TEST_UID });
  } finally {
    if (previous === undefined) delete process.env.TURING_TOKEN_AUDIT;
    else process.env.TURING_TOKEN_AUDIT = previous;
  }
  assert.deepEqual(records, [{
    uid: TEST_UID,
    token_len: 'v3:audit-token'.length,
    token_sha256: crypto.createHash('sha256').update('v3:audit-token').digest('hex').slice(0, 12),
  }]);
  assert.equal(JSON.stringify(records).includes('v3:audit-token'), false);
  await fs.rm(root, { recursive: true, force: true });
});

test('Unix socket integration is skipped on Windows', { skip: process.platform === 'win32' }, () => {});
