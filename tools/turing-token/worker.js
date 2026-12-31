'use strict';

const fs = require('node:fs');
const fsp = fs.promises;
const http = require('node:http');
const crypto = require('node:crypto');
const path = require('node:path');
const { URL } = require('node:url');

const DEFAULT_CACHE_TTL_MS = 60_000;
const DEFAULT_REQUEST_TIMEOUT_MS = 10_000;
const DEFAULT_HANDOFF_DIR = '/run/workbuddy-turing/handoff';
const TOKEN_PATTERN = /^v3:[^\s]{1,4096}$/;
const LOGIN_SCOPE_PATTERN = /^login-[0-9a-f]{32}$/;

class TokenError extends Error {
  constructor(reason, statusCode = 503) {
    super(reason);
    this.name = 'TokenError';
    this.reason = reason;
    this.statusCode = statusCode;
  }
}

function safeReason(error) {
  return error instanceof TokenError ? error.reason : 'internal_error';
}

function normalizeToken(value) {
  const token = typeof value === 'string' ? value : value && value.token;
  if (typeof token !== 'string' || !TOKEN_PATTERN.test(token)) {
    throw new TokenError('invalid_token');
  }
  return token;
}

async function ensureSdkSupported(sdk) {
  if (!sdk || typeof sdk.isSupported !== 'function') return;
  let supported;
  try {
    supported = await Promise.resolve(sdk.isSupported());
  } catch {
    throw new TokenError('sdk_unavailable');
  }
  if (supported === false) throw new TokenError('sdk_unavailable');
}

function supportedGetToken(sdk, getToken) {
  let supportChecked = false;
  return async (request = {}) => {
    if (!supportChecked) {
      await ensureSdkSupported(sdk);
      supportChecked = true;
    }
    return getToken(request);
  };
}

function sdkFunction(sdk) {
  if (typeof sdk === 'function') return supportedGetToken(sdk, sdk);
  if (sdk && typeof sdk.getToken === 'function') {
    return supportedGetToken(sdk, sdk.getToken.bind(sdk));
  }
  if (sdk && typeof sdk.configure === 'function' && typeof sdk.fetchDeviceToken === 'function') {
    return createProductionSdk(sdk).getToken;
  }
  throw new TokenError('sdk_unavailable');
}

function createProductionSdk(sdk, options = {}) {
  if (!sdk || typeof sdk.configure !== 'function' || typeof sdk.fetchDeviceToken !== 'function') {
    throw new TokenError('sdk_unavailable');
  }
  const version = options.version ?? process.env.TURING_SDK_VERSION ?? '5.13.2';
  if (typeof version !== 'string' || !/^[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?$/.test(version)) {
    throw new TokenError('sdk_unavailable');
  }
  let configured = false;
  let supportChecked = false;
  return {
    async getToken({ timeoutMs = DEFAULT_REQUEST_TIMEOUT_MS, uid, requestContext } = {}) {
      if (!supportChecked) {
        await ensureSdkSupported(sdk);
        supportChecked = true;
      }
      if (!configured) {
        await Promise.resolve(sdk.configure(109144, 'WorkBuddy', version, false));
        configured = true;
      }
      return sdk.fetchDeviceToken({
        usingCachedMessage: true,
        includesOutdatedMessage: true,
        includesDeviceInfo: true,
        uid,
        requestContext,
        timeoutMs,
      });
    },
  };
}

async function withTimeout(promiseFactory, timeoutMs, signal) {
  let timer;
  const timeout = new Promise((resolve, reject) => {
    timer = setTimeout(() => {
      if (signal) signal.abort();
      reject(new TokenError('timeout', 504));
    }, timeoutMs);
  });
  try {
    return await Promise.race([promiseFactory(), timeout]);
  } finally {
    clearTimeout(timer);
  }
}

async function withHandoff(handoffRoot, callback, signal) {
  let requestDir;
  let handle;
  let handoffPath;
  let abortCleanup;
  const cleanup = async () => {
    if (handle) {
      await handle.close().catch(() => {});
      handle = undefined;
    }
    if (handoffPath) await fsp.unlink(handoffPath).catch(() => {});
    if (requestDir) await fsp.rm(requestDir, { recursive: true, force: true }).catch(() => {});
  };
  try {
    await fsp.mkdir(handoffRoot, { recursive: true, mode: 0o700 });
    await fsp.chmod(handoffRoot, 0o700);
    requestDir = await fsp.mkdtemp(path.join(handoffRoot, 'req-'));
    await fsp.chmod(requestDir, 0o700);
    handoffPath = path.join(requestDir, 'token');
    handle = await fsp.open(handoffPath, 'wx', 0o600);
    await handle.chmod(0o600);
    await handle.close();
    handle = undefined;
    if (signal) {
      abortCleanup = () => { void cleanup(); };
      signal.addEventListener('abort', abortCleanup, { once: true });
    }
    let result;
    try {
      result = await callback(handoffPath);
    } catch (error) {
      if (error instanceof TokenError) throw error;
      throw new TokenError('sdk_failed');
    }
    if (result !== undefined) {
      const token = normalizeToken(result);
      const current = await fsp.readFile(handoffPath, 'utf8');
      if (current.length === 0) await fsp.writeFile(handoffPath, token, { mode: 0o600 });
    }
    return normalizeToken(await fsp.readFile(handoffPath, 'utf8'));
  } catch (error) {
    throw error instanceof TokenError ? error : new TokenError('handoff_failed');
  } finally {
    if (signal && abortCleanup) signal.removeEventListener('abort', abortCleanup);
    await cleanup();
  }
}

function safeContextValue(value, fallback) {
  if (value === undefined) return fallback;
  if (typeof value !== 'string' || !/^[a-z0-9._-]{1,64}$/.test(value)) {
    throw new TokenError('invalid_request', 400);
  }
  return value;
}

function createTokenService(options = {}) {
  const cacheTtlMs = options.cacheTtlMs ?? DEFAULT_CACHE_TTL_MS;
  const requestTimeoutMs = options.requestTimeoutMs ?? DEFAULT_REQUEST_TIMEOUT_MS;
  const handoffRoot = options.handoffDir ?? DEFAULT_HANDOFF_DIR;
  const now = options.now ?? (() => Date.now());
  const sdk = options.sdk;
  const variant = options.variant ?? process.env.TURING_VARIANT_MARKER ?? 'cn';
  const accountClass = options.accountClass ?? process.env.TURING_ACCOUNT_CLASS ?? 'consumer';
  const configuredAccountUid = options.accountUid ?? process.env.TURING_ACCOUNT_UID;
  const accountUid = configuredAccountUid ? safeContextValue(configuredAccountUid) : undefined;
  const auditEnabled = options.audit ?? process.env.TURING_TOKEN_AUDIT === 'true';
  const auditLogger = options.auditLogger ?? ((record) => console.info(JSON.stringify(record)));
  const requestClasses = options.requestClasses ?? (process.env.TURING_REQUEST_CLASSES || '')
    .split(',').map((item) => item.trim()).filter(Boolean);
  const cache = new Map();
  const inFlight = new Map();

  function auditToken(uid, token) {
    if (!auditEnabled) return;
    try {
      auditLogger({
        uid,
        token_len: token.length,
        token_sha256: crypto.createHash('sha256').update(token).digest('hex').slice(0, 12),
      });
    } catch {
      // Audit must not expose token material or change token availability.
    }
  }

  function context(input = {}) {
    const uid = safeContextValue(input.uid);
    const requestClass = safeContextValue(input.requestClass, 'default');
    const requestedVariant = safeContextValue(input.variant, variant);
    const requestedAccountClass = safeContextValue(input.accountClass, accountClass);
    if (!uid || (accountUid && !LOGIN_SCOPE_PATTERN.test(uid) && uid !== accountUid) ||
        requestedVariant !== variant || requestedAccountClass !== accountClass ||
        (requestClasses.length > 0 && !requestClasses.includes(requestClass))) {
      throw new TokenError('invalid_request', 400);
    }
    return { uid, requestClass, variant: requestedVariant, accountClass: requestedAccountClass };
  }

  async function mint(requestContext) {
    const getToken = sdkFunction(sdk);
    const controller = new AbortController();
    try {
      return await withTimeout(
        () => withHandoff(handoffRoot, (handoffPath) => getToken({
          signal: controller.signal,
          handoffPath,
          uid: requestContext.uid,
          requestContext,
          ...requestContext,
          timeoutMs: requestTimeoutMs,
        }), controller.signal),
        requestTimeoutMs,
        controller,
      );
    } catch (error) {
      if (error instanceof TokenError) throw error;
      throw new TokenError('sdk_failed');
    }
  }

  async function getToken(input = {}) {
    const requestContext = context(input);
    const key = `${requestContext.variant}:${requestContext.accountClass}:${requestContext.uid}:${requestContext.requestClass}`;
    const loginScope = LOGIN_SCOPE_PATTERN.test(requestContext.uid);
    const timestamp = now();
    const cached = loginScope ? undefined : cache.get(key);
    if (cached && timestamp - cached.createdAt < cacheTtlMs) return cached.token;
    if (!inFlight.has(key)) {
      inFlight.set(key, mint(requestContext)
        .then((token) => {
          if (!loginScope) cache.set(key, { token, createdAt: now() });
          auditToken(requestContext.uid, token);
          return token;
        })
        .finally(() => {
          inFlight.delete(key);
        }));
    }
    return inFlight.get(key);
  }

  return { getToken, context };
}

function jsonResponse(response, statusCode, body, extraHeaders = {}) {
  const payload = JSON.stringify(body);
  response.writeHead(statusCode, {
    'content-type': 'application/json; charset=utf-8',
    'cache-control': 'no-store',
    'content-length': Buffer.byteLength(payload),
    ...extraHeaders,
  });
  response.end(payload);
}

async function handleRequest(request, response, service) {
  if (request.method !== 'GET') {
    jsonResponse(response, 405, { reason: 'method_not_allowed' }, { allow: 'GET' });
    return;
  }

  let url;
  try {
    url = new URL(request.url || '', 'http://unix');
  } catch {
    jsonResponse(response, 400, { reason: 'invalid_request' });
    return;
  }
  if (url.pathname !== '/v1/token' || url.search || url.hash) {
    jsonResponse(response, url.pathname === '/v1/token' ? 400 : 404, { reason: 'invalid_request' });
    return;
  }

  try {
    if (service.sharedSecret) {
      const supplied = Buffer.from(String(request.headers['x-workbuddy-token-bridge'] || ''));
      const expected = Buffer.from(service.sharedSecret);
      if (supplied.length !== expected.length || !crypto.timingSafeEqual(supplied, expected)) {
        jsonResponse(response, 403, { reason: 'forbidden' });
        return;
      }
    }
    const header = (name) => {
      const value = request.headers && request.headers[name];
      if (Array.isArray(value)) throw new TokenError('invalid_request', 400);
      return value;
    };
    const token = await service.getToken({
      uid: header('x-workbuddy-account-uid'),
      requestClass: header('x-workbuddy-request-class'),
      variant: header('x-workbuddy-variant'),
      accountClass: header('x-workbuddy-account-class'),
    });
    jsonResponse(response, 200, { token });
  } catch (error) {
    const tokenError = error instanceof TokenError ? error : new TokenError('internal_error');
    jsonResponse(response, tokenError.statusCode, { reason: safeReason(tokenError) });
  }
}

function loadSdk(entry) {
  if (!entry) throw new TokenError('sdk_unavailable');
  try {
    const loaded = require(entry);
    return loaded && loaded.default ? loaded.default : loaded;
  } catch {
    throw new TokenError('sdk_unavailable');
  }
}

function windowsSdkEntry(sdkDir) {
  if (typeof sdkDir !== 'string' || !/^[A-Za-z]:[\\/]/.test(sdkDir)) {
    throw new TokenError('sdk_unavailable');
  }
  return path.win32.join(sdkDir, 'build', 'Release', 'turing_sdk.node');
}

function windowsSdkWrapperEntry(sdkDir) {
  if (typeof sdkDir !== 'string') throw new TokenError('sdk_unavailable');
  if (/^[A-Za-z]:[\\/]/.test(sdkDir)) return path.win32.join(sdkDir, 'index.cjs');
  if (path.posix.isAbsolute(sdkDir)) return path.posix.join(sdkDir, 'index.cjs');
  throw new TokenError('sdk_unavailable');
}

function createLoadedProductionSdk(sdk, options) {
  if (sdk && typeof sdk.configure === 'function' && typeof sdk.fetchDeviceToken === 'function') {
    return createProductionSdk(sdk, options);
  }
  if (typeof sdk === 'function' || (sdk && typeof sdk.getToken === 'function')) {
    return { getToken: sdkFunction(sdk) };
  }
  throw new TokenError('sdk_unavailable');
}

function loadProductionSdk(sdkDir = process.env.TURING_SDK_DIR) {
  const options = { version: process.env.TURING_SDK_VERSION };
  try {
    return createLoadedProductionSdk(loadSdk(windowsSdkWrapperEntry(sdkDir)), options);
  } catch (error) {
    if (!(error instanceof TokenError) || error.reason !== 'sdk_unavailable') throw error;
  }
  return createLoadedProductionSdk(loadSdk(windowsSdkEntry(sdkDir)), options);
}

function startServer({
  tcpHost = process.env.TURING_TCP_HOST || '127.0.0.1',
  tcpPort = Number.parseInt(process.env.TURING_TCP_PORT || '18631', 10),
  sdk,
  sdkEntry,
  handoffDir = process.env.TURING_HANDOFF_DIR,
  sharedSecret = process.env.TURING_BRIDGE_SECRET || '',
} = {}) {
  const tokenSdk = sdk || (sdkEntry ? createLoadedProductionSdk(loadSdk(sdkEntry)) : loadProductionSdk());
  const service = { ...createTokenService({ sdk: tokenSdk, handoffDir }), sharedSecret };
  const server = http.createServer((request, response) => {
    handleRequest(request, response, service).catch(() => {
      if (!response.headersSent) jsonResponse(response, 503, { reason: 'internal_error' });
      else response.destroy();
    });
  });
  server.listen({ host: tcpHost, port: tcpPort });
  return server;
}

if (require.main === module) {
  try {
    startServer();
  } catch {
    process.exitCode = 1;
  }
}

module.exports = {
  DEFAULT_CACHE_TTL_MS,
  TokenError,
  createTokenService,
  handleRequest,
  loadProductionSdk,
  createProductionSdk,
  loadSdk,
  normalizeToken,
  startServer,
  windowsSdkEntry,
};
