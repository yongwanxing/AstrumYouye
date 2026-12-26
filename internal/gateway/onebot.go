package gateway

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// OneBotEvent 是 NapCat 推送的 OneBot v11 消息/通知事件精简强类型表示。
type OneBotEvent struct {
	PostType    string          `json:"post_type"`
	MessageType string          `json:"message_type"` // "group" | "private"
	NoticeType  string          `json:"notice_type"`  // "notify" 等
	SubType     string          `json:"sub_type"`     // "poke" 等
	GroupID     int64           `json:"group_id"`
	UserID      int64           `json:"user_id"`
	SenderID    int64           `json:"sender_id"` // 部分 NapCat 私聊 poke 兼容字段
	TargetID    int64           `json:"target_id"` // 戳一戳被戳者 QQ
	SelfID      int64           `json:"self_id"`
	MessageID   int64           `json:"message_id"`
	RawMessage  string          `json:"raw_message"`
	Message     json.RawMessage `json:"message"`
	Sender      struct {
		Nickname string `json:"nickname"`
		Card     string `json:"card"`
	} `json:"sender"`
	Echo    string          `json:"echo"`
	Status  string          `json:"status"`
	Retcode int             `json:"retcode"`
	Wording string          `json:"wording"`
	RawData json.RawMessage `json:"data"`
	Data    map[string]any  `json:"-"`
}

// IsSuccess 判断 OneBot / NapCat 动作回执是否明确成功（status 为 ok 或兼容空串，且 retcode==0）。
func (e OneBotEvent) IsSuccess() bool {
	return (e.Status == "" || e.Status == "ok") && e.Retcode == 0
}

// ErrorDetail 提取 OneBot / NapCat 动作失败响应里的可读错误说明（wording / string message / retcode）。
func (e OneBotEvent) ErrorDetail() string {
	var parts []string
	if w := strings.TrimSpace(e.Wording); w != "" {
		parts = append(parts, w)
	}
	if len(e.Message) > 0 {
		var msgStr string
		if err := json.Unmarshal(e.Message, &msgStr); err == nil {
			msgStr = strings.TrimSpace(msgStr)
			if msgStr != "" && (len(parts) == 0 || parts[0] != msgStr) {
				parts = append(parts, msgStr)
			}
		}
	}
	if len(parts) > 0 {
		return fmt.Sprintf("retcode=%d: %s", e.Retcode, strings.Join(parts, " | "))
	}
	return fmt.Sprintf("status=%s retcode=%d", e.Status, e.Retcode)
}

// parseOneBotFrame 解析 OneBot 帧：无论 data 是对象、数组还是 null 都能安全解码。
func parseOneBotFrame(raw []byte) (OneBotEvent, error) {
	var ev OneBotEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return ev, err
	}
	if len(ev.RawData) > 0 && ev.RawData[0] == '{' {
		var m map[string]any
		if json.Unmarshal(ev.RawData, &m) == nil {
			ev.Data = m
		}
	}
	return ev, nil
}

// IsPoke 判断是否为 OneBot v11 戳一戳通知（post_type=notice, notice_type=notify, sub_type=poke）。
func (e *OneBotEvent) IsPoke() bool {
	return e.PostType == "notice" && e.NoticeType == "notify" && e.SubType == "poke"
}

// EffectiveUserID 返回事件触发者 QQ（兼容部分私聊 poke 仅填 sender_id 的情况）。
func (e *OneBotEvent) EffectiveUserID() int64 {
	if e.UserID > 0 {
		return e.UserID
	}
	return e.SenderID
}

func (e *OneBotEvent) DisplayName() string {
	if s := strings.TrimSpace(e.Sender.Card); s != "" {
		return s
	}
	if s := strings.TrimSpace(e.Sender.Nickname); s != "" {
		return s
	}
	return "路人"
}

var replyCQPattern = regexp.MustCompile(`\[CQ:reply,[^\]]*id=(-?\d+)[^\]]*\]`)

// ReplyMessageIDs 提取事件中引用的消息 ID 列表（兼容 OneBot JSON 消息段与 CQ 码，已去重）。
func (e *OneBotEvent) ReplyMessageIDs() []int64 {
	if e == nil {
		return nil
	}
	seen := map[int64]bool{}
	var out []int64
	addID := func(raw string) {
		if id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil && id != 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if len(e.Message) > 0 {
		var segs []struct {
			Type string         `json:"type"`
			Data map[string]any `json:"data"`
		}
		if json.Unmarshal(e.Message, &segs) == nil {
			for _, seg := range segs {
				if seg.Type == "reply" && seg.Data != nil {
					if v, ok := seg.Data["id"]; ok && v != nil {
						switch n := v.(type) {
						case float64:
							addID(strconv.FormatInt(int64(n), 10))
						case int64:
							addID(strconv.FormatInt(n, 10))
						case json.Number:
							addID(n.String())
						default:
							addID(fmt.Sprint(v))
						}
					}
				}
			}
		}
	}
	for _, m := range replyCQPattern.FindAllStringSubmatch(e.RawMessage, -1) {
		if len(m) >= 2 {
			addID(m[1])
		}
	}
	return out
}

func (e *OneBotEvent) MentionsQQ(selfQQ int64) bool {
	if selfQQ <= 0 {
		return false
	}
	needle := fmt.Sprintf("[CQ:at,qq=%d]", selfQQ)
	if strings.Contains(e.RawMessage, needle) {
		return true
	}
	var segs []struct {
		Type string            `json:"type"`
		Data map[string]string `json:"data"`
	}
	if json.Unmarshal(e.Message, &segs) == nil {
		target := strconv.FormatInt(selfQQ, 10)
		for _, seg := range segs {
			if seg.Type == "at" && seg.Data["qq"] == target {
				return true
			}
		}
	}
	return false
}

// OneBotGateway 管理与 NapCat 的长连接、自动重连、无阻塞发文本与带回执媒体发送。
type OneBotGateway struct {
	WSURL           string
	WSToken         string
	OnEvent         func(OneBotEvent)
	AllowSend       func(chatID, mode string) bool
	StickerResolver func(chatID, rawTag, fullText string) string

	connMu  sync.Mutex
	conn    *websocket.Conn
	writeMu sync.Mutex

	pendMu  sync.Mutex
	pending map[string]chan OneBotEvent
	echoSeq atomic.Uint64

	sentMu    sync.Mutex
	sentMsgs  map[string][]SentMessage
	sentTrack map[string]sentTrackMeta

	memberMu    sync.Mutex
	memberCache map[int64]memberCacheEntry
}

// SentMessage 记录幽夜自己发出的消息元信息（严格按 chatID 隔离），用于主动或应要求撤回自己刚发的消息。
type SentMessage struct {
	MessageID int64
	ChatID    string
	Mode      string
	Kind      string // "text" | "image" | "sticker" | "file" | "at" | "forward"
	Preview   string
	SentAt    time.Time
	Recalled  bool
}

type sentTrackMeta struct {
	chatID    string
	mode      string
	kind      string
	preview   string
	createdAt time.Time
}

// GroupMember 表示群成员精简信息（供按昵称/群名片/外号解析 QQ 号）。
type GroupMember struct {
	UserID   int64
	Nickname string
	Card     string
	Role     string
}

type memberCacheEntry struct {
	fetchedAt time.Time
	members   []GroupMember
}

func NewOneBotGateway(wsURL, token string, onEvent func(OneBotEvent)) *OneBotGateway {
	return &OneBotGateway{
		WSURL:       wsURL,
		WSToken:     token,
		OnEvent:     onEvent,
		pending:     map[string]chan OneBotEvent{},
		sentMsgs:    map[string][]SentMessage{},
		sentTrack:   map[string]sentTrackMeta{},
		memberCache: map[int64]memberCacheEntry{},
	}
}

func (g *OneBotGateway) connect(ctx context.Context) (*websocket.Conn, error) {
	header := http.Header{}
	if strings.TrimSpace(g.WSToken) != "" {
		header.Set("Authorization", "Bearer "+strings.TrimSpace(g.WSToken))
	}
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	conn, _, err := dialer.DialContext(ctx, g.WSURL, header)
	if err != nil {
		return nil, err
	}
	g.connMu.Lock()
	g.conn = conn
	g.connMu.Unlock()
	return conn, nil
}

// Run 阻塞运行监听循环，断线自动退避重连。
func (g *OneBotGateway) Run(ctx context.Context) error {
	backoff := 1 * time.Second
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		conn, err := g.connect(ctx)
		if err != nil {
			log.Printf("[OneBot] 连接 %s 失败: %v（%s 后重试）", g.WSURL, err, backoff)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			if backoff < 15*time.Second {
				backoff *= 2
			}
			continue
		}
		log.Printf("[OneBot] 已连接到 NapCat: %s", g.WSURL)
		backoff = 1 * time.Second

		readDone := make(chan struct{})
		go func(c *websocket.Conn) {
			select {
			case <-ctx.Done():
				_ = c.Close()
			case <-readDone:
			}
		}(conn)

		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				close(readDone)
				if ctx.Err() != nil {
					log.Printf("[OneBot] 收到退出信号，已安全断开 NapCat")
				} else {
					log.Printf("[OneBot] 读取断线: %v", err)
				}
				_ = conn.Close()
				g.connMu.Lock()
				if g.conn == conn {
					g.conn = nil
				}
				g.connMu.Unlock()
				g.failAllPending()
				break
			}
			ev, err := parseOneBotFrame(raw)
			if err != nil {
				continue
			}
			if ev.Echo != "" {
				g.pendMu.Lock()
				ch, ok := g.pending[ev.Echo]
				delete(g.pending, ev.Echo)
				g.pendMu.Unlock()
				if ok {
					select {
					case ch <- ev:
					default:
					}
					continue
				}
				g.handleAsyncSentEcho(ev)
				continue
			}
			if (ev.PostType == "message" || ev.IsPoke()) && g.OnEvent != nil {
				go func(event OneBotEvent) {
					defer func() {
						if r := recover(); r != nil {
							log.Printf("[OneBot] 事件处理 panic 已捕获: %v", r)
						}
					}()
					g.OnEvent(event)
				}(ev)
			}
		}
	}
}

func (g *OneBotGateway) failAllPending() {
	g.pendMu.Lock()
	for echo, ch := range g.pending {
		delete(g.pending, echo)
		close(ch)
	}
	g.pendMu.Unlock()

	g.sentMu.Lock()
	g.sentTrack = map[string]sentTrackMeta{}
	g.sentMu.Unlock()
}

func extractOneBotMessageID(data map[string]any) int64 {
	if data == nil {
		return 0
	}
	raw, ok := data["message_id"]
	if !ok || raw == nil {
		return 0
	}
	switch v := raw.(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case json.Number:
		id, _ := v.Int64()
		return id
	case string:
		id, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return id
	default:
		id, _ := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(v)), 10, 64)
		return id
	}
}

func truncateSentPreview(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	rs := []rune(s)
	if len(rs) > maxRunes {
		return string(rs[:maxRunes]) + "…"
	}
	return s
}

func (g *OneBotGateway) registerAsyncSentTrack(echo, chatID, mode, kind, preview string) {
	now := time.Now()
	g.sentMu.Lock()
	if g.sentTrack == nil {
		g.sentTrack = map[string]sentTrackMeta{}
	}
	// 轻量清理超过 60 秒未回执的陈旧条目，防止内存堆积
	if len(g.sentTrack) > 64 {
		cutoff := now.Add(-60 * time.Second)
		for k, v := range g.sentTrack {
			if v.createdAt.Before(cutoff) {
				delete(g.sentTrack, k)
			}
		}
	}
	g.sentTrack[echo] = sentTrackMeta{
		chatID:    chatID,
		mode:      mode,
		kind:      kind,
		preview:   truncateSentPreview(preview, 40),
		createdAt: now,
	}
	g.sentMu.Unlock()
}

func (g *OneBotGateway) handleAsyncSentEcho(ev OneBotEvent) {
	g.sentMu.Lock()
	meta, ok := g.sentTrack[ev.Echo]
	if ok {
		delete(g.sentTrack, ev.Echo)
	}
	g.sentMu.Unlock()
	if !ok {
		return
	}
	if !ev.IsSuccess() {
		log.Printf("[OneBot] 异步发送失败 [%s] mode=%s kind=%s (%s) preview=%q",
			meta.chatID, meta.mode, meta.kind, ev.ErrorDetail(), meta.preview)
		return
	}
	if msgID := extractOneBotMessageID(ev.Data); msgID != 0 {
		g.RecordSentMessage(meta.chatID, meta.mode, msgID, meta.kind, meta.preview)
	}
}

// RecordSentMessage 记录幽夜在指定会话中刚发出的一条消息 ID（每会话保留最近 30 条，按 chatID 严格隔离）。
func (g *OneBotGateway) RecordSentMessage(chatID, mode string, messageID int64, kind, preview string) {
	if g == nil || chatID == "" || messageID == 0 {
		return
	}
	g.sentMu.Lock()
	defer g.sentMu.Unlock()
	if g.sentMsgs == nil {
		g.sentMsgs = map[string][]SentMessage{}
	}
	list := g.sentMsgs[chatID]
	list = append(list, SentMessage{
		MessageID: messageID,
		ChatID:    chatID,
		Mode:      mode,
		Kind:      kind,
		Preview:   truncateSentPreview(preview, 40),
		SentAt:    time.Now(),
	})
	if len(list) > 30 {
		list = list[len(list)-30:]
	}
	g.sentMsgs[chatID] = list
}

// HasSentMessage 零延迟内存检索指定 messageID 是否为幽夜自己在本会话发出的近期消息。
func (g *OneBotGateway) HasSentMessage(chatID string, messageID int64) bool {
	if g == nil || chatID == "" || messageID == 0 {
		return false
	}
	g.sentMu.Lock()
	defer g.sentMu.Unlock()
	for _, item := range g.sentMsgs[chatID] {
		if item.MessageID == messageID {
			return true
		}
	}
	return false
}

func extractMsgSenderUserID(data map[string]any) int64 {
	if data == nil {
		return 0
	}
	parseUID := func(v any) int64 {
		if v == nil {
			return 0
		}
		switch n := v.(type) {
		case float64:
			return int64(n)
		case int64:
			return n
		case int:
			return int64(n)
		case json.Number:
			id, _ := n.Int64()
			return id
		case string:
			id, _ := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
			return id
		default:
			id, _ := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(v)), 10, 64)
			return id
		}
	}
	if sender, ok := data["sender"].(map[string]any); ok && sender != nil {
		if uid := parseUID(sender["user_id"]); uid > 0 {
			return uid
		}
	}
	return parseUID(data["user_id"])
}

// IsReplyToSelf 判断群消息引用的消息 ID 是否属于幽夜本人发出：
// 优先 0ms 查本会话近期发送缓存，未命中再以 1.5s 短超时走 get_msg 兜底（兼容重启前或较早消息）。
func (g *OneBotGateway) IsReplyToSelf(ctx context.Context, chatID string, selfQQ int64, replyIDs []int64) bool {
	if g == nil || len(replyIDs) == 0 {
		return false
	}
	for _, rid := range replyIDs {
		if g.HasSentMessage(chatID, rid) {
			return true
		}
	}
	if selfQQ <= 0 {
		return false
	}
	limit := len(replyIDs)
	if limit > 2 {
		limit = 2
	}
	for _, rid := range replyIDs[:limit] {
		qCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		data, err := g.GetMsg(qCtx, rid)
		cancel()
		if err != nil || data == nil {
			continue
		}
		if extractMsgSenderUserID(data) == selfQQ {
			return true
		}
	}
	return false
}

// ListSentMessages 按从新到旧返回本会话中幽夜自己发出的未撤回消息列表。
func (g *OneBotGateway) ListSentMessages(chatID string, limit int) []SentMessage {
	if g == nil || chatID == "" {
		return nil
	}
	if limit <= 0 {
		limit = 10
	}
	g.sentMu.Lock()
	defer g.sentMu.Unlock()
	list := g.sentMsgs[chatID]
	var out []SentMessage
	for i := len(list) - 1; i >= 0 && len(out) < limit; i-- {
		if !list[i].Recalled {
			out = append(out, list[i])
		}
	}
	return out
}

// RecallOwnMessage 撤回本会话中幽夜自己发出的某条消息（严格校验防火墙 + 归属本会话自己所发，绝不能撤回他人或跨群消息）。
func (g *OneBotGateway) RecallOwnMessage(ctx context.Context, chatID, mode string, messageID int64) (SentMessage, error) {
	if g.AllowSend != nil && !g.AllowSend(chatID, mode) {
		log.Printf("[OneBot][FIREWALL] 拦截未授权撤回 chat=%s mode=%s msg_id=%d", chatID, mode, messageID)
		return SentMessage{}, fmt.Errorf("recall blocked by target firewall: chat=%s mode=%s", chatID, mode)
	}
	g.sentMu.Lock()
	list := g.sentMsgs[chatID]
	foundIdx := -1
	var target SentMessage
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].MessageID == messageID {
			foundIdx = i
			target = list[i]
			break
		}
	}
	g.sentMu.Unlock()

	if foundIdx < 0 {
		return SentMessage{}, fmt.Errorf("未找到本会话中幽夜自己发出的消息 id=%d（只能撤回自己刚发的消息）", messageID)
	}
	if target.Recalled {
		return target, fmt.Errorf("消息 id=%d 之前已经撤回过了", messageID)
	}

	resp, err := g.Call(ctx, "delete_msg", map[string]any{"message_id": messageID}, 10*time.Second)
	if err != nil {
		return target, err
	}
	if resp.Status != "ok" && resp.Retcode != 0 {
		return target, fmt.Errorf("delete_msg failed: status=%s retcode=%d", resp.Status, resp.Retcode)
	}

	g.sentMu.Lock()
	if cur := g.sentMsgs[chatID]; len(cur) > 0 {
		for i := len(cur) - 1; i >= 0; i-- {
			if cur[i].MessageID == messageID {
				cur[i].Recalled = true
				target = cur[i]
				break
			}
		}
	}
	g.sentMu.Unlock()
	log.Printf("[OneBot] 已撤回自己发出的消息: chat=%s msg_id=%d preview=%q", chatID, messageID, target.Preview)
	return target, nil
}

func (g *OneBotGateway) IsConnected() bool {
	g.connMu.Lock()
	defer g.connMu.Unlock()
	return g.conn != nil
}

func (g *OneBotGateway) writeJSON(v any) error {
	return g.writeJSONWithCtx(context.Background(), v)
}

func (g *OneBotGateway) writeJSONWithCtx(ctx context.Context, v any) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	g.connMu.Lock()
	conn := g.conn
	g.connMu.Unlock()
	if conn == nil {
		return fmt.Errorf("onebot websocket not connected")
	}
	g.writeMu.Lock()
	defer g.writeMu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return conn.WriteJSON(v)
}

var cqAtDigitsRe = regexp.MustCompile(`\[CQ:at,qq=(\d+)\]`)

// parseGroupMessageSegments 将含 [CQ:at,qq=纯数字] 的文本安全转为 OneBot v11 数组消息段；
// 若不含有效数字 @ 则返回 nil（保持纯字符串发送），并绝不将 qq=all 解析为艾特全体成员。
func parseGroupMessageSegments(text string) []map[string]any {
	locs := cqAtDigitsRe.FindAllStringSubmatchIndex(text, -1)
	if len(locs) == 0 {
		return nil
	}
	var segs []map[string]any
	prev := 0
	for _, loc := range locs {
		if loc[0] > prev {
			if chunk := text[prev:loc[0]]; chunk != "" {
				segs = append(segs, map[string]any{
					"type": "text",
					"data": map[string]any{"text": chunk},
				})
			}
		}
		qq := text[loc[2]:loc[3]]
		segs = append(segs, map[string]any{
			"type": "at",
			"data": map[string]any{"qq": qq},
		})
		prev = loc[1]
	}
	if prev < len(text) {
		if tail := text[prev:]; tail != "" {
			segs = append(segs, map[string]any{
				"type": "text",
				"data": map[string]any{"text": tail},
			})
		}
	}
	return segs
}

// SendText 流式回复专用：发完即返回，零额外等待（经出站防火墙校验，同时异步捕获回执 message_id 供撤回使用）。
func (g *OneBotGateway) SendText(ctx context.Context, chatID, mode, text string) error {
	if g.AllowSend != nil && !g.AllowSend(chatID, mode) {
		log.Printf("[OneBot][FIREWALL] 拦截未授权文本发信 chat=%s mode=%s", chatID, mode)
		return fmt.Errorf("outbound blocked by target firewall: chat=%s mode=%s", chatID, mode)
	}
	id, err := strconv.ParseInt(chatID, 10, 64)
	if err != nil {
		return err
	}
	isPrivate := mode == "private" || mode == "master_private"
	action := "send_group_msg"
	var msgPayload any
	if !isPrivate {
		if segs := parseGroupMessageSegments(text); len(segs) > 0 {
			msgPayload = segs
		} else {
			msgPayload = []map[string]any{{"type": "text", "data": map[string]any{"text": text}}}
		}
	}
	params := map[string]any{"message": msgPayload, "group_id": id}
	if isPrivate {
		action = "send_private_msg"
		params = map[string]any{
			"message": []map[string]any{{"type": "text", "data": map[string]any{"text": text}}},
			"user_id": id,
		}
	}
	echo := fmt.Sprintf("send_text_%d", g.echoSeq.Add(1))
	g.registerAsyncSentTrack(echo, chatID, mode, "text", text)
	if err := g.writeJSONWithCtx(ctx, map[string]any{"action": action, "params": params, "echo": echo}); err != nil {
		g.sentMu.Lock()
		delete(g.sentTrack, echo)
		g.sentMu.Unlock()
		return err
	}
	return nil
}

// SendGroupAt 使用 OneBot v11 标准消息段在群内真正 @ 指定 QQ（禁止 @all，经出站防火墙校验）。
func (g *OneBotGateway) SendGroupAt(ctx context.Context, groupID int64, targetQQs []int64, text string) error {
	chatID := strconv.FormatInt(groupID, 10)
	if g.AllowSend != nil && !g.AllowSend(chatID, "group") {
		log.Printf("[OneBot][FIREWALL] 拦截未授权群艾特 chat=%s", chatID)
		return fmt.Errorf("outbound blocked by target firewall: chat=%s mode=group", chatID)
	}
	var segs []map[string]any
	seen := map[int64]bool{}
	for _, qq := range targetQQs {
		if qq <= 0 || seen[qq] {
			continue
		}
		seen[qq] = true
		segs = append(segs, map[string]any{
			"type": "at",
			"data": map[string]any{"qq": strconv.FormatInt(qq, 10)},
		})
		segs = append(segs, map[string]any{
			"type": "text",
			"data": map[string]any{"text": " "},
		})
	}
	if len(segs) == 0 {
		return fmt.Errorf("no valid target qq to mention")
	}
	if clean := strings.TrimSpace(text); clean != "" {
		segs = append(segs, map[string]any{
			"type": "text",
			"data": map[string]any{"text": clean},
		})
	}
	resp, err := g.Call(ctx, "send_group_msg", map[string]any{
		"group_id": groupID,
		"message":  segs,
	}, 12*time.Second)
	if err != nil {
		return err
	}
	if !resp.IsSuccess() {
		return fmt.Errorf("onebot group at send failed: %s", resp.ErrorDetail())
	}
	if mid := extractOneBotMessageID(resp.Data); mid != 0 {
		g.RecordSentMessage(chatID, "group", mid, "at", "@群友 "+strings.TrimSpace(text))
	}
	return nil
}

// SendPrivateMessage 同步发送 QQ 私聊消息，并在提供 groupID 且直发失败时自动兜底尝试群临时会话。
// 返回 (messageID, usedTempSession, error)。经出站防火墙校验并记录回执以支持撤回。
func (g *OneBotGateway) SendPrivateMessage(ctx context.Context, userID int64, groupID int64, text string) (int64, bool, error) {
	if userID <= 0 {
		return 0, false, fmt.Errorf("invalid target user_id")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, false, fmt.Errorf("empty message")
	}
	targetChatID := strconv.FormatInt(userID, 10)
	if g.AllowSend != nil && !g.AllowSend(targetChatID, "private") {
		log.Printf("[OneBot][FIREWALL] 拦截未授权私聊发信 target=%s", targetChatID)
		return 0, false, fmt.Errorf("outbound blocked by target firewall: chat=%s mode=private", targetChatID)
	}
	segs := []map[string]any{{"type": "text", "data": map[string]any{"text": text}}}
	resp, err := g.Call(ctx, "send_private_msg", map[string]any{
		"user_id": userID,
		"message": segs,
	}, 12*time.Second)
	if err == nil && (resp.Status == "ok" || resp.Retcode == 0) {
		mid := extractOneBotMessageID(resp.Data)
		if mid != 0 {
			g.RecordSentMessage(targetChatID, "private", mid, "text", text)
		}
		return mid, false, nil
	}
	firstErr := ""
	if err != nil {
		firstErr = err.Error()
	} else {
		firstErr = resp.ErrorDetail()
	}

	// 若来自群聊上下文，自动兜底尝试带 group_id 的群临时会话私聊
	if groupID > 0 {
		resp2, err2 := g.Call(ctx, "send_private_msg", map[string]any{
			"user_id":  userID,
			"group_id": groupID,
			"message":  segs,
		}, 12*time.Second)
		if err2 == nil && (resp2.Status == "ok" || resp2.Retcode == 0) {
			mid := extractOneBotMessageID(resp2.Data)
			if mid != 0 {
				g.RecordSentMessage(targetChatID, "private", mid, "text", text)
			}
			return mid, true, nil
		}
		if err2 != nil {
			return 0, true, fmt.Errorf("直发失败(%s)；群临时会话也失败(%v)", firstErr, err2)
		}
		return 0, true, fmt.Errorf("直发失败(%s)；群临时会话也失败(%s)", firstErr, resp2.ErrorDetail())
	}
	return 0, false, fmt.Errorf("%s", firstErr)
}

// Call 发送带 echo 的 OneBot 动作并等待响应（用于媒体发送等必须确认结果的动作）。
func (g *OneBotGateway) Call(ctx context.Context, action string, params map[string]any, timeout time.Duration) (OneBotEvent, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return OneBotEvent{}, err
		}
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	echo := fmt.Sprintf("%s_%d", action, g.echoSeq.Add(1))
	ch := make(chan OneBotEvent, 1)
	g.pendMu.Lock()
	g.pending[echo] = ch
	g.pendMu.Unlock()
	defer func() {
		g.pendMu.Lock()
		delete(g.pending, echo)
		g.pendMu.Unlock()
	}()

	if err := g.writeJSONWithCtx(ctx, map[string]any{"action": action, "params": params, "echo": echo}); err != nil {
		return OneBotEvent{}, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case resp, ok := <-ch:
		if !ok {
			return OneBotEvent{}, fmt.Errorf("onebot %s aborted: websocket disconnected", action)
		}
		return resp, nil
	case <-timer.C:
		return OneBotEvent{}, fmt.Errorf("onebot %s timeout (%s)", action, timeout)
	case <-ctx.Done():
		return OneBotEvent{}, ctx.Err()
	}
}

// callRawData 发送 OneBot 动作并返回原始 data JSON（兼容对象或数组响应，如 get_group_member_list）。
func (g *OneBotGateway) callRawData(ctx context.Context, action string, params map[string]any, timeout time.Duration) (json.RawMessage, error) {
	resp, err := g.Call(ctx, action, params, timeout)
	if err != nil {
		return nil, err
	}
	if resp.Status != "ok" && resp.Retcode != 0 {
		return nil, fmt.Errorf("onebot %s failed: status=%s retcode=%d", action, resp.Status, resp.Retcode)
	}
	return resp.RawData, nil
}

// SendLocalImage 转 base64:// 发送本地图片/表情包，兼容容器化 NapCat（经出站防火墙校验）。
func (g *OneBotGateway) SendLocalImage(ctx context.Context, chatID, mode, localPath string, subType int) error {
	if g.AllowSend != nil && !g.AllowSend(chatID, mode) {
		log.Printf("[OneBot][FIREWALL] 拦截未授权媒体发信 chat=%s mode=%s", chatID, mode)
		return fmt.Errorf("outbound blocked by target firewall: chat=%s mode=%s", chatID, mode)
	}
	data, err := os.ReadFile(localPath)
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(chatID, 10, 64)
	if err != nil {
		return err
	}
	uri := "base64://" + base64.StdEncoding.EncodeToString(data)
	cq := fmt.Sprintf("[CQ:image,file=%s]", uri)
	if subType > 0 {
		cq = fmt.Sprintf("[CQ:image,file=%s,sub_type=%d]", uri, subType)
	}
	isPrivate := mode == "private" || mode == "master_private"
	action := "send_group_msg"
	params := map[string]any{"message": cq, "group_id": id}
	if isPrivate {
		action = "send_private_msg"
		params = map[string]any{"message": cq, "user_id": id}
	}
	resp, err := g.Call(ctx, action, params, 20*time.Second)
	if err != nil {
		return err
	}
	if !resp.IsSuccess() {
		return fmt.Errorf("onebot media send failed: %s", resp.ErrorDetail())
	}
	if mid := extractOneBotMessageID(resp.Data); mid != 0 {
		kind := "image"
		preview := "[图片] " + filepath.Base(localPath)
		if subType > 0 {
			kind = "sticker"
			preview = "[表情包] " + filepath.Base(localPath)
		}
		g.RecordSentMessage(chatID, mode, mid, kind, preview)
	}
	return nil
}

// SetQQAvatar 调用 NapCat OneBot 扩展接口 set_qq_avatar，通过 base64:// 修改机器人自己的 QQ 头像。
func (g *OneBotGateway) SetQQAvatar(ctx context.Context, localPath string) error {
	data, err := os.ReadFile(localPath)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("avatar image file is empty")
	}
	const maxAvatarBytes = 10 * 1024 * 1024
	if len(data) > maxAvatarBytes {
		return fmt.Errorf("avatar image too large (%d bytes, max 10MB)", len(data))
	}
	uri := "base64://" + base64.StdEncoding.EncodeToString(data)
	resp, err := g.Call(ctx, "set_qq_avatar", map[string]any{
		"file": uri,
	}, 25*time.Second)
	if err != nil {
		return err
	}
	if resp.Status != "ok" && resp.Retcode != 0 {
		return fmt.Errorf("onebot set_qq_avatar failed: %s", resp.ErrorDetail())
	}
	return nil
}

const (
	defaultBridgeHostDir      = "/root/napcat2/config/filebridge"
	defaultBridgeContainerDir = "/app/napcat/config/filebridge"
	mediaDirectMaxBytes       = 100 * 1024 * 1024 // ≤100MB 优先走消息 file 段直发
	mediaBase64MaxBytes       = 25 * 1024 * 1024  // 兜底 base64 内联上限
	bridgeFileMaxAge          = 24 * time.Hour
)

func bridgeDirs() (hostDir, containerDir string) {
	hostDir = strings.TrimSpace(os.Getenv("YUKI_NAPCAT_BRIDGE_HOST"))
	if hostDir == "" {
		hostDir = defaultBridgeHostDir
	}
	containerDir = strings.TrimRight(strings.TrimSpace(os.Getenv("YUKI_NAPCAT_BRIDGE_CONTAINER")), "/")
	if containerDir == "" {
		containerDir = defaultBridgeContainerDir
	}
	return hostDir, containerDir
}

func encodeFileURIPath(containerPath string) string {
	parts := strings.Split(containerPath, "/")
	for i, p := range parts {
		if p != "" {
			parts[i] = url.PathEscape(p)
		}
	}
	return "file://" + strings.Join(parts, "/")
}

func cleanupBridgeDir(hostDir string) {
	entries, err := os.ReadDir(hostDir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-bridgeFileMaxAge)
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		if info, err := ent.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(hostDir, ent.Name()))
		}
	}
}

// prepareNapCatFileURI 将宿主文件通过 NapCat 共享桥目录映射为容器可读的 file:// URI。
// 优先硬链接（同盘零拷贝），跨盘退回复制；返回 (uri, 需清理的桥文件路径, err)。
func prepareNapCatFileURI(localPath, hostDir, containerDir string) (string, string, error) {
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return "", "", err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return "", "", err
	}
	absHost, err := filepath.Abs(hostDir)
	if err != nil {
		return "", "", err
	}
	// 若文件已在共享桥目录内，直接复用不复制、不删除
	if rel, rerr := filepath.Rel(absHost, absPath); rerr == nil && rel != "" && !strings.HasPrefix(rel, "..") {
		cPath := strings.TrimRight(containerDir, "/") + "/" + filepath.ToSlash(rel)
		return encodeFileURIPath(cPath), "", nil
	}

	// 检查宿主机上 NapCat 挂载父目录是否存在；避免在无容器的环境下盲目建目录却容器不可读
	parentDir := filepath.Dir(absHost)
	if _, serr := os.Stat(parentDir); serr != nil {
		return "", "", fmt.Errorf("napcat bridge parent missing (%s): %w", parentDir, serr)
	}
	if err := os.MkdirAll(absHost, 0o755); err != nil {
		return "", "", err
	}
	cleanupBridgeDir(absHost)

	sum := sha1.Sum([]byte(fmt.Sprintf("%s\x00%d\x00%d", absPath, info.Size(), info.ModTime().UnixNano())))
	base := filepath.Base(absPath)
	if r := []rune(base); len(r) > 80 {
		ext := filepath.Ext(base)
		base = string(r[:64]) + ext
	}
	targetName := fmt.Sprintf("%s_%d_%s", hex.EncodeToString(sum[:6]), time.Now().UnixNano()%1000000, base)
	target := filepath.Join(absHost, targetName)
	tmp := target + ".tmp"
	defer func() { _ = os.Remove(tmp) }()

	if linkErr := os.Link(absPath, tmp); linkErr != nil {
		src, oerr := os.Open(absPath)
		if oerr != nil {
			return "", "", oerr
		}
		dst, cerr := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if cerr != nil {
			_ = src.Close()
			return "", "", cerr
		}
		_, copyErr := io.Copy(dst, src)
		_ = src.Close()
		closeErr := dst.Close()
		if copyErr != nil {
			return "", "", copyErr
		}
		if closeErr != nil {
			return "", "", closeErr
		}
	}
	if err := os.Rename(tmp, target); err != nil {
		return "", "", err
	}
	cPath := strings.TrimRight(containerDir, "/") + "/" + targetName
	return encodeFileURIPath(cPath), target, nil
}

func (g *OneBotGateway) sendFileAsMessage(ctx context.Context, targetID int64, isPrivate bool, uri, displayName string) error {
	action := "send_group_msg"
	params := map[string]any{
		"group_id": targetID,
		"message": []map[string]any{
			{"type": "file", "data": map[string]any{"file": uri, "name": displayName}},
		},
	}
	if isPrivate {
		action = "send_private_msg"
		delete(params, "group_id")
		params["user_id"] = targetID
	}
	resp, err := g.Call(ctx, action, params, 120*time.Second)
	if err != nil {
		return err
	}
	if resp.Status != "ok" && resp.Retcode != 0 {
		return fmt.Errorf("onebot %s file failed: status=%s retcode=%d", action, resp.Status, resp.Retcode)
	}
	if mid := extractOneBotMessageID(resp.Data); mid != 0 {
		mode := "group"
		if isPrivate {
			mode = "private"
		}
		g.RecordSentMessage(strconv.FormatInt(targetID, 10), mode, mid, "file", "[文件] "+displayName)
	}
	return nil
}

func (g *OneBotGateway) uploadFileByURI(ctx context.Context, targetID int64, isPrivate bool, uri, displayName string) error {
	action := "upload_group_file"
	params := map[string]any{
		"group_id": targetID,
		"file":     uri,
		"name":     displayName,
	}
	if isPrivate {
		action = "upload_private_file"
		delete(params, "group_id")
		params["user_id"] = targetID
	}
	resp, err := g.Call(ctx, action, params, 180*time.Second)
	if err != nil {
		return err
	}
	if resp.Status != "ok" && resp.Retcode != 0 {
		return fmt.Errorf("onebot %s failed: status=%s retcode=%d", action, resp.Status, resp.Retcode)
	}
	return nil
}

// SendLocalFile 发送音频/普通文件到群聊或私聊（1:1 复刻原版容器共享桥 + 3 级瀑布流，均经出站防火墙校验）：
// 1. 通过 NapCat 共享桥（默认 /root/napcat2/config/filebridge -> /app/napcat/config/filebridge）生成容器可读 file:// URI；
//    ≤100MB 优先走 send_group_msg/send_private_msg 的 file 消息段直发；
// 2. 直发失败或超大文件 -> 走 upload_group_file/upload_private_file（仍用 file://）；
// 3. 共享桥不可用或 file:// 失败且文件 ≤25MB -> 回退 base64:// 内联上传。
func (g *OneBotGateway) SendLocalFile(ctx context.Context, chatID, mode, localPath, displayName string) error {
	if g.AllowSend != nil && !g.AllowSend(chatID, mode) {
		log.Printf("[OneBot][FIREWALL] 拦截未授权文件发信 chat=%s mode=%s", chatID, mode)
		return fmt.Errorf("outbound blocked by target firewall: chat=%s mode=%s", chatID, mode)
	}
	info, err := os.Stat(localPath)
	if err != nil {
		return err
	}
	size := info.Size()
	id, err := strconv.ParseInt(chatID, 10, 64)
	if err != nil {
		return err
	}
	if displayName == "" {
		displayName = filepath.Base(localPath)
	}
	isPrivate := mode == "private" || mode == "master_private"

	hostDir, containerDir := bridgeDirs()
	uri, stagedPath, bridgeErr := prepareNapCatFileURI(localPath, hostDir, containerDir)
	if stagedPath != "" {
		defer func() { _ = os.Remove(stagedPath) }()
	}
	if bridgeErr != nil {
		log.Printf("[OneBot] 文件共享桥不可用，将尝试回退通道 (%s): %v", displayName, bridgeErr)
	}

	var lastErr error
	if uri != "" {
		if size <= mediaDirectMaxBytes {
			if err := g.sendFileAsMessage(ctx, id, isPrivate, uri, displayName); err == nil {
				log.Printf("[OneBot] 文件直发成功（file:// 共享桥，%.2f MB）: chat=%s %s", float64(size)/(1024*1024), chatID, displayName)
				return nil
			} else {
				lastErr = err
				log.Printf("[OneBot] 文件消息直发失败，改走 upload 接口: chat=%s %s (%v)", chatID, displayName, err)
			}
		}
		if err := g.uploadFileByURI(ctx, id, isPrivate, uri, displayName); err == nil {
			log.Printf("[OneBot] 文件上传成功（file:// 共享桥，%.2f MB）: chat=%s %s", float64(size)/(1024*1024), chatID, displayName)
			return nil
		} else {
			lastErr = err
			log.Printf("[OneBot] 共享桥文件上传失败，准备回退 base64: chat=%s %s (%v)", chatID, displayName, err)
		}
	}

	// 兜底：≤25MB 走 base64://（兼容无共享桥场景）
	if size <= mediaBase64MaxBytes {
		data, rerr := os.ReadFile(localPath)
		if rerr != nil {
			return rerr
		}
		b64URI := "base64://" + base64.StdEncoding.EncodeToString(data)
		if err := g.uploadFileByURI(ctx, id, isPrivate, b64URI, displayName); err == nil {
			log.Printf("[OneBot] 文件上传成功（base64 回退，%.2f MB）: chat=%s %s", float64(size)/(1024*1024), chatID, displayName)
			return nil
		} else {
			lastErr = err
		}
		if err := g.sendFileAsMessage(ctx, id, isPrivate, b64URI, displayName); err == nil {
			log.Printf("[OneBot] 文件直发成功（base64 回退，%.2f MB）: chat=%s %s", float64(size)/(1024*1024), chatID, displayName)
			return nil
		} else {
			lastErr = err
		}
	}

	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("file send failed (size=%.1f MB, bridgeErr=%v)", float64(size)/(1024*1024), bridgeErr)
}

// ForwardNode 表示一条 OneBot v11 合并转发消息节点。
type ForwardNode struct {
	UserID   int64
	Nickname string
	Text     string
}

// SendForwardMsg 发送合并转发消息到群聊或私聊（均经出站防火墙校验，支持 NapCat 自定义外显标题/摘要）。
func (g *OneBotGateway) SendForwardMsg(ctx context.Context, chatID, mode string, nodes []ForwardNode, source, summary string) error {
	if g.AllowSend != nil && !g.AllowSend(chatID, mode) {
		log.Printf("[OneBot][FIREWALL] 拦截未授权合并转发 chat=%s mode=%s", chatID, mode)
		return fmt.Errorf("outbound blocked by target firewall: chat=%s mode=%s", chatID, mode)
	}
	id, err := strconv.ParseInt(chatID, 10, 64)
	if err != nil {
		return err
	}
	var msgNodes []map[string]any
	for _, n := range nodes {
		txt := strings.TrimSpace(n.Text)
		if txt == "" {
			continue
		}
		uid := strconv.FormatInt(n.UserID, 10)
		if n.UserID <= 0 {
			uid = "10000"
		}
		nick := strings.TrimSpace(n.Nickname)
		if nick == "" {
			nick = "幽夜"
		}
		msgNodes = append(msgNodes, map[string]any{
			"type": "node",
			"data": map[string]any{
				"user_id":  uid,
				"uin":      uid,
				"nickname": nick,
				"name":     nick,
				"content": []map[string]any{
					{"type": "text", "data": map[string]any{"text": txt}},
				},
			},
		})
	}
	if len(msgNodes) == 0 {
		return fmt.Errorf("no valid forward nodes")
	}

	isPrivate := mode == "private" || mode == "master_private"
	action := "send_group_forward_msg"
	params := map[string]any{
		"group_id": id,
		"messages": msgNodes,
	}
	if isPrivate {
		action = "send_private_forward_msg"
		delete(params, "group_id")
		params["user_id"] = id
	}
	if s := strings.TrimSpace(source); s != "" {
		params["source"] = s
		params["prompt"] = "[" + s + "]"
	}
	if s := strings.TrimSpace(summary); s != "" {
		params["summary"] = s
	}

	resp, err := g.Call(ctx, action, params, 25*time.Second)
	if err == nil && (resp.Status == "ok" || resp.Retcode == 0) {
		if mid := extractOneBotMessageID(resp.Data); mid != 0 {
			g.RecordSentMessage(chatID, mode, mid, "forward", "[合并转发] "+source)
		}
		log.Printf("[OneBot] 合并转发发送成功: chat=%s mode=%s nodes=%d", chatID, mode, len(msgNodes))
		return nil
	}
	// 兜底：部分 NapCat 版本支持统一 send_forward_msg
	resp2, err2 := g.Call(ctx, "send_forward_msg", params, 25*time.Second)
	if err2 == nil && (resp2.Status == "ok" || resp2.Retcode == 0) {
		if mid := extractOneBotMessageID(resp2.Data); mid != 0 {
			g.RecordSentMessage(chatID, mode, mid, "forward", "[合并转发] "+source)
		}
		log.Printf("[OneBot] 合并转发发送成功(fallback): chat=%s mode=%s nodes=%d", chatID, mode, len(msgNodes))
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("onebot %s failed: status=%s retcode=%d", action, resp.Status, resp.Retcode)
}

// GetMsg 查询被引用消息的原始内容与消息段（用于解析引用图片/视频/语音/文件）。
func (g *OneBotGateway) GetMsg(ctx context.Context, messageID int64) (map[string]any, error) {
	resp, err := g.Call(ctx, "get_msg", map[string]any{"message_id": messageID}, 12*time.Second)
	if err != nil {
		return nil, err
	}
	if resp.Status != "ok" && resp.Retcode != 0 {
		return nil, fmt.Errorf("get_msg failed: status=%s retcode=%d", resp.Status, resp.Retcode)
	}
	return resp.Data, nil
}

// GetFile 拉取视频/语音/群文件的直链、本地路径或 base64 数据。
func (g *OneBotGateway) GetFile(ctx context.Context, fileID string) (map[string]any, error) {
	resp, err := g.Call(ctx, "get_file", map[string]any{"file_id": fileID, "file": fileID}, 25*time.Second)
	if err != nil {
		return nil, err
	}
	if resp.Status != "ok" && resp.Retcode != 0 {
		return nil, fmt.Errorf("get_file failed: status=%s retcode=%d", resp.Status, resp.Retcode)
	}
	return resp.Data, nil
}

// GetGroupFileURL 群文件专用直链兜底。
func (g *OneBotGateway) GetGroupFileURL(ctx context.Context, groupID int64, fileID string, busid int64) (string, error) {
	params := map[string]any{"group_id": groupID, "file_id": fileID}
	if busid > 0 {
		params["busid"] = busid
	}
	resp, err := g.Call(ctx, "get_group_file_url", params, 20*time.Second)
	if err != nil {
		return "", err
	}
	if resp.Status != "ok" && resp.Retcode != 0 {
		return "", fmt.Errorf("get_group_file_url failed: %d", resp.Retcode)
	}
	u := strings.TrimSpace(fmt.Sprint(resp.Data["url"]))
	if u == "" || u == "<nil>" {
		return "", fmt.Errorf("empty group file url")
	}
	return u, nil
}

// GetGroupMemberList 查询群成员列表（内置 2 分钟群级缓存；forceRefresh=true 时强制拉取最新列表）。
func (g *OneBotGateway) GetGroupMemberList(ctx context.Context, groupID int64, forceRefresh bool) ([]GroupMember, error) {
	if groupID <= 0 {
		return nil, fmt.Errorf("invalid group_id")
	}
	if !forceRefresh {
		g.memberMu.Lock()
		if entry, ok := g.memberCache[groupID]; ok && time.Since(entry.fetchedAt) < 2*time.Minute && len(entry.members) > 0 {
			cp := make([]GroupMember, len(entry.members))
			copy(cp, entry.members)
			g.memberMu.Unlock()
			return cp, nil
		}
		g.memberMu.Unlock()
	}

	// 注意：OneBot get_group_member_list 的响应 data 是数组，用原始 CallRaw 解析
	raw, err := g.callRawData(ctx, "get_group_member_list", map[string]any{
		"group_id": groupID,
		"no_cache": forceRefresh,
	}, 12*time.Second)
	if err != nil {
		return nil, err
	}
	var items []struct {
		UserID   int64  `json:"user_id"`
		Nickname string `json:"nickname"`
		Card     string `json:"card"`
		Role     string `json:"role"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("decode group member list: %w", err)
	}
	members := make([]GroupMember, 0, len(items))
	for _, it := range items {
		if it.UserID <= 0 {
			continue
		}
		members = append(members, GroupMember{
			UserID:   it.UserID,
			Nickname: strings.TrimSpace(it.Nickname),
			Card:     strings.TrimSpace(it.Card),
			Role:     strings.TrimSpace(it.Role),
		})
	}
	g.memberMu.Lock()
	g.memberCache[groupID] = memberCacheEntry{fetchedAt: time.Now(), members: members}
	g.memberMu.Unlock()
	cp := make([]GroupMember, len(members))
	copy(cp, members)
	return cp, nil
}

// GetGroupMemberInfo 查询群成员名片与昵称（供戳一戳等无 sender 字段的通知事件展示称呼）。
func (g *OneBotGateway) GetGroupMemberInfo(ctx context.Context, groupID, userID int64) (card, nickname string) {
	if groupID <= 0 || userID <= 0 {
		return "", ""
	}
	resp, err := g.Call(ctx, "get_group_member_info", map[string]any{
		"group_id": groupID,
		"user_id":  userID,
		"no_cache": false,
	}, 5*time.Second)
	if err != nil || (resp.Status != "ok" && resp.Retcode != 0) || resp.Data == nil {
		return "", ""
	}
	if v, ok := resp.Data["card"].(string); ok {
		card = strings.TrimSpace(v)
	}
	if v, ok := resp.Data["nickname"].(string); ok {
		nickname = strings.TrimSpace(v)
	}
	return card, nickname
}

// GetStrangerInfo 查询好友/陌生人昵称（供私聊戳一戳展示称呼）。
func (g *OneBotGateway) GetStrangerInfo(ctx context.Context, userID int64) string {
	if userID <= 0 {
		return ""
	}
	resp, err := g.Call(ctx, "get_stranger_info", map[string]any{
		"user_id":  userID,
		"no_cache": false,
	}, 5*time.Second)
	if err != nil || (resp.Status != "ok" && resp.Retcode != 0) || resp.Data == nil {
		return ""
	}
	if v, ok := resp.Data["nickname"].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// QQUserProfile 表示从 OneBot v11 / NapCat 拉取的 QQ 好友/群友完整资料卡（含签名与高清头像直链）。
type QQUserProfile struct {
	UserID       int64  `json:"user_id"`
	Nickname     string `json:"nickname"`
	Remark       string `json:"remark,omitempty"`
	Sign         string `json:"sign,omitempty"`
	Sex          string `json:"sex,omitempty"`
	Age          int    `json:"age,omitempty"`
	QID          string `json:"qid,omitempty"`
	Level        int    `json:"level,omitempty"`
	LoginDays    int    `json:"login_days,omitempty"`
	AvatarURL    string `json:"avatar_url"`
	Card         string `json:"card,omitempty"`
	Role         string `json:"role,omitempty"`
	Title        string `json:"title,omitempty"`
	GroupLevel   string `json:"group_level,omitempty"`
	JoinTime     int64  `json:"join_time,omitempty"`
	LastSentTime int64  `json:"last_sent_time,omitempty"`
}

// QQFriend 表示 OneBot get_friend_list 返回的好友精简信息。
type QQFriend struct {
	UserID   int64  `json:"user_id"`
	Nickname string `json:"nickname"`
	Remark   string `json:"remark"`
}

func mapStrVal(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			s := strings.TrimSpace(fmt.Sprint(v))
			if s != "" && s != "<nil>" {
				return s
			}
		}
	}
	return ""
}

func mapInt64Val(m map[string]any, keys ...string) int64 {
	if m == nil {
		return 0
	}
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case float64:
			if t > 0 {
				return int64(t)
			}
		case int64:
			if t > 0 {
				return t
			}
		case int:
			if t > 0 {
				return int64(t)
			}
		case string:
			if n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(t), ".0"), 10, 64); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

// ParseQQUserProfileData 将 get_stranger_info 与可选的 get_group_member_info 返回字典合并解析为 QQUserProfile。
func ParseQQUserProfileData(userID int64, strangerData, memberData map[string]any) QQUserProfile {
	p := QQUserProfile{
		UserID:    userID,
		AvatarURL: fmt.Sprintf("https://q1.qlogo.cn/g?b=qq&nk=%d&s=640", userID),
	}
	if strangerData != nil {
		p.Nickname = mapStrVal(strangerData, "nickname", "nick")
		p.Remark = mapStrVal(strangerData, "remark")
		// NapCat 常用 long_nick / sign，兼容多种 OneBot 实现的签名字段
		p.Sign = mapStrVal(strangerData, "long_nick", "sign", "signature", "bio", "personal_note", "longNick")
		if p.Sign == "" {
			if ext, ok := strangerData["ext"].(map[string]any); ok {
				p.Sign = mapStrVal(ext, "long_nick", "sign", "signature", "longNick")
			}
		}
		p.Sex = mapStrVal(strangerData, "sex")
		p.Age = int(mapInt64Val(strangerData, "age"))
		p.QID = mapStrVal(strangerData, "qid")
		p.Level = int(mapInt64Val(strangerData, "qqLevel", "level"))
		p.LoginDays = int(mapInt64Val(strangerData, "login_days"))
		if av := mapStrVal(strangerData, "avatar", "avatar_url"); strings.HasPrefix(av, "http://") || strings.HasPrefix(av, "https://") {
			p.AvatarURL = av
		}
	}
	if memberData != nil {
		if p.Nickname == "" {
			p.Nickname = mapStrVal(memberData, "nickname")
		}
		p.Card = mapStrVal(memberData, "card")
		p.Role = mapStrVal(memberData, "role")
		p.Title = mapStrVal(memberData, "title")
		p.GroupLevel = mapStrVal(memberData, "level")
		p.JoinTime = mapInt64Val(memberData, "join_time")
		p.LastSentTime = mapInt64Val(memberData, "last_sent_time")
		if p.Sex == "" {
			p.Sex = mapStrVal(memberData, "sex")
		}
		if p.Age == 0 {
			p.Age = int(mapInt64Val(memberData, "age"))
		}
	}
	return p
}

// GetUserProfile 拉取指定 QQ 用户的最新资料卡（个性签名、昵称、QQ等级、高清头像与可选群名片/头衔）。
func (g *OneBotGateway) GetUserProfile(ctx context.Context, groupID, userID int64) (QQUserProfile, error) {
	if userID <= 0 {
		return QQUserProfile{}, fmt.Errorf("invalid user_id")
	}
	var strangerData, memberData map[string]any
	var lastErr error
	if resp, err := g.Call(ctx, "get_stranger_info", map[string]any{
		"user_id":  userID,
		"no_cache": true,
	}, 8*time.Second); err == nil && (resp.Status == "ok" || resp.Retcode == 0) && resp.Data != nil {
		strangerData = resp.Data
	} else if err != nil {
		lastErr = err
	}
	if groupID > 0 {
		if resp, err := g.Call(ctx, "get_group_member_info", map[string]any{
			"group_id": groupID,
			"user_id":  userID,
			"no_cache": true,
		}, 6*time.Second); err == nil && (resp.Status == "ok" || resp.Retcode == 0) && resp.Data != nil {
			memberData = resp.Data
		} else if err != nil && lastErr == nil {
			lastErr = err
		}
	}
	prof := ParseQQUserProfileData(userID, strangerData, memberData)
	if strangerData == nil && memberData == nil && lastErr != nil {
		return prof, lastErr
	}
	return prof, nil
}

// GetFriendList 拉取机器人好友列表（用于私聊或跨群按昵称/备注查找好友 QQ 号）。
func (g *OneBotGateway) GetFriendList(ctx context.Context) ([]QQFriend, error) {
	raw, err := g.callRawData(ctx, "get_friend_list", map[string]any{}, 10*time.Second)
	if err != nil {
		return nil, err
	}
	var items []QQFriend
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// ResolveMemberDisplayName 优先从 2 分钟群成员 RAM 缓存零延迟解析群友名片/昵称（供入站 @QQ 翻译成 @昵称），
// 缓存未命中时轻量拉取一次（单次超时 ≤2.5s，失败则返回空串不阻塞入站）。
func (g *OneBotGateway) ResolveMemberDisplayName(ctx context.Context, groupID, userID int64) string {
	if g == nil || groupID <= 0 || userID <= 0 {
		return ""
	}
	g.memberMu.Lock()
	if entry, ok := g.memberCache[groupID]; ok && time.Since(entry.fetchedAt) < 2*time.Minute && len(entry.members) > 0 {
		for _, m := range entry.members {
			if m.UserID == userID {
				g.memberMu.Unlock()
				if m.Card != "" {
					return m.Card
				}
				return m.Nickname
			}
		}
		g.memberMu.Unlock()
		return ""
	}
	g.memberMu.Unlock()

	tctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	if members, err := g.GetGroupMemberList(tctx, groupID, false); err == nil {
		for _, m := range members {
			if m.UserID == userID {
				if m.Card != "" {
					return m.Card
				}
				return m.Nickname
			}
		}
	}
	card, nick := g.GetGroupMemberInfo(tctx, groupID, userID)
	if card != "" {
		return card
	}
	return nick
}

// GetForwardMsg 查询合并转发消息节点（兼容 NapCat id / message_id 字段），供入站自动展开。
func (g *OneBotGateway) GetForwardMsg(ctx context.Context, forwardID string) ([]map[string]any, error) {
	forwardID = strings.TrimSpace(forwardID)
	if forwardID == "" {
		return nil, fmt.Errorf("empty forward id")
	}
	resp, err := g.Call(ctx, "get_forward_msg", map[string]any{
		"id":         forwardID,
		"message_id": forwardID,
	}, 12*time.Second)
	if err != nil {
		return nil, err
	}
	if resp.Status != "ok" && resp.Retcode != 0 {
		return nil, fmt.Errorf("get_forward_msg failed: status=%s retcode=%d", resp.Status, resp.Retcode)
	}
	if resp.Data == nil {
		return nil, nil
	}
	rawList, ok := resp.Data["messages"]
	if !ok || rawList == nil {
		rawList = resp.Data["message"]
	}
	b, err := json.Marshal(rawList)
	if err != nil {
		return nil, err
	}
	var nodes []map[string]any
	if err := json.Unmarshal(b, &nodes); err != nil {
		return nil, err
	}
	return nodes, nil
}

// SendStickerByTag 满足 sender.Transport 接口：经双池表情包管理器选图后以 base64 发送。
func (g *OneBotGateway) SendStickerByTag(ctx context.Context, chatID, mode, rawTag, fullText string) error {
	if g.StickerResolver == nil {
		return nil
	}
	path := g.StickerResolver(chatID, rawTag, fullText)
	if path == "" {
		return nil
	}
	return g.SendLocalImage(ctx, chatID, mode, path, 1)
}
