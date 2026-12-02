package main

// 消息恢复（Recover）采集。
//
// 与 Status 的差别：
//   - 不按 observer 过滤，**所有一对一单聊**都采集（群聊 / status@broadcast / newsletter 跳过）；
//   - 普通消息只进 3 天缓冲（Java 侧不可见）；撤回 / 编辑 / view-once 才升级为 permanent；
//   - 必须处理 ProtocolMessage(REVOKE / MESSAGE_EDIT)，且要在通用 receivedMessage 之前分流。
//
// 三条纪律：
//  1. ProtocolMessage 的 REVOKE / EDIT 必须在通用消息处理之前 return，否则编辑事件会被
//     whatsmeow 规范化成「原消息 ID + 新内容」并当普通消息归档，**原文被静默覆盖**。
//  2. 媒体全部下载并上传（产品定案不设上限），但只对「点过开始」的用户开启；
//     每用户 1 个 worker、队列 256、磁盘水位兜底，避免全量单聊把节点打爆。
//  3. 上报走 outbox（`recover-outbox/{ackId}.json`），收到 Java 的 `recoverack <ackId>` 才删。
//     同一 messageId 可能有 edit/revoke 多个事件，**ackId 必须带 eventType + eventAt**，
//     不能只用 messageId（否则后一个事件会覆盖前一个的 outbox 记录）。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const (
	recoverWorkerConcurrency = 1
	recoverQueueCap          = 256
	recoverDedupMax          = 5000
	recoverDownloadTimeout   = 120 * time.Second
	recoverUploadTimeout     = 120 * time.Second
	recoverReplayMinGap      = 5 * time.Minute
)

var (
	// recoverEnabled 是「用户点过开始 + 服务端下发 enable-recover」的运行时开关。
	// 与 enableViewOnce 的裸 bool 不同：必须 atomic（命令 goroutine 写、事件 goroutine 读）。
	recoverEnabled atomic.Bool

	// unseenEnabled / unseenContacts 是 **Unseen 自己的** 开关与联系人集合，
	// 与 recoverEnabled 完全独立：停 Recover 不影响 Unseen，停 Unseen 也不影响 Recover。
	// 服务端下发 enable-unseen <号码...> / disable-unseen；集合元素为 normalizeStatusJid 形式。
	unseenEnabled  atomic.Bool
	unseenContacts = &statusObserverSet{}

	recoverSeen = newStatusSeenSet(recoverDedupMax)

	// recoverQueue: 待下载/上传的媒体任务；文字与撤回/编辑直接发布，不入队。
	recoverQueue = make(chan *recoverJob, recoverQueueCap)

	recoverDropped atomic.Int64

	// recoverPnFallbackLogged: PN 解析失败的告警只打前 20 条，避免 LID 联系人刷屏。
	recoverPnFallbackLogged atomic.Int32
)

var recoverOutboxDir = "recover-outbox"

// recoverOutboxMax: outbox 条数上限，超出丢最旧并记 ERROR。用 var 便于单测调小。
var recoverOutboxMax = 5000

var recoverReplayMu sync.Mutex

var recoverReplayLast = struct {
	mu   sync.Mutex
	last map[string]time.Time
}{last: make(map[string]time.Time)}

// ---------------------------------------------------------------------------
// 事件入口
// ---------------------------------------------------------------------------

// handleRecoverMessage 处理一条普通（非 status@broadcast）消息。
//
// 返回值 = 是否已被本函数「消费」：
//   - true：这是 REVOKE / MESSAGE_EDIT 等协议消息，调用方必须 **直接 return**，
//     不能再走通用 receivedMessage（否则编辑会被当普通消息、原文被覆盖）；
//   - false：普通/view-once 消息，调用方继续走通用处理（在线活动推断仍需要）。
func handleRecoverMessage(evt *events.Message) bool {
	if evt == nil || evt.Message == nil {
		return false
	}
	recoverOn := recoverEnabled.Load()
	unseenOn := unseenEnabled.Load()
	if !recoverOn && !unseenOn {
		return false
	}
	// bot 会话（Meta AI 等）整类排除：不采集，也不消费（通用 receivedMessage 照旧跑）。
	// 依据 2026-11-25 线上：Meta AI 用「反复编辑同一条消息」流式输出，每个 chunk 都是一次
	// edit 事件 —— 既会落大量条目，也会逐次触发 FCM。
	if recoverIsBotChat(evt) {
		return false
	}
	// 群聊/自己发的：不采集，但也不能消费——通用 receivedMessage 仍要跑
	if evt.Info.IsGroup || evt.Info.IsFromMe {
		return false
	}
	// 动态（status@broadcast）已在上层分支处理；newsletter/channel 不是单聊
	if evt.Info.Chat == types.StatusBroadcastJID ||
		strings.Contains(strings.ToLower(evt.Info.Chat.String()), "newsletter") {
		return false
	}

	ctx := context.Background()
	eventAt := evt.Info.Timestamp.UnixMilli()
	if eventAt <= 0 {
		eventAt = time.Now().UnixMilli()
	}

	// 两条采集线共用同一套解析/下载，但**开关与过滤集合独立**：
	// Recover 开启时是全量 1:1；Unseen 只采服务端下发的联系人集合。
	chatID := recoverChatID(ctx, evt)
	forRecover := recoverOn
	forUnseen := unseenOn && unseenContacts.contains(normalizeStatusJid(chatID))
	if !forRecover && !forUnseen {
		return false
	}

	// ① ProtocolMessage 必须最先分流（RawMessage 才是未被规范化前的原文）
	if pm := evt.RawMessage.GetProtocolMessage(); pm != nil {
		switch pm.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			originalID := pm.GetKey().GetID()
			if originalID != "" {
				ackID := recoverAckID(originalID, "revoke", eventAt)
				if recoverSeen.mark(ackID) {
					publishRecover(map[string]any{
						"ackId":     ackID,
						"messageId": originalID,
						"chatId":    chatID,
						"chatName":  recoverChatName(ctx, evt),
						"senderJid": evt.Info.Sender.String(),
						"eventType": "revoke",
						"kind":      "",
						"text":      "",
						"postedAt":  int64(0),
						"eventAt":   eventAt,
						"recover":   forRecover,
						"unseen":    forUnseen,
					})
				}
			}
			return true

		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			originalID := pm.GetKey().GetID()
			if originalID != "" {
				text, kind := recoverEditedTextAndKind(pm.GetEditedMessage())
				logRecoverEdit("protocol", originalID, kind, text)
				if text == "" && kind == "unknown" {
					// 只打结构、不打内容：若仍出现，说明编辑 payload 还有未覆盖的包装。
					// 2026-11-25 线上实例：Meta AI（bot 会话）的流式编辑包在 botInvokeMessage 里，
					// 未解这层 → 每次编辑都落一条空白永久行（列表显示「无编辑历史」）。
					inner := pm.GetEditedMessage()
					log.Warnf("recover: protocol edit content unknown (message %s, target %s): "+
						"conv=%d ext=%v image=%v video=%v doc=%v botInvoke=%v lottie=%v edited=%v",
						evt.Info.ID, originalID,
						len(inner.GetConversation()),
						inner.GetExtendedTextMessage() != nil,
						inner.GetImageMessage() != nil,
						inner.GetVideoMessage() != nil,
						inner.GetDocumentMessage() != nil,
						inner.GetBotInvokeMessage() != nil,
						inner.GetLottieStickerMessage() != nil,
						inner.GetEditedMessage() != nil)
				}
				if recoverUnseenOnlyKind(kind) {
					forRecover = false
				}
				if !forRecover && !forUnseen {
					return true
				}
				ackID := recoverAckID(originalID, "edit", eventAt)
				if recoverSeen.mark(ackID) {
					publishRecover(map[string]any{
						"ackId":        ackID,
						"messageId":    originalID,
						"chatId":       chatID,
						"chatName":     recoverChatName(ctx, evt),
						"senderJid":    evt.Info.Sender.String(),
						"eventType":    "edit",
						"kind":         kind,
						"text":         text,
						"originalText": "",
						"extra":        recoverExtra(pm.GetEditedMessage()),
						"postedAt":     int64(0),
						"eventAt":      eventAt,
						"recover":      forRecover,
						"unseen":       forUnseen,
					})
				}
			}
			return true

		default:
			// 其它协议消息（临时设置、历史同步等）没有可归档内容；
			// 消费掉，避免落到通用 receivedMessage 被当成一条真实消息。
			return true
		}
	}

	// ② 新加密编辑路径：WhatsApp 新版客户端把编辑放在 SecretEncryptedMessage 里。
	//    原先只打 WARN 就放行，编辑会落到 normal → Server 写 buffered → 列表不可见
	//    （2026-11-05 本地联调报障）。这里用 whatsmeow 自带的 `DecryptSecretEncryptedMessage`
	//    解密（依赖原消息的 message secret，`storeMessageSecret` 在收原消息/历史同步时已落库），
	//    再按 `edit` 事件上报；`messageId` 取 `targetMessageKey.id`（原消息 ID）。
	if enc := evt.Message.GetSecretEncryptedMessage(); enc != nil {
		if enc.GetSecretEncType() != waE2E.SecretEncryptedMessage_MESSAGE_EDIT {
			log.Warnf("recover: SecretEncryptedMessage type %s observed (message %s), not handled",
				enc.GetSecretEncType().String(), evt.Info.ID)
			return false
		}
		targetID := enc.GetTargetMessageKey().GetID()
		if targetID == "" {
			log.Warnf("recover: secret edit missing target key (message %s)", evt.Info.ID)
			return true
		}
		if cli == nil {
			log.Warnf("recover: secret edit without cli (message %s)", evt.Info.ID)
			return true
		}
		decrypted, err := cli.DecryptSecretEncryptedMessage(ctx, evt)
		if err != nil {
			// 原消息 secret 缺失/解密失败：消费掉，避免落成一条 normal buffered；
			// 需要用户重新收一条新消息后再编辑才可能拿到 secret。
			log.Warnf("recover: secret edit decrypt failed (message %s, target %s): %v",
				evt.Info.ID, targetID, err)
			return true
		}
		text, kind := recoverEditedTextAndKind(decrypted)
		logRecoverEdit("secret", targetID, kind, text)
		if text == "" && kind == "unknown" {
			// 只打结构、不打内容：若仍出现，说明解密后的 payload 还有未覆盖的包装。
			log.Warnf("recover: secret edit content unknown (message %s, target %s): "+
				"conv=%d ext=%v image=%v video=%v doc=%v",
				evt.Info.ID, targetID,
				len(decrypted.GetConversation()),
				decrypted.GetExtendedTextMessage() != nil,
				decrypted.GetImageMessage() != nil,
				decrypted.GetVideoMessage() != nil,
				decrypted.GetDocumentMessage() != nil)
		}
		if recoverUnseenOnlyKind(kind) {
			forRecover = false
		}
		if !forRecover && !forUnseen {
			return true
		}
		ackID := recoverAckID(targetID, "edit", eventAt)
		if recoverSeen.mark(ackID) {
			publishRecover(map[string]any{
				"ackId":        ackID,
				"messageId":    targetID,
				"chatId":       chatID,
				"chatName":     recoverChatName(ctx, evt),
				"senderJid":    evt.Info.Sender.String(),
				"eventType":    "edit",
				"kind":         kind,
				"text":         text,
				"originalText": "",
				"extra":        recoverExtra(decrypted),
				"postedAt":     int64(0),
				"eventAt":      eventAt,
				"recover":      forRecover,
				"unseen":       forUnseen,
			})
		}
		return true
	}

	// ③ EditedMessage 包裹形态（新客户端）：`UnwrapRaw` 已把 evt.Message 解到编辑后的内容，
	//    并置 `IsEdit=true`；这种事件的 RawMessage 里**没有 ProtocolMessage**，
	//    上面的 REVOKE/MESSAGE_EDIT 分支抓不到。若不在这里处理，会落到下面的 normal 分支，
	//    Server 写成 `status='buffered'` → 列表不可见（2026-11-05 本地联调报障）。
	if evt.IsEdit {
		if evt.Info.ID != "" {
			text, kind := recoverEditedTextAndKind(evt.Message)
			logRecoverEdit("isEdit", evt.Info.ID, kind, text)
			if text == "" && kind == "unknown" {
				log.Warnf("recover: IsEdit content unknown (message %s)", evt.Info.ID)
			}
			// location/contact/reaction 2026-12 起暂停采集（Unseen 与 Recover 同类型）。
			if recoverUnseenOnlyKind(kind) {
				return true
			}
			if !forRecover && !forUnseen {
				return true
			}
			ackID := recoverAckID(evt.Info.ID, "edit", eventAt)
			if recoverSeen.mark(ackID) {
				publishRecover(map[string]any{
					"ackId":        ackID,
					"messageId":    evt.Info.ID,
					"chatId":       chatID,
					"chatName":     recoverChatName(ctx, evt),
					"senderJid":    evt.Info.Sender.String(),
					"eventType":    "edit",
					"kind":         kind,
					"text":         text,
					"originalText": "",
					"extra":        recoverExtra(evt.Message),
					"postedAt":     int64(0),
					"eventAt":      eventAt,
					"recover":      forRecover,
					"unseen":       forUnseen,
				})
			}
		}
		return true
	}

	// ④ reaction：2026-12 PM 定案「Unseen 暂与 Recover 消息类型一致」，reaction 不采集；
	// 通用 receivedMessage 仍要跑（在线活动推断）。
	if evt.Message.GetReactionMessage() != nil {
		return false
	}

	if evt.Info.ID == "" {
		return false
	}

	isViewOnce := recoverIsViewOnce(evt)
	eventType := "normal"
	if isViewOnce {
		eventType = "view_once"
	}

	postedAt := evt.Info.Timestamp.UnixMilli()
	if postedAt <= 0 {
		postedAt = time.Now().UnixMilli()
	}

	// 普通/view-once 的 ackId 用 postedAt（稳定），重复投递会被同一 key 吃掉
	ackID := recoverAckID(evt.Info.ID, eventType, postedAt)
	if !recoverSeen.mark(ackID) {
		return false
	}

	kind, media, mime, fileName, size, seconds, text := recoverClassify(evt.Message)
	if kind == "" {
		// 无内容/未知类型：不归档；通用 receivedMessage 仍要跑
		return false
	}
	// location/contact/reaction 2026-12 起暂停采集（Unseen 与 Recover 同类型）。
	if recoverUnseenOnlyKind(kind) {
		return false
	}
	if !forRecover && !forUnseen {
		return false
	}

	job := &recoverJob{
		messageID: evt.Info.ID,
		ackID:     ackID,
		chatID:    chatID,
		chatName:  recoverChatName(ctx, evt),
		senderJid: evt.Info.Sender.String(),
		eventType: eventType,
		kind:      kind,
		text:      text,
		mime:      mime,
		fileName:  fileName,
		size:      size,
		seconds:   seconds,
		postedAt:  postedAt,
		eventAt:   eventAt,
		extra:     recoverExtra(evt.Message),
		media:     media,
		// 两条 sink 独立：一个事件可同时喂 Recover 与 Unseen，各自带自己的对象键。
		forRecover: forRecover,
		forUnseen:  forUnseen,
	}
	if job.chatID == "" {
		// 解析不出号码就不归档：分组键为空会把所有未知联系人串成一行
		log.Warnf("recover %s: blank chatId, skip (sender %s)", evt.Info.ID, evt.Info.Sender.String())
		return false
	}
	if media != nil {
		if forRecover {
			job.objectKey = recoverObjectKey(evt.Info.ID, mime, fileName)
		}
		if forUnseen {
			job.unseenObjectKey = unseenObjectKey(evt.Info.ID, mime, fileName)
		}
	}
	enqueueRecoverJob(job)
	return false
}

// recoverIsBotChat 判断事件是否属于 bot 会话（Meta AI 等）。
// Sender 与 Chat 任一命中即可：bot 消息既可能用 bot 服务器 JID，也可能映射到 PN JID
// （`types.IsBot()` 两种都认），只判一侧会漏。
func recoverIsBotChat(evt *events.Message) bool {
	if evt == nil {
		return false
	}
	return evt.Info.Sender.IsBot() || evt.Info.Chat.IsBot()
}

// recoverIsViewOnce 兼容新旧三种包装与「媒体自身 GetViewOnce()」。
func recoverIsViewOnce(evt *events.Message) bool {
	if evt.IsViewOnce || evt.IsViewOnceV2 || evt.IsViewOnceV2Extension {
		return true
	}
	m := evt.Message
	if i := m.GetImageMessage(); i != nil && i.GetViewOnce() {
		return true
	}
	if v := m.GetVideoMessage(); v != nil && v.GetViewOnce() {
		return true
	}
	if a := m.GetAudioMessage(); a != nil && a.GetViewOnce() {
		return true
	}
	// PTV（圆形视频）的 view-once 形态：GetPtvMessage() 返回 *VideoMessage
	if p := m.GetPtvMessage(); p != nil && p.GetViewOnce() {
		return true
	}
	return false
}

// recoverClassify 返回 (kind, media, mime, fileName, size, seconds, text)。
// kind 为空表示「没有可归档内容」。
func recoverClassify(m *waE2E.Message) (string, whatsmeow.DownloadableMessage, string, string, uint64, uint32, string) {
	if m == nil {
		return "", nil, "", "", 0, 0, ""
	}
	if text := m.GetConversation(); text != "" {
		return "text", nil, "", "", 0, 0, text
	}
	if e := m.GetExtendedTextMessage(); e != nil {
		return "text", nil, "", "", 0, 0, e.GetText()
	}
	if i := m.GetImageMessage(); i != nil {
		return "image", i, i.GetMimetype(), "", i.GetFileLength(), 0, i.GetCaption()
	}
	if v := m.GetVideoMessage(); v != nil {
		return "video", v, v.GetMimetype(), "", v.GetFileLength(), v.GetSeconds(), v.GetCaption()
	}
	if a := m.GetAudioMessage(); a != nil {
		return "audio", a, a.GetMimetype(), "", a.GetFileLength(), a.GetSeconds(), ""
	}
	if d := m.GetDocumentMessage(); d != nil {
		return "document", d, d.GetMimetype(), d.GetFileName(), d.GetFileLength(), 0, d.GetCaption()
	}
	if s := m.GetStickerMessage(); s != nil {
		return "sticker", s, s.GetMimetype(), "", s.GetFileLength(), 0, ""
	}
	if p := m.GetPtvMessage(); p != nil {
		return "ptv", p, p.GetMimetype(), "", p.GetFileLength(), p.GetSeconds(), p.GetCaption()
	}
	if l := m.GetLocationMessage(); l != nil {
		text := l.GetName()
		if text == "" {
			text = l.GetAddress()
		}
		if text == "" {
			text = "Location"
		}
		return "location", nil, "", "", 0, 0, text
	}
	if l := m.GetLiveLocationMessage(); l != nil {
		text := l.GetCaption()
		if text == "" {
			text = "Live location"
		}
		return "location", nil, "", "", 0, 0, text
	}
	if c := m.GetContactMessage(); c != nil {
		return "contact", nil, "", "", 0, 0, c.GetDisplayName()
	}
	if cs := m.GetContactsArrayMessage(); cs != nil {
		if n := len(cs.GetContacts()); n == 1 {
			return "contact", nil, "", "", 0, 0, cs.GetContacts()[0].GetDisplayName()
		}
		return "contact", nil, "", "", 0, 0, strconv.Itoa(len(cs.GetContacts())) + " contacts"
	}
	if r := m.GetReactionMessage(); r != nil {
		return "reaction", nil, "", "", 0, 0, r.GetText()
	}
	return "", nil, "", "", 0, 0, ""
}

// recoverUnseenOnlyKind 标记 2026-12 起暂停采集的 kind（location/contact/reaction）。
// 解析函数仍保留，便于后续恢复；但事件入口直接丢弃，两个 sink 都不写。
func recoverUnseenOnlyKind(kind string) bool {
	return kind == "location" || kind == "contact" || kind == "reaction"
}

// recoverExtra 返回结构化 JSON（location/contact/reaction）；其它类型为空串。
// 外层可能包着 EditedMessage / botInvokeMessage 等，先解开再取。
func recoverExtra(m *waE2E.Message) string {
	m = recoverUnwrapMessage(m)
	if m == nil {
		return ""
	}
	if l := m.GetLocationMessage(); l != nil {
		return recoverExtraJSON(map[string]any{
			"lat":     l.GetDegreesLatitude(),
			"lng":     l.GetDegreesLongitude(),
			"name":    l.GetName(),
			"address": l.GetAddress(),
			"url":     l.GetURL(),
			"live":    false,
			"comment": l.GetComment(),
		})
	}
	if l := m.GetLiveLocationMessage(); l != nil {
		return recoverExtraJSON(map[string]any{
			"lat":      l.GetDegreesLatitude(),
			"lng":      l.GetDegreesLongitude(),
			"caption":  l.GetCaption(),
			"live":     true,
			"sequence": l.GetSequenceNumber(),
		})
	}
	if c := m.GetContactMessage(); c != nil {
		return recoverExtraJSON(map[string]any{
			"displayName": c.GetDisplayName(),
			"vcard":       c.GetVcard(),
		})
	}
	if cs := m.GetContactsArrayMessage(); cs != nil {
		contacts := make([]map[string]any, 0, len(cs.GetContacts()))
		for _, c := range cs.GetContacts() {
			contacts = append(contacts, map[string]any{
				"displayName": c.GetDisplayName(),
				"vcard":       c.GetVcard(),
			})
		}
		return recoverExtraJSON(map[string]any{
			"displayName": cs.GetDisplayName(),
			"contacts":    contacts,
		})
	}
	if r := m.GetReactionMessage(); r != nil {
		return recoverExtraJSON(map[string]any{
			"emoji":           r.GetText(),
			"targetMessageId": r.GetKey().GetID(),
		})
	}
	return ""
}

func recoverExtraJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// recoverEditedTextAndKind 从 MESSAGE_EDIT 的新内容里取文本与类型。
//
// ⚠️ 编辑内容可能被包在多层 Message 里（ProtocolMessage.EditedMessage /
// EditedMessage / DeviceSentMessage / BotInvokeMessage / Ephemeral / DocumentWithCaption ...）。
// 2026-11-05 实测 `SecretEncryptedMessage(MESSAGE_EDIT)` 解密后的 payload 就不是
// 直接的 Conversation，必须逐层解开，否则会返回 `("", "unknown")`，
// Server 把 text_content 覆盖成空串，列表摘要变空白。
// logRecoverEdit 打一条编辑事件摘要（三个分支共用）。
//
// 只打**长度**不打正文：正文属于用户隐私，日志里有长度+kind 就足以判断
// 「是解析失败（len=0 + kind=unknown）还是正常取到」。
// 排查「编辑没有推送」时，这三条 INFO 与 Server 的 `edit applied` / `edit redelivered`
// 是同一事件在两端的一对锚点。
func logRecoverEdit(form, targetID, kind, text string) {
	log.Infof("recover: edit event form=%s target=%s kind=%s textLen=%d",
		form, targetID, kind, len(text))
}

func recoverEditedTextAndKind(m *waE2E.Message) (string, string) {
	m = recoverUnwrapMessage(m)
	if m == nil {
		return "", "text"
	}
	if text := m.GetConversation(); text != "" {
		return text, "text"
	}
	if e := m.GetExtendedTextMessage(); e != nil {
		if text := e.GetText(); text != "" {
			return text, "text"
		}
	}
	if i := m.GetImageMessage(); i != nil {
		return i.GetCaption(), "image"
	}
	if v := m.GetVideoMessage(); v != nil {
		return v.GetCaption(), "video"
	}
	if d := m.GetDocumentMessage(); d != nil {
		return d.GetCaption(), "document"
	}
	if a := m.GetAudioMessage(); a != nil {
		return "", "audio"
	}
	if l := m.GetLocationMessage(); l != nil {
		text := l.GetName()
		if text == "" {
			text = l.GetAddress()
		}
		return text, "location"
	}
	if l := m.GetLiveLocationMessage(); l != nil {
		return l.GetCaption(), "location"
	}
	if c := m.GetContactMessage(); c != nil {
		return c.GetDisplayName(), "contact"
	}
	if cs := m.GetContactsArrayMessage(); cs != nil {
		return cs.GetDisplayName(), "contact"
	}
	if r := m.GetReactionMessage(); r != nil {
		return r.GetText(), "reaction"
	}
	return "", "unknown"
}

// recoverUnwrapMessage 逐层解开编辑 payload 的外层包裹，返回最内层的内容 Message。
func recoverUnwrapMessage(m *waE2E.Message) *waE2E.Message {
	for i := 0; i < 6 && m != nil; i++ {
		switch {
		case m.GetProtocolMessage().GetEditedMessage() != nil:
			m = m.GetProtocolMessage().GetEditedMessage()
		case m.GetEditedMessage().GetMessage() != nil:
			m = m.GetEditedMessage().GetMessage()
		case m.GetDeviceSentMessage().GetMessage() != nil:
			m = m.GetDeviceSentMessage().GetMessage()
		// 🔴 bot 会话（Meta AI 等）：消息正文包在 botInvokeMessage（FutureProofMessage）里。
		// 被编辑时是 `editedMessage{botInvokeMessage{...}}`，不解这层会得到 ("", "unknown")，
		// Server 会把它当成「无原行的空编辑」插入一条空白永久行（2026-11-25 线上）。
		case m.GetBotInvokeMessage().GetMessage() != nil:
			m = m.GetBotInvokeMessage().GetMessage()
		case m.GetEphemeralMessage().GetMessage() != nil:
			m = m.GetEphemeralMessage().GetMessage()
		case m.GetDocumentWithCaptionMessage().GetMessage() != nil:
			m = m.GetDocumentWithCaptionMessage().GetMessage()
		case m.GetLottieStickerMessage().GetMessage() != nil:
			m = m.GetLottieStickerMessage().GetMessage()
		case m.GetViewOnceMessage().GetMessage() != nil:
			m = m.GetViewOnceMessage().GetMessage()
		case m.GetViewOnceMessageV2().GetMessage() != nil:
			m = m.GetViewOnceMessageV2().GetMessage()
		case m.GetViewOnceMessageV2Extension().GetMessage() != nil:
			m = m.GetViewOnceMessageV2Extension().GetMessage()
		default:
			return m
		}
	}
	return m
}

func recoverChatID(ctx context.Context, evt *events.Message) string {
	id := searchPhoneNum(ctx, evt.Info.Sender)
	if id == "" {
		// LID 尚未映射到 PN：退回 JID 的 user 部分。同一个人的 LID 与 PN 可能被拆成两行，
		// 属于计划里已知的 LID 风险；先限流打 WARN 观测占比。
		id = evt.Info.Sender.User
		if n := recoverPnFallbackLogged.Add(1); n <= 20 {
			log.Warnf("recover: failed to resolve PN for %s, fallback to %s (%d so far)",
				evt.Info.Sender.String(), id, n)
		}
	}
	return id
}

func recoverChatName(ctx context.Context, evt *events.Message) string {
	// 🔴 优先查 contact store（FullName = 手机通讯录里的名字，没有才用对方的 push name），
	// 这正是 **WhatsApp 聊天列表显示的名字**；`evt.Info.PushName` 只有 push name，
	// 对「已保存/改过备注」的联系人会与 WhatsApp 显示不一致（2026-11-10 三轮测试反馈：
	// 列表报 GG、WhatsApp 报 GG啊啊啊）。单次调用是一次本地 SQLite 查询，
	// 相对后续入库/媒体上传可忽略，不要为了省这一次查询回到「只用 push name」。
	name := getNickName(ctx, evt.Info.Sender)
	if name == "" {
		name = evt.Info.PushName
	}
	if name == "" {
		name = recoverChatID(ctx, evt)
	}
	return name
}

// ---------------------------------------------------------------------------
// 任务 / 队列 / worker
// ---------------------------------------------------------------------------

type recoverJob struct {
	messageID string
	ackID     string
	chatID    string
	chatName  string
	senderJid string
	eventType string
	kind      string
	text      string
	mime      string
	fileName  string
	size      uint64
	seconds   uint32
	postedAt  int64
	eventAt   int64
	extra     string
	objectKey string
	// Unseen 独立 sink：对象键与 Recover 分开（whatsapp/unseen/ vs recover/），
	// 删任一缓存不会带走另一边的媒体。
	unseenObjectKey    string
	forRecover         bool
	forUnseen          bool
	media              whatsmeow.DownloadableMessage
	mediaSkipped       bool
	unseenMediaSkipped bool
}

func (j *recoverJob) payload() map[string]any {
	return map[string]any{
		"ackId":              j.ackID,
		"messageId":          j.messageID,
		"chatId":             j.chatID,
		"chatName":           j.chatName,
		"senderJid":          j.senderJid,
		"eventType":          j.eventType,
		"kind":               j.kind,
		"text":               j.text,
		"originalText":       "",
		"extra":              j.extra,
		"objectKey":          j.objectKey,
		"unseenObjectKey":    j.unseenObjectKey,
		"mime":               j.mime,
		"size":               j.size,
		"seconds":            j.seconds,
		"fileName":           j.fileName,
		"mediaSkipped":       j.mediaSkipped,
		"unseenMediaSkipped": j.unseenMediaSkipped,
		"recover":            j.forRecover,
		"unseen":             j.forUnseen,
		"postedAt":           j.postedAt,
		"eventAt":            j.eventAt,
	}
}

func startRecoverWorkers() {
	for i := 0; i < recoverWorkerConcurrency; i++ {
		go func() {
			for job := range recoverQueue {
				processRecoverJob(job)
			}
		}()
	}
}

func enqueueRecoverJob(job *recoverJob) {
	for {
		select {
		case recoverQueue <- job:
			return
		default:
		}
		select {
		case dropped := <-recoverQueue:
			recoverDropped.Add(1)
			log.Errorf("recover queue full, dropped oldest job %s (event %s)", dropped.messageID, dropped.eventType)
		default:
		}
	}
}

func processRecoverJob(job *recoverJob) {
	defer func() {
		if r := recover(); r != nil {
			log.Errorf("recover job %s panicked: %v", job.messageID, r)
		}
	}()

	if job.media == nil {
		publishRecover(job.payload())
		return
	}
	if !recoverWaitForDisk(job.messageID) {
		log.Errorf("recover %s: disk still below watermark after %s, metadata only", job.messageID, statusDiskPauseLimit)
		job.mediaSkipped = true
		job.unseenMediaSkipped = true
		publishRecover(job.payload())
		return
	}
	// 水位只保证「开始下载时还有 200MB+」，挡不住单条大文件把剩余空间吃掉。
	// 两个用户进程并发下载大视频时，水位可以被叠加穿透 —— 下载前再校验「不得占掉一半剩余空间」。
	if free, ok := statusFreeDiskBytes("."); !mediaFitsDisk(free, ok, job.size) {
		log.Warnf("recover %s: media %d bytes exceeds half of free disk (%d), metadata only",
			job.messageID, job.size, free)
		job.mediaSkipped = true
		job.unseenMediaSkipped = true
		publishRecover(job.payload())
		return
	}

	dlCtx, cancel := context.WithTimeout(context.Background(), recoverDownloadTimeout)
	tmpPath, err := downloadToTemp(dlCtx, job.media, job.messageID)
	cancel()
	if err != nil {
		// 媒体拿不到不影响「这是一次撤回/编辑/view-once」的事实：仍上报元数据
		log.Errorf("recover %s: download failed: %v", job.messageID, err)
		job.mediaSkipped = true
		job.unseenMediaSkipped = true
		publishRecover(job.payload())
		return
	}
	defer os.Remove(tmpPath)

	// Recover sink：媒体已落盘、只是没传上去（多为 Java 掉线）→ 暂存，重连后补传并上报。
	// 但若同一事件还要喂 Unseen，**不能**把整个事件挂起（会让 Unseen 也被拖延）：
	// 这时只把 Recover 标成 metadata-only，继续走 Unseen 上传并发布。
	if job.forRecover && job.objectKey != "" {
		if err := uploadFileToS3(presignRecoverUploadPath, job.objectKey, tmpPath, job.mime, recoverUploadTimeout); err != nil {
			if job.forUnseen {
				log.Warnf("recover %s: recover upload failed (%v), keep event for unseen only", job.messageID, err)
				job.mediaSkipped = true
				job.objectKey = ""
			} else if saveErr := savePendingRecover(job, tmpPath); saveErr != nil {
				log.Errorf("recover %s: upload failed (%v) and pending save failed: %v", job.messageID, err, saveErr)
				job.mediaSkipped = true
				publishRecover(job.payload())
				return
			} else {
				log.Warnf("recover %s: upload failed (%v), buffered to pending-upload for retry", job.messageID, err)
				return
			}
		}
	}

	// Unseen sink：独立对象键/前缀，上传失败时与 Recover 同口径走 pending-upload。
	// · 只有 Unseen：暂存并**挂起事件**，重连补传后作为首次事件发布（编辑历史/媒体完整）；
	// · Recover + Unseen：不能拖住 Recover，先发布元数据版，同时暂存 Unseen 媒体；
	//   补传回来的事件命中 Server 的「媒体补写」分支（只补 media_object_key，不重复推送）。
	if job.forUnseen && job.unseenObjectKey != "" {
		if err := uploadFileToS3(presignUnseenUploadPath, job.unseenObjectKey, tmpPath, job.mime, recoverUploadTimeout); err != nil {
			if !job.forRecover {
				if saveErr := savePendingUnseen(job, tmpPath); saveErr != nil {
					log.Errorf("recover %s: unseen upload failed (%v) and pending save failed: %v",
						job.messageID, err, saveErr)
					job.unseenMediaSkipped = true
					job.unseenObjectKey = ""
				} else {
					log.Warnf("recover %s: unseen upload failed (%v), buffered to pending-upload for retry",
						job.messageID, err)
					return
				}
			} else {
				if saveErr := savePendingUnseen(job, tmpPath); saveErr != nil {
					log.Errorf("recover %s: unseen upload failed (%v) and pending save failed: %v",
						job.messageID, err, saveErr)
				} else {
					log.Warnf("recover %s: unseen upload failed (%v), staged for retry; publish metadata now",
						job.messageID, err)
				}
				job.unseenMediaSkipped = true
				job.unseenObjectKey = ""
			}
		}
	}

	publishRecover(job.payload())
}

// mediaFitsDisk 判断单个待下载媒体是否能安全落盘：不得占用一半以上剩余空间。
//
// 文件大小未知（size=0，个别媒体协议不带 FileLength）或磁盘不可探测
// （Windows 联调 `statusFreeDiskBytes` 返回 ok=false）时放行，保持既有行为。
func mediaFitsDisk(free uint64, ok bool, size uint64) bool {
	if size == 0 || !ok {
		return true
	}
	return size <= free/2
}

func recoverWaitForDisk(messageID string) bool {
	if !statusDiskLow() {
		return true
	}
	log.Warnf("recover %s: disk below watermark, pausing download", messageID)
	pausedAt := time.Now()
	for statusDiskLow() {
		if time.Since(pausedAt) > statusDiskPauseLimit {
			return false
		}
		time.Sleep(15 * time.Second)
	}
	return true
}

// ---------------------------------------------------------------------------
// 对象键 / ackId
// ---------------------------------------------------------------------------

const (
	presignRecoverUploadPath = "/inner/presignRecoverUpload"
	presignUnseenUploadPath  = "/inner/presignUnseenUpload"
)

// recoverObjectKey 必须与 Java 侧 RecoverController 的前缀校验一致（"recover/"）。
func recoverObjectKey(messageID, mime, fileName string) string {
	owner := "unknown"
	if cli != nil && cli.Store != nil {
		owner = cli.Store.GetJID().String()
	}
	return "recover/" + sanitizeFileName(owner) + "/" + sanitizeFileName(messageID) + recoverExt(mime, fileName)
}

// unseenObjectKey 必须与 Java 侧 UnseenController 的 "whatsapp/unseen/" 前缀校验一致。
// 与 Recover 的 recover/ 前缀分开，删任一缓存不会带走另一边的媒体。
func unseenObjectKey(messageID, mime, fileName string) string {
	owner := "unknown"
	if cli != nil && cli.Store != nil {
		owner = cli.Store.GetJID().String()
	}
	return "whatsapp/unseen/" + sanitizeFileName(owner) + "/" + sanitizeFileName(messageID) + recoverExt(mime, fileName)
}

func recoverExt(mime, fileName string) string {
	if fileName != "" {
		if ext := strings.ToLower(filepath.Ext(fileName)); ext != "" {
			return ext
		}
	}
	return statusMediaExt(mime)
}

// recoverAckID 是 outbox 文件名与 Java 回执的唯一键。
// 同一 messageId 可能有 edit/revoke 多个事件，必须带 eventType + eventAt。
func recoverAckID(messageID, eventType string, eventAt int64) string {
	return messageID + "|" + eventType + "|" + strconv.FormatInt(eventAt, 10)
}

// ---------------------------------------------------------------------------
// outbox
// ---------------------------------------------------------------------------

func publishRecover(payload map[string]any) {
	ackID, _ := payload["ackId"].(string)
	if ackID != "" {
		if err := recoverOutboxWrite(ackID, payload); err != nil {
			log.Errorf("recover %s: outbox write failed: %v", ackID, err)
		}
	}
	presenceCache.Notify(MsgRecoverMessage, payload)
}

func recoverOutboxWrite(ackID string, payload map[string]any) error {
	if err := os.MkdirAll(recoverOutboxDir, 0700); err != nil {
		return err
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err := os.WriteFile(recoverOutboxPath(ackID), b, 0600); err != nil {
		return err
	}
	pruneRecoverOutbox()
	return nil
}

func recoverOutboxAck(ackID string) {
	if ackID == "" {
		return
	}
	if err := os.Remove(recoverOutboxPath(ackID)); err != nil && !os.IsNotExist(err) {
		log.Warnf("recover outbox ack %s failed: %v", ackID, err)
	}
	recoverReplayLast.mu.Lock()
	delete(recoverReplayLast.last, ackID)
	recoverReplayLast.mu.Unlock()
}

func replayRecoverOutbox() {
	if !HasJavaClient() {
		return
	}
	recoverReplayMu.Lock()
	defer recoverReplayMu.Unlock()

	entries, err := os.ReadDir(recoverOutboxDir)
	if err != nil {
		return
	}
	now := time.Now()
	sent := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		ackID := strings.TrimSuffix(e.Name(), ".json")
		recoverReplayLast.mu.Lock()
		last, seen := recoverReplayLast.last[ackID]
		recoverReplayLast.mu.Unlock()
		if seen && now.Sub(last) < recoverReplayMinGap {
			continue
		}
		b, err := os.ReadFile(filepath.Join(recoverOutboxDir, e.Name()))
		if err != nil {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(b, &payload); err != nil {
			log.Errorf("recover outbox %s bad json, dropping: %v", ackID, err)
			_ = os.Remove(filepath.Join(recoverOutboxDir, e.Name()))
			continue
		}
		presenceCache.Notify(MsgRecoverMessage, payload)
		recoverReplayLast.mu.Lock()
		recoverReplayLast.last[ackID] = now
		recoverReplayLast.mu.Unlock()
		sent++
	}
	if sent > 0 {
		log.Infof("recover outbox replayed %d pending item(s)", sent)
	}
}

func pruneRecoverOutbox() {
	entries, err := os.ReadDir(recoverOutboxDir)
	if err != nil {
		return
	}
	type item struct {
		name  string
		mtime time.Time
	}
	items := make([]item, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, item{name: e.Name(), mtime: info.ModTime()})
	}
	if len(items) <= recoverOutboxMax {
		return
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mtime.Before(items[j].mtime) })
	drop := len(items) - recoverOutboxMax
	for i := 0; i < drop; i++ {
		_ = os.Remove(filepath.Join(recoverOutboxDir, items[i].name))
	}
	recoverDropped.Add(int64(drop))
	log.Errorf("recover outbox overflow: dropped %d oldest item(s) (cap %d)", drop, recoverOutboxMax)
}

func recoverOutboxCount() int {
	entries, err := os.ReadDir(recoverOutboxDir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			n++
		}
	}
	return n
}

func recoverOutboxPath(ackID string) string {
	return filepath.Join(recoverOutboxDir, sanitizeFileName(ackID)+".json")
}

// ---------------------------------------------------------------------------
// 暂存重传（复用 pending-upload）
// ---------------------------------------------------------------------------

// savePendingUnseen 暂存 Unseen 媒体（与 Recover 同一套 pending 目录/上限/重传触发，
// 但 Source=unseen，补发时只带 unseen=true，不写 recover_message）。
func savePendingUnseen(job *recoverJob, srcPath string) error {
	return savePendingUploadWithMeta(pendingUploadMeta{
		Source:             pendingSourceUnseen,
		ObserverId:         job.chatID,
		PushName:           job.chatName,
		FileName:           job.messageID, // 复用字段：消息 ID
		FileLength:         job.size,
		Seconds:            job.seconds,
		MiniType:           job.mime,
		ObjectKey:          job.unseenObjectKey,
		PostedAt:           job.postedAt,
		UnseenAckID:        job.ackID,
		UnseenEventType:    job.eventType,
		UnseenKind:         job.kind,
		UnseenText:         job.text,
		UnseenSenderJid:    job.senderJid,
		UnseenExtra:        job.extra,
		UnseenFileName:     job.fileName,
		UnseenEventAt:      job.eventAt,
		UnseenMediaSkipped: job.unseenMediaSkipped,
	}, srcPath)
}

func savePendingRecover(job *recoverJob, srcPath string) error {
	return savePendingUploadWithMeta(pendingUploadMeta{
		Source:              pendingSourceRecover,
		ObserverId:          job.chatID, // 复用字段：Recover 里存 chatId
		PushName:            job.chatName,
		FileName:            job.messageID,
		FileLength:          job.size,
		Seconds:             job.seconds,
		MiniType:            job.mime,
		ObjectKey:           job.objectKey,
		PostedAt:            job.postedAt,
		RecoverAckID:        job.ackID,
		RecoverEventType:    job.eventType,
		RecoverKind:         job.kind,
		RecoverText:         job.text,
		RecoverFileName:     job.fileName,
		RecoverEventAt:      job.eventAt,
		RecoverMediaSkipped: job.mediaSkipped,
	}, srcPath)
}
