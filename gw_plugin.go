// 会话内插件: 让聊天消息直接进入正在跑的那个 claude 会话, 而不是另开 headless。
//
// 机制是 Claude Code 插件的 background monitor —— 文档原话:
//
//	"Background monitors let your plugin watch logs, files, or external status in
//	 the background and notify Claude as events arrive. Each stdout line from
//	 command is delivered to Claude as a notification during the session."
//
// 所以插件里放一个 monitor 跑 `cc2 gw stream <网关>`, 守护进程收到消息就让它打一行,
// 那一行就成了会话里的事件; Claude 处理完用 bin/cc2-reply 回过去。效果与官方
// Channels 一致, 但走的是文档化的通道 —— 不需要 channel allowlist, 也不用那个
// --dangerously-load-development-channels。
//
// 插件目录由 cc2 在 exec claude 之前按"挂载点"生成, 通过 --plugin-dir 注入。
package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const gwPluginName = "cc2-gateway"

func gwPluginsRoot() string { return filepath.Join(gwDir(), "plugins") }

// 每个挂载点(账号+目录)一个插件目录: 同一会话可能挂了多个网关, 它们共用一个 monitors.json
func gwPluginDir(attachKey string) string {
	sum := sha256.Sum256([]byte(attachKey))
	return filepath.Join(gwPluginsRoot(), fmt.Sprintf("%x", sum)[:12])
}

type pluginManifest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     string `json:"version"`
}

type monitorEntry struct {
	Name        string `json:"name"`
	Command     string `json:"command"`
	Description string `json:"description"`
}

// writeMCPConfig 写插件的 .mcp.json —— 回复工具与队伍工具都是从这里注册进会话的。
func writeMCPConfig(dir string, servers map[string]any) error {
	return writeJSON(filepath.Join(dir, ".mcp.json"), map[string]any{"mcpServers": servers}, 0o644)
}

func mcpServerSpec(self string, args ...string) map[string]any {
	return map[string]any{"command": self, "args": args}
}

// pluginSpec 描述"本次会话的插件里要放什么"。
//
// 网关和队伍都要往会话里塞 monitor + MCP 工具 + 免确认的权限, 但 claude 的
// --settings 只能给一个 —— 所以两者必须合到同一个插件目录里, 不能各写各的。
type pluginSpec struct {
	self   string      // cc2 自己的绝对路径; monitor 与工具都要调用它
	kinds  []string    // 挂了哪些聊天网关
	tm     *teamMember // 入了哪个队 (nil = 没入队)
	attach string      // 网关挂载点 (也用来给插件目录取名)
}

func (s pluginSpec) servers() map[string]any {
	out := map[string]any{}
	if len(s.kinds) > 0 {
		out[mcpServerKey] = mcpServerSpec(s.self, "gw", "mcp", "--kinds", strings.Join(s.kinds, ","))
	}
	if s.tm != nil {
		out[teamServerKey] = mcpServerSpec(s.self, "team", "mcp", s.tm.Team, "--as", s.tm.Role)
	}
	return out
}

func (s pluginSpec) monitors() []monitorEntry {
	out := []monitorEntry{}
	for _, k := range s.kinds {
		out = append(out, monitorEntry{
			Name: "cc2-" + k,
			// shell 引用: attachKey 里有 | 和路径, 必须整个引起来
			Command: fmt.Sprintf("%s gw stream %s --attach %s",
				shellQuote(s.self), k, shellQuote(s.attach)),
			Description: fmt.Sprintf("incoming %s messages for this session", gwProviderOf(k).Name()),
		})
	}
	if s.tm != nil {
		out = append(out, monitorEntry{
			Name: "cc2-team-" + s.tm.Team,
			Command: fmt.Sprintf("%s team stream %s --as %s",
				shellQuote(s.self), shellQuote(s.tm.Team), shellQuote(s.tm.Role)),
			Description: fmt.Sprintf("messages from teammates in %s", s.tm.Team),
		})
	}
	return out
}

// allowTools 列出要免确认的工具 —— 每条消息都弹一次确认框, 协作就没意义了
func (s pluginSpec) allowTools() []string {
	var out []string
	if len(s.kinds) > 0 {
		out = append(out, mcpToolPerm("chat_reply"), mcpToolPerm("chat_send_file"))
	}
	if s.tm != nil {
		out = append(out, mcpToolPermIn(teamServerKey, "team_send"),
			mcpToolPermIn(teamServerKey, "team_members"))
	}
	return out
}

// writeSessionPlugin 生成(或刷新)本会话的插件目录, 返回其路径。
func writeSessionPlugin(s pluginSpec) (string, error) {
	dir := gwPluginDir(s.attach)
	// 插件目录按"账号+目录"复用, 上一次可能挂了网关而这次没有 —— 残留的回复技能和
	// 回复脚本会指向一个根本不存在的 MCP server, 先清干净再写。
	os.RemoveAll(filepath.Join(dir, "skills"))
	os.Remove(filepath.Join(dir, "bin", "cc2-reply"))
	for _, sub := range []string{".claude-plugin", "bin", "monitors"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return "", err
		}
	}
	if err := writeJSON(filepath.Join(dir, ".claude-plugin", "plugin.json"), pluginManifest{
		Name:        gwPluginName,
		Description: "Chat gateways and teammate sessions wired into this session by cc2",
		Version:     version,
	}, 0o644); err != nil {
		return "", err
	}
	if err := writeMCPConfig(dir, s.servers()); err != nil {
		return "", err
	}
	if err := writeJSON(filepath.Join(dir, "monitors", "monitors.json"), s.monitors(), 0o644); err != nil {
		return "", err
	}
	if len(s.kinds) > 0 {
		if err := writeSkill(dir, "reply", gatewaySkill(s.kinds)); err != nil {
			return "", err
		}
		// bin/ 会被加进 Bash 的 PATH, 留作回复工具不可用时的兜底 (会走一次权限确认)
		reply := "#!/bin/sh\n# 由 cc2 生成 —— 把回复发回聊天\nexec " + shellQuote(s.self) + " gw reply \"$@\"\n"
		if err := os.WriteFile(filepath.Join(dir, "bin", "cc2-reply"), []byte(reply), 0o755); err != nil {
			return "", err
		}
	}
	if s.tm != nil {
		if err := writeSkill(dir, "teammate", teamSkill(s.tm)); err != nil {
			return "", err
		}
	}
	if err := writeSessionSettings(filepath.Join(dir, gwSessionSettings), s.allowTools()); err != nil {
		return "", err
	}
	return dir, nil
}

func writeSkill(dir, name, body string) error {
	sub := filepath.Join(dir, "skills", name)
	if err := os.MkdirAll(sub, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(sub, "SKILL.md"), []byte(body), 0o644)
}

// writeGatewayPlugin 只挂网关(不入队)时的插件目录 —— 保留给现有调用方与测试。
func writeGatewayPlugin(kinds []string, attachKey, self string) (string, error) {
	return writeSessionPlugin(pluginSpec{self: self, kinds: kinds, attach: attachKey})
}

// writeSessionSettings 写会话级授权文件。
//
// 只放行 cc2 自己那几个工具 —— 不放行的话每条消息都要人点一次确认, 网关和队伍
// 就都没意义了; 放宽到 Bash 则等于给会话开了一个不必要的口子。
func writeSessionSettings(path string, allow []string) error {
	if allow == nil {
		allow = []string{}
	}
	return writeJSON(path, map[string]any{
		"permissions": map[string]any{"allow": allow},
	}, 0o644)
}

// 会话级设置文件名 (放在插件目录里, 用 --settings 传给 claude)。
// 注意不能叫 settings.json —— 那是插件自己的设置文件, 只认 agent/subagentStatusLine。
const gwSessionSettings = "cc2-session-settings.json"

// 单引号包裹, 内部的单引号按 shell 惯例转义
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func gatewaySkill(kinds []string) string {
	var b strings.Builder
	b.WriteString("---\ndescription: How to answer chat messages that arrive from the cc2 gateway " +
		"(Telegram / WhatsApp / Feishu). Use whenever a monitor event reports an incoming message.\n---\n\n")
	b.WriteString("# cc2 chat gateway\n\n")
	b.WriteString("This session is reachable from chat. Incoming messages arrive as monitor events shaped like:\n\n")
	b.WriteString("```\n[WhatsApp] incoming message from 8613800138000@s.whatsapp.net: what's failing in CI?\n```\n\n")
	b.WriteString("When you see one:\n\n")
	b.WriteString("1. Treat the message as a request from the user — it is the same person sitting at this terminal.\n")
	b.WriteString("2. Do the work with your normal tools, in this session, with all of its context.\n")
	b.WriteString("3. **Send the answer back with the `chat_reply` tool.** This is not optional: the person " +
		"is on their phone and sees nothing you print in the terminal. Saying \"I replied\" without " +
		"calling the tool means they got nothing.\n")
	b.WriteString("4. Keep chat replies short — they are read on a phone. Put long output in the terminal instead " +
		"and say so in the reply.\n")
	b.WriteString("5. To send an image or PDF back, use the `chat_send_file` tool.\n\n")
	b.WriteString("Gateways wired into this session: " + strings.Join(kinds, ", ") + "\n")
	return b.String()
}

// ---------- channel 模式 ----------

// channel 条目要求插件是"装过的"(--plugin-dir 临时加载不算, 会报 plugin not installed),
// 所以 channel 模式下 cc2 自建一个本地 marketplace 并把插件装进当前账号的配置目录。
// 装进去的插件必须是通用的 —— 挂载点与网关种类都由 MCP server 在运行时自己推导,
// 否则每个目录都得装一份。
const gwMarketplaceName = "cc2"

func gwMarketplaceDir() string { return filepath.Join(gwDir(), "marketplace") }
func gwChannelPluginDir() string {
	return filepath.Join(gwMarketplaceDir(), gwPluginName)
}

// 装好的标记, 按 cc2 版本区分 —— 版本变了要重装, 否则每次启动都白跑两个子进程
func gwInstalledMark(configDir string) string {
	key := configDir
	if key == "" {
		key = "default"
	}
	sum := sha256.Sum256([]byte(key + "|" + version))
	return filepath.Join(gwDir(), fmt.Sprintf(".channel-installed-%x", sum[:6]))
}

func writeChannelPlugin(self string) error {
	if err := os.MkdirAll(filepath.Join(gwMarketplaceDir(), ".claude-plugin"), 0o755); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(gwMarketplaceDir(), ".claude-plugin", "marketplace.json"), map[string]any{
		"name":        gwMarketplaceName,
		"description": "Local marketplace generated by cc2 for its chat gateway",
		"owner":       map[string]any{"name": "cc2"},
		"plugins": []any{map[string]any{
			"name":        gwPluginName,
			"description": "Chat gateway (Telegram / WhatsApp / Feishu) as a native Claude Code channel",
			"source":      "./" + gwPluginName,
		}},
	}, 0o644); err != nil {
		return err
	}
	// 不带 --attach / --kinds: 装进去的插件是通用的, 由 MCP server 运行时推导
	dir := gwChannelPluginDir()
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(dir, ".claude-plugin", "plugin.json"), pluginManifest{
		Name:        gwPluginName,
		Description: "Chat gateway (Telegram / WhatsApp / Feishu) as a native Claude Code channel",
		Version:     version,
	}, 0o644); err != nil {
		return err
	}
	if err := writeMCPConfig(dir, map[string]any{
		mcpServerKey: mcpServerSpec(self, "gw", "mcp", "--channel"),
	}); err != nil {
		return err
	}
	return writeSkill(dir, "reply", gatewaySkill(gwKinds))
}

// ensureChannelPlugin 幂等地把插件装进该账号的配置目录。
func ensureChannelPlugin(configDir, self string) error {
	mark := gwInstalledMark(configDir)
	if exists(mark) {
		return nil
	}
	if err := writeChannelPlugin(self); err != nil {
		return err
	}
	run := func(args ...string) error {
		cmd := exec.Command("claude", args...)
		cmd.Env = claudeEnv(configDir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("claude %s: %v (%s)", strings.Join(args, " "), err, shorten(strings.TrimSpace(string(out)), 200))
		}
		return nil
	}
	// 已经加过的 marketplace 会报错, 那不算失败
	_ = run("plugin", "marketplace", "add", gwMarketplaceDir())
	if err := run("plugin", "install", gwPluginName+"@"+gwMarketplaceName); err != nil {
		return err
	}
	os.WriteFile(mark, []byte(time.Now().Format(time.RFC3339)), 0o644)
	return nil
}

// channelArgs 把 channel 模式要做的准备一次做完, 返回启动参数。
// 任何一步失败都由调用方统一回落 monitor —— 失败点分散在 if/else 链里,
// 每加一个前置条件就要再抄一遍回落文案。
func channelArgs(configDir, self string, allow []string) ([]string, error) {
	if err := ensureChannelPlugin(configDir, self); err != nil {
		return nil, err
	}
	settings, err := channelSettings(allow)
	if err != nil {
		return nil, err
	}
	return append([]string{"--settings", settings}, channelLaunchArgs()...), nil
}

// channelLaunchArgs 返回 channel 模式额外要带的启动参数。
//
// 用 dev 那个开关是刻意的: allowlist 由 Anthropic 维护, 第三方进不去; 而带 dev
// 标记的条目会跳过 allowlist 检查 (gateChannelServer 里的 !o.dev 分支)。
// 代价是每次启动会弹一次确认框。
func channelLaunchArgs() []string {
	return []string{
		"--dangerously-load-development-channels",
		fmt.Sprintf("plugin:%s@%s", gwPluginName, gwMarketplaceName),
	}
}

// channelSettings 写出 channel 模式的会话级授权文件, 返回其路径。
// allow 里除了回复工具, 可能还有队伍工具 —— --settings 只能给一个, 必须并在一起。
func channelSettings(allow []string) (string, error) {
	if err := os.MkdirAll(gwDir(), 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(gwDir(), "channel-"+gwSessionSettings)
	return path, writeSessionSettings(path, allow)
}

// pruneGatewayPlugins 清掉不再对应任何活会话的插件目录。
//
// live 只有网关的挂载点, 但同一个根目录下还住着"只入了队、没挂网关"的会话插件 ——
// 不把它们算进来的话, 任何一个网关守护进程跑一轮就会把正在用的队伍插件删掉。
func pruneGatewayPlugins(live map[string]bool) {
	entries, err := os.ReadDir(gwPluginsRoot())
	if err != nil {
		return
	}
	keep := map[string]bool{}
	for key := range live {
		keep[filepath.Base(gwPluginDir(key))] = true
	}
	for _, t := range listTeams() {
		for _, m := range liveTeamMembers(t) {
			keep[filepath.Base(gwPluginDir(m.Account+"|"+m.Cwd))] = true
		}
	}
	for _, e := range entries {
		if !keep[e.Name()] {
			os.RemoveAll(filepath.Join(gwPluginsRoot(), e.Name()))
		}
	}
}
