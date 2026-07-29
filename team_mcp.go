// 队伍的会话内工具, 以 MCP server 的形式提供。
//
// 和网关的回复工具同一个理由: 让模型去敲一条 shell 命令是不可靠的, 它会"以为自己
// 发了"而根本没执行。声明式工具出现在工具列表里、调用有返回值, 模型不会把"打算发"
// 和"已经发了"混为一谈。
//
// 传输是 MCP 的 stdio: 逐行 JSON-RPC 2.0。stdout 只能有协议报文。
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// .mcp.json 里的 server 名。工具全名是 mcp__plugin_<插件名>_<server名>__<工具名>
const teamServerKey = "team"

// cc2 team mcp <队名> --as <角色>
func teamMCPCmd(args []string) {
	if len(args) == 0 {
		die(L("usage: cc2 team mcp <name> --as <role>", "用法: cc2 team mcp <队名> --as <角色>"))
	}
	team := args[0]
	opt, _ := parseOpts(args[1:])
	role := opt["as"]
	if role == "" {
		die(L("usage: cc2 team mcp <name> --as <role>", "用法: cc2 team mcp <队名> --as <角色>"))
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
		resp, send := teamMCPHandle(req, team, role)
		if !send {
			continue
		}
		w.send(resp)
	}
}

func teamMCPHandle(req rpcReq, team, role string) (rpcResp, bool) {
	resp := rpcResp{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2024-11-05"
		}
		resp.Result = map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "cc2 team " + team, "version": version},
		}
		return resp, true

	case "tools/list":
		resp.Result = map[string]any{"tools": teamMCPTools(team, role)}
		return resp, true

	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		json.Unmarshal(req.Params, &p)
		text, err := teamMCPCall(p.Name, p.Arguments, team, role)
		if err != nil {
			resp.Result = map[string]any{
				"content": []any{map[string]any{"type": "text", "text": err.Error()}},
				"isError": true,
			}
			return resp, true
		}
		resp.Result = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
		return resp, true

	case "ping":
		resp.Result = map[string]any{}
		return resp, true
	}

	if len(req.ID) == 0 {
		return resp, false // 通知不回
	}
	resp.Error = &rpcErr{Code: -32601, Message: "method not found: " + req.Method}
	return resp, true
}

// 队友列表是动态的 —— 工具描述里带上当前有谁, 模型就不用先查一次再发
func teamPeerRoles(team, me string) []string {
	var out []string
	for _, m := range loadTeamMembers(team) {
		if m.Role != me {
			out = append(out, m.Role)
		}
	}
	return out
}

func teamMCPTools(team, role string) []any {
	peers := teamPeerRoles(team, role)
	to := map[string]any{
		"type": "string",
		"description": fmt.Sprintf("Role name of the teammate to send to, or %q for everyone. "+
			"Current teammates: %s", teamAll, strings.Join(peers, ", ")),
	}
	if len(peers) > 0 {
		to["enum"] = append(append([]string{}, peers...), teamAll)
	}
	return []any{
		map[string]any{
			"name": "team_send",
			"description": fmt.Sprintf("Send a message to a teammate in team %q (you are %q). "+
				"Use this to ask them something you cannot answer from your own codebase, to tell "+
				"them an interface changed, or to answer a question they sent you. "+
				"Keep it concrete — say what you need and what you already tried. "+
				"Do not send acknowledgements or pleasantries: the other side is an agent, "+
				"and every message you send interrupts whatever it is doing.", team, role),
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"to":   to,
					"text": map[string]any{"type": "string", "description": "The message."},
					"reply_to": map[string]any{
						"type": "string",
						"description": "Optional: the id of the message you are answering " +
							"(e.g. \"前端#3\"). Filled in automatically when you answer the " +
							"message that just arrived.",
					},
				},
				"required": []string{"to", "text"},
			},
		},
		map[string]any{
			"name": "team_members",
			"description": fmt.Sprintf("List the members of team %q: role, account, working "+
				"directory, whether their session is online, and who the leader is. "+
				"Use it to find out who to ask and where their code lives.", team),
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}
}

func teamMCPCall(name string, rawArgs json.RawMessage, team, role string) (string, error) {
	switch name {
	case "team_send":
		var a struct {
			To      string `json:"to"`
			Text    string `json:"text"`
			ReplyTo string `json:"reply_to"`
		}
		if json.Unmarshal(rawArgs, &a) != nil {
			return "", fmt.Errorf("bad arguments")
		}
		if a.To == "" {
			return "", fmt.Errorf("to is required")
		}
		return teamDeliver(team, role, a.To, a.Text, a.ReplyTo)

	case "team_members":
		return teamRoster(team, role), nil
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

// teamRoster 渲染队里有谁 —— 给模型看的, 所以把"能拿来干活的信息"都写上:
// 谁在线、代码在哪、共享区在哪。
func teamRoster(team, me string) string {
	leader := teamLeader(team)
	var b strings.Builder
	fmt.Fprintf(&b, "Team %q — shared scratch dir: %s\n", team, teamSharedDir(team))
	for _, m := range loadTeamMembers(team) {
		tags := []string{}
		if m.Role == me {
			tags = append(tags, "you")
		}
		if m.Role == leader {
			tags = append(tags, "leader")
		}
		state := "offline"
		if m.alive() {
			state = "online"
		}
		tag := ""
		if len(tags) > 0 {
			tag = " (" + strings.Join(tags, ", ") + ")"
		}
		fmt.Fprintf(&b, "- %s%s: %s, account %s, cwd %s\n", m.Role, tag, state, m.Account, m.Cwd)
	}
	return b.String()
}
