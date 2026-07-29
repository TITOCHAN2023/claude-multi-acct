package main

// 端到端: 真的编译出 cc2 二进制, 对着一个假的 Telegram Bot API 跑完整条链路 ——
// 登录 -> 硬门槛 -> 挂载 -> 拉起守护进程 -> 收消息 -> 调 claude -> 回消息 -> 会话没了自动收工。
//
// 这段机器最容易在重构时悄悄坏掉(而且坏了只有真连上 Telegram 才发现), 所以值得花这十几秒。
// go test -short 会跳过。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------- 假的 Telegram Bot API ----------

type tgSent struct{ Chat, Text string }

type fakeTG struct {
	mu      sync.Mutex
	updates []map[string]any
	sent    []tgSent
	nextID  int64
	polls   int // getUpdates 被调用的次数
	srv     *httptest.Server
}

func newFakeTG(t *testing.T) *fakeTG {
	t.Helper()
	f := &fakeTG{nextID: 1}
	mux := http.NewServeMux()
	mux.HandleFunc("/", f.handle)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// inject 模拟"用户在聊天里发了一条消息"
func (f *fakeTG) inject(chat int64, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, map[string]any{
		"update_id": f.nextID,
		"message": map[string]any{
			"text": text,
			"chat": map[string]any{"id": chat, "username": "tester"},
			"from": map[string]any{"id": chat, "username": "tester"},
		},
	})
	f.nextID++
}

func (f *fakeTG) pollCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.polls
}

func (f *fakeTG) sentTo(chat string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.sent {
		if s.Chat == chat {
			out = append(out, s.Text)
		}
	}
	return out
}

func (f *fakeTG) handle(w http.ResponseWriter, r *http.Request) {
	method := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
	r.ParseForm()
	reply := func(v any) {
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": v})
	}
	switch method {
	case "getMe":
		reply(map[string]any{"username": "cc2testbot", "first_name": "cc2"})
	case "getUpdates":
		f.mu.Lock()
		f.polls++
		f.mu.Unlock()
		offset, _ := strconv.ParseInt(r.FormValue("offset"), 10, 64)
		// 轻量长轮询: 最多等 1s, 免得客户端空转
		deadline := time.Now().Add(time.Second)
		for {
			f.mu.Lock()
			var out []map[string]any
			for _, u := range f.updates {
				if u["update_id"].(int64) >= offset {
					out = append(out, u)
				}
			}
			f.mu.Unlock()
			if len(out) > 0 || time.Now().After(deadline) {
				if out == nil {
					out = []map[string]any{}
				}
				reply(out)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	case "sendMessage":
		f.mu.Lock()
		f.sent = append(f.sent, tgSent{r.FormValue("chat_id"), r.FormValue("text")})
		n := len(f.sent)
		f.mu.Unlock()
		reply(map[string]any{"message_id": n})
	default:
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "description": "unknown " + method})
	}
}

// ---------- 测试脚手架 ----------

type e2e struct {
	t    *testing.T
	bin  string
	home string
	proj string
	tg   *fakeTG
	env  []string
}

func setupE2E(t *testing.T) *e2e {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping end-to-end test in -short mode")
	}
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "cc2")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building cc2 failed: %v\n%s", err, out)
	}

	// 假 claude: 带 -p 走 headless 回显; 否则装成交互式会话挂着不退
	stubDir := filepath.Join(tmp, "stub")
	os.MkdirAll(stubDir, 0o755)
	// 假 claude 吐的是真实形状的 stream-json: 先一条工具调用, 再最终结果
	stub := `#!/bin/sh
case " $* " in
  *" -p "*)
    last=""; for a in "$@"; do last="$a"; done
    printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/tmp/probe.txt"}}]},"session_id":"sid-1"}'
    printf '%s\n' "{\"type\":\"result\",\"result\":\"echo[$last] cwd=$(basename "$PWD") cfg=$(basename "${CLAUDE_CONFIG_DIR:-none}")\",\"session_id\":\"sid-1\"}"
    ;;
  *) echo "interactive stub"; sleep 120 ;;
esac
`
	if err := os.WriteFile(filepath.Join(stubDir, "claude"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}

	home := filepath.Join(tmp, "cma")
	proj := filepath.Join(tmp, "proj")
	os.MkdirAll(filepath.Join(home, "work2"), 0o755)
	os.MkdirAll(proj, 0o755)
	// cc2 记的挂载点用的是 os.Getwd(), 那是解析过符号链接的路径; 而 macOS 上
	// t.TempDir() 给的是 /var/... (指向 /private/var/...)。不在这里解析的话,
	// 拿 e.proj 去比对挂载点就永远对不上。
	if real, err := filepath.EvalSymlinks(proj); err == nil {
		proj = real
	}

	e := &e2e{t: t, bin: bin, home: home, proj: proj, tg: newFakeTG(t)}
	e.env = append(os.Environ(),
		"PATH="+stubDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CMA_HOME="+home,
		"CMA_NO_INIT=1",
		"CMA_TG_API="+e.tg.srv.URL,
		"CMA_GW_STEP_INTERVAL=1",
	)
	t.Cleanup(func() { e.run("gw", "stop", "tg") }) // 别把守护进程漏在外面
	t.Cleanup(func() {
		if t.Failed() { // 失败时把守护进程日志带出来, 否则完全看不见它在干嘛
			t.Logf("--- gateway daemon log ---\n%s", e.daemonLog())
		}
	})
	return e
}

func (e *e2e) run(args ...string) (string, error) {
	cmd := exec.Command(e.bin, args...)
	cmd.Env = e.env
	cmd.Dir = e.proj
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (e *e2e) mustRun(args ...string) string {
	e.t.Helper()
	out, err := e.run(args...)
	if err != nil {
		e.t.Fatalf("cc2 %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// waitFor 每 100ms 试一次, 直到 cond 为真或超时
func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// waitPolling 等到守护进程真正进入轮询循环。
// 它启动时会先空拉一次把积压消息丢掉, 在那之前注入的消息会被当成积压扔掉,
// 所以必须等到第二次 getUpdates 才能开始注入。
func (e *e2e) waitPolling(d time.Duration) {
	e.t.Helper()
	waitFor(e.t, "the gateway daemon to come up", d, func() bool {
		return e.daemonPid() > 0 && processAlive(e.daemonPid())
	})
	waitFor(e.t, "the daemon to start polling", d, func() bool {
		return e.tg.pollCount() >= 2
	})
}

func (e *e2e) daemonPid() int {
	b, err := os.ReadFile(filepath.Join(e.home, ".gateways", "tg.pid"))
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

func (e *e2e) daemonLog() string {
	b, _ := os.ReadFile(filepath.Join(e.home, ".gateways", "tg.log"))
	return string(b)
}

// ---------- 测试 ----------

// 没登录的网关必须挡住启动, 而且不能悄悄降级成"没接上就跑"
func TestE2ERefusesToStartWithoutLogin(t *testing.T) {
	e := setupE2E(t)
	out, err := e.run("work2", "tg")
	if err == nil {
		t.Fatalf("expected a non-zero exit, got:\n%s", out)
	}
	if !strings.Contains(out, "gw login tg") {
		t.Errorf("error should point at the login command, got:\n%s", out)
	}
	if strings.Contains(out, "interactive stub") {
		t.Error("claude must NOT be launched when the gateway is unusable")
	}
}

// 白名单为空同样挡住 —— 网关能跑命令, 没人被授权就没有意义
func TestE2ERefusesEmptyAllowlist(t *testing.T) {
	e := setupE2E(t)
	e.mustRun("gw", "login", "tg", "--token", "123:TEST", "--no-pair")
	out, err := e.run("work2", "tg")
	if err == nil {
		t.Fatalf("expected a non-zero exit, got:\n%s", out)
	}
	if !strings.Contains(out, "gw allow") {
		t.Errorf("error should point at the allow command, got:\n%s", out)
	}
}

// 完整链路
func TestE2EFullRoundTrip(t *testing.T) {
	e := setupE2E(t)

	out := e.mustRun("gw", "login", "tg", "--token", "123:TEST", "--allow", "555")
	if !strings.Contains(out, "@cc2testbot") {
		t.Fatalf("login should live-verify against the platform, got:\n%s", out)
	}

	// 启动一个带网关的会话; 假 claude 会挂住, 模拟真实的交互式 session
	launch := exec.Command(e.bin, "work2", "tg")
	launch.Env, launch.Dir = e.env, e.proj
	if err := launch.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if launch.Process != nil {
			launch.Process.Kill()
			launch.Wait()
		}
	}()

	e.waitPolling(20 * time.Second)

	// 聊天里发一条 -> 应该在正确的账号与目录下跑 claude, 再把回复发回来
	e.tg.inject(555, "hello world")
	waitFor(t, "a reply in the chat", 30*time.Second, func() bool {
		return len(e.tg.sentTo("555")) > 0
	})
	got := strings.Join(e.tg.sentTo("555"), "")
	if !strings.Contains(got, "echo[hello world]") {
		t.Errorf("prompt did not reach claude: %q", got)
	}
	if !strings.Contains(got, "cwd=proj") {
		t.Errorf("claude should run in the attached session's dir, got %q", got)
	}
	if !strings.Contains(got, "cfg=work2") {
		t.Errorf("claude should run under the attached account, got %q", got)
	}
	// 过程也要转发, 否则手机那头只能干等着不知道它在干嘛
	if !strings.Contains(got, "🔧 Read") {
		t.Errorf("tool calls should be relayed to the chat, got %q", got)
	}

	// 不在白名单里的 chat 一个字都不该收到
	e.tg.inject(999, "rm -rf /")
	waitFor(t, "the unauthorized message to be processed", 20*time.Second, func() bool {
		return strings.Contains(e.daemonLog(), "unauthorized chat 999")
	})
	if got := e.tg.sentTo("999"); len(got) > 0 {
		t.Errorf("unauthorized chat got replies: %v", got)
	}

	// 控制命令自己消费掉, 不该被当成提示词
	e.tg.inject(555, "/whoami")
	waitFor(t, "the /whoami reply", 20*time.Second, func() bool {
		return strings.Contains(strings.Join(e.tg.sentTo("555"), ""), "chat id: 555")
	})
	if strings.Contains(strings.Join(e.tg.sentTo("555"), ""), "echo[/whoami]") {
		t.Error("/whoami should be handled by the gateway, not forwarded to claude")
	}

	// 会话结束 -> 守护进程自己收工, 不留孤儿进程
	pid := e.daemonPid()
	launch.Process.Kill()
	launch.Wait()
	waitFor(t, "the daemon to exit on its own", 60*time.Second, func() bool {
		return !processAlive(pid)
	})
	if !strings.Contains(e.daemonLog(), "no live cc2 session left") {
		t.Errorf("daemon should log why it exited, log:\n%s", e.daemonLog())
	}
}

// 一个网关同时只服务一个绑定: 第二个会话必须被拒, 且不能把第一个挤掉
func TestE2ESecondSessionIsRefused(t *testing.T) {
	e := setupE2E(t)
	e.mustRun("gw", "login", "tg", "--token", "123:TEST", "--allow", "555")

	first := exec.Command(e.bin, "work2", "tg")
	first.Env, first.Dir = e.env, e.proj
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		first.Process.Kill()
		first.Wait()
	}()
	e.waitPolling(20 * time.Second)

	// 换个目录再起一个 —— 应该直接失败, 并说清楚被谁占着
	other := filepath.Join(e.proj, "other")
	os.MkdirAll(other, 0o755)
	cmd := exec.Command(e.bin, "work2", "tg")
	cmd.Env, cmd.Dir = e.env, other
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("the second session should have been refused, got:\n%s", out)
	}
	if !strings.Contains(string(out), e.proj) {
		t.Errorf("refusal should name the existing binding, got:\n%s", out)
	}
	if strings.Contains(string(out), "interactive stub") {
		t.Error("claude must not be launched when the gateway is already bound")
	}

	// 第一个会话还得好好的
	var list []gwAttach
	b, rerr := os.ReadFile(filepath.Join(e.home, ".gateways", "tg.attach.json"))
	if rerr != nil || json.Unmarshal(b, &list) != nil {
		t.Fatal("cannot read attachments")
	}
	if len(list) != 1 || list[0].Cwd != e.proj {
		t.Errorf("the original binding should be untouched, got %+v", list)
	}

	// 而且它仍然能收消息
	e.tg.inject(555, "/targets")
	waitFor(t, "the /targets reply", 20*time.Second, func() bool {
		return strings.Contains(strings.Join(e.tg.sentTo("555"), ""), e.proj)
	})
}
