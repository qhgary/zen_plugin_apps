package com.zen.mobile

import android.annotation.SuppressLint
import android.graphics.Color
import android.os.Bundle
import android.util.Log
import com.zen.mobile.BuildConfig
import android.view.KeyEvent
import android.view.MotionEvent
import android.view.View
import android.webkit.ConsoleMessage
import android.webkit.JavascriptInterface
import android.webkit.WebChromeClient
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebSettings
import android.webkit.WebView
import android.webkit.WebViewClient
import android.webkit.RenderProcessGoneDetail
import android.widget.FrameLayout
import androidx.appcompat.app.AppCompatActivity
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import zen_android_api.Zen_android_api
import java.io.File
import java.io.FileOutputStream
import java.util.concurrent.atomic.AtomicBoolean
import kotlin.system.exitProcess

class MainActivity : AppCompatActivity() {

    private lateinit var webView: WebView
    private lateinit var rootLayout: FrameLayout
    private val tag = "ZenMobile"
    private var machineCode = ""
    private var authRuntimeClient: ZenAuthRuntimeClient? = null
    private val isShuttingDown = AtomicBoolean(false)
    private var currentServerPort: Int = 8888
    private var serverToken: String = ""
    private var loadRetryCount = 0
    private val maxLoadRetries = 3
    // APK 里前后端同进程：进程死 → Go 服务随进程消失，不存在孤儿。
    // 剩下的缺口只有一个 —— 后台期间服务意外停掉（系统/ROM 干扰），回前台要能自愈。
    @Volatile private var serverReady = false
    private var wentBackground = false
    private var returnProbeInFlight = false

    companion object {
        private val DEBUG = BuildConfig.DEBUG
    }

    private val PREFS_NAME = "ZenMobilePrefs"
    private val KEY_LICENSE_ACCEPTED = "license_accepted"

    @SuppressLint("SetJavaScriptEnabled")
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        
        WindowCompat.setDecorFitsSystemWindows(window, false)

        rootLayout = FrameLayout(this).apply {
            setBackgroundColor(Color.BLACK)
        }
        
        webView = WebView(this)
        rootLayout.addView(webView, FrameLayout.LayoutParams(FrameLayout.LayoutParams.MATCH_PARENT, FrameLayout.LayoutParams.MATCH_PARENT))
        
        ViewCompat.setOnApplyWindowInsetsListener(rootLayout) { view, insets ->
            val systemBars = insets.getInsets(WindowInsetsCompat.Type.systemBars())
            view.setPadding(systemBars.left, systemBars.top, systemBars.right, 0)
            insets
        }

        setupWebViewSettings(webView.settings)
        webView.setLayerType(View.LAYER_TYPE_HARDWARE, null)
        if ((applicationInfo.flags and android.content.pm.ApplicationInfo.FLAG_DEBUGGABLE) != 0) {
            WebView.setWebContentsDebuggingEnabled(true)
        }

        webView.webViewClient = object : WebViewClient() {
            override fun shouldOverrideUrlLoading(view: WebView?, request: WebResourceRequest?): Boolean = false

            override fun onRenderProcessGone(view: WebView?, detail: RenderProcessGoneDetail?): Boolean {
                // 前端渲染进程崩了 = 前端没了。APK 里前后端必须同生共死：
                // 主动停服并退出，而不是让一个只有 Go 服务的进程活在后台。
                Log.e(tag, "WebView renderer gone (didCrash=${detail?.didCrash()}); shutting down with backend")
                runOnUiThread { safeShutdown() }
                return true
            }

            override fun onReceivedError(
                view: WebView?,
                request: WebResourceRequest?,
                error: WebResourceError?
            ) {
                super.onReceivedError(view, request, error)
                // 只认主文档：子资源（图片/JS/CSS）失败不该整页重加载
                if (request?.isForMainFrame != true) return
                val url = request.url?.toString() ?: return
                // release 里 Log.v/d/i 被 proguard 剥掉，这一发必须用 Log.w 才留得下痕迹
                Log.w(tag, "Main-frame load failed: $url code=${error?.errorCode} ${error?.description}")
                // 兜底错误页走 file:///android_asset/，重加载它没有意义
                if (!url.startsWith("http://127.0.0.1:")) return
                if (++loadRetryCount > maxLoadRetries) {
                    showFatalAuthError("本地服务无响应，请重新打开应用")
                    return
                }
                webView.postDelayed({
                    // 这一发落在 1 s 之后，期间 Activity 可能被销毁（配置变更/用户退出）；
                    // 对已销毁的 WebView 再 loadUrl 不做，交给下一次 onCreate 重新起
                    if (!isFinishing && !isDestroyed) webView.loadUrl(url)
                }, 1000L)
            }

            override fun onPageFinished(view: WebView?, url: String?) {                super.onPageFinished(view, url)
                loadRetryCount = 0
                if (DEBUG) Log.d(tag, "Page finished: $url")
                
                val fixJs = """
                    (function() {
                        console.log('ZenMobile: Applying stability and touch patches...');
                        window.HQCHART_MOBILE = true;
                        window.IS_MOBILE = true;
                        
                        var originalError = window.onerror;
                        window.onerror = function(msg, url, line, col, error) {
                            if (url && url.indexOf('StockData.js') >= 0) {
                                console.warn('ZenMobile: Suppressed StockData error:', msg);
                                return true; 
                            }
                            if (originalError) return originalError.apply(this, arguments);
                            return false;
                        };

                        if (window.JSChart && window.JSChart.GetResource) {
                            var res = JSChart.GetResource();
                            res.IsMobile = true;
                            res.IsCanvas = true;
                            res.Click2Hover = false;
                        }
                        
                        var style = document.createElement('style');
                        style.innerHTML = `
                            * { -webkit-tap-highlight-color: rgba(66, 133, 244, 0.4) !important; }
                            canvas { cursor: pointer !important; touch-action: pan-y !important; }
                        `;
                        document.head.appendChild(style);

                        var startX, startY, startTime;
                        var lastTapTime = 0, lastTapX = 0, lastTapY = 0;
                        var DBL_TAP_MS = 300, DBL_TAP_DIST = 30;
                        function simulateEvent(type, x, y, target) {
                            var evt = new MouseEvent(type, {
                                clientX: x, clientY: y, bubbles: true, cancelable: true, view: window
                            });
                            target.dispatchEvent(evt);
                        }

                        document.addEventListener('touchstart', function(e) {
                            startX = e.touches[0].clientX;
                            startY = e.touches[0].clientY;
                            startTime = Date.now();
                            var t = document.elementFromPoint(startX, startY);
                            if (t && t.tagName === 'CANVAS' && e.cancelable) {
                                e.preventDefault();
                            }
                        }, true);

                        document.addEventListener('touchend', function(e) {
                            var endX = e.changedTouches[0].clientX;
                            var endY = e.changedTouches[0].clientY;
                            var duration = Date.now() - startTime;
                            var dist = Math.sqrt(Math.pow(endX - startX, 2) + Math.pow(endY - startY, 2));

                            if (dist < 15 && duration < 300) {
                                var target = document.elementFromPoint(endX, endY);
                                if (target && target.tagName === 'CANVAS') {
                                    if (e.cancelable) e.preventDefault();
                                    var now = Date.now();
                                    var isDoubleTap = (now - lastTapTime) < DBL_TAP_MS
                                        && Math.abs(endX - lastTapX) < DBL_TAP_DIST
                                        && Math.abs(endY - lastTapY) < DBL_TAP_DIST;
                                    if (isDoubleTap) {
                                        // 双击：派发 dblclick，触发 HQChart EnableDBClick 切换十字星显示/隐藏
                                        simulateEvent('dblclick', endX, endY, target);
                                        lastTapTime = 0;
                                    } else {
                                        // 单击：仅记录时间/位置，不派发事件（不触发十字星）
                                        lastTapTime = now;
                                        lastTapX = endX;
                                        lastTapY = endY;
                                    }
                                    target.focus();
                                }
                            }
                        }, true);

                        // 弹窗触摸支持补丁：HQChart 的 DialogSearchIndex/DialogDrawTool 只绑定鼠标事件
                        // 手机版需要：1.标题栏触摸拖动 2.点击外部关闭 3.显示时位置校正到可视区内
                        function patchDialogTouchSupport() {
                            var DIALOG_SEL = '.UMyChart_SearchIndex_Dialog_Div, .UMyChart_ModifyIndexParam_Dialog_Div, .UMyChart_DrawTool_Dialog_Div';
                            function isVisible(el) {
                                return el && el.style && el.style.visibility === 'visible';
                            }
                            function clampIntoView(el) {
                                if (!isVisible(el)) return;
                                var rect = el.getBoundingClientRect();
                                var vw = window.innerWidth, vh = window.innerHeight;
                                var left = el.offsetLeft, top = el.offsetTop;
                                if (rect.right > vw) left = Math.max(0, left - (rect.right - vw) - 4);
                                if (rect.bottom > vh) top = Math.max(0, top - (rect.bottom - vh) - 4);
                                if (rect.left < 0) left = 4;
                                if (rect.top < 0) top = 4;
                                el.style.left = left + 'px';
                                el.style.top = top + 'px';
                            }
                            function bindTitleTouch(dialog) {
                                if (dialog.__zenTouchPatched) return;
                                dialog.__zenTouchPatched = true;
                                var title = dialog.querySelector('.UMyChart_SearchIndex_Title_Div, .UMyChart_DrawTool_Title_Div, .UMyChart_ModifyIndexParam_Title_Div');
                                if (!title) return;
                                var drag = null;
                                title.addEventListener('touchstart', function(e) {
                                    if (!isVisible(dialog)) return;
                                    var t = e.touches[0];
                                    drag = {
                                        startX: t.clientX, startY: t.clientY,
                                        dlgLeft: dialog.offsetLeft, dlgTop: dialog.offsetTop
                                    };
                                    if (e.cancelable) e.preventDefault();
                                }, { passive: false });
                                title.addEventListener('touchmove', function(e) {
                                    if (!drag) return;
                                    var t = e.touches[0];
                                    var dx = t.clientX - drag.startX;
                                    var dy = t.clientY - drag.startY;
                                    var newLeft = drag.dlgLeft + dx;
                                    var newTop = drag.dlgTop + dy;
                                    var vw = window.innerWidth, vh = window.innerHeight;
                                    var w = dialog.offsetWidth, h = dialog.offsetHeight;
                                    if (newLeft < 0) newLeft = 0;
                                    if (newTop < 0) newTop = 0;
                                    if (newLeft + w > vw) newLeft = Math.max(0, vw - w);
                                    if (newTop + h > vh) newTop = Math.max(0, vh - h);
                                    dialog.style.left = newLeft + 'px';
                                    dialog.style.top = newTop + 'px';
                                    if (e.cancelable) e.preventDefault();
                                }, { passive: false });
                                title.addEventListener('touchend', function(e) {
                                    drag = null;
                                    if (e.cancelable) e.preventDefault();
                                }, { passive: false });
                                // 关闭按钮触摸支持：HQChart 只绑定 onmousedown，手机需补 touchend
                                var closeBtn = dialog.querySelector('.UMyChart_SearchIndex_Close_Div, .UMyChart_DrawTool_Close_Div, .UMyChart_ModifyIndexParam_Close_Div');
                                if (closeBtn) {
                                    closeBtn.addEventListener('touchend', function(e) {
                                        if (!isVisible(dialog)) return;
                                        if (e.cancelable) e.preventDefault();
                                        // 直接触发 HQChart 绑定的 onmousedown 回调
                                        if (closeBtn.onmousedown) {
                                            closeBtn.onmousedown({ clientX: 0, clientY: 0, preventDefault: function(){}, stopPropagation: function(){} });
                                        } else {
                                            dialog.style.visibility = 'hidden';
                                        }
                                    }, { passive: false });
                                }
                            }
                            function patchAll() {
                                document.querySelectorAll(DIALOG_SEL).forEach(function(el) {
                                    bindTitleTouch(el);
                                    clampIntoView(el);
                                });
                            }
                            // 监听弹窗显示/隐藏
                            var observer = new MutationObserver(function(mutations) {
                                for (var i = 0; i < mutations.length; i++) {
                                    var m = mutations[i];
                                    if (m.type === 'attributes' && m.attributeName === 'style') {
                                        var el = m.target;
                                        if (el.matches && el.matches(DIALOG_SEL) && isVisible(el)) {
                                            bindTitleTouch(el);
                                            clampIntoView(el);
                                        }
                                    }
                                    if (m.type === 'childList') {
                                        m.addedNodes.forEach(function(node) {
                                            if (node.nodeType === 1) {
                                                if (node.matches && node.matches(DIALOG_SEL)) bindTitleTouch(node);
                                                if (node.querySelectorAll) {
                                                    node.querySelectorAll(DIALOG_SEL).forEach(bindTitleTouch);
                                                }
                                            }
                                        });
                                    }
                                }
                            });
                            observer.observe(document.body || document.documentElement, {
                                childList: true, subtree: true,
                                attributes: true, attributeFilter: ['style']
                            });
                            // 点击外部关闭（仅对可见弹窗）
                            document.addEventListener('touchstart', function(e) {
                                var dialogs = document.querySelectorAll(DIALOG_SEL);
                                for (var i = 0; i < dialogs.length; i++) {
                                    var d = dialogs[i];
                                    if (!isVisible(d)) continue;
                                    var rect = d.getBoundingClientRect();
                                    var t = e.touches[0];
                                    if (t.clientX < rect.left || t.clientX > rect.right ||
                                        t.clientY < rect.top || t.clientY > rect.bottom) {
                                        d.style.visibility = 'hidden';
                                        if (e.cancelable) e.preventDefault();
                                    }
                                }
                            }, true);
                            patchAll();
                            console.log('ZenMobile: Dialog touch support patched');
                        }
                        if (document.body) patchDialogTouchSupport();
                        else document.addEventListener('DOMContentLoaded', patchDialogTouchSupport);

                        window.dispatchEvent(new Event('resize'));
                    })();
                """.trimIndent()
                view?.evaluateJavascript(fixJs, null)
            }
        }

        webView.webChromeClient = object : WebChromeClient() {
            override fun onConsoleMessage(consoleMessage: ConsoleMessage?): Boolean {
                if (DEBUG) Log.d("ZenJS", "${consoleMessage?.message()}")
                return true
            }
        }

        setContentView(rootLayout)
        webView.requestFocus()

        // 处理 Back 键：在许可证页面按返回键等同于点击"取消"
        webView.setOnKeyListener { _, keyCode, event ->
            if (keyCode == KeyEvent.KEYCODE_BACK && event.action == MotionEvent.ACTION_UP) {
                val currentUrl = webView.url ?: ""
                if (currentUrl.contains("license_agreement")) {
                    // 在许可证页面，按返回键等同于取消
                    webView.evaluateJavascript("window.Android?.onLicenseCancelled()", null)
                    true
                } else {
                    false
                }
            } else {
                false
            }
        }

        authRuntimeClient = ZenAuthRuntimeClient.create(tag)
        val runtimeClient = authRuntimeClient
        if (runtimeClient == null) {
            showFatalAuthError("授权运行时缺失，请安装完整版本")
            return
        }

        // 本机只读平台属性原值，指纹口径由 AAR 侧统一维护
        val androidMachineCode = getAndroidMachineCode()
        if (DEBUG) Log.i(tag, "Android native machine code obtained")
        machineCode = androidMachineCode
        webView.addJavascriptInterface(ZenAuthBridge(runtimeClient), "ZenAuthBridge")
        webView.addJavascriptInterface(AndroidLicenseInterface(), "Android") // Add license interface

        Thread {
            try {
                prepareAssets()
                val assetDir = File(filesDir, "zen_assets")
                if (DEBUG) Log.i(tag, "Starting Go server")
                val port = Zen_android_api.startServer(assetDir.absolutePath, 8888L, machineCode, false).toInt()
                if (port <= 0) {
                    // 端口没绑上就没有人在听；继续用 8888 去加载只会得到一张机器人错误页
                    Log.e(tag, "Go server failed to start (return=$port)")
                    runOnUiThread { showFatalAuthError("本地服务启动失败，请重新打开应用") }
                    return@Thread
                }
                currentServerPort = port
                serverToken = Zen_android_api.getAuthToken()
                if (serverToken.isEmpty()) {
                    serverToken = java.util.UUID.randomUUID().toString().replace("-", "")
                    Zen_android_api.setAuthToken(serverToken)
                }
                if (DEBUG) Log.i(tag, "Go server started on port: $currentServerPort")
                patchLocalServicePort(assetDir, currentServerPort)
                serverReady = true

                val initialUrl = initialAppUrl()
                if (DEBUG) Log.d(tag, "Loading initial URL")
                runOnUiThread { webView.loadUrl(initialUrl) }
            } catch (e: Exception) {
                Log.e(tag, "Initialization failed", e)
                runOnUiThread { showFatalAuthError("初始化失败：${e.message ?: e.javaClass.simpleName}") }
            }
        }.start()
    }

    private fun showFatalAuthError(message: String) {
        // 三个调用点里有两个来自后台初始化线程，宽限期后 Activity 可能已经不在了
        if (isFinishing || isDestroyed) return
        val html = """
            <html>
            <head>
                <meta name="viewport" content="width=device-width, initial-scale=1.0, user-scalable=no" />
                <style>
                    body {
                        margin: 0;
                        padding: 24px;
                        background: #111;
                        color: #f5f5f5;
                        font-family: sans-serif;
                    }
                    .box {
                        margin-top: 20vh;
                        padding: 20px;
                        border: 1px solid #444;
                        border-radius: 12px;
                        background: #1c1c1c;
                    }
                    .title {
                        font-size: 18px;
                        margin-bottom: 12px;
                    }
                    .desc {
                        font-size: 14px;
                        line-height: 1.6;
                        color: #ccc;
                    }
                </style>
            </head>
            <body>
                <div class="box">
                    <div class="title">授权初始化失败</div>
                    <div class="desc">$message</div>
                </div>
            </body>
            </html>
        """.trimIndent()
        webView.loadDataWithBaseURL("file:///android_asset/", html, "text/html", "utf-8", null)
    }

    private fun prepareAssets() {
        val assetDir = File(filesDir, "zen_assets")
        
        // 尝试使用符号链接模式（开发时）
        val useSymlink = trySymlinkAssets(assetDir)
        
        if (!useSymlink) {
            // 回退到复制模式
            prepareAssetsCopy(assetDir)
        }
    }

    // 开发模式：使用符号链接指向 APK 中的 assets
    private fun trySymlinkAssets(assetDir: File): Boolean {
        try {
            // 获取 APK 中的原始 assets 路径
            val apkAssetsPath = applicationInfo.sourceDir.let { apkPath ->
                // APK 中 assets 位于 /assets 目录
                // 我们直接在 app 的 filesDir 创建指向 APK 资产的符号链接
                // 但这在普通应用权限下不可行，改用复制模式
                null
            }

            // 检查是否强制使用复制模式（通过 SharedPreferences 控制）
            val prefs = getSharedPreferences("zen_mobile", MODE_PRIVATE)
            if (prefs.getBoolean("force_copy_mode", false)) {
                if (DEBUG) Log.d(tag, "Force copy mode enabled")
                return false
            }

            // 尝试创建符号链接到源文件（仅用于开发测试）
            // 注意：在生产环境中，APK 的 assets 是只读的，无法创建符号链接
            // 这里我们保留符号链接的可能性，但默认使用复制模式
            return false
        } catch (e: Exception) {
            if (DEBUG) Log.e(tag, "Symlink mode failed: ${e.message}")
            return false
        }
    }

    private fun prepareAssetsCopy(assetDir: File) {
        if (!assetDir.exists()) assetDir.mkdirs()

        // 拷贝资源
        copyAssets("", assetDir)
    }

    private fun patchLocalServicePort(assetDir: File, port: Int) {
        val svcFile = File(assetDir, "ZenLocalService.js")
        if (svcFile.exists()) {
            try {
                val content = svcFile.readText()
                val patchedContent = content.replace("localhost:8888", "127.0.0.1:$port")
                if (content != patchedContent) svcFile.writeText(patchedContent)
            } catch (e: Exception) {
                if (DEBUG) Log.e(tag, "Failed to patch ZenLocalService.js", e)
            }
        }
    }

    @SuppressLint("SetJavaScriptEnabled")
    private fun setupWebViewSettings(settings: WebSettings) {
        settings.apply {
            javaScriptEnabled = true
            domStorageEnabled = true
            allowFileAccess = true
            allowContentAccess = true
            setSupportZoom(false)
            builtInZoomControls = false
            mixedContentMode = WebSettings.MIXED_CONTENT_ALWAYS_ALLOW
            useWideViewPort = true
            loadWithOverviewMode = true
            cacheMode = WebSettings.LOAD_NO_CACHE
        }
    }

    private fun copyAssets(path: String, destDir: File) {
        val manager = assets
        val list = manager.list(path)
        if (list.isNullOrEmpty()) {
            // 不再跳过 license 文件，确保它被复制
            // if (path.contains("zen_license")) return

            try {
                manager.open(path).use { input ->
                    val outFile = File(destDir, path)
                    outFile.parentFile?.mkdirs()
                    FileOutputStream(outFile).use { output -> input.copyTo(output) }
                }
            } catch (_: Exception) {}
        } else {
            for (name in list) copyAssets(if (path.isEmpty()) name else "$path/$name", destDir)
        }
    }

    override fun onStop() {
        super.onStop()
        // 只标记，不停服：后台/锁屏/休眠期间服务必须一直在。
        wentBackground = true
    }

    override fun onResume() {
        super.onResume()
        if (wentBackground) {
            wentBackground = false
            probeServerAfterReturn()
        }
    }

    // 回前台探活：后台期间进程若曾被系统部分回收/服务异常停摆，页面会是一张死页。
    // 探 /api/health，答不回来就重新 startServer 并重载页面；答得回来什么都不做。
    private fun probeServerAfterReturn() {
        if (isShuttingDown.get() || isFinishing || isDestroyed) return
        if (!serverReady || currentServerPort <= 0 || loadRetryCount > 0) return
        if (returnProbeInFlight) return
        returnProbeInFlight = true
        Thread {
            try {
                if (httpHealthOk(currentServerPort)) return@Thread
                Log.w(tag, "Health check failed after returning to foreground, restarting Go server")
                serverReady = false
                try { Zen_android_api.stopServer() } catch (_: Exception) {}
                val assetDir = File(filesDir, "zen_assets")
                val port = Zen_android_api.startServer(assetDir.absolutePath, 8888L, machineCode, false).toInt()
                if (port <= 0) {
                    Log.e(tag, "Go server failed to restart (return=$port)")
                    runOnUiThread { showFatalAuthError("本地服务启动失败，请重新打开应用") }
                    return@Thread
                }
                currentServerPort = port
                serverToken = Zen_android_api.getAuthToken()
                if (serverToken.isEmpty()) {
                    serverToken = java.util.UUID.randomUUID().toString().replace("-", "")
                    Zen_android_api.setAuthToken(serverToken)
                }
                patchLocalServicePort(assetDir, currentServerPort)
                serverReady = true
                runOnUiThread {
                    if (isFinishing || isDestroyed) return@runOnUiThread
                    loadRetryCount = 0
                    webView.loadUrl(initialAppUrl())
                }
            } catch (e: Exception) {
                Log.e(tag, "Failed to recover server after return", e)
                runOnUiThread { showFatalAuthError("本地服务恢复失败，请重新打开应用") }
            } finally {
                returnProbeInFlight = false
            }
        }.start()
    }

    private fun initialAppUrl(): String = when (getLicenseAcceptedState()) {
        1 -> "http://127.0.0.1:$currentServerPort/zen_mobile.html?token=$serverToken"
        // 2 = 协议正文已变更：带 renew=1 让协议页显示变更横幅
        2 -> "http://127.0.0.1:$currentServerPort/license_agreement.html?token=$serverToken&renew=1"
        else -> "http://127.0.0.1:$currentServerPort/license_agreement.html?token=$serverToken"
    }

    private fun httpHealthOk(port: Int): Boolean {
        return try {
            val conn = java.net.URL("http://127.0.0.1:$port/api/health").openConnection() as java.net.HttpURLConnection
            conn.requestMethod = "HEAD"
            conn.connectTimeout = 2000
            conn.readTimeout = 2000
            val code = conn.responseCode
            conn.disconnect()
            code in 200..399
        } catch (_: Exception) {
            false
        }
    }

    override fun onDestroy() {
        super.onDestroy()
        // isFinishing 才代表这个 Activity 真的走完了。配置变更（字体/密度/多窗口尺寸等没在
        // configChanges 里声明的）触发的销毁后面紧跟一次重建，这里停服+exitProcess 等于把一次
        // 系统级重排放大成"应用没了、服务也死了"。重建后的 onCreate 会重新 startServer
        // （AAR 内部先停再起），服务不需要这一发插手。
        if (!isFinishing) {
            Log.w(tag, "onDestroy while not finishing (config change): keeping Go server alive")
            try {
                webView.stopLoading()
                (webView.parent as? android.view.ViewGroup)?.removeView(webView)
                webView.destroy()
            } catch (_: Exception) {}
            return
        }
        safeShutdown()
    }

    private fun safeShutdown() {
        if (!isShuttingDown.compareAndSet(false, true)) return
        serverReady = false
        Thread {
            try { Zen_android_api.stopServer() } catch (_: Exception) {}
            runOnUiThread {
                try {
                    webView.stopLoading()
                    webView.loadUrl("about:blank")
                    webView.destroy()
                } catch (_: Exception) {}
                finishAndRemoveTask()
                rootLayout.postDelayed({ exitProcess(0) }, 300)
            }
        }.start()
    }

    private class ZenAuthBridge(
        private val runtimeClient: ZenAuthRuntimeClient
    ) {
        @JavascriptInterface
        fun getStatus(): String {
            val status = runtimeClient.getStatus()
            if (DEBUG) Log.i("ZenAuthBridge", "getStatus called")
            return status
        }

        @JavascriptInterface
        fun createSession(nonce: String, appId: String, platform: String): String {
            return runtimeClient.createSession(nonce, "zen_mobile", "android")
        }

        @JavascriptInterface
        fun saveLicense(licenseKey: String): String = runtimeClient.saveLicense(licenseKey)
    }

    private class ZenAuthRuntimeClient(
        private val logTag: String
    ) {
        companion object {
            fun create(logTag: String): ZenAuthRuntimeClient? {
                return try {
                    if (DEBUG) Log.i(logTag, "Using gomobile static API")
                    ZenAuthRuntimeClient(logTag)
                } catch (e: Exception) {
                    if (DEBUG) Log.e(logTag, "Failed to init auth runtime: ${e.message}")
                    null
                }
            }
        }

        fun getMachineCode(): String? {
            return try {
                Zen_android_api.getMachineCode().takeIf { it.isNotBlank() }
            } catch (e: Exception) {
                if (DEBUG) Log.e(logTag, "getMachineCode failed: ${e.message}")
                null
            }
        }

        fun getStatus(): String {
            return try {
                Zen_android_api.getStatus() ?: "{\"success\":false}"
            } catch (e: Exception) {
                if (DEBUG) Log.e(logTag, "getStatus failed: ${e.message}")
                "{\"success\":false}"
            }
        }

        fun createSession(nonce: String, appId: String, platform: String): String {
            return try {
                Zen_android_api.createSession(nonce, appId, platform) ?: "{\"success\":false}"
            } catch (e: Exception) {
                if (DEBUG) Log.e(logTag, "createSession failed: ${e.message}")
                "{\"success\":false}"
            }
        }

        fun saveLicense(licenseKey: String): String {
            return try {
                Zen_android_api.saveLicense(licenseKey) ?: "{\"success\":false}"
            } catch (e: Exception) {
                if (DEBUG) Log.e(logTag, "saveLicense failed: ${e.message}")
                "{\"success\":false}"
            }
        }
    }

    private fun getAndroidMachineCode(): String {
        @Suppress("DEPRECATION") val serial = android.os.Build.SERIAL
        val props = readBuildProp()
        @Suppress("DEPRECATION") val hardware = props["ro.hardware"] ?: android.os.Build.HARDWARE
        @Suppress("DEPRECATION") val model = props["ro.product.model"] ?: android.os.Build.MODEL
        @Suppress("DEPRECATION") val apiModel = android.os.Build.MODEL
        @Suppress("DEPRECATION") val apiBrand = android.os.Build.BRAND
        return Zen_android_api.buildMachineCode(
            serial, props["ro.board.platform"] ?: "", hardware, model,
            props["ro.product.cpu.abi"] ?: "", apiModel, apiBrand,
        )
    }

    private fun readBuildProp(): Map<String, String> {
        val props = mutableMapOf<String, String>()
        try {
            val lines = java.io.File("/system/build.prop").readLines()
            for (line in lines) {
                if (line.startsWith("#") || !line.contains("=")) continue
                val parts = line.split("=", limit = 2)
                if (parts.size == 2) {
                    props[parts[0].trim()] = parts[1].trim()
                }
            }
        } catch (_: Exception) {}
        return props
    }

    /// 协议正文（与 getLicenseContent 同一文本源）的 SHA-256 hex。
    /// 协议文本变动时重新展示协议。
    private fun agreementHash(): String {
        return try {
            val licenseFile = File(filesDir, "zen_assets/LICENSE")
            if (!licenseFile.exists()) return ""
            val md = java.security.MessageDigest.getInstance("SHA-256")
            md.digest(licenseFile.readText().toByteArray()).joinToString("") { "%02x".format(it) }
        } catch (e: Exception) {
            ""
        }
    }

    /// 协议同意状态: 0=从未同意, 1=已同意且协议未变更, 2=协议已变更需重新同意
    private fun getLicenseAcceptedState(): Int {
        val prefs = getSharedPreferences(PREFS_NAME, MODE_PRIVATE)
        val accepted = prefs.getBoolean(KEY_LICENSE_ACCEPTED, false)
        if (!accepted) return 0

        val ts = prefs.getString("license_accepted_ts", "") ?: ""
        val sig = prefs.getString("license_accepted_sig", "") ?: ""
        if (ts.isEmpty() || sig.isEmpty()) return 0

        return try {
            if (Zen_android_api.verifyLicenseAgreement(machineCode, ts, sig, agreementHash())) 1 else 2
        } catch (e: Exception) {
            0
        }
    }

    private inner class AndroidLicenseInterface {
        @JavascriptInterface
        fun getUiVersion(): String {
            return BuildConfig.VERSION_NAME.removePrefix("V")
        }

        @JavascriptInterface
        fun getLicenseContent(): String {
            return try {
                val licenseFile = File(filesDir, "zen_assets/LICENSE")
                if (licenseFile.exists()) {
                    licenseFile.readText()
                } else {
                    if (DEBUG) Log.e(tag, "LICENSE file not found in assets.")
                    "Error: License file not found."
                }
            } catch (e: Exception) {
                if (DEBUG) Log.e(tag, "Failed to read LICENSE file: ${e.message}")
                "Error: Failed to read license content."
            }
        }

        @JavascriptInterface
        fun onLicenseAgreed() {
            if (DEBUG) Log.d(tag, "License agreed by user.")
            val prefs = getSharedPreferences(PREFS_NAME, MODE_PRIVATE)
            val ts = System.currentTimeMillis().toString()
            val sig = try {
                Zen_android_api.signLicenseAgreement(machineCode, ts, agreementHash())
            } catch (e: Exception) {
                if (DEBUG) Log.e(tag, "signLicenseAgreement failed, license not accepted: ${e.message}")
                return
            }
            prefs.edit()
                .putBoolean(KEY_LICENSE_ACCEPTED, true)
                .putString("license_accepted_ts", ts)
                .putString("license_accepted_sig", sig)
                .apply()
            // SharedPreferences 已保存，下次启动时会检查并加载主页面
            // 这里直接加载主页面即可
            runOnUiThread {
                val url = "http://127.0.0.1:$currentServerPort/zen_mobile.html?token=$serverToken"
                webView.loadUrl(url)
            }
        }

        @JavascriptInterface
        fun onLicenseCancelled() {
            if (DEBUG) Log.d(tag, "License cancelled by user. Exiting app.")
            try {
                Zen_android_api.stopServer()
            } catch (e: Exception) {
                if (DEBUG) Log.e(tag, "Failed to stop server: ${e.message}")
            }
            runOnUiThread {
                finishAndRemoveTask()
                android.os.Process.killProcess(android.os.Process.myPid())
            }
        }

        @JavascriptInterface
        fun closeApp() {
            if (DEBUG) Log.d(tag, "closeApp called. Exiting app.")
            try {
                Zen_android_api.stopServer()
            } catch (e: Exception) {
                if (DEBUG) Log.e(tag, "Failed to stop server: ${e.message}")
            }
            runOnUiThread {
                finishAndRemoveTask()
                android.os.Process.killProcess(android.os.Process.myPid())
            }
        }
    }
}
