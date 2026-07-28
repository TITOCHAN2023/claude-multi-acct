package main

import (
	"bufio"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// 一个肯定不存在的 pid, 用来伪造"已经退出的会话"
const deadPid = 1 << 30

// ---------- 参数拆分 ----------

func TestSplitGateways(t *testing.T) {
	cases := []struct {
		in    []string
		kinds []string
		rest  []string
	}{
		{nil, nil, []string{}},
		{[]string{"tg"}, []string{"tg"}, []string{}},
		{[]string{"telegram", "--resume"}, []string{"tg"}, []string{"--resume"}},
		{[]string{"tg", "feishu", "lark", "-c"}, []string{"tg", "feishu"}, []string{"-c"}},
		{[]string{"wa", "whatsapp"}, []string{"ws"}, []string{}},
		// 只吃开头的; 后面出现的同名 token 原样透传给 claude
		{[]string{"--resume", "tg"}, nil, []string{"--resume", "tg"}},
		{[]string{"-p", "hello"}, nil, []string{"-p", "hello"}},
	}
	// nil 与空切片在这里等价, 只看内容
	sameSlice := func(a, b []string) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}
	for _, c := range cases {
		kinds, rest := splitGateways(c.in)
		if !sameSlice(kinds, c.kinds) || !sameSlice(rest, c.rest) {
			t.Errorf("splitGateways(%v) = %v, %v; want %v, %v", c.in, kinds, rest, c.kinds, c.rest)
		}
	}
}

func TestGwKindOf(t *testing.T) {
	for alias, want := range map[string]string{
		"tg": "tg", "TG": "tg", "telegram": "tg",
		"ws": "ws", "wa": "ws", "WhatsApp": "ws",
		"feishu": "feishu", "lark": "feishu", "fs": "feishu",
		"nope": "", "": "",
	} {
		if got := gwKindOf(alias); got != want {
			t.Errorf("gwKindOf(%q) = %q, want %q", alias, got, want)
		}
	}
}

// 网关别名不能被拿去当账号名, 否则 `cc2 <账号> tg` 有歧义
func TestGatewayAliasesAreReserved(t *testing.T) {
	for alias := range gwAliases {
		if err := validName(alias); err == nil {
			t.Errorf("account name %q should be reserved", alias)
		}
	}
	for _, v := range []string{"gw", "gateway"} {
		if err := validName(v); err == nil {
			t.Errorf("account name %q should be reserved", v)
		}
	}
}

// ---------- 凭证 ----------

func TestCredsAllowlist(t *testing.T) {
	c := &gwCreds{Kind: "tg"}
	if c.allows("1") {
		t.Fatal("empty allowlist should allow nobody")
	}
	c.allow("1")
	c.allow("1") // 幂等
	c.allow("")  // 空 id 不入名单
	if len(c.Allowed) != 1 || !c.allows("1") {
		t.Fatalf("allowlist = %v, want [1]", c.Allowed)
	}
}

func TestCredsRoundTripAndPerms(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	c := &gwCreds{Kind: "tg", Label: "@bot", Allowed: []string{"42"}}
	c.setField("token", "s3cret")
	if err := saveCreds(c); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(gwCredPath("tg"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 { // 里面是 bot token, 不能让别人读
		t.Errorf("creds perm = %o, want 600", fi.Mode().Perm())
	}
	got, err := loadCreds("tg")
	if err != nil {
		t.Fatal(err)
	}
	if got.field("token") != "s3cret" || got.Label != "@bot" || !got.allows("42") {
		t.Errorf("round-trip mismatch: %+v", got)
	}
	if _, err := loadCreds("feishu"); err == nil {
		t.Error("loadCreds on a missing gateway should fail")
	}
}

// ---------- 挂载点 ----------

func TestAttachLifecycle(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	live := gwAttach{Account: "a", Cwd: "/tmp/a", Pid: os.Getpid()}
	dead := gwAttach{Account: "b", Cwd: "/tmp/b", Pid: deadPid}

	if err := claimAttach("tg", live); err != nil {
		t.Fatal(err)
	}
	// 死掉的挂载点不算占用, 新的应该能顶上来
	writeAttach("tg", []gwAttach{dead})
	if err := claimAttach("tg", live); err != nil {
		t.Fatalf("a dead attachment must not block a new binding: %v", err)
	}
	got := pruneAttach("tg")
	if len(got) != 1 || got[0].Account != "a" {
		t.Fatalf("pruneAttach = %+v, want only the live one", got)
	}
	// 同一个挂载点重新注册不算冲突
	if err := claimAttach("tg", live); err != nil {
		t.Errorf("re-registering the same attachment should be fine: %v", err)
	}
}

// 一个网关同时只服务一个绑定 —— 多个的话"消息该进哪个会话"就没有答案了
func TestClaimAttachIsExclusive(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	first := gwAttach{Account: "a", Cwd: "/tmp/a", Pid: os.Getpid()}
	if err := claimAttach("tg", first); err != nil {
		t.Fatal(err)
	}

	// 另一个目录 / 另一个账号 / 后台挂载, 一律拒绝
	for _, other := range []gwAttach{
		{Account: "a", Cwd: "/tmp/other", Pid: os.Getppid()},
		{Account: "b", Cwd: "/tmp/a", Pid: os.Getppid()},
		{Account: "b", Cwd: "/tmp/b", Detached: true},
	} {
		err := claimAttach("tg", other)
		if err == nil {
			t.Errorf("%+v should have been refused", other)
			continue
		}
		// 报错要说清楚占着的是谁, 否则用户不知道去关什么
		if !strings.Contains(err.Error(), "/tmp/a") {
			t.Errorf("error should name the existing binding, got: %v", err)
		}
	}
	if got := liveAttach("tg"); len(got) != 1 {
		t.Errorf("still expected exactly one binding, got %d", len(got))
	}
}

// 后台绑定被占用时, 提示要给出放掉它的办法
func TestClaimAttachHintsHowToRelease(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	claimAttach("tg", gwAttach{Account: "a", Cwd: "/tmp/bg", Detached: true})
	err := claimAttach("tg", gwAttach{Account: "a", Cwd: "/tmp/x", Pid: os.Getpid()})
	if err == nil {
		t.Fatal("expected a refusal")
	}
	if !strings.Contains(err.Error(), "gw down tg") {
		t.Errorf("a background binding should be released with gw down, got: %v", err)
	}
}

func TestAttachKeyDistinguishesAccountAndDir(t *testing.T) {
	a := gwAttach{Account: "x", Cwd: "/p/one"}
	b := gwAttach{Account: "x", Cwd: "/p/two"}
	c := gwAttach{Account: "y", Cwd: "/p/one"}
	if a.key() == b.key() || a.key() == c.key() {
		t.Errorf("keys should differ: %q %q %q", a.key(), b.key(), c.key())
	}
}

// ---------- 硬门槛 ----------

func TestPreflightRejectsUnloggedAndEmptyAllowlist(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())

	if _, err := gwPreflight([]string{"tg"}); err == nil {
		t.Error("preflight should fail when the gateway is not logged in")
	} else if !strings.Contains(err.Error(), "gw login") {
		t.Errorf("error should tell the user how to log in, got: %v", err)
	}
	// 有凭证但白名单为空 -> 仍然拒绝 (没人能用它)
	saveCreds(&gwCreds{Kind: "ws", Label: "+1"})
	if _, err := gwPreflight([]string{"ws"}); err == nil {
		t.Error("preflight should fail on an empty allowlist")
	}
	if _, err := gwPreflight([]string{"nope"}); err == nil {
		t.Error("preflight should fail on an unknown gateway")
	}
}

// ---------- 桥接到 claude ----------

// 装一个假的 claude 到 PATH 最前面, body 是 sh 脚本内容
func stubClaude(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "claude")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func TestGwAskSuccess(t *testing.T) {
	dir := stubClaude(t, `printf '{"type":"result","result":"pong","session_id":"sid-42"}'`)
	reply, sid, err := gwAsk(gwAttach{Cwd: dir}, "", "ping", gwSteps, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if reply != "pong" {
		t.Errorf("reply = %q, want pong", reply)
	}
	if sid != "sid-42" { // 以 claude 返回的 session_id 为准
		t.Errorf("session id = %q, want sid-42", sid)
	}
}

// 首轮不带 --resume 而是 --session-id; 后续轮才 --resume
func TestGwAskSessionFlags(t *testing.T) {
	dir := stubClaude(t, `echo "$@" > "$CC2_ARGS_FILE"; printf '{"type":"result","result":"ok","session_id":"s1"}'`)
	argsFile := filepath.Join(dir, "args")
	t.Setenv("CC2_ARGS_FILE", argsFile)

	if _, _, err := gwAsk(gwAttach{Cwd: dir}, "", "hi", gwSteps, "", nil); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(first), "--session-id") || strings.Contains(string(first), "--resume") {
		t.Errorf("first turn args = %q, want --session-id and no --resume", first)
	}

	if _, _, err := gwAsk(gwAttach{Cwd: dir}, "s1", "hi again", gwSteps, "", nil); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(second), "--resume s1") {
		t.Errorf("second turn args = %q, want --resume s1", second)
	}
	// headless 绝不能带 --remote-control (那是交互式的开关)
	if strings.Contains(string(second), "--remote-control") {
		t.Error("gateway must not pass --remote-control to headless claude")
	}
}

// skip 开关要传给 headless, rc 开关不能传
func TestGwClaudeFlagsHonoursSkipNotRC(t *testing.T) {
	dir := t.TempDir()
	if got := gwClaudeFlags(dir); len(got) != 0 {
		t.Errorf("no flag files -> %v, want empty", got)
	}
	os.WriteFile(flagFileSkip(dir), nil, 0o644)
	os.WriteFile(flagFileRC(dir), nil, 0o644)
	got := gwClaudeFlags(dir)
	if !reflect.DeepEqual(got, []string{"--dangerously-skip-permissions"}) {
		t.Errorf("flags = %v, want only --dangerously-skip-permissions", got)
	}
}

func TestGwAskFailureSurfacesStderr(t *testing.T) {
	dir := stubClaude(t, `echo "boom: not authenticated" >&2; exit 1`)
	_, _, err := gwAsk(gwAttach{Cwd: dir}, "", "ping", gwSteps, "", nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("error should carry claude's stderr, got: %v", err)
	}
}

func TestGwAskRunsInAttachDirWithConfigDir(t *testing.T) {
	stubClaude(t, `printf '{"type":"result","result":"'"$PWD|${CLAUDE_CONFIG_DIR:-none}"'","session_id":"s"}'`)
	work := t.TempDir()
	reply, _, err := gwAsk(gwAttach{Cwd: work, ConfigDir: "/acct/x"}, "", "p", gwSteps, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// macOS 会把 /var 解析成 /private/var, 只比对后缀
	if !strings.HasSuffix(reply, "|/acct/x") || !strings.Contains(reply, filepath.Base(work)) {
		t.Errorf("reply = %q, want cwd=%s and CLAUDE_CONFIG_DIR=/acct/x", reply, work)
	}
}

// 默认账号: 不设 CLAUDE_CONFIG_DIR
func TestGwAskDefaultAccountLeavesConfigDirUnset(t *testing.T) {
	dir := stubClaude(t, `printf '{"type":"result","result":"'"${CLAUDE_CONFIG_DIR:-none}"'","session_id":"s"}'`)
	t.Setenv("CLAUDE_CONFIG_DIR", "/should/be/stripped")
	reply, _, err := gwAsk(gwAttach{Cwd: dir, ConfigDir: ""}, "", "p", gwSteps, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if reply != "none" {
		t.Errorf("CLAUDE_CONFIG_DIR = %q, want unset", reply)
	}
}

// ---------- 守护进程消息处理 ----------

type fakeSend struct{ chat, text string }

type fakeProvider struct {
	mu   sync.Mutex
	sent []fakeSend
}

func (f *fakeProvider) Name() string { return "Fake" }
func (f *fakeProvider) MaxLen() int  { return 10 } // 故意很小, 用来验证分片
func (f *fakeProvider) Login(*gwCreds, map[string]string, *bufio.Reader) error {
	return nil
}
func (f *fakeProvider) Verify(*gwCreds) (string, error)              { return "fake", nil }
func (f *fakeProvider) Pair(*gwCreds, time.Duration) (string, error) { return "", errGwNoPair }
func (f *fakeProvider) Run(context.Context, *gwCreds, func(gwMsg)) error {
	return nil
}
func (f *fakeProvider) SendFile(_ *gwCreds, chat, path, caption string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, fakeSend{chat, "[file] " + path})
	return nil
}

func (f *fakeProvider) Send(_ *gwCreds, chat, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, fakeSend{chat, text})
	return nil
}

// all 返回每一次 Send 调用 (长回复会被切成多次)
func (f *fakeProvider) all() []fakeSend {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeSend(nil), f.sent...)
}

// text 把所有分片拼回完整回复, 便于断言内容
func (f *fakeProvider) text() string {
	var b strings.Builder
	for _, s := range f.all() {
		b.WriteString(s.text)
	}
	return b.String()
}

func newTestDaemon(t *testing.T, c *gwCreds) (*gwDaemon, *fakeProvider) {
	t.Helper()
	p := &fakeProvider{}
	return &gwDaemon{kind: "tg", prov: p, creds: c, state: loadGwState("tg")}, p
}

func TestHandleRejectsUnauthorizedChat(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	dir := stubClaude(t, `printf '{"type":"result","result":"SHOULD NOT RUN","session_id":"s"}'`)
	claimAttach("tg", gwAttach{Account: "a", Cwd: dir, Pid: os.Getpid()})

	d, p := newTestDaemon(t, &gwCreds{Kind: "tg", Allowed: []string{"trusted"}})
	d.handle(gwMsg{ChatID: "stranger", Text: "rm -rf /"})
	if got := p.all(); len(got) != 0 {
		t.Errorf("unauthorized chat got a reply: %v", got)
	}
}

func TestHandlePrefixGate(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	dir := stubClaude(t, `printf '{"type":"result","result":"ran","session_id":"s"}'`)
	claimAttach("tg", gwAttach{Account: "a", Cwd: dir, Pid: os.Getpid()})

	d, p := newTestDaemon(t, &gwCreds{Kind: "tg", Allowed: []string{"me"}, Prefix: "cc"})
	d.handle(gwMsg{ChatID: "me", Text: "just a personal note"})
	if got := p.all(); len(got) != 0 {
		t.Fatalf("message without the prefix should be ignored, got %v", got)
	}
	d.handle(gwMsg{ChatID: "me", Text: "cc do the thing"})
	if got := p.all(); len(got) == 0 {
		t.Fatal("prefixed message should reach claude")
	}
}

func TestHandleWithNoLiveSessionTellsUser(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	d, p := newTestDaemon(t, &gwCreds{Kind: "tg", Allowed: []string{"me"}})
	d.handle(gwMsg{ChatID: "me", Text: "hello"})
	got := p.text()
	if !strings.Contains(got, "cc2") {
		t.Errorf("should explain how to start a session, got %q", got)
	}
}

func TestHandleRoutesToClaudeAndRemembersSession(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	dir := stubClaude(t, `printf '{"type":"result","result":"hi there","session_id":"sid-9"}'`)
	claimAttach("tg", gwAttach{Account: "acct", Cwd: dir, Pid: os.Getpid()})

	d, p := newTestDaemon(t, &gwCreds{Kind: "tg", Allowed: []string{"me"}})
	d.handle(gwMsg{ChatID: "me", Text: "hello"})

	if got := p.text(); !strings.Contains(got, "hi there") {
		t.Errorf("reply not delivered: %q", got)
	}
	at, ok := d.target()
	if !ok {
		t.Fatal("expected a live target")
	}
	if sid := d.state.Sessions[d.sessKey("me", at)]; sid != "sid-9" {
		t.Errorf("stored session = %q, want sid-9", sid)
	}
}

func TestCommandsTargetsAndNew(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	dir := stubClaude(t, `printf '{"type":"result","result":"ok","session_id":"sid-1"}'`)
	claimAttach("tg", gwAttach{Account: "one", Cwd: dir, Pid: os.Getpid()})
	d, p := newTestDaemon(t, &gwCreds{Kind: "tg", Allowed: []string{"me"}})

	d.handle(gwMsg{ChatID: "me", Text: "/targets"})
	if got := p.text(); !strings.Contains(got, "one") || !strings.Contains(got, dir) {
		t.Errorf("/targets should name the binding, got %q", got)
	}

	// /new 清掉该 chat 在当前绑定上的会话
	d.handle(gwMsg{ChatID: "me", Text: "talk"})
	at, _ := d.target()
	if d.state.Sessions[d.sessKey("me", at)] == "" {
		t.Fatal("expected a session to be recorded")
	}
	d.handle(gwMsg{ChatID: "me", Text: "/new"})
	if d.state.Sessions[d.sessKey("me", at)] != "" {
		t.Error("/new should clear the stored session")
	}
}

// 不认识的 /xxx 要原样交给 claude —— claude 自己有斜杠命令
func TestUnknownSlashCommandGoesToClaude(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	dir := stubClaude(t, `printf '{"type":"result","result":"claude saw it","session_id":"s"}'`)
	claimAttach("tg", gwAttach{Account: "a", Cwd: dir, Pid: os.Getpid()})
	d, p := newTestDaemon(t, &gwCreds{Kind: "tg", Allowed: []string{"me"}})
	d.handle(gwMsg{ChatID: "me", Text: "/compact"})
	if got := p.text(); !strings.Contains(got, "claude saw it") {
		t.Errorf("unknown slash command should reach claude, got %q", got)
	}
}

// 超长回复要按平台上限切片发送
func TestSendChunksLongText(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	d, p := newTestDaemon(t, &gwCreds{Kind: "tg", Allowed: []string{"me"}})
	d.send("me", strings.Repeat("x", 25)) // MaxLen=10 -> 3 片
	if got := p.all(); len(got) != 3 {
		t.Errorf("chunks = %d, want 3 (%v)", len(got), got)
	}
}

func TestSendEmptyTextStillSendsSomething(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	d, p := newTestDaemon(t, &gwCreds{Kind: "tg", Allowed: []string{"me"}})
	d.send("me", "   ")
	if got := p.text(); strings.TrimSpace(got) == "" {
		t.Errorf("empty reply should still send a placeholder, got %q", got)
	}
}

func TestNewUUIDFormat(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		u := newUUID()
		if len(u) != 36 || u[14] != '4' {
			t.Fatalf("bad uuid v4: %q", u)
		}
		if seen[u] {
			t.Fatalf("duplicate uuid: %q", u)
		}
		seen[u] = true
	}
}

// ---------- 代理 ----------

func TestNormProxy(t *testing.T) {
	for in, want := range map[string]string{
		"direct": "direct", "off": "direct", "none": "direct", "DIRECT": "direct",
		"": "", "env": "", "auto": "",
		"http://p:8118":   "http://p:8118",
		"socks5://p:1080": "socks5://p:1080",
		"  http://p:1 ":   "http://p:1",
	} {
		if got := normProxy(in); got != want {
			t.Errorf("normProxy(%q) = %q, want %q", in, got, want)
		}
	}
}

// "" -> 用默认 transport (读环境变量); direct -> 明确不走代理; url -> 走该代理
func TestGwTransportHonoursSetting(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://relay.example:8118")
	req, _ := http.NewRequest("GET", "https://web.whatsapp.com/ws/chat", nil)

	if tr := gwTransport(&gwCreds{}); tr != nil {
		t.Error("empty proxy setting should fall through to the default transport")
	}

	tr := gwTransport(&gwCreds{Proxy: "direct"})
	if tr == nil || tr.Proxy != nil {
		t.Fatal("direct should produce a transport with no proxy")
	}

	tr = gwTransport(&gwCreds{Proxy: "http://mine.example:3128"})
	if tr == nil || tr.Proxy == nil {
		t.Fatal("a proxy URL should produce a transport with a proxy")
	}
	u, err := tr.Proxy(req)
	if err != nil {
		t.Fatal(err)
	}
	if u == nil || u.Host != "mine.example:3128" {
		t.Errorf("proxy = %v, want mine.example:3128", u)
	}
}

// 环境里有代理、网关又没显式设置时, 要提示怎么绕开 —— 连不上多半就是这个原因
func TestProxyHint(t *testing.T) {
	t.Setenv("https_proxy", "http://relay.example:8118")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("all_proxy", "")
	t.Setenv("ALL_PROXY", "")

	hint := proxyHint(&gwCreds{Kind: "ws"})
	if !strings.Contains(hint, "relay.example") || !strings.Contains(hint, "--proxy direct") {
		t.Errorf("hint should name the proxy and the fix, got %q", hint)
	}
	// 已经显式设置过就别再唠叨
	if h := proxyHint(&gwCreds{Kind: "ws", Proxy: "direct"}); h != "" {
		t.Errorf("no hint expected once the proxy is set explicitly, got %q", h)
	}
}

func TestProxyHintSilentWithoutEnvProxy(t *testing.T) {
	for _, k := range []string{"https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY"} {
		t.Setenv(k, "")
	}
	if h := proxyHint(&gwCreds{Kind: "tg"}); h != "" {
		t.Errorf("no env proxy -> no hint, got %q", h)
	}
}

// ---------- 后台模式 ----------

func TestResolveAccount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CMA_HOME", home)

	// 显式指定不存在的账号要报错, 而不是悄悄用垫底的
	name, cfg := resolveAccount("default")
	if name != "default" || cfg != "" {
		t.Errorf("default account = (%q,%q)", name, cfg)
	}

	os.MkdirAll(filepath.Join(home, "work2"), 0o755)
	name, cfg = resolveAccount("work2")
	if name != "work2" || cfg != accountDir("work2") {
		t.Errorf("named account = (%q,%q)", name, cfg)
	}

	// 省略时优先跟随当前默认槽位
	writeActive("work2")
	if name, _ := resolveAccount(""); name != "work2" {
		t.Errorf("empty should follow the active account, got %q", name)
	}
	writeActive("")
	if name, _ := resolveAccount(""); name != "default" {
		t.Errorf("no active account should fall back to default, got %q", name)
	}
}

// 后台挂载点不绑进程 —— 只有 cc2 gw down 能摘掉它
func TestDetachedAttachStaysAlive(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	bg := gwAttach{Account: "a", Cwd: "/p/bg", Detached: true}
	if err := claimAttach("tg", bg); err != nil {
		t.Fatal(err)
	}
	live := pruneAttach("tg")
	if len(live) != 1 || !live[0].Detached {
		t.Fatalf("the background attachment should survive, got %+v", live)
	}
	// 守护进程靠这个判断要不要退出; 后台挂载点必须让它继续跑
	if !live[0].alive() {
		t.Error("a detached attachment must count as alive")
	}
	// 重复 gw up 同一账号+目录不该堆叠
	if err := claimAttach("tg", bg); err != nil {
		t.Errorf("repeating gw up should be idempotent: %v", err)
	}
	if got := liveAttach("tg"); len(got) != 1 {
		t.Errorf("still expected one attachment, got %d", len(got))
	}
}

func TestRemoveDetached(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	claimAttach("tg", gwAttach{Account: "a", Cwd: "/p/x", Detached: true})
	if n := removeDetached("tg", "a|/p/x"); n != 1 {
		t.Errorf("removed %d, want 1", n)
	}
	if got := liveAttach("tg"); len(got) != 0 {
		t.Errorf("gw down should leave nothing bound, got %+v", got)
	}
	// 会话挂载点不该被 gw down 误伤
	session := gwAttach{Account: "a", Cwd: "/p/z", Pid: os.Getpid()}
	claimAttach("tg", session)
	if n := removeDetached("tg", ""); n != 0 {
		t.Errorf("gw down removed %d session attachments, want 0", n)
	}
	if got := liveAttach("tg"); len(got) != 1 {
		t.Errorf("session attachment should still be bound, got %+v", got)
	}
}
