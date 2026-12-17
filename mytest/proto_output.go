package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"sync"
)

// PROTO_PREFIX is the unique prefix that separates protocol messages from log output.
// Java Server only parses lines starting with this prefix as protocol messages.
// All other stdout lines are treated as diagnostic logs.
const PROTO_PREFIX = "##PROTO##"

// Protocol message type constants
const (
	MsgPresence        = "presence"
	MsgReadReceipt     = "readReceipt"
	MsgReceivedMessage = "receivedMessage"
	MsgCheckUser       = "checkUser"
	MsgGetAvatar       = "getAvatar"
	MsgGetAvatarFail   = "getAvatarFail"
	MsgLoginSuccess    = "loginSuccess"
	MsgPushName        = "pushName"
	MsgPhoneNumber     = "phoneNumber"
	MsgQrCode          = "qrCode"
	MsgLinkingCode     = "linkingCode"
	MsgQrTimeout       = "qrTimeout"
	MsgLogoutSuccess   = "logoutSuccess"
	MsgViewOnceFile    = "viewOnceFile"
	MsgViewOnceEnabled = "viewOnceEnabled"
	MsgPairError       = "pairError"
	// MsgStatusFile: Status（动态）条目上报。走 PresenceCache.Notify 通道（掉线缓冲 + 重连重放），
	// 不要裸 ProtoOutput —— 它拿不到缓冲，Java 掉线期间会直接丢。
	MsgStatusFile = "statusFile"

	// MsgRecoverMessage: 消息恢复事件上报（normal / revoke / edit / view_once）。
	// 同样必须走 PresenceCache.Notify + 磁盘 outbox。
	MsgRecoverMessage = "recoverMessage"

	// Stability monitoring messages
	MsgHeartbeat      = "heartbeat"      // Periodic health report (goroutines, memory, subscribers)
	MsgResubscribe    = "resubscribe"    // Result of auto-resubscribe after reconnect
	MsgStreamReplaced = "streamReplaced" // Session taken over by another device
	MsgLoggedOut      = "loggedOut"      // Logged out event from WhatsApp server
	// MsgLoginState: attach 对账响应（`checklogin` 命令）。
	// `linked=Store.ID != nil` 表示本地仍有已配对会话；**不要**用 cli.IsLoggedIn()，
	// 那只是 websocket 当前是否已认证成功，正常重启/断线窗口也是 false。
	MsgLoginState = "loginState"
	MsgPresenceStatus = "presenceStatus" // 每 JID 订阅状态 + presence 新鲜度快照（querypresence 命令响应）
	MsgDebugResult     = "debugResult"     // 通用调试命令输出快照（debug 命令响应）
	// MsgSelfPrivacy: 自身隐私设置变更通知（WhatsApp account sync <privacy>）。
	// 验证阶段仅透传 lastSeen/online 供排查，Server 侧后续接处理。
	MsgSelfPrivacy = "selfPrivacy"
)

// protoBackend abstracts where ProtoOutput writes protocol messages.
// Java 统一走 daemon 模式（--socket）：消息写回当前连接的 Java client；
// 仅手动终端调试（未传 --socket）时回退到 stdout。
//
// 关键约束：Java 重启时 socket 断开，写失败必须静默忽略，绝不 panic 或阻塞事件 handler
// goroutine——Java 重连后 backend 切到新 conn 继续写。
type protoBackend interface {
	write(line string)
}

// stdoutBackend writes to os.Stdout (manual terminal debugging without --socket).
type stdoutBackend struct{}

func (stdoutBackend) write(line string) {
	fmt.Print(line)
}

// socketBackend writes to the current Java client connection.
// Writes are guarded by a mutex to prevent interleaving across event-handler goroutines.
// 注意：不能用 atomic.Value 存连接——Go 禁止 Store/Swap nil 进 Value（会 panic），
// 而 Java 断开连接时需要清空字段，故用普通 net.Conn 字段 + mutex 即可（所有访问已持锁）。
type socketBackend struct {
	mu   sync.Mutex
	conn net.Conn
}

var globalSocketBackend = &socketBackend{}

// setProtoConn installs the connection used by the socket backend (Java attached/re-attached).
func setProtoConn(conn net.Conn) {
	globalSocketBackend.mu.Lock()
	old := globalSocketBackend.conn
	globalSocketBackend.conn = conn
	globalSocketBackend.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

// clearProtoConn drops the current connection (Java disconnected).
// 仅用于测试重置；生产路径（读 goroutine）请用 startCommandSocket 内的受控清理，
// 避免旧连接 defer 晚于新连接 setProtoConn 时清掉新连接。
func clearProtoConn() {
	globalSocketBackend.mu.Lock()
	globalSocketBackend.conn = nil
	globalSocketBackend.mu.Unlock()
}

// HasJavaClient reports whether a Java client connection is currently installed.
// Used by PresenceCache.Handle to decide whether to deliver immediately or buffer for replay.
func HasJavaClient() bool {
	globalSocketBackend.mu.Lock()
	defer globalSocketBackend.mu.Unlock()
	return globalSocketBackend.conn != nil
}

func (b *socketBackend) write(line string) {
	b.mu.Lock()
	conn := b.conn
	b.mu.Unlock()
	if conn == nil {
		// No Java client connected yet (e.g., during Java restart). Drop silently —
		// Java will re-attach; critical events like loginSuccess are re-driven by
		// PresenceManager resubscribe / cli auto-reconnect after re-attach.
		return
	}
	// Best-effort write; if the pipe is broken, Java side will detect EOF and reconnect.
	_, err := conn.Write([]byte(line))
	if err != nil {
		// Connection broken — drop this conn; Java will reconnect and re-attach.
		b.mu.Lock()
		if b.conn == conn {
			b.conn = nil
		}
		b.mu.Unlock()
		_ = conn.Close()
	}
}

// activeBackend is chosen at startup: socket backend in daemon mode, stdout otherwise.
var activeBackend protoBackend = stdoutBackend{}

// setDaemonBackend switches the active backend to the socket backend (called when daemonMode is set).
func setDaemonBackend() {
	activeBackend = globalSocketBackend
}

// debug 命令运行期间的 proto 捕获缓冲（Web 调试控制台用）。
// 部分命令（如 checkuser）的结果经 ProtoOutput 走 socket 返回、不经过 stdout；
// 调试期间把这些 proto 消息复制一份，随 debugResult 一并回显。单进程同时只有一个
// debug 命令（Server 端按用户串行），故用简单包级缓冲 + mutex 即可。
var (
	debugCaptureMu  sync.Mutex
	debugCaptureBuf *bytes.Buffer
)

// setDebugCapture 开启/关闭调试期 proto 捕获（nil 表示关闭）。
func setDebugCapture(buf *bytes.Buffer) {
	debugCaptureMu.Lock()
	debugCaptureBuf = buf
	debugCaptureMu.Unlock()
}

// ProtoOutput writes a structured JSON protocol message.
// Each message is a single line: ##PROTO##{"type":"...","field":"value",...}
// The output is atomic (single write call) to prevent interleaving with log output.
func ProtoOutput(msgType string, data map[string]any) {
	data["type"] = msgType
	b, err := json.Marshal(data)
	if err != nil {
		// Fallback: output error as diagnostic log, not as proto message
		fmt.Printf("ProtoOutput marshal error for type %s: %v\n", msgType, err)
		return
	}
	line := PROTO_PREFIX + string(b) + "\n"
	activeBackend.write(line)
	// debug 命令运行期间：把 proto 消息也复制进调试捕获缓冲（如 checkUser 结果，Web 调试控制台回显用）
	debugCaptureMu.Lock()
	if debugCaptureBuf != nil {
		debugCaptureBuf.WriteString(line)
	}
	debugCaptureMu.Unlock()
}
