// Copyright (c) 2021 Tulir Asokan
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waBinary "go.mau.fi/whatsmeow/binary"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"github.com/gabriel-vasile/mimetype"

	"C"
)

var cli *whatsmeow.Client
var log waLog.Logger

var logLevel = "INFO"

// 自身隐私设置变更去重（WhatsApp 一次修改会连发多条相同 account sync <privacy> 通知）。
// 只在 lastSeen 值真的变化时上报一次。
var selfPrivacyReportMu sync.Mutex
var lastReportedSelfPrivacyLastSeen string
var hasReportedSelfPrivacy bool

func reportSelfPrivacyChange(lastSeen, online string, lastSeenChanged bool) {
	selfPrivacyReportMu.Lock()
	if hasReportedSelfPrivacy && lastReportedSelfPrivacyLastSeen == lastSeen {
		selfPrivacyReportMu.Unlock()
		return
	}
	lastReportedSelfPrivacyLastSeen = lastSeen
	hasReportedSelfPrivacy = true
	selfPrivacyReportMu.Unlock()
	log.Infof("PrivacySettings changed: lastSeenChanged=%v lastSeen=%s online=%s",
		lastSeenChanged, lastSeen, online)
	// 走 PresenceCache：Java 恰好断线（Server 重启窗口）时缓冲，attach 后重放；
	// 直接 ProtoOutput 会在断线窗口丢失该事件。
	presenceCache.Notify(MsgSelfPrivacy, map[string]any{
		"lastSeen":        lastSeen,
		"online":          online,
		"lastSeenChanged": lastSeenChanged,
		"ts":              time.Now().UTC().Format(presenceTimeLayout),
	})
}

// presenceRefreshReconnecting 保证同时只有一条 refreshpresence 重连循环，
// 避免多个定时/App 请求叠加重试循环互相抢 Connect。
var presenceRefreshReconnecting atomic.Bool

// 重连成功/失败信号：
//   - loginSuccessSeq 只在 handleConnectSuccess → OnLoginSuccess（已认证）后自增；
//     Connect() 返回 nil 只代表 websocket + noise 握手成功，不代表已认证。
//   - presenceReconnectFailSeq 由重连期间收到的 ConnectFailure/TemporaryBan/ClientOutdated/StreamError 自增，
//     让等待循环立即感知失败（这些事件在 Disconnect 后 IsLoggedIn 仍为 true 时会被原逻辑忽略）。
//   - presenceReconnectBanUntil 记录 TemporaryBan 的解封时间（unix 毫秒）。
var loginSuccessSeq atomic.Int64
var presenceReconnectFailSeq atomic.Int64
var presenceReconnectBanUntil atomic.Int64

const (
	presenceReconnectAuthTimeout = 20 * time.Second
	presenceReconnectMaxBackoff  = 5 * time.Minute
)

func presenceReconnectSessionAlive() bool {
	return cli != nil && cli.Store != nil && !cli.Store.Deleted && cli.Store.ID != nil
}

func markPresenceReconnectFailure() {
	if presenceRefreshReconnecting.Load() {
		presenceReconnectFailSeq.Add(1)
	}
}

func presenceBackoffJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	// ±20% 抖动，避免成千上万个 daemon 在故障恢复时同一秒齐连
	factor := 0.8 + rand.Float64()*0.4
	return time.Duration(float64(d) * factor)
}

// sleepPresenceRetry 分段睡眠，期间会话失效（登出/删库）时尽快退出。
func sleepPresenceRetry(d time.Duration) {
	if d <= 0 {
		return
	}
	deadline := time.Now().Add(d)
	for {
		left := time.Until(deadline)
		if left <= 0 || !presenceReconnectSessionAlive() {
			return
		}
		if left > 30*time.Second {
			left = 30 * time.Second
		}
		time.Sleep(left)
	}
}

// reconnectPresenceWithRetry 在 Disconnect 之后按带抖动的指数退避重连，直到认证成功或会话失效。
// Disconnect() 是预期断开（client.go expectDisconnect），不会触发 whatsmeow 的 autoReconnect；
// 原先只尝试一次 Connect()：失败后 Go 进程仍活着但 websocket 永久断开，Server 仍认为在线。
func reconnectPresenceWithRetry() {
	backoff := time.Second
	for attempt := 1; ; attempt++ {
		if !presenceReconnectSessionAlive() {
			log.Warnf("Presence refresh reconnect aborted: session gone (attempt %d)", attempt)
			return
		}
		if banUntil := presenceReconnectBanUntil.Load(); banUntil > 0 {
			if wait := time.Until(time.UnixMilli(banUntil)); wait > 0 {
				log.Warnf("Presence refresh reconnect waiting %s for temporary ban to expire", wait.Round(time.Second))
				sleepPresenceRetry(wait)
				continue
			}
			presenceReconnectBanUntil.CompareAndSwap(banUntil, 0)
		}

		successBase := loginSuccessSeq.Load()
		failBase := presenceReconnectFailSeq.Load()

		err := cli.Connect()
		if errors.Is(err, whatsmeow.ErrAlreadyConnected) {
			log.Infof("Presence refresh reconnect done: already connected")
			return
		}

		authenticated := false
		if err == nil {
			deadline := time.Now().Add(presenceReconnectAuthTimeout)
			for time.Now().Before(deadline) {
				if !presenceReconnectSessionAlive() {
					log.Warnf("Presence refresh reconnect aborted during auth: session gone")
					return
				}
				if loginSuccessSeq.Load() > successBase && cli.IsConnected() {
					authenticated = true
					break
				}
				if presenceReconnectFailSeq.Load() > failBase {
					break
				}
				if !cli.IsConnected() {
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
		}

		if authenticated {
			presenceReconnectBanUntil.Store(0)
			log.Infof("Presence refresh reconnect complete (attempt %d)", attempt)
			return
		}

		if err != nil {
			log.Warnf("Presence refresh reconnect failed (attempt %d): %v", attempt, err)
		} else if presenceReconnectFailSeq.Load() > failBase {
			log.Warnf("Presence refresh auth failed (attempt %d)", attempt)
			cli.Disconnect()
		} else {
			log.Warnf("Presence refresh auth timeout (attempt %d)", attempt)
			cli.Disconnect()
		}

		sleep := presenceBackoffJitter(backoff)
		log.Warnf("Presence refresh reconnect retry in %s", sleep.Round(time.Millisecond))
		sleepPresenceRetry(sleep)
		if backoff < presenceReconnectMaxBackoff {
			backoff *= 2
			if backoff > presenceReconnectMaxBackoff {
				backoff = presenceReconnectMaxBackoff
			}
		}
	}
}

// primePrivacySettings 登录/重连成功后预热自身隐私缓存：
// ownLastSeenVisible() 在缓存为空时按「不可见」保守处理，若不预热，自身可见时收到的
// last="deny" 在首个 presence 快照里也不会被标为对方隐藏，直到 App 主动 fresh 查询或隐私变更通知。
// 用 ignoreCache=false：缓存已有值时立即返回；进程新起（缓存为空）时向 WhatsApp 拉一次。
func primePrivacySettings() {
	if cli == nil || !cli.IsLoggedIn() {
		return
	}
	fetchCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	settings, err := cli.TryFetchPrivacySettings(fetchCtx, false)
	if err != nil {
		log.Warnf("Failed to prime privacy settings: %v", err)
		return
	}
	log.Infof("Primed privacy settings: lastSeen=%s online=%s", settings.LastSeen, settings.Online)
}

var debugLogs = flag.Bool("debug", false, "Enable debug logs?")
var dbDialect = flag.String("db-dialect", "sqlite3", "Database dialect (sqlite3 or postgres)")
var dbAddress = flag.String("db-address", "file:mdtest.db?_foreign_keys=on", "Database address")
var requestFullSync = flag.Bool("request-full-sync", false, "Request full (1 year) history sync when logging in?")

// socketPath: Unix domain socket 路径，由 Java Server 通过命令行参数传入。
// Java Server 在 Windows 与 Linux 上统一传入 --socket（Windows 测试 = Linux 生产同一套逻辑）：
// Go 进入 daemon 模式，命令从 socket 接收、ProtoOutput 事件写回 socket，Java 重启时 Go 不受
// 影响、可被重新 attach。留空则回退到 stdin/stdout 管道模式（仅手动终端调试用，Java 不再走该路径）。
var socketPath = flag.String("socket", "", "Unix domain socket path for Java IPC (daemon mode). Empty = legacy stdin/stdout mode (manual debugging only).")

// serverUrl: Java Server 的 HTTP 基地址（http://host:port），用于请求 view-once 上传的 S3 预签名 PUT URL。
// 由 Java Server 启动时通过 --server-url 传入；为空时 view-once 上传不可用（上传前会报错）。
var serverUrl = flag.String("server-url", "", "Java Server HTTP base URL for presigned S3 upload. Empty = presign upload disabled.")

// daemonMode: 是否处于 daemon 模式（socketPath 非空）。启动早期根据 flag 设置。
var daemonMode = false
var pairRejectChan = make(chan bool, 1)

// ---------------------------------------------------------------------------
// 配对尝试状态（link_attempts 结构化原因，Phase 2）
//
// 目的：把「出码之后到底为什么失败」结构化地告诉 Java —— 仅靠文本只能猜。
//  · startedAt    : 收到 pair-phone 命令的时刻（未出码时 elapsed 的基准）
//  · codeIssuedAt : 首次把 pairing code 下发给 Java 的时刻（已出码后 elapsed 的基准）
//  · reported     : 一次尝试只上报一条 pairError，防止 PairError 与网络级
//                   Disconnected 竞争时双报
//
// ⚠️ 事件回调跑在 whatsmeow 的 goroutine 里，所有读写都过 mutex。
// ---------------------------------------------------------------------------

type pairAttempt struct {
	mu           sync.Mutex
	startedAt    time.Time
	codeIssuedAt time.Time
	codeIssued   bool
	reported     bool
}

var curPairAttempt pairAttempt

func beginPairAttempt() {
	curPairAttempt.mu.Lock()
	curPairAttempt.startedAt = time.Now()
	curPairAttempt.codeIssuedAt = time.Time{}
	curPairAttempt.codeIssued = false
	curPairAttempt.reported = false
	curPairAttempt.mu.Unlock()
}

func markPairCodeIssued() {
	curPairAttempt.mu.Lock()
	if !curPairAttempt.codeIssued {
		curPairAttempt.codeIssued = true
		curPairAttempt.codeIssuedAt = time.Now()
	}
	curPairAttempt.mu.Unlock()
}

func endPairAttempt() {
	curPairAttempt.mu.Lock()
	curPairAttempt.startedAt = time.Time{}
	curPairAttempt.codeIssuedAt = time.Time{}
	curPairAttempt.codeIssued = false
	curPairAttempt.reported = true
	curPairAttempt.mu.Unlock()
}

// elapsedFor 返回当前尝试已经过的毫秒数，以及是否已经出过码（纯函数，便于单测）。
// 未出码用 startedAt；已出码用 codeIssuedAt —— 后者才是「码放了多久」。
func elapsedFor(startedAt, codeIssuedAt time.Time, codeIssued bool, now time.Time) (int64, bool) {
	base := startedAt
	if codeIssued {
		base = codeIssuedAt
	}
	if base.IsZero() {
		return 0, codeIssued
	}
	ms := now.Sub(base).Milliseconds()
	if ms < 0 {
		ms = 0
	}
	return ms, codeIssued
}

func pairElapsed() (int64, bool) {
	curPairAttempt.mu.Lock()
	defer curPairAttempt.mu.Unlock()
	return elapsedFor(curPairAttempt.startedAt, curPairAttempt.codeIssuedAt,
		curPairAttempt.codeIssued, time.Now())
}

// ---------------------------------------------------------------------------
// 登录 websocket 会话（2026-11-11）
//
// 与 pairAttempt 刻意分开：pair-phone 重发只重置「码龄」（codeIssuedAt），**不会**重置
// WhatsApp 侧登录 websocket 的寿命 —— 后者从 cli.Connect() 起算，线上实测稳定在
// 209.9–210.5s 被服务器关闭（与用户操作无关；whatsmeow 文档记的 160s 是 QR 耗尽时刻）。
//
// 后果：在一条已经活了 150s+ 的 socket 上重发配对码（Server 的 LINK_CODE_TTL_MS=150s
// 会走这条路），新码只剩十几秒可用 —— 用户必然输不完；断开时 Go 报的 elapsed_ms 又变成
// 小值，Java 会把「到点关闭」误判成「出码后网络中断」（PAIR_NETWORK_DROP）。
// 对策两条：① pair-phone 在会话老化时先换一条新 websocket 再要码（见 handleCmd）；
// ② pairError 带上 session_age_ms，让 Java 能识别「会话已到寿命」。
// ---------------------------------------------------------------------------

type loginSession struct {
	mu        sync.Mutex
	startedAt time.Time
}

var curLoginSession loginSession

// loginSessionRefreshMs：会话老到这个年龄就重建 websocket 再出码。
// 取 90s = 服务器关闭时刻（~210s）− 120s（Java 区分「过期 / 网络中断」的阈值）：
// 重建后新码至少还有 120s 可用，也不可能再落进 PAIR_NETWORK_DROP 分支。
// 写成 var 便于单测调小。
var loginSessionRefreshMs int64 = 90_000

func markLoginSessionStart() {
	curLoginSession.mu.Lock()
	curLoginSession.startedAt = time.Now()
	curLoginSession.mu.Unlock()
}

// loginSessionAge 返回当前登录 websocket 已存活的毫秒数；未知时 ok=false。
func loginSessionAge() (int64, bool) {
	curLoginSession.mu.Lock()
	start := curLoginSession.startedAt
	curLoginSession.mu.Unlock()
	return sessionAgeFor(start, time.Now())
}

// sessionAgeFor 纯函数，便于单测：零值 = 未知；负值（时钟回拨）归零。
func sessionAgeFor(start, now time.Time) (int64, bool) {
	if start.IsZero() {
		return 0, false
	}
	ms := now.Sub(start).Milliseconds()
	if ms < 0 {
		ms = 0
	}
	return ms, true
}

// emitPairError 输出一条结构化 pairError（一次尝试只发一条）。
//
// 🔴 `error` 字段必须保持与旧版**逐字一致**：老 Java 只按文本分类，
// 且 Java 下发给 App 的 SSE 文案仍是 "pair error"。新增字段只是**追加**。
func emitPairError(stage, reason, detail string, status int) {
	curPairAttempt.mu.Lock()
	if curPairAttempt.reported {
		curPairAttempt.mu.Unlock()
		return
	}
	curPairAttempt.reported = true
	startedAt := curPairAttempt.startedAt
	codeIssuedAt := curPairAttempt.codeIssuedAt
	codeIssued := curPairAttempt.codeIssued
	curPairAttempt.mu.Unlock()

	elapsedMs, issued := elapsedFor(startedAt, codeIssuedAt, codeIssued, time.Now())
	payload := map[string]any{
		"error":       detail,
		"stage":       stage,
		"reason":      reason,
		"elapsed_ms":  elapsedMs,
		"code_issued": issued,
	}
	// 会话年龄（从 Connect 起算）：与 elapsed_ms 一起告诉 Java「断开时 socket 活了多久」。
	// 到点关闭（~210s）即使码是刚重发的（elapsed 很小）也不是网络掉线。
	if sessionAgeMs, ok := loginSessionAge(); ok {
		payload["session_age_ms"] = sessionAgeMs
	}
	if status != 0 {
		payload["status"] = status
	}
	ProtoOutput(MsgPairError, payload)
}

// pairFailureOf 把 events.PairError.Error 映射成结构化原因码 + status（纯函数，便于单测）。
func pairFailureOf(err error) (string, int) {
	switch {
	case errors.Is(err, whatsmeow.ErrPairInvalidDeviceIdentityHMAC):
		return "pair_hmac_mismatch", 401
	case errors.Is(err, whatsmeow.ErrPairInvalidDeviceSignature):
		return "pair_signature_mismatch", 401
	}
	var protoErr *whatsmeow.PairProtoError
	if errors.As(err, &protoErr) {
		return "pair_proto_error", 500
	}
	var dbErr *whatsmeow.PairDatabaseError
	if errors.As(err, &dbErr) {
		return "pair_db_error", 500
	}
	if errors.Is(err, whatsmeow.ErrPairRejectedLocally) {
		return "pair_rejected_locally", 500
	}
	return "pair_completion_failed", 0
}

var enableViewOnce = false

var device *store.Device
var lid = ""
var presenceMgr *PresenceManager

// presenceBufferMax: presence 事件缓冲上限（条）。Java 掉线期间的事件存于此，
// Java 重连后按序重放；超限丢最旧，latest 兜底保证每 JID 至少拿到当前状态。
const presenceBufferMax = 1000

// attachHandshakeTimeout: 连接用途握手超时。Java 完整 attach 连接首行发 "attach"，
// Go 才设 ProtoOutput 后端并重放缓冲；命令/探测连接（sendCommand、health checker
// probe）不设后端、不重放，避免提前消耗 PresenceCache 缓冲导致事件丢失。
// 命令连接首行即命令、探测连接不发任何内容即关闭，均远快于 10s，超时仅作兜底。
const attachHandshakeTimeout = 10 * time.Second

// presenceCache: Java 掉线期间的上下线通知缓存，重连时重放。
var presenceCache = NewPresenceCache(presenceBufferMax)

func main() {
	// 内存软上限：限制 Go 堆 + 运行时内存（不含跨进程共享的代码段），防止 view-once 下载/
	// 历史同步等瞬时大分配把整机内存打穿。软上限（可临时小幅超出），过低会引发 GC 频繁，
	// 64MB 对 view-once 媒体（下载 + 上传缓冲）足够。可在多个 Go 进程并行下载时限制节点峰值。
	debug.SetMemoryLimit(64 << 20)

	waBinary.IndentXML = true
	flag.Parse()

	// log 提前初始化：daemon 模式下 startCommandSocket 的 log.Infof 依赖 log 已就绪
	// （socket 前置到 cli.Connect 之前，不能等 log 在后面才初始化，否则 nil logger panic）
	if *debugLogs {
		logLevel = "DEBUG"
	}
	log = waLog.Stdout("Main", logLevel, true)

	// daemon 模式判定：传了 --socket 即进入 daemon 模式
	daemonMode = *socketPath != ""
	// 提前声明，供 daemon 模式 socket 前置启动与主循环共用（非 daemon 模式在后面初始化）
	var c chan os.Signal
	var input chan string
	if daemonMode {
		// daemon 化（Linux: setsid 脱离 JVM 进程组 + 忽略 SIGPIPE；非 Linux: no-op）
		// 配合 systemd KillMode=process 让 Go 在 Java 重启时存活
		daemonize()
		// ProtoOutput 事件从 stdout 改写 Unix socket（Java 重启时 stdout pipe 会断，必须迁通道）
		setDaemonBackend()
		// 【修复】socket 创建前置：在 cli.Connect()（首次连接 WhatsApp 可能数十秒）之前
		// 尽早监听 Unix socket，避免 Java 端 8 秒 attach 等待窗口被 WhatsApp 连接占满而误判
		// 启动失败。accept 循环在 goroutine 内不阻塞主流程；命令经无缓冲 input channel
		// 暂存，主循环启动后消费，不丢失。
		input = make(chan string)
		c = make(chan os.Signal, 1)
		signal.Notify(c, os.Interrupt, syscall.SIGTERM)
		startCommandSocket(input, *socketPath)
	}

	if *requestFullSync {
		store.DeviceProps.RequireFullSync = proto.Bool(true)
		store.DeviceProps.HistorySyncConfig = &waProto.DeviceProps_HistorySyncConfig{
			FullSyncDaysLimit:   proto.Uint32(3650),
			FullSyncSizeMbLimit: proto.Uint32(102400),
			StorageQuotaMb:      proto.Uint32(102400),
		}
	}

	// 启动时打印协议版本与设备指纹，便于排查风控问题
	waVer := store.GetWAVersion()
	log.Infof("=== Startup Info ===")
	log.Infof("whatsmeow WA version: %s (buildHash: %x)", waVer.String(), waVer.Hash())
	log.Infof("DeviceProps: OS=%q Version=%d.%d.%d PlatformType=%v",
		store.DeviceProps.GetOs(),
		store.DeviceProps.Version.GetPrimary(),
		store.DeviceProps.Version.GetSecondary(),
		store.DeviceProps.Version.GetTertiary(),
		store.DeviceProps.GetPlatformType())
	log.Infof("BaseClientPayload: Platform=%v OsVersion=%q Manufacturer=%q Device=%q DeviceType=%v",
		store.BaseClientPayload.UserAgent.GetPlatform(),
		store.BaseClientPayload.UserAgent.GetOsVersion(),
		store.BaseClientPayload.UserAgent.GetManufacturer(),
		store.BaseClientPayload.UserAgent.GetDevice(),
		store.BaseClientPayload.UserAgent.GetDeviceType())
	log.Infof("====================")

	dbLog := waLog.Stdout("Database", logLevel, true)
	ctx := context.Background()
	storeContainer, err := sqlstore.New(ctx, *dbDialect, *dbAddress, dbLog)
	if err != nil {
		log.Errorf("Failed to connect to database: %v", err)
		return
	}
	device, err = storeContainer.GetFirstDevice(ctx)
	if err != nil {
		log.Errorf("Failed to get device: %v", err)
		return
	}

	// Configure iOS device fingerprint for ViewOnce support
	store.SetDeviceFingerprintIOS()

	cli = whatsmeow.NewClient(device, waLog.Stdout("Client", logLevel, true))
	presenceMgr = NewPresenceManager(cli)
	var isWaitingForPair atomic.Bool
	cli.PrePairCallback = func(jid types.JID, platform, businessName string) bool {
		isWaitingForPair.Store(true)
		defer isWaitingForPair.Store(false)
		log.Infof("Pairing %s (platform: %q, business name: %q). Type r within 3 seconds to reject pair", jid, platform, businessName)
		select {
		case reject := <-pairRejectChan:
			if reject {
				log.Infof("Rejecting pair")
				return false
			}
		case <-time.After(3 * time.Second):
		}
		log.Infof("Accepting pair")
		return true
	}
	// loginSuccessNotified：登录阶段 proto（pushName/phoneNumber/loginSuccess）只在进程
	// 生命周期内第一次连接成功时上报一次。whatsmeow 的 OnLoginSuccess 在每次连接成功
	// （含重连）都会触发（connectionevents.go handleConnectSuccess），若每次重连都重发，
	// Java 端会把它当作「重新登录」日志，但实际只是断线/重连后的重复上报（Java 对重复
	// loginSuccess 有守卫：isLogin/isOnline 已满足则跳过重登录副作用，仅重跑 checkObservers）。
	// 为避免误读为「假重登」，重连不再重发登录阶段 proto；重连后的订阅恢复由
	// ResubscribeAll（resubscribe proto）负责，断线窗口内丢失的订阅由粘性订阅兜底。
	var loginSuccessNotified atomic.Bool
	cli.OnLoginSuccess = func() {
		// 认证成功信号：refreshpresence 重连循环据此判断真的已登录，而不是只看 Connect() 返回 nil。
		loginSuccessSeq.Add(1)
		// 每次连接成功（含重连）都预热/确认自身隐私缓存；缓存已存在时 TryFetch 直接返回，无额外 IQ。
		go primePrivacySettings()
		if !loginSuccessNotified.CompareAndSwap(false, true) {
			return
		}
		printUserInfo()
		ProtoOutput(MsgLoginSuccess, map[string]any{})
		parseRealLid()
	}

	//ch, err := cli.GetQRChannel(context.Background())
	//if err != nil {
	//	// This error means that we're already logged in, so ignore it.
	//	if !errors.Is(err, whatsmeow.ErrQRStoreContainsID) {
	//		log.Errorf("Failed to get QR channel: %v", err)
	//	}
	//} else {
	//	go func() {
	//		for evt := range ch {
	//			if evt.Event == "code" {
	//				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
	//				log.Infof("qrcode: $%s$", evt.Code)
	//			} else {
	//				log.Infof("QR channel result: %s", evt.Event)
	//			}
	//		}
	//	}()
	//}

	// Heartbeat: report process health metrics every 60 seconds for Java-side zombie detection
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			rss, pss, shared, dirty := readProcMem()
			ProtoOutput(MsgHeartbeat, map[string]any{
				"goroutines": runtime.NumGoroutine(),
				"mem_mb":     m.Alloc / 1024 / 1024,
				"rss_mb":     rss,
				"pss_mb":     pss,
				"shared_mb":  shared,
				// 匿名内存（不可回收）：容量估算用它，RSS 会随 page cache 回收在节点间失真
				"dirty_mb":    dirty,
				"subscribers": presenceMgr.Count(),
				"uptime_sec":  time.Since(time.Unix(startupTime, 0)).Seconds(),
				// LastSeen 健康（2026-11-23）：Java 汇总到 /inner/lastseenHealth，Proxy 据此判断
				// 采集链路是否还有输入（last_presence_ms 只记实时到达，重放不刷新）。
				"presence_events":  presenceEvents.Load(),
				"last_presence_ms": lastPresenceMs.Load(),
				// Status 采集的可观测指标（方案 §3.7 心跳指标）：
				// pending = outbox 待 Java 确认条数（长期不降 = Java 没在 ack）；
				// dropped = 队列背压 + outbox 溢出累计丢弃（>0 即代表有动态永久丢失）；
				// queue   = 当前待处理队列长度。
				"status_enabled":   statusTrackEnabled.Load(),
				"status_observers": statusObservers.count(),
				"status_pending":   statusOutboxCount(),
				"status_dropped":   statusDropped.Load(),
				"status_queue":     len(statusQueue),
				// Recover 采集可观测指标：pending 长期不降 = Java 没在 ack；
				// dropped > 0 = 有恢复事件被背压/outbox 溢出丢失。
				"recover_enabled": recoverEnabled.Load(),
				"recover_pending": recoverOutboxCount(),
				"recover_dropped": recoverDropped.Load(),
				"recover_queue":   len(recoverQueue),
				// Unseen 独立开关/集合（与 Recover 分开看）
				"unseen_enabled":  unseenEnabled.Load(),
				"unseen_contacts": unseenContacts.count(),
			})
		}
	}()

	// 周期重试暂存的媒体 + 重放 Status outbox（attach 触发为主，周期兜底覆盖重传失败/延迟场景；
	// 仅在有 Java 客户端时执行，预签名依赖 Server 在线）
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if HasJavaClient() {
				flushPendingUploads()
				replayStatusOutbox()
				replayRecoverOutbox()
			}
		}
	}()

	// Status（动态）采集 worker：并发上限即 worker 数（方案 §3.7 的信号量口径）
	startStatusWorkers()

	// 消息恢复 worker：全量单聊 + 全量媒体，刻意只开 1 个并发（4GiB 节点上 2 个不可控）
	startRecoverWorkers()

	cli.AddEventHandler(handler)
	if device.ID != nil {
		err = cli.Connect()
		if err != nil {
			log.Errorf("Failed to connect: %v", err)
			return
		}
		log.Infof("Client is ready")
	} else {
		log.Infof("Device not logged in. Use 'require-qrcode' or 'pair-phone' to log in.")
	}

	// daemon 模式下命令由 startCommandSocket 的 accept goroutine 喂入 input channel
	// （socket 已在前方 daemon 初始化块中前置启动）；非 daemon 模式在这里初始化 signal
	// 与 stdin goroutine（仅手动终端调试用）。
	if !daemonMode {
		c = make(chan os.Signal, 1)
		input = make(chan string)
		signal.Notify(c, os.Interrupt, syscall.SIGTERM)
		// 回退模式（仅手动终端调试用，Java 不再走此路径）：从 stdin 读命令
		go func() {
			defer close(input)
			scan := bufio.NewScanner(os.Stdin)
			for scan.Scan() {
				line := strings.TrimSpace(scan.Text())
				if len(line) > 0 {
					input <- line
				}
			}
		}()
	}
	for {
		select {
		case <-c:
			log.Infof("Interrupt received, exiting")
			cli.Disconnect()
			return
		case cmd, ok := <-input:
			// daemon 模式下 input channel 不会关闭（socket accept 循环常驻）；
			// 旧模式下 stdin goroutine defer close(input) 会导致 ok=false → 退出
			if !ok || len(cmd) == 0 {
				if !daemonMode {
					log.Infof("Stdin closed, exiting")
					cli.Disconnect()
					return
				}
				continue
			}
			if isWaitingForPair.Load() {
				if cmd == "r" {
					pairRejectChan <- true
				} else if cmd == "a" {
					pairRejectChan <- false
				}
				continue
			}
			args := strings.Fields(cmd)
			cmd = args[0]
			args = args[1:]
			cmd = strings.ToLower(cmd)
			if cmd == "debug" {
				// 调试命令：异步执行 + 输出捕获 + 超时兜底（不阻塞命令循环）
				handleDebug(args)
			} else {
				go handleCmd(cmd, args)
			}
		}
	}
}

// startCommandSocket listens on a Unix domain socket for Java commands and feeds them
// into the shared input channel (same as the legacy stdin goroutine). Also installs the
// accepted connection as the ProtoOutput backend so Go→Java events flow back over the
// same socket. A single Java client is expected at a time; a new connection replaces the
// old one (Java re-attach after restart). A client disconnecting does NOT exit the daemon.
func startCommandSocket(input chan<- string, sockPath string) {
	// 清理可能残留的旧 socket 文件（上次异常退出留下）
	_ = os.Remove(sockPath)
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		// 静默 return 会让 main 循环空转阻塞在 input channel 上（僵尸 daemon）；
		// 直接退出由 Java 端 ProcessUtils 检测进程死亡后走重启路径。
		log.Errorf("Failed to listen on socket %s: %v", sockPath, err)
		os.Exit(1)
	}
	// 限制权限：仅属主读写
	_ = os.Chmod(sockPath, 0600)
	log.Infof("Command socket listening at %s", sockPath)

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				// listener closed (daemon exiting)
				return
			}
			// 连接用途握手（标记协议）：完整 attach 连接首行发 "attach" → 设后端 + 重放缓冲；
			// 命令/探测连接（sendCommand、health checker probe）首行是命令或空 → 只喂命令、
			// 不设后端、不重放。避免非 attach 连接提前消耗 PresenceCache 缓冲，导致 Java 掉线
			// 窗口的事件写进无人读取的 socket 而永久丢失。
			buf := bufio.NewReader(conn)
			conn.SetReadDeadline(time.Now().Add(attachHandshakeTimeout))
			first, readErr := buf.ReadString('\n')
			conn.SetReadDeadline(time.Time{}) // 清除握手超时，进入正常读取
			first = strings.TrimSpace(first)
			isAttach := readErr == nil && first == "attach"
			if isAttach {
				// 新 Java attach：设为 ProtoOutput 后端，旧连接会被 setProtoConn 关闭。
				// 先重放 Java 掉线期间缓存的上下线通知，再异步重传暂存的 view-once 媒体。
				setProtoConn(conn)
				presenceCache.Replay()
				go flushPendingUploads()
				// outbox 必须等 Replay 之后再放：Replay 先排空 Java 掉线期间内存里缓冲的
				// 通知，outbox 兜的是「进程重启」那部分（内存缓冲已丢）——顺序反了不会出错，
				// 但会让日志看不出真实的重放量。
				go replayStatusOutbox()
				go replayRecoverOutbox()
				log.Infof("Java client attached from %s", conn.RemoteAddr())
			} else if readErr == nil && len(first) > 0 {
				log.Debugf("command-only connection: %s", first)
				input <- first
			}
			go func(c net.Conn, r *bufio.Reader) {
				defer func() {
					// 仅当 c 仍是当前后端连接时才清空：旧连接读 goroutine 可能晚于新连接
					// setProtoConn 执行，无条件 clearProtoConn 会把刚建立的新连接清掉，
					// 导致事件全部转入缓冲且永不重放（与 socketBackend.write 错误路径同模式）。
					globalSocketBackend.mu.Lock()
					if globalSocketBackend.conn == c {
						globalSocketBackend.conn = nil
					}
					globalSocketBackend.mu.Unlock()
					_ = c.Close()
				}()
				scan := bufio.NewScanner(r)
				scan.Buffer(make([]byte, 0, 64*1024), 1024*1024)
				for scan.Scan() {
					line := strings.TrimSpace(scan.Text())
					if len(line) > 0 {
						input <- line
					}
				}
				// client disconnected (Java restart) — daemon stays alive, waits for re-attach
				log.Infof("Java client disconnected, daemon stays alive")
			}(conn, buf)
		}
	}()
}

func parseRealLid() {
	lidStr := device.GetLID().String()
	// 匹配中间带冒号和数字的部分，并将其替换为空
	// :(\d+) 匹配冒号加数字，@ 确保它是 JID 的一部分
	re := regexp.MustCompile(`:\d+@`)
	lid = re.ReplaceAllString(lidStr, "@")

	fmt.Printf("real lid is: %s\n", lid)
}

func printUserInfo() {
	pushName := cli.Store.PushName
	if pushName == "" {
		contact, err := cli.Store.Contacts.GetContact(context.TODO(), *cli.Store.ID)
		if err == nil {
			pushName = contact.PushName
		}
	}
	ProtoOutput(MsgPushName, map[string]any{"name": pushName})
	ProtoOutput(MsgPhoneNumber, map[string]any{"number": cli.Store.ID.ToNonAD().User})
}

func parseJID(arg string) (types.JID, bool) {
	if arg[0] == '+' {
		arg = arg[1:]
	}
	if !strings.ContainsRune(arg, '@') {
		return types.NewJID(arg, types.DefaultUserServer), true
	} else {
		recipient, err := types.ParseJID(arg)
		if err != nil {
			log.Errorf("Invalid JID %s: %v", arg, err)
			return recipient, false
		} else if recipient.User == "" {
			log.Errorf("Invalid JID %s: no server specified", arg)
			return recipient, false
		}
		return recipient, true
	}
}

// avatarFailReason 把 GetProfilePictureInfo 的错误归成 Server 可消费的短码。
//
//	unauthorized —— 对方隐私设置不让你看（确定性：重试也不会成功）
//	not_set      —— 对方没设头像 / 对你不可见（确定性）
//	timeout      —— 请求超时（临时性）
//	error        —— 其它（协议异常、连接抖动；临时性）
//
// Server 只在**确定性失败**时清空已存头像；临时性失败保留旧 URL（App 的 Glide 对失效 URL
// 会自己退回占位图），避免一次网络抖动把一批本来有效的头像抹掉。
func avatarFailReason(err error) string {
	switch {
	case err == nil:
		return "not_set"
	case errors.Is(err, whatsmeow.ErrProfilePictureUnauthorized):
		return "unauthorized"
	case errors.Is(err, whatsmeow.ErrProfilePictureNotSet):
		return "not_set"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	default:
		return "error"
	}
}

func handleCmd(cmd string, args []string) {
	ctx := context.Background()
	switch cmd {
	// Set device display name shown in WhatsApp "Linked Devices" list.
	// Must be sent before pair-phone / require-qrcode for new registrations;
	// already-paired devices retain their name server-side and are unaffected.
	case "set-logintype":
		if len(args) < 1 {
			log.Errorf("Usage: set-logintype <waTracker_android|wastgo_win> [deviceName]")
			return
		}
		switch args[0] {
		case "waTracker_android":
			// 可选第 2 参数 = 按马甲包指定的设备显示名（Java Server 按 packageName 解析后下发）；
			// 缺省回落 "WeSeen"（weseen 默认 / 旧客户端不传 packageName 的兜底）。
			if len(args) >= 2 {
				store.DeviceProps.Os = proto.String(args[1])
			} else {
				store.DeviceProps.Os = proto.String("WeSeen")
			}
		case "wastgo_win":
			store.DeviceProps.Os = proto.String("WastGo")
		default:
			log.Errorf("Unknown login type: %s", args[0])
			return
		}
		log.Infof("Device display name set to: %s", *store.DeviceProps.Os)

	case "enable-view-once":
		enableViewOnce = true
		ProtoOutput(MsgViewOnceEnabled, map[string]any{"enabled": true})
	case "disable-view-once":
		enableViewOnce = false
		ProtoOutput(MsgViewOnceEnabled, map[string]any{"enabled": false})
	case "enable-recover":
		// 与 enable-view-once 不同：这是「用户点过开始 + 有激活订单」后由 Java 显式下发，
		// 不要在连接建立时自动打开。
		recoverEnabled.Store(true)
		log.Infof("Recover enabled")
	case "disable-recover":
		// 只停采集，不删 outbox/已采数据（数据生命周期由 Java 的清理任务负责）
		recoverEnabled.Store(false)
		log.Infof("Recover disabled")
	case "enable-unseen":
		// Unseen 的独立开关 + 联系人集合（args = 纯号码列表，可空）。
		// 与 Recover **互不影响**：这里不读写 recoverEnabled。
		unseenContacts.replace(args)
		unseenEnabled.Store(true)
		log.Infof("Unseen enabled (%d contacts)", unseenContacts.count())
	case "disable-unseen":
		unseenEnabled.Store(false)
		unseenContacts.replace(nil)
		log.Infof("Unseen disabled")
	case "recoverack":
		// Java 落库成功后回执：args[0] 是 ackId（messageId|eventType|eventAt）
		if len(args) >= 1 {
			recoverOutboxAck(args[0])
		}
	case "pair-phone":
		if len(args) < 1 {
			log.Errorf("Usage: pair-phone <number>")
			return
		}
		beginPairAttempt()
		// 🔴 会话已老化时先换一条新 websocket 再要码（2026-11-11）：
		// pair-phone 只重置「码龄」，不重置 WhatsApp 侧 websocket 的寿命（从 Connect 起约 210s）。
		// 在一条只剩十几秒的 socket 上重发配对码，用户必然输不完，断开还会被 Java 判成
		// 「出码后网络中断」。Disconnect() 是预期断开，不会派发 events.Disconnected，
		// 因此不会额外产生一条 pairError。
		if cli.IsConnected() {
			if ageMs, ok := loginSessionAge(); ok && ageMs >= loginSessionRefreshMs {
				log.Infof("Login session is %ds old (limit %ds), reconnecting before issuing a new pairing code",
					ageMs/1000, loginSessionRefreshMs/1000)
				cli.Disconnect()
			}
		}
		if !cli.IsConnected() {
			err := cli.Connect()
			if err != nil {
				log.Errorf("Failed to connect: %v", err)
				// 连接失败也必须通知 Java（pairError → loginTimeout），否则 SSE 会一直挂起，
				// 后续同手机号重试只会拿到缓存里的空 linkCode 而进入绑定页。
				emitPairError("pair_request", "connect_failed", err.Error(), 0)
				return
			}
			// Connect 返回时 socket 已建立，同步记下会话起点。
			// （登录期不会派发 events.Connected —— handleConnectSuccess 对未配对设备直接 return，
			// 所以这个是配对阶段唯一的会话起点写入点，不能省。）
			markLoginSessionStart()
			log.Infof("Client is ready")
			//time.Sleep(2 * time.Second)
		}
		// PairPhone 必须使用浏览器类型（code pairing 是 WhatsApp 浏览器端功能）
		// 服务器校验 companion_platform_display 必须为 "Browser (OS)" 格式，否则返回 400
		// 注意：这里的浏览器身份 ≠ DeviceProps.PlatformType（后者控制 view-once 等设备能力，独立于配对阶段）
		linkingCode, err := cli.PairPhone(ctx, args[0], true, whatsmeow.PairClientChrome, "Chrome (Linux)")
		if err != nil {
			// reason 只标「请求阶段失败」，真正的细分原因在 error 原文里
			// （info query returned status N / websocket not connected / ...），
			// 由 Java 的 LinkFailureClassifier 按文本归并。
			emitPairError("pair_request", "pair_request_failed", err.Error(), 0)
			return
		}
		if linkingCode == "" {
			// 兜底：即使 PairPhone 返回空 code，也不下发空串，按 pairError 处理
			log.Errorf("PairPhone returned empty linking code")
			emitPairError("pair_request", "empty_code", "empty linking code", 0)
			return
		}
		ProtoOutput(MsgLinkingCode, map[string]any{"code": linkingCode})
		markPairCodeIssued()
	case "require-qrcode":
		if cli.IsConnected() {
			log.Errorf("Already connected, can't start QR login")
			return
		}
		qrChan, err := cli.GetQRChannel(context.Background())
		if err != nil {
			log.Errorf("Failed to get QR channel: %v", err)
			return
		}
		go func() {
			for evt := range qrChan {
				if evt.Event == whatsmeow.QRChannelEventCode {
					ProtoOutput(MsgQrCode, map[string]any{"code": evt.Code})
					printQRCode(evt.Code)
				} else {
					log.Infof("QR channel result: %s", evt.Event)
					if evt.Event == whatsmeow.QRChannelTimeout.Event {
						ProtoOutput(MsgQrTimeout, map[string]any{})
					}
				}
			}
		}()
		err = cli.Connect()
		if err != nil {
			log.Errorf("Failed to connect: %v", err)
		} else {
			markLoginSessionStart()
			log.Infof("Client is ready")
		}
	case "reconnect":
		cli.Disconnect()
		err := cli.Connect()
		if err != nil {
			log.Errorf("Failed to connect: %v", err)
		}
	case "logout":
		err := cli.Logout(ctx)
		if err != nil {
			log.Errorf("Error logging out: %v", err)
		} else {
			ProtoOutput(MsgLogoutSuccess, map[string]any{})
		}
	case "appstate":
		if len(args) < 1 {
			log.Errorf("Usage: appstate <types...>")
			return
		}
		names := []appstate.WAPatchName{appstate.WAPatchName(args[0])}
		if args[0] == "all" {
			names = []appstate.WAPatchName{appstate.WAPatchRegular, appstate.WAPatchRegularHigh, appstate.WAPatchRegularLow, appstate.WAPatchCriticalUnblockLow, appstate.WAPatchCriticalBlock}
		}
		resync := len(args) > 1 && args[1] == "resync"
		for _, name := range names {
			err := cli.FetchAppState(ctx, name, resync, false)
			if err != nil {
				log.Errorf("Failed to sync app state: %v", err)
			}
		}
	case "request-appstate-key":
		if len(args) < 1 {
			log.Errorf("Usage: request-appstate-key <ids...>")
			return
		}
		var keyIDs = make([][]byte, len(args))
		for i, id := range args {
			decoded, err := hex.DecodeString(id)
			if err != nil {
				log.Errorf("Failed to decode %s as hex: %v", id, err)
				return
			}
			keyIDs[i] = decoded
		}
		cli.DangerousInternals().RequestAppStateKeys(context.Background(), keyIDs)
	case "unavailable-request":
		if len(args) < 3 {
			log.Errorf("Usage: unavailable-request <chat JID> <sender JID> <message ID>")
			return
		}
		chat, ok := parseJID(args[0])
		if !ok {
			return
		}
		sender, ok := parseJID(args[1])
		if !ok {
			return
		}
		resp, err := cli.SendMessage(
			context.Background(),
			cli.Store.ID.ToNonAD(),
			cli.BuildUnavailableMessageRequest(chat, sender, args[2]),
			whatsmeow.SendRequestExtra{Peer: true},
		)
		fmt.Println(resp)
		fmt.Println(err)
	case "checklogin":
		// attach 对账：Java 在 attach 后问一次「本地还有没有已配对会话」。
		// 只用于发现 sub_user=is_login 但 store 已被 LoggedOut 删除的分裂态；
		// 断线重连/正常重启时必须仍返回 true，所以判据是 Store.ID 而非 IsLoggedIn()。
		linked := cli != nil && cli.Store != nil && cli.Store.ID != nil
		ProtoOutput(MsgLoginState, map[string]any{
			"linked": linked,
		})
	case "checkuser":
		if len(args) < 1 {
			log.Errorf("Usage: checkuser <phone numbers...>")
			return
		}
		resp, err := cli.IsOnWhatsApp(ctx, args)
		if err != nil {
			log.Errorf("Failed to check if users are on WhatsApp: %v", err)
		} else {
			// 记录已响应的号码（去掉 + 前缀），用于补发未返回的号码
			respondedPhones := make(map[string]bool, len(resp))
			for _, item := range resp {
				data := map[string]any{
					"query": item.Query,
					"isIn":  item.IsIn,
					"jid":   searchPhoneNum(ctx, item.JID),
				}
				if item.VerifiedName != nil {
					data["businessName"] = item.VerifiedName.Details.GetVerifiedName()
				}
				ProtoOutput(MsgCheckUser, data)
				respondedPhones[strings.TrimPrefix(item.Query, "+")] = true
			}
			// 对于 WhatsApp 服务器未返回的号码（未注册等情况），补发 isIn=false
			for _, phone := range args {
				cleanPhone := strings.TrimPrefix(phone, "+")
				if !respondedPhones[cleanPhone] {
					log.Infof("checkuser: phone %s not in response, emitting isIn=false", cleanPhone)
					ProtoOutput(MsgCheckUser, map[string]any{
						"query": cleanPhone,
						"isIn":  false,
						"jid":   cleanPhone + "@s.whatsapp.net",
					})
				}
			}
		}
	case "querypresence":
		// 输出当前每 JID 的订阅状态 + presence 新鲜度快照，供 Web 管理后台判断监听有效性。
		// 合并两个来源：subscribedJIDs（订阅是否建立，来自 PresenceManager）+ latest/lastArrival
		// （最新状态与实时事件到达时刻，来自 PresenceCache）。jid 均为完整 JID 字符串。
		subscribed := presenceMgr.Snapshot()
		cacheSnap := presenceCache.Snapshot()
		items := make([]map[string]any, 0, len(subscribed)+len(cacheSnap))
		seen := make(map[string]bool, len(subscribed)+len(cacheSnap))
		for jid := range subscribed {
			item := map[string]any{"jid": jid, "subscribed": true}
			if ev, ok := cacheSnap[jid]; ok {
				for k, v := range ev {
					item[k] = v
				}
			}
			items = append(items, item)
			seen[jid] = true
		}
		for jid, ev := range cacheSnap {
			if seen[jid] {
				continue
			}
			item := map[string]any{"jid": jid, "subscribed": false}
			for k, v := range ev {
				item[k] = v
			}
			items = append(items, item)
		}
		ProtoOutput(MsgPresenceStatus, map[string]any{
			"count": len(items),
			"items": items,
		})
	case "freeosmemory":
		// 手动触发一次 debug.FreeOSMemory()，打印前后的堆指标 —— 用于**实测**「不重启能还回多少 RSS」。
		// 这不是定时任务：每进程约 10~16MB 是与活跃数据无关的固定开销（二进制/immortal metadata/
		// glibc+cgo arena），可回收的只有「heap 区域驻留 − 活堆」，线上实测上限约 1.9MB/进程，
		// 碎片化后实际更少。详见 doc/ls_server2内存昨日今日差异归因与daemon判活修复方案.md §五。
		// 用法：Web 端「Go 进程 → 调试控制台」执行 `freeosmemory`，或 `debug freeosmemory`。
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		debug.FreeOSMemory()
		runtime.ReadMemStats(&after)
		released := uint64(0)
		if before.HeapIdle > after.HeapIdle { // 防无符号下溢（理论上 FreeOSMemory 只会归还，不会增长）
			released = (before.HeapIdle - after.HeapIdle) >> 20
		}
		fmt.Printf("[freeosmemory] heapSys %d→%d MB, heapInuse %d→%d MB, heapIdle %d→%d MB, released %d MB\n",
			before.HeapSys>>20, after.HeapSys>>20,
			before.HeapInuse>>20, after.HeapInuse>>20,
			before.HeapIdle>>20, after.HeapIdle>>20,
			released)
	//case "checkupdate":
	//	resp, err := cli.CheckUpdate()
	//	if err != nil {
	//		log.Errorf("Failed to check for updates: %v", err)
	//	} else {
	//		log.Debugf("Version data: %#v", resp)
	//		if resp.ParsedVersion == store.GetWAVersion() {
	//			log.Infof("Client is up to date")
	//		} else if store.GetWAVersion().LessThan(resp.ParsedVersion) {
	//			log.Warnf("Client is outdated")
	//		} else {
	//			log.Infof("Client is newer than latest")
	//		}
	//	}
	case "refreshpresence":
		// 唤醒被 WhatsApp 冻结的 presence 推送：整条 websocket 重连，
		// events.Connected 会重发 available 并 ResubscribeAll，拿到全部联系人的最新快照。
		// 实测联系人改隐私后，重复 subscribepresence / available 信标都无法解除已订阅
		// 连接的冻结，只有新连接重订阅能拿到新快照（重连不重新配对、约 2s 恢复）。
		// Connect 失败必须退避重试：Disconnect 是预期断开（不触发 autoReconnect），
		// 这里只尝试一次的话，一次网络抖动/TLS 超时就会让该用户 websocket 永久断开。
		if cli == nil || !cli.IsLoggedIn() {
			log.Warnf("refreshpresence skipped: not logged in")
			return
		}
		if !presenceRefreshReconnecting.CompareAndSwap(false, true) {
			log.Infof("Presence refresh already reconnecting, skip duplicate request")
			return
		}
		log.Infof("Presence refresh: reconnecting to reset presence subscriptions")
		go func() {
			defer presenceRefreshReconnecting.Store(false)
			cli.Disconnect()
			reconnectPresenceWithRetry()
		}()
	case "subscribepresence":
		if len(args) < 1 {
			log.Errorf("Usage: subscribepresence <jid>")
			return
		}
		jidStr := args[0]
		// 重新添加 observer（该 JID 仍带退订标记）：
		// 软退订未移除服务器侧订阅，直接重订会被服务器视为「已订阅」的冗余请求、不重推
		// 当前 presence，新 observer 的 onlineState 卡在 isReading。先协议退订再订阅，
		// 强制服务器把本次订阅当作全新订阅处理并重推当前状态。
		wasReAdd := presenceMgr.IsUnsubscribed(jidStr)
		if wasReAdd {
			if jid, ok := parseJID(jidStr); ok {
				if err := cli.UnsubscribePresence(ctx, jid); err != nil {
					log.Warnf("Failed to protocol-unsubscribe before re-subscribe for %s: %v", jidStr, err)
				} else {
					log.Infof("Protocol-unsubscribed %s before re-subscribe", jidStr)
				}
			}
		}
		if err := presenceMgr.Subscribe(jidStr); err != nil {
			// 粘性订阅已记录 JID，本次仅发送失败（多为断线窗口）：不阻断后续逻辑，
			// 重连后 ResubscribeAll 会补发。真正不可恢复的失败由 5s 兜底重连处理。
			log.Warnf("Failed to send subscribe presence for %s: %v (will be retried on reconnect)", jidStr, err)
		}
		// 重新订阅 = 取消退订标记（删除后重新添加的 observer 恢复事件处理）。
		// 即使本次 send 失败也清除标记：JID 已粘性入 subscribedJIDs，重连后
		// ResubscribeAll 会补发，presence handler 也恢复对该 JID 事件的处理。
		presenceMgr.ClearUnsubscribed(jidStr)
		if wasReAdd {
			// 标记为下次 ResubscribeAll 的优先重订阅对象：兜底重连后该 JID 的 fresh
			// presence 最先到达，onlineState 尽快恢复（ResubscribeAll 的 map 遍历顺序
			// 随机，不标记时重加 JID 可能被排到最后才重订，恢复被 N×300ms 拖慢）。
			presenceMgr.MarkPriority(jidStr)
			// 兜底：协议退订实测无效（服务器不响应停推→重推语义），presence 基本不会
			// 在窗口内到达，重连是唯一可靠机制。等待窗口从 5s 压缩到 2s：既保留「若有
			// presence 到达（巧合实时状态变更 / 未来服务器采纳协议退订）则跳过重连」的
			// 自适应，又避免每次重加白白空等 5s。连接不在线（已登出/被顶号/进程退出中）
			// 时跳过。
			subscribedAt := time.Now()
			go func() {
				time.Sleep(2 * time.Second)
				if !cli.IsConnected() {
					return
				}
				if !presenceCache.HasFreshEvent(jidStr, subscribedAt) {
					log.Warnf("No presence for re-added %s within 2s, forcing reconnect", jidStr)
					cli.Disconnect()
					if err := cli.Connect(); err != nil {
						log.Errorf("Failed to reconnect for presence refresh: %v", err)
					}
				}
			}()
		}
	case "enable-status-track":
		statusTrackEnabled.Store(true)
		log.Infof("Status track enabled")
	case "disable-status-track":
		// 只停采集，**不删已采集的数据**（套餐有效期内始终保留，只有宽限期到期才清）
		statusTrackEnabled.Store(false)
		log.Infof("Status track disabled")
	case "syncstatusobservers":
		// 全量覆盖（Java 侧唯一的同步方式）：空参数列表 = 清空集合，同样下发。
		// 增量同步一旦漏一次就是**静默**不一致（「某些联系人永远收不到动态」，无任何报错），
		// 故 Java 侧只提供全量覆盖，add/remove 仅作调试命令保留。
		statusObservers.replace(args)
		log.Infof("Status observers synced, count: %d", statusObservers.count())
	case "addstatusobserver":
		if len(args) < 1 {
			log.Errorf("Usage: addstatusobserver <jid>")
			return
		}
		statusObservers.add(normalizeStatusJid(args[0]))
		log.Infof("Status observer added: %s (count %d)", args[0], statusObservers.count())
	case "removestatusobserver":
		if len(args) < 1 {
			log.Errorf("Usage: removestatusobserver <jid>")
			return
		}
		statusObservers.remove(normalizeStatusJid(args[0]))
		log.Infof("Status observer removed: %s (count %d)", args[0], statusObservers.count())
	case "statusack":
		// Java 已落库（或已明确判定丢弃）→ 删除 outbox 记录，停止重放
		if len(args) < 1 {
			log.Errorf("Usage: statusack <statusId>")
			return
		}
		statusOutboxAck(args[0])
	case "unsubscribepresence":
		// 删除/改号 observer 的退订，两层：
		//   A. 协议级退订（新增）：向服务器发送 <presence type="unsubscribe">，停止该 JID 的
		//      presence 推送。软退订无法移除服务器侧订阅，重加时 subscribe 会被视为冗余请求
		//      而不重推当前状态（卡 isReading），协议退订从根上解决（见 subscribe 命令注释）。
		//   B. 软退订（保留）：
		//      1. 移出 subscribedJIDs —— 重连后不再重订；
		//      2. 标记退订 —— presence handler 跳过该 JID，不再缓存/重放；
		//      3. 清空 PresenceCache —— 抹掉已滞留的该 JID 事件。
		if len(args) < 1 {
			log.Errorf("Usage: unsubscribepresence <jid>")
			return
		}
		jidStr := args[0]
		if jid, ok := parseJID(jidStr); ok {
			if err := cli.UnsubscribePresence(ctx, jid); err != nil {
				log.Warnf("Failed to protocol-unsubscribe presence for %s: %v", jidStr, err)
			} else {
				log.Infof("Protocol-unsubscribed presence for %s", jidStr)
			}
		}
		presenceMgr.Unsubscribe(jidStr)
		presenceMgr.MarkUnsubscribed(jidStr)
		presenceCache.Remove(jidStr)
		log.Infof("Soft-unsubscribed presence for %s", jidStr)
	case "presence":
		if len(args) == 0 {
			log.Errorf("Usage: presence <available/unavailable>")
			return
		}
		fmt.Println(cli.SendPresence(ctx, types.Presence(args[0])))
	case "chatpresence":
		if len(args) == 2 {
			args = append(args, "")
		} else if len(args) < 2 {
			log.Errorf("Usage: chatpresence <jid> <composing/paused> [audio]")
			return
		}
		jid, _ := types.ParseJID(args[0])
		fmt.Println(cli.SendChatPresence(ctx, jid, types.ChatPresence(args[1]), types.ChatPresenceMedia(args[2])))
	case "privacysettings":
		// 可选参数 fresh：忽略进程内隐私缓存，直接向 WhatsApp 重新拉取。
		// 不带参数保持旧行为（读缓存），向后兼容 debug privacysettings 的既有调用方。
		fresh := len(args) > 0 && (args[0] == "fresh" || args[0] == "true" || args[0] == "1")
		resp, err := cli.TryFetchPrivacySettings(ctx, fresh)
		if err != nil {
			fmt.Println(err)
		} else {
			fmt.Printf("%+v\n", resp)
		}
	case "setprivacysetting":
		if len(args) < 2 {
			log.Errorf("Usage: setprivacysetting <setting> <value>")
			return
		}
		setting := types.PrivacySettingType(args[0])
		value := types.PrivacySetting(args[1])
		resp, err := cli.SetPrivacySetting(ctx, setting, value)
		if err != nil {
			fmt.Println(err)
		} else {
			fmt.Printf("%+v\n", resp)
		}
	case "getuser":
		if len(args) < 1 {
			log.Errorf("Usage: getuser <jids...>")
			return
		}
		var jids []types.JID
		for _, arg := range args {
			jid, ok := parseJID(arg)
			if !ok {
				return
			}
			jids = append(jids, jid)
		}
		resp, err := cli.GetUserInfo(ctx, jids)
		if err != nil {
			log.Errorf("Failed to get user info: %v", err)
		} else {
			for jid, info := range resp {
				log.Infof("%s: %+v", jid, info)
			}
		}
	case "mediaconn":
		conn, err := cli.DangerousInternals().RefreshMediaConn(ctx, false)
		if err != nil {
			log.Errorf("Failed to get media connection: %v", err)
		} else {
			log.Infof("Media connection: %+v", conn)
		}
	case "raw":
		var node waBinary.Node
		if err := json.Unmarshal([]byte(strings.Join(args, " ")), &node); err != nil {
			log.Errorf("Failed to parse args as JSON into XML node: %v", err)
		} else if err = cli.DangerousInternals().SendNode(ctx, node); err != nil {
			log.Errorf("Error sending node: %v", err)
		} else {
			log.Infof("Node sent")
		}
	case "listnewsletters":
		newsletters, err := cli.GetSubscribedNewsletters(ctx)
		if err != nil {
			log.Errorf("Failed to get subscribed newsletters: %v", err)
			return
		}
		for _, newsletter := range newsletters {
			log.Infof("* %s: %s", newsletter.ID, newsletter.ThreadMeta.Name.Text)
		}
	case "getnewsletter":
		jid, ok := parseJID(args[0])
		if !ok {
			return
		}
		meta, err := cli.GetNewsletterInfo(ctx, jid)
		if err != nil {
			log.Errorf("Failed to get info: %v", err)
		} else {
			log.Infof("Got info: %+v", meta)
		}
	case "getnewsletterinvite":
		meta, err := cli.GetNewsletterInfoWithInvite(ctx, args[0])
		if err != nil {
			log.Errorf("Failed to get info: %v", err)
		} else {
			log.Infof("Got info: %+v", meta)
		}
	case "livesubscribenewsletter":
		if len(args) < 1 {
			log.Errorf("Usage: livesubscribenewsletter <jid>")
			return
		}
		jid, ok := parseJID(args[0])
		if !ok {
			return
		}
		dur, err := cli.NewsletterSubscribeLiveUpdates(context.TODO(), jid)
		if err != nil {
			log.Errorf("Failed to subscribe to live updates: %v", err)
		} else {
			log.Infof("Subscribed to live updates for %s for %s", jid, dur)
		}
	case "getnewslettermessages":
		if len(args) < 1 {
			log.Errorf("Usage: getnewslettermessages <jid> [count] [before id]")
			return
		}
		jid, ok := parseJID(args[0])
		if !ok {
			return
		}
		count := 100
		var err error
		if len(args) > 1 {
			count, err = strconv.Atoi(args[1])
			if err != nil {
				log.Errorf("Invalid count: %v", err)
				return
			}
		}
		var before types.MessageServerID
		if len(args) > 2 {
			before, err = strconv.Atoi(args[2])
			if err != nil {
				log.Errorf("Invalid message ID: %v", err)
				return
			}
		}
		messages, err := cli.GetNewsletterMessages(ctx, jid, &whatsmeow.GetNewsletterMessagesParams{Count: count, Before: before})
		if err != nil {
			log.Errorf("Failed to get messages: %v", err)
		} else {
			for _, msg := range messages {
				log.Infof("%d: %+v (viewed %d times)", msg.MessageServerID, msg.Message, msg.ViewsCount)
			}
		}
	case "createnewsletter":
		if len(args) < 1 {
			log.Errorf("Usage: createnewsletter <name>")
			return
		}
		resp, err := cli.CreateNewsletter(ctx, whatsmeow.CreateNewsletterParams{
			Name: strings.Join(args, " "),
		})
		if err != nil {
			log.Errorf("Failed to create newsletter: %v", err)
		} else {
			log.Infof("Created newsletter %+v", resp)
		}
	case "getavatar":
		if len(args) < 1 {
			log.Errorf("Usage: getavatar <jid> [existing ID] [--preview] [--community]")
			return
		}
		jid, ok := parseJID(args[0])
		if !ok {
			return
		}
		existingID := ""
		if len(args) > 2 {
			existingID = args[2]
		}
		var preview, isCommunity bool
		for _, arg := range args {
			if arg == "--preview" {
				preview = true
			} else if arg == "--community" {
				isCommunity = true
			}
		}
		pic, err := cli.GetProfilePictureInfo(ctx, jid, &whatsmeow.GetProfilePictureParams{
			Preview:     preview,
			IsCommunity: isCommunity,
			ExistingID:  existingID,
		})
		if err != nil {
			// 打到 Debug：对方隐藏头像很常见，Error 级别会刷屏；排查时开 Debug 即可。
			// proto 里带 reason，Server 据此决定失败时要不要清空已存头像（见 avatarFailReason）。
			log.Debugf("Failed to get avatar for %s: %v", jid, err)
			ProtoOutput(MsgGetAvatarFail, map[string]any{
				"jid":    searchPhoneNum(ctx, jid),
				"reason": avatarFailReason(err),
			})
		} else if pic != nil {
			ProtoOutput(MsgGetAvatar, map[string]any{"jid": searchPhoneNum(ctx, jid), "url": pic.URL})
		} else {
			ProtoOutput(MsgGetAvatarFail, map[string]any{
				"jid":    searchPhoneNum(ctx, jid),
				"reason": "not_set",
			})
		}
	case "getgroup":
		if len(args) < 1 {
			log.Errorf("Usage: getgroup <jid>")
			return
		}
		group, ok := parseJID(args[0])
		if !ok {
			return
		} else if group.Server != types.GroupServer {
			log.Errorf("Input must be a group JID (@%s)", types.GroupServer)
			return
		}
		resp, err := cli.GetGroupInfo(ctx, group)
		if err != nil {
			log.Errorf("Failed to get group info: %v", err)
		} else {
			log.Infof("Group info: %+v", resp)
		}
	case "subgroups":
		if len(args) < 1 {
			log.Errorf("Usage: subgroups <jid>")
			return
		}
		group, ok := parseJID(args[0])
		if !ok {
			return
		} else if group.Server != types.GroupServer {
			log.Errorf("Input must be a group JID (@%s)", types.GroupServer)
			return
		}
		resp, err := cli.GetSubGroups(ctx, group)
		if err != nil {
			log.Errorf("Failed to get subgroups: %v", err)
		} else {
			for _, sub := range resp {
				log.Infof("Subgroup: %+v", sub)
			}
		}
	case "communityparticipants":
		if len(args) < 1 {
			log.Errorf("Usage: communityparticipants <jid>")
			return
		}
		group, ok := parseJID(args[0])
		if !ok {
			return
		} else if group.Server != types.GroupServer {
			log.Errorf("Input must be a group JID (@%s)", types.GroupServer)
			return
		}
		resp, err := cli.GetLinkedGroupsParticipants(ctx, group)
		if err != nil {
			log.Errorf("Failed to get community participants: %v", err)
		} else {
			log.Infof("Community participants: %+v", resp)
		}
	case "listgroups":
		groups, err := cli.GetJoinedGroups(ctx)
		if err != nil {
			log.Errorf("Failed to get group list: %v", err)
		} else {
			for _, group := range groups {
				log.Infof("%+v", group)
			}
		}
	case "getinvitelink":
		if len(args) < 1 {
			log.Errorf("Usage: getinvitelink <jid> [--reset]")
			return
		}
		group, ok := parseJID(args[0])
		if !ok {
			return
		} else if group.Server != types.GroupServer {
			log.Errorf("Input must be a group JID (@%s)", types.GroupServer)
			return
		}
		resp, err := cli.GetGroupInviteLink(ctx, group, len(args) > 1 && args[1] == "--reset")
		if err != nil {
			log.Errorf("Failed to get group invite link: %v", err)
		} else {
			log.Infof("Group invite link: %s", resp)
		}
	case "queryinvitelink":
		if len(args) < 1 {
			log.Errorf("Usage: queryinvitelink <link>")
			return
		}
		resp, err := cli.GetGroupInfoFromLink(ctx, args[0])
		if err != nil {
			log.Errorf("Failed to resolve group invite link: %v", err)
		} else {
			log.Infof("Group info: %+v", resp)
		}
	case "querybusinesslink":
		if len(args) < 1 {
			log.Errorf("Usage: querybusinesslink <link>")
			return
		}
		resp, err := cli.ResolveBusinessMessageLink(ctx, args[0])
		if err != nil {
			log.Errorf("Failed to resolve business message link: %v", err)
		} else {
			log.Infof("Business info: %+v", resp)
		}
	case "joininvitelink":
		if len(args) < 1 {
			log.Errorf("Usage: acceptinvitelink <link>")
			return
		}
		groupID, err := cli.JoinGroupWithLink(ctx, args[0])
		if err != nil {
			log.Errorf("Failed to join group via invite link: %v", err)
		} else {
			log.Infof("Joined %s", groupID)
		}
	//case "updateparticipant":
	//	if len(args) < 3 {
	//		log.Errorf("Usage: updateparticipant <jid> <action> <numbers...>")
	//		return
	//	}
	//	jid, ok := parseJID(args[0])
	//	if !ok {
	//		return
	//	}
	//	action := whatsmeow.ParticipantChange(args[1])
	//	switch action {
	//	case whatsmeow.ParticipantChangeAdd, whatsmeow.ParticipantChangeRemove, whatsmeow.ParticipantChangePromote, whatsmeow.ParticipantChangeDemote:
	//	default:
	//		log.Errorf("Valid actions: add, remove, promote, demote")
	//		return
	//	}
	//	users := make([]types.JID, len(args)-2)
	//	for i, arg := range args[2:] {
	//		users[i], ok = parseJID(arg)
	//		if !ok {
	//			return
	//		}
	//	}
	//	resp, err := cli.UpdateGroupParticipants(jid, users, action)
	//	if err != nil {
	//		log.Errorf("Failed to add participant: %v", err)
	//		return
	//	}
	//	for _, item := range resp {
	//		if action == whatsmeow.ParticipantChangeAdd && item.Error == 403 && item.AddRequest != nil {
	//			log.Infof("Participant is private: %d %s %s %v", item.Error, item.JID, item.AddRequest.Code, item.AddRequest.Expiration)
	//			cli.SendMessage(context.TODO(), item.JID, &waProto.Message{
	//				GroupInviteMessage: &waProto.GroupInviteMessage{
	//					InviteCode:       proto.String(item.AddRequest.Code),
	//					InviteExpiration: proto.Int64(item.AddRequest.Expiration.Unix()),
	//					GroupJid:         proto.String(jid.String()),
	//					GroupName:        proto.String("Test group"),
	//					Caption:          proto.String("This is a test group"),
	//				},
	//			})
	//		} else if item.Error == 409 {
	//			log.Infof("Participant already in group: %d %s %+v", item.Error, item.JID)
	//		} else if item.Error == 0 {
	//			log.Infof("Added participant: %d %s %+v", item.Error, item.JID)
	//		} else {
	//			log.Infof("Unknown status: %d %s %+v", item.Error, item.JID)
	//		}
	//	}
	case "getrequestparticipant":
		if len(args) < 1 {
			log.Errorf("Usage: getrequestparticipant <jid>")
			return
		}
		group, ok := parseJID(args[0])
		if !ok {
			log.Errorf("Invalid JID")
			return
		}
		resp, err := cli.GetGroupRequestParticipants(ctx, group)
		if err != nil {
			log.Errorf("Failed to get request participants: %v", err)
		} else {
			log.Infof("Request participants: %+v", resp)
		}
	case "getstatusprivacy":
		resp, err := cli.GetStatusPrivacy(ctx)
		fmt.Println(err)
		fmt.Println(resp)
	case "setdisappeartimer":
		if len(args) < 2 {
			log.Errorf("Usage: setdisappeartimer <jid> <days>")
			return
		}
		days, err := strconv.Atoi(args[1])
		if err != nil {
			log.Errorf("Invalid duration: %v", err)
			return
		}
		recipient, ok := parseJID(args[0])
		if !ok {
			return
		}
		err = cli.SetDisappearingTimer(ctx, recipient, time.Duration(days)*24*time.Hour, time.Now())
		if err != nil {
			log.Errorf("Failed to set disappearing timer: %v", err)
		}
	case "setdefaultdisappeartimer":
		if len(args) < 1 {
			log.Errorf("Usage: setdefaultdisappeartimer <days>")
			return
		}
		days, err := strconv.Atoi(args[0])
		if err != nil {
			log.Errorf("Invalid duration: %v", err)
			return
		}
		err = cli.SetDefaultDisappearingTimer(ctx, time.Duration(days)*24*time.Hour)
		if err != nil {
			log.Errorf("Failed to set default disappearing timer: %v", err)
		}
	case "send":
		if len(args) < 2 {
			log.Errorf("Usage: send <jid> <text>")
			return
		}
		recipient, ok := parseJID(args[0])
		if !ok {
			return
		}
		msg := &waProto.Message{Conversation: proto.String(strings.Join(args[1:], " "))}
		resp, err := cli.SendMessage(context.Background(), recipient, msg)
		if err != nil {
			log.Errorf("Error sending message: %v", err)
		} else {
			log.Infof("Message sent (server timestamp: %s)", resp.Timestamp)
		}
	case "sendpoll":
		if len(args) < 7 {
			log.Errorf("Usage: sendpoll <jid> <max answers> <question> -- <option 1> / <option 2> / ...")
			return
		}
		recipient, ok := parseJID(args[0])
		if !ok {
			return
		}
		maxAnswers, err := strconv.Atoi(args[1])
		if err != nil {
			log.Errorf("Number of max answers must be an integer")
			return
		}
		remainingArgs := strings.Join(args[2:], " ")
		question, optionsStr, _ := strings.Cut(remainingArgs, "--")
		question = strings.TrimSpace(question)
		options := strings.Split(optionsStr, "/")
		for i, opt := range options {
			options[i] = strings.TrimSpace(opt)
		}
		resp, err := cli.SendMessage(context.Background(), recipient, cli.BuildPollCreation(question, options, maxAnswers))
		if err != nil {
			log.Errorf("Error sending message: %v", err)
		} else {
			log.Infof("Message sent (server timestamp: %s)", resp.Timestamp)
		}
	//case "react":
	//	if len(args) < 3 {
	//		log.Errorf("Usage: react <jid> <message ID> <reaction>")
	//		return
	//	}
	//	recipient, ok := parseJID(args[0])
	//	if !ok {
	//		return
	//	}
	//	messageID := args[1]
	//	fromMe := false
	//	if strings.HasPrefix(messageID, "me:") {
	//		fromMe = true
	//		messageID = messageID[len("me:"):]
	//	}
	//	reaction := args[2]
	//	if reaction == "remove" {
	//		reaction = ""
	//	}
	//	msg := &waProto.Message{
	//		ReactionMessage: &waProto.ReactionMessage{
	//			Key: &waProto.MessageKey{
	//				RemoteJid: proto.String(recipient.String()),
	//				FromMe:    proto.Bool(fromMe),
	//				Id:        proto.String(messageID),
	//			},
	//			Text:              proto.String(reaction),
	//			SenderTimestampMs: proto.Int64(time.Now().UnixMilli()),
	//		},
	//	}
	//	resp, err := cli.SendMessage(context.Background(), recipient, msg)
	//	if err != nil {
	//		log.Errorf("Error sending reaction: %v", err)
	//	} else {
	//		log.Infof("Reaction sent (server timestamp: %s)", resp.Timestamp)
	//	}
	case "revoke":
		if len(args) < 2 {
			log.Errorf("Usage: revoke <jid> <message ID>")
			return
		}
		recipient, ok := parseJID(args[0])
		if !ok {
			return
		}
		messageID := args[1]
		resp, err := cli.SendMessage(context.Background(), recipient, cli.BuildRevoke(recipient, types.EmptyJID, messageID))
		if err != nil {
			log.Errorf("Error sending revocation: %v", err)
		} else {
			log.Infof("Revocation sent (server timestamp: %s)", resp.Timestamp)
		}
	//case "sendimg":
	//	if len(args) < 2 {
	//		log.Errorf("Usage: sendimg <jid> <image path> [caption]")
	//		return
	//	}
	//	recipient, ok := parseJID(args[0])
	//	if !ok {
	//		return
	//	}
	//	data, err := os.ReadFile(args[1])
	//	if err != nil {
	//		log.Errorf("Failed to read %s: %v", args[0], err)
	//		return
	//	}
	//	var uploaded whatsmeow.UploadResponse
	//	if recipient.Server == types.NewsletterServer {
	//		uploaded, err = cli.UploadNewsletter(context.Background(), data, whatsmeow.MediaImage)
	//	} else {
	//		uploaded, err = cli.Upload(context.Background(), data, whatsmeow.MediaImage)
	//	}
	//	if err != nil {
	//		log.Errorf("Failed to upload file: %v", err)
	//		return
	//	}
	//	msg := &waProto.Message{ImageMessage: &waProto.ImageMessage{
	//		Caption:       proto.String(strings.Join(args[2:], " ")),
	//		Url:           proto.String(uploaded.URL),
	//		DirectPath:    proto.String(uploaded.DirectPath),
	//		MediaKey:      uploaded.MediaKey,
	//		Mimetype:      proto.String(http.DetectContentType(data)),
	//		FileEncSha256: uploaded.FileEncSHA256,
	//		FileSha256:    uploaded.FileSHA256,
	//		FileLength:    proto.Uint64(uint64(len(data))),
	//	}}
	//	resp, err := cli.SendMessage(context.Background(), recipient, msg, whatsmeow.SendRequestExtra{
	//		MediaHandle: uploaded.Handle,
	//	})
	//	if err != nil {
	//		log.Errorf("Error sending image message: %v", err)
	//	} else {
	//		log.Infof("Image message sent (server timestamp: %s)", resp.Timestamp)
	//	}
	case "setpushname":
		if len(args) == 0 {
			log.Errorf("Usage: setpushname <name>")
			return
		}
		err := cli.SendAppState(ctx, appstate.BuildSettingPushName(strings.Join(args, " ")))
		if err != nil {
			log.Errorf("Error setting push name: %v", err)
		} else {
			log.Infof("Push name updated")
		}
	case "setstatus":
		if len(args) == 0 {
			log.Errorf("Usage: setstatus <message>")
			return
		}
		err := cli.SetStatusMessage(ctx, strings.Join(args, " "))
		if err != nil {
			log.Errorf("Error setting status message: %v", err)
		} else {
			log.Infof("Status updated")
		}
	case "archive":
		if len(args) < 2 {
			log.Errorf("Usage: archive <jid> <action>")
			return
		}
		target, ok := parseJID(args[0])
		if !ok {
			return
		}
		action, err := strconv.ParseBool(args[1])
		if err != nil {
			log.Errorf("invalid second argument: %v", err)
			return
		}

		err = cli.SendAppState(ctx, appstate.BuildArchive(target, action, time.Time{}, nil))
		if err != nil {
			log.Errorf("Error changing chat's archive state: %v", err)
		}
	case "mute":
		if len(args) < 2 {
			log.Errorf("Usage: mute <jid> <action>")
			return
		}
		target, ok := parseJID(args[0])
		if !ok {
			return
		}
		action, err := strconv.ParseBool(args[1])
		if err != nil {
			log.Errorf("invalid second argument: %v", err)
			return
		}

		err = cli.SendAppState(ctx, appstate.BuildMute(target, action, 1*time.Hour))
		if err != nil {
			log.Errorf("Error changing chat's mute state: %v", err)
		}
	case "pin":
		if len(args) < 2 {
			log.Errorf("Usage: pin <jid> <action>")
			return
		}
		target, ok := parseJID(args[0])
		if !ok {
			return
		}
		action, err := strconv.ParseBool(args[1])
		if err != nil {
			log.Errorf("invalid second argument: %v", err)
			return
		}

		err = cli.SendAppState(ctx, appstate.BuildPin(target, action))
		if err != nil {
			log.Errorf("Error changing chat's pin state: %v", err)
		}
	case "getblocklist":
		blocklist, err := cli.GetBlocklist(ctx)
		if err != nil {
			log.Errorf("Failed to get blocked contacts list: %v", err)
		} else {
			log.Infof("Blocklist: %+v", blocklist)
		}
	case "block":
		if len(args) < 1 {
			log.Errorf("Usage: block <jid>")
			return
		}
		jid, ok := parseJID(args[0])
		if !ok {
			return
		}
		resp, err := cli.UpdateBlocklist(ctx, jid, events.BlocklistChangeActionBlock)
		if err != nil {
			log.Errorf("Error updating blocklist: %v", err)
		} else {
			log.Infof("Blocklist updated: %+v", resp)
		}
	case "unblock":
		if len(args) < 1 {
			log.Errorf("Usage: unblock <jid>")
			return
		}
		jid, ok := parseJID(args[0])
		if !ok {
			return
		}
		resp, err := cli.UpdateBlocklist(ctx, jid, events.BlocklistChangeActionUnblock)
		if err != nil {
			log.Errorf("Error updating blocklist: %v", err)
		} else {
			log.Infof("Blocklist updated: %+v", resp)
		}
	case "labelchat":
		if len(args) < 3 {
			log.Errorf("Usage: labelchat <jid> <labelID> <action>")
			return
		}
		jid, ok := parseJID(args[0])
		if !ok {
			return
		}
		labelID := args[1]
		action, err := strconv.ParseBool(args[2])
		if err != nil {
			log.Errorf("invalid third argument: %v", err)
			return
		}

		err = cli.SendAppState(ctx, appstate.BuildLabelChat(jid, labelID, action))
		if err != nil {
			log.Errorf("Error changing chat's label state: %v", err)
		}
	case "labelmessage":
		if len(args) < 4 {
			log.Errorf("Usage: labelmessage <jid> <labelID> <messageID> <action>")
			return
		}
		jid, ok := parseJID(args[0])
		if !ok {
			return
		}
		labelID := args[1]
		messageID := args[2]
		action, err := strconv.ParseBool(args[3])
		if err != nil {
			log.Errorf("invalid fourth argument: %v", err)
			return
		}

		err = cli.SendAppState(ctx, appstate.BuildLabelMessage(jid, labelID, messageID, action))
		if err != nil {
			log.Errorf("Error changing message's label state: %v", err)
		}
	case "editlabel":
		if len(args) < 4 {
			log.Errorf("Usage: editlabel <labelID> <name> <color> <action>")
			return
		}
		labelID := args[0]
		name := args[1]
		color, err := strconv.Atoi(args[2])
		if err != nil {
			log.Errorf("invalid third argument: %v", err)
			return
		}
		action, err := strconv.ParseBool(args[3])
		if err != nil {
			log.Errorf("invalid fourth argument: %v", err)
			return
		}

		err = cli.SendAppState(ctx, appstate.BuildLabelEdit(labelID, name, int32(color), action))
		if err != nil {
			log.Errorf("Error editing label: %v", err)
		}
	}
}

var startupTime = time.Now().Unix()

func handler(rawEvt interface{}) {
	ctx := context.Background()
	switch evt := rawEvt.(type) {
	case *events.AppStateSyncComplete:
		if len(cli.Store.PushName) > 0 && evt.Name == appstate.WAPatchCriticalBlock {
			err := cli.SendPresence(ctx, types.PresenceAvailable)
			if err != nil {
				log.Warnf("Failed to send available presence: %v", err)
			}
		}
	case *events.Connected:
		// ⚠️ 只有**已配对**的连接才会走到这里（connectionevents.handleConnectSuccess 在
		// !cli.paired 时直接 return），所以它只覆盖登录后的 autoReconnect / 手动重连。
		// 登录期（配对码 / QR）的会话起点在各自的 Connect 分支里 mark。
		markLoginSessionStart()
		if len(cli.Store.PushName) == 0 {
			return
		}
		// Send presence available when connecting.
		// This makes sure that outgoing messages always have the right pushname.
		// MsgLoginSuccess is now sent earlier via OnLoginSuccess callback in handleConnectSuccess.
		err := cli.SendPresence(ctx, types.PresenceAvailable)
		if err != nil {
			log.Warnf("Failed to send available presence: %v", err)
		}
		// Re-subscribe all tracked contacts after reconnect (subscriptions are lost on disconnect)
		go presenceMgr.ResubscribeAll()
	case *events.Disconnected:
		// 登录阶段（未完成 WhatsApp 关联）websocket 被服务器关闭 = 配对码已过期。
		// whatsmeow pair-code.go：二维码耗尽后登录 websocket 会被 WhatsApp 关闭，约 160 秒时限；
		// 此时 cli.Store.ID==nil → autoReconnect（client.go:618）直接 return，进程保持断开。
		// 若不通知 Java，App 要等 Server 5 分钟 emitter 超时才收到 loginTimeout（不准）。
		// 复用 pairError → Java ProcessUtils pairError 分支 → loginTimeout("pair error")
		// → App 立即显示「配对码已过期，重新发送」。登录成功后 isLoggedIn=true，
		// 运行期重连产生的 Disconnected 不命中此分支，无副作用。
		// QR 流程不受影响：qrchan.go 在 QR 码耗尽时走 cli.Disconnect()（预期断开），不派发此事件。
		if !cli.IsLoggedIn() {
			log.Warnf("Disconnected during login phase (pairing code expired ~160s), notifying Java via pairError")
			// 🔴 error 原文保持不变；是否「真过期」由 Java 按 code_issued + elapsed_ms 判定
			// （出码后很快断开 = 网络掉线，不是过期）。
			emitPairError("awaiting_code", "login_disconnected",
				"pairing code expired (login websocket closed)", 0)
		}

	// ---- 配对 / 连接阶段的失败事件（Phase 2） ----------------------------------
	// 🔴 这些事件**都不会**伴随 events.Disconnected：
	//   · pair.go:141-146 在 handlePair 失败时先 cli.Disconnect() 再派发 PairError，
	//     而 Disconnect() 内部 expectDisconnect() ⇒ connect() 不派发 Disconnected；
	//   · handleConnectFailure 的默认分支同样先 expectDisconnect()。
	// 所以不在这里单独处理，Java 就一条都收不到，只能等 5 分钟 emitter 超时。
	case *events.PairSuccess:
		// 配对成功：清掉尝试状态（不做任何通知；登录成功仍走 loginSuccess）。
		endPairAttempt()
	case *events.PairError:
		if cli.IsLoggedIn() {
			return
		}
		reason, status := pairFailureOf(evt.Error)
		log.Warnf("PairError (%s/%d): %v", reason, status, evt.Error)
		emitPairError("pair_complete", reason, evt.Error.Error(), status)
	case *events.TemporaryBan:
		if presenceRefreshReconnecting.Load() {
			log.Warnf("TemporaryBan during presence refresh (code=%d, expire=%v)", int(evt.Code), evt.Expire)
			if evt.Expire > 0 {
				presenceReconnectBanUntil.Store(time.Now().Add(evt.Expire).UnixMilli())
			}
			markPresenceReconnectFailure()
			return
		}
		if cli.IsLoggedIn() {
			return
		}
		log.Warnf("TemporaryBan (code=%d, expire=%v)", int(evt.Code), evt.Expire)
		emitPairError("connect", "temp_banned", evt.String(), int(evt.Code))
	case *events.ClientOutdated:
		if presenceRefreshReconnecting.Load() {
			log.Errorf("ClientOutdated during presence refresh (405)")
			markPresenceReconnectFailure()
			return
		}
		if cli.IsLoggedIn() {
			return
		}
		log.Warnf("ClientOutdated (405)")
		emitPairError("connect", "client_outdated", "client version outdated", 405)
	case *events.ConnectFailure:
		if presenceRefreshReconnecting.Load() {
			log.Warnf("ConnectFailure during presence refresh (reason=%d): %s", int(evt.Reason), evt.Message)
			markPresenceReconnectFailure()
			return
		}
		if cli.IsLoggedIn() {
			return
		}
		log.Warnf("ConnectFailure (reason=%d): %s", int(evt.Reason), evt.Message)
		emitPairError("connect", "connect_failure", evt.Message, int(evt.Reason))
	case *events.StreamError:
		if presenceRefreshReconnecting.Load() {
			log.Warnf("StreamError during presence refresh (code=%s)", evt.Code)
			markPresenceReconnectFailure()
			return
		}
		if cli.IsLoggedIn() {
			return
		}
		log.Warnf("StreamError (code=%s)", evt.Code)
		emitPairError("connect", "stream_error", evt.Code, 0)
	case *events.PushNameSetting:
		// Pushname changed mid-session: re-send presence to update server,
		// notify Java of new nickname. Not a login event.
		if len(cli.Store.PushName) == 0 {
			return
		}
		err := cli.SendPresence(ctx, types.PresenceAvailable)
		if err != nil {
			log.Warnf("Failed to send available presence: %v", err)
		}
		printUserInfo()
		parseRealLid()
	case *events.StreamReplaced:
		log.Warnf("Stream replaced (logged in elsewhere), notifying Java and exiting")
		ProtoOutput(MsgStreamReplaced, map[string]any{
			"reason": "logged_in_elsewhere",
		})
		cli.Disconnect()
		time.Sleep(3 * time.Second) // Give Java time to process the proto message
		os.Exit(42)
	case *events.LoggedOut:
		log.Warnf("Logged out event received (reason: %v), notifying Java and exiting", evt.Reason)
		ProtoOutput(MsgLoggedOut, map[string]any{
			"reason": evt.Reason.String(),
		})
		cli.Disconnect()
		time.Sleep(3 * time.Second)
		os.Exit(43)
	case *events.Message:
		// Status（WhatsApp 动态）分支必须**最先**处理并 return：动态是发往 status@broadcast 的
		// 普通消息，若落到下面的通用逻辑，会被当成「收到一条消息」上报 Java，把 observer 误标
		// ONLINE 并写一条脏 History（可行性验证文档 §3.3 记录的现存 bug）。
		if evt.Info.Chat == types.StatusBroadcastJID {
			handleStatusMessage(evt)
			return
		}
		// 消息恢复：REVOKE / MESSAGE_EDIT 必须在这里消费并 return（否则编辑会被规范化成
		// 「原消息 ID + 新内容」当普通消息上报，原文被静默覆盖）；普通/view-once 只是入队，
		// 返回 false，继续走下面的通用 receivedMessage（在线活动推断仍需要）。
		if handleRecoverMessage(evt) {
			return
		}
		metaParts := []string{fmt.Sprintf("pushname: %s", evt.Info.PushName), fmt.Sprintf("timestamp: %s", evt.Info.Timestamp)}
		if evt.Info.Type != "" {
			metaParts = append(metaParts, fmt.Sprintf("type: %s", evt.Info.Type))
		}
		if evt.Info.Category != "" {
			metaParts = append(metaParts, fmt.Sprintf("category: %s", evt.Info.Category))
		}
		if evt.IsViewOnce {
			metaParts = append(metaParts, "view once")
		}
		if evt.IsViewOnce {
			metaParts = append(metaParts, "ephemeral")
		}
		if evt.IsViewOnceV2 {
			metaParts = append(metaParts, "ephemeral (v2)")
		}
		if evt.IsDocumentWithCaption {
			metaParts = append(metaParts, "document with caption")
		}
		if evt.IsEdit {
			metaParts = append(metaParts, "edit")
		}

		// Debug log without JID to prevent keyword false-matching in Java parser
		log.Debugf("Received message %s (%s)", evt.Info.ID, strings.Join(metaParts, ", "))
		// Protocol output for Java Server (only useful metadata, no message body)
		ProtoOutput(MsgReceivedMessage, map[string]any{
			"msgId": evt.Info.ID,
			"jid":   searchPhoneNum(ctx, evt.Info.Sender),
		})

		if evt.Message.GetPollUpdateMessage() != nil {
			decrypted, err := cli.DecryptPollVote(ctx, evt)
			if err != nil {
				log.Errorf("Failed to decrypt vote: %v", err)
			} else {
				log.Infof("Selected options in decrypted vote:")
				for _, option := range decrypted.SelectedOptions {
					log.Infof("- %X", option)
				}
			}
		} else if evt.Message.GetEncReactionMessage() != nil {
			decrypted, err := cli.DecryptReaction(ctx, evt)
			if err != nil {
				log.Errorf("Failed to decrypt encrypted reaction: %v", err)
			} else {
				log.Infof("Decrypted reaction: %+v", decrypted)
			}
		}

		// todo 群组消息 预研
		//if evt.Info.Sender != evt.Info.Chat {
		//	groupInfo, err := cli.GetGroupInfo(ctx, evt.Info.Chat)
		//	if err == nil {
		//		fmt.Printf("收到群组消息！群名: %s\n", groupInfo.Name)
		//	}
		//	fmt.Println("current message is in group, group info: " + evt.Info.Chat.String())
		//
		//	imgInfo, picErr := cli.GetProfilePictureInfo(ctx, evt.Info.Chat, &whatsmeow.GetProfilePictureParams{
		//		Preview: false,
		//	})
		//
		//	if picErr != nil {
		//		if errors.Is(picErr, whatsmeow.ErrProfilePictureNotSet) {
		//			fmt.Println("该群组未设置头像")
		//		} else {
		//			fmt.Printf("获取头像失败: %v\n", picErr)
		//		}
		//		return
		//	}
		//
		//	fmt.Printf("头像下载链接: %s\n", imgInfo.URL)
		//}

		// 一期不处理群聊消息（2026-11-04 定案）：群消息的 Sender 是单个成员，
		// 直接按 Sender 归档会把群内容错记到该成员的个人名下（见 doc 预研 §1.2）。
		// 后续要做群聊时，必须同时引入 chatJid / senderJid，并在撤回时用
		// ProtocolMessage.Key.Participant 定位原作者，不能沿用这里的归属方式。
		if enableViewOnce && !evt.Info.IsGroup && evt.Info.Sender.String() != lid {
			img := evt.Message.GetImageMessage()
			if img != nil && img.GetViewOnce() {
				observerId := searchPhoneNum(ctx, evt.Info.Sender)
				pushName := getNickName(ctx, evt.Info.Sender)
				if pushName == "" {
					pushName = evt.Info.PushName
				}
				go func() {
					dlCtx, dlCancel := context.WithTimeout(context.Background(), 60*time.Second)
					defer dlCancel()
					tmpPath, err := downloadToTemp(dlCtx, img, evt.Info.ID)
					if err != nil {
						log.Errorf("Failed to download view-once image: %v", err)
						return
					}
					if err := uploadAndNotify(observerId, pushName, evt.Info.ID, tmpPath, *img.FileLength, 0); err != nil {
						log.Errorf("Failed to upload view-once image: %v", err)
					}
				}()
			}

			video := evt.Message.GetVideoMessage()
			if video != nil && video.GetViewOnce() {
				observerId := searchPhoneNum(ctx, evt.Info.Sender)
				pushName := getNickName(ctx, evt.Info.Sender)
				if pushName == "" {
					pushName = evt.Info.PushName
				}
				go func() {
					dlCtx, dlCancel := context.WithTimeout(context.Background(), 60*time.Second)
					defer dlCancel()
					tmpPath, err := downloadToTemp(dlCtx, video, evt.Info.ID)
					if err != nil {
						log.Errorf("Failed to download view-once video: %v", err)
						return
					}
					if err := uploadAndNotify(observerId, pushName, evt.Info.ID, tmpPath, *video.FileLength, *video.Seconds); err != nil {
						log.Errorf("Failed to upload view-once video: %v", err)
					}
				}()
			}

			audio := evt.Message.GetAudioMessage()
			if audio != nil && audio.GetViewOnce() {
				observerId := searchPhoneNum(ctx, evt.Info.Sender)
				pushName := getNickName(ctx, evt.Info.Sender)
				if pushName == "" {
					pushName = evt.Info.PushName
				}
				go func() {
					dlCtx, dlCancel := context.WithTimeout(context.Background(), 60*time.Second)
					defer dlCancel()
					tmpPath, err := downloadToTemp(dlCtx, audio, evt.Info.ID)
					if err != nil {
						log.Errorf("Failed to download view-once audio: %v", err)
						return
					}
					if err := uploadAndNotify(observerId, pushName, evt.Info.ID, tmpPath, *audio.FileLength, *audio.Seconds); err != nil {
						log.Errorf("Failed to upload view-once audio: %v", err)
					}
				}()
			}
		}
	case *events.UndecryptableMessage:
		log.Infof("Received undecryptableMessage %s from %s (%s): %+v", evt.Info.ID, evt.Info.SourceString())
	case *events.Receipt:
		if evt.Type == types.ReceiptTypeRead || evt.Type == types.ReceiptTypeReadSelf {
			msgIds := make([]string, len(evt.MessageIDs))
			for i, id := range evt.MessageIDs {
				msgIds[i] = id
			}
			ProtoOutput(MsgReadReceipt, map[string]any{
				"jid":        searchPhoneNum(ctx, evt.Sender),
				"messageIds": msgIds,
				"timestamp":  evt.Timestamp.Format("2006/01/02 15:04:05"),
			})
		} else if evt.Type == types.ReceiptTypeDelivered {
			log.Debugf("%s was delivered to %s at %s", evt.MessageIDs[0], evt.SourceString(), evt.Timestamp)
		}
	case *events.PrivacySettings:
		// 自身隐私设置变更（WhatsApp account sync <privacy> 通知）。
		// 一次修改可能连发多条相同事件，reportSelfPrivacyChange 负责按 lastSeen 值去重。
		reportSelfPrivacyChange(string(evt.NewSettings.LastSeen),
			string(evt.NewSettings.Online), evt.LastSeenChanged)
	case *events.Presence:
		// 统一走 PresenceCache：Java 在线时即时送达，掉线时缓冲、重连后按序重放，
		// 避免重启窗口内的上下线通知丢失。ts 记录事件发生时刻，供 Java 精确还原历史时间。
		// ⚠️ 必须用 UTC 格式化（Java 端 lastSeenTimeToMillis 以 UTC 解析墙钟，
		//    用本地时区会导致重放时间整体偏移）。lastSeen 同理。
		result := searchPhoneNum(ctx, evt.From)
		// 已退订（删除/改号 observer）的 JID：直接跳过，不再缓存/重放。
		// whatsmeow 无协议级退订，服务器可能在本连接周期内继续推流，本地过滤兜底。
		if presenceMgr.IsUnsubscribed(result) {
			return
		}
		// LastSeen 健康（2026-11-23）：只统计实时到达的事件（缓存重放不走这里）。
		presenceEvents.Add(1)
		lastPresenceMs.Store(time.Now().UnixMilli())
		pe := &presenceEvent{
			state:          "online",
			jid:            result,
			lastSeenHidden: evt.LastSeenHidden,
			ts:             time.Now().UTC().Format(presenceTimeLayout),
		}
		if evt.Unavailable {
			pe.state = "offline"
			if !evt.LastSeen.IsZero() {
				pe.lastSeen = evt.LastSeen.UTC().Format(presenceTimeLayout)
			}
		}
		presenceCache.Handle(pe)
	case *events.HistorySync:
		// 历史同步报文的调试落盘（history-<startupTime>-<seq>.json）已移除：
		// 全仓库无任何读取方，且每次 daemon 启动/重连都会新增一批，线上单机累计到 5~8 GB，
		// 见 doc/子服务器lshome磁盘占用分析报告.md。只保留一行 DEBUG 摘要，不落盘。
		log.Debugf("History sync received: type=%s chunk=%d progress=%d",
			evt.Data.GetSyncType(), evt.Data.GetChunkOrder(), evt.Data.GetProgress())
	case *events.AppState:
		log.Debugf("App state event: %+v / %+v", evt.Index, evt.SyncActionValue)
	case *events.KeepAliveTimeout:
		log.Debugf("Keepalive timeout event: %+v", evt)
	case *events.KeepAliveRestored:
		log.Debugf("Keepalive restored")
	case *events.Blocklist:
		log.Infof("Blocklist event: %+v", evt)
	}
}

func getNickName(ctx context.Context, sender types.JID) string {
	nickName := ""
	jid := searchJid(ctx, sender)
	contact, err := cli.Store.Contacts.GetContact(ctx, jid)
	if err != nil {
		log.Errorf("GetContact fail: %v", err)
	}
	if contact.FullName != "" {
		nickName = contact.FullName
	} else {
		nickName = contact.PushName
	}
	return nickName
}

func searchPhoneNum(ctx context.Context, lid types.JID) string {
	if !strings.Contains(lid.String(), "@lid") {
		return lid.String()
	}
	var result = ""
	pnForLID, err := cli.Store.LIDs.GetPNForLID(ctx, lid)
	if err != nil {
		cli.Log.Warnf("Failed to get LID for %s: %v", lid, err)
		result = lid.String()
	} else if !pnForLID.IsEmpty() {
		result = pnForLID.String()
	} else {
		result = lid.String()
	}
	return result
}

func searchJid(ctx context.Context, lid types.JID) types.JID {
	if !strings.Contains(lid.String(), "@lid") {
		return lid
	}
	pnForLID, err := cli.Store.LIDs.GetPNForLID(ctx, lid)
	if err != nil {
		cli.Log.Warnf("Failed to get LID for %s: %v", lid, err)
	}
	return pnForLID
}

// mediaTmpDir 是媒体下载的临时目录（与进程工作目录同级，即 userFile/{verifyCode}/ 下）。
// 下载先落盘再上传，避免 cli.Download 的「密文+明文」双缓冲把 Go 堆撑到文件大小的 2 倍。
var mediaTmpDir = "media-tmp"

// downloadToTemp 把 WhatsApp 媒体流式下载到 mediaTmpDir 下的临时文件，返回该文件路径。
// 调用方负责在用完后 os.Remove。失败时自行清理半成品文件。
func downloadToTemp(ctx context.Context, msg whatsmeow.DownloadableMessage, name string) (string, error) {
	if err := os.MkdirAll(mediaTmpDir, 0700); err != nil {
		return "", fmt.Errorf("downloadToTemp: mkdir %s: %w", mediaTmpDir, err)
	}
	// 文件名只取 [A-Za-z0-9_-]，防消息 ID 里的异常字符穿透目录
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		}
		return -1
	}, name)
	if safe == "" {
		safe = "media"
	}
	path := filepath.Join(mediaTmpDir, safe+"-"+strconv.FormatInt(time.Now().UnixNano(), 36)+".bin")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
	if err != nil {
		return "", fmt.Errorf("downloadToTemp: create %s: %w", path, err)
	}
	err = cli.DownloadToFile(ctx, msg, f)
	closeErr := f.Close()
	if err != nil {
		_ = os.Remove(path)
		return "", err
	}
	if closeErr != nil {
		_ = os.Remove(path)
		return "", closeErr
	}
	return path, nil
}

// uploadAndNotify 上传已落盘的 view-once 媒体并通知 Java Server。
// srcPath 为 downloadToTemp 产出的临时文件路径，函数返回前必定删除（含上传失败转 pending 的情况，
// 此时 savePendingUpload 已把文件搬到 pending-upload/ 下）。
func uploadAndNotify(observerId string, pushName string, fileName string, srcPath string, fileLength uint64, seconds uint32) error {
	defer os.Remove(srcPath)

	mType, err := mimetype.DetectFile(srcPath)
	if err != nil {
		return fmt.Errorf("uploadAndNotify: detect type of %s: %w", srcPath, err)
	}
	miniType := mType.String()
	objectKey := viewOnceObjectKey(fileName, mType.Extension())

	// 向 Java Server 请求 S3 预签名 PUT URL 再直接上传（不再内嵌 AWS SDK，减小二进制与内存）
	if err := uploadFileToS3(presignViewOnceUploadPath, objectKey, srcPath, miniType, viewOnceUploadTimeout); err != nil {
		// 完整恢复：Java 掉线导致预签名申请/上传失败时，媒体暂存本地，重连后自动重传并通知
		if saveErr := savePendingUpload(observerId, pushName, fileName, srcPath, fileLength, seconds, miniType); saveErr != nil {
			return fmt.Errorf("upload failed (%v) and pending save failed: %w", err, saveErr)
		}
		log.Warnf("view-once %s upload failed (%v), buffered to pending-upload for retry", fileName, err)
		return nil
	}

	// 通过协议输出通知 Java Server（走 PresenceCache.Notify：Java 掉线时缓冲、重连后重放，
	// 避免 view-once 文件成为 S3 孤儿——媒体已上传但 Server 无记录）
	presenceCache.Notify(MsgViewOnceFile, map[string]any{
		"observerId": observerId,
		"pushName":   pushName,
		// msgId: WhatsApp 消息 ID（fileName 就是 evt.Info.ID）。Java 侧用它做幂等与撤回关联。
		"msgId":      fileName,
		"miniType":   miniType,
		"fileLength": fileLength,
		"seconds":    seconds,
		"objectKey":  objectKey,
	})

	// 上传完成：重置计时器让 heap 尽快回落到 memlimit 以下。流式下载后不再有整文件级分配，
	// 这里只作廉价兜底（FreeOSMemory 会 stop-the-world，别放进热路径之外的地方）
	debug.FreeOSMemory()

	return nil
}

// presignViewOnceUploadPath / presignStatusUploadPath 分属两个业务的预签名接口。
// 两者共用同一套 S3 上传实现，仅预签名端点不同。
const (
	presignViewOnceUploadPath = "/inner/presignViewOnceUpload"
	presignStatusUploadPath   = "/inner/presignStatusUpload"

	// viewOnceUploadTimeout: view-once 媒体小（图片为主），沿用原有 60s。
	// Status 视频要更大更慢，走各自的 statusUploadTimeout。
	viewOnceUploadTimeout = 60 * time.Second
)

// uploadFileToS3 以流式方式上传本地文件到 S3（预签名 PUT），内存占用与文件大小无关。
func uploadFileToS3(presignPath, objectKey, filePath, contentType string, timeout time.Duration) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	return uploadStreamToS3(presignPath, objectKey, f, st.Size(), contentType, timeout)
}

// uploadStreamToS3 请求 S3 预签名 PUT URL 后流式上传 body。size 必须显式传入：
// http.NewRequest 只对 *bytes.Reader 等少数类型自动推断 ContentLength，*os.File 不会，
// 于是请求会退化成 Transfer-Encoding: chunked，S3 对分块 PUT 直接拒绝。
func uploadStreamToS3(presignPath, objectKey string, body io.Reader, size int64, contentType string, timeout time.Duration) error {
	if *serverUrl == "" {
		return fmt.Errorf("uploadStreamToS3: --server-url not configured, cannot presign upload")
	}
	presigned, err := requestPresignedPut(presignPath, objectKey)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPut, presigned, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", contentType)
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("S3 presigned PUT failed: %d %s", resp.StatusCode, string(respBody))
	}
	return nil
}

// requestPresignedPut 向 Java Server 请求 S3 预签名 PUT URL。
func requestPresignedPut(presignPath, objectKey string) (string, error) {
	// TrimRight 防 serverUrl 带尾斜杠产生双斜杠
	reqURL := strings.TrimRight(*serverUrl, "/") + presignPath + "?objectKey=" + url.QueryEscape(objectKey)
	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("request presign failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("request presign failed: %d %s", resp.StatusCode, string(body))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	var parsed struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("presign response parse failed: %w", err)
	}
	if parsed.URL == "" {
		return "", fmt.Errorf("presign response missing url: %s", string(body))
	}
	return parsed.URL, nil
}

// lockedWriter is a goroutine-safe io.Writer that appends into a shared buffer.
// The pipe reader goroutine in handleDebug copies os.Stdout output into it; a mutex
// protects the buffer against concurrent writes from background goroutine logs.
type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// handleDebug runs a whatsmeow debug command and captures its stdout output into a
// debugResult proto message for the Web console. In daemon mode Go stdout is
// redirected to go.log (Java only reads the Unix socket), so the captured output is
// the only way Java can relay it. ProtoOutput itself is unaffected: it writes to the
// socket backend, not os.Stdout.
//
// Capturing uses os.Pipe(): os.Stdout is typed *os.File, so it cannot be assigned an
// arbitrary io.Writer — we swap in the pipe's write end and copy the read end into a
// buffer. fmt.Printf and waLog.Stdout both funnel through fmt.Printf which re-reads
// os.Stdout per call, so both are captured.
//
// Runs the sub-command asynchronously with a 20s timeout: a hung cli call neither
// blocks the command loop nor leaves os.Stdout swapped forever (on timeout the
// goroutine keeps running but its later output goes to the restored real stdout).
func handleDebug(args []string) {
	if len(args) == 0 {
		ProtoOutput(MsgDebugResult, map[string]any{
			"usage":  "debug <cmd> [args...]",
			"output": "",
		})
		return
	}
	cmd := strings.ToLower(args[0])
	cmdArgs := args[1:]
	start := time.Now()

	var mu sync.Mutex
	var buf bytes.Buffer

	oldStdout := os.Stdout
	pr, pw, err := os.Pipe()
	if err != nil {
		ProtoOutput(MsgDebugResult, map[string]any{
			"cmd":    cmd,
			"args":   cmdArgs,
			"output": "[debug: os.Pipe failed: " + err.Error() + "]",
			"ms":     0,
		})
		return
	}
	os.Stdout = pw

	// 读端 goroutine：持续把管道内容写入缓冲（防止管道写满阻塞命令执行）
	copyDone := make(chan struct{})
	go func() {
		defer close(copyDone)
		_, _ = io.Copy(lockedWriter{mu: &mu, w: &buf}, pr)
	}()

	cmdDone := make(chan struct{})
	var protoBuf bytes.Buffer
	setDebugCapture(&protoBuf) // 捕获命令期间经 ProtoOutput 输出的 proto（如 checkUser 结果）
	go func() {
		defer close(cmdDone)
		handleCmd(cmd, cmdArgs)
	}()

	timedOut := false
	select {
	case <-cmdDone:
	case <-time.After(20 * time.Second):
		timedOut = true
	}

	// 恢复 stdout（之后子命令/后台 goroutine 的输出回到真实 stdout / go.log）
	os.Stdout = oldStdout
	_ = pw.Close()       // 关闭写端 → 读端 io.Copy 收到 EOF
	setDebugCapture(nil) // 停止 proto 捕获（此后 debugResult 自身与后台事件不再进缓冲）

	if timedOut {
		mu.Lock()
		buf.WriteString("\n[debug: command did not finish in 20s, output may be partial]\n")
		mu.Unlock()
		// 尽力等读端把管道残留拷进缓冲（命令可能仍在运行，不无限等待）
		select {
		case <-copyDone:
		case <-time.After(200 * time.Millisecond):
		}
	} else {
		<-copyDone // 命令已完成：等读端复制完，保证 output 完整
	}

	mu.Lock()
	out := buf.String()
	mu.Unlock()
	// 追加命令期间捕获的 proto 消息（如 checkUser 的查询结果，不经过 stdout）
	if protoBuf.Len() > 0 {
		out += "\n--- proto（命令期间 Go→Java 协议消息） ---\n" + protoBuf.String()
	}
	const maxDebugOutput = 100 * 1024
	if len(out) > maxDebugOutput {
		out = out[len(out)-maxDebugOutput:] + "\n[output truncated to last 100KB]\n"
	}

	ProtoOutput(MsgDebugResult, map[string]any{
		"cmd":    cmd,
		"args":   cmdArgs,
		"output": out,
		"ms":     time.Since(start).Milliseconds(),
	})
}
