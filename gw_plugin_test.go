package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShellQuote(t *testing.T) {
	// monitor 的 command 是被 shell eval 的, 引用错了就静默不启动
	for in, want := range map[string]string{
		"/usr/bin/cc2":  `'/usr/bin/cc2'`,
		"/a b/cc2":      `'/a b/cc2'`,
		"acct|/p/x":     `'acct|/p/x'`,
		"it's":          `'it'\''s'`,
		"a$(rm -rf /)b": `'a$(rm -rf /)b'`,
		"`whoami`":      "'`whoami`'",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestNormMode(t *testing.T) {
	for in, want := range map[string]string{
		"monitor": gwModeMonitor, "": gwModeMonitor, "compat": gwModeMonitor,
		"channel": gwModeChannel, "native": gwModeChannel, "OFFICIAL": gwModeChannel,
		"nonsense": "",
	} {
		if got := normMode(in); got != want {
			t.Errorf("normMode(%q) = %q, want %q", in, got, want)
		}
	}
	// 默认必须是 monitor —— channel 要带 --dangerously- 开关, 不能悄悄启用
	if (&gwCreds{}).mode() != gwModeMonitor {
		t.Error("default mode must be monitor")
	}
	if (&gwCreds{Mode: "garbage"}).mode() != gwModeMonitor {
		t.Error("an unparseable stored mode must fall back to monitor")
	}
	if (&gwCreds{Mode: "channel"}).mode() != gwModeChannel {
		t.Error("channel mode should stick")
	}
}

// 工具的权限规则名必须与 claude 的实际命名一致, 否则每条回复都弹确认框
func TestMcpToolPermName(t *testing.T) {
	got := mcpToolPerm("chat_reply")
	want := "mcp__plugin_cc2-gateway_chat__chat_reply"
	if got != want {
		t.Errorf("mcpToolPerm = %q, want %q", got, want)
	}
}

func TestWriteGatewayPluginMonitorMode(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	dir, err := writeGatewayPlugin([]string{"tg", "ws"}, "acct|/p/x", "/opt/cc2", false)
	if err != nil {
		t.Fatal(err)
	}

	var manifest pluginManifest
	readJSON(t, filepath.Join(dir, ".claude-plugin", "plugin.json"), &manifest)
	if manifest.Name != gwPluginName {
		t.Errorf("plugin name = %q", manifest.Name)
	}

	var monitors []monitorEntry
	readJSON(t, filepath.Join(dir, "monitors", "monitors.json"), &monitors)
	if len(monitors) != 2 {
		t.Fatalf("monitors = %d, want one per gateway", len(monitors))
	}
	for _, m := range monitors {
		if !strings.Contains(m.Command, "gw stream") || !strings.Contains(m.Command, "'acct|/p/x'") {
			t.Errorf("monitor command missing the attach key: %q", m.Command)
		}
	}

	// 回复工具必须预授权, 否则每条回复都要人点确认
	var settings struct {
		Permissions struct{ Allow []string } `json:"permissions"`
	}
	readJSON(t, filepath.Join(dir, gwSessionSettings), &settings)
	if !contains(settings.Permissions.Allow, mcpToolPerm("chat_reply")) {
		t.Errorf("reply tool not pre-approved: %v", settings.Permissions.Allow)
	}

	if fi, err := os.Stat(filepath.Join(dir, "bin", "cc2-reply")); err != nil {
		t.Error("bin/cc2-reply missing")
	} else if fi.Mode().Perm()&0o111 == 0 {
		t.Error("bin/cc2-reply is not executable")
	}
}

// channel 模式不需要 monitor —— 入站走 MCP notification
func TestWriteGatewayPluginChannelModeHasNoMonitors(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	dir, err := writeGatewayPlugin([]string{"tg"}, "acct|/p/x", "/opt/cc2", true)
	if err != nil {
		t.Fatal(err)
	}
	var monitors []monitorEntry
	readJSON(t, filepath.Join(dir, "monitors", "monitors.json"), &monitors)
	if len(monitors) != 0 {
		t.Errorf("channel mode should have no monitors, got %v", monitors)
	}
	var mcp struct {
		MCPServers map[string]struct{ Args []string } `json:"mcpServers"`
	}
	readJSON(t, filepath.Join(dir, ".mcp.json"), &mcp)
	srv, ok := mcp.MCPServers[mcpServerKey]
	if !ok {
		t.Fatalf("mcp server %q missing: %v", mcpServerKey, mcp.MCPServers)
	}
	if !contains(srv.Args, "--channel") {
		t.Errorf("channel mode must pass --channel: %v", srv.Args)
	}
}

func TestChannelLaunchArgs(t *testing.T) {
	args := channelLaunchArgs()
	// 必须是 plugin:<名字>@<市场> 这个带标签的形式, 否则 claude 直接拒收
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--dangerously-load-development-channels") {
		t.Errorf("missing the dev-channels flag: %v", args)
	}
	if !strings.Contains(joined, "plugin:"+gwPluginName+"@"+gwMarketplaceName) {
		t.Errorf("channel entry must be tagged plugin:<name>@<marketplace>, got %v", args)
	}
}

func TestWriteChannelPluginMarketplace(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	if err := writeChannelPlugin("/opt/cc2"); err != nil {
		t.Fatal(err)
	}
	var m struct {
		Name    string `json:"name"`
		Plugins []struct {
			Name   string `json:"name"`
			Source string `json:"source"`
		} `json:"plugins"`
	}
	readJSON(t, filepath.Join(gwMarketplaceDir(), ".claude-plugin", "marketplace.json"), &m)
	if m.Name != gwMarketplaceName {
		t.Errorf("marketplace name = %q, want %q", m.Name, gwMarketplaceName)
	}
	if len(m.Plugins) != 1 || m.Plugins[0].Name != gwPluginName {
		t.Fatalf("marketplace should list the gateway plugin, got %+v", m.Plugins)
	}

	// 装进去的插件必须是通用的: 不能把某次会话的挂载点烤进去
	var mcp struct {
		MCPServers map[string]struct{ Args []string } `json:"mcpServers"`
	}
	readJSON(t, filepath.Join(gwChannelPluginDir(), ".mcp.json"), &mcp)
	args := strings.Join(mcp.MCPServers[mcpServerKey].Args, " ")
	if strings.Contains(args, "--attach") || strings.Contains(args, "--kinds") {
		t.Errorf("installed plugin must stay generic, got args %q", args)
	}
}

// 挂载点由 MCP server 自己从环境推导 —— 这是插件能装一次给所有目录用的前提
func TestDeriveAttachKey(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	t.Setenv("CLAUDE_CONFIG_DIR", "/home/me/.cc2/work2")
	got := deriveAttachKey()
	if !strings.HasPrefix(got, "work2|") {
		t.Errorf("account not derived from CLAUDE_CONFIG_DIR: %q", got)
	}

	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if got := deriveAttachKey(); !strings.HasPrefix(got, "default|") {
		t.Errorf("no CLAUDE_CONFIG_DIR should mean the default account: %q", got)
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
