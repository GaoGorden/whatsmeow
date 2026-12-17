# whatsmeow — WhatsApp 协议通信（Fork）

> 本项目是 [tulir/whatsmeow](https://github.com/tulir/whatsmeow) 开源库的二次开发 Fork，是 WaTracker/WeSeen 系统的 **WhatsApp 协议通信核心**。
> 请先阅读根目录 `CLAUDE.md` 了解整体架构。

## 基本信息

- **语言**：Go 1.25+
- **上游**：`go.mau.fi/whatsmeow`（fork 自 tulir/whatsmeow）
- **数据库**：SQLite（每个用户一个 `mdtest.db`，通过 sqlstore 管理）
- **构建**：`cd mytest && go build`（单客户端）或 `cd mytest2/main && go build`（多客户端 HTTP 版）
- **Go SDK 路径**：`D:\developmentKit\gosdk`
- **部署**：`wa.ps1 deploy go` 上传编译好的 Linux 可执行文件到 Server（原 `scp-linux-go-file.ps1` 已并入统一入口 `wa.ps1`）（2026-09-23 核对）
- **CGO**：需要（`import "C"`，编译时依赖 C 库）

## 两套入口程序

### mytest/ — 单客户端版（当前生产使用）

由 Java Server 的 `ProcessUtils` 启动和管理，与 Java Server 通信统一走 **Unix domain socket**（Windows 测试与 Linux 生产一致）：
- **daemon 模式（Linux 生产）**：传 `--socket={path}` 参数进入。Go 进程 `syscall.Setsid()` 脱离 JVM 进程组成为 daemon，命令从 Unix domain socket 接收、`ProtoOutput` 事件写回 socket。配合 `wa-server.service` 的 `KillMode=process`，Java 重启时 Go 不被杀、可被重新 attach，WhatsApp 连接与 presence 订阅不中断。
- **daemon 模式（Windows 本地联调）**：同样传 `--socket={path}`（`run_windows.bat` 用 `%*` 透传）。`daemonize()` 在非 Linux 为 no-op（无 Setsid），但 Windows 父进程退出后子进程存活，Java 重启时 Go daemon 同样存活、可被重新 attach，验证链路与生产一致。

| 文件 | 说明 |
|------|------|
| `main.go` | 【核心】生产入口，包含完整的事件处理、命令系统、daemon 化（`--socket` flag + `daemonize()` + `startCommandSocket`）。⚠️ `OnLoginSuccess` 回调由 `loginSuccessNotified` atomic.Bool 限定为进程**首次连接**上报（whatsmeow 每次连接成功都触发该回调，重连时重发 pushName/phoneNumber/loginSuccess 会造成 Java 端「假重登」日志；重连后的订阅恢复由 `ResubscribeAll` + 粘性订阅负责） |
| `proto_output.go` | Proto 协议输出封装（`ProtoOutput()` + `Msg*` 常量 + `protoBackend` 抽象：stdout/socket 双 backend，socket 断开静默忽略。⚠️ 连接字段用普通 `net.Conn` + mutex，**不能用 `atomic.Value`**——Go 禁止 Store/Swap nil 进 Value，`clearProtoConn()` 的 `Swap(nil)` 会导致 Java 断开连接时 panic、进程以退出码 2 崩溃，详见 `doc/Go进程daemon模式panic崩溃修复.md`） |
| `daemon_linux.go` | Linux daemon 化（`syscall.Setsid()` + `signal.Ignore(SIGPIPE)`） |
| `daemon_other.go` | 非 Linux daemon 化 no-op（Windows 联调用） |
| `presence_manager.go` | 联系人订阅管理器（跟踪已订阅 JID，重连后自动重订阅；含退订标记集 `unsubscribedJIDs`，软退订 + 协议退订（`UnsubscribePresence`，**实测无效**，best-effort）双层；`Subscribe` 为**粘性订阅**——断线发送失败也记录 JID，重连后 `ResubscribeAll` 补发；`MarkPriority` **优先重订阅**重加 JID（ResubscribeAll 先发它，避免 map 随机顺序把重加 JID 排到最后拖慢恢复）；重加 observer 靠 2s 无推送强制重连兜底） |
| `presence_cache.go` | **Presence 事件缓存与重放**：Java 掉线期间缓存上下线通知，重连后按序重放（含 `ts` 时间戳精确还原）；`Notify` 同时缓冲 view-once 等运行时通知；`Remove(jid)` 清空单 JID 缓存（软退订用）；`lastArrival`/`HasFreshEvent` 供重加订阅后 2s 无推送判定（触发强制重连兜底）。详见 `doc/Go端presence事件缓存与重放方案.md`、`doc/Server重启窗口Observer操作与presence重放风险修复.md` |
| `status.go` | **Status（动态）采集主体**（2026-09-22 新增）：`handleStatusMessage` = 过滤链（总开关 / `IsFromMe` / 纯 SKDM / `ProtocolMessage`(REVOKE) / 号码过滤集 / LRU 去重）→ 类型分派（image/video/audio 走下载上传；**纯文本直接丢弃**，2026-09-28）→ worker 池（并发 2）→ outbox。含 `statusObserverSet`（全量覆盖 `replace`）、`statusSeenSet`（5000 条环形去重）、`normalizeStatusJid`、`statusObjectKey`、磁盘水位暂停。详见 `doc/Status动态追踪_Go端实施记录.md`、方案 `doc/Status动态追踪功能实现方案.md` |
| `recover.go` | **消息恢复（Recover）采集主体**（2026-11-05 新增）：`handleRecoverMessage` 先分流 `RawMessage` 的 `REVOKE` / `MESSAGE_EDIT`（**必须在通用 `receivedMessage` 之前 return**，否则编辑会被规范化成「原消息 ID + 新内容」覆盖原文），再对普通/视图一次消息按 `recoverClassify` 入队。**全部一对一单聊**采集（群聊 / `status@broadcast` / newsletter / bot 会话跳过；自己发的不采）。worker=1、队列 256、LRU 去重、`recover-outbox/{ackId}.json` + `recoverack`。ackId = `messageId\|eventType\|eventAt`（同一消息可能有 edit/revoke 多个事件，不能按 messageId ack）。媒体不设上限，只受磁盘水位约束。单测 `recover_test.go` |
| `diskfree_linux.go` / `diskfree_other.go` | `statusFreeDiskBytes(path)` 平台分叉（`syscall.Statfs`）。**非 Linux 返回 `ok=false`** → 磁盘水位保护只在生产生效，本地 Windows 联调不会被暂停逻辑卡住（对照 `proc_mem_linux.go` / `proc_mem_other.go`） |
| `status_test.go` | Status 单测 9 个（过滤链早退、去重集淘汰、outbox 生命周期/裁剪、payload 字段表）。`statusMaxFileBytes` / `statusOutboxMax` 写成 `var` 就是为了单测能调小 |
| `pending_upload.go` | **View-once 完整恢复**：上传失败（如 Java 掉线致预签名失败）时媒体暂存 `pending-upload/`，attach/周期触发重传 + 补通知，上限 **100 条 + 2GiB**（双上限，任一超标触发裁剪）。🔴 **2026-11-10 起淘汰按优先级而非纯 mtime**：`recover 缓冲消息 < recover 永久事件 < unseen < status < view-once`（同级内仍按 mtime 丢最旧）——Recover 的媒体量远大于另外两个功能，只按时间淘汰会把正在等补传的 ViewOnce 挤掉（永久丢失）。元数据损坏的记录按最低优先级最先丢弃。**2026-09-22 流式改造**：下载走 `downloadToTemp`（`cli.DownloadToFile` 落临时文件）、上传走 `uploadFileToS3`、暂存走 `moveFile`（rename 优先），全链路内存 O(32KB) 与文件大小无关。详见 `doc/pending-upload流式改造实施记录.md`、`doc/Go进程内存优化与预签名上传方案.md`「完整恢复」。**同批新增 `Source` 判别字段**：`flushPendingUploads` 按 `meta.Source == "status"` 分流到 `flushPendingStatus`——Status 复用这套暂存目录，就同时复用了条数/字节双上限、rename 搬移与 attach/周期两条重传触发路径；`Source` 为空（含历史遗留记录）走原 view-once 路径。`flushPendingStatus` 用记录里**存下的 `ObjectKey`**（不重新推导，否则重传会落到与 DB 不同的键上）。**2026-11-05 新增 `Source=recover`**：`flushPendingRecover` 走同一套暂存/重传，成功后发 `recoverMessage`；**2026-12 新增 `Source=unseen`**：`flushPendingUnseen` 补发 `recoverMessage`（`recover=false, unseen=true`） |
| `main_new.go` | 原始上游示例代码（函数名改为 `maingg()`，不执行） |
| `go.mod` | 独立 Go module，通过 `replace` 指向本地 whatsmeow 库 |
| `amazon.yaml` | ⚠️ **已废弃**：原 S3 凭证嵌入文件，方案B 后 Go 不再嵌入/引用（可删除，密钥改由 Server 侧 S3Config 统一持有） |

### mytest2/ — 多客户端 HTTP 版（新版/实验）

使用 **Gin 框架** 暴露 HTTP API，支持在同一进程中管理多个 WhatsApp 客户端实例。

| 文件 | 说明 |
|------|------|
| `main/main.go` | 入口，启动 Gin HTTP Server（端口 9090） |
| `client-manager.go` | `ClientManager`（`sync.RWMutex` + `map[string]*ClientEntry`） |
| `bean/wa-client-info.go` | `WaClientInfo` 配置结构体 |
| `utils/string.go` | 字符串工具 |

#### mytest2 HTTP API

| 路径 | 方法 | 说明 |
|------|------|------|
| `/checkState` | GET | 检查客户端是否就绪 |
| `/login` | POST | 登录（验证码方式） |
| `/logout` | POST | 登出 |
| `/reLoginUsers` | POST | 批量重新登录 |
| `/reconnect` | POST | 重连 |
| `/disconnect` | POST | 断开连接 |
| `/subscribeObservers` | POST | 订阅观察者 Last Seen |

## 核心定制功能

### 0. iOS 设备指纹配置（运行时）

**位置**：`store/deviceconfig.go`

**功能**：通过 `SetDeviceFingerprintIOS()` 函数在运行时将设备指纹从默认的 WEB 切换为 iOS，以支持 ViewOnce 消息拦截。

**调用时机**：`mytest/main.go` 在创建 `whatsmeow.Client` 之前调用：
```go
store.SetDeviceFingerprintIOS()
cli = whatsmeow.NewClient(device, log)
```

**修改内容**：
- `BaseClientPayload.UserAgent`: Platform=IOS, Manufacturer=Apple, Device=iPhone, OsVersion=18.2
- `BaseClientPayload.WebInfo`: 设为 nil（iOS 不需要 WebInfo）
- `DeviceProps`: Os=iOS, PlatformType=IOS_PHONE, Version=18.2.0

**设计优势**：将设备指纹配置从库代码（`clientpayload.go`）提取到运行时配置，使得 `clientpayload.go` 与上游完全一致，大幅减少同步冲突。

### 1. ViewOnce 阅后即焚拦截

**触发条件**：`enableViewOnce == true` 且消息发送者不是自己

**处理流程**（`handler` 函数中 `events.Message` 分支）：
1. 检测 `evt.Message.GetImageMessage().GetViewOnce()` / `GetVideoMessage()` / `GetAudioMessage()`
2. 通过 `searchPhoneNum()` 将 LID 解析为真实电话号码
3. 通过 `getNickName()` 获取联系人昵称（优先 FullName → PushName）
4. 异步调用 `downloadToTemp()` 把媒体**流式下载**到 `media-tmp/{msgID}.bin`（内部用 `cli.DownloadToFile`）
5. `uploadAndNotify()` 上传到 S3 并输出 JSON 通知（`presenceCache.Notify(MsgViewOnceFile, ...)`，**不得裸 `ProtoOutput`**——裸输出拿不到掉线缓冲，Java 掉线期间会直接丢；Java Server 通过 socket/Proto 协议解析），返回前删除临时文件（2026-09-23 核对）
   - **上传方式（方案B）**：Go 不再内嵌 AWS SDK，而是 `GET {server-url}/inner/presignViewOnceUpload?objectKey=...` 向 Java Server 申请 S3 预签名 PUT URL，再直接 HTTP PUT 上传。`--server-url` 由 Java 启动时传入。移除 AWS SDK 使二进制从 **58MB 降到 41MB**。详见 `doc/Go进程内存优化与预签名上传方案.md`
   - **完整恢复**：上传失败（如 Java 掉线致预签名失败）时媒体暂存 `pending-upload/`，Java 重连后 `flushPendingUploads` 补传 + `presenceCache.Notify` 补通知（`pending_upload.go`）
   - **内存优化（方案A）**：`main()` 开头 `debug.SetMemoryLimit(64<<20)` 设堆软上限，防 view-once 下载/历史同步瞬时大分配打穿节点
   - **内存优化（方案B，2026-08-26）**：`cli.Download()` 双缓冲（`io.ReadAll` 密文 + `cbcutil.Decrypt` 明文）会把 Go heap arena 撑到峰值，但 GC 后 Go **不归还**扩大的 arena 给 OS（GOMEMLIMIT 是软上限、不触发去提交），形成「当前 RSS 35-43MB / live heap 仅 1-11MB」的峰值残留。在 `uploadAndNotify`（直接上传成功）、`savePendingUpload`（暂存落盘后）、`flushPendingUploads`（每个重传成功项）三处各加 `debug.FreeOSMemory()` 强制归还。详见 `doc/linux_go内存优化方案_viewonce流式与FreeOSMemory.md`
   - **流式改造（2026-09-22）**：上一条的**根因已消除**——改用 `cli.DownloadToFile` + 32KB 分块原地解密（`cbcutil.DecryptFile`）+ `io.Reader` 上传 + `rename` 搬移暂存后，**没有任何路径按文件大小分配内存**，全链路 O(32KB)。三处 `FreeOSMemory()` 随之移除（`uploadAndNotify` 保留一处作廉价兜底）。**单条媒体大小自此不再影响堆占用**，这是 Status 可放开单条上限的前提。`pending-upload` 同时补上 2GiB 字节上限，并新增 `media-tmp` 孤儿回收（`cleanMediaTmp`，1 小时阈值）。详见 `doc/pending-upload流式改造实施记录.md`

**S3 上传路径**：`whatsapp/view-once/{userJID}/{messageID}{extension}`

### 2. 在线状态追踪（Presence）

**事件结构体**（`types/events/events.go`）：
```go
type Presence struct {
    From           types.JID   // 联系人 JID
    Unavailable    bool        // true = 离线
    LastSeen       time.Time   // 最后在线时间，可能为零值（用户隐藏了 Last Seen）
    LastSeenHidden bool        // true = 服务器明确回 last="deny"（对方隐藏了最后上线时间/在线状态）
}
```

**协议解析**（`presence.go` → `handlePresence()`）：

WhatsApp 服务器推送的 presence XML 节点包含 `type` 和 `last` 两个关键属性：
```go
presenceType := ag.OptionalString("type")       // "unavailable" = 离线
lastSeen := ag.OptionalString("last")           // Unix 时间戳 / "deny" / 空
if lastSeen != "" && lastSeen != "deny" {
    evt.LastSeen = ag.UnixTime("last")
}
```

**`last` 属性与用户隐私设置的关系**（`types/user.go` → `PrivacySettingTypeLastSeen`）：

被监控联系人在 WhatsApp 中设置的 **"Last Seen & Online" 隐私选项** 决定了 `last` 属性的值：

| 用户隐私设置 | 监控者收到 | `evt.LastSeen` | proto `lastSeen` 字段 |
|---|---|---|---|
| Everyone（`all`） | `last="时间戳"` | 有值 | 有值 |
| My Contacts（`contacts`），监控者在联系人列表 | `last="时间戳"` | 有值 | 有值 |
| My Contacts，监控者不在联系人列表 | `last="deny"` | 零值 | 缺省（空串） |
| Nobody（`none`） | `last="deny"` | 零值 | 缺省（空串） |

**输出方式**：presence 统一走 `PresenceCache.Handle` → proto（`##PROTO##{"type":"presence","state":"online"|"offline","jid":...,"lastSeen":...,"lastSeenHidden":true}`），
经 `searchPhoneNum()` 解析 LID → 电话号码后填入 `jid`；`lastSeen` 用 UTC 墙钟格式化，零值时不下发该字段；
WhatsApp 回 `last="deny"` 时 `events.Presence.LastSeenHidden=true`，proto 下发 `"lastSeenHidden":true`（可选字段，老 Java 忽略）。
（2026-09-23 核对：早期「stdout `offline: %!(EXTRA time.Time=...)` 格式串 bug + Java 将错就错解析」的做法已整体移除，
Go 侧不再输出 `offline:`/`online:` 文本行，Java 侧对应解析亦已删除）

### 3. LID 解析

WhatsApp 使用 LID（Linked ID）代替真实电话号码，需要反查：
- `searchPhoneNum(ctx, lid)` → 调用 `cli.Store.LIDs.GetPNForLID()` 获取真实号码
- `searchJid(ctx, lid)` → 返回完整的 JID（含设备号）
- `parseRealLid()` → 解析自己的 LID（去掉设备号 `:N@` → `@`）

### 4. 登录流程

支持两种登录方式：
- **QR 码**：`require-qrcode` 命令 → `cli.GetQRChannel()` → `cli.Connect()` → 输出 QR code
- **验证码**：`pair-phone <number>` → `cli.PairPhone()` → 输出 linking code

⚠️ **`require-qrcode` 的失败是「静默」的（2026-11-19）**：`cli.Connect()` 失败（实测
`TLS handshake timeout`）或 `cli.GetQRChannel()` 失败、以及 `cli.IsConnected()` 已连接时，
现场都只打一行 `[Main ERROR]`/`log.Errorf` 到 **go.log**，**不发任何 proto** —— daemon 模式下
Java 只读 socket、不读 stdout，所以 Server 根本不知道这次二维码会话已经废了，会把网页端
一直挂在 `STARTING`。目前靠 Server 侧 30 秒看门狗收尾（见 `doc/RQ-001网页刷新二维码后一直Loading排查记录.md`）；
若要「失败即时可见」，需要在上述分支补一条 proto（新消息类型或复用 `pairError` 的
`connect_failure`）并同步 Java 的解析。

登录成功后：
- 发送 `PresenceAvailable`
- 输出 `push name` 和 `phone number`（Java Server 解析为登录成功标记）
- 解析自己的 LID

- **配对码过期（~160s / 实测 ~210s）**：whatsmeow 二维码耗尽后 WhatsApp 服务器会关闭登录 websocket（`pair-code.go`："160-second time limit"；2026-11-11 线上实测稳定在 **209.9–210.5s**）；登录期 `cli.Store.ID==nil` → `autoReconnect`（client.go:618）直接 return **不重连**，进程保持断开。`handler()` 的 `*events.Disconnected` 分支检测到「登录期断开」（`!cli.IsLoggedIn()`，登录成功后运行期重连不命中）即输出 `MsgPairError`（`pairError`）→ Java 走既有 pairError 分支（ProcessUtils:661）下发 loginTimeout → App 立即显示「配对码已过期，重新发送」，**对齐真实配对码过期时刻**而非等 Server 5 分钟 emitter 超时。⚠️ **Phase 2 起是否「真过期」由 Java 按 `code_issued` + `elapsed_ms` + `session_age_ms` 判定**（见下方「配对失败事件处理」）。QR 流程不受影响：`qrchan.go` QR 码耗尽走 `cli.Disconnect()`（预期断开，onDisconnect 不派发 Disconnected），QR 超时仍由 `qrTimeout` 处理。详见 `doc/登录超时与配对码过期对齐方案.md`
- 🔴 **`pair-phone` 在会话老化时先重建 websocket（2026-11-11）**：`pair-phone` 只重置「码龄」（`beginPairAttempt`），**不会**延长 WhatsApp 侧登录 websocket 的寿命 —— 它从 `cli.Connect()` 起算，~210s 固定关闭。Server 的同号重试会在缓存码龄 >150s 时向**旧 socket** 重发 `pair-phone`，于是新码只剩十几秒可用（用户必然输不完），断开时 `elapsed_ms` 又很小 → 被 Java 误判成「出码后网络中断」。现在 `pair-phone` 先查 `loginSessionAge()`，≥ `loginSessionRefreshMs`（默认 **90s**）就 `cli.Disconnect()` + `cli.Connect()` 换一条新 socket 再要码。`Disconnect()` 是预期断开（不派发 `events.Disconnected`），不会多出一条 pairError。会话起点由 `markLoginSessionStart` 记录：**登录期**在 `pair-phone` / `require-qrcode` 各自的 Connect 分支里写（⚠️ 登录期**不派发** `events.Connected` —— `handleConnectSuccess` 对未配对设备直接 return），登录后的重连才由 `events.Connected` 刷新。

### 5. 命令系统（socket 交互）

Java Server 通过 Unix socket 向 Go 进程发送命令（Windows 与 Linux 一致）。命令集：

| 命令 | 说明 |
|------|------|
| `enable-view-once` | 开启 ViewOnce 拦截 |
| `disable-view-once` | 关闭 ViewOnce 拦截 |
| `pair-phone <number>` | 验证码登录 |
| `require-qrcode` | QR 码登录 |
| `set-logintype <type> [deviceName]` | 设置登录类型（`waTracker_android`/`wastgo_win`，须在配对命令前发送）。可选第 2 参数 = 按马甲包指定的设备显示名（Server 按 packageName 解析：weseen→"WeSeen"、assist→"WaTracker"）；缺省 `waTracker_android` 回落 "WeSeen"、`wastgo_win` 恒 "WastGo"。仅对新配对生效（DeviceProps.Os 在配对注册时上报） |
| `reconnect` | 断开并重连 |
| `logout` | 登出 |
| `subscribepresence <jid>` | 订阅联系人在线状态（粘性订阅：即使断线发送失败也记录 JID，重连后 `ResubscribeAll` 补发；发送失败不再阻断，`ClearUnsubscribed` 始终执行）。**重加 JID（仍带退订标记）先协议退订（实测无效，best-effort）再订阅**；2s 内无推送则强制重连兜底（重连为唯一可靠重推机制）。⚠️ 已订阅连接上重复 subscribe 会被 WhatsApp 忽略、不重推快照 |
| `refreshpresence` | 唤醒被 WhatsApp 冻结的 presence 推送（**整连接重连 websocket，不重启 Go 进程**）：`cli.Disconnect()` + 带认证等待/抖动的指数退避重试 `cli.Connect()`（`Connect()` 返回≠认证成功，需等 `OnLoginSuccess`；失败 1s→…→5min 封顶 + ±20% 抖动，重连期间捕获 `ConnectFailure`/`TemporaryBan`/`ClientOutdated`/`StreamError`，`TemporaryBan` 按其 `Expire` 等待），成功后 `events.Connected → ResubscribeAll` 重推全部已订阅联系人的最新快照（重复 subscribepresence / available 信标均无法解除已订阅连接冻结）；日志 `Presence refresh: reconnecting...` 写在 `go.log`，见 `.claude/rules/online-state.md` |
| `unsubscribepresence <jid>` | **协议退订 + 软退订双层**：① 协议退订（`UnsubscribePresence` 发 `<presence type=unsubscribe>`，whatsmeow 上游无此 API，**实测无效**——服务器不响应停推→重推语义，仅 best-effort）；② 软退订（移出重订阅集 + 标记过滤 + 清空 PresenceCache）。删除/改号 observer 时由 Server 下发 |
| `checkuser <phones...>` | 检查号码是否注册 WhatsApp |
| `checklogin` | 回 `loginState`（`linked = cli.Store.ID != nil`）。Java 在每次 attach 后立刻发一次，用于发现「Go 的会话已被 `LoggedOut` 删除、但 `sub_user` 仍 `is_login`」的分裂态。🔴 判据必须是 `Store.ID`，**不是** `IsLoggedIn()`（后者只是 websocket 当前是否已认证，正常重启/断线窗口也是 false） |
| `querypresence` | 回吐每 JID 订阅状态 + presence 新鲜度快照（合并 `PresenceManager.Snapshot()` 与 `PresenceCache.Snapshot()`），经 `presenceStatus` proto 返回，供 Web 管理后台判断监听有效性。**Server 实际下发**（`ProcessUtils` 里有调用点）（2026-09-23 核对） |
| `freeosmemory` | 手动触发一次 `debug.FreeOSMemory()`，打印前后 `HeapSys / HeapInuse / HeapIdle` 与 `HeapIdle` 减少量。**2026-10-29 新增，纯测量工具**：用于实测「不重启到底能还多少 RSS」，走 `debug` 通道（`debug freeosmemory`），**没有定时任务、Java 侧无调用点**。⚠️ 可回收上限 = `heap 区域驻留 − 活堆` ≈ 1.9 MB/进程（碎片化后更少），**不要把它当成容量方案**——见 `doc/ls_server2内存昨日今日差异归因与daemon判活修复方案.md` §五 |
| `getavatar <jid>` | 获取头像 URL |
| `getgroup <jid>` | 获取群组信息 |
| `send <jid> <text>` | 发送文本消息 |
| `getuser <jids...>` | 获取用户信息 |
| `presence <available/unavailable>` | 设置自身在线状态 |
| `setpushname <name>` | 设置推送昵称 |
| `enable-status-track` | 开启 Status（动态）采集总开关（`statusTrackEnabled`）。由 Server 在 `loginSuccess→checkObservers` / re-attach 时按 `sub_user.enable_status_track` 下发 |
| `disable-status-track` | 关闭总开关。**只停止采集，不清理已收数据**——套餐有效期内数据保留 |
| `syncstatusobservers <jid...>` | **全量覆盖** Status 过滤集合（`statusObservers.replace`，**空集合 = 清空**）。Java 侧刻意只提供全量、不做增量：增量漏一次会静默地让集合与服务器侧不一致（表现为「某些联系人永远收不到动态」且不报错） |
| `addstatusobserver <jid>` / `removestatusobserver <jid>` | 增/删单个成员。**Java 侧无调用点**，留作 Web 调试控制台的调试命令；业务路径一律走 `syncstatusobservers` 全量覆盖 |
| `statusack <statusId>` | Server 确认某条 Status 已终态落库（或被唯一键判为重复 / 毒报文 / 刻意丢弃）→ Go 删除对应 `status-outbox/{statusId}.json`。**不 ack 的场景只有 `subUser == null`**（用户释放路径上的瞬态，宁重勿丢） |
| `enable-recover` | 开启消息恢复采集（`recoverEnabled`，atomic.Bool）。**只在用户点过开始 + 有激活订单 + 已登录时**由 Java 显式下发；不要在连接建立时自动打开（与 `enable-view-once` 不同） |
| `disable-recover` | 关闭采集。**只停采集，不删 outbox/已采数据**；订阅过期只发这一条、不清 `recover_started` |
| `recoverack <ackId>` | Server 确认某条 `recoverMessage` 已终态落库 → 删除 `recover-outbox/{ackId}.json`。`ackId = messageId\|eventType\|eventAt`，**不能用 messageId**（同一消息可能有 edit/revoke 多个事件） |
| `enable-unseen <号码...>` | Unseen 独立开关 + 联系人集合（空格分隔，纯号码）；与 `enable-recover` **互不影响**。空集合 = 开启但暂不采集 |
| `disable-unseen` | 关闭 Unseen 并清空集合；**不改** Recover 的开关/集合 |
| `debug <cmd> [args...]` | 调试包装器：把任意子命令重定向 stdout 后执行（20s 超时），连同期间捕获的 proto 一并经 `debugResult` proto 回吐（output 截断至末 100KB）。**Server 实际下发**（Web 调试控制台链路）（2026-09-23 核对） |
| `privacysettings [fresh]` | 经 `debug privacysettings` 使用：打印自身隐私设置（`LastSeen:<value>` 等）；可选 `fresh` 忽略进程内隐私缓存、直接向 WhatsApp 重新拉取（Server `/inner/selfLastSeenPrivacy` 在 App 校验隐私时传 `fresh=true`） |

### 6. Status（动态）采集

> 方案见 `doc/Status动态追踪功能实现方案.md` §3，实施记录见 `doc/Status动态追踪_Go端实施记录.md`，
> 可行性实测见 `doc/State Track动态追踪可行性验证记录.md`。入口 `status.go`。

**与 ViewOnce / Presence 的三个本质区别**：

1. **不需要订阅协议**：Status 发往 `status@broadcast`，服务器会推给**所有联系人**。
   Go 侧只维护一个「哪些号码的动态要留」的**过滤集合**（`statusObservers`），不做任何 subscribe。
2. **过滤按电话号码**（不是 JID 字符串比对）：比对前统一走 `normalizeStatusJid` 归一化
   （剥 `+` 前缀、去设备号后缀、补 `@s.whatsapp.net`）。**这一步不做就会静默失配**——
   表现为「某些联系人永远收不到动态」，且没有任何报错。
3. 🔴 **纯文本动态直接丢弃**（2026-09-28 产品要求「不监听也不展示纯文本动态」）：`kind=text`
   在 `default:` 分支**直接丢弃、连上报都不做**。原因是它会进 `status_file`、参与未读数与
   5 分钟聚合推送，而 App 详情页只能渲染一行文字卡片，没有任何可看/可下/可分享的内容。
   ⚠️ **带图动态的 caption 不受影响**：图片/视频走各自分支的 `job.text = m.GetCaption()`，
   语音恒空（AudioMessage 没有 caption 字段）。
   ⚠️ 常量 `statusKindText` 保留但已不产出；**存量** `status_file` 里的 `kind='text'` 行由
   Proxy 查询侧过滤（见 `watracker-proxy/CLAUDE.md`）。
   详见 `doc/不监听与展示纯文本动态实施记录.md`。

**事件分支必须最先 return**（`main.go` 的 `events.Message`）：动态是发往 `status@broadcast` 的**普通消息**，
若不拦在通用逻辑之前，会被当成「收到一条消息」上报 Java → observer 误标 `ONLINE` + 写脏 `History`。
这是可行性验证记录 §3.3 记的**存量问题**（与 Status 功能无关），本次一并修掉，
连带 `skdm-only` / `REVOKE` / 自己发的动态也不再污染 observer 状态。

**过滤链（全部发生在下载之前）**：总开关 → `evt.Info.IsFromMe` → 纯 SKDM（
`GetSenderKeyDistributionMessage() != nil` 且 `!statusHasContent`，新 sender key 首条的重复派发）
→ `GetProtocolMessage() != nil`（REVOKE 不处理，对齐竞品）→ 过滤集合 → LRU 去重。

**两条可靠性机制（互不替代，覆盖不同断线场景）**：

| 机制 | 兜的场景 | 载体 | 删除时机 |
|---|---|---|---|
| `presenceCache.Notify`（既有，Status 复用） | Java 掉线 | 内存 FIFO | 进程存活期内 |
| `status-outbox/{statusId}.json`（**新增**） | Go 进程重启、两者都重启 | 磁盘 | 收到 `statusack` |
| `pending-upload/`（复用，`Source=status`） | 连 S3 都没传上去 | 磁盘（媒体本体） | 重传成功 |

outbox 的三个触发点：① 写入在 `publishStatus` 里**先落盘再 Notify**；② 重放在 attach 时 +
每 60s（且 `HasJavaClient()` 为真，否则会把记录灌进内存缓冲白占容量）；③ 删除**只由 ack 触发**
（重放不删——否则 Java 落库失败就永久丢了）。两条防呆：**重放间隔抑制 5 分钟**（兜「Server 是旧版、
永不 ack」，否则每 60s 会把最多 5000 条全量重发）+ **毒记录直接删**（JSON 反序列化失败，重放多少次都一样）。

⚠️ **部署顺序 Server 先于 Go**：新 Go 配旧 Server 时 outbox 收不到 ack，会涨到 5000 上限后开始丢最旧。
计划顺序（Server → Proxy → Go → App）天然满足。

**并发与背压**（方案 §3.7）：worker 数即信号量（并发 **2**，`startStatusWorkers`）；队列 64 条，
队满**丢最旧** + `log.Errorf` + `statusDropped.Add(1)`；下载/上传各 120s 超时（view-once 仍 60s，
故 `uploadFileToS3`/`uploadStreamToS3` 新增了 `timeout` 参数）；单条 **100MB** 上限
（`statusMaxFileBytes`，超出只报元数据 + 缩略图，**不下载媒体**）。

**磁盘水位**：剩余 < 200MB 时暂停下载（`statusWaitForDisk`），超过 5 分钟仍不足则降级为
「只上报元数据 + 缩略图」——避免一个饿死的 worker 长期占住并发位。为什么是「暂停」而不是「丢弃」：
动态媒体 24h 后就再也拿不到了，丢一条就是永久缺失；暂停的代价是队列积压并触发背压丢弃，那是设计内行为。
非 Linux 上 `statusFreeDiskBytes` 返回 `ok=false` → 水位保护直接放行（本地调试不会被卡）。

**缩略图**：由 **Go 上传**（Server 的 `thumbKey` 直接取自 Go 上报，不自己生成），且**先于媒体上传**——
这样即使媒体上传失败，列表页仍能渲染。代价是「媒体上传失败 → 进 pending-upload → 该条最终被裁剪」
时会留下一个 1~4KB 的孤儿缩略图，**接受该取舍**（详见实施记录 §9）。

**对象键**：`whatsapp/status/{userJID}/{observerJid}/{statusId}{ext}`，**前缀必须是 `whatsapp/status/`**，
否则 Server 的 `/inner/presignStatusUpload` 直接 400（对照 ViewOnce 的 `whatsapp/view-once/`）。
扩展名走显式 mime→ext 表 `statusMediaExt`（**不用 `mimetype` 库**），以保证首次上传与重传算出**同一个键**。

### 7. 消息恢复（Recover）采集（2026-11-05）

入口 `recover.go`，与 Status 的成熟件（worker/背压/LRU/磁盘水位/outbox/pending-upload）同构，
但有四个关键差异：

1. **范围是全量一对一单聊**，不按 observer 过滤；群聊、`status@broadcast`、newsletter
   **和 bot 会话**跳过，自己发的不采。bot 判定 `recoverIsBotChat`：`Sender` / `Chat`
   任一 `IsBot()` 命中即排除（Meta AI 等用流式编辑输出，采进来全是 edit 噪音，
   见下方「bot 会话」条）。`chatId` 用 `searchPhoneNum` 解析（失败才退回 JID 的 user 部分）。
2. **必须先处理 `ProtocolMessage`**：`REVOKE` 取 `Key.ID`、`MESSAGE_EDIT` 取 `Key.ID` + `EditedMessage`，
   分别发 `eventType=revoke/edit` 并 **return true** 让上层直接返回。若落到通用
   `receivedMessage`，whatsmeow 已把编辑规范化成「原消息 ID + 新内容」，原文会被静默覆盖。
   🔴 **还有第二种编辑形态 `EditedMessage` 包裹（2026-11-05 联调补）**：`UnwrapRaw()` 会把
   `evt.Message` 解到编辑后的内容并置 **`evt.IsEdit=true`**，此时 **`RawMessage` 里没有
   `ProtocolMessage`**，上面那个分支抓不到。必须在 `SecretEncryptedMessage` 检查之后补
   `if evt.IsEdit { ... eventType=edit ... return true }`，否则会落到 normal 分支 →
   Server 写 `status='buffered'` → **编辑消息永远不出现在列表**。两种形态互斥，
   不要漏掉任意一种；`recover_test.go` 应覆盖 `recoverEditedTextAndKind` 的文本/媒体分支。
   🔴 **第三种（本地实测命中的就是它）：`SecretEncryptedMessage` + `MESSAGE_EDIT`**。
   WhatsApp 新版客户端把编辑加密在 `SecretEncryptedMessage` 里（`secretEncType=MESSAGE_EDIT`，
   `targetMessageKey.id` = 原消息 ID）。必须调 `cli.DecryptSecretEncryptedMessage(ctx, evt)`
   解密后再发 `eventType=edit`，**不能只打 WARN 放行**——放行会落成 normal buffered，列表不可见。
   解密依赖原消息的 message secret（`storeMessageSecret` 在收原消息/HistorySync 时落库）；
   secret 缺失时只 WARN 并消费掉，不要退化成 normal。
3. **普通消息只进缓冲**：Go 照常上报 `eventType=normal`，Java 写 `status='buffered'`（3 天不可见）；
   只有撤回/编辑/view-once 才升级为 `permanent` 出现在 App 列表。
4. **媒体不设上限**（产品定案）：只受磁盘水位（200MB）与队列背压约束；worker=1（全量单聊比
   Status 重得多，4GiB 节点上 2 个并发不可控）。
   🆕 **2026-11-10 加单文件磁盘保护**：下载前校验「文件大小 ≤ 剩余空间 / 2」，超出则
   `mediaSkipped=true` 只上报元数据（`processRecoverJob` → `mediaFitsDisk`）。原有水位只保证
   「开始下载时还有 200MB+」，两个用户进程并发下载大视频仍可叠加穿透。

其它：
- 🔴 **`chatName` 必须取「WhatsApp 列表显示的名字」**（2026-11-10）：`recoverChatName` 先查
  contact store（`getNickName` → 通讯录名 `FullName`，没有才用对方 `PushName`），
  **不能**只用 `evt.Info.PushName`（那只有对方自设名，对已保存/改过备注的联系人会与
  WhatsApp 显示不一致 —— 测试三轮：App 列表报 `GG`、WhatsApp 报 `GG啊啊啊`）。
  单次调用是一次本地 SQLite 查询，不要为省这点开销退回旧逻辑。
- 去重 LRU 键是 `ackId`（`messageId|eventType|eventAt`）；outbox 也以 `ackId` 为文件名。
- 对象键 `recover/{userJID}/{messageID}{ext}`，必须匹配 Server `/inner/presignRecoverUpload`
  的 `recover/` 前缀校验。
- `pending-upload` 新增 `Source=recover` 分支；复用 `ObserverId`(chatId) / `PushName`(chatName) /
  `FileName`(messageId) / `ObjectKey` / `MiniType` / `FileLength` / `Seconds` / `PostedAt`，
  另加 `RecoverAckID/EventType/Kind/Text/FileName/EventAt`。
- 心跳追加 `recover_enabled` / `recover_pending` / `recover_dropped` / `recover_queue`。
- 🔴 **Lottie 贴纸原样上传，不在 Go 端替换**（2026-12）：`application/was` / `IsLottie=true`
  的贴纸正文是 gzip 的 Lottie JSON，对象键 `...{ext=was/bin}`，由 **App 侧 Lottie 渲染**。
  **不要改成上传 `pngThumbnail`**：会丢动画，且已入库的 `.was` 无法回溯（详情页仍空白）。
- 🔴 **bot 会话（Meta AI 等）整类不采集**（2026-11-25 线上）：`recoverIsBotChat` 在入口
  按 `Sender` / `Chat` 的 `IsBot()` 排除（返回 false，通用 `receivedMessage` 照旧跑）。
  这类会话用「反复编辑同一条消息」流式输出，每个 chunk 都是一次 edit 事件；原先采进来
  会落大量空白/重复条目并逐次发 FCM。
  另：其编辑正文还多一层 `botInvokeMessage`（`editedMessage{botInvokeMessage{...}}`），
  `recoverUnwrapMessage` 也补解这层（顺带 `LottieStickerMessage`）作为兜底；protocol
  分支在 unknown 时补了结构 WARN（只打包装形态、不打正文，与 secret 分支同口径）。
- **部署顺序 Server 先于 Go**：新 Go 配旧 Server 会因收不到 `recoverack` 让 outbox 涨到上限。
- 单测 `recover_test.go` 覆盖分类、编辑文本、view-once 判定、ackId 唯一性、扩展名推导。

### 8. Unseen 采集（2026-12）

与 Recover **复用同一套解析/下载/outbox**，但**开关、联系人集合、缓存、S3 前缀全部独立**：

- `unseenEnabled atomic.Bool` + `unseenContacts`（`statusObserverSet`，元素为 `normalizeStatusJid`
  后的 JID）。命令 `enable-unseen <号码...>` / `disable-unseen` **不读写** `recoverEnabled`。
- `handleRecoverMessage`：`forRecover = recoverEnabled`；`forUnseen = unseenEnabled &&
  unseenContacts.contains(normalizeStatusJid(chatID))`。两者都关直接 return；事件带
  `recover` / `unseen` 两个布尔标记（可同时 true）。
- 对象键分开：Recover `recover/{owner}/{messageId}{ext}`；Unseen `whatsapp/unseen/{owner}/{messageId}{ext}`。
  同一消息两边都开时**下载一次、上传两份**，删任一缓存不会带走另一边的媒体。
- 上传失败（2026-12 更新）：Recover 走既有 `pending-upload`（Source=recover）；Unseen
  **也接入了同一套暂存目录**（Source=unseen，优级 `recover 永久 > unseen > status > view-once`），
  重连后补传并重发同一 `eventAt`。Unseen-only 时事件**挂起**到补传成功再发布；
  Recover+Unseen 同时开启时先发布元数据版、同时暂存 Unseen 媒体，避免拖住 Recover；
  Server 对重投的 normal/edit 走 `updateMediaIfMissing` 只补媒体，view-once 由 upsert 补。
  数据仍只落 `unseen_message`，只是本地暂存目录共用。
- 事件复用 `recoverMessage` + `recover-outbox/`；`ackId` 不变，一条事件一次 ack。
- 心跳新增 `unseen_enabled` / `unseen_contacts`。
- **新类型（Phase 3b）**：`recoverClassify` 已支持 location（含 live）/ contact(vCard) /
  reaction；`recoverExtra` 输出 JSON（lat/lng/name/address、vcard、emoji/targetMessageId），
  随事件 `extra` 上报。reaction 不新建消息：`messageId` 用目标消息 ID，**只给 Unseen**
  （`recover=false, unseen=true`），Server 更新目标行 `extra_json`；目标不在缓存则丢弃。

## 库层目录结构（上游 + 定制）

```
whatsmeow/
├── client.go              ← 【核心】Client 结构体（连接管理、事件处理、自动重连）
├── send.go                ← 消息发送（GenerateMessageID、SendMessage、BuildPollCreation 等）
├── download.go            ← 媒体下载（Decrypt + Download）
├── upload.go              ← 媒体上传
├── message.go             ← 消息解密/处理
├── presence.go            ← 在线状态（SubscribePresence、SendPresence）
├── pair.go / pair-code.go ← 配对登录（QR 码、验证码）
├── connectionevents.go    ← 连接事件处理
├── keepalive.go           ← 心跳保活
├── prekeys.go             ← 预密钥管理
├── receipt.go             ← 消息回执（已读、已送达）
├── group.go               ← 群组操作
├── user.go                ← 用户信息查询
├── newsletter.go          ← Newsletter 功能
├── privacysettings.go     ← 隐私设置
├── call.go                ← 通话事件
├── notification.go        ← 通知处理
├── retry.go / mediaretry.go ← 重试机制
├── errors.go              ← 错误定义
├── internals.go           ← DangerousInternals（高级 API）
├── request.go             ← 底层请求发送
│
├── argo/                  ← Argo 查询协议（自定义）
│   ├── argo.go            ← Wire Type Store 加载、QueryID 映射
│   ├── argo-wire-type-store.argo  ← 嵌入的协议定义文件
│   └── name-to-queryids.json      ← 嵌入的查询名称映射
│
├── binary/                ← WhatsApp 二进制协议编解码
│   ├── decoder.go         ← XML-like 节点解码器
│   ├── node.go            ← Node 结构体
│   ├── attrs.go           ← 属性处理
│   ├── token/token.go     ← 协议 token 表
│   └── proto/             ← 旧版 protobuf 定义
│
├── proto/                 ← Protobuf 协议定义（自动生成）
│   ├── waE2E/             ← 端到端加密消息
│   ├── waWeb/             ← Web 协议
│   ├── waWa6/             ← WA6 协议
│   ├── waCommon/          ← 公共定义
│   └── ...（20+ 子目录）
│
├── socket/                ← WebSocket + Noise Protocol 通信
│   └── noisehandshake.go  ← Noise 协议握手
│
├── store/                 ← 客户端状态存储
│   ├── store.go           ← Device 结构体（JID、密钥、联系人等）
│   ├── sqlstore/          ← SQLite 持久化（容器、升级）
│   ├── signal.go          ← Signal 协议密钥存储
│   └── sessioncache.go    ← 会话缓存
│
├── types/                 ← 类型定义
│   ├── jid.go             ← JID（WhatsApp 标识符）
│   ├── events/            ← 所有事件类型定义
│   ├── presence.go        ← Presence 枚举
│   ├── message.go         ← 消息类型
│   ├── group.go           ← 群组类型
│   └── ...
│
├── util/                  ← 工具库
│   ├── log/               ← 日志（zerolog 封装）
│   ├── keys/              ← 密钥对
│   ├── gcmutil/           ← GCM 加密
│   └── hkdfutil/          ← HKDF 密钥派生
│
├── appstate/              ← App State 同步（收藏、静音、标签等）
└── mytest/ mytest2/       ← 项目定制入口（见上文）
```

## 与 Java Server 的通信协议

### Java → Go（Unix socket 命令）

Java Server 通过 Unix socket 向 Go 进程写入命令字符串（每行一条命令 + `\n`）：
- 登录命令、订阅命令、ViewOnce 开关等
- 每个用户的命令通过 Java 端 per-user 锁保证不交叉

### Go → Java（Unix socket 输出 — Proto 协议）

Go 进程通过 `ProtoOutput()` 函数经 socket 输出 **`##PROTO##` 前缀的 JSON 消息**，Java Server 的 `ProcessUtils` 解析 `ProtoMessage`（socket 断开时静默忽略，Java 重连后继续输出）。

**输出格式**：`##PROTO##{"type":"<消息类型>","field1":"value1",...}`

**消息类型常量**（定义在 `proto_output.go`）：

| 常量 | type 值 | 说明 |
|------|--------|------|
| `MsgPresence` | `presence` | 联系人在线/离线状态（`state`/`jid`/`lastSeen`/可选 `ts`，统一经 `PresenceCache` 输出；掉线期间缓冲、重连重放） |
| `MsgReadReceipt` | `readReceipt` | 消息已读回执 |
| `MsgReceivedMessage` | `receivedMessage` | 收到消息通知 |
| `MsgCheckUser` | `checkUser` | 号码检查结果 |
| `MsgGetAvatar` | `getAvatar` | 头像获取成功 |
| `MsgGetAvatarFail` | `getAvatarFail` | 头像获取失败。🆕 **2026-11-20 追加 `reason`**：`unauthorized`（对方隐私不允许）/ `not_set`（对方没设头像）/ `timeout`（超时）/ `error`（其它，临时性）。Server 只在**确定性**失败（前两个）时清空已存头像，`timeout`/`error` 保留旧 URL。旧版 Server 忽略该字段，向后兼容 |
| `MsgLoginSuccess` | `loginSuccess` | 登录成功 |
| `MsgPushName` | `pushName` | 用户昵称 |
| `MsgPhoneNumber` | `phoneNumber` | 用户手机号 |
| `MsgQrCode` | `qrCode` | QR 码数据 |
| `MsgLinkingCode` | `linkingCode` | 配对码 |
| `MsgQrTimeout` | `qrTimeout` | QR 码超时 |
| `MsgLogoutSuccess` | `logoutSuccess` | 登出确认 |
| `MsgViewOnceFile` | `viewOnceFile` | 阅后即焚文件通知 |
| `MsgViewOnceEnabled` | `viewOnceEnabled` | ViewOnce 开关确认 |
| `MsgPairError` | `pairError` | 配对错误。**Phase 2（2026-10-23）新增结构化字段**：`stage`(`pair_request`/`awaiting_code`/`pair_complete`/`connect`) / `reason`（机器码，如 `pair_hmac_mismatch`、`temp_banned`、`login_disconnected`）/ `status`（HTTP/IQ status 或 ban code 101–106，0 时不发）/ `elapsed_ms`（已出码按出码时刻算，未出码按 `pair-phone` 开始算）/ `code_issued` / `session_age_ms`（**2026-11-11 追加**：登录 websocket 从 `Connect` 起的存活毫秒数，未知时不发；Java 用它把「到点关闭」与「刚出码就断网」分开）。🔴 `error` 原文逐字不变（老 Java 只按文本分类；下发给 App 的 SSE 文案仍是 `"pair error"`） |
| `MsgStatusFile` | `statusFile` | **Status（动态）条目上报**（2026-09-22 新增）：`statusId` / `observerId` / `pushName` / `kind`(text·image·video·audio) / `miniType` / `fileLength` / `seconds` / `text`（文案，产品要求保存）/ `objectKey` / `thumbKey` / `postedAt`。⚠️ **必须走 `PresenceCache.Notify`，不得裸 `ProtoOutput`**——裸输出拿不到掉线缓冲，Java 掉线期间会直接丢。⚠️ `kind` 为媒体但 `objectKey` 为空 = 该条媒体不可用（超 100MB 只报元数据，或磁盘水位降级），App 侧据此渲染 |
| `MsgRecoverMessage` | `recoverMessage` | **消息恢复 / Unseen 事件上报**（2026-11-05；2026-12 加 Unseen）：`ackId` / `messageId` / `chatId` / `chatName` / `senderJid` / `eventType`(normal·revoke·edit·view_once) / `kind` / `text` / `originalText` / `objectKey`(Recover `recover/`) / `unseenObjectKey`(Unseen `whatsapp/unseen/`) / `mime` / `size` / `seconds` / `fileName` / `mediaSkipped` / `unseenMediaSkipped` / `recover` / `unseen` / `postedAt` / `eventAt`。⚠️ 必须走 `PresenceCache.Notify` + `recover-outbox/`；ack 用 `ackId` 而非 messageId。`recover`/`unseen` 两个标记可同时为 true，Server 按标记分别写两张表 |
| `MsgHeartbeat` | `heartbeat` | 进程心跳（60s 间隔） |
| `MsgResubscribe` | `resubscribe` | 重连后重订阅结果 |
| `MsgStreamReplaced` | `streamReplaced` | 被顶号（其他设备登录） |
| `MsgLoggedOut` | `loggedOut` | 服务端登出 |
| `MsgLoginState` | `loginState` | **attach 对账响应**（`checklogin` 命令）：`linked`（`Store.ID != nil`）。⚠️ 只在被问时发，不主动推送；老 Java 不认识该类型时会忽略 |
| `MsgPresenceStatus` | `presenceStatus` | 每 JID 订阅状态 + presence 新鲜度快照（`querypresence` 命令响应）：`count` / `items[]`（每项 `jid` / `subscribed` + `PresenceCache` 的 latest/lastArrivalMs）。供 Web 管理后台判断监听有效性 |
| `MsgDebugResult` | `debugResult` | 通用调试命令输出快照（`debug` 命令响应）：`cmd` / `args` / `output`（含命令期间捕获的 proto，截断至末 100KB）/ `ms` |
| `MsgSelfPrivacy` | `selfPrivacy` | 自身隐私设置变更（WhatsApp account sync `<privacy>` → `events.PrivacySettings`）：`lastSeen` / `online` / `lastSeenChanged` / `ts`。Go 按 `lastSeen` 值去重（一次修改可能连发多条相同通知）；whatsmeow 侧已补 `evt.NewSettings = *settings`（原先未赋值）。Server 收到可见值（all/contacts/contact_blacklist）时立即触发 Go `refreshpresence` 信标并推 data-only FCM `self_privacy` |

**配对失败事件处理（Phase 2，2026-10-23）**：`handler()` 新增 `*events.PairError` / `TemporaryBan` /
`ClientOutdated` / `ConnectFailure` / `StreamError` 五个分支，全部先 `if cli.IsLoggedIn() { return }`
（运行期重连失败不污染关联统计）。
🔴 **必须单独处理 `PairError`**：`pair.go:141-146` 在 `handlePair` 失败时**先 `cli.Disconnect()` 再派发
`PairError`**，而 `Disconnect()` 内部 `expectDisconnect()` ⇒ `connect()` 里
`!isExpectedDisconnect()` 不成立 ⇒ **`events.Disconnected` 不会触发**；`handleConnectFailure` 的默认
分支同样先 `expectDisconnect()`。所以这 5 类事件今天原本一条都到不了 Java，只能等 5 分钟 emitter 超时。
- 错误类型映射（`pairFailureOf`）：`ErrPairInvalidDeviceIdentityHMAC`→`pair_hmac_mismatch`(401)、
  `ErrPairInvalidDeviceSignature`→`pair_signature_mismatch`(401)、`*PairProtoError`→`pair_proto_error`(500)、
  `*PairDatabaseError`→`pair_db_error`(500)、`ErrPairRejectedLocally`→`pair_rejected_locally`(500)、
  其它→`pair_completion_failed`。
- 时间基准由 `pairAttempt`（`beginPairAttempt`/`markPairCodeIssued`/`endPairAttempt`）维护，
  `emitPairError` 用 `reported` 保证**一次尝试只上报一条**；`*events.PairSuccess` 只清状态、不发消息。
- 登录期 `Disconnected` 现在也带上 `code_issued` + `elapsed_ms` + `session_age_ms`，由 **Java** 区分
  「配对码过期」（`CODE_EXPIRED`）与「出码后网络中断」（`PAIR_NETWORK_DROP`）：
  `elapsed_ms >= 120s` **或** `session_age_ms >= 150s`（会话已过 WhatsApp 的固定关闭时刻）→ 过期；
  两者都不满足才是网络中断。⚠️ 只看 `elapsed_ms` 会把「Server 在旧 socket 上重发码后到点关闭」
  误判成网络中断（2026-11-11 线上 3/3 命中）。
- 单测：`mytest/pair_failure_test.go`（纯函数 `pairFailureOf` / `elapsedFor` / `sessionAgeFor`
  + 重建阈值约束 `TestLoginSessionRefreshThreshold`）。

**稳定性机制**：
- **连接用途标记协议**（`startCommandSocket` accept 循环）：首行发 `attach` 的连接才 `setProtoConn + Replay + flushPendingUploads`；命令/探测连接（sendCommand、health checker probe）只喂命令、不设后端、不重放——避免非 attach 连接提前消耗 PresenceCache 缓冲导致事件写进无人读取的 socket 而丢失。⚠️ **部署顺序：Java 先于 Go**（旧 Java + 新 Go 断裂）。见 `doc/Server重启窗口Observer操作与presence重放风险修复.md`
- **PresenceManager**（`presence_manager.go`）：跟踪所有已订阅的联系人 JID，`events.Connected` 时自动调用 `ResubscribeAll()` 重订阅；含退订标记集（`MarkUnsubscribed/ClearUnsubscribed/IsUnsubscribed`），软退订时 presence handler 跳过该 JID；`Subscribe` 为**粘性订阅**（断线发送失败也记录 JID，重连后 `ResubscribeAll` 补发，替代 Java `loginSuccess→checkObservers` 补订）。重加 JID 流程：`UnsubscribePresence`（**实测无效**，best-effort）→ 订阅 → 2s 内无推送则强制重连兜底（**重连是唯一可靠机制**，重连后 `ResubscribeAll` 全量重订必然重推）
- **PresenceCache**（`presence_cache.go`）：Java 掉线期间的事件重放缓存，覆盖两类事件——① presence（`Handle`）：先入缓冲，Java 在线立即排空、掉线留存，attach 后 `Replay()` 按序重放 + 溢出 JID latest 兜底，重放/实时均带 `ts` 还原历史时间；② 运行时通知（`Notify`，view-once 等）：纯 FIFO，`uploadAndNotify` 走 `Notify` 防 S3 孤儿，溢出记 ERROR；`Remove(jid)` 软退订时清空单 JID 滞留事件；`lastArrival`/`HasFreshEvent(jid,since)` 记录每 JID 最近实时事件到达时刻，供重加订阅后的新鲜度校验（2s 无推送 → 强制重连兜底，协议退订实测无效，重连是唯一可靠重推机制）
- **心跳**：每 60 秒输出 `heartbeat`，上报 goroutine 数、内存使用、订阅数、运行时间。内存分五列：`mem_mb`=Go 堆(`runtime.MemStats.Alloc`)、`rss_mb`=物理驻留(含共享,跨进程重复计数)、`pss_mb`=真实物理(共享页均摊)、`shared_mb`=共享页占用、**`dirty_mb`=Private_Dirty 匿名内存（不可回收）**。ps. 生产 Linux 读 `/proc/self/smaps_rollup`（解析是纯函数 `parseSmapsRollup`，有单测），Windows 无 `/proc` 时 rss/pss/shared/dirty 报 -1（Java/web 显示「—」）。详见 `doc/web页展示Whatsmeow进程真实内存占用方案.md`。
  🔴 **容量估算用 `dirty_mb` 而不是 `rss_mb`**（2026-11-26）：RSS 里含每个用户目录那份 `linux_go` 副本的**可回收代码页**，内存紧张的节点上内核会回收它们 —— 同一批进程在空闲节点上 RSS 34MB、在紧张节点上只有 18MB，而匿名内存全网都是 15–17MB。用 RSS 估算会把紧张节点的每进程成本低估约 16MB。详见 `doc/后台容量统计引入实测RSS精细口径实施记录.md`。
  **Status 指标**（2026-09-22 追加 5 项）：`status_enabled`(总开关)、`status_observers`(过滤集合大小)、`status_pending`(**outbox 待确认条数**)、`status_dropped`(**累计丢弃数**)、`status_queue`(待处理队列长度)。判读：`status_dropped > 0` = **有动态永久丢失，需告警**；`status_pending` 长期不降 = Server 没在 ack（多半是旧版 Server 未部署 `statusack`）
- **StreamReplaced 处理**：发送 Proto 通知 → `cli.Disconnect()` → `time.Sleep(3s)` → `os.Exit(42)`
- **LoggedOut 处理**：发送 Proto 通知 → `cli.Disconnect()` → `time.Sleep(3s)` → `os.Exit(43)`
  - **attach 对账（2026-11-27，B 方案）**：`loggedOut` 在 Java 断开窗口内无法送达（事件只走当前 socket，进程随后退出）；新进程 attach 后 Java 发 `checklogin`，Go 回 `loginState.linked=false`，Java 按登出收尾。覆盖「store 会话被 `Store.Delete()` 删除」的场景。⚠️ `StreamReplaced` 不删 store，`linked` 仍为 true，B 覆盖不到——需要 A 方案（`control-outbox` + ack 回放）或长断连判据。详见 `doc/生产问题记录.md` #24。
  - **部署顺序（本特性）**：**Go 先、Java 后**。新 Go 只在被 `checklogin` 问到时才回 `loginState`；旧 Java 不会问。反过来（Java 先）老 Go 会对每个 attach 打 `Unknown command: checklogin`（虽只进 Tier 3.5，不触发重启，但会刷日志）。
- **ViewOnce 超时保护**：下载 60 秒超时（`context.WithTimeout`），上传 60 秒超时（`viewOnceUploadTimeout`，经 `uploadFileToS3` 的 `timeout` 参数传入）（2026-09-23 核对）

### Go → Java（库级别日志 — 辅助）

whatsmeow 库自身的 `log.Errorf` / `log.Warnf` 输出仍为纯文本行，Java 通过 `line.contains()` / 正则匹配作为回退：
```
[Client/Socket ERROR] reconnecting in background    ← 库自动重连
```

⚠️ **`getavatar` 的失败原因打到 Debug、不进 `[Main ERROR]`**（2026-11-20）：「对方隐藏头像」极常见，
Error 级别会刷屏。现在 `log.Debugf("Failed to get avatar for %s: %v", ...)`，同时把归并后的
`reason` 塞进 `getAvatarFail` proto —— 排查看 Server 日志里的 `reason=` 即可（不用开 Go Debug）。

**注意**：`[Main ERROR]` 来自 `handleCmd()` 的命令执行失败（如 getavatar 目标没有头像），Java 端将其视为命令级错误（不触发重启），仅 `[Client*/Database*]` 错误进入重启频率窗口。

## 配置与依赖

### 运行时配置

- ~~**`amazon.yaml`**~~（已废弃，不再嵌入）：AWS S3 凭证改由 Server 侧持有，Go 通过预签名 URL 上传
- **`WaClientInfo.json`**（mytest2 用）：用户文件目录路径
- **SQLite DB**：每个用户独立 `mdtest.db`，存储密钥、联系人、会话等

### 关键依赖

| 库 | 用途 |
|----|------|
| `go.mau.fi/libsignal` | Signal 协议（端到端加密） |
| `github.com/coder/websocket` | WebSocket 通信 |
| `github.com/rs/zerolog` | 结构化日志 |
| `google.golang.org/protobuf` | Protobuf 序列化 |
| `github.com/mattn/go-sqlite3` | SQLite 驱动（CGO） |
| ~~`github.com/aws/aws-sdk-go-v2`~~ | ~~S3 上传（ViewOnce 媒体）~~ 已移除（方案B：改用 Server 预签名 URL） |
| `github.com/gabriel-vasile/mimetype` | MIME 类型检测 |
| `github.com/gin-gonic/gin` | HTTP API（mytest2） |
| `github.com/beeper/argo-go` | Argo 查询协议 |
| `golang.org/x/crypto` | 加密工具 |

## 上游同步

### 同步脚本

使用 `sync-upstream.sh` 自动化合并上游更新：

```bash
cd whatsmeow
./sync-upstream.sh
```

脚本会自动：
1. 拉取上游最新代码
2. 创建同步分支
3. 合并主分支的定制代码
4. 验证编译
5. 合并回主分支

### 冲突处理

如果合并时出现冲突，脚本会提示手动处理。**库层（`mytest/`、`mytest2/` 之外）的 fork 定制共 5 个文件**，分两类
（2026-09-23 经 `git diff upstream/main` 核对）：

**一、改上游既有文件（会冲突，需手动加回）**：

| 文件 | 改动内容 | 处理方式 |
|------|---------|---------|
| `client.go` | `OnLoginSuccess` 回调、日志改进、passkey 字段简化 | 接受上游改动，手动加回 `OnLoginSuccess` 回调 |
| `connectionevents.go` | `OnLoginSuccess` 回调调用、日志改进 | 接受上游改动，手动加回回调调用 |
| `pair.go` | `IOS_PHONE → PairClientChrome` 映射 | 接受上游改动，手动加回 case |
| `presence.go` | 新增 `UnsubscribePresence()`（上游无此 API，发 `<presence type=unsubscribe>`） | 上游若无同名函数改动则无冲突；若冲突，保留本 fork 的 `UnsubscribePresence` |
| `download.go` | ① 新增 `MediaImageThumbnail`/`MediaVideoThumbnail` 两个媒体类型（app-info `WhatsApp Image/Video Thumbnail Keys`）；② `classToThumbnailMediaType` 补 `ImageMessage`/`VideoMessage`（上游只认 `ExtendedTextMessage`）；③ 两个 interface 断言 | 接受上游改动，按 ① ② ③ 手动加回。用途见 `doc/Status缩略图清晰度修复实施记录.md`（Status 网格缩略图发糊） |

**二、fork 新增文件（上游不存在，一般无冲突，但需确认未被上游同名文件挤掉）**：

- `store/deviceconfig.go` —— `SetDeviceFingerprintIOS()`，见上文 §0。**这正是 `store/clientpayload.go` 能保持零定制的原因**
  （iOS 指纹已提取到该文件在运行时配置）。

**其余文件在本 fork 无定制**：与 `upstream/main` 的差异仅来自「上游比 fork 新」（例如 `store/clientpayload.go` 只差 `waVersion` 常量、
`types/events/events.go` 只差上游**删除**的 `RotateADVSecret` / `HistorySync.Notification`），合并时一律接受上游改动。

### 手动同步（不使用脚本）

如果需要手动同步：

```bash
# 1. 拉取上游
git fetch upstream

# 2. 合并
git checkout main
git merge upstream/main --no-commit

# 3. 解决冲突（如有）

# 4. 验证编译
GOROOT=D:\developmentKit\gosdk\go1.26.2 go build ./...

# 5. 提交
git commit -m "sync: merge upstream changes"
```

## 注意事项

1. **CGO 依赖**：编译时必须启用 CGO（`CGO_ENABLED=1`），需要对应平台的 C 编译器
2. **SQLite 锁定**：每个 Go 进程使用独立的 `mdtest.db`，不存在并发锁问题
3. **LID 解析**：WhatsApp 正在从电话号码迁移到 LID，所有事件中的 sender 可能返回 LID 而非真实号码，必须通过 `searchPhoneNum()` 转换
4. **ViewOnce 下载**：异步进行（`go func()`），不阻塞主事件循环；上传到 S3 后才输出通知
5. **Proto 协议同步**：修改 `##PROTO##` 消息格式或新增消息类型时，需同步修改 Go 的 `proto_output.go`（常量定义）和 Java 的 `TerminalConstants.java`（常量）+ `ProcessUtils.java`（处理逻辑）
6. **上游同步**：Fork 版本需定期与 `tulir/whatsmeow` 同步协议更新，注意解决合并冲突
7. **同步脚本**：使用 `sync-upstream.sh` 自动化同步流程
8. **`mytest2` 是实验性**：多客户端 HTTP 版本尚在开发中，当前生产环境使用 `mytest`（单客户端 + Java Server 管理）
9. **argo 目录**：包含自定义的 Argo 协议查询定义，嵌入了 `.argo` 和 `.json` 文件
10. **跨仓库联动**：修改 Proto 消息格式或 Go↔Java 通信协议后，检查 `watracker-server/CLAUDE.md` 是否需要同步更新（根目录 CLAUDE.md 的「文档同步」规则）
11. **history JSON 文件（已停止生成，2026-10-27）**：原每次 `events.HistorySync` 都会把完整报文缩进写盘
    （`history-<startupTime>-<seq>.json`，单文件 1–38 MB），**全仓库无任何读取方**，线上三台子节点累计
    15.6 GB。现 `mytest/main.go` 的该分支只留一行 `log.Debugf` 摘要、不再落盘；存量由 Server 的
    `DiskCleanupScheduler` 定时清理（`history-*.json` 保留 24h）。`mytest2` 的实验分支未同步。
    详见 `doc/子服务器lshome磁盘清理与日志瘦身实施记录.md`
12. ~~**`amazon.yaml` 包含 S3 密钥**~~：方案B 后 Go 不再嵌入/使用，S3 密钥集中在 Server 侧；旧密钥若曾随二进制/仓库分发建议在 AWS 轮换一次
13. **单测卡死保护（2026-12）**：`mytest` 的 `TestMain` 有 **90 秒硬看门狗**——任何测试/goroutine
    卡住，90s 后打印全部 goroutine 栈并退出，不再等 `go test` 默认的 10 分钟超时。
    确有慢测试时用 `WA_GO_TEST_WATCHDOG_SECONDS` 放宽。
    🔴 **`net.Pipe` 必须用 `newDrainedPipe(t)`**（`presence_cache_test.go`）：它是同步无缓冲管道，
    一端写、另一端没人读会永久阻塞。2026-12 实测 `TestStatusOutboxLifecycle` 因此卡了 10 分钟，
    全量测试从 2.5 秒变成超时失败。
