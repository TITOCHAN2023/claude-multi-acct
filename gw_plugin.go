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
	"encoding/json"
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

// writeGatewayPlugin 生成(或刷新)该挂载点的插件目录, 返回其路径。
// self = cc2 自己的绝对路径; monitor 与回复脚本都要调用它。
func writeGatewayPlugin(kinds []string, attachKey, self string, channel bool) (string, error) {
	dir := gwPluginDir(attachKey)
	for _, sub := range []string{".claude-plugin", "monitors", "bin", filepath.Join("skills", "reply")} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return "", err
		}
	}

	manifest, err := json.MarshalIndent(pluginManifest{
		Name:        gwPluginName,
		Description: "Chat gateway (Telegram / WhatsApp / Feishu) wired into this session by cc2",
		Version:     version,
	}, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "plugin.json"), manifest, 0o644); err != nil {
		return "", err
	}

	// channel 模式下入站走 MCP notification, 不需要 monitor
	monitors := []monitorEntry{}
	if !channel {
		for _, k := range kinds {
			p := gwProviderOf(k)
			monitors = append(monitors, monitorEntry{
				Name: "cc2-" + k,
				// shell 引用: attachKey 里有 | 和路径, 必须整个引起来
				Command: fmt.Sprintf("%s gw stream %s --attach %s",
					shellQuote(self), k, shellQuote(attachKey)),
				Description: fmt.Sprintf("incoming %s messages for this session", p.Name()),
			})
		}
	}
	mj, err := json.MarshalIndent(monitors, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "monitors", "monitors.json"), mj, 0o644); err != nil {
		return "", err
	}

	// MCP: 回复走声明式工具, 这是主路径 (bin/ 里的命令只作兜底)
	mcpArgs := []string{"gw", "mcp", "--kinds", strings.Join(kinds, ",")}
	if channel {
		mcpArgs = append(mcpArgs, "--channel", "--attach", attachKey)
	}
	mcp, err := json.MarshalIndent(map[string]any{
		"mcpServers": map[string]any{
			mcpServerKey: map[string]any{"command": self, "args": mcpArgs},
		},
	}, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, ".mcp.json"), mcp, 0o644); err != nil {
		return "", err
	}

	// bin/ 会被加进 Bash 的 PATH, 所以 Claude 可以直接 cc2-reply
	reply := "#!/bin/sh\n# 由 cc2 生成 —— 把回复发回聊天\nexec " + shellQuote(self) + " gw reply \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "bin", "cc2-reply"), []byte(reply), 0o755); err != nil {
		return "", err
	}

	if err := os.WriteFile(filepath.Join(dir, "skills", "reply", "SKILL.md"),
		[]byte(gatewaySkill(kinds)), 0o644); err != nil {
		return "", err
	}

	// 回复要走 Bash, 默认每条都会弹权限框 —— 一次聊天往返点一次确认没法用。
	// 用 --settings 随会话注入一条窄授权(只放行网关自己的回复命令), 不碰用户配置。
	perms, err := json.MarshalIndent(map[string]any{
		"permissions": map[string]any{
			"allow": []string{
				// 回复工具 —— 不放行的话每条回复都要人点一次确认, 网关就没意义了
				mcpToolPerm("chat_reply"),
				mcpToolPerm("chat_send_file"),
				// 兜底的命令形式
				"Bash(" + filepath.Base(self) + " gw reply:*)",
				"Bash(cc2 gw reply:*)",
				"Bash(cc2-reply:*)",
			},
		},
	}, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, gwSessionSettings), perms, 0o644); err != nil {
		return "", err
	}
	return dir, nil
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
	b.WriteString("```\n[WhatsApp] incoming message from 8613800138000@s.whatsapp.net: what's failing in CI? " +
		"-- answer the user's request, then send your reply back with: " +
		"cc2 gw reply ws --chat 8613800138000@s.whatsapp.net \"<your reply>\"\n```\n\n")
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
	dir := gwChannelPluginDir()
	for _, sub := range []string{".claude-plugin", filepath.Join("skills", "reply")} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(gwMarketplaceDir(), ".claude-plugin"), 0o755); err != nil {
		return err
	}

	market, err := json.MarshalIndent(map[string]any{
		"name":        gwMarketplaceName,
		"description": "Local marketplace generated by cc2 for its chat gateway",
		"owner":       map[string]any{"name": "cc2"},
		"plugins": []any{map[string]any{
			"name":        gwPluginName,
			"description": "Chat gateway (Telegram / WhatsApp / Feishu) as a native Claude Code channel",
			"source":      "./" + gwPluginName,
		}},
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(gwMarketplaceDir(), ".claude-plugin", "marketplace.json"), market, 0o644); err != nil {
		return err
	}

	manifest, err := json.MarshalIndent(pluginManifest{
		Name:        gwPluginName,
		Description: "Chat gateway (Telegram / WhatsApp / Feishu) wired into this session by cc2",
		Version:     version,
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "plugin.json"), manifest, 0o644); err != nil {
		return err
	}

	// 不带 --attach / --kinds: 装进去的插件是通用的, 由 MCP server 运行时推导
	mcp, err := json.MarshalIndent(map[string]any{
		"mcpServers": map[string]any{
			mcpServerKey: map[string]any{"command": self, "args": []string{"gw", "mcp", "--channel"}},
		},
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, ".mcp.json"), mcp, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "skills", "reply", "SKILL.md"),
		[]byte(gatewaySkill(gwKinds)), 0o644)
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
		var env []string
		for _, e := range os.Environ() {
			if k, _, _ := strings.Cut(e, "="); k == "CLAUDE_CONFIG_DIR" {
				continue
			}
			env = append(env, e)
		}
		if configDir != "" {
			env = append(env, "CLAUDE_CONFIG_DIR="+configDir)
		}
		cmd.Env = env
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
func channelSettings() (string, error) {
	if err := os.MkdirAll(gwDir(), 0o700); err != nil {
		return "", err
	}
	perms, err := json.MarshalIndent(map[string]any{
		"permissions": map[string]any{"allow": []string{
			mcpToolPerm("chat_reply"),
			mcpToolPerm("chat_send_file"),
		}},
	}, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(gwDir(), "channel-"+gwSessionSettings)
	return path, os.WriteFile(path, perms, 0o644)
}

// pruneGatewayPlugins 清掉不再对应任何活挂载点的插件目录
func pruneGatewayPlugins(live map[string]bool) {
	entries, err := os.ReadDir(gwPluginsRoot())
	if err != nil {
		return
	}
	keep := map[string]bool{}
	for key := range live {
		keep[filepath.Base(gwPluginDir(key))] = true
	}
	for _, e := range entries {
		if !keep[e.Name()] {
			os.RemoveAll(filepath.Join(gwPluginsRoot(), e.Name()))
		}
	}
}
