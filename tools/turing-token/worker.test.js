'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs').promises;
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');
const {
  createProductionSdk,
  createTokenService,
  handleRequest,
  TokenError,
  windowsSdkEntry,
} = require('./worker');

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

  assert.equal(await service.getToken(), 'v3:test-1');
  assert.equal(await service.getToken(), 'v3:test-1');
  clock = 59_999;
  assert.equal(await service.getToken(), 'v3:test-1');
  clock = 60_000;
  assert.equal(await service.getToken(), 'v3:test-2');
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

  const first = service.getToken();
  const second = service.getToken();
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
  assert.equal(await service.getToken({ requestClass: 'chat' }), 'v3:chat');
  assert.equal(await service.getToken({ requestClass: 'vision' }), 'v3:vision');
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
  await assert.rejects(service.getToken(), (error) => {
    assert.ok(error instanceof TokenError);
    assert.equal(error.reason, 'sdk_failed');
    assert.equal(error.message.includes(secret), false);
    return true;
  });
  const response = responseCapture();
  await handleRequest({ method: 'GET', url: '/v1/token' }, response, service);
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
  await handleRequest({ method: 'GET', url: '/v1/token' }, response, service);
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
  assert.equal(await service.getToken({ requestClass: 'chat' }), 'v3:official-shape');
  assert.deepEqual(calls[0], { type: 'configure', args: [109144, 'WorkBuddy', '5.13.2', false] });
  assert.equal(calls[1].type, 'fetch');
  assert.equal(calls[1].options.usingCachedMessage, true);
  assert.equal(calls[1].options.includesOutdatedMessage, true);
  assert.equal(calls[1].options.includesDeviceInfo, true);
  assert.equal(calls[1].options.timeoutMs, 10_000);
  assert.equal(windowsSdkEntry('Z:/opt/workbuddy-turing/turing-sdk'), 'Z:\\opt\\workbuddy-turing\\turing-sdk\\build\\Release\\turing_sdk.node');
  await fs.rm(root, { recursive: true, force: true });
});

test('Unix socket integration is skipped on Windows', { skip: process.platform === 'win32' }, () => {});
