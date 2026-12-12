/* eslint-env node */
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const source = fs.readFileSync(path.join(__dirname, 'license_agreement.js'), 'utf8');
const match = source.match(/function licenseDecisionFailureMessage\([\s\S]*?\n\}/);
assert.ok(match, 'license_agreement.js must define licenseDecisionFailureMessage');
const reloadMatch = source.match(/function licensePageReloadAction\([\s\S]*?\n\}/);
assert.ok(reloadMatch, 'license_agreement.js must define licensePageReloadAction');
const context = {};
vm.createContext(context);
vm.runInContext(match[0], context);
vm.runInContext(reloadMatch[0], context);

function response(status, failure) {
  return { status, headers: { get: name => name === 'X-Zen-License-Failure' ? failure : null } };
}

test('protocol acceptance distinguishes network failure', () => {
  assert.match(context.licenseDecisionFailureMessage(null, new Error('offline')), /无法连接插件服务/);
});

test('protocol acceptance distinguishes expired credentials', () => {
  assert.match(context.licenseDecisionFailureMessage(response(403), null), /登录状态已失效/);
});

test('protocol acceptance distinguishes helper unavailable', () => {
  assert.match(context.licenseDecisionFailureMessage(response(500, 'helper_unavailable'), null), /授权组件未响应/);
});

test('protocol acceptance distinguishes helper rejection', () => {
  assert.match(context.licenseDecisionFailureMessage(response(500, 'helper_rejected'), null), /授权组件未能保存/);
});

test('protocol acceptance distinguishes other server failures', () => {
  assert.match(context.licenseDecisionFailureMessage(response(503), null), /服务器未能保存/);
});

function contentEl(text) {
  return { textContent: text };
}

test('blank license page triggers one reload', () => {
  assert.equal(context.licensePageReloadAction(contentEl(''), false), 'reload');
  assert.equal(context.licensePageReloadAction(null, false), 'reload');
  assert.equal(context.licensePageReloadAction(contentEl('请阅读全部条款'), false), 'reload');
});

test('rendered license page never reloads', () => {
  const body = '第一条 本协议是您与作者之间关于使用本软件的法律协议。'.repeat(20);
  assert.equal(context.licensePageReloadAction(contentEl(body), false), 'ok');
});

test('blank license page reloads at most once', () => {
  assert.equal(context.licensePageReloadAction(null, true), 'gave-up');
  assert.equal(context.licensePageReloadAction(contentEl(''), true), 'gave-up');
});
