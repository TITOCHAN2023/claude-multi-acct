// 飞书 / Lark 网关: 开放平台"自建应用" + websocket 长连接。
//
// 长连接的好处是这台机器不需要公网地址、不用配回调 URL、也不用内网穿透 ——
// 官方 SDK 主动连出去。免费。
//
// 登录 = app_id + app_secret; 配对 = 你在飞书里 @ 或私聊这个机器人发一条消息,
// 把该会话 (chat_id) 加进白名单。
//
// 应用侧需要:
//   - 开放平台 ▸ 事件与回调 ▸ 订阅方式选"使用长连接接收事件"
//   - 添加事件 im.message.receive_v1
//   - 权限: im:message (接收) 与 im:message:send_as_bot (发送)
//   - 机器人能力打开, 并发布版本
//
// 发消息与凭证校验走标准库 HTTP (tenant_access_token), SDK 只负责长连接。
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

type fsProvider struct{}

func (fsProvider) Kind() string { return gwFeishu }
func (fsProvider) Name() string { return "Feishu" }
func (fsProvider) MaxLen() int  { return 3000 }

const fsBase = "https://open.feishu.cn/open-apis"

// 飞书这边的代理设置由 fsApply 在每次登录/校验前装好 (SDK 的长连接读环境变量)
var fsClient = &http.Client{Timeout: 15 * time.Second}

// fsApply 把凭证里的代理设置套到本包的 HTTP 客户端上。
// 注意: 长连接由官方 SDK 建立, 它只认环境变量, 所以 --proxy 只影响这里的 REST 调用。
func fsApply(c *gwCreds) {
	fsClient = gwHTTPClient(c, 15*time.Second)
}

// ---------- tenant_access_token (带过期缓存) ----------

var (
	fsTokMu  sync.Mutex
	fsTok    string
	fsTokExp time.Time
)

func fsToken(c *gwCreds) (string, error) {
	fsTokMu.Lock()
	defer fsTokMu.Unlock()
	if fsTok != "" && time.Now().Before(fsTokExp) {
		return fsTok, nil
	}
	body, _ := json.Marshal(map[string]string{
		"app_id":     c.field("app_id"),
		"app_secret": c.field("app_secret"),
	})
	var r struct {
		Code   int    `json:"code"`
		Msg    string `json:"msg"`
		Token  string `json:"tenant_access_token"`
		Expire int    `json:"expire"`
	}
	if err := fsPost(fsBase+"/auth/v3/tenant_access_token/internal", "", body, &r); err != nil {
		return "", err
	}
	if r.Code != 0 {
		return "", fmt.Errorf("feishu: %s (code %d)", r.Msg, r.Code)
	}
	fsTok = r.Token
	// 提前 60s 过期, 免得卡在边界上
	fsTokExp = time.Now().Add(time.Duration(max(r.Expire-60, 60)) * time.Second)
	return fsTok, nil
}

func fsPost(url, token string, body []byte, out any) error {
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return fsDo(req, out)
}

func fsGet(url, token string, out any) error {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return fsDo(req, out)
}

func fsDo(req *http.Request, out any) error {
	resp, err := fsClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if json.Unmarshal(b, out) != nil {
		return fmt.Errorf("feishu: %s", strings.TrimSpace(string(b)))
	}
	return nil
}

// ---------- provider ----------

func (fsProvider) Login(c *gwCreds, opt map[string]string, in *bufio.Reader) error {
	id, secret := opt["app-id"], opt["app-secret"]
	if id == "" || secret == "" {
		fmt.Println(L("  create a self-built app at open.feishu.cn, enable the bot, subscribe to",
			"  在 open.feishu.cn 建一个自建应用, 打开机器人能力, 事件订阅选\"使用长连接接收事件\","))
		fmt.Println(L("  im.message.receive_v1 over a *long connection*, and grant im:message + im:message:send_as_bot.",
			"  添加事件 im.message.receive_v1, 并授予权限 im:message 与 im:message:send_as_bot。"))
	}
	if id == "" {
		id = ask(in, L("  app id", "  app id"), c.field("app_id"))
	}
	if secret == "" {
		secret = ask(in, L("  app secret", "  app secret"), c.field("app_secret"))
	}
	if strings.TrimSpace(id) == "" || strings.TrimSpace(secret) == "" {
		return fmt.Errorf("%s", L("app id and app secret are required", "app id 与 app secret 都不能为空"))
	}
	c.setField("app_id", strings.TrimSpace(id))
	c.setField("app_secret", strings.TrimSpace(secret))
	// 换了应用就把缓存的 token 作废
	fsTokMu.Lock()
	fsTok, fsTokExp = "", time.Time{}
	fsTokMu.Unlock()
	return nil
}

func (fsProvider) Verify(c *gwCreds) (string, error) {
	if c.field("app_id") == "" || c.field("app_secret") == "" {
		return "", fmt.Errorf("%s", L("no app id / app secret stored", "没有存下 app id / app secret"))
	}
	fsApply(c)
	tok, err := fsToken(c)
	if err != nil {
		return "", fmt.Errorf("%v%s", err, proxyHint(c))
	}
	var r struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Bot  struct {
			AppName string `json:"app_name"`
			OpenID  string `json:"open_id"`
		} `json:"bot"`
	}
	if err := fsGet(fsBase+"/bot/v3/info", tok, &r); err != nil {
		return "", err
	}
	if r.Code != 0 {
		return "", fmt.Errorf("feishu: %s (code %d)", r.Msg, r.Code)
	}
	if r.Bot.AppName != "" {
		return r.Bot.AppName, nil
	}
	return c.field("app_id"), nil
}

func (fsProvider) Send(c *gwCreds, chatID, text string) error {
	tok, err := fsToken(c)
	if err != nil {
		return err
	}
	content, _ := json.Marshal(map[string]string{"text": text})
	body, _ := json.Marshal(map[string]string{
		"receive_id": chatID,
		"msg_type":   "text",
		"content":    string(content),
	})
	var r struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := fsPost(fsBase+"/im/v1/messages?receive_id_type=chat_id", tok, body, &r); err != nil {
		return err
	}
	if r.Code != 0 {
		return fmt.Errorf("feishu: %s (code %d)", r.Msg, r.Code)
	}
	return nil
}

// 把一条 im.message.receive_v1 事件转成 gwMsg; 非文本消息返回 false。
func fsToMsg(e *larkim.P2MessageReceiveV1) (gwMsg, bool) {
	if e == nil || e.Event == nil || e.Event.Message == nil {
		return gwMsg{}, false
	}
	m := e.Event.Message
	if m.MessageType == nil || *m.MessageType != "text" || m.Content == nil || m.ChatId == nil {
		return gwMsg{}, false
	}
	var content struct {
		Text string `json:"text"`
	}
	if json.Unmarshal([]byte(*m.Content), &content) != nil || content.Text == "" {
		return gwMsg{}, false
	}
	// 群里 @机器人 会带上 @_user_1 这样的占位符, 去掉
	text := strings.TrimSpace(strings.NewReplacer(
		"@_user_1", "", "@_user_2", "", "@_user_3", "", "@_all", "").Replace(content.Text))
	if text == "" {
		return gwMsg{}, false
	}
	user := ""
	if e.Event.Sender != nil && e.Event.Sender.SenderId != nil && e.Event.Sender.SenderId.OpenId != nil {
		user = *e.Event.Sender.SenderId.OpenId
	}
	return gwMsg{ChatID: *m.ChatId, UserID: user, Text: text}, true
}

// 起一条长连接, 每条文本消息交给 onMsg。Start 内部是 select{} 永不返回,
// 所以放 goroutine 里, 由调用方通过 ctx 决定何时收工。
func fsConnect(ctx context.Context, c *gwCreds, onMsg func(gwMsg)) <-chan error {
	handler := dispatcher.NewEventDispatcher("", "").
		OnP2MessageReceiveV1(func(_ context.Context, e *larkim.P2MessageReceiveV1) error {
			if m, ok := fsToMsg(e); ok {
				onMsg(m)
			}
			return nil
		})
	cli := larkws.NewClient(c.field("app_id"), c.field("app_secret"),
		larkws.WithEventHandler(handler),
		larkws.WithAutoReconnect(true),
		larkws.WithLogLevel(larkcore.LogLevelError),
	)
	errCh := make(chan error, 1)
	go func() { errCh <- cli.Start(ctx) }()
	return errCh
}

func (fsProvider) Run(ctx context.Context, c *gwCreds, onMsg func(gwMsg)) error {
	errCh := fsConnect(ctx, c, onMsg)
	gwLog(L("Feishu long connection starting (no public URL needed)",
		"飞书长连接建立中 (不需要公网地址)"))
	select {
	case <-ctx.Done():
		return nil
	case err := <-errCh:
		return err
	}
}

func (fsProvider) Pair(c *gwCreds, d time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()

	got := make(chan gwMsg, 4)
	errCh := fsConnect(ctx, c, func(m gwMsg) {
		select {
		case got <- m:
		default:
		}
	})
	fmt.Printf(L("  → in Feishu, send the bot a direct message (waiting up to %s)…\n",
		"  → 在飞书里私聊这个机器人发一条消息 (最多等 %s)…\n"), d)
	select {
	case m := <-got:
		fmt.Printf(L("  ← got a message from %s (chat %s)\n", "  ← 收到来自 %s 的消息 (chat %s)\n"),
			m.UserID, m.ChatID)
		return m.ChatID, nil
	case err := <-errCh:
		return "", err
	case <-ctx.Done():
		return "", fmt.Errorf("%s", L("timed out waiting for a message", "等待消息超时"))
	}
}
