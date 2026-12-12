const ZEN_DEBUG = @ZEN_DEBUG@;

if (!ZEN_DEBUG) {
 self.console.log = function () { };
 self.console.info = function () { };
 self.console.debug = function () { };
 self.console.error = function () { }
}

// 使用静态 ESM import（与 desktop保持一致）。动态 import() 在某些 Android
// WebView 上行为不可靠，会导致 WASM 版本号 (zen-...) 显示不出来。
import __wbg_init, {
 calculate_zen,
 init_auth_attestation as _wfn1,
 set_network_time_ms as _wsetNet,
 get_plugin_version,
 get_contact_email,
 build_zigzag_mode,
 set_processing_mode,
 set_bi_extreme_mode,
 zen_stream_init,
 zen_stream_push,
 zen_stream_reset
} from './pkg/tdx_zen.js';
import './zen_error_codes.js'; // _EC, _RC, _mapEc

let wasmReady = false;
let wasmInitPromise = null;
const AUTH_APP_ID = 'zen_mobile';
const AUTH_PLATFORM = 'android';
const AUTH_SESSION_TIMEOUT_MS = 10000;
const AUTH_CACHE_TTL_MS = 10000; // 本地授权结果缓存 10 秒
const WASM_FETCH_TIMEOUT_MS = 15000;
let authState = {
  valid: false,
  token: '',
  expireStr: '',
  features: 0,
  machineCode: null,
  attestation: '',
  nonce: '',
  appId: AUTH_APP_ID,
  platform: AUTH_PLATFORM,
  lastCheckTs: 0
};
let authSessionRequestSeq = 0;
const pendingAuthSessionRequests = new Map();

const AnalysisQueue = {
  isProcessing: false,
  pendingRequest: null,

  // 严格串行：只要有任务在跑，新请求一律排队，避免 WASM 并发
  // 与不同 jobId 相互踩死锁、auth 重复请求、结果乱序到达
  canProcess() {
    return !this.isProcessing;
  },

  start() {
    this.isProcessing = true;
  },

  complete() {
    this.isProcessing = false;
  },

  setPending(msg) {
    this.pendingRequest = msg;
  },

  getPending() {
    const req = this.pendingRequest;
    this.pendingRequest = null;
    return req;
  }
};

let streamSession = null;
let streamInitialized = false;

function clearStreamSession() {
  const initialized = streamInitialized;
  streamSession = null;
  streamInitialized = false;
  if (initialized) zen_stream_reset();
}

function streamAuthIdentity(auth) {
  return JSON.stringify([
    auth.machineCode || auth.machine_code || null,
    auth.expireStr || auth.expire_str || '',
    auth.features || 0,
    auth.appId || auth.app_id || '',
    auth.platform || ''
  ]);
}

function streamConfigKey(msg, zigzagMode) {
  const cfg = msg.configValues || {};
  return JSON.stringify([
    msg.symbol || '', msg.period || 0, zigzagMode,
    cfg.processingMode || 'streaming', typeof cfg.biExtreme === 'number' ? cfg.biExtreme : 0
  ]);
}

function canAppendStream(msg, configKey, authKey, high, low, open, close) {
  if (!streamSession || msg.jobId !== streamSession.jobId + 1 ||
      configKey !== streamSession.configKey || authKey !== streamSession.authKey ||
      high.length <= streamSession.high.length ||
      low.length !== high.length || open.length !== high.length || close.length !== high.length) return false;
  // 前缀必须精确一致；容差相等不代表同一份流式会话数据。
  for (let i = 0; i < streamSession.high.length; i++) {
    if (high[i] !== streamSession.high[i] || low[i] !== streamSession.low[i] ||
        open[i] !== streamSession.open[i] || close[i] !== streamSession.close[i]) return false;
  }
  return true;
}

function streamSnapshotToAnalysis(snapshot) {
  const component = (item, index) => ({
    index,
    start_k: item.s,
    end_k: item.e,
    high: item.h,
    low: item.l,
    direction: item.d,
    status: item.st === 'confirmed' ? 1 : item.st === 'pending' ? 2 : 3
  });
  const pivot = item => ({ start_k: item.s, end_k: item.e, zg: item.zg, zd: item.zd, gg: item.gg, dd: item.dd });
  const labels = { 1: ['1B', '1S'], 2: ['2B', '2S'], 3: ['3B', '3S'], 23: ['23B', '23S'] };
  const trading = (snapshot.tp || []).map(item => {
    const offset = item.seg ? 100 : 0;
    return {
      k_index: item.i,
      signal_type: (item.b + offset) * item.d,
      price: item.p,
      text: item.text || labels[item.b][item.d > 0 ? 0 : 1] + (item.seg ? '-XD' : ''),
      is_beichi: false,
      strength: '',
      direction: item.d,
      category: item.seg ? 'segment' : 'stroke'
    };
  });
  const macd = [];
  for (const item of snapshot.divs || []) {
    if (item.kind === 'macd') {
      macd.push({
        k_index: item.i, signal_type: item.d > 0 ? 9 : -9, price: item.p,
        text: item.text, is_beichi: false, strength: item.s,
        direction: item.d, category: 'macd'
      });
    } else {
      trading.push({
        k_index: item.i, signal_type: item.seg ? 100 : 0, price: item.p,
        text: item.text, is_beichi: true, strength: item.s,
        direction: item.d, category: item.seg ? 'segment' : 'stroke'
      });
    }
  }
  return {
    klines: (snapshot.klines || []).map(k => ({
      index: k.i, high: k.h, low: k.l, merged_high: k.mh, merged_low: k.ml, is_independent: k.ind
    })),
    fractals: snapshot.fractals || [],
    strokes: (snapshot.strokes || []).map(component),
    segments: (snapshot.segments || []).map(component),
    stroke_pivots: (snapshot.pivots || []).map(pivot),
    segment_pivots: (snapshot.seg_pivots || []).map(pivot),
    trading_signals: trading,
    macd_divergences: macd
  };
}

function analyzeStreaming(msg, high, low, open, close, zigzagMode, configKey, authKey) {
  const append = canAppendStream(msg, configKey, authKey, high, low, open, close);
  const start = append ? streamSession.high.length : 0;
  if (!append) {
    clearStreamSession();
    if (!zen_stream_init(zigzagMode)) {
      clearStreamSession();
      return null;
    }
    streamInitialized = true;
  }
  let snapshot = null;
  for (let i = start; i < high.length; i++) {
    snapshot = zen_stream_push(high[i], low[i], close[i]);
    if (!snapshot) {
      clearStreamSession();
      return null;
    }
  }
  if (!snapshot) {
    clearStreamSession();
    return null;
  }
  streamSession = {
    jobId: msg.jobId,
    configKey,
    authKey,
    high: high.slice(),
    low: low.slice(),
    open: open.slice(),
    close: close.slice()
  };
  return streamSnapshotToAnalysis(snapshot);
}

// 带超时的 fetch
function fetchWithTimeout(url, options, timeoutMs) {
  const controller = new AbortController();
  const signal = controller.signal;
  const timer = setTimeout(() => { controller.abort(); }, timeoutMs);
  const mergedOptions = Object.assign({}, options, { signal });
  return fetch(url, mergedOptions).then(function(response) {
    clearTimeout(timer);
    return response;
  }).catch(function(e) {
    clearTimeout(timer);
    if (e.name === 'AbortError') {
      throw new Error('WASM fetch 超时 (' + timeoutMs + 'ms)');
    }
    throw e;
  });
}

async function initWasm() {
  if (wasmReady) return;
  if (wasmInitPromise) {
    await wasmInitPromise;
    return;
  }

  wasmInitPromise = (async () => {
    try {
      console.log('[WASM] Starting WASM initialization...');
      console.log('[WASM] Glue loaded via static import, fetching WASM binary...');

      const wasmUrl = './pkg/tdx_zen_bg.wasm';
      console.log('[WASM] Fetching from:', wasmUrl);

      let response = null;
      let lastError = null;
      const maxRetries = 3;
      for (let i = 0; i < maxRetries; i++) {
        try {
          response = await fetchWithTimeout(wasmUrl, { cache: "no-store" }, WASM_FETCH_TIMEOUT_MS);
          console.log('[WASM] Fetch attempt', i, 'status:', response.status, response.statusText);
          if (response.ok) break;
        } catch (e) {
          console.log('[WASM] Fetch attempt', i, 'error:', e.message);
          lastError = e;
          response = null;
        }
        if (i < maxRetries - 1) {
          await new Promise(resolve => setTimeout(resolve, 500));
        }
      }

      if (!response || !response.ok) {
        console.error('[WASM] Fetch failed. Response:', response, 'lastError:', lastError);
        throw new Error('WASM load failed: ' + (lastError ? lastError.message : 'no response'));
      }
      console.log('[WASM] Fetch successful, buffer size:', response.headers.get('content-length'));
      const wasmBuffer = await response.arrayBuffer();
      console.log('[WASM] Buffer size:', wasmBuffer.byteLength);
      console.log('[WASM] Calling __wbg_init...');
      await __wbg_init(wasmBuffer);
      console.log('[WASM] __wbg_init completed');
    } catch (e) {
      console.error('[WASM] Initialization error:', e);
      // 清除缓存的 promise，允许后续重试
      wasmInitPromise = null;
      throw e;
    }
    wasmReady = true;
  })();

  try {
    await wasmInitPromise;
  } catch (e) {
    // 如果初始化失败，wasmInitPromise 已在上面被清除
    // 下次调用 initWasm() 时会重新尝试
    throw e;
  }
}

function updateAuthState(result, machineCode, emitResult, forceEmit, sessionContext) {
  if (!emitResult) return; // 不 emit 时也不更新 authState，避免试探性调用污染状态
  const prevValid = authState.valid;
  const prevExpire = authState.expireStr;
  const prevFeatures = authState.features;
  const attestation = sessionContext && sessionContext.attestation ? sessionContext.attestation : '';
  const nonce = sessionContext && sessionContext.nonce ? sessionContext.nonce : '';
  const appId = sessionContext && sessionContext.appId ? sessionContext.appId : AUTH_APP_ID;
  const platform = sessionContext && sessionContext.platform ? sessionContext.platform : AUTH_PLATFORM;

  if (result && result.valid) {
    const timestamp = Date.now();
    const random = Math.floor(Math.random() * 1000000);
    const token = `ZEN_TOKEN_${timestamp}_${random}`;
    authState = {
      valid: true,
      token,
      expireStr: result.expire_str || '',
      features: result.features || 0,
      machineCode: machineCode || null,
      attestation,
      nonce,
      appId,
      platform,
      lastCheckTs: Date.now()
    };
  } else {
    authState = {
      valid: false,
      token: '',
      expireStr: '',
      features: 0,
      machineCode: machineCode || null,
      attestation,
      nonce,
      appId,
      platform,
      lastCheckTs: Date.now()
    };
  }

  if (emitResult && result) {
    if (forceEmit || result.valid !== prevValid || result.expire_str !== prevExpire || (result.features || 0) !== prevFeatures) {
      const outResult = Object.assign({ machine_code: machineCode || null }, result);
      postMessage({ id: 'auth_result', result: outResult });
    }
  }
}

function requestAuthSessionFromHost() {
  const requestId = `auth-session-${Date.now()}-${++authSessionRequestSeq}`;
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      if (!pendingAuthSessionRequests.has(requestId)) return;
      pendingAuthSessionRequests.delete(requestId);
      reject(new Error('timeout'));
    }, AUTH_SESSION_TIMEOUT_MS);

    pendingAuthSessionRequests.set(requestId, { resolve, reject, timer });
    postMessage({
      id: 'request_auth_session',
      request_id: requestId,
      app_id: AUTH_APP_ID,
      platform: AUTH_PLATFORM
    });
  });
}

function resolveAuthSessionRequest(msg) {
  const pending = pendingAuthSessionRequests.get(msg.request_id);
  if (!pending) return;

  pendingAuthSessionRequests.delete(msg.request_id);
  clearTimeout(pending.timer);
  if (msg.success === false) {
    const err = new Error(msg.message || 'failed');
    err.error_code = msg.error_code || 0;
    pending.reject(err);
    return;
  }
  pending.resolve(msg);
}


function initAuthFromSession(session, emitResult, forceEmit) {
  if (!session || !session.attestation) {
    const result = {
      valid: false,
      message: 'missing session',
      expire_str: '',
      features: 0,
      is_trial: false,
      days_left: 0,
      error_code: _EC.UNKNOWN,
    };
    updateAuthState(result, session && session.machine_code ? session.machine_code : null, emitResult, forceEmit);
    return result;
  }

  // 应用会话中的时间参数
  if (session.network_time_ms) {
    _wsetNet(session.network_time_ms);
  }

  const result = _wfn1(
    session.attestation,
    session.nonce || '',
    session.app_id || AUTH_APP_ID,
    session.platform || AUTH_PLATFORM
  );
  // 将引擎返回码映射为公共码后发给主线程
  result.error_code = _mapEc(result.error_code);
  // 缺少时间参考时按可重试异常处理，下一发请求自动恢复常规口径。
  if (!result.valid && result.error_code === _EC.INVALID && !session.network_time_ms) {
    result.error_code = _EC.NETWORK_TIME_FAILED;
    result.message = 'NTP 不可用';
  }
  updateAuthState(result, session.machine_code || null, emitResult, forceEmit, {
    attestation: session.attestation,
    nonce: session.nonce || '',
    appId: session.app_id || AUTH_APP_ID,
    platform: session.platform || AUTH_PLATFORM
  });
  return result;
}

// 标记是否正在进行状态重试（防止无限循环）
let _attestationRetrying = false;

// 可重试失败在本实例内只静默重取一次
let _invalidRetriedOnce = false;


async function refreshAuthFromServer() {
  if (authState.valid && authState.lastCheckTs > 0 && (Date.now() - authState.lastCheckTs) < AUTH_CACHE_TTL_MS) {
    return authState;
  }
  try {
    const data = await requestAuthSessionFromHost();
    const finalAttestation = data && data.attestation ? data.attestation : '';
    const machineCode = data && data.machine_code ? data.machine_code : '';
    const nonce = data && data.nonce ? data.nonce : '';
    const appId = data && data.app_id ? data.app_id : AUTH_APP_ID;
    const platform = data && data.platform ? data.platform : AUTH_PLATFORM;
    const networkTimeMs = data && data.network_time_ms ? data.network_time_ms : 0;

    // 先不 emit，等确认是否需要重试后再决定是否发送 auth_result
    const result = initAuthFromSession({
      attestation: finalAttestation,
      machine_code: machineCode || null,
      nonce: nonce,
      app_id: appId,
      platform: platform,
      network_time_ms: networkTimeMs
    }, false, false);

    // 可重试失败时静默重取一次，避免显示未知错误。
    if (!result.valid && result.error_code === _EC.UNKNOWN && !_attestationRetrying) {
      _attestationRetrying = true;
      try {
        const retryData = await requestAuthSessionFromHost();
        const retryAttestation = retryData && retryData.attestation ? retryData.attestation : '';
        const retryResult = initAuthFromSession({
          attestation: retryAttestation,
          machine_code: (retryData && retryData.machine_code) || machineCode || null,
          nonce: (retryData && retryData.nonce) || '',
          app_id: (retryData && retryData.app_id) || AUTH_APP_ID,
          platform: (retryData && retryData.platform) || AUTH_PLATFORM,
          network_time_ms: (retryData && retryData.network_time_ms) || networkTimeMs
        }, true, false);
        return retryResult;
      } catch {
        // 重试失败，现在 emit 原始失败结果
        updateAuthState(result, machineCode || null, true, false);
        return result;
      } finally {
        _attestationRetrying = false;
      }
    }

    // 可重试异常静默重取一次，仍失败再如实上报；每个实例最多补一发。
    if (!result.valid && result.error_code === _EC.NETWORK_TIME_FAILED && !_invalidRetriedOnce) {
      _invalidRetriedOnce = true;
      try {
        const retryData = await requestAuthSessionFromHost();
        return initAuthFromSession({
          attestation: retryData && retryData.attestation ? retryData.attestation : '',
          machine_code: (retryData && retryData.machine_code) || machineCode || null,
          nonce: (retryData && retryData.nonce) || '',
          app_id: (retryData && retryData.app_id) || AUTH_APP_ID,
          platform: (retryData && retryData.platform) || AUTH_PLATFORM,
          network_time_ms: (retryData && retryData.network_time_ms) || networkTimeMs
        }, true, true);
      } catch {
        // 重取失败：落到下面，emit 第一次的失败结果
      }
    }

    // 非 UNKNOWN 错误或重试已恢复，正常 emit（forceEmit=true 确保前端收到授权状态更新）
    updateAuthState(result, machineCode || null, true, true);
    return result;
  } catch (e) {
    const errMsg = (e && e.message) || '';
    // 优先使用上层传递的授权错误码（如已过期/机器码不匹配等），
    // 避免将已知的授权失败误判为"未知错误"覆盖 badge
    let errorCode = (e && e.error_code) || 0;
    if (!errorCode) {
      // 无明确错误码时，区分网络错误类型：Go 服务不可达 vs 网络超时
      if (errMsg.includes('Failed to fetch') || errMsg.includes('Load failed') || errMsg.includes('NetworkError')) {
        errorCode = _EC.BACKEND_DOWN;
      } else if (errMsg.includes('timeout')) {
        errorCode = _EC.NETWORK_ERROR;
      } else {
        errorCode = _EC.UNKNOWN;
      }
    }
    const result = { valid: false, message: errMsg || 'failed', expire_str: '', features: 0, is_trial: false, days_left: 0, error_code: errorCode };
    updateAuthState(result, authState.machineCode, true, false);
    return result;
  }
}

async function handleInitAuth(msg) {
  const {
    attestation,
    nonce,
    app_id,
    platform,
    machine_code,
    network_time_ms
  } = msg;
  try {
    await initWasm();
    // 先不 emit，等确认是否需要重试后再决定是否发送 auth_result
    const result = initAuthFromSession({
      machine_code: machine_code || null,
      attestation,
      nonce,
      app_id: app_id || AUTH_APP_ID,
      platform: platform || AUTH_PLATFORM,
      network_time_ms: network_time_ms || 0
    }, false, true);

    // 可重试失败时静默重取一次，避免显示未知错误。
    if (!result.valid && result.error_code === _EC.UNKNOWN && !_attestationRetrying) {
      _attestationRetrying = true;
      try {
        const retryData = await requestAuthSessionFromHost();
        const retryAttestation = retryData && retryData.attestation ? retryData.attestation : '';
        const retryResult = initAuthFromSession({
          attestation: retryAttestation,
          machine_code: (retryData && retryData.machine_code) || machine_code || null,
          nonce: (retryData && retryData.nonce) || '',
          app_id: (retryData && retryData.app_id) || AUTH_APP_ID,
          platform: (retryData && retryData.platform) || AUTH_PLATFORM,
          network_time_ms: (retryData && retryData.network_time_ms) || network_time_ms || 0
        }, true, true);
        if (retryResult.valid) {
          const pending = AnalysisQueue.getPending();
          if (pending) {
            setTimeout(() => handleAnalyze(pending), 50);
          }
        }
        return;
      } catch {
        // 重试失败，现在 emit 原始失败结果
        updateAuthState(result, machine_code || null, true, false);
        return;
      } finally {
        _attestationRetrying = false;
      }
    }

    // 启动阶段对可重试异常补一发，避免状态提示长期滞留。
    if (!result.valid && result.error_code === _EC.NETWORK_TIME_FAILED && !_invalidRetriedOnce) {
      _invalidRetriedOnce = true;
      try {
        const retryData = await requestAuthSessionFromHost();
        const retryResult = initAuthFromSession({
          attestation: retryData && retryData.attestation ? retryData.attestation : '',
          machine_code: (retryData && retryData.machine_code) || machine_code || null,
          nonce: (retryData && retryData.nonce) || '',
          app_id: (retryData && retryData.app_id) || AUTH_APP_ID,
          platform: (retryData && retryData.platform) || AUTH_PLATFORM,
          network_time_ms: (retryData && retryData.network_time_ms) || network_time_ms || 0
        }, true, true);
        if (retryResult.valid) {
          const pending = AnalysisQueue.getPending();
          if (pending) {
            setTimeout(() => handleAnalyze(pending), 50);
          }
        }
        return;
      } catch {
        // 重取失败：emit 第一次的失败结果（forceEmit=true，启动阶段必须让 badge 落定）
        updateAuthState(result, machine_code || null, true, true);
        return;
      }
    }

    // 非 UNKNOWN 错误或无需重试，正常 emit（forceEmit=true 确保前端收到授权状态更新）
    updateAuthState(result, machine_code || null, true, true);

    if (result.valid) {
      const pending = AnalysisQueue.getPending();
      if (pending) {
        setTimeout(() => handleAnalyze(pending), 50);
      }
    }
  } catch (e) {
    postMessage({ id: 'auth_error', error: 'failed' });
  }
}

async function handleAnalyze(msg) {
  const { jobId, symbol } = msg;

  if (!AnalysisQueue.canProcess()) {
    AnalysisQueue.setPending(msg);
    return;
  }

  AnalysisQueue.start();

  try {
    await initWasm();

    const authResult = await refreshAuthFromServer();
    if (!authResult || !authResult.valid) {
      clearStreamSession();
      AnalysisQueue.complete();
      postMessage({ id: 'error', jobId, symbol, error: 'Authorization failed', error_code: (authResult && authResult.error_code) || 0 });
      return;
    }

    const { configValues } = msg;
    const { merge, expand, allowCross, processingMode, gapStroke, newStroke, biExtreme } = configValues || {};

    // 设置处理模式（streaming/batch），默认 streaming
    if (typeof set_processing_mode === 'function') {
      set_processing_mode(processingMode || 'streaming');
    }

    // 设置笔端极值档位（0=不检查 1=只要求终点 2=起点+终点），默认 0
    if (typeof set_bi_extreme_mode === 'function') {
      set_bi_extreme_mode(typeof biExtreme === 'number' ? biExtreme : 0);
    }

    const high = new Float32Array(msg.highBuffer);
    const low = new Float32Array(msg.lowBuffer);
    const open = new Float32Array(msg.openBuffer);
    const close = new Float32Array(msg.closeBuffer);

    const zigzagMode = build_zigzag_mode(
      gapStroke || false,
      newStroke || false,
      merge !== false,
      expand || false,
      allowCross || false
    );

    const configKey = streamConfigKey(msg, zigzagMode);
    const authKey = streamAuthIdentity(authState);
    let result = (processingMode || 'streaming') === 'streaming'
      ? analyzeStreaming(msg, high, low, open, close, zigzagMode, configKey, authKey)
      : null;
    if ((processingMode || 'streaming') !== 'streaming') clearStreamSession();
    if (!result) result = calculate_zen(high, low, open, close, zigzagMode);

    // 极端情况下可能返回空值，强制刷新并重试一次。
    if (!result) {
      clearStreamSession();
      authState.lastCheckTs = 0; // 强制跳过 JS 缓存
      const refreshedAuth = await refreshAuthFromServer();
      if (refreshedAuth && refreshedAuth.valid) {
        result = calculate_zen(high, low, open, close, zigzagMode);
      }
      if (!result) {
        AnalysisQueue.complete();
        postMessage({ id: 'error', jobId, symbol, error: 'Authorization failed', error_code: (refreshedAuth && refreshedAuth.error_code) || _EC.UNKNOWN });
        return;
      }
    }

    // calculate_zen 通过 serde_wasm_bindgen 直接返回对象（无 i64 字段，不会产生 BigInt）
    if (typeof result !== 'object') {
      AnalysisQueue.complete();
      postMessage({ id: 'error', jobId, symbol, error: 'analyze returned empty or invalid result' });
      return;
    }

    const analysis = result;

    const response = {
      ...msg,
      id: 'result',
      analysis: analysis
    };
    delete response.highBuffer;
    delete response.lowBuffer;
    delete response.openBuffer;
    delete response.closeBuffer;

    postMessage(response);
  } catch (e) {
    clearStreamSession();
    postMessage({ id: 'error', jobId, symbol, error: e.stack || e.message || String(e) });
  } finally {
    AnalysisQueue.complete();

    const pending = AnalysisQueue.getPending();
    if (pending) {
      handleAnalyze(pending);
    }
  }
}

addEventListener('message', (e) => {
  const msg = e.data;
  if (!msg || !msg.id) return;

  if (msg.id === 'init') {
    initWasm()
      .then(() => {
        postMessage({ id: 'ready' });
        if (msg.getVersion) {
          if (typeof get_plugin_version === 'function') {
            const version = get_plugin_version();
            postMessage({ id: 'version', version: version });
          } else {
            postMessage({ id: 'version', version: 'unknown', error: 'Function not available' });
          }
        }
      })
      .catch(e => {
        postMessage({ id: 'error', error: String(e) });
      });
  } else if (msg.id === 'auth_session_response') {
    resolveAuthSessionRequest(msg);
  } else if (msg.id === 'analyze') {
    handleAnalyze(msg);
  } else if (msg.id === 'init_auth') {
    handleInitAuth(msg);
  } else if (msg.id === 'get_version') {
    (async () => {
      try {
        await initWasm();
        if (typeof get_plugin_version === 'function') {
          const version = get_plugin_version();
          postMessage({ id: 'version', version: version });
        } else {
          postMessage({ id: 'version', version: 'unknown', error: 'Function not available' });
        }
      } catch (e) {
        postMessage({ id: 'version', version: 'unknown', error: String(e) });
      }
    })();
  } else if (msg.id === 'get_contact_email') {
    (async () => {
      try {
        await initWasm();
        if (typeof get_contact_email === 'function') {
          const email = get_contact_email();
          postMessage({ id: 'contact_email', email: email });
        } else {
          postMessage({ id: 'contact_email', email: '', error: 'Function not available' });
        }
      } catch (e) {
        postMessage({ id: 'contact_email', email: '', error: String(e) });
      }
    })();
  }
});
