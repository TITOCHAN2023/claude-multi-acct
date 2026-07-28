// Telegram 网关: Bot API 长轮询 (getUpdates), 纯标准库, 不需要公网地址。
// 登录 = 一个 @BotFather 给的 bot token; 配对 = 你给 bot 发一条消息, 把该 chat 加白名单。
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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

func tgAPI(c *gwCreds, method string, params url.Values, timeout time.Duration) ([]byte, error) {
	endpoint := tgBase() + "/bot" + c.field("token") + "/" + method
	resp, err := gwHTTPClient(c, timeout).PostForm(endpoint, params)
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
	res, err := tgAPI(c, "getMe", nil, 10*time.Second)
	if err != nil {
		return "", fmt.Errorf("%v%s", err, proxyHint(c))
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
type tgFile struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type tgMessage struct {
	Text     string   `json:"text"`
	Caption  string   `json:"caption"`
	Photo    []tgFile `json:"photo"` // 同一张图的多个尺寸, 最后一个最大
	Document *tgFile  `json:"document"`
	Voice    *tgFile  `json:"voice"`
	Audio    *tgFile  `json:"audio"`
	Video    *tgFile  `json:"video"`
	Chat     struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
		Title    string `json:"title"`
	} `json:"chat"`
	From *struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
	} `json:"from"`
}

type tgUpdate struct {
	UpdateID int64      `json:"update_id"`
	Message  *tgMessage `json:"message"`
}

// attachment 挑出这条消息里的附件 (最多一个 —— Telegram 一条消息只带一个)
func (m *tgMessage) attachment() *tgFile {
	switch {
	case len(m.Photo) > 0:
		return &m.Photo[len(m.Photo)-1] // 取最大那档
	case m.Document != nil:
		return m.Document
	case m.Voice != nil:
		return m.Voice
	case m.Audio != nil:
		return m.Audio
	case m.Video != nil:
		return m.Video
	}
	return nil
}

// tgDownload 按 file_id 取回文件内容。
func tgDownload(c *gwCreds, f *tgFile) (gwMedia, error) {
	if f.FileSize > gwMaxMediaBytes {
		return gwMedia{}, fmt.Errorf(L("attachment too large (%d MB)", "附件过大 (%d MB)"), f.FileSize>>20)
	}
	p := url.Values{}
	p.Set("file_id", f.FileID)
	res, err := tgAPI(c, "getFile", p, 30*time.Second)
	if err != nil {
		return gwMedia{}, err
	}
	var meta struct {
		FilePath string `json:"file_path"`
	}
	if json.Unmarshal(res, &meta) != nil || meta.FilePath == "" {
		return gwMedia{}, fmt.Errorf("%s", L("cannot resolve the file path", "拿不到文件路径"))
	}
	// 下载走 /file/bot<token>/<path>, 与 API 端点不同
	resp, err := gwHTTPClient(c, 120*time.Second).Get(tgBase() + "/file/bot" + c.field("token") + "/" + meta.FilePath)
	if err != nil {
		return gwMedia{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return gwMedia{}, fmt.Errorf("telegram: download HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, gwMaxMediaBytes+1))
	if err != nil {
		return gwMedia{}, err
	}
	name := f.FileName
	if name == "" {
		name = filepath.Base(meta.FilePath)
	}
	return gwMedia{Name: name, Mime: f.MimeType, Data: data}, nil
}

// SendFile 回传本地文件; 图片用 sendPhoto, 其余用 sendDocument。
func (tgProvider) SendFile(c *gwCreds, chatID, path, caption string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	method, field := "sendDocument", "document"
	// svg 当图片发 Telegram 不认, 走文档
	if strings.HasPrefix(mimeOfPath(path), "image/") && !strings.HasSuffix(strings.ToLower(path), ".svg") {
		method, field = "sendPhoto", "photo"
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	w.WriteField("chat_id", chatID)
	if caption != "" {
		w.WriteField("caption", caption)
	}
	part, err := w.CreateFormFile(field, filepath.Base(path))
	if err != nil {
		return err
	}
	if _, err := part.Write(data); err != nil {
		return err
	}
	w.Close()

	req, err := http.NewRequest("POST", tgBase()+"/bot"+c.field("token")+"/"+method, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := gwHTTPClient(c, 120*time.Second).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var env struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	raw, _ := io.ReadAll(resp.Body)
	if json.Unmarshal(raw, &env) != nil || !env.OK {
		return fmt.Errorf("telegram: %s", strings.TrimSpace(env.Description+string(raw[:min(len(raw), 200)])))
	}
	return nil
}

// 拉一批更新; offset<=0 表示从头
func tgGetUpdates(c *gwCreds, offset int64, waitSec int) ([]tgUpdate, error) {
	p := url.Values{}
	if offset > 0 {
		p.Set("offset", strconv.FormatInt(offset, 10))
	}
	p.Set("timeout", strconv.Itoa(waitSec))
	p.Set("allowed_updates", `["message"]`)
	res, err := tgAPI(c, "getUpdates", p, time.Duration(waitSec+15)*time.Second)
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
	label, err := p.Verify(c)
	if err != nil {
		return "", err
	}
	fmt.Printf(L("  → open Telegram, send any message to %s (waiting up to %s)…\n",
		"  → 打开 Telegram, 给 %s 随便发一条消息 (最多等 %s)…\n"), label, d)

	// 先把历史更新丢掉, 免得拿到很久以前的消息
	var offset int64
	if ups, err := tgGetUpdates(c, 0, 0); err == nil && len(ups) > 0 {
		offset = ups[len(ups)-1].UpdateID + 1
	}
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		ups, err := tgGetUpdates(c, offset, 20)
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
	_, err := tgAPI(c, "sendMessage", p, 30*time.Second)
	return err
}

func (tgProvider) Run(ctx context.Context, c *gwCreds, onMsg func(gwMsg)) error {
	var offset int64
	// 丢弃守护进程启动前积压的消息, 避免重启后重放
	if ups, err := tgGetUpdates(c, 0, 0); err == nil && len(ups) > 0 {
		offset = ups[len(ups)-1].UpdateID + 1
		gwLog(L("skipped %d backlog update(s)", "跳过 %d 条积压更新"), len(ups))
	}
	fails := 0
	for {
		if ctx.Err() != nil {
			return nil
		}
		ups, err := tgGetUpdates(c, offset, 25)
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
			if u.Message == nil {
				continue
			}
			text := u.Message.Text
			if text == "" {
				text = u.Message.Caption
			}
			var media []gwMedia
			if f := u.Message.attachment(); f != nil {
				m, err := tgDownload(c, f)
				if err != nil {
					gwLog(L("downloading a Telegram attachment failed: %v", "下载 Telegram 附件失败: %v"), err)
				} else {
					media = append(media, m)
				}
			}
			if text == "" && len(media) == 0 {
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
				Text:   text,
				Media:  media,
			})
		}
	}
}
