package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"
)

// IncomingMessage 表示一条入站群聊/私聊消息。
type IncomingMessage struct {
	ChatID      string
	Mode        string // "group" | "private" | "master_private"
	UserID      int64
	Name        string
	RawText     string
	Content     string
	MessageID   string
	RawSegments json.RawMessage
	IsBot       bool
	IsMaster    bool
	Called      bool   // 是否叫了幽夜名字或 @幽夜
	Source      string // 可选来源标记（如 "napcat.notice.poke"）
	PokeBase    string // 戳一戳原始短语，供连续戳合并计数
	PokeCount   int
}

// BatchHandler 在防抖合并结束并拿到群级串行锁后触发。
type BatchHandler func(ctx context.Context, chatID, mode string, batch []IncomingMessage, forceReply, iceBreak bool)

type chatState struct {
	mu           sync.Mutex // 保证同一群严格串行消费
	bufMu        sync.Mutex
	buffer       []IncomingMessage
	pendingForce bool
	timer        *time.Timer
	gen          uint64
}

// DebounceQueue 实现智能排队（强呼短合并 + 闲聊完整防抖 + 批次强呼继承 + 空缓冲防重入）。
type DebounceQueue struct {
	NormalDelay time.Duration
	ForceDelay  time.Duration
	Handler     BatchHandler

	mu    sync.Mutex
	chats map[string]*chatState
}

func NewDebounceQueue(normalDelay, forceDelay time.Duration, handler BatchHandler) *DebounceQueue {
	return &DebounceQueue{
		NormalDelay: normalDelay,
		ForceDelay:  forceDelay,
		Handler:     handler,
		chats:       map[string]*chatState{},
	}
}

func (q *DebounceQueue) state(chatID string) *chatState {
	q.mu.Lock()
	defer q.mu.Unlock()
	st, ok := q.chats[chatID]
	if !ok {
		st = &chatState{}
		q.chats[chatID] = st
	}
	return st
}

// Enqueue 入队一条消息并按批次性质启动/重置防抖定时器。
// 关键保证：
// 1. 第一条强呼消息（Called/forceReply=true）记下 pendingForce=true，走 ForceDelay（如 1.8s）；
// 2. 窗口内紧随其后的补充句（即使未重复叫名字）自动继承 forceReply=true 且维持短窗口合并成 1 轮，
//    绝不降级成 32s 也不拆成两轮；
// 3. 拿到群锁消费缓冲瞬间清空 pendingForce，绝不泄漏到下一轮普通闲聊。
func (q *DebounceQueue) Enqueue(ctx context.Context, msg *IncomingMessage, chatID, mode string, debounce, forceReply, iceBreak bool) {
	st := q.state(chatID)
	st.bufMu.Lock()

	hasMsg := msg != nil
	if hasMsg {
		merged := false
		// 1:1 还原 Python session_pipeline：同一人连续戳同一目标时合并为一条并累计 xN，防连戳刷屏
		if msg.Source == "napcat.notice.poke" && len(st.buffer) > 0 {
			last := &st.buffer[len(st.buffer)-1]
			lastBase := last.PokeBase
			if lastBase == "" {
				lastBase = last.RawText
			}
			curBase := msg.PokeBase
			if curBase == "" {
				curBase = msg.RawText
			}
			if last.Source == "napcat.notice.poke" && last.UserID == msg.UserID && lastBase != "" && lastBase == curBase {
				cnt := last.PokeCount
				if cnt <= 0 {
					cnt = 1
				}
				cnt++
				last.PokeBase = lastBase
				last.PokeCount = cnt
				mergedText := fmt.Sprintf("%s x%d", lastBase, cnt)
				last.RawText = mergedText
				last.Content = BuildSafeMessageXML(last.Name, last.UserID, 0, last.IsMaster, mergedText)
				merged = true
			}
		}
		if !merged {
			item := *msg
			if item.Source == "napcat.notice.poke" && item.PokeCount <= 0 {
				item.PokeCount = 1
			}
			st.buffer = append(st.buffer, item)
		}
	}
	if len(st.buffer) == 0 {
		st.pendingForce = false
	}

	effectiveForce := forceReply
	if forceReply {
		st.pendingForce = true
		effectiveForce = true
	} else if len(st.buffer) > 0 && st.pendingForce {
		effectiveForce = true
	}

	var delay time.Duration
	switch {
	case !debounce || iceBreak:
		delay = 0
	case effectiveForce:
		delay = q.ForceDelay
		if q.NormalDelay > 0 && delay > q.NormalDelay {
			delay = q.NormalDelay
		}
	default:
		delay = q.NormalDelay
	}

	if st.timer != nil {
		st.timer.Stop()
	}
	st.gen++
	myGen := st.gen

	run := func() {
		defer func() {
			if r := recover(); r != nil {
				// 防止单条异常消息导致整个定时协程崩溃
				_ = r
			}
		}()
		if ctx.Err() != nil {
			return
		}
		st.mu.Lock()
		defer st.mu.Unlock()

		st.bufMu.Lock()
		// 仅消费最新一代或立即触发任务
		if delay > 0 && st.gen != myGen {
			st.bufMu.Unlock()
			return
		}
		batch := make([]IncomingMessage, len(st.buffer))
		copy(batch, st.buffer)
		st.buffer = nil
		batchForce := effectiveForce || st.pendingForce
		st.pendingForce = false
		st.bufMu.Unlock()

		// 空载保护：携带消息入队但缓冲已被前一轮合并消费完，直接退出不空跑
		if len(batch) == 0 {
			if hasMsg && !iceBreak {
				return
			}
			if !batchForce && !iceBreak {
				return
			}
		}

		if q.Handler != nil {
			log.Printf("[Debounce] [%s] 触发批次 | msgs=%d force=%v ice=%v mode=%s", chatID, len(batch), batchForce, iceBreak, mode)
			q.Handler(ctx, chatID, mode, batch, batchForce, iceBreak)
		}
	}

	if delay <= 0 {
		st.bufMu.Unlock()
		go run()
		return
	}
	bufLen := len(st.buffer)
	log.Printf("[Debounce] [%s] 入队合并 | buf=%d force=%v delay=%.2fs", chatID, bufLen, effectiveForce, delay.Seconds())
	st.timer = time.AfterFunc(delay, run)
	st.bufMu.Unlock()
}

// DrainMidTurn 在当前回合已持有群串行锁（例如工具调用间隙）时，无阻塞拉取新落入缓冲的群友插话，
// 并立刻取消它们的重复定时触发，从而自然并入本轮思考而绝不重跑一轮。
func (q *DebounceQueue) DrainMidTurn(chatID string) []IncomingMessage {
	if q == nil || chatID == "" {
		return nil
	}
	st := q.state(chatID)
	st.bufMu.Lock()
	defer st.bufMu.Unlock()
	if len(st.buffer) == 0 {
		return nil
	}
	out := make([]IncomingMessage, len(st.buffer))
	copy(out, st.buffer)
	st.buffer = nil
	st.pendingForce = false
	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	st.gen++
	return out
}
