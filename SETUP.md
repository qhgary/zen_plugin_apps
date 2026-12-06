# 开源应用构建指南 (SETUP.md)

本指南说明如何在 `applications/` 目录下构建开源应用组件（桌面版、回测工具、Android APK）。

## 1. 核心架构：开源代码与预置组件

本项目由可自建的开源代码和随发行包提供的预置二进制组件构成：

- **开源代码**: 桌面版（`zen_desktop/`）、回测工具（`zen_replay/`）、Android 客户端（`android/`）的前端界面与后端逻辑，以及第三方开源组件（如 `HQChart`）。
- **预置组件**（`dist/` 目录下）：由发行包提供的二进制依赖，不能删除。仅含 `applications/` 的开源发行包内无法重新生成这些组件；完整开发仓库（含 `src/`）可用根目录 `build.sh` 的对应模式重建。

---

## 2. 前置环境要求

| 组件 | 要求 | 验证命令 | 用途 |
|:---:|:---:|:---:|:---|
| **Go** | 最新稳定版 | `go version` | 构建桌面版和回测工具 |
| **Java JDK** | 17+ | `java -version` | 构建 Android APK |
| **Android SDK** | 已安装 | — | 构建 Android APK |
| **Android NDK** | 不需要 | — | 原生库随 `zen_android_api.aar` 预置，不参与编译 |
| **Gradle** | 无需全局安装 | — | 项目自带 Gradle Wrapper |

> **注意**: `applications/` 的构建无需 Rust 工具链；`build.sh` 仅构建开源部分，预置组件已随发行包放在 `dist/` 目录中。
> `build.sh` **不负责生成** `dist/` 里的这些预置组件：缺任何一个都会导致构建失败或成品不可用，请保持发行包中的 `dist/` 目录完整。若你拿到的是完整开发仓库（含 `src/`），可用 `src/build.sh` 重建 wasm pkg、auth helper、aar 等组件；只有 `applications/` 的发行包缺失组件时，请从发行包补齐 `dist/`，不要在本目录里找重建命令。

### 本地构建材料（`.env.build`，已 gitignore）

两类构建者私有配置合并为一份本地文件，严禁提交：

- **Android 签名**：仅 release APK 需要；未配置时 APK 构建自动跳过。
- **wasm 资产密钥**：仅 release 桌面版 / 回测工具需要；缺失时构建 fail-fast（见下文「wasm 资产密钥」小节）。

`applications/build.sh` 直接读取 `ZEN_ANDROID_*` / `ZEN_WASM_ASSET_KEY` 环境变量，**不会自动加载任何 env 文件**；需自行创建该文件并加载到当前 shell。

**macOS / Linux（bash / zsh）**：在 `applications/` 下创建 `.env.build`，格式如下（keystore 与本文件放在同一目录时自动定位；也可把 `ZEN_ANDROID_STORE_FILE` 改成显式路径）：

```bash
# ---- Android 签名 ----
if [ -n "${ZSH_VERSION:-}" ]; then
    _zen_env_src="${(%):-%N}"
else
    _zen_env_src="${BASH_SOURCE[0]:-$0}"
fi
if [ -n "$_zen_env_src" ]; then
    _zen_env_dir="$(cd "$(dirname "$_zen_env_src")" 2>/dev/null && pwd)"
else
    _zen_env_dir=""
fi
export ZEN_ANDROID_STORE_FILE="${ZEN_ANDROID_STORE_FILE:-$_zen_env_dir/zen_release.keystore}"
unset _zen_env_src _zen_env_dir

export ZEN_ANDROID_STORE_PASSWORD="..."
export ZEN_ANDROID_KEY_ALIAS="zen_release"
export ZEN_ANDROID_KEY_PASSWORD="..."

# ---- wasm 资产密钥（release desktop / replay；apk / debug 不需要）----
# export ZEN_WASM_ASSET_KEY=<64 位 hex，见下文「wasm 资产密钥」>
```

创建后 `chmod 600 .env.build`，构建前 `source .env.build`。

**Windows**：创建 `.env.build.bat`，格式如下，构建前在同一 shell 中 `call .env.build.bat` 再运行 `build.bat`：

```bat
if not defined ZEN_ANDROID_STORE_FILE set "ZEN_ANDROID_STORE_FILE=%~dp0zen_release.keystore"
set "ZEN_ANDROID_STORE_PASSWORD=..."
set "ZEN_ANDROID_KEY_ALIAS=zen_release"
set "ZEN_ANDROID_KEY_PASSWORD=..."
REM set "ZEN_WASM_ASSET_KEY=<64 位 hex，见下文>"
```

也可以不建文件、直接在当前 shell 临时导出（仅签名时）：

```
export ZEN_ANDROID_STORE_FILE=/path/to/keystore.jks
export ZEN_ANDROID_STORE_PASSWORD=xxxx
export ZEN_ANDROID_KEY_ALIAS=xxxx
export ZEN_ANDROID_KEY_PASSWORD=xxxx
```

未设置签名变量时，release APK 构建会被跳过（日志提示 "missing signing configuration"）；debug 构建无需签名配置。

---

## 3. 预置依赖说明

`dist/` 目录下的预置组件是编译所必需的依赖，不能删除。构建前请确认以下文件存在（缺任何一个都无法得到可用成品；只有一份例外，见下）：

- `dist/wasm32-unknown-unknown/release/pkg/` — 界面加载所需的分析模块（`tdx_zen.js` + `tdx_zen_bg.wasm`），随发行包预构建提供；debug 构建还需要 `dist/wasm32-unknown-unknown/debug/pkg/`，发行包通常只带 release，若只有 release 请用 release 配置构建
- `dist/common/` — 公共资源（`license_agreement.html`、`license_agreement.js`、`manual.html`、`zen_error_codes.js` 等），随发行包预构建提供
- `dist/common/helper_pubkeys.env` — 桌面版/回测工具在构建期需要读取的配套材料，随发行包提供，请勿删除或改动。
- `dist/<target>/release/` — 对应平台的 `zen_auth_helper(.exe)` 预置二进制，随发行包提供（成品运行时会用到）
- `dist/aarch64-linux-android/release/` — Android 预置库 `zen_android_api.aar`（构建 APK 需要）

> 构建报 `Missing ...` 这类错误时：这些预置组件不在 `applications/build.sh` 的生成范围内。若你只有 `applications/` 发行包，正确出路是从发行包补齐 `dist/`（换一份完整的 `dist/`，或重新下载对应平台的发行包解压覆盖）；完整开发仓库可改用 `src/build.sh` 生成。

构建前可以这样自检（桌面版/回测工具需前三条 + 对应平台的 `release/` 目录；构建 APK 时还需 `dist/aarch64-linux-android/release/zen_android_api.aar`。`<target>` 换成你本机的目标平台目录名，例如 `aarch64-apple-darwin`、`x86_64-pc-windows-msvc`）：

```bash
ls dist/common/helper_pubkeys.env \
   dist/common/license_agreement.html \
   dist/wasm32-unknown-unknown/release/pkg \
   dist/<target>/release/
```

### wasm 资产密钥（release 桌面版 / 回测工具必需）

release 分发的 wasm 包（`dist/wasm32-unknown-unknown/release/pkg/`）在封装时已是密文（`ZENWASM1` 头，AES-256-GCM），宿主二进制需要同一把资产密钥才能在运行时解密。该密钥**不随开源仓库分发**：`dist/**/wasm_asset_key.hex` 已被 .gitignore 排除（它能把同批封装的 wasm 直接解开）。构建 release 桌面版 / 回测工具前，请任选一种方式提供：

1. **放入 dist**：完整开发仓库运行 `src/build.sh` 生成 wasm 产物时，hex 会写到 `dist/wasm32-unknown-unknown/<profile>/wasm_asset_key.hex`；把该文件拷到 applications 副本的同名位置即可。
2. **追加到 `.env.build`（已 gitignore，与 Android 签名同一文件）**：把 hex 以 `export ZEN_WASM_ASSET_KEY=<hex>` 追加到本目录 `.env.build`（Windows 用 `set "ZEN_WASM_ASSET_KEY=<hex>"`，存为 `.env.build.bat`），构建前 `source .env.build`（Windows `call .env.build.bat`），脚本经该环境变量读取注入；文件格式见上文「本地构建材料」。

> 密钥按包版本派生，**必须与随包的 sealed wasm pkg 同批同版本**（同一次 `src/build.sh` 产出的 pkg 与 hex 天然配对）；不匹配不会在构建期报错，要到运行时请求 wasm 才失败（`wasm asset/key mismatch`）。
>
> APK 构建不需要该密钥：解密逻辑与密钥已打包进闭源预置组件 `zen_android_api.aar`。debug 构建不封装 wasm，也不需要密钥（但需要 `dist/wasm32-unknown-unknown/debug/pkg/`，发行包通常不含，见上文说明）。

---

## 4. 构建脚本使用说明

构建脚本位于本目录下（`applications/build.sh` / `applications/build.bat`）。

### 构建模式

| 模式 | 说明 |
|:---:|:---|
| `all` | **默认**。构建桌面版 + 回测工具 + Android APK（release 下未配置 `ZEN_ANDROID_*` 签名变量时 APK 会跳过，见第 2 节） |
| `desktop` | 仅构建桌面版（zen_desktop） |
| `replay` | 仅构建回测工具（zen_replay） |
| `apk` | 仅构建 Android APK（zen_mobile） |
| `clean` | 清理所有构建产物 |
| `help` | 显示帮助信息 |

### 构建配置

| 配置 | 说明 |
|:---:|:---|
| `release` | **默认**。Release 构建（优化，无日志） |
| `debug` | Debug 构建（含日志输出） |

> `debug` 构建会读取 `dist/wasm32-unknown-unknown/debug/pkg/`；发行包通常只带 release 版 pkg，缺少时请改用 release 配置。

### Windows (`build.bat`)

```cmd
cd applications
build.bat                    :: 默认：构建全部 (release)
build.bat all                :: 同上
build.bat desktop            :: 仅构建桌面版
build.bat replay             :: 仅构建回测工具
build.bat apk                :: 仅构建 Android APK
build.bat clean              :: 清理构建产物
build.bat all debug          :: debug 模式构建全部
```

### Unix/macOS (`build.sh`)

```bash
cd applications
./build.sh                   # 默认：构建全部 (release)
./build.sh all               # 同上
./build.sh desktop           # 仅构建桌面版
./build.sh replay            # 仅构建回测工具
./build.sh apk               # 仅构建 Android APK
./build.sh clean             # 清理构建产物
./build.sh all debug         # debug 模式构建全部
```

---

## 5. 构建产物输出路径

构建完成后，产物位于 `applications/dist/` 目录下（下表路径均相对 `applications/` 目录）：

| 产物 | 路径 |
|:---|:---|
| macOS 桌面版 | `dist/aarch64-apple-darwin/release/zen_desktop/zen_desktop` |
| macOS 回测工具 | `dist/aarch64-apple-darwin/release/zen_replay/zen_replay` |
| Windows 桌面版 | `dist/x86_64-pc-windows-msvc/release/zen_desktop/zen_desktop.exe` |
| Windows 回测工具 | `dist/x86_64-pc-windows-msvc/release/zen_replay/zen_replay.exe` |
| Android APK | `dist/aarch64-linux-android/release/zen_mobile/zen_mobile_universal.apk` |

> `dist/aarch64-linux-android/release/zen_android_api.aar` 是发行包预置的**构建输入**（APK 构建直接消费，见第 3 节），不是 `build.sh` 的产物；`clean` 也不会删除它。
>
> 其他平台按本机目标三元组落目录：macOS Intel 为 `x86_64-apple-darwin`，Linux 为 `x86_64-unknown-linux-gnu`，目录结构一致（`<target>/<profile>/zen_desktop` 或 `zen_replay`）。
