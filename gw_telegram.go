// Telegram 网关: Bot API 长轮询 (getUpdates), 纯标准库, 不需要公网地址。
// 登录 = 一个 @BotFather 给的 bot token; 配对 = 你给 bot 发一条消息, 把该 chat 加白名单。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type tgProvider struct{}

func (tgProvider) Kind() string { return gwTelegram }
func (tgProvider) Name() string { return "Telegram" }
func (tgProvider) MaxLen() int  { return 3800 } // 上限 4096, 留出余量

// Bot API 地址; Telegram 官方支持自建 Bot API server, 用 CMA_TG_API 指过去即可。
func tgBase() string { return strings.TrimRight(env("CMA_TG_API", "https://api.telegram.org"), "/") }

func tgAPI(token, method string, params url.Values, timeout time.Duration) ([]byte, error) {
	endpoint := tgBase() + "/bot" + token + "/" + method
	cl := &http.Client{Timeout: timeout}
	resp, err := cl.PostForm(endpoint, params)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var env struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
	}
	if json.Unmarshal(body, &env) != nil {
		return nil, fmt.Errorf("telegram: %s", strings.TrimSpace(string(body)))
	}
	if !env.OK {
		return nil, fmt.Errorf("telegram: %s", env.Description)
	}
	return env.Result, nil
}

func (tgProvider) Login(c *gwCreds, opt map[string]string, in *bufio.Reader) error {
	tok := opt["token"]
	if tok == "" {
		fmt.Println(L("  get a bot token from @BotFather in Telegram (/newbot), then paste it here.",
			"  在 Telegram 里找 @BotFather 用 /newbot 要一个 token, 粘到这里。"))
		tok = ask(in, L("  bot token", "  bot token"), c.field("token"))
	}
	if strings.TrimSpace(tok) == "" {
		return fmt.Errorf("%s", L("bot token is required", "必须提供 bot token"))
	}
	c.setField("token", strings.TrimSpace(tok))
	return nil
}

func (tgProvider) Verify(c *gwCreds) (string, error) {
	tok := c.field("token")
	if tok == "" {
		return "", fmt.Errorf("%s", L("no bot token stored", "没有存下 bot token"))
	}
	res, err := tgAPI(tok, "getMe", nil, 10*time.Second)
	if err != nil {
		return "", err
	}
	var me struct {
		Username  string `json:"username"`
		FirstName string `json:"first_name"`
	}
	json.Unmarshal(res, &me)
	if me.Username != "" {
		return "@" + me.Username, nil
	}
	return me.FirstName, nil
}

// 一条收到的更新
type tgUpdate struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		Text string `json:"text"`
		Chat struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
			Title    string `json:"title"`
		} `json:"chat"`
		From *struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
		} `json:"from"`
	} `json:"message"`
}

// 拉一批更新; offset<=0 表示从头
func tgGetUpdates(tok string, offset int64, waitSec int) ([]tgUpdate, error) {
	p := url.Values{}
	if offset > 0 {
		p.Set("offset", strconv.FormatInt(offset, 10))
	}
	p.Set("timeout", strconv.Itoa(waitSec))
	p.Set("allowed_updates", `["message"]`)
	res, err := tgAPI(tok, "getUpdates", p, time.Duration(waitSec+15)*time.Second)
	if err != nil {
		return nil, err
	}
	var ups []tgUpdate
	if json.Unmarshal(res, &ups) != nil {
		return nil, fmt.Errorf("%s", L("cannot parse getUpdates response", "getUpdates 返回解析失败"))
	}
	return ups, nil
}

func (p tgProvider) Pair(c *gwCreds, d time.Duration) (string, error) {
	tok := c.field("token")
	label, err := p.Verify(c)
	if err != nil {
		return "", err
	}
	fmt.Printf(L("  → open Telegram, send any message to %s (waiting up to %s)…\n",
		"  → 打开 Telegram, 给 %s 随便发一条消息 (最多等 %s)…\n"), label, d)

	// 先把历史更新丢掉, 免得拿到很久以前的消息
	var offset int64
	if ups, err := tgGetUpdates(tok, 0, 0); err == nil && len(ups) > 0 {
		offset = ups[len(ups)-1].UpdateID + 1
	}
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		ups, err := tgGetUpdates(tok, offset, 20)
		if err != nil {
			return "", err
		}
		for _, u := range ups {
			offset = u.UpdateID + 1
			if u.Message == nil {
				continue
			}
			id := strconv.FormatInt(u.Message.Chat.ID, 10)
			who := u.Message.Chat.Username
			if who == "" {
				who = u.Message.Chat.Title
			}
			fmt.Printf(L("  ← got a message from %s (chat %s)\n", "  ← 收到来自 %s 的消息 (chat %s)\n"), who, id)
			return id, nil
		}
	}
	return "", fmt.Errorf("%s", L("timed out waiting for a message", "等待消息超时"))
}

func (tgProvider) Send(c *gwCreds, chatID, text string) error {
	p := url.Values{}
	p.Set("chat_id", chatID)
	p.Set("text", text)
	p.Set("disable_web_page_preview", "true")
	_, err := tgAPI(c.field("token"), "sendMessage", p, 30*time.Second)
	return err
}

func (tgProvider) Run(ctx context.Context, c *gwCreds, onMsg func(gwMsg)) error {
	tok := c.field("token")
	var offset int64
	// 丢弃守护进程启动前积压的消息, 避免重启后重放
	if ups, err := tgGetUpdates(tok, 0, 0); err == nil && len(ups) > 0 {
		offset = ups[len(ups)-1].UpdateID + 1
		gwLog(L("skipped %d backlog update(s)", "跳过 %d 条积压更新"), len(ups))
	}
	fails := 0
	for {
		if ctx.Err() != nil {
			return nil
		}
		ups, err := tgGetUpdates(tok, offset, 25)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			fails++
			gwLog(L("getUpdates failed (%d): %v", "getUpdates 失败 (%d): %v"), fails, err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Duration(min(fails, 6)*5) * time.Second):
			}
			continue
		}
		fails = 0
		for _, u := range ups {
			offset = u.UpdateID + 1
			if u.Message == nil || u.Message.Text == "" {
				continue
			}
			user := ""
			if u.Message.From != nil {
				user = u.Message.From.Username
				if user == "" {
					user = strconv.FormatInt(u.Message.From.ID, 10)
				}
			}
			onMsg(gwMsg{
				ChatID: strconv.FormatInt(u.Message.Chat.ID, 10),
				UserID: user,
				Text:   u.Message.Text,
			})
		}
	}
}
