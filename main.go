package main

/*
#include <stdlib.h>
#include <string.h>
#include "sherpa-onnx/c-api/c-api.h"

static void zero_config(SherpaOnnxOfflineRecognizerConfig *c) {
	memset(c, 0, sizeof(*c));
}
*/
import "C"

import (
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	version = "0.2.0"

	defaultModelPath      = "./models/sense-voice/model.int8.onnx"
	defaultTokensPath     = "./models/sense-voice/tokens.txt"
	defaultListenAddr     = "/tmp/vt_asr.sock"
	defaultPidFile        = "/tmp/vt_asr.pid"
	defaultLogPath        = "/tmp/vt_asr_server.log"
	defaultExitAfter      = 1000
	defaultMaxMemoryMB    = 1536
	defaultNumThreads     = 2
	defaultRequestTimeout = 120 * time.Second
	defaultReadTimeout    = 10 * time.Second
	defaultHotwordsFile   = "./hotwords.txt"
	defaultLogText        = 1
)

var (
	modelPath      = envString("VT_MODEL_PATH", defaultModelPath)
	tokensPath     = envString("VT_TOKENS_PATH", defaultTokensPath)
	listenAddr     = envString("VT_LISTEN", defaultListenAddr)
	pidFile        = envString("VT_PID_FILE", defaultPidFile)
	exitAfter      = envInt("VT_EXIT_AFTER", defaultExitAfter)
	maxMemoryMB    = envInt("VT_MAX_MEMORY_MB", defaultMaxMemoryMB)
	numThreads     = envInt("VT_NUM_THREADS", defaultNumThreads)
	requestTimeout = envDuration("VT_REQUEST_TIMEOUT", defaultRequestTimeout)
	readTimeout    = envDuration("VT_READ_TIMEOUT", defaultReadTimeout)
	hotwordsFile   = envString("VT_HOTWORDS_FILE", defaultHotwordsFile)
	logText        = envBool("VT_LOG_TEXT", true)
)

var (
	recognizer     *C.SherpaOnnxOfflineRecognizer
	logger         *log.Logger
	logFile        *os.File
	reqCounter     int64
	activeRequests int64
	mu             sync.Mutex
)

type correction struct {
	wrong string
	right string
}

var (
	corrections []correction
	correctRe   *regexp.Regexp
	correctMap  map[string]string
	corrMu      sync.RWMutex
)

func envString(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func envDuration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return def
	}
	return d
}

func envBool(key string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "":
		return def
	case "0", "false", "no", "off":
		return false
	case "1", "true", "yes", "on":
		return true
	}
	return def
}

func initLog() {
	path := envString("VT_LOG", defaultLogPath)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		// 日志写不进去不该拖垮服务，退回标准错误。
		logger = log.New(os.Stderr, "", 0)
		return
	}
	logFile = f
	logger = log.New(f, "", 0)
}

func initLogStderr() {
	logger = log.New(os.Stderr, "", 0)
}

func dbg(args ...interface{}) {
	prefix := time.Now().Format("15:04:05") + " "
	msg := fmt.Sprint(args...)
	logger.Println(prefix + msg)
}

func cleanup() {
	os.Remove(listenAddr)
	os.Remove(pidFile)
	if recognizer != nil {
		C.SherpaOnnxDestroyOfflineRecognizer(recognizer)
		recognizer = nil
	}
	if logFile != nil {
		logFile.Close()
	}
}

func killOldInstance() {
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return
	}
	oldPid := strings.TrimSpace(string(data))
	if oldPid == "" {
		return
	}
	pid, err := strconv.Atoi(oldPid)
	if err != nil {
		return
	}
	err = syscall.Kill(pid, 0)
	if err != nil {
		return
	}
	dbg("发现旧进程 PID=", pid, "，发送 SIGTERM")
	syscall.Kill(pid, syscall.SIGTERM)
	for i := 0; i < 10; i++ {
		time.Sleep(500 * time.Millisecond)
		err = syscall.Kill(pid, 0)
		if err != nil {
			dbg("旧进程已退出")
			return
		}
	}
	dbg("旧进程未响应，发送 SIGKILL")
	syscall.Kill(pid, syscall.SIGKILL)
	time.Sleep(500 * time.Millisecond)
}

func writePidFile() {
	os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0644)
}

func currentRSSMB() int {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		kb, err := strconv.Atoi(fields[1])
		if err != nil {
			return 0
		}
		return kb / 1024
	}
	return 0
}

func watchdog() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		if atomic.LoadInt64(&activeRequests) > 0 {
			continue
		}
		mb := currentRSSMB()
		if mb > maxMemoryMB {
			dbg(fmt.Sprintf("watchdog: 内存 %dMB 超限 %dMB，退出重启", mb, maxMemoryMB))
			cleanup()
			os.Exit(1)
		}
	}
}

func loadModel() {
	t0 := time.Now()
	dbg("加载 sense-voice:", modelPath)

	cModel := C.CString(modelPath)
	cTokens := C.CString(tokensPath)
	cLang := C.CString("auto")

	var config C.SherpaOnnxOfflineRecognizerConfig
	C.zero_config(&config)

	config.feat_config.sample_rate = 16000
	config.feat_config.feature_dim = 80

	config.model_config.sense_voice.model = cModel
	config.model_config.sense_voice.language = cLang
	config.model_config.sense_voice.use_itn = 1
	config.model_config.tokens = cTokens
	config.model_config.num_threads = C.int32_t(numThreads)
	config.model_config.provider = C.CString("cpu")
	config.decoding_method = C.CString("greedy_search")

	recognizer = C.SherpaOnnxCreateOfflineRecognizer(&config)

	C.free(unsafe.Pointer(cModel))
	C.free(unsafe.Pointer(cTokens))
	C.free(unsafe.Pointer(cLang))
	C.free(unsafe.Pointer(config.model_config.provider))
	C.free(unsafe.Pointer(config.decoding_method))

	if recognizer == nil {
		log.Fatalf("创建 recognizer 失败")
	}

	dbg(fmt.Sprintf("模型加载完成 %.1fs backend=sense-voice threads=%d", time.Since(t0).Seconds(), numThreads))
}

func readWavFloat32(path string) ([]float32, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var riff [4]byte
	var fileSize uint32
	var wave [4]byte
	if _, err := io.ReadFull(f, riff[:]); err != nil {
		return nil, fmt.Errorf("读 RIFF: %w", err)
	}
	binary.Read(f, binary.LittleEndian, &fileSize)
	if _, err := io.ReadFull(f, wave[:]); err != nil {
		return nil, fmt.Errorf("读 WAVE: %w", err)
	}

	var chunkID [4]byte
	var chunkSize uint32
	for {
		if _, err := io.ReadFull(f, chunkID[:]); err != nil {
			return nil, fmt.Errorf("找 fmt: %w", err)
		}
		binary.Read(f, binary.LittleEndian, &chunkSize)
		if string(chunkID[:]) == "fmt " {
			break
		}
		f.Seek(int64(chunkSize), io.SeekCurrent)
	}

	var audioFormat uint16
	var numChannels uint16
	var sampleRate uint32
	var byteRate uint32
	var blockAlign uint16
	var bitsPerSample uint16
	binary.Read(f, binary.LittleEndian, &audioFormat)
	binary.Read(f, binary.LittleEndian, &numChannels)
	binary.Read(f, binary.LittleEndian, &sampleRate)
	binary.Read(f, binary.LittleEndian, &byteRate)
	binary.Read(f, binary.LittleEndian, &blockAlign)
	binary.Read(f, binary.LittleEndian, &bitsPerSample)

	if chunkSize > 16 {
		f.Seek(int64(chunkSize-16), io.SeekCurrent)
	}

	for {
		if _, err := io.ReadFull(f, chunkID[:]); err != nil {
			return nil, fmt.Errorf("找 data: %w", err)
		}
		binary.Read(f, binary.LittleEndian, &chunkSize)
		if string(chunkID[:]) == "data" {
			break
		}
		f.Seek(int64(chunkSize), io.SeekCurrent)
	}

	pcm := make([]byte, chunkSize)
	if _, err := io.ReadFull(f, pcm); err != nil {
		return nil, fmt.Errorf("读 data: %w", err)
	}

	n := len(pcm) / 2
	samples := make([]float32, n)
	for i := 0; i < n; i++ {
		s := int16(pcm[i*2]) | int16(pcm[i*2+1])<<8
		samples[i] = float32(s) / 32768.0
	}

	return samples, nil
}

func hotwordsPath() string {
	if p := os.Getenv("VT_HOTWORDS_FILE"); p != "" {
		return p
	}
	return hotwordsFile
}

func loadHotwords() {
	path := hotwordsPath()
	data, err := os.ReadFile(path)
	if err != nil {
		dbg("热词文件读取失败:", path, err)
		return
	}
	var list []correction
	seen := make(map[string]int)
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sep := ""
		if strings.Contains(line, "=>") {
			sep = "=>"
		} else if strings.Contains(line, "\t") {
			sep = "\t"
		}
		if sep == "" {
			continue
		}
		parts := strings.SplitN(line, sep, 2)
		if len(parts) != 2 {
			continue
		}
		wrong := strings.TrimSpace(parts[0])
		right := strings.TrimSpace(parts[1])
		if wrong == "" || right == "" {
			continue
		}
		key := strings.ToLower(wrong)
		if i, ok := seen[key]; ok {
			list[i] = correction{wrong: wrong, right: right}
			continue
		}
		seen[key] = len(list)
		list = append(list, correction{wrong: wrong, right: right})
	}

	// 长的规则排前面，避免 "git hub" 被 "git" 之类的短规则先吃掉。
	sort.SliceStable(list, func(i, j int) bool {
		return len(list[i].wrong) > len(list[j].wrong)
	})

	if len(list) == 0 {
		corrMu.Lock()
		corrections = nil
		correctRe = nil
		correctMap = nil
		corrMu.Unlock()
		dbg("热词规则为空 (%s)", path)
		return
	}

	// 合成一个正则做单趟替换：被替换出来的文本不会再被其它规则二次命中。
	parts := make([]string, 0, len(list))
	m := make(map[string]string, len(list))
	for _, c := range list {
		parts = append(parts, "(?:"+withWordBoundary(c.wrong)+")")
		m[strings.ToLower(c.wrong)] = c.right
	}
	re, err := regexp.Compile("(?i)" + strings.Join(parts, "|"))
	if err != nil {
		dbg("热词正则编译失败:", err)
		return
	}

	corrMu.Lock()
	corrections = list
	correctRe = re
	correctMap = m
	corrMu.Unlock()
	dbg(fmt.Sprintf("加载热词规则 %d 条 (%s)", len(list), path))
}

// withWordBoundary 给规则两侧补 \b，只在 ASCII 字母/数字开头或结尾时补，
// 避免 "cf" 命中 "cfd"，也避免中文旁边的英文词被漏掉。
func withWordBoundary(s string) string {
	q := regexp.QuoteMeta(s)
	if len(s) > 0 && isASCIIWordByte(s[0]) {
		q = `\b` + q
	}
	if len(s) > 0 && isASCIIWordByte(s[len(s)-1]) {
		q = q + `\b`
	}
	return q
}

func isASCIIWordByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func applyHotwords(text string) string {
	corrMu.RLock()
	re := correctRe
	m := correctMap
	corrMu.RUnlock()
	if re == nil || m == nil {
		return text
	}
	return re.ReplaceAllStringFunc(text, func(matched string) string {
		if v, ok := m[strings.ToLower(matched)]; ok {
			return v
		}
		return matched
	})
}

func recognize(wavPath string) (string, error) {
	samples, err := readWavFloat32(wavPath)
	if err != nil {
		return "", err
	}

	mu.Lock()

	stream := C.SherpaOnnxCreateOfflineStream(recognizer)
	if stream == nil {
		mu.Unlock()
		return "", fmt.Errorf("创建 stream 失败")
	}

	cSamples := (*C.float)(unsafe.Pointer(&samples[0]))
	C.SherpaOnnxAcceptWaveformOffline(stream, 16000, cSamples, C.int32_t(len(samples)))
	C.SherpaOnnxDecodeOfflineStream(recognizer, stream)

	result := C.SherpaOnnxGetOfflineStreamResult(stream)
	text := ""
	if result != nil {
		text = C.GoString(result.text)
		C.SherpaOnnxDestroyOfflineRecognizerResult(result)
	}
	C.SherpaOnnxDestroyOfflineStream(stream)

	mu.Unlock()

	text = strings.TrimSpace(text)
	text = applyHotwords(text)

	atomic.AddInt64(&reqCounter, 1)
	return text, nil
}

func handleConn(conn net.Conn) {
	defer conn.Close()
	atomic.AddInt64(&activeRequests, 1)
	defer atomic.AddInt64(&activeRequests, -1)

	// 读超时: 客户端连上但不发数据时不能永久阻塞。
	// 30s 计时器只在下面 select 里启动, 覆盖不到这里的 Read。
	if err := conn.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
		dbg("设置读超时失败:", err)
		return
	}

	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			dbg(fmt.Sprintf("读请求超时 %.0fs，关闭连接", readTimeout.Seconds()))
			return
		}
		dbg("读取失败:", err)
		return
	}

	req := strings.TrimSpace(string(buf[:n]))
	if req == "" {
		return
	}

	lines := strings.SplitN(req, "\n", 2)
	wavPath := lines[len(lines)-1]
	wavPath = strings.TrimSpace(wavPath)

	if !filepath.IsAbs(wavPath) {
		dbg("路径不是绝对路径:", wavPath)
		return
	}

	// 并发执行识别，用 select 做真正的超时
	done := make(chan string, 1)
	go func() {
		text, _ := recognize(wavPath)
		done <- text
	}()

	select {
	case text := <-done:
		if logText {
			dbg(fmt.Sprintf("识别 %s -> %s", filepath.Base(wavPath), text))
		} else {
			dbg(fmt.Sprintf("识别 %s 完成（%d 字）", filepath.Base(wavPath), len([]rune(text))))
		}
		_, err = conn.Write([]byte(text))
		if err != nil {
			dbg("发送失败:", err)
		}
	case <-time.After(requestTimeout):
		dbg(fmt.Sprintf("请求超时 %.0fs，强制退出重启", requestTimeout.Seconds()))
		conn.Close()
		os.Exit(1)
	}

	// 每 exitAfter 次请求干净退出 → systemd 重启
	counter := atomic.LoadInt64(&reqCounter)
	if counter >= int64(exitAfter) {
		dbg(fmt.Sprintf("请求达 %d 次，干净退出重启", exitAfter))
		cleanup()
		os.Exit(0)
	}
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--fix-text", "-fix-text":
			initLogStderr()
			loadHotwords()
			in := strings.TrimSpace(strings.Join(os.Args[2:], " "))
			if in == "" {
				b, _ := io.ReadAll(os.Stdin)
				in = strings.TrimSpace(string(b))
			}
			fmt.Println(applyHotwords(in))
			return
		case "--version", "-version", "version":
			fmt.Printf("vt-asr %s\n", version)
			return
		case "--help", "-h", "help":
			fmt.Println("用法:")
			fmt.Println("  vt-asr-server                     启动服务")
			fmt.Println("  vt-asr-server --fix-text \"文本\"    只跑热词纠错，打印结果")
			fmt.Println("  vt-asr-server --version           显示版本")
			return
		}
	}

	initLog()

	killOldInstance()
	os.Remove(listenAddr)
	writePidFile()

	loadModel()
	loadHotwords()
	dbg(fmt.Sprintf("配置 exitAfter=%d maxMemoryMB=%d threads=%d requestTimeout=%s readTimeout=%s",
		exitAfter, maxMemoryMB, numThreads, requestTimeout, readTimeout))
	go watchdog()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		for sig := range sigCh {
			if sig == syscall.SIGHUP {
				dbg("收到 SIGHUP，重新加载热词")
				loadHotwords()
				continue
			}
			dbg("收到信号", sig, "退出")
			cleanup()
			os.Exit(0)
		}
	}()

	ln, err := net.Listen("unix", listenAddr)
	if err != nil {
		log.Fatalf("监听失败: %v", err)
	}
	defer ln.Close()
	os.Chmod(listenAddr, 0666)

	dbg("监听", listenAddr)

	for {
		conn, err := ln.Accept()
		if err != nil {
			dbg("accept 异常:", err)
			time.Sleep(time.Second)
			continue
		}
		go handleConn(conn)
	}
}
