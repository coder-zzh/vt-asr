# vt-asr

Offline speech-to-text server for Linux, built with Go + sherpa-onnx + SenseVoice.
本地离线语音识别服务：Unix socket 收一个 wav 路径，返回识别文本，供输入法式语音输入客户端调用。

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](#license)
[![Go Version](https://img.shields.io/badge/Go-1.23+-00ADD8.svg)](#requirements)
[![Platform](https://img.shields.io/badge/Platform-Linux-016FE0.svg)](#supported-platforms)

---

## 为什么用它

- **完全离线**：音频不出本机，不需要账号、不需要联网、没有调用费。
- **常驻低内存**：SenseVoice int8 模型加载后常驻约 370MB；Python 版同模型约 930MB。
- **长语音不卡**：2 分钟音频约 8.7 秒出结果，请求超时默认 120 秒，不会中途被杀。
- **不会越用越卡**：每 1000 次请求主动干净退出，由 systemd 拉起；另有 RSS watchdog 兜底。
- **热词纠错**：模型听错的专业术语，用一张 `hotwords.txt` 纠正，`SIGHUP` 热加载，不用重启。
- **单二进制**：一个 3.7MB 文件，除 sherpa-onnx 动态库外无运行时依赖。

## 工作方式

```
麦克风 → 采集/降噪 → 16kHz 单声道 wav
        → Unix socket 发送 wav 路径
        → vt-asr-server（CGo 调 sherpa-onnx）
        → 识别文本 + 热词纠错
        → 客户端上屏
```

协议只有一句：客户端连上 socket 后发一行 wav 绝对路径，服务端返回一段 UTF-8 文本，然后关闭连接。

```bash
echo "/path/to/audio.wav" | nc -U /tmp/vt_asr.sock
```

## 快速开始

```bash
git clone https://github.com/coder-zzh/vt-asr.git
cd vt-asr

# 1. 装 sherpa-onnx（提供 C 库和头文件）
pip install sherpa-onnx

# 2. 下载模型（约 230MB）
bash setup.sh

# 3. 构建
export SHERPA_ONNX_DIR=$(python3 -c 'import sherpa_onnx, os; print(os.path.dirname(sherpa_onnx.__file__))')
make build

# 4. 运行
export VT_MODEL_PATH=./models/sense-voice/model.int8.onnx
export VT_TOKENS_PATH=./models/sense-voice/tokens.txt
./vt-asr-server
```

`VT_MODEL_PATH` 和 `VT_TOKENS_PATH` 不设时默认读 `./models/sense-voice/`，所以从仓库根目录启动可以完全不带环境变量。

### 系统要求

- Linux 桌面（Wayland 或 X11 都可以，服务本身与显示服务器无关）
- Go 1.23+
- sherpa-onnx（`pip install sherpa-onnx` 即可拿到预编译库）
- `nc`（测试用，可选）

## 配置

全部通过环境变量，都有默认值。

- `VT_MODEL_PATH`：SenseVoice 模型，默认 `./models/sense-voice/model.int8.onnx`
- `VT_TOKENS_PATH`：tokens 文件，默认 `./models/sense-voice/tokens.txt`
- `VT_LISTEN`：Unix socket 路径，默认 `/tmp/vt_asr.sock`
- `VT_PID_FILE`：PID 文件，默认 `/tmp/vt_asr.pid`
- `VT_LOG`：日志文件，默认 `/tmp/vt_asr_server.log`
- `VT_LOG_TEXT`：是否把识别文本写进日志，默认 `1`；设 `0` 只记文件名和字数
- `VT_NUM_THREADS`：推理线程数，默认 `2`（配合 `CPUQuota=200%` 不争抢）
- `VT_EXIT_AFTER`：每 N 次请求干净退出重启，默认 `1000`
- `VT_MAX_MEMORY_MB`：RSS 上限，默认 `1536`，超了退出重启；有请求在跑时跳过检查
- `VT_REQUEST_TIMEOUT`：单次识别超时，默认 `120s`
- `VT_READ_TIMEOUT`：读请求超时，默认 `10s`（不杀进程，只关连接）
- `VT_HOTWORDS_FILE`：热词文件，默认 `./hotwords.txt`

## 热词纠错

模型对英文专有名词（GitHub、Cloudflare、一些产品名）经常听错，加规则最省事：

```
# hotwords.txt
giub => GitHub
cloud flare => Cloudflare
cf => Cloudflare
cloopencode => opencode
```

规则细节：

- 不区分大小写。
- 英文规则自动加词边界，`cf` 不会误伤 `cfd`。
- 一条规则只替换一次，替换出来的文本不会被其它规则二次改写。
- 中文规则按整词匹配，可以写 `云南仓库 => 远端仓库` 这类同音纠正。
- 改完发 `SIGHUP` 热加载，不用重启：

```bash
kill -HUP $(cat /tmp/vt_asr.pid)
```

不想起服务、只想试一条规则的效果：

```bash
./vt-asr-server --fix-text "它属一个giub的云南仓库"
# 它属一个GitHub的远端仓库
```

热词是事后字符串纠正，改的是输出，不改模型。真正听不清的音节它救不回来，这种情况换模型或放慢语速更有效。

## 性能

本机实测（8 核，int8 模型，2 线程）：

| 音频长度 | 识别耗时 |
|---|---|
| 3 秒 | 0.18s |
| 30 秒 | 1.1s |
| 120 秒 | 8.7s |

- 常驻内存：约 370MB
- 2 分钟音频解码峰值：约 1.1GB（onnxruntime 分配峰值，请求结束后回落）
- 连续请求：PID 不重启，无累积变慢
- 模型加载：约 0.9s

## systemd 用户服务

```bash
make install          # 复制 service 文件并 daemon-reload
systemctl --user enable --now vt-asr
systemctl --user status vt-asr
journalctl --user -u vt-asr -f
```

`vt-asr.service` 里建议设 `CPUQuota=200%`、`MemoryMax=2G`，与默认的 2 线程 / 1536MB watchdog 对齐。

## 测试

```bash
# 只测服务与热词
make test

# 带一次真实识别
VT_TEST_WAV=/path/to/16k-mono.wav make test
```

## 已知限制

- 模型固定为 SenseVoice int8；英文专有名词是弱项，靠 `hotwords.txt` 补，不要期待模型级提升。
- 只接受 16kHz、16bit、单声道 wav（PCM）。其它采样率请在客户端转好再发。
- 服务本身不做录音、不做降噪、不做上屏，这些在客户端。
- 长音频内存峰值约 1.1GB，机器内存小于 2GB 时建议把 `VT_MAX_MEMORY_MB` 调低并接受更频繁的重启。

## 隐私

- 音频不离开本机，服务只读本地文件路径，不联网。
- 日志默认记录识别文本（便于排查），路径在 `/tmp`下，重启即失效；不想留就把 `VT_LOG_TEXT` 设成 `0`。
- 仓库里不含模型、测试音频与任何个人路径。

## 许可

[MIT License](LICENSE)
