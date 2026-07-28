// 把 claude 的 stream-json 事件流翻译成聊天里能看的"过程"。
//
// 只回最终答案的话, 手机那头看到的就是几分钟的空白然后突然一大段 —— 不知道它在干嘛、
// 卡住了没有、要不要打断。所以这里跟着 `claude -p --output-format stream-json` 的事件走,
// 把思考、工具调用、中途叙述都转出去, 和终端里看到的基本一致。
//
// 聊天平台都有频率限制, 所以进度不是来一条发一条, 而是攒一小批再发 (见 stepBatcher)。
package main

import (
	"bufio"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------- 详细程度 ----------

const (
	gwQuiet = "quiet" // 只发最终答案
	gwSteps = "steps" // + 工具调用与中途叙述 (默认)
	gwFull  = "full"  // + 思考过程与工具结果摘要
)

func normVerbosity(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "quiet", "q", "off", "result":
		return gwQuiet
	case "steps", "s", "on", "tools":
		return gwSteps
	case "full", "f", "all", "thinking", "cot":
		return gwFull
	}
	return ""
}

// 进度攒批的间隔; 太密会被平台限流
func gwStepInterval() time.Duration {
	if v := os.Getenv("CMA_GW_STEP_INTERVAL"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSuffix(v, "s")); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 4 * time.Second
}

// ---------- 进度攒批 ----------

const stepFlushBytes = 1400 // 攒够这么多就别等了, 直接发

type stepBatcher struct {
	mu     sync.Mutex
	buf    []string
	n      int
	send   func(string)
	stopCh chan struct{}
	done   chan struct{}
}

func newStepBatcher(send func(string), interval time.Duration) *stepBatcher {
	b := &stepBatcher{send: send, stopCh: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(b.done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-b.stopCh:
				return
			case <-t.C:
				b.flush()
			}
		}
	}()
	return b
}

func (b *stepBatcher) add(line string) {
	if line == "" {
		return
	}
	b.mu.Lock()
	b.buf = append(b.buf, line)
	b.n += len(line)
	over := b.n >= stepFlushBytes
	b.mu.Unlock()
	if over {
		b.flush()
	}
}

func (b *stepBatcher) flush() {
	b.mu.Lock()
	if len(b.buf) == 0 {
		b.mu.Unlock()
		return
	}
	out := strings.Join(b.buf, "\n")
	b.buf, b.n = nil, 0
	b.mu.Unlock()
	b.send(out)
}

// stop 关掉定时器并把剩下的发完
func (b *stepBatcher) stop() {
	close(b.stopCh)
	<-b.done
	b.flush()
}

// ---------- 事件解析 ----------

type streamBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Thinking string          `json:"thinking"`
	Name     string          `json:"name"`
	Input    json.RawMessage `json:"input"`
	Content  json.RawMessage `json:"content"` // tool_result 的内容, 可能是字符串或数组
	IsError  bool            `json:"is_error"`
}

type streamEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Message struct {
		Content []streamBlock `json:"content"`
	} `json:"message"`
	SessionID string `json:"session_id"`
	Model     string `json:"model"`
	Result    string `json:"result"`
	IsError   bool   `json:"is_error"`
	NumTurns  int    `json:"num_turns"`
}

// 每个工具挑一个最能说明"它在干嘛"的字段
var toolKeyField = map[string][]string{
	"Bash":         {"command"},
	"Read":         {"file_path"},
	"Write":        {"file_path"},
	"Edit":         {"file_path"},
	"NotebookEdit": {"notebook_path", "file_path"},
	"Glob":         {"pattern"},
	"Grep":         {"pattern"},
	"Task":         {"description"},
	"Agent":        {"description"},
	"WebFetch":     {"url"},
	"WebSearch":    {"query"},
	"Skill":        {"skill"},
	"TodoWrite":    {},
}

// toolSummary 把工具入参压成一行
func toolSummary(name string, input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(input, &m) != nil {
		return ""
	}
	fields, known := toolKeyField[name]
	if !known { // 不认识的工具: 挑第一个像样的字符串字段
		for _, k := range []string{"command", "file_path", "path", "pattern", "query", "url", "description", "prompt"} {
			fields = append(fields, k)
		}
	}
	for _, f := range fields {
		if s, ok := m[f].(string); ok && s != "" {
			return flatten(shorten(s, 120))
		}
	}
	return ""
}

// flatten 把多行压成一行 (不截断; sessions.go 的 oneLine 会截到 32 字, 这里不合用)
func flatten(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " ")), " ")
}

func shorten(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

// tool_result 的 content 可能是字符串, 也可能是 [{type:text,text:...}]
func toolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var arr []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &arr) == nil {
		var b strings.Builder
		for _, p := range arr {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return ""
}

// renderEvent 把一条事件翻译成要发到聊天里的文本。
//
// 分两类:
//
//	now   —— 工具调用/思考/工具结果, 立刻发, 越及时越有用
//	later —— 助手正文。它可能是"中途叙述"(该发), 也可能是"最终答案"
//	         (会由 result 事件另外发一次, 再发就重了)。分不清, 所以先扣着,
//	         等到下一条 now 出现才确认它只是中途叙述。扫完还扣着的就丢掉。
func renderEvent(ev streamEvent, verbosity string) (now, later []string) {
	switch ev.Type {
	case "assistant":
		for _, b := range ev.Message.Content {
			switch b.Type {
			case "text":
				if t := strings.TrimSpace(b.Text); t != "" {
					later = append(later, t)
				}
			case "thinking":
				if verbosity == gwFull {
					if t := strings.TrimSpace(b.Thinking); t != "" {
						now = append(now, "💭 "+shorten(t, 600))
					}
				}
			case "tool_use":
				line := "🔧 " + b.Name
				if s := toolSummary(b.Name, b.Input); s != "" {
					line += " · " + s
				}
				now = append(now, line)
			}
		}

	case "user": // 工具结果回灌
		for _, b := range ev.Message.Content {
			if b.Type != "tool_result" {
				continue
			}
			txt := strings.TrimSpace(toolResultText(b.Content))
			switch {
			case b.IsError:
				now = append(now, "   ↳ ⚠️ "+flatten(shorten(txt, 200)))
			case verbosity == gwFull && txt != "":
				now = append(now, "   ↳ "+flatten(shorten(txt, 200)))
			}
		}
	}
	return now, later
}

// ---------- 跑一轮 ----------

type gwTurn struct {
	Reply     string
	SessionID string
	Turns     int
}

// scanStream 逐行读 claude 的 stream-json, 边读边把可展示的东西交给 onStep。
// 返回最终答案与 session id。
func scanStream(r *bufio.Reader, verbosity string, onStep func(string)) (gwTurn, error) {
	var turn gwTurn
	var texts []string   // 兜底: 万一没有 result 事件, 用助手文本拼一个
	var pending []string // 扣着的助手正文, 见 renderEvent
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 256*1024), 16*1024*1024) // 工具结果可能很大
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] != '{' {
			continue
		}
		var ev streamEvent
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue // 不认识的行直接跳过, 不能因为一行坏数据毁掉整轮
		}
		if ev.SessionID != "" {
			turn.SessionID = ev.SessionID
		}
		switch ev.Type {
		case "result":
			turn.Reply = ev.Result
			turn.Turns = ev.NumTurns
			if ev.IsError && turn.Reply == "" {
				turn.Reply = L("(claude reported an error)", "(claude 报错了)")
			}
			continue
		case "system", "rate_limit_event":
			continue // init / thinking_tokens 之类的噪音
		}
		for _, b := range ev.Message.Content {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				texts = append(texts, strings.TrimSpace(b.Text))
			}
		}
		if onStep == nil {
			continue
		}
		now, later := renderEvent(ev, verbosity)
		if len(now) > 0 {
			// 有新动作了 -> 之前扣着的正文确定只是中途叙述, 放出去
			if len(pending) > 0 {
				onStep(strings.Join(pending, "\n"))
				pending = nil
			}
			onStep(strings.Join(now, "\n"))
		}
		pending = append(pending, later...)
	}
	if err := sc.Err(); err != nil {
		return turn, err
	}
	if turn.Reply == "" && len(texts) > 0 {
		turn.Reply = strings.Join(texts, "\n\n")
	}
	return turn, nil
}
