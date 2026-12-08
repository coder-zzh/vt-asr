#!/bin/bash
# 自检脚本：启动服务、发一次识别请求、打印内存。
#
# 需要：
#   VT_MODEL_PATH / VT_TOKENS_PATH  模型与 tokens 路径
#   VT_TEST_WAV                     可选，一个 16kHz 单声道 wav；不给就只测服务和热词
set -e

SOCK="${VT_LISTEN:-/tmp/vt_asr.sock}"
SERVER="./vt-asr-server"
LOG="${VT_LOG:-/tmp/vt_asr_server.log}"

cleanup() {
    echo "[test] 清理..."
    kill $PID 2>/dev/null || true
    wait $PID 2>/dev/null || true
    rm -f "$SOCK"
}
trap cleanup EXIT

if [ ! -x "$SERVER" ]; then
    echo "[test] 找不到 $SERVER，先运行 make build"
    exit 1
fi
if [ -z "$VT_MODEL_PATH" ] || [ -z "$VT_TOKENS_PATH" ]; then
    echo "[test] 请设置 VT_MODEL_PATH 和 VT_TOKENS_PATH"
    exit 1
fi

echo "[test] 热词纠错自检"
OUT=$("$SERVER" --fix-text "giub 和 cloopencode 和 claude code" 2>/dev/null)
echo "[test] 纠错结果: $OUT"
case "$OUT" in
    *"GitHub"*) ;;
    *) echo "[test] 失败: giub 未纠正"; exit 1 ;;
esac

echo "[test] 启动 server..."
rm -f "$SOCK" "$LOG"
"$SERVER" > /dev/null 2>&1 &
PID=$!
echo "[test] PID=$PID"

for i in $(seq 1 20); do
    if [ -S "$SOCK" ]; then
        echo "[test] Socket 就绪 (${i}00ms)"
        break
    fi
    sleep 0.5
done

if [ ! -S "$SOCK" ]; then
    echo "[test] ERROR: Socket 超时"
    tail -5 "$LOG"
    exit 1
fi

echo "[test] 模型加载后内存:"
grep -E "^(VmRSS|VmSize|VmSwap)" /proc/$PID/status

if [ -n "$VT_TEST_WAV" ]; then
    if [ ! -f "$VT_TEST_WAV" ]; then
        echo "[test] 测试音频不存在: $VT_TEST_WAV"
        exit 1
    fi
    echo "[test] 识别 $VT_TEST_WAV"
    RESULT=$(echo "$VT_TEST_WAV" | nc -U -w 30 "$SOCK" 2>&1)
    echo "[test] 结果: $RESULT"
    if [ -z "$RESULT" ]; then
        echo "[test] 失败: 识别结果为空"
        exit 1
    fi
    echo "[test] 识别后内存:"
    grep -E "^(VmRSS|VmSize|VmSwap)" /proc/$PID/status
else
    echo "[test] 未设置 VT_TEST_WAV，跳过识别测试"
fi

echo "[test] 通过"
