package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"runtime/debug"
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
	IsBot            bool
	IsMaster         bool
	Called           bool   // 是否叫了幽夜名字或 @幽夜
	BareCallFollowUp bool   // 是否命中“纯叫名字后 60s 单次接话监听”（不续杯防话痨）
	Source           string // 可选来源标记（如 "napcat.notice.poke"）
	PokeBase    string // 戳一戳原始短语，供连续戳合并计数
	PokeCount   int
}

// BatchHandler 在防抖合并结束并拿到群级串行锁后触发。
type BatchHandler func(ctx context.Context, chatID, mode string, batch []IncomingMessage, forceReply, iceBreak bool)

type chatState struct {
	mu             sync.Mutex // 保证同一群严格串行消费
	bufMu          sync.Mutex
	buffer         []IncomingMessage
	pendingForce   bool
	firstAt        time.Time
	firstForceAt   time.Time
	timer          *time.Timer
	gen            uint64
	inFlightCancel context.CancelFunc
	inFlightToken  uint64
}

const (
	debounceMaxNormalBatch = 12
	debounceMaxForceBatch  = 8
)

// DebounceQueue 实现智能排队（强呼短合并 + 闲聊完整防抖 + 防无限延期上限 + 破冰防吞消息 + 空缓冲防重入）。
type DebounceQueue struct {
	NormalDelay time.Duration
	ForceDelay  time.Duration
	Handler     BatchHandler

	mu         sync.Mutex
	chats      map[string]*chatState
	draining   bool
	inFlightWG sync.WaitGroup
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

// ClearBuffer 清空指定会话待发缓冲并停止防抖定时器（如主人执行 /关闭 时调用）。
func (q *DebounceQueue) ClearBuffer(chatID string) {
	if q == nil || chatID == "" {
		return
	}
	st := q.state(chatID)
	st.bufMu.Lock()
	defer st.bufMu.Unlock()
	st.buffer = nil
	st.pendingForce = false
	st.firstAt = time.Time{}
	st.firstForceAt = time.Time{}
	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	st.gen++
}

// CancelInFlight 立即取消指定会话正在运行中的推理/发送任务（例如主人发出 /关闭 时防止在途回复继续发群）。
func (q *DebounceQueue) CancelInFlight(chatID string) {
	if q == nil || chatID == "" {
		return
	}
	st := q.state(chatID)
	st.bufMu.Lock()
	cancel := st.inFlightCancel
	st.inFlightCancel = nil
	st.bufMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (q *DebounceQueue) beginInFlight(st *chatState, parent context.Context) (context.Context, func(), bool) {
	q.mu.Lock()
	if q.draining {
		q.mu.Unlock()
		return nil, nil, false
	}
	q.inFlightWG.Add(1)
	q.mu.Unlock()

	taskCtx, cancel := context.WithCancel(parent)
	st.bufMu.Lock()
	st.inFlightToken++
	tok := st.inFlightToken
	st.inFlightCancel = cancel
	st.bufMu.Unlock()
	cleanup := func() {
		cancel()
		st.bufMu.Lock()
		if st.inFlightToken == tok {
			st.inFlightCancel = nil
		}
		st.bufMu.Unlock()
		q.inFlightWG.Done()
	}
	return taskCtx, cleanup, true
}

// DrainAllPending 优雅退出专用：进入收尾态（不再启动新批次）、停掉所有未触发防抖定时器、
// 取消在途推理上下文，并原子取出所有会话尚未落盘的防抖缓冲消息供主流程写入持久化历史。
func (q *DebounceQueue) DrainAllPending() map[string][]IncomingMessage {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	q.draining = true
	snapshot := make(map[string]*chatState, len(q.chats))
	for cid, st := range q.chats {
		snapshot[cid] = st
	}
	q.mu.Unlock()

	out := map[string][]IncomingMessage{}
	var cancels []context.CancelFunc
	for cid, st := range snapshot {
		st.bufMu.Lock()
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
		st.gen++
		if len(st.buffer) > 0 {
			copied := make([]IncomingMessage, len(st.buffer))
			copy(copied, st.buffer)
			out[cid] = copied
			st.buffer = nil
			st.pendingForce = false
			st.firstAt = time.Time{}
			st.firstForceAt = time.Time{}
		}
		if st.inFlightCancel != nil {
			cancels = append(cancels, st.inFlightCancel)
			st.inFlightCancel = nil
		}
		st.bufMu.Unlock()
	}
	for _, cancel := range cancels {
		cancel()
	}
	return out
}

// WaitInFlight 在 DrainAllPending 后等待所有正在运行的批次完成退出落盘，最多等待 timeout。
func (q *DebounceQueue) WaitInFlight(timeout time.Duration) bool {
	if q == nil {
		return true
	}
	done := make(chan struct{})
	go func() {
		q.inFlightWG.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// HasPending 返回指定会话当前缓冲里是否有尚未消费的新消息。
func (q *DebounceQueue) HasPending(chatID string) bool {
	if q == nil || chatID == "" {
		return false
	}
	st := q.state(chatID)
	st.bufMu.Lock()
	defer st.bufMu.Unlock()
	return len(st.buffer) > 0
}

// UpdateDelays 线程安全热更新普通防抖延迟与强呼防抖延迟（无需重启，下一条入队消息即刻生效）。
func (q *DebounceQueue) UpdateDelays(normalDelay, forceDelay time.Duration) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.NormalDelay = normalDelay
	q.ForceDelay = forceDelay
	q.mu.Unlock()
}

func (q *DebounceQueue) getDelays() (normalDelay, forceDelay time.Duration) {
	q.mu.Lock()
	normalDelay = q.NormalDelay
	forceDelay = q.ForceDelay
	q.mu.Unlock()
	return
}

func maxNormalWaitFor(normalDelay time.Duration) time.Duration {
	if normalDelay <= 0 {
		return 0
	}
	if normalDelay >= 10*time.Second {
		return normalDelay + 15*time.Second
	}
	return normalDelay * 2
}

func maxForceWaitFor(forceDelay time.Duration) time.Duration {
	if forceDelay <= 0 {
		return 0
	}
	return forceDelay * 3
}

// Enqueue 入队一条消息并按批次性质启动/重置防抖定时器。
// 关键保证：
// 1. 第一条强呼消息（Called/forceReply=true）记下 pendingForce=true，走 ForceDelay（如 1.8s）；
// 2. 窗口内紧随其后的补充句（即使未重复叫名字）自动继承 forceReply=true 且维持短窗口合并成 1 轮，
//    绝不降级成 32s 也不拆成两轮；
// 3. 防无限延期（Starvation）：活跃群连续发言最多等到 maxWait（或满 12 条/强呼满 8 条）必定放行；
// 4. 破冰绝不吞噬缓冲里的真人消息：若缓冲非空则直接放弃本次破冰，不影响原定时器；
// 5. 拿到群锁消费缓冲瞬间清空 pendingForce，绝不泄漏到下一轮普通闲聊。
func (q *DebounceQueue) Enqueue(ctx context.Context, msg *IncomingMessage, chatID, mode string, debounce, forceReply, iceBreak bool) {
	st := q.state(chatID)
	st.bufMu.Lock()

	// 破冰专用防护：只要缓冲里已经有待处理消息，说明群里并不安静，立刻放弃破冰，绝不停掉用户消息定时器
	if iceBreak && msg == nil {
		if len(st.buffer) > 0 {
			st.bufMu.Unlock()
			return
		}
		st.bufMu.Unlock()
		go func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[Debounce] [%s] 破冰协程异常已恢复: %v\n%s", chatID, r, debug.Stack())
				}
			}()
			if ctx.Err() != nil {
				return
			}
			st.mu.Lock()
			defer st.mu.Unlock()
			st.bufMu.Lock()
			hasLive := len(st.buffer) > 0
			st.bufMu.Unlock()
			if hasLive {
				// 等锁期间来了真消息，安静退让，绝不吞掉 buffer
				return
			}
			if q.Handler != nil {
				taskCtx, cleanup, ok := q.beginInFlight(st, ctx)
				if !ok {
					return
				}
				defer cleanup()
				log.Printf("[Debounce] [%s] 触发破冰 | mode=%s", chatID, mode)
				q.Handler(taskCtx, chatID, mode, nil, false, true)
			}
		}()
		return
	}

	now := time.Now()
	hasMsg := msg != nil
	wasEmpty := len(st.buffer) == 0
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
		if wasEmpty && len(st.buffer) > 0 {
			st.firstAt = now
		}
	}
	if len(st.buffer) == 0 {
		st.pendingForce = false
		st.firstAt = time.Time{}
		st.firstForceAt = time.Time{}
	}

	effectiveForce := forceReply
	if forceReply {
		if !st.pendingForce {
			st.firstForceAt = now
		}
		st.pendingForce = true
		effectiveForce = true
	} else if len(st.buffer) > 0 && st.pendingForce {
		effectiveForce = true
	}

	normalDelay, forceDelay := q.getDelays()
	var delay time.Duration
	switch {
	case !debounce || iceBreak:
		delay = 0
	case effectiveForce:
		delay = forceDelay
		if normalDelay > 0 && delay > normalDelay {
			delay = normalDelay
		}
		if len(st.buffer) >= debounceMaxForceBatch {
			delay = 0
		} else if maxW := maxForceWaitFor(forceDelay); maxW > 0 && !st.firstForceAt.IsZero() {
			rem := maxW - now.Sub(st.firstForceAt)
			if rem <= 0 {
				delay = 0
			} else if rem < delay {
				delay = rem
			}
		}
	default:
		delay = normalDelay
		if len(st.buffer) >= debounceMaxNormalBatch {
			delay = 0
		} else if maxW := maxNormalWaitFor(normalDelay); maxW > 0 && !st.firstAt.IsZero() {
			rem := maxW - now.Sub(st.firstAt)
			if rem <= 0 {
				delay = 0
			} else if rem < delay {
				delay = rem
			}
		}
	}

	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	st.gen++
	myGen := st.gen

	run := func() {
		defer func() {
			if r := recover(); r != nil {
				// 防止单条异常消息导致整个定时协程崩溃，同时完整记录堆栈便于排查
				log.Printf("[Debounce] [%s] 批次处理异常已恢复: %v\n%s", chatID, r, debug.Stack())
			}
		}()
		if ctx.Err() != nil {
			return
		}
		st.mu.Lock()
		defer st.mu.Unlock()

		if q.Handler == nil {
			return
		}
		taskCtx, cleanup, ok := q.beginInFlight(st, ctx)
		if !ok {
			return
		}
		defer cleanup()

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
		st.firstAt = time.Time{}
		st.firstForceAt = time.Time{}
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

		log.Printf("[Debounce] [%s] 触发批次 | msgs=%d force=%v ice=%v mode=%s", chatID, len(batch), batchForce, iceBreak, mode)
		q.Handler(taskCtx, chatID, mode, batch, batchForce, iceBreak)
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
	st.firstAt = time.Time{}
	st.firstForceAt = time.Time{}
	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	st.gen++
	return out
}
