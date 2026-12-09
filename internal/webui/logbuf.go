package webui

import (
	"bytes"
	"strings"
	"sync"
	"time"
)

// LogEntry 是单条控制台实时日志。
type LogEntry struct {
	Seq   int64  `json:"seq"`
	Time  string `json:"time"`
	Level string `json:"level"`
	Line  string `json:"line"`
}

// LogBroadcaster 捕获标准库 log 输出，维护环形历史并向 SSE 客户端实时广播。
type LogBroadcaster struct {
	mu      sync.Mutex
	maxSize int
	nextSeq int64
	entries []LogEntry
	subs    map[chan LogEntry]struct{}
	partial []byte
}

func NewLogBroadcaster(maxSize int) *LogBroadcaster {
	if maxSize <= 0 {
		maxSize = 800
	}
	return &LogBroadcaster{
		maxSize: maxSize,
		entries: make([]LogEntry, 0, maxSize),
		subs:    make(map[chan LogEntry]struct{}),
	}
}

func inferLogLevel(line string) string {
	upper := strings.ToUpper(line)
	switch {
	case strings.Contains(upper, "FATAL") || strings.Contains(upper, "ERROR") || strings.Contains(line, "失败") || strings.Contains(line, "异常"):
		return "error"
	case strings.Contains(upper, "WARN") || strings.Contains(line, "熔断") || strings.Contains(line, "降级") || strings.Contains(line, "超时"):
		return "warn"
	case strings.Contains(line, "[LLM]") || strings.Contains(line, "[StreamReply]"):
		return "llm"
	case strings.Contains(line, "[Maid]"):
		return "maid"
	default:
		return "info"
	}
}

// Write 实现 io.Writer，直接挂载到 log.SetOutput(io.MultiWriter(os.Stderr, broadcaster))。
func (b *LogBroadcaster) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.partial = append(b.partial, p...)
	var toBroadcast []LogEntry
	for {
		idx := bytes.IndexByte(b.partial, '\n')
		if idx < 0 {
			break
		}
		rawLine := strings.TrimRight(string(b.partial[:idx]), "\r")
		b.partial = b.partial[idx+1:]
		if strings.TrimSpace(rawLine) == "" {
			continue
		}
		b.nextSeq++
		entry := LogEntry{
			Seq:   b.nextSeq,
			Time:  time.Now().Format("15:04:05"),
			Level: inferLogLevel(rawLine),
			Line:  RedactSecrets(rawLine),
		}
		if len(b.entries) >= b.maxSize {
			copy(b.entries, b.entries[1:])
			b.entries[len(b.entries)-1] = entry
		} else {
			b.entries = append(b.entries, entry)
		}
		toBroadcast = append(toBroadcast, entry)
	}
	subs := make([]chan LogEntry, 0, len(b.subs))
	for ch := range b.subs {
		subs = append(subs, ch)
	}
	b.mu.Unlock()

	for _, entry := range toBroadcast {
		for _, ch := range subs {
			select {
			case ch <- entry:
			default:
			}
		}
	}
	return len(p), nil
}

func (b *LogBroadcaster) Recent(limit int) []LogEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	if limit <= 0 || limit > len(b.entries) {
		limit = len(b.entries)
	}
	start := len(b.entries) - limit
	out := make([]LogEntry, limit)
	copy(out, b.entries[start:])
	return out
}

func (b *LogBroadcaster) Subscribe() (chan LogEntry, func()) {
	ch := make(chan LogEntry, 64)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	unsub := func() {
		b.mu.Lock()
		delete(b.subs, ch)
		b.mu.Unlock()
	}
	return ch, unsub
}
