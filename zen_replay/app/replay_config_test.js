/* eslint-env node */
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const html = fs.readFileSync(path.join(__dirname, 'replay.html'), 'utf8');
const match = html.match(/(?:async )?function _saveZenConfig\(\) \{[\s\S]*?\n\}/);
assert.ok(match, 'replay.html must define _saveZenConfig');

function createHarness(fetchImpl) {
  const alerts = [];
  const status = { textContent: '' };
  const context = {
    tdxMode: 9004,
    biExtreme: 1,
    currentMode: 'streaming',
    layers: { stroke: true },
    document: { getElementById: () => status },
    _apiUrl: value => value,
    _apiHeaders: value => value,
    fetch: fetchImpl,
    AbortController,
    setTimeout: (callback, delay) => setTimeout(callback, delay),
    clearTimeout: timer => clearTimeout(timer),
    alert: message => alerts.push(message),
    console: { log() {} },
  };
  vm.createContext(context);
  vm.runInContext(match[0], context);
  return { context, alerts, status };
}

async function save(harness) {
  await harness.context._saveZenConfig();
  await new Promise(resolve => setImmediate(resolve));
}

test('configuration save accepts HTTP and business success', async () => {
  const harness = createHarness(async () => ({ ok: true, json: async () => ({ success: true }) }));
  await save(harness);
  assert.deepEqual(harness.alerts, []);
  assert.equal(harness.status.textContent, '');
  assert.equal(harness.context.tdxMode, 9004);
  assert.equal(harness.context.layers.stroke, true);
});

test('configuration save reports HTTP failure without rejecting local controls', async () => {
  const harness = createHarness(async () => ({
    ok: false,
    status: 500,
    json: async () => ({ success: false, error: 'save config failed' }),
  }));
  await save(harness);
  assert.deepEqual(harness.alerts, []);
  assert.match(harness.status.textContent, /保存配置失败/);
  assert.match(harness.status.textContent, /500/);
  assert.equal(harness.context.tdxMode, 9004);
  assert.equal(harness.context.layers.stroke, true);
});

test('configuration save reports business failure', async () => {
  const harness = createHarness(async () => ({ ok: true, json: async () => ({ success: false }) }));
  await save(harness);
  assert.deepEqual(harness.alerts, []);
  assert.match(harness.status.textContent, /保存配置失败/);
});

test('configuration save reports network failure', async () => {
  const harness = createHarness(async () => { throw new Error('offline'); });
  await save(harness);
  assert.deepEqual(harness.alerts, []);
  assert.match(harness.status.textContent, /保存配置失败/);
  assert.match(harness.status.textContent, /offline/);
});

test('configuration saves are serialized and the newest result wins', async () => {
  const requests = [];
  const harness = createHarness((url, options) => new Promise(resolve => {
    requests.push({ body: JSON.parse(options.body), resolve });
  }));

  const first = harness.context._saveZenConfig();
  harness.context.tdxMode = 9005;
  const second = harness.context._saveZenConfig();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.length, 1, '第一次保存未完成时不得发起第二次 POST');
  assert.equal(requests[0].body.zenConfig.tdxMode, 9004);

  requests[0].resolve({ ok: true, json: async () => ({ success: false, error: '旧保存失败' }) });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.length, 2);
  assert.equal(requests[1].body.zenConfig.tdxMode, 9005);

  requests[1].resolve({ ok: true, json: async () => ({ success: true }) });
  await Promise.all([first, second]);
  assert.equal(harness.status.textContent, '', '新保存成功后不得残留旧请求的错误');
  assert.deepEqual(harness.alerts, []);
});

test('configuration save times out and releases the queue without retrying', async () => {
  const requests = [];
  const harness = createHarness((url, options) => new Promise((resolve, reject) => {
    requests.push({ body: JSON.parse(options.body), signal: options.signal, resolve, reject });
  }));
  const realSetTimeout = global.setTimeout;
  global.setTimeout = (callback, delay) => realSetTimeout(callback, delay === 10000 ? 5 : delay);
  try {
    const first = harness.context._saveZenConfig();
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(requests.length, 1);
    assert.equal(requests[0].signal.aborted, false);

    await first;
    assert.match(harness.status.textContent, /保存超时/);
    assert.equal(requests[0].signal.aborted, true);
    assert.equal(requests.length, 1, '超时后不得自动重试旧请求');

    harness.context.tdxMode = 9005;
    const second = harness.context._saveZenConfig();
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(requests.length, 2, '超时后队列必须继续处理新保存');
    requests[1].resolve({ ok: true, json: async () => ({ success: true }) });
    await second;
    assert.equal(harness.status.textContent, '');
  } finally {
    global.setTimeout = realSetTimeout;
  }
});

test('configuration save reports the newest queued failure', async () => {
  const requests = [];
  const harness = createHarness(() => new Promise(resolve => {
    requests.push(resolve);
  }));

  const first = harness.context._saveZenConfig();
  harness.context.tdxMode = 9005;
  const second = harness.context._saveZenConfig();
  await new Promise(resolve => setImmediate(resolve));
  requests[0]({ ok: true, json: async () => ({ success: true }) });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.length, 2);
  requests[1]({ ok: true, json: async () => ({ success: false, error: '新保存失败' }) });
  await Promise.all([first, second]);
  assert.match(harness.status.textContent, /新保存失败/);
});
