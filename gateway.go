// cc2 gateway — 把 Telegram / WhatsApp / 飞书 接成某个账号的聊天入口。
//
// 机制:
//
//	cc2 <账号> tg  ==  以该账号启动交互 claude(照旧 syscall.Exec) + 顺带把 tg 网关挂上。
//	因为 execClaude 用 syscall.Exec 替换进程, 网关不可能与 claude 同进程 ->
//	网关是一个"每种网关一个"的常驻守护进程, 各次启动只往里注册一个"挂载点"。
//	exec 前拿到的 os.Getpid() 在 exec 之后仍是同一个 pid, 正好用作
//	"这个 claude 会话还活着吗" 的判据 —— 会话全退出, 守护进程自动收工。
//
// 三种网关都不需要公网地址、都不用付费接口:
//
//	tg     Bot API 长轮询
//	ws     WhatsApp Web 多设备协议(扫码登录), 用"给自己发消息"那个会话自问自答
//	feishu 开放平台自建应用长连接(websocket)
//
// 铁律: 网关必须提前登录好(凭证存在 + 活体校验通过), 否则拒绝启动, 不做任何回落。
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ---------- 种类 / 别名 ----------

const (
	gwTelegram = "tg"
	gwWhatsApp = "ws"
	gwFeishu   = "feishu"
)

// 命令行里可写的网关别名 -> 规范种类
var gwAliases = map[string]string{
	"tg": gwTelegram, "telegram": gwTelegram,
	"ws": gwWhatsApp, "wa": gwWhatsApp, "whatsapp": gwWhatsApp,
	"feishu": gwFeishu, "lark": gwFeishu, "fs": gwFeishu,
}

// 规范顺序 (ls / help 展示用)
var gwKinds = []string{gwTelegram, gwWhatsApp, gwFeishu}

// gwKindOf 把别名解析成规范种类; 不是网关别名则返回 ""。
func gwKindOf(s string) string { return gwAliases[strings.ToLower(s)] }

// ---------- 凭证 ----------

type gwCreds struct {
	Kind      string            `json:"kind"`
	Label     string            `json:"label"`               // 展示名, 如 @mybot / +86138…
	Fields    map[string]string `json:"fields"`              // 各网关自己的密钥字段
	Allowed   []string          `json:"allowed"`             // 白名单: 只有这些 chat 能驱动 claude
	Prefix    string            `json:"prefix,omitempty"`    // 非空时只处理以它开头的消息
	Verbosity string            `json:"verbosity,omitempty"` // quiet / steps / full, 见 gw_stream.go
	Proxy     string            `json:"proxy,omitempty"`     // "" 跟随环境变量 / "direct" 直连 / 代理 URL
	Mode      string            `json:"mode,omitempty"`      // monitor(默认) / channel, 见 gw_plugin.go
	CreatedAt string            `json:"created_at"`
}

// normProxy 归一化代理设置。
//
//	""        跟随 https_proxy 等环境变量 (Go 的默认行为)
//	"direct"  显式绕开代理
//	<url>     指定代理 (http:// 或 socks5://)
//
// 之所以要"显式直连": 公司内网常把 https_proxy 设成一个中继, 而它未必放行
// 目标站点 —— 比如 web.whatsapp.com 就可能被中继以 504 拒掉, 直连反而是通的。
func normProxy(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "direct", "off", "none", "no":
		return "direct"
	case "", "env", "auto":
		return ""
	}
	return strings.TrimSpace(s)
}

// gwTransport 按凭证里的代理设置造一个 http.Transport; 返回 nil 表示用默认(读环境变量)。
func gwTransport(c *gwCreds) *http.Transport {
	p := normProxy(c.Proxy)
	if p == "" {
		return nil
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if p == "direct" {
		tr.Proxy = nil
		return tr
	}
	u, err := url.Parse(p)
	if err != nil {
		return nil
	}
	tr.Proxy = http.ProxyURL(u)
	return tr
}

// 按"代理设置 + 超时"缓存 client。长轮询每 25 秒调一次, 每次新建 Transport
// 就等于丢掉连接池、每轮重做一次 TLS 握手。
var (
	gwClientMu sync.Mutex
	gwClients  = map[string]*http.Client{}
)

func gwHTTPClient(c *gwCreds, timeout time.Duration) *http.Client {
	key := normProxy(c.Proxy) + "|" + timeout.String()
	gwClientMu.Lock()
	defer gwClientMu.Unlock()
	if cl, ok := gwClients[key]; ok {
		return cl
	}
	cl := &http.Client{Timeout: timeout}
	if tr := gwTransport(c); tr != nil {
		cl.Transport = tr
	}
	gwClients[key] = cl
	return cl
}

// 环境里配了代理但网关没显式设置时, 值得提醒一句 —— 多数连不上都是这个原因
func proxyHint(c *gwCreds) string {
	if normProxy(c.Proxy) != "" {
		return ""
	}
	for _, k := range []string{"https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY"} {
		if v := os.Getenv(k); v != "" {
			return fmt.Sprintf(L("\n  note: %s=%s is set and is being used. If that proxy does not allow this site,\n  bypass it with:  cc2 gw login %s --proxy direct",
				"\n  提示: 环境里有 %s=%s, 当前正在走它。若该代理不放行这个站点,\n  可以绕开:  cc2 gw login %s --proxy direct"), k, v, c.Kind)
		}
	}
	return ""
}

// 入站消息怎么进会话:
//
//	monitor  插件的 background monitor 打一行 stdout -> 会话里显示成 "Monitor event"
//	         文档化通道, 无准入门槛, 稳
//	channel  MCP server 声明 claude/channel 能力并推 notification -> 会话里显示成
//	         <channel source=…> 一等用户消息, 与官方 Channels 完全一致;
//	         需要官网账号(firstParty)且要带 --dangerously-load-development-channels
func (c *gwCreds) mode() string {
	if normMode(c.Mode) == gwModeChannel {
		return gwModeChannel
	}
	return gwModeMonitor
}

const (
	gwModeMonitor = "monitor"
	gwModeChannel = "channel"
)

func normMode(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "channel", "channels", "native", "official":
		return gwModeChannel
	case "monitor", "monitors", "compat", "":
		return gwModeMonitor
	}
	return ""
}

// 过程汇报的详细程度; 默认 steps (发工具调用与中途叙述, 不发思考)
func (c *gwCreds) verbosity() string {
	if v := normVerbosity(c.Verbosity); v != "" {
		return v
	}
	return gwSteps
}

func (c *gwCreds) field(k string) string {
	if c == nil || c.Fields == nil {
		return ""
	}
	return c.Fields[k]
}

func (c *gwCreds) setField(k, v string) {
	if c.Fields == nil {
		c.Fields = map[string]string{}
	}
	c.Fields[k] = v
}

func (c *gwCreds) allows(chatID string) bool {
	for _, a := range c.Allowed {
		if a == chatID {
			return true
		}
	}
	return false
}

func (c *gwCreds) allow(chatID string) {
	if chatID != "" && !c.allows(chatID) {
		c.Allowed = append(c.Allowed, chatID)
	}
}

// ---------- 路径 ----------

func gwDir() string { return filepath.Join(cmaHome(), ".gateways") }

func gwCredPath(kind string) string   { return filepath.Join(gwDir(), kind+".json") }
func gwPidPath(kind string) string    { return filepath.Join(gwDir(), kind+".pid") }
func gwLogPath(kind string) string    { return filepath.Join(gwDir(), kind+".log") }
func gwAttachPath(kind string) string { return filepath.Join(gwDir(), kind+".attach.json") }
func gwStatePath(kind string) string  { return filepath.Join(gwDir(), kind+".state.json") }
func gwLockPath(kind string) string   { return filepath.Join(gwDir(), kind+".lock") }

func gwMkdir() { os.MkdirAll(gwDir(), 0o700) }

func loadCreds(kind string) (*gwCreds, error) {
	b, err := os.ReadFile(gwCredPath(kind))
	if err != nil {
		return nil, err
	}
	var c gwCreds
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	c.Kind = kind
	return &c, nil
}

func saveCreds(c *gwCreds) error {
	gwMkdir()
	if c.CreatedAt == "" {
		c.CreatedAt = time.Now().Format(time.RFC3339)
	}
	// 0600: 里面是 bot token / app secret
	return writeJSON(gwCredPath(c.Kind), c, 0o600)
}

// ---------- provider 接口 ----------

type gwMsg struct {
	ChatID string // 回复目标
	UserID string // 发送者 (展示/审计用)
	Text   string
	Media  []gwMedia // 随消息发来的图片/文档/语音
}

var errGwNoPair = errors.New("pairing not supported")

type gwProvider interface {
	Name() string // 展示名
	MaxLen() int  // 单条消息最大长度

	// Login 交互/按参数收集凭证并就地填充 c (不做活体校验)。
	Login(c *gwCreds, opt map[string]string, in *bufio.Reader) error
	// Verify 活体校验, 返回展示标签。这是"是否算已登录"的唯一判据。
	Verify(c *gwCreds) (string, error)
	// Pair 绑定白名单(等一条消息 / 直接返回自己); 不支持则返回 errGwNoPair。
	Pair(c *gwCreds, d time.Duration) (string, error)
	// Send 往某个 chat 发文本。
	Send(c *gwCreds, chatID, text string) error
	// SendFile 把本地文件(图片/PDF)发到某个 chat。
	SendFile(c *gwCreds, chatID, path, caption string) error
	// Run 阻塞收消息, 每条调用 onMsg; ctx 取消即退出。
	Run(ctx context.Context, c *gwCreds, onMsg func(gwMsg)) error
}

func gwProviderOf(kind string) gwProvider {
	switch kind {
	case gwTelegram:
		return tgProvider{}
	case gwWhatsApp:
		return waProvider{}
	case gwFeishu:
		return fsProvider{}
	}
	return nil
}

// ---------- 挂载点 (一次 cc2 <账号> <网关> 启动 = 一个挂载点) ----------

type gwAttach struct {
	Account   string `json:"account"`    // 展示名; "default" = 垫底账号
	ConfigDir string `json:"config_dir"` // 传给 claude 的 CLAUDE_CONFIG_DIR ("" = 默认账号)
	Cwd       string `json:"cwd"`
	Pid       int    `json:"pid"` // 被 exec 成 claude 的那个 pid; 后台挂载点为 0
	Started   string `json:"started"`
	Detached  bool   `json:"detached,omitempty"` // cc2 gw up 挂上的, 不绑任何会话
}

func (a gwAttach) key() string { return a.Account + "|" + a.Cwd }

// 后台挂载点不绑进程, 只有 cc2 gw down 能摘掉它
func (a gwAttach) alive() bool { return a.Detached || processAlive(a.Pid) }

// 文件锁: 多个 cc2 可能同时注册挂载点
func withGwLock(kind string, fn func()) {
	gwMkdir()
	withFileLock(gwLockPath(kind), fn)
}

func readAttach(kind string) []gwAttach {
	b, err := os.ReadFile(gwAttachPath(kind))
	if err != nil {
		return nil
	}
	var out []gwAttach
	if json.Unmarshal(b, &out) != nil {
		return nil
	}
	return out
}

func writeAttach(kind string, list []gwAttach) {
	gwMkdir()
	writeJSON(gwAttachPath(kind), list, 0o600)
}

// 只保留进程还活着的挂载点
func liveAttach(kind string) []gwAttach {
	var out []gwAttach
	for _, a := range readAttach(kind) {
		if a.alive() {
			out = append(out, a)
		}
	}
	return out
}

// isSame 判断是不是同一个挂载点(重复注册而非新绑定):
// 会话挂载点看 pid, 后台挂载点看"账号+目录"。
func (a gwAttach) isSame(x gwAttach) bool {
	if a.Detached != x.Detached {
		return false
	}
	if a.Detached {
		return a.key() == x.key()
	}
	return a.Pid == x.Pid
}

// describe 给出一句人能看懂的"它绑在哪"。
func (a gwAttach) describe() string {
	if a.Detached {
		return fmt.Sprintf(L("background, account %s, dir %s", "后台, 账号 %s, 目录 %s"), a.Account, a.Cwd)
	}
	return fmt.Sprintf(L("account %s, dir %s (pid %d)", "账号 %s, 目录 %s (pid %d)"), a.Account, a.Cwd, a.Pid)
}

// claimAttach 独占地把一个挂载点绑到该网关上。
//
// 一个网关同时只服务一个绑定。允许多个的话, "这条消息该进哪个会话"就成了一个
// 需要用户自己维护的路由问题 —— 而且同账号同目录的两个会话根本无从区分。
// 宁可在这里直接失败, 让人先把旧的放掉。
func claimAttach(kind string, a gwAttach) error {
	var err error
	withGwLock(kind, func() {
		list := liveAttach(kind)
		for i, x := range list {
			if a.isSame(x) {
				list[i] = a // 同一个挂载点重新注册: 刷新它, 不是再加一条
				writeAttach(kind, list)
				return
			}
			hint := L("quit that session first", "先退出那个会话")
			if x.Detached {
				hint = fmt.Sprintf("cc2 gw down %s", kind)
			}
			err = fmt.Errorf(L("the %s gateway is already bound to %s — one gateway serves one session at a time (%s)",
				"%s 网关已经绑在 %s —— 一个网关同时只服务一个会话 (%s)"),
				gwProviderOf(kind).Name(), x.describe(), hint)
			return
		}
		writeAttach(kind, append(list, a))
	})
	return err
}

// removeDetached 摘掉后台挂载点; key 为空表示该网关下的全部。
// 返回被摘掉的数量。
func removeDetached(kind, key string) int {
	n := 0
	withGwLock(kind, func() {
		var keep []gwAttach
		for _, a := range liveAttach(kind) {
			if a.Detached && (key == "" || a.key() == key) {
				n++
				continue
			}
			keep = append(keep, a)
		}
		writeAttach(kind, keep)
	})
	return n
}

func pruneAttach(kind string) []gwAttach {
	var live []gwAttach
	withGwLock(kind, func() {
		live = liveAttach(kind)
		writeAttach(kind, live)
	})
	return live
}

// ---------- 守护进程状态 (chat -> 会话 / 目标) ----------

type gwState struct {
	Sessions map[string]string `json:"sessions"` // chatID|attachKey -> claude session id
}

func loadGwState(kind string) *gwState {
	s := &gwState{Sessions: map[string]string{}}
	b, err := os.ReadFile(gwStatePath(kind))
	if err != nil {
		return s
	}
	json.Unmarshal(b, s)
	if s.Sessions == nil {
		s.Sessions = map[string]string{}
	}
	return s
}

func (s *gwState) save(kind string) {
	gwMkdir()
	writeJSON(gwStatePath(kind), s, 0o600)
}

// ---------- 守护进程存活 / 拉起 ----------

func gwPid(kind string) int { return readPidFile(gwPidPath(kind)) }

func gwRunning(kind string) bool { return processAlive(gwPid(kind)) }

// gwClaimDaemon 原子地抢"本网关唯一守护进程"这个位置。
// 两个 cc2 同时启动时可能各拉起一个 serve, 抢不到的那个必须自己退出 ——
// 一个 bot token 只能被一个进程长轮询, WhatsApp 一个账号也只能有一条连接。
func gwClaimDaemon(kind string) bool {
	claimed := false
	withGwLock(kind, func() {
		if processAlive(gwPid(kind)) {
			return
		}
		gwMkdir()
		claimed = os.WriteFile(gwPidPath(kind), fmt.Appendf(nil, "%d", os.Getpid()), 0o600) == nil
	})
	return claimed
}

// 只清自己写下的那份, 别误删接班者的
func gwReleaseDaemon(kind string) {
	if gwPid(kind) == os.Getpid() {
		os.Remove(gwPidPath(kind))
	}
}

// gwDaemonShouldExit 在锁内判定"确实一个会话都不剩了"并交出 pid 文件。
//
// 判定和交接必须原子: 否则会出现"新会话刚挂上, 守护进程正好退出"的空窗 ——
// 挂载点在, 网关却没了。调用方(addAttach 先于 gwEnsureDaemon)用的是同一把锁,
// 所以只要这里看到挂载点还在, 就不能退。
func gwDaemonShouldExit(kind string) bool {
	exit := false
	withGwLock(kind, func() {
		if len(liveAttach(kind)) > 0 {
			return
		}
		writeAttach(kind, nil)
		if gwPid(kind) == os.Getpid() {
			os.Remove(gwPidPath(kind))
		}
		exit = true
	})
	return exit
}

// 确保守护进程在跑; 已在跑则直接返回。
func gwEnsureDaemon(kind string) error {
	// 在锁内看一眼: 若守护进程正在退出, 它的 pid 文件已经交出来了, 这里就会拉起新的
	spawn := false
	withGwLock(kind, func() { spawn = !processAlive(gwPid(kind)) })
	if !spawn {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf(L("cannot locate the cc2 executable: %v", "找不到 cc2 可执行文件: %v"), err)
	}
	gwMkdir()
	logf, err := os.OpenFile(gwLogPath(kind), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(self, "gw", "serve", kind)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // 脱离终端, 不随 claude 退出而死
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	// 等它把 pid 文件写出来
	for i := 0; i < 100; i++ {
		if gwRunning(kind) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf(L("gateway daemon did not come up; see %s", "网关守护进程没起来, 看日志 %s"), gwLogPath(kind))
}

// ---------- 启动前的硬门槛 ----------

// gwPreflight: 校验每个网关都已登录且活体可用。任何一个不过 -> 返回错误(调用方直接 die, 不回落)。
// 每个网关的校验都是一次网络往返, 挂多个时串行做等于把往返数叠加到启动路径上。
// 返回解析好的凭证, 省得后面再读一遍同一个文件。
func gwPreflight(kinds []string) (map[string]*gwCreds, error) {
	type res struct {
		creds *gwCreds
		err   error
	}
	out := make([]res, len(kinds))
	var wg sync.WaitGroup
	for i, k := range kinds {
		p := gwProviderOf(k)
		if p == nil {
			return nil, fmt.Errorf(L("unknown gateway %q", "未知网关 %q"), k)
		}
		c, err := loadCreds(k)
		if err != nil {
			return nil, fmt.Errorf(L("gateway %s is not logged in — run: cc2 gw login %s",
				"网关 %s 未登录 —— 先执行: cc2 gw login %s"), p.Name(), k)
		}
		wg.Add(1)
		go func(i int, k string, p gwProvider, c *gwCreds) {
			defer wg.Done()
			label, err := p.Verify(c)
			switch {
			case err != nil:
				out[i] = res{err: fmt.Errorf(L("gateway %s credentials are invalid (%v) — re-login: cc2 gw login %s",
					"网关 %s 凭证失效 (%v) —— 重新登录: cc2 gw login %s"), p.Name(), err, k)}
			case len(c.Allowed) == 0:
				out[i] = res{err: fmt.Errorf(L("gateway %s has an empty allowlist — nobody could talk to it; add one: cc2 gw allow %s <chat-id>",
					"网关 %s 白名单为空 —— 没人能用它; 先添加: cc2 gw allow %s <chat-id>"), p.Name(), k)}
			default:
				if label != "" && label != c.Label {
					c.Label = label
					saveCreds(c)
				}
				out[i] = res{creds: c}
			}
		}(i, k, p, c)
	}
	wg.Wait()

	creds := map[string]*gwCreds{}
	for i, r := range out {
		if r.err != nil {
			return nil, r.err
		}
		creds[kinds[i]] = r.creds
	}
	return creds, nil
}

// gwAttachAll: 在 exec claude 之前注册挂载点并拉起各网关守护进程。
// account 为展示名; configDir=""/flagDir 与 execClaude 保持一致。
func gwAttachAll(kinds []string, creds map[string]*gwCreds, account, configDir string) gwAttach {
	cwd, _ := os.Getwd()
	at := gwAttach{
		Account:   account,
		ConfigDir: configDir,
		Cwd:       cwd,
		Pid:       os.Getpid(), // syscall.Exec 后仍是这个 pid
		Started:   time.Now().Format(time.RFC3339),
	}
	for _, k := range kinds {
		p := gwProviderOf(k)
		if err := claimAttach(k, at); err != nil {
			die("%v", err)
		}
		if err := gwEnsureDaemon(k); err != nil {
			// 挂载点已写下, 但守护进程没起来 -> 这是"接入失败", 按硬门槛处理
			die(L("failed to start the %s gateway: %v", "启动 %s 网关失败: %v"), p.Name(), err)
		}
		label := ""
		if c := creds[k]; c != nil {
			label = c.Label
		}
		fmt.Fprintf(os.Stderr, L("▶ gateway %s attached (%s) — account %s, dir %s\n",
			"▶ 已接入 %s 网关 (%s) —— 账号 %s, 目录 %s\n"), p.Name(), label, account, cwd)
	}
	return at
}

// splitGateways: 从参数头部连续吃掉网关别名, 返回(去重后的网关列表, 其余参数)。
// 只认头部, 所以 `cc2 work2 --resume tg` 里的 tg 会原样透传给 claude。
func splitGateways(args []string) ([]string, []string) {
	var kinds []string
	seen := map[string]bool{}
	i := 0
	for ; i < len(args); i++ {
		k := gwKindOf(args[i])
		if k == "" {
			break
		}
		if !seen[k] {
			seen[k] = true
			kinds = append(kinds, k)
		}
	}
	return kinds, args[i:]
}

// sessionStartFor: 启动路径统一入口 —— 网关过硬门槛并挂载、队伍登记成员, 然后把
// 两者要的东西生成到同一个会话插件里。返回要额外传给 claude 的参数。
//
// 为什么合成一个入口: claude 的 --settings 只能给一个, 而免确认的权限就在里面。
// 网关和队伍各写各的插件目录的话, 后写的那份 settings 会把前一份顶掉。
func sessionStartFor(kinds []string, tj *teamJoin, account, configDir string) []string {
	tm := teamStartFor(tj, account)
	if len(kinds) == 0 && tm == nil {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return nil
	}

	cwd, _ := os.Getwd()
	attachKey := account + "|" + cwd
	if len(kinds) > 0 {
		creds, err := gwPreflight(kinds)
		if err != nil {
			die("%v", err)
		}
		attachKey = gwAttachAll(kinds, creds, account, configDir).key()

		if os.Getenv("CMA_GW_NO_PLUGIN") != "" {
			fmt.Fprintln(os.Stderr, L("  (CMA_GW_NO_PLUGIN set — chat goes to a separate headless session)",
				"  (设了 CMA_GW_NO_PLUGIN —— 聊天将走独立的 headless 会话)"))
			kinds = nil
		} else if args, ok := gwChannelExtra(creds, configDir, self, tm); ok {
			return args
		}
	}
	if len(kinds) == 0 && tm == nil {
		return nil
	}

	spec := pluginSpec{self: self, kinds: kinds, tm: tm, attach: attachKey}
	dir, err := writeSessionPlugin(spec)
	if err != nil {
		// 插件生成失败不该挡住启动 —— 网关大不了退回 headless
		fmt.Fprintf(os.Stderr, L("cc2: could not build the session plugin (%v); chat will use a separate headless session\n",
			"cc2: 会话插件生成失败 (%v); 聊天将走独立的 headless 会话\n"), err)
		return nil
	}
	if len(kinds) > 0 {
		fmt.Fprintln(os.Stderr, L("  chat messages will land in THIS session (via the cc2-gateway plugin)",
			"  聊天消息会直接进入本会话 (通过 cc2-gateway 插件)"))
	}
	args := []string{"--plugin-dir", dir, "--settings", filepath.Join(dir, gwSessionSettings)}
	if tm != nil {
		// 共享暂存区不在 cwd 里, 不 add-dir 的话会话根本读不了它
		args = append(args, "--add-dir", teamSharedDir(tm.Team))
	}
	return args
}

// gwChannelExtra: 只要有一个网关选了 channel 模式, 这次会话的聊天就整体走 channel。
// 准备失败则回落 monitor (返回 ok=false), 由调用方继续走插件那条路。
func gwChannelExtra(creds map[string]*gwCreds, configDir, self string, tm *teamMember) ([]string, bool) {
	channel := false
	for _, c := range creds {
		if c.mode() == gwModeChannel {
			channel = true
		}
	}
	if !channel {
		return nil, false
	}
	// channel 模式下网关走的是"装好的"插件, 但队伍的 monitor 还得靠 --plugin-dir;
	// 两边的权限必须并进同一个 settings。
	var extra []string
	allow := []string{mcpToolPerm("chat_reply"), mcpToolPerm("chat_send_file")}
	if tm != nil {
		spec := pluginSpec{self: self, tm: tm, attach: tm.Account + "|" + tm.Cwd}
		dir, err := writeSessionPlugin(spec)
		if err != nil {
			return nil, false
		}
		allow = append(allow, spec.allowTools()...)
		extra = []string{"--plugin-dir", dir, "--add-dir", teamSharedDir(tm.Team)}
	}
	args, err := channelArgs(configDir, self, allow)
	if err != nil {
		fmt.Fprintf(os.Stderr, L("cc2: channel mode setup failed (%v); falling back to monitor mode\n",
			"cc2: channel 模式准备失败 (%v); 回落 monitor 模式\n"), err)
		return nil, false
	}
	fmt.Fprintln(os.Stderr, L("  chat messages arrive as native channel messages in THIS session",
		"  聊天消息会作为原生 channel 消息进入本会话"))
	return append(args, extra...), true
}

// ---------- 桥接: 把一条聊天消息交给 claude ----------

func newUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// 网关走 headless(-p), 绝不能带 --remote-control; 只继承 skip 开关与逃生阀。
func gwClaudeFlags(flagDir string) []string {
	f := append([]string{}, extraFlags()...)
	if exists(flagFileSkip(flagDir)) {
		f = append(f, "--dangerously-skip-permissions")
	}
	return f
}

func gwTimeout() time.Duration { return envSeconds("CMA_GW_TIMEOUT", 10*time.Minute) }

// gwAsk 在挂载点的账号 + 目录下跑一次 headless claude, 走 stream-json 边跑边汇报。
// sessionID 为空则新建会话; onStep 为 nil 表示只要最终答案。
// 返回(回复, 新的 sessionID, error)。
func gwAsk(at gwAttach, sessionID, prompt, verbosity, name string, onStep func(string)) (string, string, error) {
	path, err := exec.LookPath("claude")
	if err != nil {
		return "", sessionID, fmt.Errorf(L("cannot find the claude executable: %v", "找不到 claude 可执行文件: %v"), err)
	}
	// stream-json 才有 thinking / tool_use 这些中间事件; --verbose 是它的前置要求
	args := []string{"-p", "--output-format", "stream-json", "--verbose"}
	args = append(args, gwClaudeFlags(flagDirOf(at.Account))...)
	if sessionID == "" {
		sessionID = newUUID()
		args = append(args, "--session-id", sessionID)
		if name != "" {
			// 起个名字, 这样回终端 /resume 时一眼能认出哪段是聊天里的
			args = append(args, "--name", name)
		}
	} else {
		args = append(args, "--resume", sessionID)
	}
	args = append(args, prompt)

	ctx, cancel := context.WithTimeout(context.Background(), gwTimeout())
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = at.Cwd

	cmd.Env = claudeEnv(at.ConfigDir)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", sessionID, err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", sessionID, err
	}

	turn, scanErr := scanStream(bufio.NewReader(stdout), verbosity, onStep)
	runErr := cmd.Wait()

	if turn.SessionID != "" {
		sessionID = turn.SessionID
	}
	if turn.Reply != "" {
		return turn.Reply, sessionID, nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		return "", sessionID, fmt.Errorf(L("claude timed out after %s", "claude 超时 (%s)"), gwTimeout())
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" && scanErr != nil {
		msg = scanErr.Error()
	}
	if msg == "" && runErr != nil {
		msg = runErr.Error()
	}
	if msg == "" {
		msg = L("claude produced no output", "claude 没有任何输出")
	}
	return "", sessionID, fmt.Errorf("%s", shorten(msg, 600))
}

// ---------- 守护进程主体 ----------

type gwDaemon struct {
	kind  string
	prov  gwProvider
	creds *gwCreds
	state *gwState

	mu    sync.Mutex // 保护 state
	busyM sync.Mutex
	busy  map[string]*sync.Mutex // 每个 chat 串行, 防同一会话并发 resume

	consMu    sync.Mutex
	consumers []*ipcConsumer // 已订阅的 claude 会话 (插件里的 monitor)
}

func (d *gwDaemon) chatLock(chat string) *sync.Mutex {
	d.busyM.Lock()
	defer d.busyM.Unlock()
	if d.busy == nil {
		d.busy = map[string]*sync.Mutex{}
	}
	if m, ok := d.busy[chat]; ok {
		return m
	}
	m := &sync.Mutex{}
	d.busy[chat] = m
	return m
}

func gwLog(format string, a ...any) {
	fmt.Printf("[%s] "+format+"\n", append([]any{ts()}, a...)...)
}

// 分片发送 (各平台单条长度有限)
func (d *gwDaemon) send(chat, text string) {
	if strings.TrimSpace(text) == "" {
		text = L("(empty response)", "(空回复)")
	}
	max := d.prov.MaxLen()
	r := []rune(text)
	for len(r) > 0 {
		n := min(max, len(r))
		if err := d.prov.Send(d.creds, chat, string(r[:n])); err != nil {
			gwLog(L("send to %s failed: %v", "发往 %s 失败: %v"), chat, err)
			return
		}
		r = r[n:]
	}
}

// 当前绑定。一个网关只服务一个, 所以不存在"该进哪个会话"的选择。
func (d *gwDaemon) target() (gwAttach, bool) {
	// 这里只读: 清理由巡检 goroutine 定期做, 每条消息都重写一遍挂载点文件不划算
	live := liveAttach(d.kind)
	if len(live) == 0 {
		return gwAttach{}, false
	}
	return live[0], true
}

func (d *gwDaemon) sessKey(chat string, a gwAttach) string { return chat + "|" + a.key() }

func (d *gwDaemon) handle(m gwMsg) {
	text := strings.TrimSpace(m.Text)
	if text == "" && len(m.Media) == 0 {
		return
	}
	// 白名单: 未授权一律不碰 claude
	if !d.creds.allows(m.ChatID) {
		gwLog(L("rejected unauthorized chat %s (user %s): %.60s",
			"拒绝未授权会话 %s (用户 %s): %.60s"), m.ChatID, m.UserID, text)
		return
	}
	// 触发前缀 (自问自答场景下可用它把"记事"和"指令"分开)
	if p := d.creds.Prefix; p != "" {
		switch {
		case strings.HasPrefix(text, p):
			text = strings.TrimSpace(strings.TrimPrefix(text, p))
		case text == "" && len(m.Media) > 0:
			// 只发了张图没配文字 —— 没法带前缀, 放行
		default:
			return
		}
	}

	at, ok := d.target()
	if strings.HasPrefix(text, "/") && d.command(m.ChatID, text, at, ok) {
		return
	}
	if !ok {
		d.send(m.ChatID, fmt.Sprintf(L("No live cc2 session on this gateway. Start one with: cc2 <account> %s",
			"这个网关上没有活着的 cc2 会话。先启动: cc2 <账号> %s"), d.kind))
		return
	}

	lk := d.chatLock(m.ChatID)
	lk.Lock()
	defer lk.Unlock()

	// 附件先落盘, 再把路径写进提示词 —— Claude Code 的 Read 能直接读图片/PDF
	var paths []string
	for _, media := range m.Media {
		path, err := saveMedia(d.kind, media, time.Now())
		if err != nil {
			gwLog(L("dropped an attachment: %v", "丢弃一个附件: %v"), err)
			d.send(m.ChatID, "⚠️ "+err.Error())
			continue
		}
		paths = append(paths, path)
	}
	// 有会话订阅了这个挂载点 -> 直接投进那个会话 (与官方 Channels 同效),
	// 没有才回落到 headless 另开一段对话
	if c := d.consumerFor(at.key()); c != nil {
		if err := c.send(ipcMsg{Op: ipcMessage, Chat: m.ChatID, User: m.UserID, Text: text, Media: paths}); err == nil {
			gwLog(L("%s %s -> live session (%s): %.60s", "%s %s -> 会话内 (%s): %.60s"),
				at.Account, m.ChatID, filepath.Base(at.Cwd), text)
			return
		} else {
			gwLog(L("delivering into the live session failed (%v) — falling back to headless",
				"投进会话失败 (%v) —— 回落 headless"), err)
		}
	}

	prompt := buildPrompt(text, paths)

	key := d.sessKey(m.ChatID, at)
	d.mu.Lock()
	sid := d.state.Sessions[key]
	d.mu.Unlock()

	if len(paths) > 0 {
		gwLog("%s %s -> claude (%s): %d attachment(s) + %.40s",
			at.Account, m.ChatID, filepath.Base(at.Cwd), len(paths), text)
	} else {
		gwLog("%s %s -> claude (%s): %.60s", at.Account, m.ChatID, filepath.Base(at.Cwd), text)
	}

	// 过程汇报: 攒一小批再发, 免得被平台限流
	verbosity := d.creds.verbosity()
	var onStep func(string)
	var steps *stepBatcher
	if verbosity != gwQuiet {
		steps = newStepBatcher(func(s string) { d.send(m.ChatID, s) }, gwStepInterval())
		onStep = steps.add
	}

	name := "cc2 " + d.prov.Name()
	reply, newSid, err := gwAsk(at, sid, prompt, verbosity, name, onStep)
	if err != nil && sid != "" {
		// 会话文件被删/损坏时 resume 会失败, 自动开新会话重试一次
		gwLog(L("resume failed (%v), starting a fresh session", "resume 失败 (%v), 改开新会话"), err)
		reply, newSid, err = gwAsk(at, "", prompt, verbosity, name, onStep)
	}
	if steps != nil {
		steps.stop() // 把剩下的过程发完, 再发最终答案
	}
	if err != nil {
		d.send(m.ChatID, "⚠️ "+err.Error())
		return
	}
	if newSid != sid {
		d.mu.Lock()
		d.state.Sessions[key] = newSid
		d.state.save(d.kind)
		d.mu.Unlock()
	}
	d.send(m.ChatID, reply)
	d.sendFiles(m.ChatID, outboundFiles(reply, at.Cwd))
}

// sendFiles 把回复里引用的本地图片/PDF 回传到聊天
func (d *gwDaemon) sendFiles(chat string, paths []string) {
	if len(paths) == 0 {
		return
	}
	for _, p := range paths {
		if err := d.prov.SendFile(d.creds, chat, p, ""); err != nil {
			gwLog(L("sending %s failed: %v", "回传 %s 失败: %v"), filepath.Base(p), err)
			continue
		}
		gwLog(L("sent %s", "已回传 %s"), filepath.Base(p))
	}
}

// command 处理 /开头的控制命令; 返回 true 表示已消费, 不再当作提示词。
func (d *gwDaemon) command(chat, text string, at gwAttach, ok bool) bool {
	fields := strings.Fields(text)
	cmd := strings.ToLower(strings.TrimPrefix(fields[0], "/"))
	if i := strings.IndexByte(cmd, '@'); i >= 0 { // tg 群里是 /cmd@botname
		cmd = cmd[:i]
	}
	switch cmd {
	case "help", "start":
		d.send(chat, L(
			"cc2 gateway — talk to Claude Code from chat.\n\n"+
				"/targets       what this gateway is bound to\n"+
				"/status        current account / dir / session\n"+
				"/new           start a fresh Claude conversation\n"+
				"/session       how to continue this chat in a terminal\n"+
				"/verbose <l>   how much of Claude's work to relay:\n"+
				"                 quiet = final answer only\n"+
				"                 steps = + tool calls (default)\n"+
				"                 full  = + thinking and tool results\n"+
				"/whoami        show this chat id\n"+
				"/help          this message\n\n"+
				"Anything else is sent to Claude as a prompt.",
			"cc2 网关 —— 在聊天里驱动 Claude Code。\n\n"+
				"/targets       这个网关当前绑在哪\n"+
				"/status        当前账号 / 目录 / 会话\n"+
				"/new           另起一段全新的 Claude 对话\n"+
				"/session       如何在终端里接着聊这段对话\n"+
				"/verbose <级别> 转发多少过程:\n"+
				"                 quiet = 只发最终答案\n"+
				"                 steps = + 工具调用 (默认)\n"+
				"                 full  = + 思考过程与工具结果\n"+
				"/whoami        显示本对话的 chat id\n"+
				"/help          本帮助\n\n"+
				"其余内容都会当作提示词发给 Claude。"))
		return true
	case "whoami":
		d.send(chat, fmt.Sprintf(L("chat id: %s\nallowlisted: %v", "chat id: %s\n在白名单: %v"),
			chat, d.creds.allows(chat)))
		return true
	case "targets", "bound":
		if !ok {
			d.send(chat, L("(nothing bound to this gateway)", "(这个网关上没有绑定)"))
			return true
		}
		d.send(chat, fmt.Sprintf(L("bound to: %s", "当前绑定: %s"), at.describe()))
		return true
	case "status":
		if !ok {
			d.send(chat, L("(no live cc2 session)", "(没有活着的 cc2 会话)"))
			return true
		}
		d.mu.Lock()
		sid := d.state.Sessions[d.sessKey(chat, at)]
		d.mu.Unlock()
		if sid == "" {
			sid = L("(none yet)", "(还没有)")
		}
		d.send(chat, fmt.Sprintf(L("gateway: %s (%s)\naccount: %s\ndir: %s\npid: %d\nclaude session: %s",
			"网关: %s (%s)\n账号: %s\n目录: %s\npid: %d\nclaude 会话: %s"),
			d.prov.Name(), d.creds.Label, at.Account, at.Cwd, at.Pid, sid))
		return true
	case "session", "resume":
		if !ok {
			d.send(chat, L("(no live cc2 session)", "(没有活着的 cc2 会话)"))
			return true
		}
		d.mu.Lock()
		sid := d.state.Sessions[d.sessKey(chat, at)]
		d.mu.Unlock()
		if sid == "" {
			d.send(chat, L("no Claude conversation yet — send something first.",
				"这段对话还没开始 —— 先发点什么。"))
			return true
		}
		acct := at.Account
		if acct == "default" {
			acct = ""
		}
		d.send(chat, fmt.Sprintf(L("this chat's Claude conversation: %s\n\ncontinue it in a terminal:\n  cd %s\n  cc2 %s --resume %s",
			"本对话对应的 Claude 会话: %s\n\n在终端里接着聊:\n  cd %s\n  cc2 %s --resume %s"),
			sid, at.Cwd, acct, sid))
		return true
	case "verbose", "verbosity":
		if len(fields) < 2 {
			d.send(chat, fmt.Sprintf(L("verbosity: %s   (/verbose quiet|steps|full)",
				"详细程度: %s   (/verbose quiet|steps|full)"), d.creds.verbosity()))
			return true
		}
		v := normVerbosity(fields[1])
		if v == "" {
			d.send(chat, L("use one of: quiet / steps / full", "只能是: quiet / steps / full"))
			return true
		}
		d.mu.Lock()
		gwSettings["verbosity"].set(d.creds, v)
		err := saveCreds(d.creds)
		d.mu.Unlock()
		if err != nil {
			d.send(chat, "⚠️ "+err.Error())
			return true
		}
		d.send(chat, fmt.Sprintf(L("verbosity -> %s\n%s", "详细程度 -> %s\n%s"), v, verbosityHint(v)))
		return true
	case "new":
		if !ok {
			d.send(chat, L("(no live cc2 session)", "(没有活着的 cc2 会话)"))
			return true
		}
		d.mu.Lock()
		delete(d.state.Sessions, d.sessKey(chat, at))
		d.state.save(d.kind)
		d.mu.Unlock()
		d.send(chat, L("started a fresh conversation.", "已另起一段全新对话。"))
		return true
	}
	return false // 不认识的 /xxx 原样交给 claude (它自己有 /命令)
}

// pruneState 丢掉已经不存在的挂载点对应的会话与路由。
// 不裁的话 state.json 只增不减: 每从聊天里用过一个目录就留一条, 且每次新会话
// 都要把整份重写一遍。
func (d *gwDaemon) pruneState(live map[string]bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	changed := false
	for k := range d.state.Sessions {
		if _, rest, ok := strings.Cut(k, "|"); ok && !live[rest] {
			delete(d.state.Sessions, k)
			changed = true
		}
	}
	if changed {
		d.state.save(d.kind)
	}
}

// cc2 gw serve <kind> — 守护进程本体 (由 gwEnsureDaemon 拉起, 一般不手工跑)
func gwServe(kind string) {
	p := gwProviderOf(kind)
	if p == nil {
		die(L("unknown gateway %q", "未知网关 %q"), kind)
	}
	c, err := loadCreds(kind)
	if err != nil {
		die(L("gateway %s is not logged in — run: cc2 gw login %s",
			"网关 %s 未登录 —— 先执行: cc2 gw login %s"), p.Name(), kind)
	}
	label, err := p.Verify(c)
	if err != nil {
		die(L("gateway %s credentials are invalid: %v", "网关 %s 凭证失效: %v"), p.Name(), err)
	}
	if label != "" && label != c.Label {
		c.Label = label
		saveCreds(c)
	}

	if !gwClaimDaemon(kind) {
		gwLog(L("%s gateway daemon already running (pid %d) — this one exits",
			"%s 网关守护进程已在运行 (pid %d) —— 本进程退出"), p.Name(), gwPid(kind))
		return
	}
	defer gwReleaseDaemon(kind)

	d := &gwDaemon{kind: kind, prov: p, creds: c, state: loadGwState(kind)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-stop
		gwLog(L("%s gateway daemon stopping (signal)", "%s 网关守护进程收到信号, 退出"), p.Name())
		// 一开始关停就把 pid 文件让出来: 关停期间新起的 cc2 才会拉起新的守护进程,
		// 而不是看到"还活着"就跳过, 最后落得有会话却没网关。
		gwReleaseDaemon(kind)
		cancel()
	}()

	// 所有 cc2 会话都退了就自动收工 (给 30s 宽限, 避开刚拉起时的竞态)
	go func() {
		deadline := time.Now().Add(30 * time.Second)
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if !time.Now().After(deadline) {
					continue
				}
				live := pruneAttach(kind)
				keys := map[string]bool{}
				for _, a := range live {
					keys[a.key()] = true
				}
				pruneGatewayPlugins(keys)
				d.pruneState(keys)
				if gwDaemonShouldExit(kind) {
					gwLog(L("no live cc2 session left — %s gateway daemon exiting",
						"没有活着的 cc2 会话了 —— %s 网关守护进程退出"), p.Name())
					cancel()
					return
				}
			}
		}
	}()

	pruneMedia(kind)
	// socket 是"消息直接进会话"这条路的通道; 起不来也不该让网关整个瘫掉,
	// 退回 headless 仍然可用
	if closeIPC, err := d.serveIPC(); err != nil {
		gwLog(L("cannot open the gateway socket (%v) — sessions will fall back to headless",
			"打不开网关 socket (%v) —— 将回落 headless"), err)
	} else {
		defer closeIPC()
	}

	gwLog(L("%s gateway daemon up (%s), allowlist %d, %d live session(s)",
		"%s 网关守护进程启动 (%s), 白名单 %d 个, %d 个活会话"),
		p.Name(), c.Label, len(c.Allowed), len(liveAttach(kind)))

	if err := p.Run(ctx, c, d.handle); err != nil && ctx.Err() == nil {
		gwLog(L("%s gateway stopped with error: %v", "%s 网关异常退出: %v"), p.Name(), err)
		os.Exit(1)
	}
	gwLog(L("%s gateway daemon stopped.", "%s 网关守护进程已停止。"), p.Name())
}

// ---------- CLI: cc2 gw ... ----------

func cmdGw(args []string) {
	if len(args) == 0 {
		gwHelp()
		return
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "login", "add":
		gwLogin(rest)
	case "logout", "rm":
		gwLogout(rest)
	case "ls", "list", "status":
		gwLs()
	case "test", "verify":
		gwTest(rest)
	case "allow":
		gwAllow(rest, true)
	case "deny", "disallow":
		gwAllow(rest, false)
	case "pair":
		gwPair(rest)
	case "prefix", "verbosity", "verbose", "proxy", "mode":
		name := sub
		if name == "verbose" {
			name = "verbosity"
		}
		gwSet(name, rest)
	case "session", "sessions":
		gwSessions(rest)
	case "stream":
		gwStreamCmd(rest)
	case "reply":
		gwReplyCmd(rest)
	case "mcp":
		gwMCPCmd(rest)
	case "serve":
		if len(rest) == 0 {
			die(L("usage: cc2 gw serve <tg|ws|feishu>", "用法: cc2 gw serve <tg|ws|feishu>"))
		}
		k := gwKindOf(rest[0])
		if k == "" {
			die(L("unknown gateway %q", "未知网关 %q"), rest[0])
		}
		gwServe(k)
	case "up", "start":
		gwUp(rest)
	case "down":
		gwDown(rest)
	case "stop":
		gwStop(rest)
	case "log", "logs":
		gwShowLog(rest)
	case "help", "-h", "--help":
		gwHelp()
	default:
		die(L("unknown gw subcommand %q (see: cc2 gw help)", "未知 gw 子命令 %q (见: cc2 gw help)"), sub)
	}
}

// 从 args 里解析 --k v / --k=v, 剩下的第一个位置参数当网关名, 其余为自由位置参数
func gwParseOpts(args []string) (kind string, opt map[string]string, pos []string) {
	opt = map[string]string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "--") {
			k, v, has := strings.Cut(strings.TrimPrefix(a, "--"), "=")
			if !has {
				if i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
					v = args[i+1]
					i++
				} else {
					v = "1"
				}
			}
			opt[k] = v
			continue
		}
		if kind == "" {
			if k := gwKindOf(a); k != "" {
				kind = k
				continue
			}
			die(L("unknown gateway %q (use: tg / ws / feishu)", "未知网关 %q (可用: tg / ws / feishu)"), a)
		}
		pos = append(pos, a)
	}
	return
}

func gwMustKind(args []string, usage string) (string, map[string]string, []string) {
	k, opt, pos := gwParseOpts(args)
	if k == "" {
		die("%s", usage)
	}
	return k, opt, pos
}

func gwLogin(args []string) {
	kind, opt, _ := gwMustKind(args,
		L("usage: cc2 gw login <tg|ws|feishu> [--field value ...]",
			"用法: cc2 gw login <tg|ws|feishu> [--字段 值 ...]"))
	p := gwProviderOf(kind)
	in := bufio.NewReader(os.Stdin)

	c, _ := loadCreds(kind)
	if c == nil {
		c = &gwCreds{Kind: kind}
	}
	if v, ok := opt["prefix"]; ok {
		c.Prefix = strings.TrimSpace(v)
	}
	if v, ok := opt["proxy"]; ok {
		c.Proxy = normProxy(v)
	}
	fmt.Printf(L("▶ logging in gateway: %s\n", "▶ 登录网关: %s\n"), p.Name())
	if err := p.Login(c, opt, in); err != nil {
		die("%v", err)
	}
	label, err := p.Verify(c)
	if err != nil {
		die(L("credential check failed: %v", "凭证校验失败: %v"), err)
	}
	c.Label = label
	fmt.Printf(L("✓ credentials verified: %s\n", "✓ 凭证校验通过: %s\n"), label)

	for _, id := range strings.FieldsFunc(opt["allow"], func(r rune) bool { return r == ',' || r == ' ' }) {
		c.allow(id)
	}
	if err := saveCreds(c); err != nil {
		die(L("failed to save credentials: %v", "保存凭证失败: %v"), err)
	}

	if len(c.Allowed) == 0 && opt["no-pair"] == "" {
		id, err := p.Pair(c, 180*time.Second)
		switch {
		case err == nil && id != "":
			c.allow(id)
			saveCreds(c)
			fmt.Printf(L("✓ paired chat %s (allowlisted)\n", "✓ 已配对会话 %s (加入白名单)\n"), id)
		case errors.Is(err, errGwNoPair):
			fmt.Printf(L("  auto-pairing unavailable; send the gateway a message, then read the id from: cc2 gw log %s\n",
				"  无法自动配对; 给网关发条消息, 然后从日志里读出 id: cc2 gw log %s\n"), kind)
			fmt.Printf(L("  and allowlist it: cc2 gw allow %s <chat-id>\n",
				"  再加白名单: cc2 gw allow %s <chat-id>\n"), kind)
		default:
			fmt.Printf(L("  pairing skipped: %v\n", "  配对跳过: %v\n"), err)
		}
	}

	fmt.Printf(L("✓ gateway %s saved -> %s\n", "✓ 网关 %s 已保存 -> %s\n"), p.Name(), gwCredPath(kind))
	if len(c.Allowed) == 0 {
		fmt.Println(L("⚠️  allowlist is empty — cc2 will refuse to attach this gateway until you add one.",
			"⚠️  白名单为空 —— 在你加白名单之前, cc2 拒绝接入这个网关。"))
		return
	}
	fmt.Printf(L("  now you can launch: cc2 <account> %s\n", "  现在可以启动: cc2 <账号> %s\n"), kind)
}

func gwLogout(args []string) {
	kind, _, _ := gwMustKind(args, L("usage: cc2 gw logout <tg|ws|feishu>", "用法: cc2 gw logout <tg|ws|feishu>"))
	killPidFile(gwPidPath(kind))
	for _, p := range []string{gwCredPath(kind), gwStatePath(kind), gwAttachPath(kind)} {
		os.Remove(p)
	}
	if kind == gwWhatsApp {
		os.Remove(waStorePath()) // 扫码得来的设备会话
	}
	fmt.Printf(L("gateway %s logged out (credentials removed).\n", "网关 %s 已登出 (凭证已删除)。\n"),
		gwProviderOf(kind).Name())
}

func gwAllow(args []string, add bool) {
	kind, _, ids := gwParseOpts(args)
	if kind == "" || len(ids) == 0 {
		die(L("usage: cc2 gw allow|deny <tg|ws|feishu> <chat-id...>",
			"用法: cc2 gw allow|deny <tg|ws|feishu> <chat-id...>"))
	}
	c, err := loadCreds(kind)
	if err != nil {
		die(L("gateway %s is not logged in", "网关 %s 未登录"), kind)
	}
	for _, id := range ids {
		if add {
			c.allow(id)
			continue
		}
		var keep []string
		for _, x := range c.Allowed {
			if x != id {
				keep = append(keep, x)
			}
		}
		c.Allowed = keep
	}
	if err := saveCreds(c); err != nil {
		die("%v", err)
	}
	fmt.Printf(L("gateway %s allowlist: %v\n", "网关 %s 白名单: %v\n"), kind, c.Allowed)
	if gwRunning(kind) {
		fmt.Printf(L("  (the running daemon keeps the old list; restart it: cc2 gw stop %s)\n",
			"  (运行中的守护进程仍用旧名单, 重启它: cc2 gw stop %s)\n"), kind)
	}
}

// 每个网关有一批"看一眼 / 改一下"的设置项。它们的流程完全一样:
// 解析网关 -> 读凭证 -> 没给值就打印当前值 -> 归一化校验 -> 写回 -> 提示何时生效。
// 写成表, 加一项就是加一行数据, 而不是再抄一遍这套流程。
type gwSetting struct {
	usage  string
	get    func(*gwCreds) string
	norm   func(string) string // nil 表示自由文本
	set    func(*gwCreds, string)
	hint   func(string) string // nil 表示不打提示
	reload string              // 改完要重启什么才生效: "daemon" / "session" / ""
}

var gwSettings = map[string]gwSetting{
	"prefix": {
		usage: L("usage: cc2 gw prefix <tg|ws|feishu> [text|off]", "用法: cc2 gw prefix <tg|ws|feishu> [文本|off]"),
		get: func(c *gwCreds) string {
			if c.Prefix == "" {
				return L("(none — every message goes to Claude)", "(无 —— 所有消息都发给 Claude)")
			}
			return fmt.Sprintf("%q", c.Prefix)
		},
		norm: func(v string) string {
			if v == "off" || v == "none" || v == "-" {
				return ""
			}
			return v
		},
		set:    func(c *gwCreds, v string) { c.Prefix = v },
		reload: "daemon",
	},
	"verbosity": {
		usage:  L("usage: cc2 gw verbosity <tg|ws|feishu> [quiet|steps|full]", "用法: cc2 gw verbosity <tg|ws|feishu> [quiet|steps|full]"),
		get:    func(c *gwCreds) string { return c.verbosity() },
		norm:   normVerbosity,
		set:    func(c *gwCreds, v string) { c.Verbosity = v },
		hint:   verbosityHint,
		reload: "daemon",
	},
	"proxy": {
		usage:  L("usage: cc2 gw proxy <tg|ws|feishu> [direct|env|<url>]", "用法: cc2 gw proxy <tg|ws|feishu> [direct|env|<url>]"),
		get:    func(c *gwCreds) string { return proxyLabel(c.Proxy) },
		norm:   normProxy,
		set:    func(c *gwCreds, v string) { c.Proxy = v },
		reload: "daemon",
	},
	"mode": {
		usage:  L("usage: cc2 gw mode <tg|ws|feishu> [monitor|channel]", "用法: cc2 gw mode <tg|ws|feishu> [monitor|channel]"),
		get:    func(c *gwCreds) string { return c.mode() },
		norm:   normMode,
		set:    func(c *gwCreds, v string) { c.Mode = v },
		hint:   modeHint,
		reload: "session", // 模式是启动参数决定的, 重启守护进程没用
	},
}

func gwSet(name string, args []string) {
	sp := gwSettings[name]
	kind, _, pos := gwMustKind(args, sp.usage)
	c, err := loadCreds(kind)
	if err != nil {
		die(L("gateway %s is not logged in", "网关 %s 未登录"), kind)
	}
	if len(pos) == 0 {
		fmt.Printf("%s: %s\n", name, sp.get(c))
		if sp.hint != nil {
			fmt.Println(sp.hint(sp.get(c)))
		}
		return
	}
	v := strings.TrimSpace(strings.Join(pos, " "))
	if sp.norm != nil {
		if v = sp.norm(v); v == "" && sp.get(c) != "" && name != "prefix" {
			die(L("unknown value for %s: %q", "%s 的取值无效: %q"), name, strings.Join(pos, " "))
		}
	}
	sp.set(c, v)
	if err := saveCreds(c); err != nil {
		die("%v", err)
	}
	fmt.Printf("%s -> %s\n", name, sp.get(c))
	if sp.hint != nil {
		fmt.Println(sp.hint(sp.get(c)))
	}
	switch sp.reload {
	case "daemon":
		if gwRunning(kind) {
			fmt.Printf(L("  (restart the daemon to apply: cc2 gw stop %s)\n",
				"  (重启守护进程后生效: cc2 gw stop %s)\n"), kind)
		}
	case "session":
		fmt.Println(L("  (applies to sessions started from now on)", "  (对之后新启动的会话生效)"))
	}
}

func verbosityHint(v string) string {
	switch v {
	case gwQuiet:
		return L("  only the final answer is sent to chat.", "  只把最终答案发到聊天里。")
	case gwFull:
		return L("  thinking, tool calls and tool results are all relayed.",
			"  思考过程、工具调用、工具结果全都转发。")
	}
	return L("  tool calls and Claude's running commentary are relayed; thinking is not.",
		"  转发工具调用与中途叙述, 不转发思考过程。")
}
func modeHint(m string) string {
	if m == gwModeChannel {
		return L("  native channels: messages arrive as <channel> user messages, exactly like the official plugin.\n"+
			"  needs a claude.ai account (not Bedrock/Vertex/API key); cc2 passes --dangerously-load-development-channels\n"+
			"  because the channel allowlist is Anthropic's and third parties are not on it.",
			"  原生 channel: 消息作为 <channel> 用户消息进入会话, 与官方插件完全一致。\n"+
				"  需要官网账号(不能是 Bedrock/Vertex/API key); cc2 会自动带上 --dangerously-load-development-channels,\n"+
				"  因为那份 allowlist 是 Anthropic 维护的, 第三方进不去。")
	}
	return L("  monitor: messages arrive as \"Monitor event\" notifications. Documented, no gate, stable.",
		"  monitor: 消息以 \"Monitor event\" 通知形式进入会话。文档化通道, 无门槛, 稳。")
}
func proxyLabel(v string) string {
	switch normProxy(v) {
	case "":
		return L("(follows https_proxy / ALL_PROXY from the environment)",
			"(跟随环境变量 https_proxy / ALL_PROXY)")
	case "direct":
		return L("direct (environment proxy bypassed)", "直连 (绕开环境变量里的代理)")
	}
	return normProxy(v)
}

// resolveAccount 把 --account 解析成 (展示名, configDir); 开关目录由 flagDirOf 派生。
// 省略时优先用当前默认槽位对应的账号, 再退到垫底账号。
func resolveAccount(name string) (string, string) {
	if name == "" {
		if a := readActive(); a != "" && isDir(accountDir(a)) {
			name = a
		}
	}
	if name == "" || name == "default" {
		return "default", ""
	}
	dir := accountDir(name)
	if !isDir(dir) {
		die(L("account '%s' does not exist", "账号 '%s' 不存在"), name)
	}
	return name, dir
}

// cc2 gw up <网关> [--account <账号>] [--dir <目录>]
//
// 后台跑网关, 不开终端会话 —— 人不在电脑前时用。消息走 headless: 在指定账号与
// 目录下另开一段对话回答。挂载点不绑任何进程, 要 cc2 gw down 才摘。
func gwUp(args []string) {
	kind, opt, _ := gwMustKind(args,
		L("usage: cc2 gw up <tg|ws|feishu> [--account <name>] [--dir <path>]",
			"用法: cc2 gw up <tg|ws|feishu> [--account <账号>] [--dir <目录>]"))
	if _, err := gwPreflight([]string{kind}); err != nil {
		die("%v", err)
	}
	account, configDir := resolveAccount(opt["account"])
	dir := opt["dir"]
	if dir == "" {
		dir, _ = os.Getwd()
	}
	abs, err := filepath.Abs(dir)
	if err != nil || !isDir(abs) {
		die(L("no such directory: %s", "目录不存在: %s"), dir)
	}

	at := gwAttach{
		Account:   account,
		ConfigDir: configDir,
		Cwd:       abs,
		Started:   time.Now().Format(time.RFC3339),
		Detached:  true,
	}
	if err := claimAttach(kind, at); err != nil {
		die("%v", err)
	}
	if err := gwEnsureDaemon(kind); err != nil {
		removeDetached(kind, at.key())
		die(L("failed to start the %s gateway: %v", "启动 %s 网关失败: %v"), gwProviderOf(kind).Name(), err)
	}
	p := gwProviderOf(kind)
	fmt.Printf(L("▶ %s gateway running in the background — account %s, dir %s\n",
		"▶ %s 网关已在后台运行 —— 账号 %s, 目录 %s\n"), p.Name(), account, abs)
	fmt.Println(L("  chat goes to a headless session (no terminal needed). Stop it with: cc2 gw down "+kind,
		"  聊天走 headless 会话(不需要终端)。停止: cc2 gw down "+kind))
	fmt.Println(L("  see what's running:  cc2 sessions", "  看后台在跑什么:  cc2 sessions"))
}

// cc2 gw down <网关> [--account <账号>] [--dir <目录>]
func gwDown(args []string) {
	kind, opt, _ := gwMustKind(args,
		L("usage: cc2 gw down <tg|ws|feishu> [--account <name>] [--dir <path>]",
			"用法: cc2 gw down <tg|ws|feishu> [--account <账号>] [--dir <目录>]"))
	key := ""
	if opt["account"] != "" || opt["dir"] != "" {
		account, _ := resolveAccount(opt["account"])
		dir := opt["dir"]
		if dir == "" {
			dir, _ = os.Getwd()
		}
		abs, _ := filepath.Abs(dir)
		key = account + "|" + abs
	}
	n := removeDetached(kind, key)
	if n == 0 {
		fmt.Printf(L("no background %s gateway was running.\n", "没有在后台运行的 %s 网关。\n"),
			gwProviderOf(kind).Name())
		return
	}
	fmt.Printf(L("stopped %d background %s gateway attachment(s).\n",
		"已停止 %d 个后台 %s 网关挂载点。\n"), n, gwProviderOf(kind).Name())
	// 没有别的挂载点了, 守护进程会在下一次巡检时自行收工
	if len(liveAttach(kind)) == 0 {
		fmt.Println(L("  the daemon will shut itself down shortly.", "  守护进程稍后会自行退出。"))
	}
}

// cc2 gw session <网关>: 列出各聊天对应的 claude 会话, 以及怎么在终端里接着聊
func gwSessions(args []string) {
	kind, _, _ := gwMustKind(args, L("usage: cc2 gw session <tg|ws|feishu>", "用法: cc2 gw session <tg|ws|feishu>"))
	st := loadGwState(kind)
	if len(st.Sessions) == 0 {
		fmt.Println(L("(no chat conversations yet)", "(还没有聊天对话)"))
		return
	}
	fmt.Println(L("Chat conversations on this gateway:", "该网关上的聊天对话:"))
	for key, sid := range st.Sessions {
		chat, rest, _ := strings.Cut(key, "|")
		acct, cwd, _ := strings.Cut(rest, "|")
		if acct == "default" {
			acct = ""
		}
		fmt.Printf("  chat %s  ->  %s\n", chat, sid)
		fmt.Printf("      cd %s && cc2 %s --resume %s\n", cwd, acct, sid)
	}
	fmt.Println(L("  (chat and terminal are separate conversations; this is how you pick one up in the other)",
		"  (聊天与终端是两段独立对话; 这是把聊天那段接回终端的办法)"))
}

func gwPair(args []string) {
	kind, _, _ := gwMustKind(args, L("usage: cc2 gw pair <tg|ws|feishu>", "用法: cc2 gw pair <tg|ws|feishu>"))
	c, err := loadCreds(kind)
	if err != nil {
		die(L("gateway %s is not logged in", "网关 %s 未登录"), kind)
	}
	if gwRunning(kind) {
		die(L("stop the daemon first (it holds the message stream): cc2 gw stop %s",
			"先停掉守护进程(它占着消息流): cc2 gw stop %s"), kind)
	}
	id, err := gwProviderOf(kind).Pair(c, 180*time.Second)
	if err != nil {
		die("%v", err)
	}
	c.allow(id)
	if err := saveCreds(c); err != nil {
		die("%v", err)
	}
	fmt.Printf(L("✓ paired chat %s (allowlisted)\n", "✓ 已配对会话 %s (加入白名单)\n"), id)
}

func gwTest(args []string) {
	kind, _, _ := gwParseOpts(args)
	kinds := gwKinds
	if kind != "" {
		kinds = []string{kind}
	}
	bad := 0
	for _, k := range kinds {
		p := gwProviderOf(k)
		c, err := loadCreds(k)
		if err != nil {
			fmt.Printf("  %s  %s\n", pad(p.Name(), 12), L("· not logged in", "· 未登录"))
			bad++
			continue
		}
		label, err := p.Verify(c)
		if err != nil {
			fmt.Printf("  %s  %s %v\n", pad(p.Name(), 12), L("✗ invalid:", "✗ 失效:"), err)
			bad++
			continue
		}
		fmt.Printf("  %s  %s %s\n", pad(p.Name(), 12), L("✓ ok", "✓ 正常"), label)
	}
	if bad > 0 && len(kinds) == 1 {
		os.Exit(1)
	}
}

func gwLs() {
	gwMkdir()
	fmt.Printf(L("Gateway store: %s\n", "网关凭证目录: %s\n"), gwDir())
	fmt.Printf("  %s%s%s%s%s\n", pad(L("GATEWAY", "网关"), 12), pad(L("ALIAS", "别名"), 10),
		pad(L("LOGIN", "登录"), 22), pad(L("DAEMON", "守护进程"), 14), L("ATTACHED SESSIONS", "已挂载会话"))
	fmt.Println("  " + strings.Repeat("-", 96))
	// 并发做活体校验 —— 光看凭证文件在不在会骗人 (比如 WhatsApp 设备被解绑后
	// 标签还留着), 而这一列的意义就是"现在还能不能用"
	type vres struct{ label, err string }
	verified := map[string]vres{}
	var vmu sync.Mutex
	var vwg sync.WaitGroup
	all := map[string]*gwCreds{}
	for _, k := range gwKinds {
		c, err := loadCreds(k)
		if err != nil {
			continue
		}
		all[k] = c
		vwg.Add(1)
		go func(k string, c *gwCreds) {
			defer vwg.Done()
			label, err := gwProviderOf(k).Verify(c)
			vmu.Lock()
			defer vmu.Unlock()
			if err != nil {
				verified[k] = vres{err: err.Error()}
				return
			}
			verified[k] = vres{label: label}
		}(k, c)
	}
	vwg.Wait()

	for _, k := range gwKinds {
		p := gwProviderOf(k)
		login := L("· not logged in", "· 未登录")
		if c := all[k]; c != nil {
			v := verified[k]
			switch {
			case v.err != "":
				login = L("✗ invalid", "✗ 已失效")
			case len(c.Allowed) == 0:
				login = L("! no allowlist", "! 无白名单")
			default:
				login = "✓ " + v.label
			}
		}
		dm := "-"
		if gwRunning(k) {
			dm = fmt.Sprintf("pid %d", gwPid(k))
		}
		if c := all[k]; c != nil && normProxy(c.Proxy) != "" {
			dm += " " + normProxy(c.Proxy)
		}
		var sess []string
		for _, a := range liveAttach(k) {
			label := a.Account + ":" + filepath.Base(a.Cwd)
			if a.Detached {
				label += "(bg)"
			}
			sess = append(sess, label)
		}
		s := strings.Join(sess, " ")
		if s == "" {
			s = "-"
		}
		fmt.Printf("  %s%s%s%s%s\n", pad(p.Name(), 12), pad(k, 10), pad(login, 22), pad(dm, 14), s)
	}
	fmt.Println(L("  launch with a gateway attached:  cc2 <account> tg|ws|feishu [claude args...]",
		"  带网关启动:  cc2 <账号> tg|ws|feishu [claude 参数...]"))
	fmt.Println(L("  a gateway must be logged in (live-verified) with a non-empty allowlist, or cc2 refuses to start.",
		"  网关必须已登录(活体校验通过)且白名单非空, 否则 cc2 拒绝启动。"))
}

func gwStop(args []string) {
	kind, _, _ := gwParseOpts(args)
	kinds := gwKinds
	if kind != "" {
		kinds = []string{kind}
	}
	for _, k := range kinds {
		pid, killed := killPidFile(gwPidPath(k))
		if !killed {
			if kind != "" {
				fmt.Printf(L("%s gateway daemon is not running.\n", "%s 网关守护进程未运行。\n"),
					gwProviderOf(k).Name())
			}
			continue
		}
		fmt.Printf(L("stopped %s gateway daemon (pid %d).\n", "已停止 %s 网关守护进程 (pid %d)。\n"),
			gwProviderOf(k).Name(), pid)
	}
}

func gwShowLog(args []string) {
	kind, _, _ := gwMustKind(args, L("usage: cc2 gw log <tg|ws|feishu>", "用法: cc2 gw log <tg|ws|feishu>"))
	b, err := os.ReadFile(gwLogPath(kind))
	if err != nil {
		fmt.Println(L("(no log yet)", "(还没有日志)"))
		return
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > 60 {
		lines = lines[len(lines)-60:]
	}
	fmt.Println(strings.Join(lines, "\n"))
	fmt.Println("-- " + gwLogPath(kind))
}

func gwHelp() {
	fmt.Print(L(`cc2 gw — chat gateways (Telegram / WhatsApp / Feishu)

  cc2 gw login <tg|ws|feishu>      log in a gateway (live-verified, then paired)
  cc2 gw ls                        gateways: login state / daemon / attached sessions
  cc2 gw test [kind]               re-verify stored credentials against the platform
  cc2 gw allow <kind> <chat-id...> allowlist chat ids (only these may drive Claude)
  cc2 gw deny  <kind> <chat-id...> remove from the allowlist
  cc2 gw pair  <kind>              wait for a message and allowlist that chat
  cc2 gw prefix <kind> [text|off]  only treat messages starting with <text> as prompts
  cc2 gw mode <kind> [monitor|channel]
                                   how inbound messages enter the session:
                                     monitor = "Monitor event" notification (default, no gate)
                                     channel = native <channel> message, same as the official plugin
  cc2 gw verbosity <kind> [level]  how much of Claude's work to relay to chat:
                                     quiet = final answer only
                                     steps = + tool calls (default)
                                     full  = + thinking and tool results
  cc2 gw proxy <kind> [direct|env|<url>]
                                   direct = ignore https_proxy (corporate relays often
                                   block web.whatsapp.com with a 504 on CONNECT)
  cc2 gw session <kind>            list chat conversations + how to resume them in a terminal
  cc2 gw stream <kind>             (internal) used by the session plugin's monitor
  cc2 gw reply  <kind> --chat <id> <text>
                                   send a reply to a chat (Claude calls this from a session)
  cc2 gw log   <kind>              tail the daemon log
  cc2 gw up   <kind> [--account <name>] [--dir <path>]
                                   run the gateway in the BACKGROUND — no terminal
                                   session needed; chat goes to a headless session
  cc2 gw down <kind> [--account <name>] [--dir <path>]
                                   stop a background gateway
  cc2 gw stop  [kind]              stop the gateway daemon(s)
  cc2 gw logout <kind>             delete stored credentials

Attach at launch:
  cc2 <account> tg                 launch that account AND attach the Telegram gateway
  cc2 <account> tg feishu --resume attach several; remaining args pass through to claude
  cc2 next ws                      same, with rotation

How each one connects (no public URL, no paid API):
  tg      Telegram Bot API long polling — get a token from @BotFather
  ws      WhatsApp Web multi-device: scan a QR once, then talk to yourself in the
          "Message yourself" chat — you ask, Claude answers in the same thread
  feishu  Feishu/Lark self-built app over a websocket long connection (app id/secret)

The gateway must already be logged in and have a non-empty allowlist — otherwise
cc2 refuses to start (no fallback). Non-interactive login is supported too, e.g.
  cc2 gw login tg --token 123:ABC --allow 456789
  cc2 gw login ws --proxy direct
`, `cc2 gw — 聊天网关 (Telegram / WhatsApp / 飞书)

  cc2 gw login <tg|ws|feishu>      登录网关 (活体校验后自动配对白名单)
  cc2 gw ls                        网关一览: 登录态 / 守护进程 / 已挂载会话
  cc2 gw test [网关]               拿存下来的凭证再向平台校验一次
  cc2 gw allow <网关> <chat-id...> 加白名单 (只有名单里的 chat 能驱动 Claude)
  cc2 gw deny  <网关> <chat-id...> 从白名单移除
  cc2 gw pair  <网关>              等一条消息, 把该 chat 加进白名单
  cc2 gw prefix <网关> [文本|off]  只把以该前缀开头的消息当提示词
  cc2 gw mode <网关> [monitor|channel]
                                 入站消息怎么进会话:
                                   monitor = "Monitor event" 通知 (默认, 无门槛)
                                   channel = 原生 <channel> 消息, 与官方插件一致
  cc2 gw verbosity <网关> [级别]   转发多少过程到聊天里:
                                     quiet = 只发最终答案
                                     steps = + 工具调用 (默认)
                                     full  = + 思考过程与工具结果
  cc2 gw proxy <网关> [direct|env|<url>]
                                 direct = 绕开 https_proxy (公司内网中继常常不放行
                                 web.whatsapp.com, CONNECT 直接被以 504 拒掉)
  cc2 gw session <网关>            列出聊天对话, 以及怎么在终端里接着聊
  cc2 gw stream <网关>             (内部) 会话插件的 monitor 用它订阅消息
  cc2 gw reply  <网关> --chat <id> <文本>
                                   把回复发回聊天 (会话里的 Claude 调用它)
  cc2 gw log   <网关>              查看守护进程日志
  cc2 gw up   <网关> [--account <账号>] [--dir <目录>]
                                 后台跑网关 —— 不用开终端会话; 聊天走 headless
  cc2 gw down <网关> [--account <账号>] [--dir <目录>]
                                 停掉后台网关
  cc2 gw stop  [网关]              停止网关守护进程
  cc2 gw logout <网关>             删除已存凭证

启动时接入:
  cc2 <账号> tg                    以该账号启动, 并顺带挂上 Telegram 网关
  cc2 <账号> tg feishu --resume    可挂多个; 后面的参数原样透传给 claude
  cc2 next ws                      轮询启动同理

三种网关都不需要公网地址、都不用付费接口:
  tg      Telegram Bot API 长轮询 —— 找 @BotFather 要个 token
  ws      WhatsApp Web 多设备: 扫一次码, 之后在"给自己发消息"那个会话里自问自答
  feishu  飞书开放平台自建应用, 走 websocket 长连接 (app id / app secret)

网关必须已登录且白名单非空, 否则 cc2 拒绝启动 (不回落)。也支持非交互登录, 例如:
  cc2 gw login tg --token 123:ABC --allow 456789
  cc2 gw login ws --proxy direct
`))
}

// ---------- 交互输入小工具 ----------

// 读一行; 空行时返回 def。
func ask(in *bufio.Reader, prompt, def string) string {
	if def != "" {
		fmt.Printf("%s [%s]: ", prompt, maskTail(def))
	} else {
		fmt.Printf("%s: ", prompt)
	}
	line, _ := in.ReadString('\n')
	line = strings.TrimSpace(line)
	if line == "" {
		return def
	}
	return line
}

// 密钥只露尾部, 免得回显整串
func maskTail(s string) string {
	if len(s) <= 6 {
		return "***"
	}
	return "***" + s[len(s)-4:]
}
