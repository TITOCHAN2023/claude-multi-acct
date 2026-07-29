package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 角色名要能写"前端", 但不能变成路径穿越
func TestValidSegment(t *testing.T) {
	ok := []string{"前端", "backend", "api-v2", "a.b_c", "后台2"}
	for _, s := range ok {
		if err := validSegment("role", s); err != nil {
			t.Errorf("validSegment(%q) = %v, want ok", s, err)
		}
	}
	bad := []string{"", "..", ".hidden", "a/b", `a\b`, "*", strings.Repeat("x", 65), "a\nb"}
	for _, s := range bad {
		if err := validSegment("role", s); err == nil {
			t.Errorf("validSegment(%q) accepted, want rejected", s)
		}
	}
}

func TestSplitHead(t *testing.T) {
	cases := []struct {
		in    []string
		kinds []string
		team  string
		role  string
		rest  []string
	}{
		{[]string{"--resume"}, nil, "", "", []string{"--resume"}},
		{[]string{"team", "soc", "后台"}, nil, "soc", "后台", []string{}},
		// 角色可省 —— 后面那个是 claude 的参数, 不能被当成角色吃掉
		{[]string{"team", "soc", "--resume"}, nil, "soc", "", []string{"--resume"}},
		// 网关别名也不能被当成角色
		{[]string{"team", "soc", "tg"}, []string{"tg"}, "soc", "", []string{}},
		// 顺序不限
		{[]string{"tg", "team", "soc", "前端", "-c"}, []string{"tg"}, "soc", "前端", []string{"-c"}},
		{[]string{"team", "soc", "前端", "ws", "-c"}, []string{"ws"}, "soc", "前端", []string{"-c"}},
		// 只在头部认: 后面的 team 原样透传
		{[]string{"--resume", "team", "soc"}, nil, "", "", []string{"--resume", "team", "soc"}},
		// team 后面没队名 -> 不是入队, 原样透传
		{[]string{"team"}, nil, "", "", []string{"team"}},
	}
	for _, c := range cases {
		kinds, tj, rest := splitHead(c.in)
		team, role := "", ""
		if tj != nil {
			team, role = tj.Name, tj.Role
		}
		if team != c.team || role != c.role || !eq(kinds, c.kinds) || !eq(rest, c.rest) {
			t.Errorf("splitHead(%v) = %v %q/%q %v; want %v %q/%q %v",
				c.in, kinds, team, role, rest, c.kinds, c.team, c.role, c.rest)
		}
	}
}

func eq(a, b []string) bool {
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

// 第一个进队的人是队长; 他不在了由剩下最早入队的顶上 —— 不需要"交接"那条代码路径
func TestTeamLeaderFallsBackToEarliest(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	writeMember(t, "soc", teamMember{Team: "soc", Role: "后台", Pid: 1, Joined: "2026-01-01T00:00:00Z"})
	writeMember(t, "soc", teamMember{Team: "soc", Role: "前端", Pid: os.Getpid(), Joined: "2026-01-02T00:00:00Z"})
	writeMember(t, "soc", teamMember{Team: "soc", Role: "移动", Pid: os.Getpid(), Joined: "2026-01-03T00:00:00Z"})
	writeJSON(teamMetaPath("soc"), teamMeta{Name: "soc", Founder: "后台"}, 0o600)

	// 创建者 pid=1 不是本进程, 视为已退出 -> 由剩下最早入队的 前端 顶上
	if got := teamLeader("soc"); got != "前端" {
		t.Errorf("teamLeader = %q, want 前端 (earliest live member)", got)
	}
	// 创建者回来了就还是它
	writeMember(t, "soc", teamMember{Team: "soc", Role: "后台", Pid: os.Getpid(), Joined: "2026-01-01T00:00:00Z"})
	if got := teamLeader("soc"); got != "后台" {
		t.Errorf("teamLeader = %q, want the founder back", got)
	}
}

// 角色既是身份也是地址: 两个活会话共用一个角色, 消息该进谁的会话就没有答案了
func TestTeamJoinRejectsLiveRoleClash(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	if _, err := teamJoinSession("soc", "后台", "acct1"); err != nil {
		t.Fatal(err)
	}
	// 同一进程重复入队是幂等的 (会话重启不该被自己挡住)
	if _, err := teamJoinSession("soc", "后台", "acct1"); err != nil {
		t.Errorf("re-joining from the same pid should be fine: %v", err)
	}
	// 另一个活着的进程占着同一个角色 -> 必须拒绝 (父进程一定活着且不是自己)
	writeMember(t, "soc", teamMember{Team: "soc", Role: "前端", Pid: os.Getppid(), Joined: "2026-01-01T00:00:00Z"})
	if _, err := teamJoinSession("soc", "前端", "acct2"); err == nil {
		t.Error("a role held by another live session must be refused")
	}
	// 死了的成员可以顶掉
	writeMember(t, "soc", teamMember{Team: "soc", Role: "移动", Pid: 1, Joined: "2026-01-01T00:00:00Z"})
	if _, err := teamJoinSession("soc", "移动", "acct3"); err != nil {
		t.Errorf("a dead member's role should be reclaimable: %v", err)
	}
}

// 第一个进来的人建队并当队长
func TestTeamJoinCreates(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	if teamExists("soc") {
		t.Fatal("team should not exist yet")
	}
	if _, err := teamJoinSession("soc", "后台", "acct1"); err != nil {
		t.Fatal(err)
	}
	meta, ok := loadTeamMeta("soc")
	if !ok || meta.Founder != "后台" {
		t.Fatalf("founder = %+v, want 后台", meta)
	}
	if !isDir(teamSharedDir("soc")) {
		t.Error("shared scratch dir should be created at join time")
	}
}

// 链与跳数从"自己信箱的最后一条"推出来 —— 不让模型自己记
func TestTeamComposeChainAndHop(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	mustJoin(t, "soc", "后台")
	mustJoin(t, "soc", "前端")

	// 后台先开口: 新链, 第 1 跳, 不是回复
	if _, err := teamDeliver("soc", "后台", "前端", "接口返回啥?", ""); err != nil {
		t.Fatal(err)
	}
	got := lastMsg(t, "soc", "前端")
	if got.Hop != 1 || got.Chain != got.ID || got.ReplyTo != "" {
		t.Fatalf("first message = %+v, want hop 1 / new chain / no reply_to", got)
	}
	first := got

	// 前端回过来: 同一条链, 第 2 跳, reply_to 自动指向刚才那条
	if _, err := teamDeliver("soc", "前端", "后台", "order_no", ""); err != nil {
		t.Fatal(err)
	}
	back := lastMsg(t, "soc", "后台")
	if back.Hop != 2 || back.Chain != first.Chain {
		t.Errorf("reply = %+v, want hop 2 on chain %s", back, first.Chain)
	}
	if back.ReplyTo != first.ID {
		t.Errorf("reply_to = %q, want %q — the sender should not have to track this",
			back.ReplyTo, first.ID)
	}
}

// 两个 Agent 原地打转时必须停下来, 并且是队长收到"去叫人类"
func TestTeamHopLimitEscalatesToLeader(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	t.Setenv("CMA_TEAM_MAX_HOP", "3")
	mustJoin(t, "soc", "后台") // 先进队 -> 队长
	mustJoin(t, "soc", "前端")

	var err error
	from, to := "后台", "前端"
	for i := 0; i < 6; i++ {
		if _, err = teamDeliver("soc", from, to, "再看看", ""); err != nil {
			break
		}
		from, to = to, from
	}
	if err == nil {
		t.Fatal("hop limit was not enforced")
	}
	if !strings.Contains(err.Error(), "后台") {
		t.Errorf("the refusal should name the leader to escalate to: %v", err)
	}
	// 队长信箱里要有那条"卡住了"的通知
	var note *teamMsg
	for _, m := range teamReadInbox("soc", "后台", 0) {
		if strings.Contains(m.Text, "STUCK") {
			m := m
			note = &m
		}
	}
	if note == nil {
		t.Fatal("the leader was not notified that the chain is stuck")
	}
	// 通知不能挂在那条已超限的链上, 否则队长一开口就同样被拒 —— 唯一该去叫人的
	// 那个人反倒被封了嘴
	if note.Hop != 1 || note.Chain != note.ID {
		t.Errorf("the stuck notice must start its own chain, got hop %d chain %s (id %s)",
			note.Hop, note.Chain, note.ID)
	}
	if _, err := teamDeliver("soc", "后台", "前端", "我去问人了, 你先停", ""); err != nil {
		t.Errorf("the leader must still be able to speak after being notified: %v", err)
	}
}

// 对方没上线不是错误 —— 消息躺在它信箱里, 这正是选文件而不是 socket 的理由
func TestTeamDeliverToOfflineMember(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	mustJoin(t, "soc", "后台")
	writeMember(t, "soc", teamMember{Team: "soc", Role: "前端", Pid: 1, Joined: "2026-01-01T00:00:00Z"})

	out, err := teamDeliver("soc", "后台", "前端", "起来干活", "")
	if err != nil {
		t.Fatalf("sending to an offline member must not fail: %v", err)
	}
	if !strings.Contains(out, "offline") && !strings.Contains(out, "离线") {
		t.Errorf("the sender should be told the peer is offline, got %q", out)
	}
	if len(teamReadInbox("soc", "前端", 0)) != 1 {
		t.Error("the message should be waiting in the offline member's mailbox")
	}
}

func TestTeamDeliverUnknownRole(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	mustJoin(t, "soc", "后台")
	if _, err := teamDeliver("soc", "后台", "打杂的", "在吗", ""); err == nil {
		t.Error("sending to a non-member must fail loudly")
	}
}

// 广播不该发给自己
func TestTeamBroadcastExcludesSender(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	mustJoin(t, "soc", "后台")
	mustJoin(t, "soc", "前端")
	mustJoin(t, "soc", "移动")
	if _, err := teamDeliver("soc", "后台", teamAll, "接口改了", ""); err != nil {
		t.Fatal(err)
	}
	if n := len(teamReadInbox("soc", "后台", 0)); n != 0 {
		t.Errorf("sender got %d of its own broadcast", n)
	}
	for _, r := range []string{"前端", "移动"} {
		if n := len(teamReadInbox("soc", r, 0)); n != 1 {
			t.Errorf("%s got %d messages, want 1", r, n)
		}
	}
}

// 已投递偏移: 会话重启后不能把旧消息重播一遍
func TestTeamReadOffset(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	mustJoin(t, "soc", "后台")
	mustJoin(t, "soc", "前端")
	teamDeliver("soc", "后台", "前端", "一", "")
	size := fileSize(t, teamInboxPath("soc", "前端"))
	setTeamReadOffset("soc", "前端", size)

	teamDeliver("soc", "后台", "前端", "二", "")
	fresh := teamReadInbox("soc", "前端", teamReadOffset("soc", "前端"))
	if len(fresh) != 1 || fresh[0].Text != "二" {
		t.Errorf("only the undelivered message should come back, got %+v", fresh)
	}
}

// 进会话的那一行必须自包含: 谁说的、回的是自己哪句、怎么回、什么时候别回
func TestRenderTeamInbound(t *testing.T) {
	line := renderTeamInbound("soc", teamMsg{
		ID: "前端#4", From: "前端", To: "后台", Text: "改好了", ReplyTo: "后台#3",
	})
	for _, want := range []string{"soc", "前端", "后台#3", "team_send"} {
		if !strings.Contains(line, want) {
			t.Errorf("rendered line missing %q: %s", want, line)
		}
	}
	// 不能像网关那样硬性要求必答 —— 那会让两个 Agent 无限对发
	if !strings.Contains(line, "do NOT send an acknowledgement") {
		t.Errorf("the line must tell the agent not to send courtesy replies: %s", line)
	}
	// 没有 reply_to 时不能谎称是回复
	plain := renderTeamInbound("soc", teamMsg{ID: "前端#5", From: "前端", Text: "在吗"})
	if strings.Contains(plain, "replying to") {
		t.Errorf("a fresh message must not be rendered as a reply: %s", plain)
	}
}

// 网关和队伍必须合到同一个插件目录 —— claude 的 --settings 只能给一个
func TestSessionPluginMergesGatewayAndTeam(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	tm := &teamMember{Team: "soc", Role: "后台", Account: "1"}
	dir, err := writeSessionPlugin(pluginSpec{
		self: "/opt/cc2", kinds: []string{"tg"}, tm: tm, attach: "1|/p/x",
	})
	if err != nil {
		t.Fatal(err)
	}

	var mcp struct {
		MCPServers map[string]struct{ Args []string } `json:"mcpServers"`
	}
	readJSON(t, filepath.Join(dir, ".mcp.json"), &mcp)
	if _, ok := mcp.MCPServers[mcpServerKey]; !ok {
		t.Error("chat server missing")
	}
	teamArgs := strings.Join(mcp.MCPServers[teamServerKey].Args, " ")
	if !strings.Contains(teamArgs, "team mcp soc --as 后台") {
		t.Errorf("team server args = %q", teamArgs)
	}

	var monitors []monitorEntry
	readJSON(t, filepath.Join(dir, "monitors", "monitors.json"), &monitors)
	if len(monitors) != 2 {
		t.Fatalf("monitors = %d, want one per gateway plus one for the team", len(monitors))
	}

	// 两边的工具都得免确认, 否则每条消息弹一次框
	var settings struct {
		Permissions struct{ Allow []string } `json:"permissions"`
	}
	readJSON(t, filepath.Join(dir, gwSessionSettings), &settings)
	for _, want := range []string{
		mcpToolPerm("chat_reply"),
		mcpToolPermIn(teamServerKey, "team_send"),
		mcpToolPermIn(teamServerKey, "team_members"),
	} {
		if !contains(settings.Permissions.Allow, want) {
			t.Errorf("%s not pre-approved: %v", want, settings.Permissions.Allow)
		}
	}
}

// 只入队不挂网关时, 不该冒出聊天回复那套东西
func TestSessionPluginTeamOnly(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	tm := &teamMember{Team: "soc", Role: "前端", Account: "2"}
	dir, err := writeSessionPlugin(pluginSpec{self: "/opt/cc2", tm: tm, attach: "2|/p/y"})
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Permissions struct{ Allow []string } `json:"permissions"`
	}
	readJSON(t, filepath.Join(dir, gwSessionSettings), &settings)
	if contains(settings.Permissions.Allow, mcpToolPerm("chat_reply")) {
		t.Error("a team-only session must not get chat permissions")
	}
	if exists(filepath.Join(dir, "skills", "reply")) {
		t.Error("a team-only session must not get the gateway reply skill")
	}
	if !exists(filepath.Join(dir, "skills", "teammate", "SKILL.md")) {
		t.Error("the teammate skill is missing")
	}
}

func TestTeamMCPToolsListPeers(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	mustJoin(t, "soc", "后台")
	mustJoin(t, "soc", "前端")
	tools := teamMCPTools("soc", "后台")
	if len(tools) != 2 {
		t.Fatalf("tools = %d, want team_send + team_members", len(tools))
	}
	send := tools[0].(map[string]any)
	props := send["inputSchema"].(map[string]any)["properties"].(map[string]any)
	to := props["to"].(map[string]any)
	enum, _ := to["enum"].([]string)
	if !contains(enum, "前端") || !contains(enum, teamAll) {
		t.Errorf("to enum = %v, want the live peer and the broadcast target", enum)
	}
	if contains(enum, "后台") {
		t.Error("you should not be offered yourself as a recipient")
	}
}

// ---------- helpers ----------

func mustJoin(t *testing.T, team, role string) {
	t.Helper()
	if _, err := teamJoinSession(team, role, "acct-"+role); err != nil {
		t.Fatalf("joining %s as %s: %v", team, role, err)
	}
}

func writeMember(t *testing.T, team string, m teamMember) {
	t.Helper()
	if err := os.MkdirAll(teamMembersDir(team), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(teamMemberPath(team, m.Role), m, 0o600); err != nil {
		t.Fatal(err)
	}
}

func lastMsg(t *testing.T, team, role string) teamMsg {
	t.Helper()
	all := teamReadInbox(team, role, 0)
	if len(all) == 0 {
		t.Fatalf("%s's mailbox is empty", role)
	}
	return all[len(all)-1]
}

func fileSize(t *testing.T, p string) int {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return int(fi.Size())
}
