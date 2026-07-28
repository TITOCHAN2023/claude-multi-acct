// 守护进程与"会话内插件"之间的本地通道。
//
// 网关守护进程独占着平台连接(一个 bot token 只能被一个进程长轮询, WhatsApp 一个
// 账号只能有一条连接), 但消息要送进某个正在跑的 claude 会话里。中间靠一个
// unix socket:
//
//	cc2 gw stream <网关>   插件的 monitor 跑这个, 订阅属于本会话的消息, 每条打一行 stdout
//	                      -> Claude Code 把 monitor 的每行 stdout 当事件推进会话
//	cc2 gw reply  <网关>   Claude 用它把回复发回聊天 (走守护进程, 因为连接在它手里)
//
// 有订阅者时消息直接进会话(与官方 Channels 同效); 没有时回落到 headless。
package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// unix socket 的路径有硬上限 (Linux sun_path 108 字节, macOS 104), 而 CMA_HOME
// 可能很深 —— 所以不放在网关目录里, 而是放到运行时目录下用哈希起个短名字。
func gwSockCandidate(kind string) string {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" || !isDir(base) {
		base = os.TempDir()
	}
	sum := sha256.Sum256([]byte(gwDir()))
	return filepath.Join(base, fmt.Sprintf("cc2-%d-%x-%s.sock", os.Getuid(), sum[:4], kind))
}

// 守护进程把实际绑定的路径写在这里。
// 不能让两边各自按环境变量推导 —— claude 派生子进程时 XDG_RUNTIME_DIR/TMPDIR
// 未必原样传下去, 推导出的路径就对不上了。这个文件在 gwDir 里, 两边都靠
// CMA_HOME 定位, 是可靠的共同锚点。
func gwSockPathFile(kind string) string { return filepath.Join(gwDir(), kind+".sock.path") }

// gwSockPath 客户端用: 优先读守护进程公布的真实路径。
func gwSockPath(kind string) string {
	if b, err := os.ReadFile(gwSockPathFile(kind)); err == nil {
		if p := strings.TrimSpace(string(b)); p != "" {
			return p
		}
	}
	return gwSockCandidate(kind)
}

// 一条 IPC 报文 (逐行 JSON)
type ipcMsg struct {
	Op     string   `json:"op"`
	Attach string   `json:"attach,omitempty"` // 订阅时: 关心哪个挂载点
	Chat   string   `json:"chat,omitempty"`
	User   string   `json:"user,omitempty"`
	Text   string   `json:"text,omitempty"`
	Media  []string `json:"media,omitempty"` // 已落盘的附件路径
	Path   string   `json:"path,omitempty"`  // sendfile: 要回传的本地文件
	Error  string   `json:"error,omitempty"`
}

const (
	ipcSubscribe = "subscribe"
	ipcMessage   = "message"
	ipcReply     = "reply"
	ipcSendFile  = "sendfile"
	ipcOK        = "ok"
	ipcError     = "error"
)

// ---------- 守护进程侧 ----------

type ipcConsumer struct {
	attach string
	enc    *json.Encoder
	mu     sync.Mutex
	conn   net.Conn
}

func (c *ipcConsumer) send(m ipcMsg) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return c.enc.Encode(m)
}

// serveIPC 起 unix socket; 返回关闭函数。
func (d *gwDaemon) serveIPC() (func(), error) {
	path := gwSockCandidate(d.kind)
	os.Remove(path) // 上次没清干净的残留
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	os.Chmod(path, 0o600) // 谁能连这个 socket, 谁就能驱动 claude
	// 公布真实路径, 客户端照着连
	if err := os.WriteFile(gwSockPathFile(d.kind), []byte(path), 0o600); err != nil {
		ln.Close()
		os.Remove(path)
		return nil, err
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go d.handleIPCConn(conn)
		}
	}()
	return func() { ln.Close(); os.Remove(path); os.Remove(gwSockPathFile(d.kind)) }, nil
}

func (d *gwDaemon) handleIPCConn(conn net.Conn) {
	defer conn.Close()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	if !sc.Scan() {
		return
	}
	var req ipcMsg
	if json.Unmarshal(sc.Bytes(), &req) != nil {
		json.NewEncoder(conn).Encode(ipcMsg{Op: ipcError, Error: "bad request"})
		return
	}

	switch req.Op {
	case ipcSendFile:
		sender, ok := d.prov.(gwFileSender)
		if !ok {
			json.NewEncoder(conn).Encode(ipcMsg{Op: ipcError, Error: "this gateway cannot send files"})
			return
		}
		if err := sender.SendFile(d.creds, req.Chat, req.Path, req.Text); err != nil {
			gwLog(L("sending %s to %s failed: %v", "把 %s 发给 %s 失败: %v"), req.Path, req.Chat, err)
			json.NewEncoder(conn).Encode(ipcMsg{Op: ipcError, Error: err.Error()})
			return
		}
		gwLog(L("session sent %s to %s", "会话把 %s 发给了 %s"), req.Path, req.Chat)
		json.NewEncoder(conn).Encode(ipcMsg{Op: ipcOK})

	case ipcReply:
		err := d.prov.Send(d.creds, req.Chat, req.Text)
		if err != nil {
			gwLog(L("reply to %s failed: %v", "回复 %s 失败: %v"), req.Chat, err)
			json.NewEncoder(conn).Encode(ipcMsg{Op: ipcError, Error: err.Error()})
			return
		}
		gwLog(L("session replied to %s: %.60s", "会话回复了 %s: %.60s"), req.Chat, req.Text)
		json.NewEncoder(conn).Encode(ipcMsg{Op: ipcOK})

	case ipcSubscribe:
		c := &ipcConsumer{attach: req.Attach, enc: json.NewEncoder(conn), conn: conn}
		d.addConsumer(c)
		defer d.removeConsumer(c)
		gwLog(L("session subscribed (%s) — inbound messages now go into that session",
			"会话已订阅 (%s) —— 入站消息将直接进入该会话"), req.Attach)
		c.send(ipcMsg{Op: ipcOK})
		// 连接活着就一直服务; 对端(monitor)退出时 Read 返回, 订阅随之解除
		for sc.Scan() {
		}
		gwLog(L("session unsubscribed (%s)", "会话已取消订阅 (%s)"), req.Attach)

	default:
		json.NewEncoder(conn).Encode(ipcMsg{Op: ipcError, Error: "unknown op " + req.Op})
	}
}

func (d *gwDaemon) addConsumer(c *ipcConsumer) {
	d.consMu.Lock()
	defer d.consMu.Unlock()
	d.consumers = append(d.consumers, c)
}

func (d *gwDaemon) removeConsumer(c *ipcConsumer) {
	d.consMu.Lock()
	defer d.consMu.Unlock()
	for i, x := range d.consumers {
		if x == c {
			d.consumers = append(d.consumers[:i], d.consumers[i+1:]...)
			return
		}
	}
}

// consumerFor 找订阅了该挂载点的会话; 没有则返回 nil。
func (d *gwDaemon) consumerFor(attachKey string) *ipcConsumer {
	d.consMu.Lock()
	defer d.consMu.Unlock()
	for _, c := range d.consumers {
		if c.attach == attachKey {
			return c
		}
	}
	return nil
}

func (d *gwDaemon) hasConsumers() bool {
	d.consMu.Lock()
	defer d.consMu.Unlock()
	return len(d.consumers) > 0
}

// ---------- 客户端侧 ----------

func ipcDial(kind string) (net.Conn, error) {
	conn, err := net.DialTimeout("unix", gwSockPath(kind), 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf(L("cannot reach the %s gateway daemon (is a cc2 session running?): %v",
			"连不上 %s 网关守护进程 (有 cc2 会话在跑吗?): %v"), kind, err)
	}
	return conn, nil
}

// ipcRequest 发一条请求并等确认 (reply / sendfile 用)。
func ipcRequest(kind string, m ipcMsg) error {
	conn, err := ipcDial(kind)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(m); err != nil {
		return err
	}
	var resp ipcMsg
	if json.NewDecoder(conn).Decode(&resp) != nil {
		return fmt.Errorf("%s", L("no response from the gateway daemon", "网关守护进程没有响应"))
	}
	if resp.Op == ipcError {
		return fmt.Errorf("%s", resp.Error)
	}
	return nil
}

// cc2 gw reply <网关> --chat <id> <文本>
// 由会话里的 Claude 调用 (插件的 bin/cc2-reply 转过来)。
func gwReplyCmd(args []string) {
	kind, opt, pos := gwMustKind(args,
		L("usage: cc2 gw reply <tg|ws|feishu> --chat <id> <text...>",
			"用法: cc2 gw reply <tg|ws|feishu> --chat <id> <文本...>"))
	chat := opt["chat"]
	text := strings.TrimSpace(strings.Join(pos, " "))
	if chat == "" || text == "" {
		die(L("usage: cc2 gw reply <tg|ws|feishu> --chat <id> <text...>",
			"用法: cc2 gw reply <tg|ws|feishu> --chat <id> <文本...>"))
	}
	if err := ipcRequest(kind, ipcMsg{Op: ipcReply, Chat: chat, Text: text}); err != nil {
		die("%v", err)
	}
	fmt.Println(L("sent.", "已发送。"))
}

// cc2 gw stream <网关> --attach <key>
// 插件的 monitor 跑这个: 订阅本会话的入站消息, 每条打一行 —— Claude Code 会把
// monitor 的每行 stdout 当作事件推进正在跑的会话。
func gwStreamCmd(args []string) {
	kind, opt, _ := gwMustKind(args,
		L("usage: cc2 gw stream <tg|ws|feishu> --attach <account|cwd>",
			"用法: cc2 gw stream <tg|ws|feishu> --attach <账号|目录>"))
	attach := opt["attach"]
	if attach == "" {
		cwd, _ := os.Getwd()
		attach = "default|" + cwd
	}
	// monitor 是 claude 拉起的, claude 退出它也退出; 守护进程可能晚一点才起来, 所以重试
	for {
		if err := streamOnce(kind, attach); err != nil {
			fmt.Fprintf(os.Stderr, "cc2 gw stream: %v\n", err)
		}
		time.Sleep(5 * time.Second)
	}
}

func streamOnce(kind, attach string) error {
	conn, err := ipcDial(kind)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(ipcMsg{Op: ipcSubscribe, Attach: attach}); err != nil {
		return err
	}
	name := gwProviderOf(kind).Name()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for sc.Scan() {
		var m ipcMsg
		if json.Unmarshal(sc.Bytes(), &m) != nil || m.Op != ipcMessage {
			continue
		}
		// 这一行会成为会话里的一个事件, 所以它得自带上下文与该怎么回
		fmt.Println(renderInbound(kind, name, m))
	}
	return sc.Err()
}

// renderInbound 把一条入站消息渲染成给 Claude 看的一行。
// 必须自包含: Claude 只看到这一行, 得知道是谁发的、说了什么、怎么回。
func renderInbound(kind, name string, m ipcMsg) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s] incoming message from %s: %s", name, m.Chat, flatten(m.Text))
	for _, p := range m.Media {
		fmt.Fprintf(&b, " | attachment: %s", p)
	}
	// 明确指向工具: 模型对声明式工具的调用远比"记得去敲一条命令"可靠
	fmt.Fprintf(&b, " -- ANSWER IT, then you MUST call the chat_reply tool "+
		"(gateway=%q, chat_id=%q) to send your answer back. The person is on their phone "+
		"and will not see anything you only print here.", kind, m.Chat)
	return b.String()
}
