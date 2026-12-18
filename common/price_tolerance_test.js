/* eslint-env node */
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const source = fs.readFileSync(path.join(__dirname, 'price_tolerance.js'), 'utf8');
const context = {};
vm.createContext(context);
vm.runInContext(source, context);
const price = context.ZenPrice;

test('price comparisons include the tolerance boundary', () => {
  const base = 10;
  const inside = price.EPSILON * 0.5;
  const outside = price.EPSILON * 2;
  assert.equal(price.eq(base + inside, base), true);
  assert.equal(price.ne(base + inside, base), false);
  assert.equal(price.eq(base + outside, base), false);
  assert.equal(price.ne(base + outside, base), true);
  assert.equal(price.gt(base + inside, base), false);
  assert.equal(price.gt(base + outside, base), true);
  assert.equal(price.lt(base - inside, base), false);
  assert.equal(price.lt(base - outside, base), true);
  assert.equal(price.ge(base - inside, base), true);
  assert.equal(price.ge(base - outside, base), false);
  assert.equal(price.le(base + inside, base), true);
  assert.equal(price.le(base + outside, base), false);
});

test('price extrema keep the left operand within tolerance', () => {
  const base = 1;
  const inside = price.EPSILON * 0.5;
  const outside = price.EPSILON * 2;
  assert.equal(price.min(base + inside, base), base + inside);
  assert.equal(price.max(base, base + inside), base);
  assert.equal(price.min(base - outside, base), base - outside);
  assert.equal(price.max(base, base + outside), base + outside);
});

test('price extrema propagate NaN like Math min and max', () => {
  assert.equal(price.min(NaN, 2), 2);
  assert.equal(price.min(1, NaN), 1);
  assert.equal(Number.isNaN(price.min(NaN, NaN)), true);
  assert.equal(price.max(NaN, 2), 2);
  assert.equal(price.max(1, NaN), 1);
  assert.equal(Number.isNaN(price.max(NaN, NaN)), true);
});
