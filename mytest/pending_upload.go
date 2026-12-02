package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gabriel-vasile/mimetype"
)

// pendingUploadDir: view-once 媒体本地暂存目录（相对 cwd = 用户目录）。
// Java 掉线导致预签名申请/上传失败时，媒体先暂存于此，Java 重连（attach）后自动重传并通知。
var pendingUploadDir = "pending-upload"

// pendingUploadMax: 暂存上限（条）。溢出按优先级丢最旧并记 ERROR（丢弃意味着该媒体无法恢复）。
// 用 var 而非 const：单测要把它调小才能在不写上百个文件的前提下验证淘汰顺序。
var pendingUploadMax = 100

// pendingUploadMaxBytes: 暂存上限（字节，2GiB）。只看条数挡不住「100 个大视频」——100 × 100MB
// 就是一个用户的磁盘占用上到 10GB。条数与字节任一超标都触发按 mtime 丢最旧。
// 用 var 而非 const：单测需要把它调小才能在不开几 GB 临时文件的前提下验证裁剪逻辑。
var pendingUploadMaxBytes int64 = 2 << 30

// uploadFlushMu 防止 attach 触发与周期触发并发重传同一批文件（避免重复上传/重复通知）。
var uploadFlushMu sync.Mutex

// pendingSourceStatus 标记一条暂存记录来自 Status 动态（Source 为空 = view-once，兼容旧记录）。
const pendingSourceStatus = "status"

// pendingSourceRecover 标记一条暂存记录来自「消息恢复」。
const pendingSourceRecover = "recover"

// Unseen 的待补传记录（2026-12）：与 Recover 一样在媒体上传失败时先落盘，
// 重连后重传并补发 recoverMessage（unseen=true）。数据仍写入 unseen_message，
// 与 Recover 的 pending 记录只共享本地暂存目录，不共享业务数据。
const pendingSourceUnseen = "unseen"

// pendingUploadMeta 是暂存媒体的元数据（pending-upload/{base}.json；{base}.bin 为原始媒体字节）。
//
// Source 之后的字段按来源分块（Status / Recover / Unseen 专用）：view-once 生成的记录
// 没有这些字段，反序列化后为空，flushPendingUploads 据此走各自的补通知分支。
// 多套语义共存是刻意的——复用同一份暂存目录，就同时复用了条数/字节双上限、
// rename 搬移、attach 与周期两条触发路径。
type pendingUploadMeta struct {
	ObserverId string `json:"observerId"`
	PushName   string `json:"pushName"`
	FileName   string `json:"fileName"`
	FileLength uint64 `json:"fileLength"`
	Seconds    uint32 `json:"seconds"`
	MiniType   string `json:"miniType"`
	SavedAt    string `json:"savedAt"`

	// ---- Status 动态专用 ----
	Source    string `json:"source,omitempty"`
	StatusID  string `json:"statusId,omitempty"`
	MediaKind string `json:"mediaKind,omitempty"`
	Text      string `json:"text,omitempty"`
	ObjectKey string `json:"objectKey,omitempty"`
	ThumbKey  string `json:"thumbKey,omitempty"`
	PostedAt  int64  `json:"postedAt,omitempty"`

	// ---- Recover 专用 ----
	// ObserverId/PushName/FileName/FileLength/Seconds/MiniType/ObjectKey/PostedAt 复用上面的字段：
	// 它们语义一致（chatId / chatName / messageId / 大小 / 时长 / MIME / 对象键 / 原消息时刻）。
	RecoverAckID        string `json:"recoverAckId,omitempty"`
	RecoverEventType    string `json:"recoverEventType,omitempty"`
	RecoverKind         string `json:"recoverKind,omitempty"`
	RecoverText         string `json:"recoverText,omitempty"`
	RecoverFileName     string `json:"recoverFileName,omitempty"`
	RecoverEventAt      int64  `json:"recoverEventAt,omitempty"`
	RecoverMediaSkipped bool   `json:"recoverMediaSkipped,omitempty"`

	// ---- Unseen 专用（Source == "unseen"）----
	// 复用 ObserverId(chatId) / PushName(chatName) / FileName(messageId) /
	// ObjectKey(unseen 对象键) / MiniType / FileLength / Seconds / PostedAt。
	// 事件字段单独存，避免与 Recover 的 Recover* 字段混淆。
	UnseenAckID        string `json:"unseenAckId,omitempty"`
	UnseenEventType    string `json:"unseenEventType,omitempty"`
	UnseenKind         string `json:"unseenKind,omitempty"`
	UnseenText         string `json:"unseenText,omitempty"`
	UnseenSenderJid    string `json:"unseenSenderJid,omitempty"`
	UnseenExtra        string `json:"unseenExtra,omitempty"`
	UnseenFileName     string `json:"unseenFileName,omitempty"`
	UnseenEventAt      int64  `json:"unseenEventAt,omitempty"`
	UnseenMediaSkipped bool   `json:"unseenMediaSkipped,omitempty"`
}

// savePendingUpload 将上传失败（如 Java 掉线导致预签名申请失败）的 view-once 媒体暂存到本地。
func savePendingUpload(observerId, pushName, fileName, srcPath string, fileLength uint64, seconds uint32, miniType string) error {
	return savePendingUploadWithMeta(pendingUploadMeta{
		ObserverId: observerId,
		PushName:   pushName,
		FileName:   fileName,
		FileLength: fileLength,
		Seconds:    seconds,
		MiniType:   miniType,
	}, srcPath)
}

// savePendingUploadWithMeta 是暂存的完整入口（Status 动态走这里，带 Source/对象键等字段）。
// srcPath 是 downloadToTemp 落盘的临时文件，本函数负责把它「搬」进 pending-upload/
// （rename 优先，跨设备时才退化为 copy）；搬动后 srcPath 不再存在，调用方按惯例照常删除即可。
// 先落 .bin 再写 .json（.json 作为提交标记：存在即代表 .bin 已完整写入）。
func savePendingUploadWithMeta(meta pendingUploadMeta, srcPath string) error {
	dir := pendingUploadDir
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	base := sanitizeFileName(meta.FileName)
	if base == "" {
		base = fmt.Sprintf("%d", time.Now().UnixNano())
	}
	meta.SavedAt = time.Now().UTC().Format(presenceTimeLayout)
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	// 先媒体后元数据：.json 作为提交标记，保证重传时读到的媒体是完整的
	binPath := filepath.Join(dir, base+".bin")
	if err := moveFile(srcPath, binPath); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, base+".json"), metaJSON, 0600); err != nil {
		return err
	}
	prunePendingUploads()
	return nil
}

// moveFile 优先 rename（同设备下 O(1) 且不占内存），跨设备（EXDEV）时退化为流式拷贝 + 删除源文件。
func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	} else if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return os.Remove(src)
}

// sanitizeFileName 将消息 ID 等名称清理为安全的文件名（防路径穿越/非法字符）。
func sanitizeFileName(name string) string {
	// Windows 不允许文件名含 | * ? " < >；Recover 的 ackId 是 `messageId|eventType|eventAt`，
	// 只替换 / \ : 会让 `recover-outbox/<ackId>.json` 在本地 Windows 联调时写入失败
	// （2026-11-05 实测：outbox write failed / ack failed）。
	// ⚠️ **只在 Windows 上替换**：Linux 生产已有以 `|` 命名的 outbox 文件，若这里一并替换，
	// 部署后 ack 会找不到旧文件、导致旧条目被无限重放。
	replacer := []string{"/", "_", "\\", "_", ":", "_"}
	if runtime.GOOS == "windows" {
		replacer = append(replacer,
			"|", "_", "*", "_", "?", "_", "\"", "_", "<", "_", ">", "_")
	}
	s := strings.NewReplacer(replacer...).Replace(name)
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return '_'
		}
		return r
	}, s)
	return s
}

// 暂存淘汰优先级：**数值小的先被淘汰**。
//
// 超限时不能只按 mtime：Recover 是全量单聊、媒体量远大于 ViewOnce/Status，
// 只按时间淘汰会让它把正在等补传的 ViewOnce 挤出目录 —— 那是永久丢失。
const (
	pendingPriRecoverBuffer    = 0 // Recover 普通缓冲消息的媒体（列表不可见，价值最低）
	pendingPriRecoverPermanent = 1 // Recover 的撤回/编辑/view-once 媒体
	pendingPriUnseen           = 2 // Unseen 的付费联系人媒体
	pendingPriStatus           = 3 // Status 动态
	pendingPriViewOnce         = 4 // 最后才牺牲
)

// pendingPriority 读取暂存元数据判定淘汰优先级。
// 元数据读不出来（损坏/半写入）按最低优先级处理 —— 它本来就无法重传。
func pendingPriority(jsonPath string) int {
	b, err := os.ReadFile(jsonPath)
	if err != nil {
		return pendingPriRecoverBuffer
	}
	var meta pendingUploadMeta
	if err := json.Unmarshal(b, &meta); err != nil {
		return pendingPriRecoverBuffer
	}
	switch meta.Source {
	case pendingSourceRecover:
		if meta.RecoverEventType == "" || meta.RecoverEventType == "normal" {
			return pendingPriRecoverBuffer
		}
		return pendingPriRecoverPermanent
	case pendingSourceUnseen:
		return pendingPriUnseen
	case pendingSourceStatus:
		return pendingPriStatus
	case "":
		return pendingPriViewOnce // 兼容旧记录：Source 为空 = view-once
	default:
		// 未知来源按中等优先级：既不与 ViewOnce 争最后一名，也不至于最先被丢
		return pendingPriStatus
	}
}

// prunePendingUploads 超过上限（条数或总字节）时裁剪。
//
// 淘汰顺序：先牺牲价值最低的媒体，同级内再按 mtime 丢最旧 ——
//
//	recover 缓冲消息 < recover 永久事件 < unseen < status < view-once
//
// 两条上限都要满足才停止淘汰。被丢弃的媒体无法恢复，故记 ERROR（含各档淘汰数）。
func prunePendingUploads() {
	type entry struct {
		p   pendingPair
		pri int
	}
	pairs := listPendingPairs()
	entries := make([]entry, 0, len(pairs))
	total := int64(0)
	for _, p := range pairs {
		total += p.size
		entries = append(entries, entry{p: p, pri: pendingPriority(p.json)})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].pri != entries[j].pri {
			return entries[i].pri < entries[j].pri
		}
		return entries[i].p.mtime.Before(entries[j].p.mtime)
	})

	kept := len(entries)
	bytes := total
	pruned, prunedBytes := 0, int64(0)
	prunedByPri := [5]int{}
	for _, e := range entries {
		if kept <= pendingUploadMax && bytes <= pendingUploadMaxBytes {
			break
		}
		_ = os.Remove(e.p.json)
		_ = os.Remove(e.p.bin)
		kept--
		bytes -= e.p.size
		pruned++
		prunedBytes += e.p.size
		if e.pri >= 0 && e.pri < len(prunedByPri) {
			prunedByPri[e.pri]++
		}
	}
	if pruned > 0 {
		log.Errorf("pending-upload pruned %d item(s) (%d bytes) by priority (recover-buffer=%d, recover-permanent=%d, unseen=%d, status=%d, view-once=%d); now %d items / %d bytes (caps: %d items, %d bytes)",
			pruned, prunedBytes, prunedByPri[0], prunedByPri[1], prunedByPri[2], prunedByPri[3], prunedByPri[4],
			kept, bytes, pendingUploadMax, pendingUploadMaxBytes)
	}
}

// flushPendingUploads 重传所有暂存的媒体：上传成功 → 通知 Java → 删除本地；
// 失败保留，待下次（attach 或周期）重试。调用方需保证 Java 客户端在线（预签名依赖 Server）。
//
// 处理四类记录：view-once（Source 为空）、Status（Source == "status"）、
// Recover（Source == "recover"）与 Unseen（Source == "unseen"）。
// 差别只在「对象键怎么算」和「补哪条 proto 通知」，上传/裁剪/触发路径完全共用。
func flushPendingUploads() {
	uploadFlushMu.Lock()
	defer uploadFlushMu.Unlock()

	cleanMediaTmp()

	for _, p := range listPendingPairs() {
		metaJSON, err := os.ReadFile(p.json)
		if err != nil {
			continue
		}
		var meta pendingUploadMeta
		if err := json.Unmarshal(metaJSON, &meta); err != nil {
			log.Warnf("pending-upload %s bad json, deleting: %v", p.base, err)
			_ = os.Remove(p.json)
			_ = os.Remove(p.bin)
			continue
		}
		if meta.Source == pendingSourceStatus {
			flushPendingStatus(meta, p)
			continue
		}
		if meta.Source == pendingSourceRecover {
			flushPendingRecover(meta, p)
			continue
		}
		if meta.Source == pendingSourceUnseen {
			flushPendingUnseen(meta, p)
			continue
		}
		// 流式上传：不再把整份媒体读进堆（100MB 视频 = 一次性 100MB+ 峰值分配）
		mType, err := mimetype.DetectFile(p.bin)
		if err != nil {
			continue // 媒体缺失（异常），保留待下次重试
		}
		miniType := mType.String()
		objectKey := viewOnceObjectKey(meta.FileName, mType.Extension())
		if err := uploadFileToS3(presignViewOnceUploadPath, objectKey, p.bin, miniType, viewOnceUploadTimeout); err != nil {
			log.Warnf("pending-upload %s retry upload failed (%v), keep for next retry", p.base, err)
			continue
		}
		// 上传成功：先通知 Java（Notify 在连接又断开时自动缓冲）再删本地，避免丢通知
		presenceCache.Notify(MsgViewOnceFile, map[string]any{
			"observerId": meta.ObserverId,
			"pushName":   meta.PushName,
			// msgId: FileName 存的就是原消息 ID；重传时同样要带上，否则 Java 只能从 objectKey 兜底解析。
			"msgId":      meta.FileName,
			"miniType":   miniType,
			"fileLength": meta.FileLength,
			"seconds":    meta.Seconds,
			"objectKey":  objectKey,
		})
		_ = os.Remove(p.json)
		_ = os.Remove(p.bin)
		log.Infof("pending-upload %s replayed to Java (objectKey %s)", p.base, objectKey)
	}
}

// flushPendingStatus 重传一条暂存的 Status 动态。
//
// 对象键直接取记录里存下的 ObjectKey（首次上传失败前已算好），**不重新推导**——
// 重传与首次上传必须落在同一个键上，否则 S3 会多出一个孤儿、而 DB 里记的是另一个键。
func flushPendingStatus(meta pendingUploadMeta, p pendingPair) {
	if meta.ObjectKey == "" {
		// 没有对象键就无从上传（重试多少次都一样），删掉并记 ERROR 便于追查来源
		log.Errorf("status pending %s has empty objectKey, dropping", p.base)
		_ = os.Remove(p.json)
		_ = os.Remove(p.bin)
		return
	}
	if err := uploadFileToS3(presignStatusUploadPath, meta.ObjectKey, p.bin, meta.MiniType, statusUploadTimeout); err != nil {
		log.Warnf("status pending %s retry upload failed (%v), keep for next retry", p.base, err)
		return
	}
	// 与首次上传走同一条上报路径（outbox 落盘 + Notify），保证重传同样具备跨重启可重放性
	publishStatus(statusPayloadFromPending(meta, meta.ObjectKey))
	_ = os.Remove(p.json)
	_ = os.Remove(p.bin)
	log.Infof("status pending %s replayed to Java (objectKey %s)", p.base, meta.ObjectKey)
}

// flushPendingRecover 重传一条暂存的 Recover 媒体。
// 对象键直接取记录里存下的 ObjectKey（首次上传失败前已算好），保证重传与首次落在同一个键。
func flushPendingRecover(meta pendingUploadMeta, p pendingPair) {
	if meta.ObjectKey == "" {
		log.Errorf("recover pending %s has empty objectKey, dropping", p.base)
		_ = os.Remove(p.json)
		_ = os.Remove(p.bin)
		return
	}
	if err := uploadFileToS3(presignRecoverUploadPath, meta.ObjectKey, p.bin, meta.MiniType, recoverUploadTimeout); err != nil {
		log.Warnf("recover pending %s retry upload failed (%v), keep for next retry", p.base, err)
		return
	}
	publishRecover(recoverPayloadFromPending(meta, meta.ObjectKey))
	_ = os.Remove(p.json)
	_ = os.Remove(p.bin)
	log.Infof("recover pending %s replayed to Java (objectKey %s)", p.base, meta.ObjectKey)
}

// flushPendingUnseen 重传一条暂存的 Unseen 媒体。
// 与 Recover 同思路：对象键取记录里存下的 ObjectKey（首次上传失败前已算好），
// 重传成功后补发 recoverMessage（recover=false / unseen=true），由 Server 写 unseen_message。
func flushPendingUnseen(meta pendingUploadMeta, p pendingPair) {
	if meta.ObjectKey == "" {
		log.Errorf("unseen pending %s has empty objectKey, dropping", p.base)
		_ = os.Remove(p.json)
		_ = os.Remove(p.bin)
		return
	}
	if err := uploadFileToS3(presignUnseenUploadPath, meta.ObjectKey, p.bin, meta.MiniType, recoverUploadTimeout); err != nil {
		log.Warnf("unseen pending %s retry upload failed (%v), keep for next retry", p.base, err)
		return
	}
	publishRecover(unseenPayloadFromPending(meta, meta.ObjectKey))
	_ = os.Remove(p.json)
	_ = os.Remove(p.bin)
	log.Infof("unseen pending %s replayed to Java (objectKey %s)", p.base, meta.ObjectKey)
}

// unseenPayloadFromPending 用暂存元数据重建 Unseen 事件载荷（重传成功后调用）。
// 与 recoverPayloadFromPending 字段相同，但 recover=false / unseen=true，且对象键写在
// unseenObjectKey（Server 按该字段写 unseen_message）。
func unseenPayloadFromPending(meta pendingUploadMeta, objectKey string) map[string]any {
	ackID := meta.UnseenAckID
	if ackID == "" {
		ackID = recoverAckID(meta.FileName, meta.UnseenEventType, meta.UnseenEventAt)
	}
	return map[string]any{
		"ackId":              ackID,
		"messageId":          meta.FileName,
		"chatId":             meta.ObserverId,
		"chatName":           meta.PushName,
		"senderJid":          meta.UnseenSenderJid,
		"eventType":          meta.UnseenEventType,
		"kind":               meta.UnseenKind,
		"text":               meta.UnseenText,
		"originalText":       "",
		"extra":              meta.UnseenExtra,
		"objectKey":          "",
		"unseenObjectKey":    objectKey,
		"mime":               meta.MiniType,
		"size":               meta.FileLength,
		"seconds":            meta.Seconds,
		"fileName":           meta.UnseenFileName,
		"mediaSkipped":       false,
		"unseenMediaSkipped": false,
		"recover":            false,
		"unseen":             true,
		"postedAt":           meta.PostedAt,
		"eventAt":            meta.UnseenEventAt,
	}
}

// recoverPayloadFromPending 用暂存元数据重建 recoverMessage 载荷（重传成功后调用）。
func recoverPayloadFromPending(meta pendingUploadMeta, objectKey string) map[string]any {
	ackID := meta.RecoverAckID
	if ackID == "" {
		ackID = recoverAckID(meta.FileName, meta.RecoverEventType, meta.RecoverEventAt)
	}
	return map[string]any{
		"ackId":              ackID,
		"messageId":          meta.FileName,
		"chatId":             meta.ObserverId,
		"chatName":           meta.PushName,
		"senderJid":          "",
		"eventType":          meta.RecoverEventType,
		"kind":               meta.RecoverKind,
		"text":               meta.RecoverText,
		"originalText":       "",
		"extra":              "",
		"objectKey":          objectKey,
		"unseenObjectKey":    "",
		"mime":               meta.MiniType,
		"size":               meta.FileLength,
		"seconds":            meta.Seconds,
		"fileName":           meta.RecoverFileName,
		"mediaSkipped":       meta.RecoverMediaSkipped,
		"unseenMediaSkipped": false,
		"recover":            true,
		"unseen":             false,
		"postedAt":           meta.PostedAt,
		"eventAt":            meta.RecoverEventAt,
	}
}

// mediaTmpStaleAfter: media-tmp 下超过该年龄的文件视为「进程崩在下载中途」的遗留物，直接清掉。
// 正常路径由 uploadAndNotify 的 defer 负责删除，这里的清理对象只有异常退出留下的孤儿。
const mediaTmpStaleAfter = time.Hour

// cleanMediaTmp 清理 media-tmp 下的陈旧遗留文件（目录不存在时直接返回）。
func cleanMediaTmp() {
	entries, err := os.ReadDir(mediaTmpDir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-mediaTmpStaleAfter)
	removed := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(mediaTmpDir, e.Name())); err == nil {
			removed++
		}
	}
	if removed > 0 {
		log.Infof("media-tmp cleaned %d stale file(s)", removed)
	}
}

// viewOnceObjectKey 构造 view-once 媒体在 S3 的 objectKey。
// cli 为 nil（如单元测试）时降级为 "unknown"，不影响生产路径。
func viewOnceObjectKey(fileName, ext string) string {
	jid := "unknown"
	if cli != nil && cli.Store != nil {
		jid = cli.Store.GetJID().String()
	}
	return "whatsapp/view-once/" + jid + "/" + fileName + ext
}

// listPendingPairs 列出暂存目录下的待重传项（以 .json 为准，含 .bin 路径、mtime 与字节数）。
func listPendingPairs() []pendingPair {
	var pairs []pendingPair
	entries, err := os.ReadDir(pendingUploadDir)
	if err != nil {
		return pairs // 目录不存在 = 无待重传
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		base := strings.TrimSuffix(e.Name(), ".json")
		binPath := filepath.Join(pendingUploadDir, base+".bin")
		var size int64
		if binInfo, err := os.Stat(binPath); err == nil {
			size = binInfo.Size()
		}
		pairs = append(pairs, pendingPair{
			json:  filepath.Join(pendingUploadDir, e.Name()),
			bin:   binPath,
			base:  base,
			mtime: info.ModTime(),
			size:  size,
		})
	}
	return pairs
}

type pendingPair struct {
	json  string
	bin   string
	base  string
	mtime time.Time
	size  int64
}
