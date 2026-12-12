#!/usr/bin/env bash
# Zen applications build script (macOS/Linux)
# Responsibilities:
#   - Build zen_desktop (Go desktop app) and zen_mobile (Android APK)
#   - Package artifacts into applications/dist

set -e

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
ROOT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT_DIR"

MODE="${1:-all}"
PROFILE="${2:-release}"
QUIET="${3:-}"

# Security audit: release builds use -trimpath to strip absolute
# build-machine paths from binaries (panic stacks, runtime.Caller).
# Does not affect logging (Lshortfile only prints the base filename).
GO_TRIMPATH=""
[ "$PROFILE" = "release" ] && GO_TRIMPATH="-trimpath"

# ==================== Colors & Logging ====================

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
CYAN='\033[0;36m'
NC='\033[0m'

log_info()  { echo "[INFO] $1"; }
log_ok()    { echo -e "${GREEN}[OK]${NC} $1"; }
log_warn()  { echo -e "${YELLOW}[WARN]${NC} $1"; }
log_error() { echo -e "${RED}[ERROR]${NC} $1"; }

# 跨系统共享目录的属主收权。
#
# Windows/Parallels 侧写过的文件同步回 macOS 就是 root 属主：读没问题，写/删
# 一律 permission denied。收权必须在构建开场做，否则报错地点会离真实原因很远
# （典型是 gradle 写 app/build、或 rsync 覆盖 assets 时才炸）。
#
# 覆盖范围按"本脚本会往里写"划定，而不是只看 dist/：
#   dist/ / zen_desktop/app / zen_replay/app / android/
# android/ 曾经漏在外面——zen_mobile 下 248 个 root 属主文件让 syncZenAssets
# 直接 AccessDeniedException，dist/ 却是干净的，于是收权逻辑什么也没发现。
# 逐目录探测，只对确实有残留的目录 chown，避免每次构建都递归整片大目录。
ensure_st_writable() {
    if [ "$(id -u)" -eq 0 ]; then
        return 0
    fi
    local candidates=("$DIST_ROOT" "$DESKTOP_APP_DIR" "$REPLAY_APP_DIR" "$ANDROID_DIR")
    local dirs=() rogues=() d first
    for d in "${candidates[@]}"; do
        [ -n "$d" ] && [ -d "$d" ] || continue
        first="$(find "$d" \( -user root -o -nouser \) -print -quit 2>/dev/null || true)"
        if [ -n "$first" ]; then
            dirs+=("$d")
            rogues+=("$first")
        fi
    done
    if [ ${#dirs[@]} -eq 0 ]; then
        return 0
    fi
    log_warn "Found files not owned by current user (cross-OS build leftover):"
    local i
    for i in "${!rogues[@]}"; do
        log_warn "  ${rogues[$i]}"
    done
    log_warn "Fixing ownership: sudo chown -R $(id -u):$(id -g) ${dirs[*]}"
    if ! sudo chown -R "$(id -u):$(id -g)" "${dirs[@]}"; then
        log_error "Ownership fix failed. Manually run:"
        log_error "  sudo chown -R $(id -u):$(id -g) ${dirs[*]}"
        return 1
    fi
    log_info "Ownership fixed: ${dirs[*]}"
}


print_step() {
    echo -e "\n${BLUE}============================================================${NC}"
    echo -e "  $1"
    echo -e "${BLUE}============================================================${NC}"
}

# ==================== Help & Validation ====================

show_help() {
    echo ""
    echo "Usage: ./applications/build.sh [MODE] [PROFILE]"
    echo ""
    echo "MODE (default: all):"
    echo "  desktop  Build zen_desktop app only"
    echo "  replay   Build zen_replay app only"
    echo "  apk      Build Android APK only"
    echo "  all      Build desktop + replay + apk"
    echo "  clean    Clean all build artifacts"
    echo "  help     Show this help"
    echo ""
    echo "PROFILE (default: release):"
    echo "  release  Release build (optimized)"
    echo "  debug    Debug build (with logging)"
    echo ""
    echo "Notes:"
    echo "  - No intermediate artifacts are cleaned after build"
    echo "  - Use 'clean' to remove all build artifacts"
    echo ""
    echo "Tool requirements:"
    echo "  desktop: go (https://go.dev/dl/)"
    echo "  apk: bash, java (JDK 17+), android-sdk (https://developer.android.com/studio)"
}

case "$MODE" in
    desktop|replay|apk|all|clean|help|-h|--help) ;;
    *)
        log_error "Unknown mode: $MODE"
        echo
        show_help
        exit 1
        ;;
esac

if [[ "$MODE" == "help" || "$MODE" == "-h" || "$MODE" == "--help" ]]; then
    show_help
    exit 0
fi

if [[ "$PROFILE" != "debug" && "$PROFILE" != "release" ]]; then
    log_error "Unknown profile: $PROFILE (expected: debug or release)"
    echo
    show_help
    exit 1
fi

# Detect Android signing env vars (reporting only — we do not load any
# .env.build or act on these values). The zen_plugin coordinator is
# responsible for setting them; standalone users must export them in
# their shell or source their own .env.build.
report_android_env() {
    if [[ "$PROFILE" != "release" ]]; then
        return 0
    fi
    if [[ "$MODE" != "apk" && "$MODE" != "all" ]]; then
        return 0
    fi
    local vars=(
        ZEN_ANDROID_STORE_FILE
        ZEN_ANDROID_STORE_PASSWORD
        ZEN_ANDROID_KEY_ALIAS
        ZEN_ANDROID_KEY_PASSWORD
    )
    local missing=()
    for v in "${vars[@]}"; do
        [[ -z "${!v:-}" ]] && missing+=("$v")
    done
    if [[ ${#missing[@]} -gt 0 ]]; then
        log_warn "Android signing env vars not set: ${missing[*]}"
        log_warn "Release APK will be unsigned. Set them in your shell (or"
        log_warn "source a .env.build you provisioned) to enable signing."
    else
        if [[ ! -f "$ZEN_ANDROID_STORE_FILE" ]]; then
            local fb="$SCRIPT_DIR/../zen_release.keystore"
            if [[ -f "$fb" ]]; then
                ZEN_ANDROID_STORE_FILE="$fb"
                export ZEN_ANDROID_STORE_FILE
                log_info "Using local keystore: $ZEN_ANDROID_STORE_FILE"
            else
                log_warn "Android keystore not found: $ZEN_ANDROID_STORE_FILE"
                log_warn "Set ZEN_ANDROID_STORE_FILE to an existing file or run the"
                log_warn "repo-root coordinator (./build.sh apk)."
            fi
        fi
        log_info "Android signing env vars: present (STORE_FILE=$ZEN_ANDROID_STORE_FILE, ALIAS=$ZEN_ANDROID_KEY_ALIAS)"
    fi
}
report_android_env

# ==================== Constants ====================

DIST_ROOT="$SCRIPT_DIR/dist"
DESKTOP_APP_DIR="$SCRIPT_DIR/zen_desktop/app"
DESKTOP_CORE_WEB_DIR="$SCRIPT_DIR/HQChart"
REPLAY_APP_DIR="$SCRIPT_DIR/zen_replay/app"
ANDROID_DIR="$SCRIPT_DIR/android"
ANDROID_WEB_DIR="$ANDROID_DIR/zen_mobile/frontend"
TARGET_WASM="wasm32-unknown-unknown"
TARGET_X86_64="x86_64-pc-windows-msvc"
# HTML/document file names
MANUAL_HTML="manual.html"
LIC_HTML="license_agreement.html"
LIC_JS="license_agreement.js"
ZEN_ERR_JS="zen_error_codes.js"
PRICE_TOLERANCE_JS="price_tolerance.js"
README_MD="README.md"
README_HTML="README.html"
README_CSS="README.css"
VERSION_FILE="VERSION"

# Incremental-build state.
# APP_STATUS_DIR holds the per-target status files the root build summary reads;
# SNAP_ROOT holds content snapshots of the app directories (see below).
APP_STATUS_DIR="${TMPDIR:-/tmp}"
SNAP_ROOT="$APP_STATUS_DIR/zen_build_snap/zen_plugin_apps"

# 快照条目名由完整路径扁平化而来，不能只用 basename：同一份输入清单里可能
# 出现同名文件（如 app/build.gradle 与 zen_mobile/build.gradle），basename
# 会互相覆盖，导致每次构建都判定内容变化而永不跳过。
snapshot_key() {
    local p="${1#/}"
    printf '%s' "${p//\//_}"
}

# ==================== Utility Functions ====================

detect_platform() {
    local os_type
    local arch
    os_type="$(uname)"
    arch="$(uname -m)"

    case "$os_type" in
        Darwin)
            [ "$arch" = "arm64" ] && arch="aarch64"
            echo "${arch}-apple-darwin"
            ;;
        MINGW*|MSYS*|CYGWIN*)
            echo "${arch}-pc-windows-msvc"
            ;;
        Linux)
            echo "${arch}-unknown-linux-gnu"
            ;;
        *)
            echo "${arch}-unknown-${os_type}"
            ;;
    esac
}

command_exists() {
    command -v "$1" >/dev/null 2>&1
}

NATIVE_TARGET="$(detect_platform)"
OS_TYPE="$(uname)"

helper_name_for_target() {
    if [[ "$1" == *windows* ]]; then
        echo "zen_auth_helper.exe"
    else
        echo "zen_auth_helper"
    fi
}

# 从配套清单读取构建期参数。
helper_pubkey_from_list() {
    local f="$DIST_ROOT/common/helper_pubkeys.env"
    [ -f "$f" ] || { echo ""; return; }
    local key="PUBKEY_$(echo "$1" | tr 'a-z.-' 'A-Z_')"
    sed -n "s/^${key}=//p" "$f" | head -n1 | tr -d '[:space:]'
}

# 目标 OS / 本机 OS（三元组认不出来返回空）
helper_pubkey_target_os() {
    case "$1" in
        *apple-darwin*) echo "darwin" ;;
        *-windows-*) echo "windows" ;;
        *-linux-*) echo "linux" ;;
        *) echo "" ;;
    esac
}

helper_pubkey_host_os() {
    case "$OS_TYPE" in
        Darwin) echo "darwin" ;;
        Linux) echo "linux" ;;
        MINGW*|MSYS*|CYGWIN*) echo "windows" ;;
        *) echo "" ;;
    esac
}

# 构建期一致性断言。
# 仅 release 档执行，debug 档的对应字节不同。
# 交叉编译（目标 OS ≠ 本机 OS）的 helper 在本机跑不动，跳过。
# 实跑的是 dist 里那份源文件（与拷进 app 目录、被 go:embed 吃进去的是同一份字节），
# 不是暂存副本：cp 到已存在的目标只覆盖内容、不改权限，副本可能没有可执行位，
# 避免因此产生误判。
helper_pubkey_check_live() {
    local target="$1" bin="$2"
    [ "$PROFILE" = "release" ] || return 0
    [ -f "$bin" ] || return 0
    [ "$(helper_pubkey_target_os "$target")" = "$(helper_pubkey_host_os)" ] || return 0
    if [ ! -x "$bin" ]; then
        log_warn "helper pubkey check [$target]: SKIPPED (no executable bit on $bin; injected value not verified)"
        return 0
    fi
    local want out live
    want="$(helper_pubkey_from_list "$target")"
    [ -n "$want" ] || return 0
    if ! out="$("$bin" --print-attestation-pubkey 2>&1)"; then
        log_error "helper 公钥校验失败: $bin 退出码非零"
        printf '%s\n' "$out"
        return 1
    fi
    live="$(printf '%s\n' "$out" | sed -n 's/^HELPER_ATTESTATION_PUBKEY_HEX=//p' | head -n1 | tr -d '[:space:]')"
    if [ -z "$live" ]; then
        log_error "helper 公钥校验失败: $bin 没报出 HELPER_ATTESTATION_PUBKEY_HEX"
        printf '%s\n' "$out"
        return 1
    fi
    if [ "$want" != "$live" ]; then
        log_error "helper 公钥与构建期注入值不一致 ($target):"
        log_error "  清单/注入 = $want"
        log_error "  该字节实跑 = $live"
        return 1
    fi
    log_ok "helper pubkey check [$target]: OK"
}

# 打包口最后一道防线：release 分发的 wasm 是密封资产，宿主运行时靠 helper 内嵌的
# 密钥解封。若 dist 里的 helper 被无钥构建覆盖过，打包出的 desktop/replay 会开箱即坏。
# 只走唯一的密钥自检入口：空输入 = 存在性探测（不回显密钥），没有任何回显密钥的 CLI。
helper_wasm_key_check_release() {
    local target="$1" bin="$2"
    [ "$PROFILE" = "release" ] || return 0
    [ -f "$bin" ] || return 0
    if [ ! -x "$bin" ]; then
        log_warn "helper wasm key check [$target]: SKIPPED (no executable bit on $bin)"
        return 0
    fi
    local out
    # 空 stdin：只做存在性探测（PRESENT），不喂期望值，避免密钥进入进程参数。
    if ! out="$(printf '' | "$bin" --verify-wasm-asset-key 2>&1)"; then
        log_error "helper wasm 密钥校验失败: $bin"
        return 1
    fi
    if ! printf '%s\n' "$out" | grep -qx 'HELPER_WASM_ASSET_KEY_PRESENT=1'; then
        log_error "release helper 未携带 wasm 解封密钥: $bin"
        log_error "  该 helper 无法解封 sealed wasm（用户端 fail-closed）；请重新生成带钥 helper（src/build.sh all）后再次打包"
        return 1
    fi
    log_ok "helper wasm key check [$target]: OK"
}

# macOS 宿主注入面闸门：dyld 对带 __RESTRICT 段的镜像一律忽略 DYLD_* 变量，
# 是桌面/回放宿主（开源 Go 二进制）对 DYLD 注入的对应屏障——helper 侧早有该段
# （src/build.sh），宿主侧此前缺失，等于把"注入宿主进程 → 篡改 attestation 校验/
# 内嵌 helper"这条路敞开。构建链接参数只加段、不改代码字节。
# 本函数只做判断（不打印）：otool 缺席或无段都返回非零，由调用方决定处置；
# 既用于产物落地后的复核，也用于增量跳过分支——旧产物缺段时强制本次重编。
macho_has_restrict() {
    local bin="$1"
    [ -f "$bin" ] || return 1
    command_exists otool || return 1
    otool -l "$bin" 2>/dev/null | grep -q 'segname __RESTRICT'
}

desktop_output_dir() {
    echo "$DIST_ROOT/$1/$PROFILE/zen_desktop"
}

desktop_binary_name() {
    if [[ "$1" == *windows* ]]; then
        echo "zen_desktop.exe"
    else
        echo "zen_desktop"
    fi
}

replay_output_dir() {
    # replay 二进制输出到独立的 zen_replay 目录
    echo "$DIST_ROOT/$1/$PROFILE/zen_replay"
}

replay_binary_name() {
    if [[ "$1" == *windows* ]]; then
        echo "zen_replay.exe"
    else
        echo "zen_replay"
    fi
}

# ==================== Incremental Build Check ====================
# Check if output needs rebuilding based on source files/dirs.
# Directories are scanned recursively (excluding dot-files).
# Usage: need_rebuild [--shallow] [--exclude "dir1" --exclude "dir2"] "output" "src1" "src2" ...
# Returns: 0 = need rebuild, 1 = can skip
need_rebuild() {
    local shallow=0
    local excludes=()
    local snap_name=""
    while [[ "$1" == --* ]]; do
        case "$1" in
            --shallow) shallow=1 ;;
            --exclude) shift; excludes+=("${1%/}") ;;
            --snap) shift; snap_name="$1" ;;
            *) break ;;
        esac
        shift
    done
    local output="$1"
    shift
    [[ ! -e "$output" ]] && return 0
    local src
    for src in "$@"; do
        if [[ -d "$src" ]]; then
            if [[ -n "$snap_name" ]]; then
                # Content comparison against the snapshot copy of the source
                # tree. mtime is never consulted: the build stages files into
                # these dirs and later replaces them with empty placeholders,
                # so mtime would force a rebuild on every run.
                local snap_dir="${SNAP_ROOT}/${snap_name}/$(snapshot_key "$src")"
                if [[ ! -d "$snap_dir" ]]; then
                    return 0
                fi
                local diff_opts=(-r)
                [[ "$shallow" -eq 1 ]] && diff_opts=(-r --max-depth=1)
                local ex
                for ex in "${excludes[@]}"; do
                    # diff --exclude matches the entry basename, not a path, so
                    # pass only the last component of the excluded directory.
                    diff_opts+=(--exclude="${ex##*/}")
                done
                if ! diff "${diff_opts[@]}" "$src" "$snap_dir" >/dev/null 2>&1; then
                    return 0
                fi
            fi
        elif [[ -f "$src" ]]; then
            if [[ -n "$snap_name" ]]; then
                # Byte-content comparison against the snapshot copy. mtime is
                # never consulted here: git checkout / tar -x / touch would
                # otherwise force rebuilds (or, worse, hide a restored older
                # file). A missing snapshot entry means this input was never
                # seen alongside the current output -> rebuild.
                local snap_file="${SNAP_ROOT}/${snap_name}/$(snapshot_key "$src")"
                [[ ! -f "$snap_file" ]] && return 0
                cmp -s "$src" "$snap_file" || return 0
            fi
        elif [[ ! -e "$src" ]]; then
            # Source file/dir missing → force rebuild (matches Batch behavior)
            return 0
        fi
    done
    return 1
}

# Mirror the given sources into the snapshot dir consumed by need_rebuild
# --snap. Must run only after a successful build so the snapshot reflects the
# exact inputs that produced the current output.
snap_update() {
    local snap_name="$1"
    shift
    local snap_dir="${SNAP_ROOT}/${snap_name}"
    mkdir -p "$snap_dir"
    local src
    while [[ $# -gt 0 ]]; do
        if [[ "$1" == "--exclude" ]]; then
            shift 2
            continue
        fi
        src="$1"
        if [[ -d "$src" ]]; then
            local dest="${snap_dir}/$(snapshot_key "$src")"
            rm -rf "$dest"
            cp -a "$src" "$dest"
        elif [[ -f "$src" ]]; then
            cp -f "$src" "$snap_dir/$(snapshot_key "$src")"
        fi
        shift
    done
}

# Record the incremental-build result the root build summary reads.
# $1 = result (skipped|built), $2 = target key (desktop|replay|apk)
set_app_status() {
    echo "result=$1" > "$APP_STATUS_DIR/zen_app_status_$2_$PROFILE.txt"
}

# The app directory cannot be compared by mtime: the build stages
# license/wasm/helper files into it and cleanup_*_staging replaces them with
# empty placeholders after the binary is produced, so every staged file would
# look newer than the binary and force a rebuild on every run. Compare the
# depth-1 files by content instead. Sub-directories (pkg/, jscommon/) are
# staged from sources that need_rebuild already checks separately.
app_dir_unchanged() {
    local snap_dir="$SNAP_ROOT/$1"
    local app_dir="$2"
    [[ -d "$snap_dir" ]] || return 1
    local app_files snap_files
    app_files="$(cd "$app_dir" && find . -maxdepth 1 -type f -not -name '.*' -print | sort)"
    snap_files="$(cd "$snap_dir" && find . -maxdepth 1 -type f -not -name '.*' -print | sort)"
    [[ "$app_files" = "$snap_files" ]] || return 1
    local f
    while IFS= read -r f; do
        [[ -z "$f" ]] && continue
        cmp -s "$app_dir/$f" "$snap_dir/$f" || return 1
    done <<< "$app_files"
    return 0
}

# Snapshot the app directory's depth-1 files. Must run after
# cleanup_*_staging so the snapshot matches the state the next build starts from.
update_app_dir_snapshot() {
    local snap_dir="$SNAP_ROOT/$1"
    local app_dir="$2"
    rm -rf "$snap_dir"
    mkdir -p "$snap_dir"
    local f
    while IFS= read -r f; do
        [[ -z "$f" ]] && continue
        cp "$app_dir/$f" "$snap_dir/$f"
    done < <(cd "$app_dir" && find . -maxdepth 1 -type f -not -name '.*' -print)
}

# wasm 运行时解密钥不需要构建期注入：解密能力由随包预置组件在运行时提供给宿主，
# 构建期无需任何密钥材料（见 SETUP.md「wasm 运行时材料」）。

cleanup_replay_staging() {
# 清理 zen_replay/app/ 下的构建产物（从 dist/common/ 复制的临时文件）。
# 注意：这些文件在 .gitignore 中已排除，不应被 git 跟踪。
# 如果 git 报 deleted，说明文件被误提交了，需要 git rm --cached。
rm -rf "$REPLAY_APP_DIR/pkg"
mkdir -p "$REPLAY_APP_DIR/pkg"
touch "$REPLAY_APP_DIR/pkg/placeholder.txt"
rm -f \
"$REPLAY_APP_DIR/zen_auth_helper" \
"$REPLAY_APP_DIR/zen_auth_helper.exe" \
"$REPLAY_APP_DIR/$LIC_HTML" \
"$REPLAY_APP_DIR/$LIC_JS" \
"$REPLAY_APP_DIR/$ZEN_ERR_JS" \
"$REPLAY_APP_DIR/$PRICE_TOLERANCE_JS"
# Recreate empty placeholders for go:embed IDE compatibility
# (build script overwrites with real files before go build; cleanup restores empties)
touch \
"$REPLAY_APP_DIR/$LIC_HTML" \
"$REPLAY_APP_DIR/$LIC_JS" \
"$REPLAY_APP_DIR/$ZEN_ERR_JS" \
"$REPLAY_APP_DIR/$PRICE_TOLERANCE_JS" \
"$REPLAY_APP_DIR/zen_auth_helper" \
"$REPLAY_APP_DIR/zen_auth_helper.exe"
# Restore original replay.html if obfuscation backup exists
restore_replay_html
# The replay.html debug flag is a build-time substitution too -- undo it on
# every cleanup path, including the failure exits that stop before go build.
restore_replay_debug_flag
# 删除本地手动 go build 残留的游离二进制（非构建脚本产物）
rm -f "$REPLAY_APP_DIR/zen_replay" "$REPLAY_APP_DIR/zen_replay.exe" 2>/dev/null || true
}

# ==================== Replay HTML JS Obfuscation ====================
# Obfuscate inline JavaScript in replay.html for release builds.
# Uses javascript-obfuscator (same tool as WASM JS glue code obfuscation).
# Backup is created before obfuscation and restored after Go build.
obfuscate_replay_html() {
    local html_file="$REPLAY_APP_DIR/replay.html"

    # Profile gate comes first: debug builds never obfuscate, so they must not
    # probe for the toolchain nor complain about the file either.
    if [ "$PROFILE" != "release" ]; then
        return 0
    fi

    if [ ! -f "$html_file" ]; then
        log_error "replay.html not found for obfuscation"
        return 1
    fi

    # Tool availability is checked here, at the point of use, and only here:
    # node / javascript-obfuscator cannot stop replay.html from being embedded,
    # so a missing one warns and continues (same tier as the closed-side
    # obfuscation and leak-strip steps). Without this probe a missing node fell
    # into the "ran and failed" branch and reported rc=127 instead.
    if ! command -v node >/dev/null 2>&1; then
        log_warn "replay.html JS obfuscation SKIPPED: node not found, run 'npm install -g javascript-obfuscator'"
        return 0
    fi

    # Find javascript-obfuscator module
    local obf_module
    for p in "$(npm root -g 2>/dev/null)/javascript-obfuscator" \
              "/usr/local/lib/node_modules/javascript-obfuscator" \
              "/opt/homebrew/lib/node_modules/javascript-obfuscator" \
              "$HOME/.npm/lib/node_modules/javascript-obfuscator"; do
        if [ -d "$p" ]; then
            obf_module="$p"
            break
        fi
    done

    if [ -z "$obf_module" ]; then
        log_warn "replay.html JS obfuscation SKIPPED: javascript-obfuscator not found, run 'npm install -g javascript-obfuscator'"
        return 0
    fi

    # Backup original
    cp "$html_file" "${html_file}.bak"

    # Obfuscation seed: always random per build (mirrors applications/build.bat).
    # Version-derived determinism was removed on purpose: byte-reproducible
    # artifacts let anyone rebuild a matching reference and diff it against
    # published output. Incremental builds are unaffected -- the source-content
    # snapshot gate, not artifact bytes, decides rebuilds.
    local obf_seed
    obf_seed=$(( RANDOM * 32768 + RANDOM ))

    local obf_script="/tmp/zen_replay_obf_$$.js"
    cat > "$obf_script" << 'SCRIPT'
const fs = require('fs');
const { obfuscate } = require(process.argv[3]);
const htmlFile = process.argv[2];
const html = fs.readFileSync(htmlFile, 'utf8');
const scriptRegex = /<script(?![^>]*\bsrc=)[^>]*>([\s\S]*?)<\/script>/gi;
let match;
let modified = html;
let count = 0;
while ((match = scriptRegex.exec(html)) !== null) {
    const fullMatch = match[0];
    const jsContent = match[1];
    if (!jsContent.trim()) continue;
    const result = obfuscate(jsContent, {compact:true, controlFlowFlattening:true, controlFlowFlatteningThreshold:0.75, deadCodeInjection:true, deadCodeInjectionThreshold:0.4, stringArray:true, stringArrayThreshold:0.8, unicodeEscapeSequence:true, selfDefending:true, seed: parseInt(process.argv[4], 10) || 0});
    const newScript = fullMatch.replace(jsContent, result.getObfuscatedCode());
    modified = modified.replace(fullMatch, newScript);
    count++;
}
fs.writeFileSync(htmlFile, modified);
SCRIPT

    # Same log shape as the closed-side obfuscation: the node script stays quiet
    # and this step prints one OK line; its output is kept only to be dumped when
    # the run fails.
    local out exit_code=0
    out="$(node "$obf_script" "$html_file" "$obf_module" "$obf_seed" 2>&1)" || exit_code=$?
    rm -f "$obf_script"

    if [ $exit_code -ne 0 ]; then
        log_warn "replay.html JS obfuscation failed (rc=$exit_code), restoring original"
        printf '%s\n' "$out"
        cp "${html_file}.bak" "$html_file"
        return 0
    fi

    log_ok "replay.html JS obfuscation: OK"
    return 0
}

restore_replay_html() {
    local html_file="$REPLAY_APP_DIR/replay.html"
    if [ -f "${html_file}.bak" ]; then
        cp "${html_file}.bak" "$html_file"
        rm -f "${html_file}.bak"
    fi
}

# Restore zen.html to the bytes this build replaced the debug flag in. The stash
# is a per-build temp file rather than a .bak sidecar next to the source, so an
# interrupted run can never restore an older generation over newer content.
restore_zen_debug_flag() {
    # Size, not existence: mktemp creates the stash before cp fills it, so a
    # failed backup leaves a 0-byte file that must never be copied back.
    if [ -n "${ZEN_HTML_ORIG:-}" ] && [ -s "$ZEN_HTML_ORIG" ]; then
        cp "$ZEN_HTML_ORIG" "$DESKTOP_APP_DIR/zen.html"
        rm -f "$ZEN_HTML_ORIG"
    fi
    ZEN_HTML_ORIG=""
}

# Same stash-and-restore for replay.html's debug flag. It has to run AFTER
# restore_replay_html: the obfuscation backup is taken once the flag is already
# substituted, so restoring from it alone would leave substituted bytes behind.
restore_replay_debug_flag() {
    if [ -n "${REPLAY_HTML_ORIG:-}" ] && [ -s "$REPLAY_HTML_ORIG" ]; then
        cp "$REPLAY_HTML_ORIG" "$REPLAY_APP_DIR/replay.html"
        rm -f "$REPLAY_HTML_ORIG"
    fi
    REPLAY_HTML_ORIG=""
}

# ==================== Cleanup Functions ====================

safe_clean_dir() {
    local dir="$1"
    local tmp_backup
    local has_license=0
    local has_watchlist=0

    mkdir -p "$dir"
    tmp_backup="$(mktemp -d /tmp/zen_application_preserve.XXXXXX)"

    [ -f "$dir/zen_license.key" ] && cp "$dir/zen_license.key" "$tmp_backup/" && has_license=1
    # 旧名一并保留：改名发生在程序启动时，clean 早于改名会丢掉历史自选股
    [ -f "$dir/zen_watchlist.json" ] && cp "$dir/zen_watchlist.json" "$tmp_backup/"
    [ -f "$dir/.zen_watchlist.json" ] && cp "$dir/.zen_watchlist.json" "$tmp_backup/" && has_watchlist=1

    rm -rf "$dir"
    mkdir -p "$dir"

    [ $has_license -eq 1 ] && cp "$tmp_backup/zen_license.key" "$dir/"
    [ -f "$tmp_backup/zen_watchlist.json" ] && cp "$tmp_backup/zen_watchlist.json" "$dir/"
    [ $has_watchlist -eq 1 ] && cp "$tmp_backup/.zen_watchlist.json" "$dir/"
    rm -rf "$tmp_backup"
}

cleanup_desktop_staging() {
    rm -rf "$DESKTOP_APP_DIR/jscommon" "$DESKTOP_APP_DIR/pkg"
    mkdir -p "$DESKTOP_APP_DIR/jscommon" "$DESKTOP_APP_DIR/pkg"
    touch "$DESKTOP_APP_DIR/jscommon/placeholder.txt" "$DESKTOP_APP_DIR/pkg/placeholder.txt"
    # The zen.html debug flag is a build-time substitution -- undo it on every
    # cleanup path too, including the failure exits that stop before go build.
    restore_zen_debug_flag

    rm -f \
        "$DESKTOP_APP_DIR/ZenHQChartCompat.js" \
        "$DESKTOP_APP_DIR/ZenChartDraw.js" \
        "$DESKTOP_APP_DIR/$LIC_HTML" \
        "$DESKTOP_APP_DIR/$LIC_JS" \
        "$DESKTOP_APP_DIR/$ZEN_ERR_JS" \
        "$DESKTOP_APP_DIR/$PRICE_TOLERANCE_JS" \
        "$DESKTOP_APP_DIR/$MANUAL_HTML" \
        "$DESKTOP_APP_DIR/zen_auth_helper" \
        "$DESKTOP_APP_DIR/zen_auth_helper.exe"
    # Recreate empty placeholders for go:embed IDE compatibility
    # (build script overwrites with real files before go build; cleanup restores empties)
    touch \
        "$DESKTOP_APP_DIR/ZenChartDraw.js" \
        "$DESKTOP_APP_DIR/ZenHQChartCompat.js" \
        "$DESKTOP_APP_DIR/$LIC_HTML" \
        "$DESKTOP_APP_DIR/$LIC_JS" \
        "$DESKTOP_APP_DIR/$ZEN_ERR_JS" \
        "$DESKTOP_APP_DIR/$PRICE_TOLERANCE_JS" \
        "$DESKTOP_APP_DIR/zen_auth_helper" \
        "$DESKTOP_APP_DIR/zen_auth_helper.exe"
    # 删除本地手动 go build 残留的游离二进制（非构建脚本产物）
    rm -f "$DESKTOP_APP_DIR/zen_desktop" "$DESKTOP_APP_DIR/zen_desktop.exe" 2>/dev/null || true
}

prepare_replay_staging() {
    local replay_target="$NATIVE_TARGET"
    local wasm_src="$DIST_ROOT/$TARGET_WASM/$PROFILE/pkg"

    if [[ "$OS_TYPE" == MINGW* || "$OS_TYPE" == MSYS* || "$OS_TYPE" == CYGWIN* ]]; then
        replay_target="$TARGET_X86_64"
    fi

    if [ ! -e "$wasm_src" ]; then
        log_error "Missing WASM package in $wasm_src"
        log_error "Pre-built components are incomplete. Restore dist/ from the release package (see SETUP.md)."
        exit 1
    fi

    cleanup_replay_staging
    rm -rf "$REPLAY_APP_DIR/pkg"

    log_info "Packing pre-built deps: helper ($replay_target), wasm ($TARGET_WASM)"
    cp -R "$wasm_src" "$REPLAY_APP_DIR/pkg"
}

build_replay() {
    local replay_target="$NATIVE_TARGET"
    local out_dir
    local output_name
    local base_flags=""
    local ldflags="-s -w -X main._internalFlag=0 $base_flags"
    local build_failed=0

    if [[ "$OS_TYPE" == MINGW* || "$OS_TYPE" == MSYS* || "$OS_TYPE" == CYGWIN* ]]; then
        replay_target="$TARGET_X86_64"
    fi

    print_step "Building zen_replay ($PROFILE) for $replay_target"
    check_desktop_tools

    out_dir="$(replay_output_dir "$replay_target")"
    mkdir -p "$out_dir"
    output_name="$(replay_binary_name "$replay_target")"

    # Incremental build: skip if nothing changed since last build.
    # The app directory is compared by content (see app_dir_unchanged).
    # Desktop/Replay embed helper+WASM via go:embed; the gate compares those
    # embedded dist/ products (helper + wasm pkg) — the only build inputs this
    # script can see — so a dependency change arrives as a product change.
    # docs/ and LICENSE.md are already checked by the HTML build step.
    if app_dir_unchanged "replay_$PROFILE" "$REPLAY_APP_DIR" && \
       ! need_rebuild --snap "replay_src_$PROFILE" "$out_dir/$output_name" \
        "$SCRIPT_DIR/$VERSION_FILE" \
        "$DESKTOP_CORE_WEB_DIR" \
        "$DIST_ROOT/$replay_target/$PROFILE/$(helper_name_for_target "$replay_target")" \
        "$DIST_ROOT/$TARGET_WASM/$PROFILE/pkg" \
        "$DIST_ROOT/common/$LIC_HTML" \
        "$DIST_ROOT/common/$LIC_JS" \
        "$DIST_ROOT/common/$ZEN_ERR_JS" \
        "$DIST_ROOT/common/$PRICE_TOLERANCE_JS"; then
        # 增量门看不见链接参数变化：旧产物缺 __RESTRICT 段时不放行，强制本次重编
        if [[ "$replay_target" == *"apple-darwin"* ]] && ! macho_has_restrict "$out_dir/$output_name"; then
            log_warn "既有 Replay 产物缺少 __RESTRICT 段，强制重编: $out_dir/$output_name"
        else
            log_info "Skipping Replay (up-to-date): $out_dir/$output_name"
            set_app_status skipped replay
            return 0
        fi
    fi
    [ "$PROFILE" = "debug" ] && ldflags="-X main._internalFlag=1 $base_flags"

    # Release: Windows hidden console window (-H windowsgui)
    if [ "$PROFILE" = "release" ]; then
        if [[ "$replay_target" == *"windows"* ]]; then
            ldflags="$ldflags -H windowsgui"
        fi
    fi

    # macOS: __RESTRICT 段，同 desktop（见 macho_has_restrict）。
    if [[ "$replay_target" == *"apple-darwin"* ]]; then
        export CGO_ENABLED=1
        ldflags="$ldflags -linkmode=external -extldflags=-Wl,-sectcreate,__RESTRICT,__restrict,/dev/null"
    fi

    prepare_replay_staging

    # Copy helper BEFORE Go build (Go embed needs file at compile time)
    local helper_name
    helper_name="$(helper_name_for_target "$replay_target")"
    local helper_src="$DIST_ROOT/$replay_target/$PROFILE/$helper_name"
    if [ ! -e "$helper_src" ]; then
        log_error "Missing helper binary. Restore dist/ from the release package (see SETUP.md)."
        cleanup_replay_staging
        set_app_status failed replay
        exit 1
    fi
    cp "$helper_src" "$REPLAY_APP_DIR/$helper_name"
    if ! helper_wasm_key_check_release "$replay_target" "$helper_src"; then
        cleanup_replay_staging
        set_app_status failed replay
        exit 1
    fi

    # Copy embed inputs BEFORE Go build (Go embed needs them at compile time)
    cp "$DIST_ROOT/common/$LIC_HTML" "$REPLAY_APP_DIR/"
    cp "$DIST_ROOT/common/$LIC_JS" "$REPLAY_APP_DIR/"
    cp "$DIST_ROOT/common/$ZEN_ERR_JS" "$REPLAY_APP_DIR/"
    cp "$DIST_ROOT/common/$PRICE_TOLERANCE_JS" "$REPLAY_APP_DIR/"
    rm -f "$REPLAY_APP_DIR/$VERSION_FILE" 2>/dev/null || true
    cp -f "$SCRIPT_DIR/$VERSION_FILE" "$REPLAY_APP_DIR/"

    # 构建期摘要计算
    local helper_sha256=""
    if [ "$PROFILE" = "release" ]; then
        if command_exists sha256sum; then
            helper_sha256="$(sha256sum "$REPLAY_APP_DIR/$helper_name" | awk '{print $1}')"
        elif command_exists shasum; then
            helper_sha256="$(shasum -a 256 "$REPLAY_APP_DIR/$helper_name" | awk '{print $1}')"
        else
            log_warn "sha256sum / shasum not found, skipping helper integrity injection."
        fi
        if [ -n "$helper_sha256" ]; then
            ldflags="$ldflags -X main.expectedHelperSHA256=$helper_sha256"
            log_info "helper SHA-256: $helper_sha256"
        fi
    fi

    # 读取构建期参数
    local helper_pk
    helper_pk="$(helper_pubkey_from_list "$replay_target")"
    if ! helper_pubkey_check_live "$replay_target" "$helper_src"; then
        cleanup_replay_staging
        set_app_status failed replay
        exit 1
    fi
    if [ -n "$helper_pk" ]; then
        ldflags="$ldflags -X main.helperSignPubKeyHex=$helper_pk"
        log_info "build-time value: injected (${replay_target})"
    else
        log_warn "dist/common/helper_pubkeys.env has no entry for ${replay_target}; value not injected (Go side stays empty = fail-fast)."
    fi

# wasm 运行时材料：release 分发的 wasm 是加密资产，宿主运行时解密后再交给浏览器；
# 解密能力由随包预置组件在运行时提供，构建期不注入任何密钥（见 SETUP.md）。

    echo -- Compiling Go replay app...

    # Kill any running zen_replay/zen_replay.exe so go build can overwrite
    # the output file.
    case "$replay_target" in
        *windows*) cmd //c "taskkill /F /IM zen_replay.exe" >/dev/null 2>&1 || true ;;
        *darwin*|*linux*) pkill -f zen_replay >/dev/null 2>&1 || true ;;
    esac

    safe_clean_dir "$(replay_output_dir "$replay_target")"

    # Replace the debug flag literal in replay.html (debug=true, release=false).
    # //go:embed requires this file inside the Go module dir, so the replace stays
    # in-place; the original bytes are stashed outside applications/ and restored
    # right after go build, so no build leaves a substituted source tree behind.
    # Idempotent: the pattern also matches an already-substituted "true"/"false"
    # literal, so a debug build followed by a release build (or vice versa) cannot
    # leave a stale debug flag behind. Hard-fail when the pattern is missing -- a
    # replace that silently no-ops ships release builds with debug logging enabled.
    # This runs BEFORE obfuscate_replay_html on purpose: the obfuscator moves the
    # "__ZEN_DEBUG__" literal into its string array, so the pattern only matches
    # while the file is still un-obfuscated.
    local replay_html_file="$REPLAY_APP_DIR/replay.html"
    local replay_html_flag="false"
    if [ "$PROFILE" = "debug" ]; then
        replay_html_flag="true"
    fi
    REPLAY_HTML_ORIG=""
    if [ -f "$replay_html_file" ]; then
        REPLAY_HTML_ORIG="$(mktemp "${TMPDIR:-/tmp}/replay_html_orig_XXXXXX")"
        if ! cp "$replay_html_file" "$REPLAY_HTML_ORIG"; then
            log_error "replay.html debug flag backup failed"
            cleanup_replay_staging
            set_app_status failed replay
            exit 1
        fi
        local replay_html_hits
        replay_html_hits="$(grep -Ec '"(__ZEN_DEBUG__|true|false)" === "true"' "$replay_html_file" || true)"
        if [ "${replay_html_hits:-0}" -lt 1 ]; then
            log_error "replay.html debug flag replace failed"
            log_error "replay.html debug flag pattern not found"
            restore_replay_debug_flag
            cleanup_replay_staging
            set_app_status failed replay
            exit 1
        fi
        sed -E -i.bak "s/\"(__ZEN_DEBUG__|true|false)\" === \"true\"/\"$replay_html_flag\" === \"true\"/" "$replay_html_file" && rm -f "${replay_html_file}.bak"
    fi

    # Obfuscate replay.html inline JS (release mode only)
    # Must happen BEFORE Go build so the embedded HTML has obfuscated JS
    obfuscate_replay_html

    if ! (
        cd "$REPLAY_APP_DIR"
        if [ "$replay_target" = "$TARGET_X86_64" ]; then
            export GOOS=windows GOARCH=amd64 CGO_ENABLED=0
        fi
        go build -buildvcs=false $GO_TRIMPATH -ldflags "$ldflags" -o "$out_dir/$output_name" .
    ); then
        log_error "Go replay build failed"
        build_failed=1
    fi

    # Restore original replay.html (obfuscated version was embedded in Go binary)
    restore_replay_html

    # Restore the debug flag bytes before anything reads the source again
    # (snapshots included). This must come after restore_replay_html, whose
    # backup still carries the substituted flag.
    restore_replay_debug_flag

    if [ $build_failed -eq 1 ]; then
        cleanup_replay_staging
        set_app_status failed replay
        exit 1
    fi

    # 产物复核：__RESTRICT 段必须真实存在（同 desktop）
    if [[ "$replay_target" == *"apple-darwin"* ]]; then
        if ! macho_has_restrict "$out_dir/$output_name"; then
            log_error "macOS 宿主缺少 __RESTRICT 段（DYLD 注入面未封堵）: $out_dir/$output_name"
            cleanup_replay_staging
            set_app_status failed replay
            exit 1
        fi
        log_ok "__RESTRICT segment check [$replay_target]: OK"
    fi

    snap_update "replay_src_$PROFILE" \
        "$SCRIPT_DIR/$VERSION_FILE" \
        "$DESKTOP_CORE_WEB_DIR" \
        "$helper_src" \
        "$DIST_ROOT/$TARGET_WASM/$PROFILE/pkg" \
        "$DIST_ROOT/common/$LIC_HTML" \
        "$DIST_ROOT/common/$LIC_JS" \
        "$DIST_ROOT/common/$ZEN_ERR_JS" \
        "$DIST_ROOT/common/$PRICE_TOLERANCE_JS"

    set_app_status built replay
    log_ok "Replay: $out_dir/$output_name"
}

# ==================== Tool Check ====================

check_desktop_tools() {
    if ! command_exists go; then
        log_error "Go is not installed."
        echo ""
        echo "To build zen_desktop, please install Go:"
        echo "  macOS/Linux: https://go.dev/dl/"
        echo "  Windows:      https://go.dev/dl/"
        echo "  Or: brew install go (macOS)"
        echo "              choco install golang (Windows with Chocolatey)"
        exit 1
    fi
    log_info "Go found: $(go version | head -1)"

    # Auto-configure GOPROXY for users in China: if GOPROXY is unset or
    # still the default proxy.golang.org, switch to goproxy.cn mirror.
    # Users who set GOPROXY themselves (e.g. a corporate proxy) are respected.
    local current_goproxy
    current_goproxy="$(go env GOPROXY 2>/dev/null)"
    if [[ "$current_goproxy" == "https://proxy.golang.org,direct" ]]; then
        go env -w GOPROXY=https://goproxy.cn,direct
        log_info "GOPROXY auto-set to goproxy.cn (default proxy unreachable)"
    fi
}

check_apk_tools() {
    local missing=()

    if ! command_exists bash; then
        missing+=("bash")
    fi

    if ! command_exists java; then
        missing+=("java (JDK 17+)")
    fi

    if [ ${#missing[@]} -gt 0 ]; then
        log_error "Missing required tools for APK build:"
        for tool in "${missing[@]}"; do
            echo "  - $tool"
        done
        echo ""
        echo "To build Android APK, please install:"
        echo "  macOS: brew install openjdk@17 android-sdk"
        echo "  Linux: sudo apt install openjdk-17-jdk android-sdk (Debian/Ubuntu)"
        echo "         sudo dnf install java-17-openjdk (Fedora/RHEL)"
        echo "  Windows: Install Android Studio https://developer.android.com/studio"
        exit 1
    fi

    local java_version=$(java -version 2>&1 | head -1 | sed -E 's/.*version "([^"]+)".*/\1/' | cut -d. -f1)
    if [ -z "$java_version" ] || [ "$java_version" -lt 17 ]; then
        log_error "JDK 17+ is required for Android builds. Found JDK $java_version"
        echo "  macOS: brew install openjdk@17"
        echo "  Linux: sudo apt install openjdk-17-jdk"
        echo "  Windows: Download from https://adoptium.net/"
        exit 1
    fi

    log_info "Java found: $(java -version 2>&1 | head -1)"
}

# ==================== Desktop Build ====================

prepare_desktop_staging() {
    local desktop_target="$NATIVE_TARGET"
    local wasm_src="$DIST_ROOT/$TARGET_WASM/$PROFILE/pkg"

    if [[ "$OS_TYPE" == MINGW* || "$OS_TYPE" == MSYS* || "$OS_TYPE" == CYGWIN* ]]; then
        desktop_target="$TARGET_X86_64"
    fi

    if [ ! -e "$wasm_src" ]; then
        log_error "Missing WASM package in $wasm_src"
        log_error "Please place the pre-built WASM package in applications/dist/wasm32-unknown-unknown/$PROFILE/pkg/"
        exit 1
    fi
    if [ ! -e "$DIST_ROOT/common/$LIC_HTML" ]; then
        log_error "Missing license HTML in $DIST_ROOT/common/$LIC_HTML"
        log_error "Please place the pre-built license files in applications/dist/common/"
        exit 1
    fi
    if [ ! -e "$DIST_ROOT/common/$LIC_JS" ]; then
        log_error "Missing license JS in $DIST_ROOT/common/$LIC_JS"
        log_error "Please place the pre-built license files in applications/dist/common/"
        exit 1
    fi
    if [ ! -e "$DIST_ROOT/common/$ZEN_ERR_JS" ]; then
        log_error "Missing $ZEN_ERR_JS in $DIST_ROOT/common/$ZEN_ERR_JS"
        log_error "Please place the pre-built license files in applications/dist/common/"
        exit 1
    fi
    if [ ! -e "$DIST_ROOT/common/$PRICE_TOLERANCE_JS" ]; then
        log_error "Missing $PRICE_TOLERANCE_JS in $DIST_ROOT/common/$PRICE_TOLERANCE_JS"
        exit 1
    fi
    if [ ! -f "$SCRIPT_DIR/$VERSION_FILE" ]; then
        log_error "Missing UI version source: $SCRIPT_DIR/$VERSION_FILE"
        exit 1
    fi

    cleanup_desktop_staging
    rm -rf "$DESKTOP_APP_DIR/jscommon" "$DESKTOP_APP_DIR/pkg"

    log_info "Packing pre-built deps: helper ($desktop_target), wasm ($TARGET_WASM), html"
    cp -R "$DESKTOP_CORE_WEB_DIR/jscommon" "$DESKTOP_APP_DIR/jscommon"
    rm -rf \
        "$DESKTOP_APP_DIR/jscommon/umychart.testdata" \
        "$DESKTOP_APP_DIR/jscommon/umychart.testdata.js" \
        "$DESKTOP_APP_DIR/jscommon/umychart.NetworkFilterTest.js" \
        "$DESKTOP_APP_DIR/jscommon/umychart.regressiontest.js"
    cp "$DESKTOP_CORE_WEB_DIR/ZenHQChartCompat.js" "$DESKTOP_APP_DIR/"
    cp "$DESKTOP_CORE_WEB_DIR/ZenChartDraw.js" "$DESKTOP_APP_DIR/"
    cp -R "$wasm_src" "$DESKTOP_APP_DIR/pkg"
    cp "$DIST_ROOT/common/$LIC_HTML" "$DESKTOP_APP_DIR/"
    cp "$DIST_ROOT/common/$LIC_JS" "$DESKTOP_APP_DIR/"
    cp "$DIST_ROOT/common/$ZEN_ERR_JS" "$DESKTOP_APP_DIR/"
    cp "$DIST_ROOT/common/$PRICE_TOLERANCE_JS" "$DESKTOP_APP_DIR/"
    cp "$DIST_ROOT/common/$MANUAL_HTML" "$DESKTOP_APP_DIR/"
    rm -f "$DESKTOP_APP_DIR/$VERSION_FILE" 2>/dev/null || true
    cp -f "$SCRIPT_DIR/$VERSION_FILE" "$DESKTOP_APP_DIR/"
}

build_desktop() {
    local desktop_target="$NATIVE_TARGET"
    local out_dir
    local output_name
    local base_flags=""
    local ldflags="-s -w -X main._internalFlag=0 $base_flags"
    local build_failed=0

    if [[ "$OS_TYPE" == MINGW* || "$OS_TYPE" == MSYS* || "$OS_TYPE" == CYGWIN* ]]; then
        desktop_target="$TARGET_X86_64"
    fi

    print_step "Building zen_desktop ($PROFILE) for $desktop_target"
    check_desktop_tools

    out_dir="$(desktop_output_dir "$desktop_target")"
    output_name="$(desktop_binary_name "$desktop_target")"

    # Incremental build: skip if nothing changed since last build.
    # The app directory is compared by content (see app_dir_unchanged).
    # Desktop/Replay embed helper+WASM via go:embed; the gate compares those
    # embedded dist/ products (helper + wasm pkg) — the only build inputs this
    # script can see — so a dependency change arrives as a product change.
    # docs/ and LICENSE.md are already checked by the HTML build step.
    if app_dir_unchanged "desktop_$PROFILE" "$DESKTOP_APP_DIR" && \
       ! need_rebuild --snap "desktop_src_$PROFILE" "$out_dir/$output_name" \
        "$SCRIPT_DIR/$VERSION_FILE" \
        "$DESKTOP_CORE_WEB_DIR" \
        "$SCRIPT_DIR/zen_desktop/core/go" \
        "$DIST_ROOT/$desktop_target/$PROFILE/$(helper_name_for_target "$desktop_target")" \
        "$DIST_ROOT/$TARGET_WASM/$PROFILE/pkg" \
        "$DIST_ROOT/common/$LIC_HTML" \
        "$DIST_ROOT/common/$LIC_JS" \
        "$DIST_ROOT/common/$ZEN_ERR_JS" \
        "$DIST_ROOT/common/$PRICE_TOLERANCE_JS" \
        "$DIST_ROOT/common/$MANUAL_HTML"; then
        # 增量门看不见链接参数变化：旧产物缺 __RESTRICT 段时不放行，强制本次重编
        if [[ "$desktop_target" == *"apple-darwin"* ]] && ! macho_has_restrict "$out_dir/$output_name"; then
            log_warn "既有 Desktop 产物缺少 __RESTRICT 段，强制重编: $out_dir/$output_name"
        else
            log_info "Skipping Desktop (up-to-date): $out_dir/$output_name"
            set_app_status skipped desktop
            return 0
        fi
    fi

    echo -- Compiling Go desktop app...

    # Kill any running zen_desktop/zen_desktop.exe so go build can overwrite
    # the output file. On Windows, a running .exe locks the file; on Unix,
    # a running process holds the inode but go build replaces it (rename)
    # which is fine — so the kill is best-effort and silently skipped on
    # platforms without the binary.
    case "$desktop_target" in
        *windows*) cmd //c "taskkill /F /IM zen_desktop.exe" >/dev/null 2>&1 || true ;;
        *darwin*|*linux*) pkill -f zen_desktop >/dev/null 2>&1 || true ;;
    esac

    safe_clean_dir "$out_dir"
    [ "$PROFILE" = "debug" ] && ldflags="-X main._internalFlag=1 $base_flags"

    # Release mode: hide Windows console window (-H windowsgui)
    if [ "$PROFILE" = "release" ]; then
        if [[ "$desktop_target" == *"windows"* ]]; then
            ldflags="$ldflags -H windowsgui"
        fi
    fi

    # macOS: 给宿主挂 __RESTRICT 段（-Wl,-sectcreate,...），dyld 对带该段的镜像
    # 一律忽略 DYLD_INSERT_LIBRARIES 等变量——与 helper 侧同一屏障。走 external
    # linking 是因为 Go 内部链接器不支持自定义段；产物落地后由 macho_has_restrict
    # 实跑复核，缺段即停。
    if [[ "$desktop_target" == *"apple-darwin"* ]]; then
        export CGO_ENABLED=1
        ldflags="$ldflags -linkmode=external -extldflags=-Wl,-sectcreate,__RESTRICT,__restrict,/dev/null"
    fi

    prepare_desktop_staging

    # Copy helper BEFORE Go build (Go embed needs file present at compile time)
    local helper_name
    helper_name="$(helper_name_for_target "$desktop_target")"
    local helper_src="$DIST_ROOT/$desktop_target/$PROFILE/$helper_name"
    if [ ! -e "$helper_src" ]; then
        log_error "Missing helper binary. Restore dist/ from the release package (see SETUP.md)."
        cleanup_desktop_staging
        set_app_status failed desktop
        exit 1
    fi
    cp "$helper_src" "$DESKTOP_APP_DIR/$helper_name"
    if ! helper_wasm_key_check_release "$desktop_target" "$helper_src"; then
        cleanup_desktop_staging
        set_app_status failed desktop
        exit 1
    fi

    # 构建期参数准备。
    local helper_sha256=""
    if [ "$PROFILE" = "release" ]; then
        if command_exists sha256sum; then
            helper_sha256="$(sha256sum "$DESKTOP_APP_DIR/$helper_name" | awk '{print $1}')"
        elif command_exists shasum; then
            helper_sha256="$(shasum -a 256 "$DESKTOP_APP_DIR/$helper_name" | awk '{print $1}')"
        else
            log_warn "sha256sum / shasum not found, skipping helper integrity check injection (not recommended)."
        fi
        if [ -n "$helper_sha256" ]; then
            ldflags="$ldflags -X main.expectedHelperSHA256=$helper_sha256"
            log_info "helper SHA-256: $helper_sha256"
        fi
    fi

    # 读取构建期参数
    local helper_pk
    helper_pk="$(helper_pubkey_from_list "$desktop_target")"
    if ! helper_pubkey_check_live "$desktop_target" "$helper_src"; then
        cleanup_desktop_staging
        set_app_status failed desktop
        exit 1
    fi
    if [ -n "$helper_pk" ]; then
        ldflags="$ldflags -X main.helperSignPubKeyHex=$helper_pk"
        log_info "build-time value: injected (${desktop_target})"
    else
        log_warn "dist/common/helper_pubkeys.env has no entry for ${desktop_target}; value not injected (Go side stays empty = fail-fast)."
    fi

    # wasm 运行时材料：release 分发的 wasm 是加密资产，宿主运行时解密后再交给浏览器；
    # 解密能力由随包预置组件在运行时提供，构建期不注入任何密钥（见 SETUP.md）。

    cp "$DIST_ROOT/common/$LIC_HTML" "$DESKTOP_APP_DIR/"
    cp "$DIST_ROOT/common/$LIC_JS" "$DESKTOP_APP_DIR/"
    cp "$DIST_ROOT/common/$ZEN_ERR_JS" "$DESKTOP_APP_DIR/"
    cp "$DIST_ROOT/common/$PRICE_TOLERANCE_JS" "$DESKTOP_APP_DIR/"
    cp "$DIST_ROOT/common/$MANUAL_HTML" "$DESKTOP_APP_DIR/"
    cp "$DESKTOP_CORE_WEB_DIR/ZenChartDraw.js" "$DESKTOP_APP_DIR/"
    cp "$DESKTOP_CORE_WEB_DIR/ZenHQChartCompat.js" "$DESKTOP_APP_DIR/"

    # Replace the debug flag literal in zen.html (debug=true, release=false).
    # //go:embed requires this file inside the Go module dir, so the replace stays
    # in-place; the original bytes are stashed outside applications/ and restored
    # right after go build, so no build leaves a substituted source tree behind.
    # Idempotent: the pattern also matches an already-substituted "true"/"false"
    # literal, so a debug build followed by a release build (or vice versa) cannot
    # leave a stale debug flag behind. Hard-fail when the pattern is missing -- a
    # replace that silently no-ops ships release builds with debug logging enabled.
    local zen_html_file="$DESKTOP_APP_DIR/zen.html"
    local zen_html_flag="false"
    if [ "$PROFILE" = "debug" ]; then
        zen_html_flag="true"
    fi
    ZEN_HTML_ORIG=""
    if [ -f "$zen_html_file" ]; then
        ZEN_HTML_ORIG="$(mktemp "${TMPDIR:-/tmp}/zen_html_orig_XXXXXX")"
        if ! cp "$zen_html_file" "$ZEN_HTML_ORIG"; then
            log_error "zen.html debug flag backup failed"
            cleanup_desktop_staging
            set_app_status failed desktop
            exit 1
        fi
        local zen_html_hits
        zen_html_hits="$(grep -Ec '"(__ZEN_DEBUG__|true|false)" === "true"' "$zen_html_file" || true)"
        if [ "${zen_html_hits:-0}" -lt 1 ]; then
            log_error "zen.html debug flag replace failed"
            log_error "zen.html debug flag pattern not found"
            restore_zen_debug_flag
            cleanup_desktop_staging
            set_app_status failed desktop
            exit 1
        fi
        sed -E -i.bak "s/\"(__ZEN_DEBUG__|true|false)\" === \"true\"/\"$zen_html_flag\" === \"true\"/" "$zen_html_file" && rm -f "${zen_html_file}.bak"
    fi

    if ! (
        cd "$DESKTOP_APP_DIR"
        if [ "$desktop_target" = "$TARGET_X86_64" ]; then
            export GOOS=windows GOARCH=amd64 CGO_ENABLED=0
        fi
        go build -buildvcs=false $GO_TRIMPATH -ldflags "$ldflags" -o "$out_dir/$output_name" .
    ); then
        log_error "Go desktop build failed"
        build_failed=1
    fi

    # Restore zen.html before anything reads the source again (snapshots included).
    restore_zen_debug_flag

    if [ $build_failed -eq 1 ]; then
        cleanup_desktop_staging
        set_app_status failed desktop
        exit 1
    fi

    # 产物复核：__RESTRICT 段必须真实存在
    if [[ "$desktop_target" == *"apple-darwin"* ]]; then
        if ! macho_has_restrict "$out_dir/$output_name"; then
            log_error "macOS 宿主缺少 __RESTRICT 段（DYLD 注入面未封堵）: $out_dir/$output_name"
            cleanup_desktop_staging
            set_app_status failed desktop
            exit 1
        fi
        log_ok "__RESTRICT segment check [$desktop_target]: OK"
    fi

    snap_update "desktop_src_$PROFILE" \
        "$SCRIPT_DIR/$VERSION_FILE" \
        "$DESKTOP_CORE_WEB_DIR" \
        "$SCRIPT_DIR/zen_desktop/core/go" \
        "$helper_src" \
        "$DIST_ROOT/$TARGET_WASM/$PROFILE/pkg" \
        "$DIST_ROOT/common/$LIC_HTML" \
        "$DIST_ROOT/common/$LIC_JS" \
        "$DIST_ROOT/common/$ZEN_ERR_JS" \
        "$DIST_ROOT/common/$PRICE_TOLERANCE_JS" \
        "$DIST_ROOT/common/$MANUAL_HTML"

    set_app_status built desktop
    log_ok "Desktop: $out_dir/$output_name"
}

# ==================== Android Build ====================

# APK 启动图标：从 applications/icon.png 生成各密度 mipmap 资源（含自适应前景）。
# 每次构建都跑（<1s）：icon.png 一改，生成的 PNG 与上次快照的差异会进入下面的
# 增量比对，自动触发 APK 重建。素材要求：正方形、纯色背景。
gen_android_icons() {
    local icon_png="$SCRIPT_DIR/icon.png"
    local res_dir="$ANDROID_DIR/zen_mobile/app/src/main/res"
    # 工具放在 applications/tools 下，随开源打包仓一起分发；
    # 本脚本只依赖 applications 内部路径，不需要知道仓库根的 tools/。
    local gen_dir="$SCRIPT_DIR/tools/gen_app_icon"
    if [ ! -f "$icon_png" ]; then
        log_error "缺少 $icon_png，无法生成 Android 启动图标"
        return 1
    fi
    # 工具缺失但全套 mipmap 已存在时跳过生成；否则报错，避免静默产出无图标 APK。
    if [ ! -d "$gen_dir" ]; then
        if [ -f "$res_dir/mipmap-xxxhdpi/ic_launcher.png" ] &&
           [ -f "$res_dir/mipmap-xxxhdpi/ic_launcher_foreground.png" ]; then
            log_info "gen_app_icon 不可用（$gen_dir），保留现有图标资源"
            return 0
        fi
        log_error "缺少 $gen_dir，且现有图标资源不完整"
        return 1
    fi
    if ! command -v go >/dev/null 2>&1; then
        log_error "缺少 go，无法生成 Android 启动图标（applications/tools/gen_app_icon）"
        return 1
    fi
    ( cd "$gen_dir" && go run . "$icon_png" "$res_dir" ) || return 1
}

build_android() {
    local output_dir="$DIST_ROOT/aarch64-linux-android/$PROFILE/zen_mobile"

    print_step "Building zen_mobile ($PROFILE)"
    check_apk_tools
    gen_android_icons || { set_app_status failed apk; exit 1; }
    log_info "Closed-source deps: aar (aarch64-linux-android), wasm ($TARGET_WASM), html"

    if [ "$PROFILE" = "release" ]; then
        if [ -z "${ZEN_ANDROID_STORE_FILE:-}" ] || [ -z "${ZEN_ANDROID_STORE_PASSWORD:-}" ] \
            || [ -z "${ZEN_ANDROID_KEY_ALIAS:-}" ] || [ -z "${ZEN_ANDROID_KEY_PASSWORD:-}" ]; then
            log_warn "APK build skipped due to missing signing configuration."
            set_app_status skipped apk
            return 0
        fi
    fi

    # Incremental build: skip if nothing changed since last build.
    # Inputs: the dist/ products this script consumes (wasm pkg + AAR) plus the
    # gradle scripts. The scripts belong there because they change the packaged
    # APK (asset sync, signing, output naming) without touching anything under
    # app/src -- a source-only gate is blind to them.
    # docs/ and LICENSE.md are already checked by the HTML build step.
    # Exclude app/src/main/assets: syncZenAssets writes there during the build
    # and cleanupZenSyncedAssets deletes files afterward, which would otherwise
    # always make app/src appear newer than the APK, defeating incremental builds.
    if ! need_rebuild --exclude "$ANDROID_DIR/zen_mobile/app/src/main/assets" \
        --snap "apk_src_$PROFILE" \
        "$output_dir/zen_mobile_universal.apk" \
        "$ANDROID_WEB_DIR" \
        "$SCRIPT_DIR/$VERSION_FILE" \
        "$DESKTOP_CORE_WEB_DIR" \
        "$ANDROID_DIR/zen_mobile/app/src" \
        "$ANDROID_DIR/zen_mobile/app/build.gradle" \
        "$ANDROID_DIR/zen_mobile/build.gradle" \
        "$ANDROID_DIR/zen_mobile/settings.gradle" \
        "$ANDROID_DIR/zen_mobile/gradle.properties" \
        "$DIST_ROOT/$TARGET_WASM/$PROFILE/pkg" \
        "$DIST_ROOT/common/$LIC_HTML" \
        "$DIST_ROOT/common/$LIC_JS" \
        "$DIST_ROOT/common/$ZEN_ERR_JS" \
        "$DIST_ROOT/common/$PRICE_TOLERANCE_JS" \
        "$DIST_ROOT/aarch64-linux-android/$PROFILE/zen_android_api.aar"; then
        log_info "Skipping APK (up-to-date)"
        set_app_status skipped apk
        return 0
    fi

    if ! bash "$ANDROID_DIR/build_android.sh" "$PROFILE" "$output_dir"; then
        set_app_status failed apk
        exit 1
    fi

    snap_update "apk_src_$PROFILE" \
        --exclude "$ANDROID_DIR/zen_mobile/app/src/main/assets" \
        "$ANDROID_WEB_DIR" \
        "$SCRIPT_DIR/$VERSION_FILE" \
        "$DESKTOP_CORE_WEB_DIR" \
        "$ANDROID_DIR/zen_mobile/app/src" \
        "$ANDROID_DIR/zen_mobile/app/build.gradle" \
        "$ANDROID_DIR/zen_mobile/build.gradle" \
        "$ANDROID_DIR/zen_mobile/settings.gradle" \
        "$ANDROID_DIR/zen_mobile/gradle.properties" \
        "$DIST_ROOT/$TARGET_WASM/$PROFILE/pkg" \
        "$DIST_ROOT/common/$LIC_HTML" \
        "$DIST_ROOT/common/$LIC_JS" \
        "$DIST_ROOT/common/$ZEN_ERR_JS" \
        "$DIST_ROOT/common/$PRICE_TOLERANCE_JS" \
        "$DIST_ROOT/aarch64-linux-android/$PROFILE/zen_android_api.aar"

    set_app_status built apk
}

# ==================== Clean Mode ====================

do_clean() {
    print_step "Cleaning Application Artifacts"
    # Only remove final packaged outputs (zen_desktop/zen_replay/zen_mobile
    # under each target's release/ or debug/). Preserves pre-built
    # pre-built assets (wasm pkg, common/, helper, tdx dll, aar) which are
    # tracked in git and required as build inputs.
    if [ -d "$DIST_ROOT" ]; then
        for target_dir in "$DIST_ROOT"/*; do
            [ -d "$target_dir" ] || continue
            rm -rf \
                "$target_dir/release/zen_mobile" \
                "$target_dir/debug/zen_mobile" \
                "$target_dir/release/zen_desktop" \
                "$target_dir/debug/zen_desktop" \
                "$target_dir/release/zen_replay" \
                "$target_dir/debug/zen_replay" 2>/dev/null || true
        done
    fi
    # Gradle / Android 中间产物（regenerable，从未入库）
    rm -rf \
        "$ANDROID_DIR/zen_mobile/app/build" \
        "$ANDROID_DIR/zen_mobile/build" \
        "$ANDROID_DIR/zen_mobile/.gradle" \
        "$ANDROID_DIR/zen_mobile/.kotlin" \
        "$ANDROID_DIR/zen_mobile/.idea" 2>/dev/null || true
    cleanup_desktop_staging
    cleanup_replay_staging
    # Clear incremental build state so clean+rebuild shows correct summary
    rm -f "$APP_STATUS_DIR/zen_app_status_"*.txt 2>/dev/null || true
    rm -rf "$SNAP_ROOT" 2>/dev/null || true
    log_info "Application artifacts cleaned."
}

# ==================== Summary ====================

check_and_print() {
    local lbl="$1"
    local pth="$2"
    local stkey="$3"
    if [[ ! -e "$pth" ]]; then
        echo -e "  ${lbl}: ${RED}[FAILED]${NC}"
        return
    fi
    if [[ -n "$stkey" ]]; then
        local stfile="${TMPDIR:-/tmp}/zen_app_status_${stkey}_${PROFILE}.txt"
        if [[ -f "$stfile" ]]; then
            local result
            result=$(sed -n 's/^result=//p' "$stfile" 2>/dev/null)
            if [[ "$result" == "skipped" ]]; then
                echo "  ${lbl}: [UP-TO-DATE] ($pth)"
                return
            fi
            if [[ "$result" == "failed" ]]; then
                echo -e "  ${lbl}: ${RED}[FAILED]${NC}"
                return
            fi
        fi
    fi
    echo -e "  ${lbl}: ${GREEN}[OK]${NC} $pth"
}

show_summary() {
    local desktop_target="$NATIVE_TARGET"
    local desktop_name

    [[ "$OS_TYPE" == MINGW* || "$OS_TYPE" == MSYS* || "$OS_TYPE" == CYGWIN* ]] && desktop_target="$TARGET_X86_64"
    desktop_name="$(desktop_binary_name "$desktop_target")"

    echo ""
    echo -e "${CYAN}============================================================${NC}"
    echo -e "  BUILD SUMMARY (${MODE}, ${PROFILE})"
    echo -e "${CYAN}============================================================${NC}"

    case "$MODE" in
    desktop)
        check_and_print "Desktop" "$(desktop_output_dir "$desktop_target")/$desktop_name" desktop
        ;;
    replay)
        local replay_target="$NATIVE_TARGET"
        local replay_name
        [[ "$OS_TYPE" == MINGW* || "$OS_TYPE" == MSYS* || "$OS_TYPE" == CYGWIN* ]] && replay_target="$TARGET_X86_64"
        replay_name="$(replay_binary_name "$replay_target")"
        check_and_print "Replay" "$(replay_output_dir "$replay_target")/$replay_name" replay
        ;;
    apk)
        if [ -z "${ZEN_ANDROID_STORE_FILE:-}" ] || [ -z "${ZEN_ANDROID_STORE_PASSWORD:-}" ] \
            || [ -z "${ZEN_ANDROID_KEY_ALIAS:-}" ] || [ -z "${ZEN_ANDROID_KEY_PASSWORD:-}" ]; then
            echo "  Android:  skipped (missing signing configuration)"
        else
            check_and_print "Android" "$DIST_ROOT/aarch64-linux-android/$PROFILE/zen_mobile/zen_mobile_universal.apk" apk
        fi
        ;;
    all)
        check_and_print "Desktop" "$(desktop_output_dir "$desktop_target")/$desktop_name" desktop
        local replay_target="$NATIVE_TARGET"
        local replay_name
        [[ "$OS_TYPE" == MINGW* || "$OS_TYPE" == MSYS* || "$OS_TYPE" == CYGWIN* ]] && replay_target="$TARGET_X86_64"
        replay_name="$(replay_binary_name "$replay_target")"
        check_and_print "Replay" "$(replay_output_dir "$replay_target")/$replay_name" replay
        if [ -z "${ZEN_ANDROID_STORE_FILE:-}" ] || [ -z "${ZEN_ANDROID_STORE_PASSWORD:-}" ] \
            || [ -z "${ZEN_ANDROID_KEY_ALIAS:-}" ] || [ -z "${ZEN_ANDROID_KEY_PASSWORD:-}" ]; then
            echo "  Android:  skipped (missing signing configuration)"
        else
            check_and_print "Android" "$DIST_ROOT/aarch64-linux-android/$PROFILE/zen_mobile/zen_mobile_universal.apk" apk
        fi
        ;;
    esac
    echo -e "${CYAN}============================================================${NC}"
}

# ==================== README Rendering ====================

resize_image_for_readme() {
    local src="$1"
    local dst="$2"
    local width="$3"

    sips -z "$width" "$width" "$src" --out "$dst" >/dev/null 2>&1 || {
        cp "$src" "$dst"
    }
}

# Sync RELEASE.md content into README.md download section before rendering.
# Logic: if RELEASE.md exists, replace everything from the heading
# "## 禅中看缠..." through the next "## " heading with RELEASE.md content.
# If RELEASE.md doesn't exist, README.md is left untouched.
sync_release_to_readme() {
    local app_dir="$1"
    local readme_file="$app_dir/README.md"
    local release_file="$app_dir/RELEASE.md"

    # If RELEASE.md doesn't exist, keep README.md unchanged
    if [ ! -f "$release_file" ]; then
        return 0
    fi

    # README.md must exist
    if [ ! -f "$readme_file" ]; then
        return 0
    fi

    log_info "README.md: merging RELEASE.md download section before render"

    # Find the download section heading: the H2 "## 禅中看缠..."
    local heading_line
    heading_line=$(grep -n '^## 禅中看缠' "$readme_file" | head -1 | cut -d: -f1)

    if [ -z "$heading_line" ]; then
        log_warn "README.md: heading '## 禅中看缠' not found, skipping RELEASE.md sync"
        return 0
    fi

    # Find the end marker: the screenshot section that follows the download
    # section. Prefer that anchor over the generic "next H2" so that a README
    # that accumulated duplicate download blocks (older sync inserted a whole
    # copy on every run) is always collapsed back to one, even if another H2
    # happens to sit between the copies. Fall back to the next H2 when the
    # screenshot section is absent.
    local next_heading_line
    next_heading_line=$(awk -v start="$heading_line" 'NR > start && /^## 软件截图/ {print NR; exit}' "$readme_file")
    if [ -z "$next_heading_line" ]; then
        next_heading_line=$(awk -v start="$heading_line" 'NR > start && /^## / {print NR; exit}' "$readme_file")
    fi

    # Build merged file: front (1..heading-1) + RELEASE.md + remaining sections (next..EOF).
    # The download section [heading .. next heading - 1] is replaced wholesale and
    # nothing is inserted before the heading, so re-running with an unchanged
    # RELEASE.md reproduces the file byte for byte (no blank-line drift).
    local tmp_file="$app_dir/.README_merged.tmp"
    head -n $((heading_line - 1)) "$readme_file" > "$tmp_file"
    cat "$release_file" >> "$tmp_file"
    printf '\n' >> "$tmp_file"
    if [ -n "$next_heading_line" ]; then
        tail -n "+$next_heading_line" "$readme_file" >> "$tmp_file"
    fi

    # Only overwrite if content actually changed (avoids touching mtime/git diff when RELEASE.md is unchanged).
    # Compare with line-ending normalization: strip CR so CRLF vs LF is not a
    # difference. cmp on the normalized streams avoids depending on a hash tool.
    if cmp -s <(tr -d '\r' < "$tmp_file") <(tr -d '\r' < "$readme_file"); then
        rm -f "$tmp_file"
        return 0
    fi

    log_info "README.md: download section updated from RELEASE.md"
    mv "$tmp_file" "$readme_file"
}

image_to_data_uri() {
    local file="$1"
    local mime
    case "${file##*.}" in
        png) mime="image/png" ;;
        jpg|jpeg) mime="image/jpeg" ;;
        gif) mime="image/gif" ;;
        webp) mime="image/webp" ;;
        *) mime="application/octet-stream" ;;
    esac
    echo "data:$mime;base64,$(base64 -i "$file")"
}

# Renderer-version stamp: content (and therefore mtime) advances only when the
# installed pandoc changes, so a toolchain upgrade cannot hide from a source-only
# gate. Same helper as src/build.sh; the two scripts do not share code.
update_pandoc_stamp() {
    local stamp="$1" ver
    mkdir -p "$(dirname "$stamp")"
    ver="$(pandoc --version 2>/dev/null | head -1 | awk '{print $2}')"
    [[ -z "$ver" ]] && ver="absent"
    if [[ ! -f "$stamp" ]] || [[ "$(cat "$stamp" 2>/dev/null)" != "$ver" ]]; then
        printf '%s\n' "$ver" > "$stamp"
    fi
}

# README 在 zip 包内的中文别名由根 build.sh 的 README_HTML_ZIP 定义。
# 渲染产物 README.html 是 ASCII,与 manual.html 同款;zip 拷贝时改名由根脚本做。

render_readme() {
    local readme_src="$SCRIPT_DIR/$README_MD"
    # 渲染产物放到 dist/common/ (ASCII, 与 manual.html 同款),
    # 根 build.sh 的 do_all_zip 再从 common 取一次拷成中文别名进 zip
    # (而不是对每个平台+组件都从 applications/README.html 取一份拷贝)。
    local readme_dst="$DIST_ROOT/common/$README_HTML"
    local readme_css="$SCRIPT_DIR/$README_CSS"
    local tmp_dir="$SCRIPT_DIR/_tmp_inline_imgs"

    if [ ! -f "$readme_src" ]; then
        log_warn "$README_MD not found, skipping readme render"
        return
    fi

    # Sync RELEASE.md into README.md download section before rendering
    sync_release_to_readme "$SCRIPT_DIR"

    # Duplicate-guard for the download section. An older sync implementation
    # inserted RELEASE.md before the heading on every run, so README.md
    # accumulated one extra copy of the whole download block per build. The
    # APK link line appears exactly once per download section and nowhere else
    # in README.md, so its count is the section count. Fail the build instead
    # of shipping a README whose download links repeat.
    local dup_copies
    dup_copies=$(grep -c 'apk_aarch64-linux-android' "$readme_src" || true)
    if [ "${dup_copies:-0}" -ne 1 ]; then
        log_error "README.md: download section duplicated - found ${dup_copies} copies, expected 1"
        log_error "README.md: keep exactly one download section in README.md and RELEASE.md"
        exit 1
    fi

    if ! command_exists pandoc; then
        log_warn "pandoc not found, skipping readme render"
        return
    fi

    # The renderer version changes no source byte, so the mtime gate below cannot see
    # a pandoc upgrade on its own. The stamp's mtime advances only when the version
    # changes (same class as the JDK/Go/NDK lesson in AGENTS.md).
    local pandoc_stamp="$SNAP_ROOT/pandoc_version.txt"
    update_pandoc_stamp "$pandoc_stamp"

    # Skip render if README.html is already newer than README.md. The stylesheet
    # and the screenshots are inlined into the output, so a CSS-only or
    # screenshot-only change must also trigger a re-render: require the HTML to
    # be newer than README.css and than every file under 软件截图/.
    local newest_shot="" shot
    for shot in "$SCRIPT_DIR"/软件截图/**/*.{png,jpg,jpeg}; do
        [[ -f "$shot" ]] || continue
        if [[ -z "$newest_shot" || "$shot" -nt "$newest_shot" ]]; then
            newest_shot="$shot"
        fi
    done
    if [ -f "$readme_dst" ] && [ -f "$readme_src" ]; then
        if [ "$readme_dst" -nt "$readme_src" ] && [ "$readme_dst" -nt "$readme_css" ] \
            && [ "$readme_dst" -nt "$pandoc_stamp" ] \
            && { [ -z "$newest_shot" ] || [ "$readme_dst" -nt "$newest_shot" ]; }; then
            log_info "$README_HTML: up-to-date"
            return
        fi
    fi

    log_info "Rendering $README_MD → $README_HTML..."

    rm -rf "$tmp_dir"
    mkdir -p "$tmp_dir"

    # Build image data URI replacements. Process all images in qrcode/ (QR codes)
    # and 软件截图/ (screenshots used as raw HTML <img> in README.md, which
    # pandoc's --self-contained won't inline because they are not Markdown images).
    local -a img_replace_srcs=()
    local -a img_replace_dsts=()
    local img abs_uri
    for img in "$SCRIPT_DIR/qrcode/alipay.png" "$SCRIPT_DIR/qrcode/qq.png"; do
        [[ -f "$img" ]] || continue
        resize_image_for_readme "$img" "$tmp_dir/$(basename "$img")" 100
        abs_uri="$(image_to_data_uri "$tmp_dir/$(basename "$img")")"
        img_replace_srcs+=("${img#$SCRIPT_DIR/}")
        img_replace_dsts+=("$abs_uri")
    done
    for img in "$SCRIPT_DIR"/软件截图/**/*.{png,jpg,jpeg}; do
        [[ -f "$img" ]] || continue
        local rel="${img#$SCRIPT_DIR/}"
        local out="$tmp_dir/screenshots/$(basename "$img")"
        mkdir -p "$tmp_dir/screenshots"
        cp "$img" "$out"
        abs_uri="$(image_to_data_uri "$out")"
        img_replace_srcs+=("$rel")
        img_replace_dsts+=("$abs_uri")
    done

    # Render to a temp file first so README.html is only replaced when the
    # rendered bytes actually differ (keeps mtime/git diff stable).
    local tmp_html="$tmp_dir/$README_HTML"
    pandoc -s --self-contained --resource-path="$SCRIPT_DIR:.." --css="$readme_css" -o "$tmp_html" "$readme_src" 2>/dev/null || {
        log_warn "Failed to render $README_HTML"
        rm -rf "$tmp_dir"
        return
    }

    # Replace image src paths with base64 data URIs (matches build.bat behavior).
    # The replacements go through a mapping file instead of the command line:
    # a screenshot is >1MB once base64-encoded, which blows past macOS' ARG_MAX
    # (~1MB) and made an earlier per-image `perl -e` call fail with
    # "argument list too long", leaving those <img> tags pointing at the
    # relative 软件截图/ paths (i.e. broken images in the standalone HTML).
    # The mapping file also protects regex metacharacters (e.g. '.') in the
    # paths, since the lookup is done on the literal string instead of a regex.
    local img_map="$tmp_dir/image_map.tsv"
    : > "$img_map"
    for i in "${!img_replace_srcs[@]}"; do
        printf '%s\t%s\n' "${img_replace_srcs[$i]}" "${img_replace_dsts[$i]}" >> "$img_map"
    done
    perl - "$tmp_html" "$img_map" <<'PERL'
use strict;
use warnings;

my ($html_file, $map_file) = @ARGV;

my %uri;
open(my $map_fh, '<', $map_file) or die "open $map_file: $!";
while (my $line = <$map_fh>) {
    chomp $line;
    my ($src, $dst) = split /\t/, $line, 2;
    next unless defined $dst;
    $uri{$src} = $dst;
}
close $map_fh;

open(my $in_fh, '<', $html_file) or die "open $html_file: $!";
local $/;
my $html = <$in_fh>;
close $in_fh;

for my $src (keys %uri) {
    my $quoted = quotemeta($src);
    $html =~ s{src="$quoted"}{src="$uri{$src}"}g;
}

open(my $out_fh, '>', $html_file) or die "write $html_file: $!";
print {$out_fh} $html;
close $out_fh;
PERL

    # Only replace README.html when its byte content actually changed.
    if [ -f "$readme_dst" ] && cmp -s "$tmp_html" "$readme_dst"; then
        rm -rf "$tmp_dir"
        log_info "$README_HTML: up-to-date"
        return
    fi

    mv "$tmp_html" "$readme_dst"
    rm -rf "$tmp_dir"
    log_info "$README_HTML: $readme_dst"
}

# ==================== Main Dispatch ====================

# Fix cross-OS ownership (Windows builds create root-owned files on macOS).
ensure_st_writable || exit 1

case "$MODE" in
    desktop|replay|apk|all)
        # Always render readme FIRST for any build mode
        # This ensures README.html is fresh when called from root build.sh
        render_readme
        ;;
esac

case "$MODE" in
    desktop)
        build_desktop
        cleanup_desktop_staging
        update_app_dir_snapshot "desktop_$PROFILE" "$DESKTOP_APP_DIR"
        ;;
    replay)
        build_replay
        cleanup_replay_staging
        update_app_dir_snapshot "replay_$PROFILE" "$REPLAY_APP_DIR"
        ;;
    apk)
        build_android
        ;;
    all)
        build_desktop
        cleanup_desktop_staging
        update_app_dir_snapshot "desktop_$PROFILE" "$DESKTOP_APP_DIR"
        build_replay
        cleanup_replay_staging
        update_app_dir_snapshot "replay_$PROFILE" "$REPLAY_APP_DIR"
        build_android
        ;;
    clean)
        do_clean
        ;;
esac

if [[ "$MODE" != "clean" ]] && [[ "$QUIET" != "1" ]]; then
    show_summary
fi
