package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	core "zenservice"
)

// maxBodyBytes 限制 HTTP 请求体大小，防止恶意超大请求耗尽内存
const maxBodyBytes = 1 << 20 // 1MB

// wasmAssetKey 为保留字段（当前构建链不注入，恒为空）；生效值见 currentWasmAssetKey。
// 空值只出现在未注入的本地调试构建：此时 wasm 按明文分发，行为与历史一致。
var wasmAssetKey string

// sealedWasmMagic 是密封资产的封包头标识（与预置组件写入的一致）。
var sealedWasmMagic = []byte("ZENWASM1")

// decodeSealedWasm 校验并解开密封资产封包。
// 认证标签由 GCM 在 Open 时一并校验：内容被改动或密钥不匹配都解不开，
// 绝不把密文当 wasm 发出去让浏览器静默编译失败。
// currentWasmAssetKey 返回运行时生效的 wasm 资产解密钥（由本地授权组件提供）。
func currentWasmAssetKey() string {
	if wasmAssetKey != "" {
		return wasmAssetKey
	}
	helperWasmKeyMu.Lock()
	defer helperWasmKeyMu.Unlock()
	return helperWasmKey
}

func decodeSealedWasm(data []byte) ([]byte, error) {
	if len(data) < len(sealedWasmMagic)+12+16 || !bytes.Equal(data[:len(sealedWasmMagic)], sealedWasmMagic) {
		return nil, fmt.Errorf("not a sealed asset")
	}
	key, err := hex.DecodeString(strings.TrimSpace(currentWasmAssetKey()))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("asset key unavailable")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := data[len(sealedWasmMagic) : len(sealedWasmMagic)+gcm.NonceSize()]
	return gcm.Open(nil, nonce, data[len(sealedWasmMagic)+gcm.NonceSize():], nil)
}

// ensureWasmAssetKeyFromHelper 兜底取钥：wasm 请求到达时若还没有密钥（例如直接
// 打开开发者工具请求 wasm、尚未走过任何授权 API），主动向本地授权组件请求一次。
// 通常它在首个授权 API 调用时已就绪并顺手取过钥，这里只补漏；失败不致命——
// sealed 资产会按 mismatch 明确报错，绝不静默发出密文。
func ensureWasmAssetKeyFromHelper() {
	if currentWasmAssetKey() != "" {
		return
	}
	resp, err := callAuthHelper(AuthHelperRequest{Action: "wasm_asset_key"})
	if err != nil {
		logger("[Helper] runtime: request failed: %v", err)
		return
	}
	if resp.WasmAssetKey != "" {
		helperWasmKeyMu.Lock()
		helperWasmKey = resp.WasmAssetKey
		helperWasmKeyMu.Unlock()
		logger("[Helper] runtime: ready")
	}
}

// resolveWasmAsset 按构建预期核对并还原 wasm 响应体：
//   - 注入密钥 + 密封资产：解密后交付（release 正常路径）；
//   - 注入密钥 + 明文资产、或无密钥 + 密封资产：产物与密钥不同批，报错拒绝，
//     既不把明文误当密封品交付，也不把密文原样发出去让浏览器静默编译失败；
//   - 无密钥 + 明文资产：debug 未封装路径，原样交付。
func resolveWasmAsset(data []byte) ([]byte, error) {
	ensureWasmAssetKeyFromHelper()
	sealed := bytes.HasPrefix(data, sealedWasmMagic)
	keyInjected := len(currentWasmAssetKey()) > 0
	switch {
	case keyInjected && sealed:
		return decodeSealedWasm(data)
	case keyInjected || sealed:
		return nil, fmt.Errorf("wasm asset/key mismatch: sealed=%v keyInjected=%v", sealed, keyInjected)
	default:
		return data, nil
	}
}

// AuthResponse 授权验证结果
type AuthResponse struct {
	Valid             bool   `json:"valid"`
	Message           string `json:"message"`
	ExpireStr         string `json:"expire_str"`
	ExpireTs          int64  `json:"expire_ts"`
	Features          uint32 `json:"features"`
	AvailableFeatures string `json:"available_features"`
	User              string `json:"user"`
	IsTrial           bool   `json:"is_trial"`
	DaysLeft          int32  `json:"days_left"`
	ErrorCode         uint32 `json:"error_code"`
}

// cleanupAndExit 清理资源并退出程序
func cleanupAndExit(code int) {
	logger("正在清理资源并退出 (code=%d)...", code)

	// 清理端口文件与旧版本遗留的带 token 文件
	removeInstancePortFile()

	// 关闭数据源连接
	core.CloseDataSource()

	// 关闭 Go 打开的浏览器
	if browserPID > 0 {
		switch runtime.GOOS {
		case "darwin", "linux":
			exec.Command("kill", "-9", fmt.Sprintf("%d", browserPID)).Run()
			logger("已关闭浏览器进程 (PID: %d)", browserPID)
		case "windows":
			cmd := exec.Command("taskkill", "/F", "/PID", fmt.Sprintf("%d", browserPID))
			hideWindowSysProcAttr(cmd)
			cmd.Run()
		}
	}

	closeHostTerminalWindow()
	os.Exit(code)
}

type AuthHelperRequest struct {
	Action     string `json:"action"`
	Nonce      string `json:"nonce,omitempty"`
	AppID      string `json:"app_id,omitempty"`
	Platform   string `json:"platform,omitempty"`
	LicenseKey string `json:"license_key,omitempty"`
}

type AuthHelperResponse struct {
	Success       bool          `json:"success"`
	Message       string        `json:"message"`
	MachineCode   string        `json:"machine_code"`
	AuthResult    *AuthResponse `json:"auth_result"`
	Attestation   string        `json:"attestation"`
	LicenseKey    string        `json:"license_key,omitempty"`
	WasmAssetKey string        `json:"wasm_asset_key,omitempty"`
	NetworkTimeMs int64         `json:"network_time_ms,omitempty"`
	// 会话参数由宿主决定并回传给页面。
	Nonce    string `json:"nonce,omitempty"`
	AppID    string `json:"app_id,omitempty"`
	Platform string `json:"platform,omitempty"`
}

func helperBinaryName() string {
	if runtime.GOOS == "windows" {
		return "zen_auth_helper.exe"
	}
	return "zen_auth_helper"
}

var (
	helperProcess *exec.Cmd
	helperStdin   io.WriteCloser
	helperStdout  *bufio.Reader
	helperMu      sync.Mutex
	// helperWasmKey 是 helper 运行时下发的 wasm 资产解密钥（构建期编码注入 helper，
	// 私钥级存放）。空 = helper 未提供；wasm 请求按 sealed+无钥 fail-closed。
	helperWasmKeyMu sync.Mutex
	helperWasmKey   string
)

// helperReadTimeout 是给认证模块单行响应的上限。正常链路是毫秒级，
// 卡住通常是子进程被安全软件/权限弹窗拦在启动阶段；没有上限时 ReadString
// 会永久阻塞，调用它的 HTTP 处理器也跟着冻住。
const helperReadTimeout = 15 * time.Second

var errHelperReadTimeout = errors.New("认证模块响应超时")

// readHelperLine 在 helperReadTimeout 内读一行。
// 超时后底层 goroutine 仍阻塞在管道上，调用方必须 kill 子进程并丢弃该 reader
// （管道关闭后 goroutine 才退出），绝不能继续复用。
func readHelperLine(r *bufio.Reader) (string, error) {
	type lineResult struct {
		line string
		err  error
	}
	ch := make(chan lineResult, 1)
	go func() {
		line, err := r.ReadString('\n')
		ch <- lineResult{line, err}
	}()
	select {
	case res := <-ch:
		return res.line, res.err
	case <-time.After(helperReadTimeout):
		return "", errHelperReadTimeout
	}
}

// licenseFileNames 授权文件名的读取顺序，判据仅为"文件存在"，靠前命中即用。
// 首个是规范名，其余为兼容别名。
var licenseFileNames = []string{
	"zen_license.key",
	"zen_license.txt",
	"zen_license.key.txt",
	"zen_license.txt.key",
	"zen_license.key.key",
	"zen_license.txt.txt",
	"zen_license",
}

// findLicenseFile 返回 dir 内按候选名优先级命中的授权文件；全不命中时返回 dir 下的规范名，
// 即新建/写回的落点。
func findLicenseFile(dir string) string {
	for _, name := range licenseFileNames {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return filepath.Join(dir, licenseFileNames[0])
}

// getLicenseFilePath 返回 license 文件的持久存储路径
// desktop 只在自身所在目录内按候选名优先级查找，没有找到就等同没有该文件处理。
// 不回退到 %APPDATA%\zen\ 目录——desktop 的授权只落在 exeDir。
func getLicenseFilePath() string {
	if exePath, err := os.Executable(); err == nil {
		return findLicenseFile(filepath.Dir(exePath))
	}
	return licenseFileNames[0]
}

func extractHelperToTemp() (string, error) {
	if len(embeddedHelper) == 0 {
		return "", fmt.Errorf("认证模块未嵌入")
	}
	// 固定路径 per 程序类型，避免多次运行产生临时文件残留。
	// DLL 用 zen_auth_dll/，Replay 用 zen_auth_replay/，Desktop 用 zen_auth_desktop/。
	tempDir := filepath.Join(os.TempDir(), "zen_auth_desktop")
	if err := os.MkdirAll(tempDir, 0700); err != nil {
		return "", fmt.Errorf("创建临时目录失败: %w", err)
	}
	helperPath := filepath.Join(tempDir, helperBinaryName())

	// 完整性校验：如果已有 helper 且 SHA256 匹配，直接复用，避免重复写入
	if info, err := os.Stat(helperPath); err == nil && !info.IsDir() {
		if info.Size() == int64(len(embeddedHelper)) {
			if existing, err := os.ReadFile(helperPath); err == nil {
				existingHash := sha256.Sum256(existing)
				embeddedHash := sha256.Sum256(embeddedHelper)
				if bytes.Equal(existingHash[:], embeddedHash[:]) {
					return helperPath, nil // 复用已有 helper
				}
			}
		}
	}

	if err := os.WriteFile(helperPath, embeddedHelper, 0700); err != nil {
		return "", fmt.Errorf("写入认证模块失败: %w", err)
	}
	return helperPath, nil
}

func findAuthHelperPath() (string, error) {
	if len(embeddedHelper) > 0 {
		return extractHelperToTemp()
	}

	candidates := make([]string, 0, 5)
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exePath)
		candidates = append(candidates, filepath.Join(exeDir, helperBinaryName()))
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates,
			filepath.Join(cwd, helperBinaryName()),
			filepath.Join(cwd, "..", "..", "..", "target", "debug", helperBinaryName()),
			filepath.Join(cwd, "..", "..", "..", "target", "release", helperBinaryName()),
		)
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("未找到认证模块，请确认 %s 已部署", helperBinaryName())
}

func startHelperProcessLocked() error {
	if helperProcess != nil && helperProcess.Process != nil {
		return nil
	}

	// 构建完整性自检：本产物必须带上有配套材料时才会写入的构建期注入值
	// （见 getHelperPublicKeyHex 文档）。缺这一发意味着构建时用的配套材料不完整，
	// 属构建流程异常，启动即报错而不是让用户端功能静默失败。
	if getHelperPublicKeyHex() == "" {
		return fmt.Errorf("构建异常: 本地构建缺少配套材料 (GOOS=%s)，请按 SETUP.md 用完整发行包重新构建", runtime.GOOS)
	}

	helperPath, err := findAuthHelperPath()
	if err != nil {
		return err
	}
	if err := verifyHelperIntegrity(helperPath); err != nil {
		return err
	}
	logger("启动 auth helper: %s", helperPath)

	if handshakeSharedKeyHex == "" {
		handshakeSharedKeyHex = hex.EncodeToString(generateHandshakeSharedKey())
		logger("已生成本次会话握手密钥 (32B)")
	}

	cmd := exec.Command(helperPath)
	setupHelperSysProcAttr(cmd)
	cmd.Env = append(os.Environ(),
		"ZEN_LICENSE_PATH="+getLicenseFilePath(),
		"ZEN_HANDSHAKE_KEY="+handshakeSharedKeyHex,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("创建 stdin 管道失败: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("创建 stdout 管道失败: %w", err)
	}

	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动认证模块失败: %w", err)
	}

	helperProcess = cmd
	helperStdin = stdin
	helperStdout = bufio.NewReader(stdout)

	// === 双向认证握手 ===
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		cmd.Process.Kill()
		return fmt.Errorf("生成握手 nonce 失败: %w", err)
	}
	hmacSig := computeHandshakeHMAC(nonce)

	handshakeReq := map[string]interface{}{
		"action": "handshake",
		"nonce":  hex.EncodeToString(nonce),
		"hmac":   hex.EncodeToString(hmacSig),
		"pid":    os.Getpid(),
	}
	handshakeJSON, err := json.Marshal(handshakeReq)
	if err != nil {
		cmd.Process.Kill()
		return fmt.Errorf("序列化握手请求失败: %w", err)
	}

	if _, err := stdin.Write(handshakeJSON); err != nil {
		cmd.Process.Kill()
		return fmt.Errorf("发送握手请求失败: %w", err)
	}
	if _, err := stdin.Write([]byte("\n")); err != nil {
		cmd.Process.Kill()
		return fmt.Errorf("发送握手换行失败: %w", err)
	}

	// 等待 helper 响应: READY 或 REJECT
	ready, err := readHelperLine(helperStdout)
	if err != nil {
		cmd.Process.Kill()
		if errors.Is(err, errHelperReadTimeout) {
			return fmt.Errorf("等待认证模块响应超时 (%s)，请检查安全软件是否拦截了子进程", helperReadTimeout)
		}
		return fmt.Errorf("等待认证模块响应失败: %w", err)
	}
	ready = strings.TrimSpace(ready)
	if ready != "READY" {
		cmd.Process.Kill()
		if strings.HasPrefix(ready, "REJECT_KEY_MISSING") {
			return fmt.Errorf("认证模块拒绝启动: 握手密钥未注入 (部署异常)")
		}
		return fmt.Errorf("认证模块握手验证失败: %q (期望 READY)", ready)
	}
	logger("auth helper 握手验证通过，已就绪")

	// wasm 资产解密钥随 helper 就绪立即取一次：之后所有 wasm 请求都会用到它。
	// 取不到不致命——sealed 资产会按 mismatch 明确报错，绝不静默发出密文。
	fetchWasmAssetKeyFromHelper()

	return nil
}

// fetchWasmAssetKeyFromHelper 向已握手的本地授权组件索取 wasm 运行时解密钥。
//
// 密钥由该组件以私钥级标准内嵌并在运行时提供；本进程只在内存持有最终值，
// 不落盘、不写日志。必须在持有 helperMu 的路径上调用（复用其 stdin/stdout 通道）。
func fetchWasmAssetKeyFromHelper() {
	payload, err := json.Marshal(AuthHelperRequest{Action: "wasm_asset_key"})
	if err != nil {
		return
	}
	if _, err := helperStdin.Write(payload); err != nil {
		logger("[Helper] runtime: channel write failed: %v", err)
		return
	}
	if _, err := helperStdin.Write([]byte("\n")); err != nil {
		logger("[Helper] runtime: channel write failed: %v", err)
		return
	}
	line, err := readHelperLine(helperStdout)
	if err != nil {
		logger("[Helper] runtime: channel read failed: %v", err)
		return
	}
	var response AuthHelperResponse
	if err := json.Unmarshal([]byte(line), &response); err != nil {
		return
	}
	if response.WasmAssetKey != "" {
		helperWasmKeyMu.Lock()
		helperWasmKey = response.WasmAssetKey
		helperWasmKeyMu.Unlock()
		logger("[Helper] runtime: ready")
	} else {
		logger("[Helper] runtime: no value provided")
	}
}

func callAuthHelper(request AuthHelperRequest) (*AuthHelperResponse, error) {
	helperMu.Lock()
	defer helperMu.Unlock()

	if helperProcess == nil {
		if err := startHelperProcessLocked(); err != nil {
			return nil, err
		}
	}

	payload, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}

	// 尝试发送请求并读取响应，失败时重启 helper 重试一次
	for attempt := 0; attempt < 2; attempt++ {
		stdin := helperStdin
		stdout := helperStdout

		logger("[Helper] ==> action=%s (attempt=%d)", request.Action, attempt+1)
		if _, err := stdin.Write(payload); err != nil {
			logger("[Helper] stdin write failed: %v, restarting helper", err)
			helperProcess = nil
			helperStdin = nil
			helperStdout = nil
			if startErr := startHelperProcessLocked(); startErr != nil {
				return nil, fmt.Errorf("写入认证模块失败（重启也失败）: %w", err)
			}
			continue
		}
		if _, err := stdin.Write([]byte("\n")); err != nil {
			logger("[Helper] stdin newline write failed: %v, restarting helper", err)
			helperProcess = nil
			helperStdin = nil
			helperStdout = nil
			if startErr := startHelperProcessLocked(); startErr != nil {
				return nil, fmt.Errorf("写入认证模块失败（重启也失败）: %w", err)
			}
			continue
		}

		line, err := readHelperLine(stdout)
		if err != nil {
			logger("[Helper] stdout read failed: %v, restarting helper", err)
			// 读超时那一支子进程还活着、只是卡在管道上：必须先 kill 再丢弃，
			// 否则旧进程带着阻塞中的读 goroutine 一直留着，重启只是又叠一个
			if helperProcess != nil && helperProcess.Process != nil {
				helperProcess.Process.Kill()
			}
			helperProcess = nil
			helperStdin = nil
			helperStdout = nil
			if startErr := startHelperProcessLocked(); startErr != nil {
				return nil, fmt.Errorf("读取认证模块响应失败（重启也失败）: %w", err)
			}
			continue
		}
		logger("[Helper] <== response received")

		var response AuthHelperResponse
		if err := json.Unmarshal([]byte(line), &response); err != nil {
			logger("[Helper] json unmarshal failed: %v, line=%q", err, line)
			return nil, fmt.Errorf("认证模块响应解析失败: %w", err)
		}
		logger("[Helper]     success=%v, has_auth_result=%v",
			response.Success, response.AuthResult != nil)
		if response.MachineCode != "" {
			currentMachineID = response.MachineCode
		}
		if !response.Success {
			return &response, fmt.Errorf("%s", response.Message)
		}
		return &response, nil
	}

	return nil, fmt.Errorf("认证模块通信失败（已重试）")
}

func killHelperProcess() {
	helperMu.Lock()
	defer helperMu.Unlock()

	if helperProcess != nil && helperProcess.Process != nil {
		helperProcess.Process.Kill()
		helperProcess = nil
		helperStdin = nil
		helperStdout = nil
	}
}

func handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "方法不允许", http.StatusMethodNotAllowed)
		return
	}

	resp, err := callAuthHelper(AuthHelperRequest{
		Action:   "status",
		AppID:    "zen_desktop",
		Platform: "desktop",
	})
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	if resp != nil && resp.AuthResult != nil {
		resp.AuthResult.ErrorCode = core.MapErrorCode(resp.AuthResult.ErrorCode)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// 构建期注入值：只有使用完整配套材料构建时才会有内容，源码里恒为空串。
// 空串 = 构建时配套材料不完整，startHelperProcessLocked 会拒绝
// 启动（fail-fast，把流程遗漏暴露在启动期而非用户端静默失败）。
var helperSignPubKeyHex = ""

// getHelperPublicKeyHex 返回上述构建期注入值，供本地校验随包组件返回结果的形态。
func getHelperPublicKeyHex() string {
	return helperSignPubKeyHex
}

// generateHandshakeSharedKey 生成本会话的握手密钥（32 字节，hex 注入 helper）。
// 每次启动重新生成：密钥只对本轮 helper 进程有效，不落盘、不来自源码常量。
func generateHandshakeSharedKey() []byte {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		// crypto/rand 失败是致命错误，直接退出
		log.Fatalf("生成握手密钥失败: %v", err)
	}
	return key
}

// handshakeSharedKeyHex 当前会话握手密钥的 hex 编码（全局状态）。
// 启动 helper 时分配一次，helper 重启时复用同一 key（避免 Go 端持有
// 多份密钥而 helper 已重启导致握手失败）。
var handshakeSharedKeyHex string

// computeHandshakeHMAC 计算握手校验值
func computeHandshakeHMAC(nonce []byte) []byte {
	key, err := hex.DecodeString(handshakeSharedKeyHex)
	if err != nil || len(key) != 32 {
		log.Fatalf("握手密钥未初始化或格式错误: %v", err)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(nonce)
	return mac.Sum(nil)
}

// verifyHelperIntegrity 校验 helper 二进制完整性
func verifyHelperIntegrity(helperPath string) error {
	if expectedHelperSHA256 == "" {
		return nil
	}
	data, err := os.ReadFile(helperPath)
	if err != nil {
		return fmt.Errorf("访问认证模块失败: %w", err)
	}
	h := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(h[:]), expectedHelperSHA256) {
		return fmt.Errorf("认证模块完整性校验失败")
	}
	return nil
}

// 时间参考的有效窗口。
const maxAnchorLagMs = int64(86400 * 1000)

// 选择本次检查使用的时间基准（纯函数，由调用方给出以便复现）。
func authClock(trustedMs int64, localMs int64) int64 {
	if trustedMs > 0 && localMs-trustedMs <= maxAnchorLagMs {
		return trustedMs
	}
	return localMs
}

// verifyAttestation 执行会话状态检查
func verifyAttestation(attestation string, expectedNonce string, expectedAppID string, expectedPlatform string, nowMs int64) error {
	cleanAttestation := strings.TrimSpace(attestation)
	if cleanAttestation == "" {
		return errors.New("缺少证明")
	}

	decoded, err := base64.StdEncoding.DecodeString(cleanAttestation)
	if err != nil {
		return errors.New("证明 Base64 解码失败")
	}

	if len(decoded) < 4+64 {
		return errors.New("证明格式无效")
	}

	payloadLen := int(decoded[0])<<24 | int(decoded[1])<<16 | int(decoded[2])<<8 | int(decoded[3])

	if len(decoded) < 4+payloadLen+64 {
		return errors.New("证明格式无效")
	}

	payloadBytes := decoded[4 : 4+payloadLen]
	signatureBytes := decoded[4+payloadLen : 4+payloadLen+64]

	pubKeyBytes, err := hex.DecodeString(getHelperPublicKeyHex())
	if err != nil || len(pubKeyBytes) != ed25519.PublicKeySize {
		return errors.New("内置公钥无效")
	}

	if !ed25519.Verify(pubKeyBytes, payloadBytes, signatureBytes) {
		return errors.New("签名校验失败，可能被伪造")
	}

	var payload struct {
		Ver             uint8  `json:"ver"`
		KeyID           uint8  `json:"key_id"`
		Nonce           string `json:"nonce"`
		AppID           string `json:"app_id"`
		Platform        string `json:"platform"`
		IssuedAtMs      int64  `json:"issued_at_ms"`
		TTLMs           int64  `json:"ttl_ms"`
		DevicePublicKey string `json:"device_public_key"`
		MigrationDigest string `json:"migration_digest"`
		ProductFamily   string `json:"product_family"`
		DeviceSignature string `json:"device_signature"`
		Auth            struct {
			ExpireTs int64 `json:"expire_ts"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return errors.New("证明载荷解析失败")
	}

	if payload.Ver != 2 || payload.KeyID != 1 {
		return errors.New("授权证明版本不受支持")
	}
	if payload.DevicePublicKey == "" || payload.DeviceSignature == "" || payload.ProductFamily != "desktop" {
		return errors.New("授权证明缺少设备身份")
	}
	if payload.Nonce != expectedNonce {
		return errors.New("请求 Nonce 不匹配")
	}

	if payload.AppID != expectedAppID || payload.Platform != expectedPlatform {
		return errors.New("授权证明应用标识不匹配")
	}

	if payload.TTLMs <= 0 || payload.TTLMs > 75_000 || payload.IssuedAtMs <= 0 {
		return errors.New("授权证明时间信息异常")
	}

	nowMs = authClock(nowMs, time.Now().UnixMilli())
	if nowMs+30_000 < payload.IssuedAtMs {
		return errors.New("授权证明时间信息异常")
	}
	if nowMs > payload.IssuedAtMs+payload.TTLMs {
		return errors.New("授权证明已过期，请重新验证")
	}

	// 检查票面绝对到期时间。
	if payload.Auth.ExpireTs != 0 && nowMs/1000 > payload.Auth.ExpireTs {
		return errors.New("授权证明已过期，请重新验证")
	}

	return nil
}

// 本宿主使用的会话标识。
const (
	sessionAppID    = "zen_desktop"
	sessionPlatform = "desktop"
)

// sessionIssueLimitPerMinute 是发号速率上限。合法节奏是每 10 秒一次周期性授权检查
// （zen.html 的 __zen_check_timer）加 worker 按需取会话，30 次/分留了 5 倍余量。
const sessionIssueLimitPerMinute = 30

var (
	sessionIssueMu  sync.Mutex
	sessionIssueWin int64
	sessionIssueCnt int
)

// takeSessionIssueSlot 判断本次签发是否落在速率上限内（固定分钟窗口计数）。
func takeSessionIssueSlot() bool {
	minute := time.Now().Unix() / 60
	sessionIssueMu.Lock()
	defer sessionIssueMu.Unlock()
	if minute != sessionIssueWin {
		sessionIssueWin = minute
		sessionIssueCnt = 0
	}
	sessionIssueCnt++
	return sessionIssueCnt <= sessionIssueLimitPerMinute
}

// generateSessionNonce 生成本次会话的随机标识。
func generateSessionNonce() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func handleAuthSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "方法不允许", http.StatusMethodNotAllowed)
		return
	}

	// 读取并丢弃请求体，使超大请求体仍受大小约束。
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	_, _ = io.Copy(io.Discard, r.Body)
	_ = r.Body.Close()

	if !takeSessionIssueSlot() {
		logger("[AuthSession] 发号超出速率上限（%d 次/分），拒绝", sessionIssueLimitPerMinute)
		http.Error(w, "请求过于频繁", http.StatusTooManyRequests)
		return
	}

	sessionNonce, err := generateSessionNonce()
	if err != nil {
		logger("[AuthSession] 生成 nonce 失败: %v", err)
		http.Error(w, "生成 nonce 失败", http.StatusServiceUnavailable)
		return
	}

	logger("[AuthSession] 开始处理: app_id=%s, platform=%s", sessionAppID, sessionPlatform)
	resp, err := callAuthHelper(AuthHelperRequest{
		Action:   "session",
		Nonce:    sessionNonce,
		AppID:    sessionAppID,
		Platform: sessionPlatform,
	})
	if err != nil {
		logger("[AuthSession] callAuthHelper 失败: %v", err)
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}

	if resp.Success {
		logger("[AuthSession] Helper 返回成功，开始验证 attestation...")
		if err := verifyAttestation(resp.Attestation, sessionNonce, sessionAppID, sessionPlatform, resp.NetworkTimeMs); err != nil {
			logger("[AuthSession] 签名校验失败: %v", err)
			logger("安全拦截: Auth Helper 签名校验失败 (%v)", err)
			http.Error(w, "安全校验失败", http.StatusForbidden)
			return
		}
		logger("[AuthSession] 签名校验通过!")
	}

	// session 端点不需要返回 license_key（仅用于初始授权检查）
	resp.LicenseKey = ""
	// 页面必须拿这三枚去喂 wasm，而不是自己造（见 AuthHelperResponse 注释）
	resp.Nonce = sessionNonce
	resp.AppID = sessionAppID
	resp.Platform = sessionPlatform
	if resp.AuthResult != nil {
		resp.AuthResult.ErrorCode = core.MapErrorCode(resp.AuthResult.ErrorCode)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func saveLicenseViaHelper(licenseKey string) (*AuthHelperResponse, error) {
	return callAuthHelper(AuthHelperRequest{
		Action:     "save_license",
		LicenseKey: licenseKey,
	})
}

func handleAuthLicense(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "方法不允许", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		LicenseKey string `json:"license_key"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "请求格式无效", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.LicenseKey) == "" {
		http.Error(w, "授权码不能为空", http.StatusBadRequest)
		return
	}

	resp, err := saveLicenseViaHelper(strings.TrimSpace(req.LicenseKey))
	// helper 返回了 response（即使 success=false，如授权码无效），
	// 应返回 200 + JSON 让前端读取 auth_result 和 message；
	// 只有 resp==nil（helper 通信失败）才返回 503。
	if err != nil && resp == nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if resp != nil {
		resp.LicenseKey = ""
		if resp.AuthResult != nil {
			resp.AuthResult.ErrorCode = core.MapErrorCode(resp.AuthResult.ErrorCode)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func getMachineCodeFromHelper() string {
	resp, err := callAuthHelper(AuthHelperRequest{
		Action:   "status",
		AppID:    "zen_desktop",
		Platform: "desktop",
	})
	if err != nil {
		logger("getMachineCodeFromHelper 失败: %v", err)
		return currentMachineID
	}
	if resp != nil && resp.MachineCode != "" {
		return resp.MachineCode
	}
	logger("getMachineCodeFromHelper 返回空机器码")
	return currentMachineID
}

//go:embed zen.html ZenLocalService.js StockData.js zen_analysis_worker.js ZenChartDraw.js ZenHQChartCompat.js ZenStockSearch.js zen_error_codes.js price_tolerance.js zen_version.js
//go:embed jscommon
//go:embed pkg
//go:embed license_agreement.html license_agreement.js
//go:embed VERSION
var embeddedFiles embed.FS

// openBrowser 打开浏览器 URL
func openBrowser(url string) error {
	return openBrowserMode(url, false)
}

// openBrowserMaximized 打开浏览器 URL 并请求最大化窗口。
// Windows 用 start /max（对应 DLL 的 SW_MAXIMIZE）；macOS/Linux 的 open/xdg-open
// 没有窗口状态参数，macOS 侧的最大化由 raiseLicenseWindowUntil 的监控循环兜底。
func openBrowserMaximized(url string) error {
	return openBrowserMode(url, true)
}

func openBrowserMode(url string, maximize bool) error {
	switch runtime.GOOS {
	case "darwin":
		cmd := exec.Command("open", url)
		err := cmd.Start()
		if err != nil {
			logger("无法自动打开浏览器，请手动在浏览器中访问: %s", url)
			return err
		}
		if cmd.Process != nil {
			browserPID = cmd.Process.Pid
			logger("已保存浏览器 PID: %d", browserPID)
		}
		// 浏览器已打开：若本程序由终端模拟器启动，把终端窗口藏起来
		hideHostTerminalWindow()
		return nil
	case "windows":
		// Windows: 使用默认浏览器打开 URL
		// cmd /c start 的第一个引号参数会被解析为窗口标题（可空），
		// URL 中含有 ? 和 = 时必须用引号包裹，否则 cmd 会把 query
		// string 拆成额外参数，导致浏览器打开的 URL 不完整。
		// maximize=true 时追加 /max，模拟 DLL 的 ShellExecuteW(SW_MAXIMIZE)。
		args := []string{"/c", "start"}
		if maximize {
			args = append(args, "/max")
		}
		args = append(args, "", url)
		cmd := exec.Command("cmd", args...)
		hideWindowSysProcAttr(cmd)
		err := cmd.Start()
		if err != nil {
			logger("无法自动打开浏览器，请手动在浏览器中访问: %s", url)
			return err
		}
		if cmd.Process != nil {
			browserPID = cmd.Process.Pid
			logger("已保存浏览器 PID: %d", browserPID)
		}
		return nil
	case "linux":
		// xdg-open 等启动器没有最大化参数，忽略 maximize
		browsers := []string{"xdg-open", "google-chrome", "firefox", "mozilla"}
		var cmd *exec.Cmd
		var err error
		for _, browser := range browsers {
			cmd = exec.Command(browser, url)
			if err = cmd.Start(); err == nil {
				break
			}
		}
		if err != nil {
			cmd = exec.Command("xdg-open", url)
			err = cmd.Start()
		}
		if err != nil {
			logger("无法自动打开浏览器，请手动在浏览器中访问: %s", url)
			return err
		}
		if cmd != nil && cmd.Process != nil {
			browserPID = cmd.Process.Pid
			logger("已保存浏览器 PID: %d", browserPID)
		}
		return nil
	default:
		logger("Auto-open browser not supported on %s, please open manually", runtime.GOOS)
		return nil
	}
}

const (
	defaultPort = 8888
	defaultFile = "zen.html"
)

// 浏览器窗口标题（zen.html 的 <title>）与协议页标题，用于定位要前置的窗口。
// mainWindowExclude：回测版标题以本程序标题开头，不排除会前置到别人的窗口上。
const (
	mainWindowTitle    = "禅中看缠"
	mainWindowExclude  = "回测"
	licenseWindowTitle = "请阅读全文同意后方能使用"
)

// raiseBrowserWindow 把标题含 title（且不含 exclude）的浏览器窗口带到前台一次。
// 前置失败只可能是环境受限（macOS 需在系统设置里授权本程序控制系统辅助功能；
// Windows 前台切换本身受系统限制），属可选便利，只记日志不影响主流程。
func raiseBrowserWindow(title, exclude string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		notContains := ""
		if exclude != "" {
			notContains = fmt.Sprintf(" and name of w does not contain %q", exclude)
		}
		script := fmt.Sprintf("tell application \"System Events\"\n"+
			"repeat with p in (every process whose background only is false)\n"+
			"repeat with w in windows of p\n"+
			"try\n"+
			"if name of w contains %q%s then\n"+
			"set frontmost of p to true\n"+
			"perform action \"AXRaise\" of w\n"+
			"return\n"+
			"end if\n"+
			"end try\n"+
			"end repeat\n"+
			"end repeat\n"+
			"end tell", title, notContains)
		cmd = exec.CommandContext(ctx, "osascript", "-e", script)
	case "windows":
		// AppActivate 按标题精确→前缀→包含顺序匹配，没有"排除"的余地
		cmd = exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command",
			fmt.Sprintf("(New-Object -ComObject WScript.Shell).AppActivate(%q) | Out-Null", title))
		hideWindowSysProcAttr(cmd)
	default:
		return
	}
	if err := cmd.Run(); err != nil {
		logger("前置浏览器窗口失败: %v", err)
	}
}

// raiseMainWindow 主界面加载完成后前置一次。用 sync.Once 保证只一次：
// 用户之后主动把页面切到其它窗口后面，就不再抢回焦点。
var raiseMainWindowOnce sync.Once

func raiseMainWindow() {
	raiseMainWindowOnce.Do(func() {
		go raiseBrowserWindow(mainWindowTitle, mainWindowExclude)
	})
}

// raiseLicenseWindowUntil 协议页必须被读完并做出决策，因此在用户同意/取消/关闭页面
// （done 被关闭或进程已退出）之前立即并每隔 500ms 把它最大化且带回前台。
// 对齐通达信 DLL 的做法：窗口出现后持续置顶、最大化、抢前台。
func raiseLicenseWindowUntil(done <-chan struct{}) {
	maximizeAndRaiseBrowserWindow(licenseWindowTitle, "")
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			maximizeAndRaiseBrowserWindow(licenseWindowTitle, "")
		}
	}
}

var restartChan = make(chan bool, 1)
var stopChan = make(chan bool, 1)
var currentMachineID string
var _internalFlag string
var expectedHelperSHA256 string

var licenseDecisionChan = make(chan int, 1)
var browserPID = 0                                  // Go 打开的浏览器进程 PID
var licenseAliveDisconnect = make(chan struct{}, 1) // license 页面 SSE 连接断开信号
var mainAliveConns atomic.Int32                     // 当前 /alive 连接数（多标签判活）
var mainAliveOpens atomic.Uint64                    // 累计建立的 /alive 连接数（重连窗口判"是否出现过新连接"）
var mainByeCh = make(chan struct{}, 1)              // 主页面卸载时的显式告别（/api/bye）
var serverToken string                              // 本地服务 API 鉴权 Token
// HTML 入口（/ 与 /license）响应种下的 cookie 名。名字必须带端口号——
// 浏览器 cookie 不按端口隔离（RFC 6265），desktop/replay 或多实例并存时
// 同名 cookie 会互相覆盖，导致另一端 /api 全部 403。启动时赋值。
var apiCookieName = "zen_token"
var currentServerPort int // 当前服务运行端口
var zenLogFile *os.File   // 前端调试日志文件
var zenLogMu sync.Mutex   // 日志写入锁

// logger 统一日志函数：仅 Debug 模式（_internalFlag=="1"）输出，Release 直接 return
func logger(format string, v ...interface{}) {
	if _internalFlag == "1" {
		log.Printf(format, v...)
	}
}

func init() {
	log.SetPrefix("[zen_desktop] ")
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		h := md5.Sum(fmt.Appendf(nil, "%d%d", time.Now().UnixNano(), os.Getpid()))
		serverToken = hex.EncodeToString(h[:])
	} else {
		serverToken = hex.EncodeToString(tokenBytes)
	}
}

// zenLogHandler 接收前端发来的调试日志，写入文件（仅 debug 版本）
func zenLogHandler(w http.ResponseWriter, r *http.Request) {
	if _internalFlag != "1" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	zenLogMu.Lock()
	defer zenLogMu.Unlock()
	if zenLogFile == nil {
		exePath, _ := os.Executable()
		exeDir := filepath.Dir(exePath)
		logPath := filepath.Join(exeDir, "zen_desktop.log")
		zenLogFile, err = os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
		if err != nil {
			log.Printf("[zenLog] 无法创建日志文件 %s: %v", logPath, err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		zenLogFile.WriteString(fmt.Sprintf("=== zen_desktop debug log: %s ===\n", time.Now().Format("2006-01-02 15:04:05")))
		zenLogFile.Sync()
		log.Printf("[zenLog] 日志文件已创建: %s", logPath)
	}
	zenLogFile.WriteString(string(body) + "\n")
	zenLogFile.Sync()
	w.WriteHeader(http.StatusNoContent)
}

func corsHandler(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 反射请求的 Origin：服务只监听 loopback，浏览器可能因 hosts / 代理
		// 把 127.0.0.1 改写成 localhost（或反之），硬写一个值会触发 WebKit
		// 的 "TypeError: Load failed"。反射回请求的 Origin 是最稳的本地 CORS 写法。
		// 同源请求不发送 Origin 头时（大多数情况），反射自然不写任何 CORS 头，
		// 同源也不需要 CORS 头。
		if origin := r.Header.Get("Origin"); origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Zen-Token")
		if r.Method == "OPTIONS" {
			return
		}

		reqToken := r.Header.Get("X-Zen-Token")
		if reqToken == "" {
			reqToken = r.URL.Query().Get("token")
		}
		if reqToken == "" {
			// 浏览器导航不带 ?token= 时回退到 HTML 入口种下的 cookie（见 seedTokenCookie）
			if c, err := r.Cookie(apiCookieName); err == nil {
				reqToken = c.Value
			}
		}
		if reqToken != serverToken {
			http.Error(w, "禁止访问", http.StatusForbidden)
			return
		}

		h(w, r)
	}
}

// seedTokenCookie 在 HTML 入口（/ 与 /license）响应上种下 zen_token_<port> cookie。
// 浏览器后续同源请求（EventSource / sendBeacon / fetch）会自动携带该 cookie，
// 地址栏 URL 全程不需要出现 token。HttpOnly 阻断页面 JS 读取，SameSite=Strict
// 阻断跨站请求携带。入口路由不能套 corsHandler 校验——首次导航时浏览器还没有 cookie。
func seedTokenCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     apiCookieName,
		Value:    serverToken,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Path:     "/",
	})
}

// injectTokenScript 把 serverToken 注入 HTML 顶部脚本 window.__ZEN_TOKEN。
// 前端据此在每次请求里显式带凭据（X-Zen-Token 头 + ?token= 查询），不再把
// HttpOnly cookie 当唯一凭据通道——cookie 能否被携带取决于各浏览器的同源/
// 防跟踪策略（Safari ITP、"阻止所有 Cookie"、IP 主机名下的 SameSite=Strict
// 处理都与 Chromium 不同），一旦不发就整站 403。
// 地址栏依然干净：注入只进响应体，导航 URL 本身不含 token。
// 与 zen_replay 实现保持一致。
func injectTokenScript(html []byte) []byte {
	tag := []byte(`<script>window.__ZEN_TOKEN="` + serverToken + `";</script>`)
	for _, anchor := range []string{"<head>", "<HEAD>", "<body>", "<BODY>"} {
		if i := bytes.Index(html, []byte(anchor)); i >= 0 {
			j := i + len(anchor)
			out := make([]byte, 0, len(html)+len(tag))
			out = append(out, html[:j]...)
			out = append(out, tag...)
			out = append(out, html[j:]...)
			return out
		}
	}
	return append(tag, html...)
}

// entryCORS 给 HTML 入口响应补 CORS 头，只反射回环来源的 Origin。
// 为什么需要：license_agreement.js 的 fetch 经重定向后 WebKit 会对目标响应做
// CORS 检查，缺头会把 origin 标成 tainted，导致后续同源请求连环 "Load failed"。
// 为什么只反射回环来源：入口 HTML 内含 __ZEN_TOKEN，反射范围就是谁能读到它的范围，
// 所以只放行 127.*/localhost/[::1]。
func entryCORS(w http.ResponseWriter, r *http.Request) {
	if origin := r.Header.Get("Origin"); isLoopbackOrigin(origin) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Vary", "Origin")
	}
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Zen-Token")
	// 入口 HTML 现在带一次性 token，绝不能让浏览器复用旧副本：
	// 服务重启后 token 会变，缓存的 HTML 会让整站 403。
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
}

// isLoopbackHost 判断请求的 Host 头是否指向回环地址（可带端口，可带 IPv6 中括号）。
// 与 isLoopbackOrigin 的判据保持一致：localhost / ::1 / 127.0.0.0/8。
func isLoopbackHost(rawHost string) bool {
	h := strings.ToLower(rawHost)
	if colon := strings.LastIndex(h, ":"); colon > strings.LastIndex(h, "]") {
		h = h[:colon] // 去掉端口（IPv6 字面量以 ] 结尾，不会被误切）
	}
	h = strings.Trim(h, "[]")
	return isLoopbackName(h)
}

// isLoopbackName 只认 localhost 与回环 IP 字面量。
// 不能按 "127." 前缀判断：以它开头的普通域名一样能匹配上。
func isLoopbackName(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// loopbackHostGuard 在最外层拒绝 Host 头非回环的请求。
// 只监听 127.0.0.1 不构成同源边界：浏览器判同源只看 Host 头，不核对本机。
// 所以 Host 必须逐段确认为回环地址，非回环一律 403，不区分路由。
func loopbackHostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			logger("安全拦截: Host %q 非本机回环地址，已拒绝", r.Host)
			http.Error(w, "禁止访问", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isLoopbackOrigin 判断 Origin 是否来自本机回环地址（空串 / "null" / 非回环主机为 false）
func isLoopbackOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return isLoopbackName(host)
}

func restartHandler(w http.ResponseWriter, r *http.Request) {
	logger("接收到 API 热重启请求...")
	select {
	case restartChan <- true:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, `{"status": "ok", "message": "Server is restarting..."}`)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintln(w, `{"status": "error", "message": "Server is already in the process of restarting or stopping."}`)
	}
}

func stopHandler(w http.ResponseWriter, r *http.Request) {
	logger("接收到 API 关闭请求...")
	select {
	case stopChan <- true:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, `{"status": "ok", "message": "Server is shutting down..."}`)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintln(w, `{"status": "error", "message": "Server is already in the process of stopping or shutting down."}`)
	}
}

// handleLicenseDecision 处理 license 弹窗的用户决策（同意/取消）
func licenseDecisionFailureKind(resp *AuthHelperResponse) string {
	if resp != nil {
		return "helper_rejected"
	}
	return "helper_unavailable"
}

func handleLicenseDecision(w http.ResponseWriter, r *http.Request) {
	logger("[LicenseDecision] 请求到来: path=%s, query=%s", r.URL.Path, r.URL.Query())
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "方法不允许", http.StatusMethodNotAllowed)
		return
	}

	acceptStr := r.URL.Query().Get("accept")
	logger("[LicenseDecision] accept=%s", acceptStr)
	if acceptStr == "1" {
		// 先落盘再跳转，保存失败时不进入主界面。
		logger("[LicenseDecision] 调用 helper accept_license...")
		resp, err := callAuthHelper(AuthHelperRequest{
			Action: "accept_license",
		})
		if err != nil || resp == nil || !resp.Success {
			logger("[LicenseDecision] accept_license 失败: err=%v resp=%+v", err, resp)
			w.Header().Set("X-Zen-License-Failure", licenseDecisionFailureKind(resp))
			http.Error(w, "协议状态保存失败，请重试", http.StatusInternalServerError)
			return
		}
		logger("[LicenseDecision] accept_license 成功: %+v", resp)
		licenseAcceptedCache.Store(true)
		licenseRenewMode.Store(false)
		select {
		case licenseDecisionChan <- 1:
			logger("[LicenseDecision] 已发送 licenseDecisionChan=1")
		default:
		}
		// 重定向到主页面，让同一个浏览器窗口跳转而非关闭再开新窗口
		// （不带 token：cookie 已在 /license 入口种下，地址栏不出现 token）
		http.Redirect(w, r, "/", 302)
		return
	}

	// 用户取消 - 直接退出，不显示任何页面
	select {
	case licenseDecisionChan <- 0:
		logger("[LicenseDecision] 已发送 licenseDecisionChan=0")
	default:
	}
	// 返回空白页面，不显示任何内容
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(`<!DOCTYPE html><html><head></head><body></body></html>`))
	// 注意：cleanupAndExit 由主循环 licenseDecisionChan 分支统一处理，不要重复调用
}

// licenseAcceptedCache 缓存 check_license 的肯定结果：接受状态在进程生命周期内
// 单向递增（无撤销路径），一旦 accepted 直接复用，避免根路由每次请求都走 helper IPC。
var licenseAcceptedCache atomic.Bool

// licenseRenewMode 记录 check_license 返回 renewal_required（曾同意但协议正文已变更）：
// 协议页服务时注入 window.__ZEN_EULA_RENEW=1，由 license_agreement.js 显示变更横幅。
var licenseRenewMode atomic.Bool

// serveLicensePage 输出内嵌协议页；变更重同意模式下注入横幅标记脚本
func serveLicensePage(w http.ResponseWriter) {
	file, err := embeddedFiles.ReadFile("license_agreement.html")
	if err != nil {
		http.Error(w, "服务器内部错误", http.StatusInternalServerError)
		logger("[License] Failed to read license_agreement.html: %v", err)
		return
	}
	body := injectTokenScript(file)
	if licenseRenewMode.Load() {
		body = []byte(strings.Replace(
			string(body), "<body>", "<body><script>window.__ZEN_EULA_RENEW=1;</script>", 1))
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(body)
}

func checkLicenseAccepted() bool {
	if licenseAcceptedCache.Load() {
		return true
	}
	logger("[CheckLicense] 调用 helper check_license...")
	resp, err := callAuthHelper(AuthHelperRequest{
		Action: "check_license",
	})
	if err != nil {
		logger("检查许可证接受状态失败: %v", err)
		logger("[CheckLicense] 失败: %v", err)
		return false
	}
	logger("[CheckLicense] resp.Success=%v, resp.Message=%s", resp.Success, resp.Message)
	accepted := resp.Success && resp.Message == "accepted"
	licenseRenewMode.Store(resp.Success && resp.Message == "renewal_required")
	logger("[CheckLicense] 结果: %v", accepted)
	if accepted {
		licenseAcceptedCache.Store(true)
	}
	return accepted
}

// checkIAgreeFile 检查 exe 同目录下是否存在 I_agree 开头的文件（不区分大小写，任意扩展名）
func checkIAgreeFile() bool {
	exePath, err := os.Executable()
	if err != nil {
		return false
	}
	exeDir := filepath.Dir(exePath)
	entries, err := os.ReadDir(exeDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if len(name) >= 7 && strings.EqualFold(name[:7], "i_agree") {
			return true
		}
	}
	return false
}

// acceptLicenseViaIAgreeFile 检测到 I_agree 文件后代为执行用户同意协议的完整流程
func acceptLicenseViaIAgreeFile() bool {
	logger("检测到 I_agree 文件，视同用户已同意许可证协议")
	resp, err := callAuthHelper(AuthHelperRequest{
		Action: "accept_license",
	})
	if err != nil {
		logger("I_agree 文件: accept_license 失败: %v", err)
		return false
	}
	logger("[IAgree] accept_license 结果: %+v", resp)
	licenseRenewMode.Store(false)
	return true
}

func isPortAvailable(port int) bool {
	address := fmt.Sprintf("127.0.0.1:%d", port)
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return false
	}
	listener.Close()
	return true
}

// legacyInstanceUrlCachePath 旧版本写下的实例 URL（含 token）缓存路径：
// ~/Library/Caches/zen_desktop/<port>.url。新版本只读不写，读到后即清理。
func legacyInstanceUrlCachePath(port int) string {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(cacheDir, "zen_desktop", fmt.Sprintf("%d.url", port))
}

// fetchInstanceToken 从占用端口的旧实例取会话 token：请求 HTML 入口，
// 解析服务端注入的 window.__ZEN_TOKEN（与浏览器拿到的是同一枚）。
// 老版本若入口没有注入，再回退读遗留 .zen_url / 缓存（仅升级兼容，不产生新文件）。
func fetchInstanceToken(port int) string {
	client := &http.Client{Timeout: 2 * time.Second}
	if resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/", port)); err == nil {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if err == nil {
			const marker = `window.__ZEN_TOKEN="`
			s := string(body)
			if i := strings.Index(s, marker); i >= 0 {
				rest := s[i+len(marker):]
				if j := strings.IndexByte(rest, '"'); j == 64 {
					return rest[:j]
				}
			}
		}
	}
	return readLegacyInstanceToken(port)
}

// readLegacyInstanceToken 读取旧版本留下的、带 token 的实例 URL（升级兼容）。
func readLegacyInstanceToken(port int) string {
	if exePath, err := os.Executable(); err == nil {
		if d, err := os.ReadFile(filepath.Join(filepath.Dir(exePath), ".zen_url")); err == nil {
			if u, err := url.Parse(strings.TrimSpace(string(d))); err == nil && u.Port() == fmt.Sprintf("%d", port) {
				if token := u.Query().Get("token"); token != "" {
					return token
				}
			}
		}
	}
	if p := legacyInstanceUrlCachePath(port); p != "" {
		if d, err := os.ReadFile(p); err == nil {
			if u, err := url.Parse(strings.TrimSpace(string(d))); err == nil {
				return u.Query().Get("token")
			}
		}
	}
	return ""
}

// removeLegacyInstanceFiles 删除旧版本留下的带 token 文件（新版本不再写这类文件）。
func removeLegacyInstanceFiles(port int) {
	if exePath, err := os.Executable(); err == nil {
		os.Remove(filepath.Join(filepath.Dir(exePath), ".zen_url"))
	}
	if p := legacyInstanceUrlCachePath(port); p != "" {
		os.Remove(p)
	}
}

// removeInstancePortFile 删除本实例的端口文件与旧版本遗留的带 token 文件。
func removeInstancePortFile() {
	if exePath, err := os.Executable(); err == nil {
		os.Remove(filepath.Join(filepath.Dir(exePath), ".zen_port"))
	}
	removeLegacyInstanceFiles(currentServerPort)
}

// tryStopStaleInstance 尝试让占用端口的旧 zen_desktop 实例优雅退出。
// token 从旧实例的 HTML 入口现取，不再依赖磁盘文件；
// 只有 zen_desktop 会实现该端点，无关程序占用时请求失败/404，原样返回 false。
func tryStopStaleInstance(port int) bool {
	token := fetchInstanceToken(port)
	if token == "" {
		return false
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Post(fmt.Sprintf("http://127.0.0.1:%d/api/stop?token=%s", port, url.QueryEscape(token)), "application/json", nil)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false
	}
	return resp.StatusCode == http.StatusOK && strings.Contains(string(body), `"ok"`)
}

// waitPortAvailable 轮询等待端口释放（旧实例优雅停机需要一点时间）
func waitPortAvailable(port int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if isPortAvailable(port) {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

// takeoverPort 端口被占时先尝试接管（停掉旧 zen_desktop 实例），失败返回 false
func takeoverPort(port int) bool {
	if !tryStopStaleInstance(port) {
		return false
	}
	if !waitPortAvailable(port, 5*time.Second) {
		return false
	}
	logger("端口 %d 上的旧实例已停止，新实例接管该端口", port)
	return true
}

func findAvailablePort(specifiedPort int) int {
	if specifiedPort > 0 && specifiedPort < 65536 {
		if isPortAvailable(specifiedPort) {
			logger("使用指定的端口: %d", specifiedPort)
			return specifiedPort
		}
		logger("指定的端口 %d 已被占用，尝试停止旧实例...", specifiedPort)
		if takeoverPort(specifiedPort) {
			return specifiedPort
		}
		logger("指定的端口 %d 无法接管，回退到默认端口...", specifiedPort)
	}

	if isPortAvailable(defaultPort) {
		logger("使用默认端口: %d", defaultPort)
		return defaultPort
	}
	logger("默认端口 %d 被占用，尝试停止旧实例...", defaultPort)
	if takeoverPort(defaultPort) {
		return defaultPort
	}
	logger("默认端口 %d 也被占用（非本程序），开始查找可用端口...", defaultPort)

	port := defaultPort + 1
	for port < 65536 {
		if isPortAvailable(port) {
			logger("找到并使用可用端口: %d", port)
			return port
		}
		port++
	}

	log.Fatal("未能找到任何可用的TCP端口 (8888-65535)。")
	return -1
}

// 旧版本自选股文件名为非点号 zen_watchlist.json。文件内容格式未变，检测到旧名就原地
// 改名成点文件并补 Windows 隐藏属性，历史自选股不丢；点文件已存在时不覆盖也不删除旧文件。
func migrateWatchListName(dir string) {
	oldPath := filepath.Join(dir, "zen_watchlist.json")
	if _, err := os.Stat(oldPath); err != nil {
		return
	}
	newPath := filepath.Join(dir, ".zen_watchlist.json")
	if _, err := os.Stat(newPath); err == nil {
		return
	}
	if os.Rename(oldPath, newPath) == nil {
		setHiddenWindows(newPath)
	}
}

func getWatchListPath() string {
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exePath)
		migrateWatchListName(exeDir)
		path := filepath.Join(exeDir, ".zen_watchlist.json")
		if _, err := os.Stat(path); err == nil {
			return path
		}
		testFile := filepath.Join(exeDir, ".zen_write_test")
		if err := os.WriteFile(testFile, []byte("test"), 0600); err == nil {
			os.Remove(testFile)
			return path
		}
	}

	cwd, _ := os.Getwd()
	migrateWatchListName(cwd)
	return filepath.Join(cwd, ".zen_watchlist.json")
}

func getSettingsPath() string {
	if exePath, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exePath)
		path := filepath.Join(exeDir, ".zen_settings.json")
		testFile := filepath.Join(exeDir, ".zen_write_test")
		if err := os.WriteFile(testFile, []byte("test"), 0600); err == nil {
			os.Remove(testFile)
			return path
		}
	}

	cwd, _ := os.Getwd()
	return filepath.Join(cwd, ".zen_settings.json")
}

func serveStaticFile(w http.ResponseWriter, r *http.Request) {
	// 页面用 /assets/<每次加载的代号>/... 创建 Worker，Worker 内的相对
	// import/fetch 会继承这个前缀。剥掉前缀后按嵌入文件服务，就能让每次
	// 加载都拿到新的 wasm/glue，而不是浏览器缓存里上一版。
	if rest, ok := strings.CutPrefix(r.URL.Path, "/assets/"); ok {
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			r = r.Clone(r.Context())
			r.URL.Path = rest[i:]
			r.URL.RawPath = ""
		}
	}

	// 嵌入资源一律不缓存，避免加载到旧版本资源。
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")

	path := r.URL.Path

	// WASM 文件从 embedded pkg 读取
	if strings.HasSuffix(path, ".wasm") {
		data, err := embeddedFiles.ReadFile("pkg/" + filepath.Base(path))
		if err != nil {
			logger("[ERROR] Failed to read embedded wasm: %v", err)
			http.NotFound(w, r)
			return
		}
		data, err = resolveWasmAsset(data)
		if err != nil {
			logger("[ERROR] wasm asset rejected: %v", err)
			http.Error(w, "资产不可用", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/wasm")
		w.Write(data)
		return
	}

	// WASM JS 绑定文件从 embedded pkg 读取
	if strings.HasSuffix(path, ".js") && strings.Contains(path, "tdx_zen") {
		data, err := embeddedFiles.ReadFile("pkg/" + filepath.Base(path))
		if err != nil {
			logger("[ERROR] Failed to read embedded js: %v", err)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/javascript")
		w.Write(data)
		return
	}

	// 协议页脚本随版本走：缓存旧副本会让升级后的用户继续跑旧同意逻辑，
	// 看起来像"同意了下次启动还弹"。
	if path == "/license_agreement.js" {
		data, err := embeddedFiles.ReadFile("license_agreement.js")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Write(data)
		return
	}

	http.FileServer(http.FS(embeddedFiles)).ServeHTTP(w, r)
}

func main() {
	specifiedPort := flag.Int("port", 0, "Set server port. Overrides default behavior if available.")
	autoOpenBrowser := flag.Bool("open", true, "Auto-open browser. Use -open=false to disable.")

	flag.Parse()

	// 正常返回路径（页面关闭 / API stop）不经 cleanupAndExit，这里兜住关终端窗口
	defer closeHostTerminalWindow()

	// 1. 设置工作目录
	exePath, err := os.Executable()
	if err != nil {
		log.Fatalf("Failed to get executable path: %v", err)
	}
	workDir := filepath.Dir(exePath)
	os.Chdir(workDir)

	port := findAvailablePort(*specifiedPort)
	currentServerPort = port
	// /api/stop 走 main 正常返回，不经过 cleanupAndExit，这里兜住所有正常退出路径
	defer removeInstancePortFile()
	// cookie 名按端口区分，避免与 replay / 其它 desktop 实例互相覆盖（见 apiCookieName 注释）
	apiCookieName = fmt.Sprintf("zen_token_%d", port)

	// 校验 helper 完整性
	if expectedHelperSHA256 == "" {
		// debug 手动编译通常没注入 SHA256，改为警告而不是拒绝启动，
		// 避免开发时每次都要算 SHA256 才能跑。release 构建走 build.sh/build.bat 注入。
		logger("⚠️ helper integrity 未配置，请检查构建产物完整性。" +
			"release 请通过 build.sh / build.bat 注入 expectedHelperSHA256。")
	} else if helperPath, err := findAuthHelperPath(); err == nil {
		if err := verifyHelperIntegrity(helperPath); err != nil {
			log.Fatalf("认证模块完整性校验失败: %v", err)
		}
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	isFirstRun := true
	// 异步获取初始机器码，避免阻塞启动流程
	go func() {
		currentMachineID = getMachineCodeFromHelper()
	}()

Loop:
	for {
		mux := http.NewServeMux()
		watchListPath := getWatchListPath()
		settingsPath := getSettingsPath()
		core.InitDataSource(settingsPath)
		core.RegisterAPIServer(mux, core.APIOptions{
			MachineCode: func() string {
				return getMachineCodeFromHelper()
			},
			WatchListPath:  watchListPath,
			DebugMode:      _internalFlag == "1",
			AuthToken:      serverToken,
			AuthCookieName: apiCookieName,
			AllowedOrigin:  fmt.Sprintf("http://127.0.0.1:%d", currentServerPort),
		})
		mux.HandleFunc("/api/restart", corsHandler(restartHandler))
		mux.HandleFunc("/api/stop", corsHandler(stopHandler))
		mux.HandleFunc("/api/auth/status", corsHandler(handleAuthStatus))
		mux.HandleFunc("/api/auth/session", corsHandler(handleAuthSession))
		mux.HandleFunc("/api/auth/license", corsHandler(handleAuthLicense))

		mux.HandleFunc("/api/bye", corsHandler(func(w http.ResponseWriter, r *http.Request) {
			// 前端 pagehide 的显式告别（关标签页 / 刷新 / 站内跳转）。
			// 只收 POST：GET 用 <img src> 就能打。收到后主循环进入 10 秒重连窗口，
			// 窗口内出现新 /alive 连接就不退；/alive 断开本身不再推断页面关闭。
			if r.Method != http.MethodPost {
				http.Error(w, "POST required", http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			select {
			case mainByeCh <- struct{}{}:
			default:
			}
		}))

		mux.HandleFunc("/license-alive", corsHandler(func(w http.ResponseWriter, r *http.Request) {
			// SSE 长连接：license 页面通过 EventSource 连接到此端点
			// 关键修复：定期发送心跳（SSE 注释行 `: heartbeat\n\n`），防止浏览器/OS/
			// 杀软因连接空闲中断 SSE 长连接导致主循环误判"用户关闭协议页"。
			// EventSource 忽略以 `:` 开头的注释行，但 TCP 数据流保持活跃。
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			logger("License SSE alive connection established")
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-r.Context().Done():
					logger("License SSE alive connection lost (license page closed)")
					select {
					case licenseAliveDisconnect <- struct{}{}:
					default:
					}
					return
				case <-ticker.C:
					// 发送心跳保持 TCP 活跃，写失败说明连接已断
					if _, err := w.Write([]byte(": heartbeat\n\n")); err != nil {
						logger("License SSE heartbeat write failed, connection lost")
						select {
						case licenseAliveDisconnect <- struct{}{}:
						default:
						}
						return
					}
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
				}
			}
		}))

		mux.HandleFunc("/alive", corsHandler(func(w http.ResponseWriter, r *http.Request) {
			// SSE 长连接：主页面通过 EventSource 连接到此端点
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			mainAliveConns.Add(1)
			mainAliveOpens.Add(1)
			defer mainAliveConns.Add(-1)
			logger("Main page SSE alive connection established")
			// 主页面已加载完（标签页标题此时才确定），前置一次让用户看到
			raiseMainWindow()
			<-r.Context().Done()
			logger("Main page SSE alive connection lost (browser closed, backgrounded or slept)")
		}))

		mux.HandleFunc("/license", func(w http.ResponseWriter, r *http.Request) {
			// HTML 入口：种 cookie + 注入 token 脚本后直接服务，不做 token 校验（首次导航没有 token）
			entryCORS(w, r)
			seedTokenCookie(w)
			serveLicensePage(w)
		})

		// License 决策路由（用于阻塞等待场景）
		mux.HandleFunc("/license-decision", corsHandler(handleLicenseDecision))
		mux.HandleFunc("/api/zenlog", corsHandler(zenLogHandler))
		mux.HandleFunc("/api/health", corsHandler(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(200)
		}))
		mux.HandleFunc("/VERSION", func(w http.ResponseWriter, r *http.Request) {
			data, err := embeddedFiles.ReadFile("VERSION")
			if err != nil {
				http.Error(w, "VERSION not embedded", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
			w.Write(data)
		})

		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" || r.URL.Path == "" {
				// license_agreement.js 的 fetch 在 302 重定向后，WebKit 会对目标响应（/ 路由）
				// 做 CORS 检查，缺头会把 origin 标成 tainted，导致同源 saveLicense 后续也以
				// "TypeError: Load failed" 失败。给 HTML 响应补上 CORS 头即可；反射范围见 entryCORS。
				entryCORS(w, r)
				// HTML 入口统一种 token cookie + 注入 __ZEN_TOKEN，后续 /api 请求显式带凭据
				seedTokenCookie(w)
				// 协议未同意（或已变更未重新同意）一律先展示协议页。
				// 同意成功后 accept 处理器已写好落盘状态并置缓存，这里必然放行；
				// 不再用 query 参数放行——那会让任何一次带参访问跳过协议门。
				if !checkLicenseAccepted() {
					serveLicensePage(w)
					return
				}
				file, err := embeddedFiles.ReadFile(defaultFile)
				if err != nil {
					http.Error(w, "服务器内部错误", http.StatusInternalServerError)
					logger("Error reading embedded zen.html: %v", err)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Write(injectTokenScript(file))
				return
			}
			serveStaticFile(w, r)
		})

		server := &http.Server{
			Addr:           fmt.Sprintf("127.0.0.1:%d", port),
			ReadTimeout:    30 * time.Second,
			WriteTimeout:   0, // 不设写超时：SSE /alive 长连接需要永久阻塞
			MaxHeaderBytes: 1 << 20,
			Handler:        loopbackHostGuard(mux),
		}

		serverReady := make(chan struct{})

		go func() {
			logger("服务器正在启动...")

			addr := fmt.Sprintf("127.0.0.1:%d", port)
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				log.Fatalf("启动服务器失败: %v", err)
				return
			}

			// 端口监听成功，立即释放信号，无需延迟
			close(serverReady)

			logger("✅ 服务器监听成功，地址: %s", addr)

			if err := server.Serve(ln); err != nil && err != http.ErrServerClosed {
				log.Fatalf("服务器运行错误: %v", err)
			}
		}()

		// 只写端口号，绝不把会话 token 落盘：外部程序拿到端口后请求 HTML 入口，
		// 从响应注入的 window.__ZEN_TOKEN 取 token（与浏览器同一枚）。
		// Release 版不输出到 stdout（仅写文件），避免终端可见日志
		if _internalFlag == "1" {
			fmt.Printf("ZEN_DESKTOP_URL=http://127.0.0.1:%d/?token=%s\n", port, serverToken)
		}
		portFilePath := filepath.Join(workDir, ".zen_port")
		// 0600：端口只对当前用户可见（WriteFile 不改已存在文件的权限，需显式 Chmod）
		os.WriteFile(portFilePath, fmt.Appendf(nil, "%d\n", port), 0600)
		os.Chmod(portFilePath, 0600)
		setHiddenWindows(portFilePath)
		// 旧版本把带 token 的 URL 写在这里，新版本不再产生并就地清理
		removeLegacyInstanceFiles(port)

		if isFirstRun && *autoOpenBrowser {
			// 等待服务器就绪信号
			select {
			case <-serverReady:
				// OK
			case <-time.After(2 * time.Second):
				logger("警告: 服务器就绪超时")
			}

			// 关键修复：首次运行 + 显示过 license 弹窗时，license 页面 fetch 成功后
			// 会用 window.location.replace 直接把自己导航到主页面（见
			// app/license_agreement.js 的 .then 路径），所以 server 这里不能再
			// openBrowser，否则会重复打开一个主页面 tab。
			licenseShown := false

			// 检查是否需要显示 license 弹窗
			if !checkLicenseAccepted() {
				// 检查 exe 同目录下是否存在 I_agree 文件，视同用户已同意
				if checkIAgreeFile() && acceptLicenseViaIAgreeFile() {
					logger("I_agree 文件检测完成，跳过协议弹窗")
				} else {
					logger("检测到用户尚未同意许可证协议，显示弹窗...")

					// 打开 license 页面（不带 token：/license 入口会种 cookie 完成后续鉴权）
					licenseUrl := fmt.Sprintf("http://127.0.0.1:%d/license", port)
					if err := openBrowserMaximized(licenseUrl); err == nil {
						logger("已打开 license 弹窗，等待用户决策...")
					}
					logger("浏览器已打开，等待 license 页面 SSE 连接...")

					// 协议页必须读完才能继续，决策前持续把它带回前台
					licenseRaiseDone := make(chan struct{})
					go raiseLicenseWindowUntil(licenseRaiseDone)

				licenseLoop:
					for {
						select {
						case decision := <-licenseDecisionChan:
							if decision == 0 {
								logger("用户取消 license，程序退出")
								killHelperProcess()
								cleanupAndExit(1)
							}
							logger("用户已同意 license，继续启动...")
							licenseShown = true
							break licenseLoop
						case <-licenseAliveDisconnect:
							// license 页面 SSE 连接断开 = 页面被关闭
							logger("检测到 license 弹窗已关闭（SSE 连接断开），程序退出")
							killHelperProcess()
							cleanupAndExit(1)
						}
					}
					close(licenseRaiseDone)
				}
			}

			// 浏览器导航 URL 不带 token："/" 入口响应会种 zen_token_<port> cookie，
			// 同源 API 请求自动携带，地址栏全程干净。程序化消费方读 .zen_port 拿端口，
			// 再请求 "/" 从注入的 window.__ZEN_TOKEN 取 token（不再有 token 文件）。
			url := fmt.Sprintf("http://127.0.0.1:%d/", port)

			logger("")
			logger("========================================")
			logger("  禅中看缠桌面版")
			logger("========================================")
			logger("本地访问: http://127.0.0.1:%d/", port)
			logger("========================================")
			logger("")

			// 只有没显示过 license 弹窗时才需要 server 端主动 openBrowser
			// (例如 restart 后直接进主页面；或 autoOpenBrowser=false 时的"提示用户手动打开"模式)
			if !licenseShown {
				if err := openBrowser(url); err == nil {
					logger("已自动打开浏览器")
				}
			} else {
				// 这条日志是 license_agreement.js 自行 replace 到主页面路径的副产物，
				// 仅在调试/排查"license 后是否开了重复 tab"时有意义；release 不输出。
				logger("license 弹窗已自行导航到主页面，跳过 openBrowser 避免重复")
			}
			isFirstRun = false
		}

		var shouldRestart bool
		var shutdownReason string

	mainLoop:
		for {
			select {
			case sig := <-quit:
				// Ctrl+C / SIGTERM: 用户主动中断，无需优雅关闭，直接清理退出
				logger("接收到信号: %v, 立即退出", sig)
				killHelperProcess()
				cleanupAndExit(0)
			case <-restartChan:
				shutdownReason = "API /restart"
				shouldRestart = true
				break mainLoop
			case <-stopChan:
				shutdownReason = "API /stop"
				shouldRestart = false
				break mainLoop
			case <-mainByeCh:
				// 前端在 pagehide 里显式告别（关标签页 / 刷新 / 站内跳转）。刷新与跳转
				// 也会告别，所以不立刻退：等 10 秒看有没有新 /alive 连接，没有才认定
				// 页面真的关了。连接自己断开不再触发退出（休眠/后台冻结/网络抖动）。
				logger("收到主页面告别，进入 10 秒重连窗口...")
				opensAtStart := mainAliveOpens.Load()
				deadline := time.After(10 * time.Second)
				ticker := time.NewTicker(500 * time.Millisecond)
				reconnected := false
			byeWaitLoop:
				for {
					select {
					case <-deadline:
						// 到点再读一次：多标签场景下没有新连接，但别的标签可能还挂着。
						if mainAliveOpens.Load() != opensAtStart || mainAliveConns.Load() > 0 {
							reconnected = true
						}
						break byeWaitLoop
					case <-ticker.C:
						if mainAliveOpens.Load() != opensAtStart {
							reconnected = true
							break byeWaitLoop
						}
					case sig := <-quit:
						ticker.Stop()
						logger("接收到信号: %v, 立即退出", sig)
						killHelperProcess()
						cleanupAndExit(0)
					case <-restartChan:
						ticker.Stop()
						shouldRestart = true
						shutdownReason = "API /restart"
						break byeWaitLoop
					case <-stopChan:
						ticker.Stop()
						shouldRestart = false
						shutdownReason = "API /stop"
						break byeWaitLoop
					}
				}
				ticker.Stop()
				if reconnected {
					logger("主页面已重新连接，继续运行")
					continue
				}
				if shutdownReason == "" {
					// 不是 restart/stop 打断的：告别之后没有任何新连接，页面真的关了。
					logger("收到告别后 10 秒内没有新连接，判定为页面已关闭，程序退出")
					shouldRestart = false
					shutdownReason = "page closed"
				}
				break mainLoop
			}
		}

		logger("接收到指令 (来源: %s). 准备关闭服务器...", shutdownReason)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		if err := server.Shutdown(ctx); err != nil {
			logger("服务器关闭失败: %v", err)
		} else {
			logger("服务器已优雅关闭。")
		}

		killHelperProcess()

		if shouldRestart {
			logger("正在热重启服务器...")
			continue Loop
		}

		break Loop
	}
	logger("服务器进程已退出。")
}
