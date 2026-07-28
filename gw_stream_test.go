package main

import (
	"bufio"
	"strings"
	"sync"
	"testing"
	"time"
)

// 真实事件流的一小段样本 (来自 claude 2.1.220 的 -p --output-format stream-json)。
// 剪掉了 usage/signature 这类噪音字段, 结构与顺序保持原样。
const sampleStream = `{"type":"system","subtype":"init","session_id":"sess-abc","model":"claude-haiku-4-5","tools":["Read","Bash"]}
{"type":"system","subtype":"thinking_tokens","estimated_tokens":27,"session_id":"sess-abc"}
{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"I should read the file first."}]},"session_id":"sess-abc"}
{"type":"assistant","message":{"content":[{"type":"text","text":"Let me look at that file."}]},"session_id":"sess-abc"}
{"type":"rate_limit_event","rate_limit_info":{"status":"allowed"},"session_id":"sess-abc"}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/tmp/x.txt"}}]},"session_id":"sess-abc"}
{"type":"user","message":{"content":[{"tool_use_id":"t1","type":"tool_result","content":"1\thello from file"}]},"session_id":"sess-abc"}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t2","name":"Bash","input":{"command":"wc -l /tmp/x.txt","description":"count lines"}}]},"session_id":"sess-abc"}
{"type":"user","message":{"content":[{"tool_use_id":"t2","type":"tool_result","content":"boom: command not found","is_error":true}]},"session_id":"sess-abc"}
{"type":"assistant","message":{"content":[{"type":"text","text":"File says hello from within."}]},"session_id":"sess-abc"}
{"is_error":false,"num_turns":2,"session_id":"sess-abc","subtype":"success","result":"File says hello from within.","type":"result"}
`

func scanSample(t *testing.T, verbosity string) (gwTurn, []string) {
	t.Helper()
	var steps []string
	turn, err := scanStream(bufio.NewReader(strings.NewReader(sampleStream)), verbosity, func(s string) {
		steps = append(steps, s)
	})
	if err != nil {
		t.Fatal(err)
	}
	return turn, steps
}

func TestScanStreamFinalResult(t *testing.T) {
	turn, _ := scanSample(t, gwSteps)
	if turn.Reply != "File says hello from within." {
		t.Errorf("reply = %q", turn.Reply)
	}
	if turn.SessionID != "sess-abc" {
		t.Errorf("session id = %q, want sess-abc", turn.SessionID)
	}
	if turn.Turns != 2 {
		t.Errorf("turns = %d, want 2", turn.Turns)
	}
}

func TestScanStreamStepsVerbosity(t *testing.T) {
	_, steps := scanSample(t, gwSteps)
	all := strings.Join(steps, "\n")

	// 工具调用要看得见, 并且带上"在动什么"
	for _, want := range []string{"🔧 Read · /tmp/x.txt", "🔧 Bash · wc -l /tmp/x.txt"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
	// 中途叙述要发
	if !strings.Contains(all, "Let me look at that file.") {
		t.Errorf("intermediate commentary should be relayed:\n%s", all)
	}
	// steps 级别不发思考
	if strings.Contains(all, "💭") {
		t.Errorf("thinking must not leak at 'steps' verbosity:\n%s", all)
	}
	// 工具出错要提示
	if !strings.Contains(all, "⚠️") || !strings.Contains(all, "command not found") {
		t.Errorf("tool errors should be surfaced:\n%s", all)
	}
	// 成功的工具结果在 steps 级别不发
	if strings.Contains(all, "hello from file") {
		t.Errorf("successful tool results should stay hidden at 'steps':\n%s", all)
	}
}

// 最终答案由 result 事件单独发, 不能在过程里再发一遍
func TestScanStreamDoesNotDuplicateFinalAnswer(t *testing.T) {
	turn, steps := scanSample(t, gwSteps)
	for _, s := range steps {
		if strings.Contains(s, turn.Reply) {
			t.Errorf("final answer leaked into the progress stream: %q", s)
		}
	}
}

func TestScanStreamFullVerbosity(t *testing.T) {
	_, steps := scanSample(t, gwFull)
	all := strings.Join(steps, "\n")
	if !strings.Contains(all, "💭 I should read the file first.") {
		t.Errorf("full verbosity should relay thinking:\n%s", all)
	}
	if !strings.Contains(all, "hello from file") {
		t.Errorf("full verbosity should relay tool results:\n%s", all)
	}
}

// quiet: onStep 传 nil, 什么过程都不该产生
func TestScanStreamQuietEmitsNothing(t *testing.T) {
	turn, err := scanStream(bufio.NewReader(strings.NewReader(sampleStream)), gwQuiet, nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Reply == "" {
		t.Error("quiet mode should still produce the final answer")
	}
}

// 没有 result 事件时(比如进程被打断), 用助手正文兜底
func TestScanStreamFallsBackToAssistantText(t *testing.T) {
	partial := `{"type":"assistant","message":{"content":[{"type":"text","text":"partial answer"}]},"session_id":"s1"}
`
	turn, err := scanStream(bufio.NewReader(strings.NewReader(partial)), gwSteps, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if turn.Reply != "partial answer" {
		t.Errorf("reply = %q, want the assistant text as a fallback", turn.Reply)
	}
}

// 一行坏数据不该毁掉整轮
func TestScanStreamSkipsGarbageLines(t *testing.T) {
	s := "not json at all\n{oops\n" + sampleStream
	turn, err := scanStream(bufio.NewReader(strings.NewReader(s)), gwSteps, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if turn.Reply == "" {
		t.Error("garbage lines should be skipped, not fatal")
	}
}

func TestToolSummary(t *testing.T) {
	cases := []struct{ name, input, want string }{
		{"Bash", `{"command":"git status","description":"check"}`, "git status"},
		{"Read", `{"file_path":"/a/b.go","offset":10}`, "/a/b.go"},
		{"Grep", `{"pattern":"func main","path":"."}`, "func main"},
		{"WebSearch", `{"query":"golang testing"}`, "golang testing"},
		{"Task", `{"description":"find bugs","prompt":"long..."}`, "find bugs"},
		{"TodoWrite", `{"todos":[]}`, ""},          // 明确没有可展示字段
		{"MysteryTool", `{"path":"/x/y"}`, "/x/y"}, // 不认识的工具走兜底
		{"Read", `{}`, ""}, // 空入参
		{"Bash", `{"command":"` + strings.Repeat("x", 200) + `"}`, ""}, // 长命令要截断, 单独断言
	}
	for _, c := range cases[:len(cases)-1] {
		if got := toolSummary(c.name, []byte(c.input)); got != c.want {
			t.Errorf("toolSummary(%s, %s) = %q, want %q", c.name, c.input, got, c.want)
		}
	}
	long := toolSummary("Bash", []byte(`{"command":"`+strings.Repeat("x", 200)+`"}`))
	if len([]rune(long)) > 121 || !strings.HasSuffix(long, "…") {
		t.Errorf("long input should be truncated, got %d runes", len([]rune(long)))
	}
	// 多行命令要压成一行, 否则聊天里刷屏
	if got := toolSummary("Bash", []byte(`{"command":"line1\nline2"}`)); got != "line1 line2" {
		t.Errorf("multiline command = %q, want it flattened", got)
	}
}

func TestToolResultText(t *testing.T) {
	if got := toolResultText([]byte(`"plain string"`)); got != "plain string" {
		t.Errorf("string form = %q", got)
	}
	if got := toolResultText([]byte(`[{"type":"text","text":"a"},{"type":"text","text":"b"}]`)); got != "ab" {
		t.Errorf("array form = %q", got)
	}
	if got := toolResultText(nil); got != "" {
		t.Errorf("nil = %q", got)
	}
}

func TestNormVerbosity(t *testing.T) {
	for in, want := range map[string]string{
		"quiet": gwQuiet, "q": gwQuiet, "off": gwQuiet,
		"steps": gwSteps, "on": gwSteps, "STEPS": gwSteps,
		"full": gwFull, "cot": gwFull, "thinking": gwFull,
		"nonsense": "", "": "",
	} {
		if got := normVerbosity(in); got != want {
			t.Errorf("normVerbosity(%q) = %q, want %q", in, got, want)
		}
	}
	// 没设过 -> steps
	c := &gwCreds{}
	if c.verbosity() != gwSteps {
		t.Errorf("default verbosity = %q, want steps", c.verbosity())
	}
	c.Verbosity = "garbage" // 存了坏值也要退回默认, 不能瘫掉
	if c.verbosity() != gwSteps {
		t.Errorf("invalid stored verbosity should fall back to steps, got %q", c.verbosity())
	}
}

// ---------- 攒批 ----------

type recorder struct {
	mu   sync.Mutex
	msgs []string
}

func (r *recorder) send(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, s)
}

func (r *recorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.msgs...)
}

// 多条进度攒成一条发出去, 而不是一条一发 (平台会限流)
func TestStepBatcherGroupsAndFlushesOnStop(t *testing.T) {
	r := &recorder{}
	b := newStepBatcher(r.send, time.Hour) // 间隔设得很长, 只靠 stop 触发
	b.add("🔧 Read · a.go")
	b.add("🔧 Read · b.go")
	b.add("") // 空行忽略
	if got := r.all(); len(got) != 0 {
		t.Fatalf("nothing should be sent before the flush, got %v", got)
	}
	b.stop()
	got := r.all()
	if len(got) != 1 {
		t.Fatalf("expected one batched message, got %v", got)
	}
	if !strings.Contains(got[0], "a.go") || !strings.Contains(got[0], "b.go") {
		t.Errorf("batch lost lines: %q", got[0])
	}
}

// 攒太多就别等定时器了, 立刻发
func TestStepBatcherFlushesWhenLarge(t *testing.T) {
	r := &recorder{}
	b := newStepBatcher(r.send, time.Hour)
	defer b.stop()
	b.add(strings.Repeat("x", stepFlushBytes+1))
	if got := r.all(); len(got) != 1 {
		t.Errorf("a large batch should flush immediately, got %d messages", len(got))
	}
}

func TestStepBatcherFlushesOnTick(t *testing.T) {
	r := &recorder{}
	b := newStepBatcher(r.send, 50*time.Millisecond)
	defer b.stop()
	b.add("tick me")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(r.all()) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if len(r.all()) == 0 {
		t.Error("the ticker should have flushed the batch")
	}
}

// stop 之后不该再有东西发出来
func TestStepBatcherStopIsIdempotentlySafe(t *testing.T) {
	r := &recorder{}
	b := newStepBatcher(r.send, time.Hour)
	b.add("one")
	b.stop()
	n := len(r.all())
	if n != 1 {
		t.Fatalf("expected 1 message, got %d", n)
	}
	b.flush() // 空的, 不该再发
	if len(r.all()) != n {
		t.Error("flushing an empty batcher should send nothing")
	}
}
