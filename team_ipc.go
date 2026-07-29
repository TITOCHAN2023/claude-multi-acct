// 队伍的消息通道: append-only 信箱文件。
//
// 发消息 = 往对方的 inbox/<角色>.jsonl 追加一行 JSON。
// 收消息 = tail 自己的信箱, 每来一行打一行 stdout -> Claude Code 把它推进会话。
//
// 链与跳数由这里算, 不让模型自己记: 模型记不住, 而"我这条消息接在哪条链上"完全
// 可以从"自己信箱里最后一条"推出来。超过跳数上限就拒发并通知队长去叫人类。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

type teamMsg struct {
	ID      string `json:"id"` // "<角色>#<n>", 全队唯一 (每个角色自己发号)
	From    string `json:"from"`
	To      string `json:"to"`
	Text    string `json:"text"`
	ReplyTo string `json:"reply_to,omitempty"` // 回的是对方哪条
	Chain   string `json:"chain"`              // 这条协作链的第一条消息的 ID
	Hop     int    `json:"hop"`
	At      string `json:"at"`
}

// 一条链最多几跳。两个 Agent 一来一回算两跳, 12 跳够正常联调用了;
// 真绕不出来说明它们在原地打转, 该叫人了。
func teamMaxHop() int {
	if n, err := strconv.Atoi(os.Getenv("CMA_TEAM_MAX_HOP")); err == nil && n > 0 {
		return n
	}
	return 12
}

// 距上一条入站消息超过这个时间, 就当是新话题另起一条链 —— 否则人在终端里换了
// 个题目继续干, 跳数还挂在几小时前那条链上, 迟早无缘无故被判超限。
func teamChainWindow() time.Duration { return envSeconds("CMA_TEAM_CHAIN_WINDOW", 10*time.Minute) }

// ---------- 读写 ----------

// teamAppend 往收件人的信箱追加一行。O_APPEND 下一次小写入是原子的, 所以多个
// 发件人同时写同一个信箱也不会串行。
func teamAppend(team, to string, m teamMsg) error {
	if err := os.MkdirAll(teamInboxDir(team), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(teamInboxPath(team, to), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(b, '\n'))
	return err
}

// teamScanInbox 从 off 字节处读出消息, 并返回读完之后的新偏移。
//
// 新偏移是"最后一个换行符之后"而不是文件大小: 发件人可能正写到一半, 那半行必须
// 留到下一轮。用文件大小当偏移会把半行吞掉, 或者把整行重播一遍。
func teamScanInbox(team, role string, off int) ([]teamMsg, int) {
	f, err := os.Open(teamInboxPath(team, role))
	if err != nil {
		return nil, off
	}
	defer f.Close()
	if _, err := f.Seek(int64(off), 0); err != nil {
		return nil, off
	}
	// 单次最多读 8MB —— 信箱会一直长, 但一次投递不该把内存吃光
	b, err := io.ReadAll(io.LimitReader(f, 8*1024*1024))
	if err != nil || len(b) == 0 {
		return nil, off
	}
	end := strings.LastIndexByte(string(b), '\n')
	if end < 0 {
		return nil, off // 一整行都还没写完
	}
	var out []teamMsg
	for _, line := range strings.Split(string(b[:end]), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m teamMsg
		if json.Unmarshal([]byte(line), &m) == nil && m.ID != "" {
			out = append(out, m)
		}
	}
	return out, off + end + 1
}

// teamReadInbox 从 off 字节处开始读出信箱里的消息。
func teamReadInbox(team, role string, off int) []teamMsg {
	msgs, _ := teamScanInbox(team, role, off)
	return msgs
}

// teamLastInbound 返回自己信箱里的最后一条 —— 链与跳数就是从它推出来的
func teamLastInbound(team, role string) (teamMsg, bool) {
	fi, err := os.Stat(teamInboxPath(team, role))
	if err != nil {
		return teamMsg{}, false
	}
	// 只回看尾部: 信箱会一直长, 但"最后一条"永远在末尾
	off := int(fi.Size()) - 64*1024
	if off < 0 {
		off = 0
	}
	all := teamReadInbox(team, role, off)
	if len(all) == 0 {
		return teamMsg{}, false
	}
	return all[len(all)-1], true
}

// 已投递偏移: monitor 打完一行就推进它, 所以会话重启后不会把旧消息重播一遍
func teamReadOffset(team, role string) int {
	b, err := os.ReadFile(teamReadPath(team, role))
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

func setTeamReadOffset(team, role string, off int) {
	os.MkdirAll(teamMembersDir(team), 0o700)
	os.WriteFile(teamReadPath(team, role), []byte(strconv.Itoa(off)), 0o600)
}

// ---------- 发送 ----------

// teamCompose 决定这条消息挂在哪条链上、第几跳、回的是对方哪条。
//
// 全部从"自己信箱的最后一条"推导: 会话一次只处理一件事, 所以"我手头这条入站消息"
// 就是信箱里最后那条。两人队里这是精确的; 三人以上是近似 —— 但它只影响跳数统计
// 和那句"回复了你 #N"的显示, 不影响消息投递。
func teamCompose(team, from, to, text, replyTo string) teamMsg {
	m := teamMsg{
		From: from, To: to, Text: text, ReplyTo: replyTo,
		Hop: 1,
		At:  time.Now().Format(time.RFC3339Nano),
	}
	m.ID = fmt.Sprintf("%s#%d", from, teamNextSeq(team, from))
	m.Chain = m.ID

	last, ok := teamLastInbound(team, from)
	if ok {
		if at, err := time.Parse(time.RFC3339Nano, last.At); err == nil {
			ok = time.Since(at) <= teamChainWindow()
		}
	}
	if !ok {
		return m
	}
	m.Chain = last.Chain
	m.Hop = last.Hop + 1
	// 回给刚问我的那个人, 才算"回复"; 顺手告诉别人则不是
	if m.ReplyTo == "" && last.From == to {
		m.ReplyTo = last.ID
	}
	return m
}

// teamDeliver 发一条消息, 返回给调用方看的一句话。
// to == "*" 表示广播给所有其他成员。
func teamDeliver(team, from, to, text, replyTo string) (string, error) {
	if !teamExists(team) {
		return "", fmt.Errorf(L("no such team %q", "没有队伍 %q"), team)
	}
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%s", L("text is required", "文本不能为空"))
	}
	targets, err := teamTargets(team, from, to)
	if err != nil {
		return "", err
	}

	m := teamCompose(team, from, to, text, replyTo)
	if m.Hop > teamMaxHop() {
		return "", teamEscalate(team, from, m)
	}

	var sent, offline []string
	for _, t := range targets {
		one := m
		one.To = t.Role
		if err := teamAppend(team, t.Role, one); err != nil {
			return "", err
		}
		if t.alive() {
			sent = append(sent, t.Role)
		} else {
			offline = append(offline, t.Role)
		}
	}

	out := fmt.Sprintf(L("Sent %s to %s.", "已发送 %s 给 %s。"), m.ID, strings.Join(sent, ", "))
	if len(sent) == 0 {
		out = fmt.Sprintf(L("Sent %s.", "已发送 %s。"), m.ID)
	}
	if len(offline) > 0 {
		out += fmt.Sprintf(L(" %s is offline — it is waiting in their mailbox and will be delivered when that session starts.",
			" %s 当前离线 —— 消息已留在它信箱里, 它启动时会收到。"), strings.Join(offline, ", "))
	}
	return out, nil
}

// teamTargets 把收件人解析成具体成员; 广播时排除自己。
func teamTargets(team, from, to string) ([]teamMember, error) {
	members := loadTeamMembers(team)
	if to == teamAll {
		var out []teamMember
		for _, m := range members {
			if m.Role != from {
				out = append(out, m)
			}
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("%s", L("you are the only member of this team",
				"这队里目前只有你一个人"))
		}
		return out, nil
	}
	for _, m := range members {
		if m.Role == to {
			return []teamMember{m}, nil
		}
	}
	var roles []string
	for _, m := range members {
		roles = append(roles, m.Role)
	}
	return nil, fmt.Errorf(L("no member %q in team %q (members: %s)",
		"队伍 %[2]q 里没有 %[1]q 这个角色 (成员: %[3]s)"), to, team, strings.Join(roles, ", "))
}

// teamEscalate 链绕不出来了: 拒发, 并往队长信箱塞一条, 由它去叫人类。
//
// 为什么是队长: 需要一个确定的人负责, 否则每个成员都以为别人会去叫, 或者都去叫。
func teamEscalate(team, from string, m teamMsg) error {
	leader := teamLeader(team)
	msg := fmt.Sprintf(L("STUCK: collaboration chain %s hit %d hops without resolving. "+
		"%s wanted to send: %s",
		"卡住了: 协作链 %s 已经走了 %d 跳还没收敛。%s 本来要发的是: %s"),
		m.Chain, m.Hop, from, shorten(flatten(m.Text), 200))

	told := ""
	if leader != "" && leader != from {
		// 这条通知必须自成一条链: 挂在那条已经超限的链上的话, 队长一开口就同样被
		// 判超限, 于是唯一该去叫人的那个人反倒被封了嘴。
		note := teamMsg{
			ID:   fmt.Sprintf("%s#%d", from, teamNextSeq(team, from)),
			From: from, To: leader, Text: msg,
			At: time.Now().Format(time.RFC3339Nano),
		}
		note.Chain, note.Hop = note.ID, 1
		teamAppend(team, leader, note)
		told = fmt.Sprintf(L(" (the team leader %q has been told)",
			" (已经通知队长 %q)"), leader)
	}
	return fmt.Errorf(L("refusing to send. %s The two of you are going in circles — stop "+
		"messaging and tell the person at your terminal what is blocked.%s",
		"拒绝发送。%s 你们在原地打转 —— 别再发消息了, 直接告诉终端前的人卡在哪。%s"),
		msg, told)
}

// ---------- 收 ----------

// cc2 team stream <队名> --as <角色>
// 插件的 monitor 跑这个: tail 自己的信箱, 每条打一行 —— Claude Code 会把 monitor
// 的每行 stdout 当作事件推进正在跑的会话。
func teamStreamCmd(args []string) {
	if len(args) == 0 {
		die(L("usage: cc2 team stream <name> --as <role>", "用法: cc2 team stream <队名> --as <角色>"))
	}
	team := args[0]
	opt, _ := parseOpts(args[1:])
	role := opt["as"]
	if role == "" {
		die(L("usage: cc2 team stream <name> --as <role>", "用法: cc2 team stream <队名> --as <角色>"))
	}
	poll := envSeconds("CMA_TEAM_POLL", time.Second)
	off := teamReadOffset(team, role)
	for {
		// 信箱被清了 (cc2 team rm 之后重建) -> 从头来
		if fi, err := os.Stat(teamInboxPath(team, role)); err == nil && int(fi.Size()) < off {
			off = 0
		}
		msgs, next := teamScanInbox(team, role, off)
		for _, m := range msgs {
			fmt.Println(renderTeamInbound(team, m))
		}
		if next != off {
			off = next
			setTeamReadOffset(team, role, off)
		}
		time.Sleep(poll)
	}
}

// renderTeamInbound 把一条队内消息渲染成给 Claude 看的一行。
// 必须自包含: Claude 只看到这一行, 得知道是谁说的、回的是自己哪句、怎么回。
// (自己是谁不用写进来 —— 技能里已经说了, 每行再重复一遍是噪音。)
func renderTeamInbound(team string, m teamMsg) string {
	head := fmt.Sprintf(L("new message %s", "新消息 %s"), m.ID)
	if m.ReplyTo != "" {
		head = fmt.Sprintf(L("replying to your %s", "回复了你的 %s"), m.ReplyTo)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[team %s · %s %s] %s", team, m.From, head, flatten(m.Text))
	// 明确指向工具 —— 模型对声明式工具的调用远比"记得待会儿去发一条"可靠。
	// 但不能像网关那样硬性要求必答: 那头坐着的是人, 这头是另一个 Agent,
	// 一句客套就能让两边无限对发。
	fmt.Fprintf(&b, " -- If this needs an answer, reply with the team_send tool "+
		"(team=%q, to=%q). If it does not, just carry on with your own work — "+
		"do NOT send an acknowledgement, the other side is an agent and will loop.",
		team, m.From)
	return b.String()
}
