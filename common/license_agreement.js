// License Agreement 交互逻辑
// 供 Desktop/Replay/DLL 平台调用

function licenseDecisionFailureMessage(response) {
    if (response) {
        if (response.status === 403) return '登录状态已失效，请关闭页面后重新打开';
        if (response.status >= 500) {
            var failure = '';
            try { failure = response.headers.get('X-Zen-License-Failure') || ''; } catch (e) { /* 无响应头对象 */ }
            if (failure === 'helper_unavailable') return '授权组件未响应，请重启插件后重试';
            if (failure === 'helper_rejected') return '授权组件未能保存协议状态，请重试';
            return '服务器未能保存协议状态，请重试';
        }
        return '协议状态保存失败（HTTP ' + response.status + '），请重试';
    }
    return '无法连接插件服务，请确认插件仍在运行后重试';
}

// 协议页自愈判定，返回三种结果：
//   'ok'      正文已渲染，什么都不做（也用于清理历史重试标记）
//   'reload'  正文缺失且本次尚未重试，可以刷新一次
//   'gave-up' 正文仍缺失但已自动刷过一次，不再刷新，把决定权交回用户
// 慢机/浏览器冷启动时偶发：页面已导航、地址栏有 URL，但正文是空的，手动刷新即可恢复。
// 判据用正文文字长度：真实协议正文数万字，缺失时几乎为 0，阈值取 200 字足够保守。
function licensePageReloadAction(contentEl, alreadyRetried) {
    var text = contentEl ? (contentEl.textContent || '').replace(/\s+/g, '') : '';
    if (text.length >= 200) return 'ok';
    return alreadyRetried ? 'gave-up' : 'reload';
}

(function() {
    'use strict';

    // 空白页自愈：正文正常不动；缺失时只自动刷新一次；刷过一次仍缺失也不再刷。
    // sessionStorage 不可用（file:// WebView、隐私模式）时不刷新——无法保证"只刷一次"，
    // 宁可留给用户手动刷新，也不能把服务端异常变成无限刷新。
    (function armBlankPageAutoReload() {
        var RETRY_KEY = 'zen_license_blank_reload';

        function check() {
            var store;
            try { store = window.sessionStorage; } catch (e) { store = null; }
            if (!store) return;

            var retried;
            try { retried = store.getItem(RETRY_KEY) === '1'; } catch (e) { return; }

            var action = licensePageReloadAction(document.getElementById('license-content'), retried);
            if (action === 'ok') {
                if (retried) {
                    try { store.removeItem(RETRY_KEY); } catch (e) { /* 清理失败不影响展示 */ }
                }
                return;
            }
            if (action !== 'reload') return;

            try { store.setItem(RETRY_KEY, '1'); } catch (e) { return; }
            window.location.reload();
        }

        if (document.readyState === 'complete') check();
        else window.addEventListener('load', check);
    })();

    // 协议变更重同意模式：desktop/replay 服务端注入 window.__ZEN_EULA_RENEW=1，
    // Android 端以 URL 参数 renew=1 标识。DLL 场景横幅由服务端直接注入 HTML，不经过此分支。
    var renewByParam = false;
    try {
        renewByParam = new URLSearchParams(window.location.search).get('renew') === '1';
    } catch (e) { /* 老浏览器无 URLSearchParams 时按非变更处理 */ }
    if ((window.__ZEN_EULA_RENEW || renewByParam) && document.body) {
        // 普通文档流内的一行：只让这一行是红底，不覆盖页面自己的标题栏。
        // body 是 flex 纵向布局，作为首个 flex 子项自然占住自己的高度，无需占位块。
        var renewBanner = document.createElement('div');
        renewBanner.style.cssText = 'flex-shrink:0;'
            + 'background:#c0392b;color:#fff;text-align:center;padding:6px 16px;'
            + 'font-size:14px;line-height:1.4;font-weight:600;';
        renewBanner.textContent = '协议内容已变更，请重新阅读并同意后方可继续使用';
        document.body.insertBefore(renewBanner, document.body.firstChild);
    }

    var agreeBtn = document.getElementById('agree-button');
    var scrollHint = document.getElementById('scroll-hint');
    var cancelBtn = document.getElementById('cancel-button');

    if (!agreeBtn || !cancelBtn) {
        console.error('License agreement buttons not found');
        return;
    }

    // 读取主程序下发的 serverToken（用于 /license-decision 鉴权）
    // 端点已被 corsHandler 包装，无 token 会被 403 拒绝 → 决策信号丢失、主页打不开
    // 凭据来源优先级：URL ?token=（历史链接）> 服务端注入的 window.__ZEN_TOKEN。
    // 注入值使请求不依赖 zen_token_<port> cookie——cookie 能否被携带取决于浏览器的
    // 同源/防跟踪策略（Safari ITP、"阻止所有 Cookie"、IP 主机名下的 SameSite=Strict
    // 处理与 Chromium 不同），一旦不发弹窗内请求就全 403。地址栏依然不出现 token。
    // 刻意不用 sessionStorage 缓存：服务重启后 token 会变，旧 token 会压过本次注入的
    // 新 token，导致弹窗内请求 403。
    var serverToken = (function () {
        var params = new URLSearchParams(window.location.search);
        var fromUrl = params.get('token') || '';
        var t = fromUrl || (typeof window.__ZEN_TOKEN === 'string' ? window.__ZEN_TOKEN : '');
        if (fromUrl) {
            params.delete('token');
            var qs = params.toString();
            try {
                history.replaceState(null, '', window.location.pathname + (qs ? '?' + qs : '') + window.location.hash);
            } catch (e) { /* WebView file:// 等场景 replaceState 不可用 */ }
        }
        return t;
    })();

    function withToken(url) {
        if (!serverToken) return url;
        var sep = url.indexOf('?') === -1 ? '?' : '&';
        return url + sep + 'token=' + encodeURIComponent(serverToken);
    }

    // SSE 长连接：后端通过连接断开感知 license 页面关闭
    // 不受浏览器标签页节流影响——TCP 连接由 OS 维持，不依赖 JS 定时器
    var _aliveES = new EventSource(withToken('/license-alive'));

    // onbeforeunload：浏览器即将关闭时主动关闭 SSE 连接，让后端立即感知
    window.addEventListener('beforeunload', function() {
        _aliveES.close();
    });

    // 滚动检测：必须滚动到底部才能点击同意
    // 改进：同时监听 license-content 和 window/document 的滚动事件
    // 解决 Windows Edge 等浏览器布局差异导致的检测失效问题
    var agreed = false;

    function enableAgree() {
        if (agreed) return;
        agreed = true;
        agreeBtn.disabled = false;
        if (scrollHint) scrollHint.style.display = 'none';
    }

    function checkScrollToBottom() {
        var contentEl = document.getElementById('license-content');
        if (!contentEl) return;

        // 检查是否已经滚动到底部（或内容本身就不需要滚动）
        var isAtBottom = contentEl.scrollHeight - contentEl.scrollTop - contentEl.clientHeight < 50;

        // 额外检查：如果 scrollHeight <= clientHeight（内容不足以滚动），也直接启用
        var contentNotScrollable = contentEl.scrollHeight <= contentEl.clientHeight + 2;

        if (isAtBottom || contentNotScrollable) {
            enableAgree();
        }
    }

    // 监听 license-content 的滚动
    document.getElementById('license-content').addEventListener('scroll', checkScrollToBottom, { passive: true });

    // 同时监听 window 滚动（兼容某些浏览器的事件冒泡或不同滚动机制）
    window.addEventListener('scroll', checkScrollToBottom, { passive: true });

    // 页面加载完成后也检查一次（处理内容较少的情况）
    window.addEventListener('load', checkScrollToBottom);

    // 立即执行一次检查（确保按钮状态正确）
    checkScrollToBottom();

    // 延迟再检查一次（等待字体渲染/布局完成后 scrollHeight 可能变化）
    setTimeout(checkScrollToBottom, 500);

    // 方法2：IntersectionObserver（现代浏览器更可靠的检测方式）
    // 在内容末尾插入哨兵元素，检测它是否进入视口
    var contentEl = document.getElementById('license-content');
    if (contentEl && 'IntersectionObserver' in window) {
        var sentinel = document.createElement('div');
        sentinel.style.height = '1px';
        sentinel.style.width = '100%';
        sentinel.style.marginTop = '4px';
        contentEl.appendChild(sentinel);
        var io = new IntersectionObserver(function(entries) {
            entries.forEach(function(entry) {
                if (entry.isIntersecting) {
                    enableAgree();
                }
            });
        }, {
            root: contentEl,
            threshold: 0,
            rootMargin: '0px 0px 80px 0px'
        });
        io.observe(sentinel);
    }

    // Agree button
    agreeBtn.addEventListener('click', function() {
        // Android platform: call native callback
        if (window.Android && window.Android.onLicenseAgreed) {
            window.Android.onLicenseAgreed();
            return;
        }
        // Desktop/Replay platform: use replace navigation to avoid keeping license page in history.
        // This improves close-tab behavior later on the main page.
        agreeBtn.disabled = true;
        var decisionResponse = null;
        fetch(withToken('/license-decision?accept=1'), { method: 'GET' })
        .then(function(resp) {
            decisionResponse = resp;
            // 服务端只有在同意状态确实落盘后才返回 2xx。失败必须留在本页重试：
            // 以前 Promise 一 resolve 就跳走，把"没保存成功"伪装成成功，
            // 下次启动又弹协议（用户看到的就是"点过也没用"）。
            if (!resp.ok) throw new Error('HTTP ' + resp.status);
            document.body.innerHTML = '<div style="display:flex;align-items:center;justify-content:center;height:100vh;flex-direction:column;background:white;color:#27ae60;"><h1>协议已同意</h1><p>正在启动插件，请稍候...</p></div>';
            // 一律 replace 到不带 token 的主页面：主页 HTML 由服务端注入
            // window.__ZEN_TOKEN，凭据不依赖 cookie 也不进地址栏。
            // close/about:blank 会让标签页白屏，用户误以为"点同意进不去"
            //（2026-09 replay 实测）。
            setTimeout(function() {
                window.location.replace('/');
            }, 500);
        })
        .catch(function() {
            agreeBtn.disabled = false;
            if (scrollHint) {
                scrollHint.textContent = licenseDecisionFailureMessage(decisionResponse);
                scrollHint.style.display = '';
            }
        });
    });

    // Cancel button - close backend and this tab immediately.
    cancelBtn.addEventListener('click', function() {
        // Android platform: call native callback.
        if (window.Android && window.Android.onLicenseCancelled) {
            window.Android.onLicenseCancelled();
            return;
        }
        // Desktop/Replay platform:
        // 1) notify backend to exit (best effort),
        // 2) try to close current tab using multiple strategies.
        var cancelUrl = withToken('/license-decision?accept=0');
        try {
            if (navigator.sendBeacon) {
                navigator.sendBeacon(cancelUrl);
            } else {
                fetch(cancelUrl, { method: 'POST', keepalive: true }).catch(function() {});
            }
        } catch (e) {
            // Ignore network errors and continue closing flow.
        }

        // Preferred path for script-opened pages.
        window.open('', '_self');
        window.close();

        // Fallback path for stricter browser policies.
        // 导航到 about:blank 会销毁本页 JS 上下文，后续不再安排其他回退动作。
        setTimeout(function() {
            window.location.replace('about:blank');
            window.close();
        }, 120);
    });

    // Desktop 桌面应用不需要 beforeunload 确认，可直接关闭
    // 保留此处以便未来需要时启用
    // window.addEventListener('beforeunload', function(e) { ... });

})();
