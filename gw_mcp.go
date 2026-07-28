// 会话内的回复工具, 以 MCP server 的形式提供。
//
// 一开始回复走的是 bin/ 里的 shell 命令, 实测不可靠 —— 模型会"以为自己发了"
// 而根本没执行(尤其是小模型)。声明式工具就稳得多: 它出现在工具列表里, 调用有
// 返回值, 模型不会把"打算调用"和"已经调用"混为一谈。官方 Channels 也是给了
// 一个专用的回复工具, 而不是让模型去敲命令。
//
// 传输是 MCP 的 stdio: 逐行 JSON-RPC 2.0。stdout 只能有协议报文, 日志一律走 stderr。
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// .mcp.json 里的 server 名。工具的完整标识符是
	//   mcp__plugin_<插件名>_<server名>__<工具名>
	// 所以这里不跟插件同名, 否则会得到 ..._cc2-gateway_cc2-gateway__... 这种重复。
	mcpServerKey  = "chat"
	mcpServerName = "cc2-gateway chat"

	// channel 模式下用 --mcp-config 单独注册的 server 名。
	// 走 "server:<名字>" 这条路是刻意的: 插件来源的 channel 还要过 marketplace 校验,
	// 独立 server 只看 dev 标记, 少一处能对不上的地方。
	mcpChannelKey = "cc2chat"

	// 入站消息的 notification 方法与能力声明 —— 与官方 Channels 用的是同一条通道。
	channelNotifyMethod = "notifications/claude/channel"
	channelCapability   = "claude/channel"
)

// mcpToolPerm 拼出该工具在权限规则里的名字 —— 必须与 claude 的实际命名一致,
// 拼错的后果是每条回复都弹确认框。
func mcpToolPerm(tool string) string {
	return fmt.Sprintf("mcp__plugin_%s_%s__%s", gwPluginName, mcpServerKey, tool)
}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"` // 通知没有 id
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

// deriveAttachKey 从进程自身的环境反推挂载点 —— cc2 exec claude 时把
// CLAUDE_CONFIG_DIR 设成了账号目录, 而 MCP server 的 cwd 就是会话的工作目录。
// 这样插件本身不用带任何会话信息, 装一次就能给所有目录用。
func deriveAttachKey() string {
	cwd, _ := os.Getwd()
	account := "default"
	if cd := os.Getenv("CLAUDE_CONFIG_DIR"); cd != "" {
		account = filepath.Base(cd)
	}
	return account + "|" + cwd
}

// stdout 只有一个写者不够 —— channel 模式下推送与应答是并发的
type mcpWriter struct {
	mu  sync.Mutex
	out *bufio.Writer
}

func (w *mcpWriter) send(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.out.Write(b)
	w.out.WriteByte('\n')
	w.out.Flush()
}

// cc2 gw mcp --kinds tg,ws [--attach <key>] [--channel]
//
// --channel: 除了提供回复工具, 还把入站消息以 notifications/claude/channel 推给
// Claude Code —— 那是官方 Channels 用的同一条通道, 消息会被包成
// <channel source=…> 作为一条一等用户消息注入活会话。
func gwMCPCmd(args []string) {
	_, opt, _ := gwParseOpts(args)
	var kinds []string
	for _, k := range strings.Split(opt["kinds"], ",") {
		if k = gwKindOf(strings.TrimSpace(k)); k != "" {
			kinds = append(kinds, k)
		}
	}
	if len(kinds) == 0 {
		kinds = gwKinds
	}
	channelMode := opt["channel"] != ""
	attach := opt["attach"]
	if attach == "" {
		attach = deriveAttachKey()
	}
	if opt["kinds"] == "" {
		// 装进去的插件是通用的, 这里按"哪些网关登录过"来定
		kinds = kinds[:0]
		for _, k := range gwKinds {
			if _, err := loadCreds(k); err == nil {
				kinds = append(kinds, k)
			}
		}
		if len(kinds) == 0 {
			kinds = gwKinds
		}
	}

	w := &mcpWriter{out: bufio.NewWriter(os.Stdout)}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for in.Scan() {
		line := strings.TrimSpace(in.Text())
		if line == "" {
			continue
		}
		var req rpcReq
		if json.Unmarshal([]byte(line), &req) != nil {
			continue
		}
		// 握手完成后再订阅: 太早推 notification 对端还没准备好
		if req.Method == "notifications/initialized" && channelMode {
			for _, k := range kinds {
				go pushChannel(w, k, attach)
			}
		}
		resp, send := mcpHandle(req, kinds, channelMode)
		if !send {
			continue // 通知不回
		}
		w.send(resp)
	}
}

// pushChannel 订阅守护进程, 把每条入站消息作为 channel notification 推进会话。
func pushChannel(w *mcpWriter, kind, attach string) {
	name := gwProviderOf(kind).Name()
	for {
		conn, err := ipcDial(kind)
		if err == nil {
			enc := json.NewEncoder(conn)
			if enc.Encode(ipcMsg{Op: ipcSubscribe, Attach: attach}) == nil {
				sc := bufio.NewScanner(conn)
				sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
				for sc.Scan() {
					var m ipcMsg
					if json.Unmarshal(sc.Bytes(), &m) != nil || m.Op != ipcMessage {
						continue
					}
					content := m.Text
					for _, p := range m.Media {
						content += "\n[attachment: " + p + "]"
					}
					// meta 的键必须是 /^[a-zA-Z_][a-zA-Z0-9_]*$/, 否则会被丢掉
					w.send(map[string]any{
						"jsonrpc": "2.0",
						"method":  channelNotifyMethod,
						"params": map[string]any{
							"content": content,
							"meta": map[string]string{
								"gateway":  kind,
								"platform": name,
								"chat_id":  m.Chat,
							},
						},
					})
				}
			}
			conn.Close()
		}
		time.Sleep(5 * time.Second) // 守护进程可能还没起来 / 断了要重连
	}
}

func mcpHandle(req rpcReq, kinds []string, channelMode bool) (rpcResp, bool) {
	resp := rpcResp{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		// 回声对端要求的协议版本, 避免版本协商失败
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2024-11-05"
		}
		caps := map[string]any{"tools": map[string]any{}}
		if channelMode {
			// 这一条就是"我是个 channel"的声明; 少了它 gateChannelServer 直接跳过本 server
			caps["experimental"] = map[string]any{channelCapability: map[string]any{}}
		}
		resp.Result = map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    caps,
			"serverInfo":      map[string]any{"name": mcpServerName, "version": version},
		}
		return resp, true

	case "tools/list":
		resp.Result = map[string]any{"tools": mcpTools(kinds)}
		return resp, true

	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		json.Unmarshal(req.Params, &p)
		text, err := mcpCall(p.Name, p.Arguments, kinds)
		if err != nil {
			resp.Result = map[string]any{
				"content": []any{map[string]any{"type": "text", "text": err.Error()}},
				"isError": true,
			}
			return resp, true
		}
		resp.Result = map[string]any{
			"content": []any{map[string]any{"type": "text", "text": text}},
		}
		return resp, true

	case "ping":
		resp.Result = map[string]any{}
		return resp, true
	}

	if len(req.ID) == 0 {
		return resp, false // 通知 (notifications/initialized 等)
	}
	resp.Error = &rpcErr{Code: -32601, Message: "method not found: " + req.Method}
	return resp, true
}

// 只挂了一个网关时, gateway 参数可省 —— 少一个能填错的字段
func mcpGatewayField(kinds []string) map[string]any {
	f := map[string]any{
		"type":        "string",
		"description": "Which chat gateway to send through. One of: " + strings.Join(kinds, ", "),
		"enum":        kinds,
	}
	if len(kinds) == 1 {
		f["description"] = "Optional; defaults to " + kinds[0] + " (the only gateway on this session)."
	}
	return f
}

func mcpTools(kinds []string) []any {
	required := []string{"chat_id", "text"}
	requiredFile := []string{"chat_id", "path"}
	if len(kinds) > 1 {
		required = append([]string{"gateway"}, required...)
		requiredFile = append([]string{"gateway"}, requiredFile...)
	}
	return []any{
		map[string]any{
			"name": "chat_reply",
			"description": "Send a reply back to the chat that a gateway message came from. " +
				"Call this whenever you have answered an incoming chat message — the person is on " +
				"their phone and will not see anything you print in the terminal. Keep it short.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"gateway": mcpGatewayField(kinds),
					"chat_id": map[string]any{
						"type":        "string",
						"description": "The chat id from the incoming message event.",
					},
					"text": map[string]any{
						"type":        "string",
						"description": "The reply text.",
					},
				},
				"required": required,
			},
		},
		map[string]any{
			"name": "chat_send_file",
			"description": "Send a local file (image, PDF) to a chat. Use for screenshots, charts " +
				"or generated documents the person asked for.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"gateway": mcpGatewayField(kinds),
					"chat_id": map[string]any{"type": "string", "description": "The chat id."},
					"path":    map[string]any{"type": "string", "description": "Absolute path to the file."},
					"caption": map[string]any{"type": "string", "description": "Optional caption."},
				},
				"required": requiredFile,
			},
		},
	}
}

func mcpCall(name string, rawArgs json.RawMessage, kinds []string) (string, error) {
	var a struct {
		Gateway string `json:"gateway"`
		ChatID  string `json:"chat_id"`
		Text    string `json:"text"`
		Path    string `json:"path"`
		Caption string `json:"caption"`
	}
	if json.Unmarshal(rawArgs, &a) != nil {
		return "", fmt.Errorf("bad arguments")
	}
	kind := gwKindOf(a.Gateway)
	if kind == "" {
		if len(kinds) != 1 {
			return "", fmt.Errorf("gateway is required; one of: %s", strings.Join(kinds, ", "))
		}
		kind = kinds[0]
	}
	if a.ChatID == "" {
		return "", fmt.Errorf("chat_id is required")
	}

	switch name {
	case "chat_reply":
		if strings.TrimSpace(a.Text) == "" {
			return "", fmt.Errorf("text is required")
		}
		if err := ipcRequest(kind, ipcMsg{Op: ipcReply, Chat: a.ChatID, Text: a.Text}); err != nil {
			return "", err
		}
		return "Reply delivered to " + a.ChatID + ".", nil

	case "chat_send_file":
		if a.Path == "" {
			return "", fmt.Errorf("path is required")
		}
		if err := ipcRequest(kind, ipcMsg{Op: ipcSendFile, Chat: a.ChatID, Text: a.Caption, Path: a.Path}); err != nil {
			return "", err
		}
		return "File sent to " + a.ChatID + ".", nil
	}
	return "", fmt.Errorf("unknown tool %q", name)
}
