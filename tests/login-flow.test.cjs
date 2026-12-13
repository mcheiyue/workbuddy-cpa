const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const { test } = require('node:test');

function page() {
  const elements = new Map();
  const context = {
    console, URL,
    document: {
      getElementById(id) {
        if (!elements.has(id)) elements.set(id, { value: '', textContent: '', hidden: true, dataset: {} });
        return elements.get(id);
      }
    },
    localStorage: { getItem() { return ''; } }
  };
  vm.createContext(context);
  const source = fs.readFileSync('web/app.js', 'utf8');
  assert.match(source, /  init\(\);\s*\}\)\(\);\s*$/);
  vm.runInContext(source.replace(/  init\(\);\s*\}\)\(\);\s*$/, `
  globalThis.flow = {
    state, pollLogin,
    setHooks(hooks) {
      authApi = hooks.authApi; api = hooks.api;
      toast = hooks.toast; closeLoginPanel = function () {};
      loadAccounts = hooks.reload; loadModels = function () {}; loadOverview = function () {};
      scheduleLoginPoll = function () {};
    }
  };
})();`), context);
  const { flow } = context;
  Object.assign(flow.state.login, { busy: true, attempt: 1, epoch: 0, deadline: Date.now() + 60000, state: 'opaque-login-state' });
  return flow;
}

test('宿主保存成功后才确认，确认结束前不展示成功', async () => {
  const flow = page();
  let complete, confirmationStarted;
  const started = new Promise(resolve => { confirmationStarted = resolve; });
  const seen = [];
  flow.setHooks({
    authApi: async () => ({ ok: true, data: { status: 'ok' } }),
    api: async (path, body) => {
      assert.equal(path, '/login-complete');
      assert.equal(body.state, 'opaque-login-state');
      confirmationStarted();
      return new Promise(resolve => { complete = resolve; });
    },
    toast: text => seen.push(text), reload: () => seen.push('reload')
  });
  const poll = flow.pollLogin();
  await started;
  assert.deepEqual(seen, []);
  complete({ ok: true });
  await poll;
  assert.deepEqual(seen, ['登录成功', 'reload']);
});

for (const status of [{ status: 'error', error: 'save failed' }, { status: 'ok', saved: false }, { status: 'ok', adopted: false }]) {
  test(`宿主明确失败不确认恢复 ${JSON.stringify(status)}`, async () => {
    const flow = page();
    let confirmed = 0;
    flow.setHooks({ authApi: async () => ({ ok: true, data: status }), api: async () => { confirmed++; }, toast() {}, reload() {} });
    await flow.pollLogin();
    assert.equal(confirmed, 0);
    assert.equal(flow.state.login.busy, false);
  });
}

for (const change of ['cancel', 'switch']) {
  test(`确认期间${change}丢弃迟到页面结果`, async () => {
    const flow = page();
    let complete, confirmationStarted;
    const started = new Promise(resolve => { confirmationStarted = resolve; });
    const seen = [];
    flow.setHooks({
      authApi: async () => ({ ok: true, data: { status: 'ok' } }),
      api: async () => { confirmationStarted(); return new Promise(resolve => { complete = resolve; }); },
      toast: text => seen.push(text), reload: () => seen.push('reload')
    });
    const poll = flow.pollLogin();
    await started;
    if (change === 'cancel') { flow.state.login.busy = false; flow.state.login.attempt++; }
    else flow.state.epoch++;
    complete({ ok: true });
    await poll;
    assert.deepEqual(seen, []);
  });
}

test('恢复确认失败明确告知登录已保存', async () => {
  const flow = page();
  let message;
  flow.setHooks({ authApi: async () => ({ ok: true, data: { status: 'ok' } }), api: async () => ({ ok: false }), toast: text => { message = text; }, reload() {} });
  await flow.pollLogin();
  assert.match(message, /登录已保存.*恢复确认失败/);
});
