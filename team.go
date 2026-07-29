// 队伍: 让两个正在跑的 claude 会话互相说话 —— 前端 Agent 和后台 Agent 自己联调,
// 不用人在中间当传声筒。
//
// 机制与聊天网关一致, 只是把"聊天平台"换成了"另一个会话":
//
//	cc2 team stream <队名> --as <角色>   插件的 monitor 跑这个, 每来一条消息打一行 stdout
//	                                    -> Claude Code 把每行当事件推进那个会话
//	team_send / team_members            会话里的 MCP 工具: 发消息 / 看队里有谁
//
// 但这里没有守护进程。网关要守着一个独占的外部连接(一个 bot token 只能被一个进程
// 长轮询), 队伍没有这种东西 —— 每个成员一个 append-only 的信箱文件, 发消息就是
// 追加一行, 收消息就是 tail 那个文件。于是这几种情况全都不用特殊处理:
//
//	对方还没启动 -> 消息躺在它信箱里, 它上线自己读
//	对方崩了     -> 无事发生, 没有连接要清理
//	想看聊了啥   -> cat inbox/前端.jsonl
//	socket 路径 104 字节上限 -> 压根不存在
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------- 落盘布局 ----------
//
//	~/.cc2/.teams/<队名>/
//	  team.json              创建者(队长)与创建时间
//	  members/<角色>.json    名片: 账号 / 目录 / pid   <- team_members() 的数据源
//	  members/<角色>.seq     这个角色发出去的消息计数 (只有它自己写, 因此不用锁)
//	  members/<角色>.read    已经投递进会话的字节偏移
//	  inbox/<角色>.jsonl     别人 append, 本人 tail
//	  shared/                两边都能读写的暂存区 (联调用的契约 / mock / 报错日志)

func teamsRoot() string          { return filepath.Join(cmaHome(), ".teams") }
func teamDir(name string) string { return filepath.Join(teamsRoot(), name) }

func teamMetaPath(name string) string   { return filepath.Join(teamDir(name), "team.json") }
func teamMembersDir(name string) string { return filepath.Join(teamDir(name), "members") }
func teamInboxDir(name string) string   { return filepath.Join(teamDir(name), "inbox") }
func teamSharedDir(name string) string  { return filepath.Join(teamDir(name), "shared") }
func teamLockPath(name string) string   { return filepath.Join(teamDir(name), ".lock") }
func teamInboxPath(t, role string) string {
	return filepath.Join(teamInboxDir(t), role+".jsonl")
}
func teamMemberPath(t, role string) string { return filepath.Join(teamMembersDir(t), role+".json") }
func teamSeqPath(t, role string) string    { return filepath.Join(teamMembersDir(t), role+".seq") }
func teamReadPath(t, role string) string   { return filepath.Join(teamMembersDir(t), role+".read") }

// 广播的收件人
const teamAll = "*"

// validSegment 校验队名/角色 —— 它们都会变成文件名。
// 只挡真正危险的东西: 角色名必须能写"前端"这种中文, 所以不能套用账号名那套 [A-Za-z0-9._-]。
func validSegment(what, s string) error {
	switch {
	case s == "":
		return fmt.Errorf(L("%s cannot be empty", "%s不能为空"), what)
	case len(s) > 64:
		return fmt.Errorf(L("%s is too long (max 64 bytes)", "%s过长 (最多 64 字节)"), what)
	case s == teamAll:
		return fmt.Errorf(L("%q is reserved (it means everyone)", "%q 是保留字 (表示所有人)"), s)
	case strings.ContainsAny(s, `/\`), strings.HasPrefix(s, "."):
		return fmt.Errorf(L("invalid %s %q (no / \\ and no leading dot)",
			"非法%s %q (不能含 / \\ , 不能以 . 开头)"), what, s)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf(L("invalid %s %q (control characters)", "非法%s %q (含控制字符)"), what, s)
		}
	}
	return nil
}

func teamWhat() string { return L("team name", "队名") }
func roleWhat() string { return L("role", "角色") }

// ---------- 队伍与成员 ----------

type teamMeta struct {
	Name    string `json:"name"`
	Founder string `json:"founder"` // 第一个进队的角色
	Created string `json:"created"`
}

type teamMember struct {
	Team    string `json:"team"`
	Role    string `json:"role"`
	Account string `json:"account"`
	Cwd     string `json:"cwd"`
	Pid     int    `json:"pid"`
	Joined  string `json:"joined"`
}

// 会话还活着吗 —— 与网关挂载点同一个判据: cc2 用 syscall.Exec 换成 claude 后 pid 不变
func (m teamMember) alive() bool { return processAlive(m.Pid) }

func loadTeamMeta(name string) (teamMeta, bool) {
	var t teamMeta
	b, err := os.ReadFile(teamMetaPath(name))
	if err != nil || json.Unmarshal(b, &t) != nil {
		return t, false
	}
	return t, true
}

// teamExists 判断队伍是否已经建起来了
func teamExists(name string) bool { _, ok := loadTeamMeta(name); return ok }

// listTeams 列出所有队伍名
func listTeams() []string {
	entries, err := os.ReadDir(teamsRoot())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && teamExists(e.Name()) {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// loadTeamMembers 返回队里所有登记过的成员, 按入队时间排序 —— 顺序决定了谁能顶替队长
func loadTeamMembers(team string) []teamMember {
	entries, err := os.ReadDir(teamMembersDir(team))
	if err != nil {
		return nil
	}
	var out []teamMember
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var m teamMember
		b, err := os.ReadFile(filepath.Join(teamMembersDir(team), e.Name()))
		if err != nil || json.Unmarshal(b, &m) != nil || m.Role == "" {
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Joined < out[j].Joined })
	return out
}

func liveTeamMembers(team string) []teamMember {
	var out []teamMember
	for _, m := range loadTeamMembers(team) {
		if m.alive() {
			out = append(out, m)
		}
	}
	return out
}

// teamLeader 返回当前队长的角色。
//
// 创建者就是队长; 它不在了就由剩下最早入队的顶上 —— 惰性推举, 所以不需要"退出时
// 交接"那条代码路径, 也就没有"队长突然消失"这个特殊情况。队长只用来兜一件事:
// 协作链绕不出来时该找谁去叫人类。
func teamLeader(team string) string {
	live := liveTeamMembers(team)
	if len(live) == 0 {
		if meta, ok := loadTeamMeta(team); ok {
			return meta.Founder
		}
		return ""
	}
	if meta, ok := loadTeamMeta(team); ok {
		for _, m := range live {
			if m.Role == meta.Founder {
				return m.Role
			}
		}
	}
	return live[0].Role
}

// teamJoinSession 把本会话登记成队伍成员; 队伍不存在就顺手建起来。
//
// 一个动词干两件事是刻意的: "第一个进来的人就是建队的人"消掉了 create/join 两个
// 动词各自的错误分支 (join 不存在的队 / create 已存在的队 / 同时 create)。
func teamJoinSession(team, role, account string) (*teamMember, error) {
	if err := validSegment(teamWhat(), team); err != nil {
		return nil, err
	}
	if err := validSegment(roleWhat(), role); err != nil {
		return nil, err
	}
	cwd, _ := os.Getwd()
	m := &teamMember{
		Team: team, Role: role, Account: account, Cwd: cwd,
		Pid:    os.Getpid(), // syscall.Exec 换成 claude 之后仍是这个 pid
		Joined: time.Now().Format(time.RFC3339),
	}

	for _, d := range []string{teamMembersDir(team), teamInboxDir(team), teamSharedDir(team)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}

	var claimErr error
	withFileLock(teamLockPath(team), func() {
		if !teamExists(team) {
			meta := teamMeta{Name: team, Founder: role, Created: m.Joined}
			if err := writeJSON(teamMetaPath(team), meta, 0o600); err != nil {
				claimErr = err
				return
			}
		}
		// 同一个角色已经被另一个活着的会话占着 -> 拒绝。角色既是身份也是地址,
		// 两个会话共用一个地址的话, 消息该进谁的会话就没有答案了。
		if old, ok := loadTeamMember(team, role); ok && old.alive() && old.Pid != m.Pid {
			claimErr = fmt.Errorf(L("role %q in team %q is already taken by account %s in %s (pid %d)",
				"队伍 %[2]q 的角色 %[1]q 已被占用: 账号 %[3]s, 目录 %[4]s (pid %[5]d)"),
				role, team, old.Account, old.Cwd, old.Pid)
			return
		}
		claimErr = writeJSON(teamMemberPath(team, role), m, 0o600)
	})
	if claimErr != nil {
		return nil, claimErr
	}
	return m, nil
}

func loadTeamMember(team, role string) (teamMember, bool) {
	var m teamMember
	b, err := os.ReadFile(teamMemberPath(team, role))
	if err != nil || json.Unmarshal(b, &m) != nil {
		return m, false
	}
	return m, true
}

// withFileLock: O_EXCL 建锁文件, 陈旧锁(>10s)直接抢, 抢不到也不卡死用户。
func withFileLock(p string, fn func()) {
	os.MkdirAll(filepath.Dir(p), 0o700)
	for i := 0; i < 100; i++ {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			defer os.Remove(p)
			fn()
			return
		}
		if fi, e := os.Stat(p); e == nil && time.Since(fi.ModTime()) > 10*time.Second {
			os.Remove(p)
			continue
		}
		time.Sleep(30 * time.Millisecond)
	}
	fn()
}

// ---------- 序号 ----------

// teamNextSeq 取该角色的下一个发信序号。一个角色同时只有一个会话(入队时已经保证),
// 所以这个计数器只有一个写者, 不需要锁。
func teamNextSeq(team, role string) int {
	n := 0
	if b, err := os.ReadFile(teamSeqPath(team, role)); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	n++
	os.MkdirAll(teamMembersDir(team), 0o700)
	os.WriteFile(teamSeqPath(team, role), []byte(strconv.Itoa(n)), 0o600)
	return n
}

// ---------- 子命令 ----------

// cc2 team ls|log|rm|send
func cmdTeam(args []string) {
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	rest := []string{}
	if len(args) > 1 {
		rest = args[1:]
	}
	switch sub {
	case "ls", "list", "":
		teamLsCmd()
	case "log":
		teamLogCmd(rest)
	case "rm", "remove":
		teamRmCmd(rest)
	case "send":
		teamSendCmd(rest)
	case "stream":
		teamStreamCmd(rest)
	case "mcp":
		teamMCPCmd(rest)
	case "help", "-h", "--help":
		teamHelp()
	default:
		die(L("unknown team subcommand %q (see: cc2 team help)",
			"未知 team 子命令 %q (见: cc2 team help)"), sub)
	}
}

func teamHelp() {
	fmt.Print(L(`cc2 team — two claude sessions talking to each other

  cc2 <account> team <name> [role]   join (or create) a team, then start claude
                                     first member becomes the leader
                                     role defaults to the account name
  cc2 team ls                        list teams, members, who is online
  cc2 team log <name> [-n 30]        the whole conversation, oldest first
  cc2 team send <name> --as <role> --to <role> <text...>
  cc2 team rm <name>                 disband (only when nobody is online)

Members talk through append-only mailboxes under ~/.cc2/.teams/<name>/;
~/.cc2/.teams/<name>/shared/ is readable and writable by every member.
`, `cc2 team —— 让两个 claude 会话互相说话

  cc2 <账号> team <队名> [角色]      入队(不存在则建队)并启动 claude
                                     第一个进来的人是队长
                                     不给角色则用账号名
  cc2 team ls                        列出队伍 / 成员 / 谁在线
  cc2 team log <队名> [-n 30]        按时间看整队的消息往来
  cc2 team send <队名> --as <角色> --to <角色> <文本...>
  cc2 team rm <队名>                 解散 (没人在线时才允许)

成员之间靠 ~/.cc2/.teams/<队名>/ 下的 append-only 信箱通信;
~/.cc2/.teams/<队名>/shared/ 是所有成员都能读写的暂存区。
`))
}

func teamLsCmd() {
	teams := listTeams()
	if len(teams) == 0 {
		fmt.Println(L("No teams yet. Create one with: cc2 <account> team <name> [role]",
			"还没有队伍。用 cc2 <账号> team <队名> [角色] 建一个。"))
		return
	}
	for _, t := range teams {
		leader := teamLeader(t)
		members := loadTeamMembers(t)
		fmt.Printf("%s (%d)\n", t, len(members))
		fmt.Printf("    %s%s%s%s%s\n", pad(L("ROLE", "角色"), 14), pad(L("STATE", "状态"), 8),
			pad(L("ACCOUNT", "账号"), 12), pad(L("UNREAD", "积压"), 6), L("DIRECTORY", "目录"))
		for _, m := range members {
			st := L("offline", "离线")
			if m.alive() {
				st = L("online", "在线")
			}
			role := m.Role
			if m.Role == leader {
				role += " ★" // 队长; 与 cc2 ls 一样放在名字后面, 免得前缀把整列顶歪
			}
			fmt.Printf("    %s%s%s%s%s\n", pad(role, 14), pad(st, 8),
				pad(m.Account, 12), pad(strconv.Itoa(teamUnread(t, m.Role)), 6), m.Cwd)
		}
	}
	fmt.Println(L("\n★ = leader (escalates to a human when agents get stuck)",
		"\n★ = 队长 (协作绕不出来时由它去叫人类)"))
}

// teamUnread 还有多少字节没投递进那个会话 —— 离线成员积压了多少一眼可见
func teamUnread(team, role string) int {
	fi, err := os.Stat(teamInboxPath(team, role))
	if err != nil {
		return 0
	}
	n := int(fi.Size()) - teamReadOffset(team, role)
	if n < 0 {
		return 0
	}
	return n
}

func teamLogCmd(args []string) {
	if len(args) == 0 {
		die(L("usage: cc2 team log <name> [-n 30]", "用法: cc2 team log <队名> [-n 30]"))
	}
	team := args[0]
	limit := 30
	for i := 1; i < len(args)-1; i++ {
		if args[i] == "-n" || args[i] == "--limit" {
			if n, err := strconv.Atoi(args[i+1]); err == nil && n > 0 {
				limit = n
			}
		}
	}
	if !teamExists(team) {
		die(L("no such team %q", "没有队伍 %q"), team)
	}
	// 每条消息只在收件人的信箱里存了一份, 所以把所有信箱并起来就是全队的往来
	var all []teamMsg
	for _, m := range loadTeamMembers(team) {
		all = append(all, teamReadInbox(team, m.Role, 0)...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].At < all[j].At })
	if len(all) > limit {
		all = all[len(all)-limit:]
	}
	for _, m := range all {
		fmt.Printf("%s  %s -> %s  [%s hop %d]  %s\n",
			m.At, m.From, m.To, m.ID, m.Hop, flatten(m.Text))
	}
}

func teamRmCmd(args []string) {
	if len(args) == 0 {
		die(L("usage: cc2 team rm <name>", "用法: cc2 team rm <队名>"))
	}
	team := args[0]
	if err := validSegment(teamWhat(), team); err != nil {
		die("%v", err)
	}
	if !teamExists(team) {
		die(L("no such team %q", "没有队伍 %q"), team)
	}
	if live := liveTeamMembers(team); len(live) > 0 {
		die(L("team %q still has %d member(s) online — exit those sessions first",
			"队伍 %q 还有 %d 个成员在线 —— 先退出那些会话"), team, len(live))
	}
	dir := teamDir(team)
	// 护栏: 只删 ~/.cc2/.teams 里的东西
	if rel, err := filepath.Rel(teamsRoot(), dir); err != nil || strings.HasPrefix(rel, "..") {
		die(L("refusing to remove %s", "拒绝删除 %s"), dir)
	}
	if err := os.RemoveAll(dir); err != nil {
		die("%v", err)
	}
	fmt.Printf(L("team %q disbanded.\n", "队伍 %q 已解散。\n"), team)
}

// cc2 team send <队名> --as <角色> --to <角色> <文本...>
// 主要给脚本和排查用; 会话里的 Claude 走 MCP 工具。
func teamSendCmd(args []string) {
	if len(args) == 0 {
		die(L("usage: cc2 team send <name> --as <role> --to <role> <text...>",
			"用法: cc2 team send <队名> --as <角色> --to <角色> <文本...>"))
	}
	team := args[0]
	opt, pos := parseOpts(args[1:])
	text := strings.TrimSpace(strings.Join(pos, " "))
	if opt["as"] == "" || opt["to"] == "" || text == "" {
		die(L("usage: cc2 team send <name> --as <role> --to <role> <text...>",
			"用法: cc2 team send <队名> --as <角色> --to <角色> <文本...>"))
	}
	res, err := teamDeliver(team, opt["as"], opt["to"], text, opt["reply-to"])
	if err != nil {
		die("%v", err)
	}
	fmt.Println(res)
}

// parseOpts 解析 --k v / --k=v, 其余当位置参数。
// 与 gwParseOpts 的区别: 不把第一个位置参数当网关名。
func parseOpts(args []string) (map[string]string, []string) {
	opt := map[string]string{}
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") {
			pos = append(pos, a)
			continue
		}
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
	}
	return opt, pos
}

// ---------- 启动路径 ----------

// teamJoin 是从命令行解析出来的"要入哪个队、当什么角色"
type teamJoin struct {
	Name string
	Role string
}

// splitTeamAt 从 args[i] 开始尝试吃掉 `team <队名> [角色]`, 返回(解析结果, 吃掉几个)。
//
// 角色可省 —— 但只在下一个参数不像"别的东西"时才收: 以 - 开头的是 claude 的参数,
// 网关别名是要接着解析的。这样 `cc2 1 team soc --resume` 和 `cc2 1 team soc tg`
// 都不会把后面那个当成角色。
func splitTeamAt(args []string, i int) (*teamJoin, int) {
	if i >= len(args) || args[i] != "team" || i+1 >= len(args) {
		return nil, 0
	}
	if strings.HasPrefix(args[i+1], "-") {
		return nil, 0 // `cc2 1 team --resume`: 那不是队名, 整段原样透传
	}
	tj := &teamJoin{Name: args[i+1]}
	n := 2
	if i+2 < len(args) {
		if a := args[i+2]; !strings.HasPrefix(a, "-") && gwKindOf(a) == "" {
			tj.Role = a
			n = 3
		}
	}
	return tj, n
}

// splitHead 从参数头部连续吃掉网关别名与 `team <队名> [角色]`, 其余原样透传给 claude。
// 两者顺序不限: `cc2 1 tg team soc 后台` 与 `cc2 1 team soc 后台 tg` 等价。
func splitHead(args []string) ([]string, *teamJoin, []string) {
	var kinds []string
	var tj *teamJoin
	seen := map[string]bool{}
	i := 0
	for i < len(args) {
		if t, n := splitTeamAt(args, i); t != nil {
			if tj == nil {
				tj = t
			}
			i += n
			continue
		}
		k := gwKindOf(args[i])
		if k == "" {
			break
		}
		if !seen[k] {
			seen[k] = true
			kinds = append(kinds, k)
		}
		i++
	}
	return kinds, tj, args[i:]
}

// teamSkill 是队伍的会话内技能。
//
// 用词是刻意的: 网关那头坐着人, 所以技能里写"你必须回复"; 这头是另一个 Agent,
// 同样的措辞会让两边为了礼貌无限对发。所以这里反过来强调"不需要就别回"。
func teamSkill(m *teamMember) string {
	var b strings.Builder
	b.WriteString("---\ndescription: How to work with the other Claude Code sessions on team " +
		m.Team + ". Use whenever a monitor event reports a message from a teammate, or when you " +
		"are blocked on something that belongs to someone else's codebase.\n---\n\n")
	b.WriteString("# Team " + m.Team + "\n\n")
	b.WriteString("You are **" + m.Role + "** on this team. Other members are other Claude Code " +
		"sessions, each running in its own account and its own repository, driven by the same person.\n\n")
	b.WriteString("## Tools\n\n")
	b.WriteString("- `team_members` — who is on the team, what their role is, where their code lives, " +
		"whether their session is online right now.\n")
	b.WriteString("- `team_send` — send a message to a teammate (or `\"*\"` for everyone).\n\n")
	b.WriteString("Incoming messages arrive as monitor events shaped like:\n\n")
	b.WriteString("```\n[team " + m.Team + " · 前端 replying to your 后台#3] the field is order_no, not orderNo\n```\n\n")
	b.WriteString("## When to send\n\n")
	b.WriteString("- You need a fact only their side knows — a request/response shape, an error " +
		"they are seeing, whether they already deployed a change.\n")
	b.WriteString("- You changed something they depend on. Tell them once, concretely.\n")
	b.WriteString("- They asked you a question. Answer it.\n\n")
	b.WriteString("## When NOT to send\n\n")
	b.WriteString("- **Never send acknowledgements** (\"got it\", \"thanks\", \"sounds good\"). The other " +
		"side is an agent, not a person: every message interrupts whatever it is doing, and two " +
		"agents being polite to each other never stops.\n")
	b.WriteString("- Do not ask them something you can find out yourself by reading code or running a command.\n")
	b.WriteString("- If a message needs no answer, just carry on with your own work. Silence is the correct reply.\n\n")
	b.WriteString("## Shared scratch dir\n\n")
	b.WriteString("`" + teamSharedDir(m.Team) + "` is readable and writable by every member. " +
		"Put things there instead of pasting them into messages: API contracts, sample payloads, " +
		"failing request/response dumps, logs. Then send one short message saying what you put there.\n\n")
	b.WriteString("Their working directory (see `team_members`) is NOT in your allowed paths — " +
		"you can see where their code is, but you cannot read or edit it. Ask them instead.\n\n")
	b.WriteString("## If you get stuck\n\n")
	b.WriteString("A collaboration chain is capped at " + strconv.Itoa(teamMaxHop()) + " hops. " +
		"If you hit the cap, `team_send` refuses and the team leader is notified. " +
		"That means the two of you are going in circles — stop messaging and tell the person " +
		"at your terminal what is blocked.\n")
	return b.String()
}

// teamStartFor 入队并把结果打印出来; 没要求入队则返回 nil。
// 入队失败一律 die —— 和网关同理: 你显式要求协作, 静默变成"没接上"比报错更糟。
func teamStartFor(tj *teamJoin, account string) *teamMember {
	if tj == nil {
		return nil
	}
	role := tj.Role
	if role == "" {
		role = account // 不猜"后台"; 用账号名, 确定且两边不会撞
	}
	m, err := teamJoinSession(tj.Name, role, account)
	if err != nil {
		die("%v", err)
	}
	peers := 0
	for _, p := range liveTeamMembers(tj.Name) {
		if p.Role != role {
			peers++
		}
	}
	fmt.Fprintf(os.Stderr, L("▶ joined team %s as %q — %d teammate(s) online, leader %s\n",
		"▶ 已入队 %s, 角色 %q —— 队友在线 %d 人, 队长 %s\n"),
		tj.Name, role, peers, teamLeader(tj.Name))
	if peers == 0 {
		fmt.Fprintln(os.Stderr, L("  (nobody else is here yet — messages you send will wait in their mailbox)",
			"  (队里暂时只有你 —— 你发的消息会躺在对方信箱里等它上线)"))
	}
	fmt.Fprintf(os.Stderr, L("  shared scratch dir: %s\n", "  共享暂存区: %s\n"), teamSharedDir(tj.Name))
	return m
}
