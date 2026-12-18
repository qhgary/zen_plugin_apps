(function () {
  'use strict';

  const EPSILON = 1e-6;

  function eq(a, b) {
    return Math.abs(a - b) <= EPSILON;
  }

  function ne(a, b) {
    return !eq(a, b);
  }

  function gt(a, b) {
    return a - b > EPSILON;
  }

  function ge(a, b) {
    return a - b >= -EPSILON;
  }

  function lt(a, b) {
    return b - a > EPSILON;
  }

  function le(a, b) {
    return b - a >= -EPSILON;
  }

  function min(a, b) {
    if (Number.isNaN(a)) return b;
    if (Number.isNaN(b)) return a;
    return lt(b, a) ? b : a;
  }

  function max(a, b) {
    if (Number.isNaN(a)) return b;
    if (Number.isNaN(b)) return a;
    return gt(b, a) ? b : a;
  }

  globalThis.ZenPrice = { EPSILON, eq, ne, gt, ge, lt, le, min, max };
})();
