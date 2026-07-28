// WhatsApp 网关: 走 WhatsApp Web 多设备协议 (whatsmeow), 不用官方付费的 Cloud API。
//
// 登录 = 用手机扫一次二维码, 把这台机器当成一台"已连接的设备"; 会话落在
// ~/.cc2/.gateways/whatsapp.db, 之后不用再扫。
//
// 用法是"自问自答": 在 WhatsApp 里打开"给自己发消息"(Message yourself) 那个会话,
// 你发的每条消息都会被这里接走喂给 claude, 回复也发回同一个会话 —— 一个人就够用,
// 不需要第二个号、不需要 bot、不需要公网地址。
package main

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	_ "modernc.org/sqlite" // 纯 Go sqlite 驱动, 保持 CGO_ENABLED=0 可交叉编译
)

type waProvider struct{}

func (waProvider) Kind() string { return gwWhatsApp }
func (waProvider) Name() string { return "WhatsApp" }
func (waProvider) MaxLen() int  { return 3800 }

func waStorePath() string { return filepath.Join(gwDir(), "whatsapp.db") }

func waDSN() string {
	return "file:" + waStorePath() + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
}

// 守护进程内唯一的连接 (Send 要用到 Run 建起来的这条)
var (
	waMu     sync.Mutex
	waCli    *whatsmeow.Client
	waSentMu sync.Mutex
	waSent   = map[string]bool{} // 自己发出去的消息 id, 用来掐断回声自激
)

func waMarkSent(id string) {
	waSentMu.Lock()
	defer waSentMu.Unlock()
	if len(waSent) > 512 { // 简单封顶, 不做 LRU
		waSent = map[string]bool{}
	}
	waSent[id] = true
}

func waWasSent(id string) bool {
	waSentMu.Lock()
	defer waSentMu.Unlock()
	return waSent[id]
}

func waLogger() waLog.Logger { return waLog.Stdout("wa", "WARN", false) }

// waSelfJID 取自己的 JID。必须容忍为空: LoggedOut 会把 Store.ID 清掉,
// 而此时可能还有排队的 Connected 事件要处理, 直接解引用就是空指针 panic。
func waSelfJID(cli *whatsmeow.Client) string {
	if cli == nil || cli.Store == nil || cli.Store.ID == nil {
		return "?"
	}
	return cli.Store.ID.ToNonAD().String()
}

// waNewClient 按凭证里的代理设置建连接。
//
// whatsmeow 默认会读 https_proxy —— 公司内网的中继常常不放行 web.whatsapp.com
// (CONNECT 直接被以 504 拒掉), 这时要用 --proxy direct 显式绕开。
func waNewClient(dev *store.Device, c *gwCreds) (*whatsmeow.Client, error) {
	cli := whatsmeow.NewClient(dev, waLogger())
	switch p := normProxy(c.Proxy); p {
	case "":
		// 跟随环境变量, 与 whatsmeow 默认一致
	case "direct":
		cli.SetProxy(nil)
	default:
		if err := cli.SetProxyAddress(p); err != nil {
			return nil, fmt.Errorf(L("bad proxy %q: %v", "代理设置 %q 有问题: %v"), p, err)
		}
	}
	return cli, nil
}

func waContainer(ctx context.Context) (*sqlstore.Container, error) {
	gwMkdir()
	store.SetOSInfo("cc2", [3]uint32{2, 0, 0}) // 手机上"已连接的设备"里显示的名字
	return sqlstore.New(ctx, "sqlite", waDSN(), waLogger())
}

// 只读地看一眼库里有没有配好的设备 —— Verify 走这条路, 因为 whatsmeow
// 同一账号同时只能有一条连接, 校验时绝不能去抢守护进程手里那条。
func waPairedJID() (string, error) {
	if !exists(waStorePath()) {
		return "", fmt.Errorf("%s", L("not paired yet — run: cc2 gw login ws", "还没配对 —— 执行: cc2 gw login ws"))
	}
	db, err := sql.Open("sqlite", "file:"+waStorePath()+"?mode=ro&_pragma=busy_timeout(3000)")
	if err != nil {
		return "", err
	}
	defer db.Close()
	var jid string
	err = db.QueryRow("SELECT jid FROM whatsmeow_device LIMIT 1").Scan(&jid)
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("%s", L("not paired yet — run: cc2 gw login ws", "还没配对 —— 执行: cc2 gw login ws"))
	}
	if err != nil {
		return "", err
	}
	j, err := types.ParseJID(jid)
	if err != nil {
		return "", err
	}
	return j.ToNonAD().String(), nil
}

// 自问自答用的"给自己发消息"会话 id = 自己的 JID
func (waProvider) selfChat(c *gwCreds) (string, error) {
	if j := c.field("jid"); j != "" {
		return j, nil
	}
	return waPairedJID()
}

func (p waProvider) Login(c *gwCreds, opt map[string]string, in *bufio.Reader) error {
	ctx := context.Background()
	if jid, err := waPairedJID(); err == nil && opt["relogin"] == "" {
		fmt.Printf(L("  already paired as %s (use --relogin to scan a new QR)\n",
			"  已配对为 %s (要重扫请加 --relogin)\n"), jid)
		c.setField("jid", jid)
		c.allow(jid)
		return nil
	}
	if opt["relogin"] != "" {
		os.Remove(waStorePath()) // 丢掉旧设备会话, 从头扫
	}

	container, err := waContainer(ctx)
	if err != nil {
		return fmt.Errorf(L("cannot open the WhatsApp store: %v", "打不开 WhatsApp 会话库: %v"), err)
	}
	defer container.Close()
	dev, err := container.GetFirstDevice(ctx)
	if err != nil {
		return err
	}
	cli, err := waNewClient(dev, c)
	if err != nil {
		return err
	}
	defer cli.Disconnect()

	// 扫码成功后 whatsmeow 还要重连一次、上传 prekeys 才算注册完成。
	// 这时候断开, 服务端会认为会话没建成 —— 下次连上直接 LoggedOut。
	// 所以要等到 Connected 再收工。
	connected := make(chan struct{}, 1)
	cli.AddEventHandler(func(evt any) {
		if _, ok := evt.(*events.Connected); ok {
			select {
			case connected <- struct{}{}:
			default:
			}
		}
	})

	qrCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	qrChan, err := cli.GetQRChannel(qrCtx)
	if err != nil {
		return fmt.Errorf(L("cannot start QR pairing: %v", "无法开始扫码配对: %v"), err)
	}
	if err := cli.Connect(); err != nil {
		return fmt.Errorf(L("cannot connect to WhatsApp: %v%s", "连不上 WhatsApp: %v%s"), err, proxyHint(c))
	}

	fmt.Println(L("  → on your phone: WhatsApp ▸ Settings ▸ Linked devices ▸ Link a device, then scan:",
		"  → 手机上打开: WhatsApp ▸ 设置 ▸ 已连接的设备 ▸ 连接设备, 然后扫这个码:"))
	for item := range qrChan {
		switch item.Event {
		case whatsmeow.QRChannelEventCode:
			fmt.Println()
			qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, os.Stdout)
			fmt.Printf(L("  (this code expires in %s; a new one will be printed)\n",
				"  (该二维码 %s 后过期, 会自动打印新的)\n"), item.Timeout.Round(time.Second))
		case "success":
			jid := waSelfJID(cli)
			fmt.Print(L("\n  ✓ scanned — finishing registration…\n", "\n  ✓ 已扫码 —— 正在完成注册…\n"))
			select {
			case <-connected:
			case <-time.After(60 * time.Second):
				return fmt.Errorf("%s", L("paired but never finished connecting; try again",
					"配对了但一直没连上, 请重试"))
			}
			// 连上之后 prekeys 是后台上传的, 给它一点时间落库再断开
			time.Sleep(5 * time.Second)
			if j := waSelfJID(cli); j != "?" {
				jid = j
			}
			fmt.Printf(L("  ✓ linked as %s\n", "  ✓ 已连接为 %s\n"), jid)
			c.setField("jid", jid)
			c.allow(jid)
			if !cli.Store.LID.IsEmpty() { // 新版寻址可能用 @lid, 一并放行
				c.allow(cli.Store.LID.ToNonAD().String())
			}
			return nil
		case whatsmeow.QRChannelEventError:
			return fmt.Errorf(L("pairing failed: %v", "配对失败: %v"), item.Error)
		default:
			return fmt.Errorf(L("pairing ended: %s", "配对结束: %s"), item.Event)
		}
	}
	return fmt.Errorf("%s", L("pairing timed out", "配对超时"))
}

func (waProvider) Verify(c *gwCreds) (string, error) {
	jid, err := waPairedJID()
	if err != nil {
		return "", err
	}
	// 只有 "+8613800138000@s.whatsapp.net" 的号码部分对人有意义
	if user, _, ok := strings.Cut(jid, "@"); ok {
		return "+" + user, nil
	}
	return jid, nil
}

// 自问自答: 白名单就是自己, 不用等消息。
func (p waProvider) Pair(c *gwCreds, d time.Duration) (string, error) {
	jid, err := p.selfChat(c)
	if err != nil {
		return "", err
	}
	fmt.Println(L("  → this gateway is self-chat: open \"Message yourself\" in WhatsApp and type there.",
		"  → 这个网关是自问自答: 在 WhatsApp 里打开\"给自己发消息\", 在那里输入即可。"))
	return jid, nil
}

func (waProvider) Send(c *gwCreds, chatID, text string) error {
	waMu.Lock()
	cli := waCli
	waMu.Unlock()
	if cli == nil || !cli.IsConnected() {
		return fmt.Errorf("%s", L("WhatsApp is not connected", "WhatsApp 未连接"))
	}
	to, err := types.ParseJID(chatID)
	if err != nil {
		return err
	}
	resp, err := cli.SendMessage(context.Background(), to, &waE2E.Message{
		Conversation: proto.String(text),
	})
	if err != nil {
		return err
	}
	waMarkSent(resp.ID) // 自己发的会回声回来, 记下来别再喂给 claude
	return nil
}

// waExtractMedia 把消息里的图片/文档/语音/视频下载下来。
// 返回该附件自带的说明文字(caption)与附件本身。
func waExtractMedia(ctx context.Context, cli *whatsmeow.Client, msg *waE2E.Message) (string, []gwMedia) {
	type cand struct {
		dl      whatsmeow.DownloadableMessage
		mime    string
		name    string
		caption string
	}
	var c cand
	switch {
	case msg.GetImageMessage() != nil:
		m := msg.GetImageMessage()
		c = cand{m, m.GetMimetype(), "", m.GetCaption()}
	case msg.GetDocumentMessage() != nil:
		m := msg.GetDocumentMessage()
		c = cand{m, m.GetMimetype(), m.GetFileName(), m.GetCaption()}
	case msg.GetAudioMessage() != nil:
		m := msg.GetAudioMessage()
		c = cand{m, m.GetMimetype(), "", ""}
	case msg.GetVideoMessage() != nil:
		m := msg.GetVideoMessage()
		c = cand{m, m.GetMimetype(), "", m.GetCaption()}
	default:
		return "", nil
	}
	data, err := cli.Download(ctx, c.dl)
	if err != nil {
		gwLog(L("downloading a WhatsApp attachment failed: %v", "下载 WhatsApp 附件失败: %v"), err)
		return c.caption, nil
	}
	return c.caption, []gwMedia{{Name: c.name, Mime: c.mime, Data: data}}
}

// SendFile 把本地文件回传到聊天。图片按图片发, 其余按文档发。
func (waProvider) SendFile(c *gwCreds, chatID, path, caption string) error {
	waMu.Lock()
	cli := waCli
	waMu.Unlock()
	if cli == nil || !cli.IsConnected() {
		return fmt.Errorf("%s", L("WhatsApp is not connected", "WhatsApp 未连接"))
	}
	to, err := types.ParseJID(chatID)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	mime := mimeOfPath(path)
	ctx := context.Background()

	var msg *waE2E.Message
	if strings.HasPrefix(mime, "image/") {
		up, err := cli.Upload(ctx, data, whatsmeow.MediaImage)
		if err != nil {
			return err
		}
		msg = &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			Caption:       proto.String(caption),
			Mimetype:      proto.String(mime),
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileEncSHA256: up.FileEncSHA256,
			FileSHA256:    up.FileSHA256,
			FileLength:    proto.Uint64(up.FileLength),
		}}
	} else {
		up, err := cli.Upload(ctx, data, whatsmeow.MediaDocument)
		if err != nil {
			return err
		}
		msg = &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
			Caption:       proto.String(caption),
			FileName:      proto.String(filepath.Base(path)),
			Mimetype:      proto.String(mime),
			URL:           proto.String(up.URL),
			DirectPath:    proto.String(up.DirectPath),
			MediaKey:      up.MediaKey,
			FileEncSHA256: up.FileEncSHA256,
			FileSHA256:    up.FileSHA256,
			FileLength:    proto.Uint64(up.FileLength),
		}}
	}
	resp, err := cli.SendMessage(ctx, to, msg)
	if err != nil {
		return err
	}
	waMarkSent(resp.ID)
	return nil
}

func (p waProvider) Run(ctx context.Context, c *gwCreds, onMsg func(gwMsg)) error {
	container, err := waContainer(ctx)
	if err != nil {
		return fmt.Errorf(L("cannot open the WhatsApp store: %v", "打不开 WhatsApp 会话库: %v"), err)
	}
	defer container.Close()
	dev, err := container.GetFirstDevice(ctx)
	if err != nil {
		return err
	}
	if dev.ID == nil {
		return fmt.Errorf("%s", L("not paired — run: cc2 gw login ws", "还没配对 —— 执行: cc2 gw login ws"))
	}
	cli, err := waNewClient(dev, c)
	if err != nil {
		return err
	}

	// 只处理守护进程起来之后的新消息, 免得重连时把离线积压全重放一遍
	since := time.Now()
	loggedOut := make(chan struct{}, 1)
	cli.AddEventHandler(func(evt any) {
		switch e := evt.(type) {
		case *events.Connected:
			gwLog(L("WhatsApp connected as %s", "WhatsApp 已连接: %s"), waSelfJID(cli))
		case *events.Disconnected:
			gwLog(L("WhatsApp disconnected (auto-reconnecting)", "WhatsApp 断开 (会自动重连)"))
		case *events.LoggedOut:
			gwLog(L("WhatsApp session invalidated (reason: %v, on-connect: %v) — re-pair with: cc2 gw login ws --relogin",
				"WhatsApp 会话已失效 (原因: %v, 连接时发生: %v) —— 重新配对: cc2 gw login ws --relogin"),
				e.Reason, e.OnConnect)
			select {
			case loggedOut <- struct{}{}:
			default:
			}
		case *events.Message:
			if e.Info.Timestamp.Before(since) || waWasSent(e.Info.ID) {
				return
			}
			text := e.Message.GetConversation()
			if text == "" {
				text = e.Message.GetExtendedTextMessage().GetText()
			}
			caption, media := waExtractMedia(ctx, cli, e.Message)
			if caption != "" {
				text = caption
			}
			if text == "" && len(media) == 0 {
				return
			}
			onMsg(gwMsg{
				ChatID: e.Info.Chat.ToNonAD().String(),
				UserID: e.Info.Sender.ToNonAD().String(),
				Text:   text,
				Media:  media,
			})
		}
	})

	if err := cli.Connect(); err != nil {
		return fmt.Errorf(L("cannot connect to WhatsApp: %v%s", "连不上 WhatsApp: %v%s"), err, proxyHint(c))
	}
	waMu.Lock()
	waCli = cli
	waMu.Unlock()
	defer func() {
		waMu.Lock()
		waCli = nil
		waMu.Unlock()
		cli.Disconnect()
	}()

	if self, err := p.selfChat(c); err == nil {
		gwLog(L("self-chat ready — message yourself at %s", "自问自答就绪 —— 在 %s 的\"给自己发消息\"里输入"), self)
	}
	select {
	case <-ctx.Done():
		return nil
	case <-loggedOut:
		// 会话失效了就别空转, 让守护进程带着明确错误退出
		return fmt.Errorf("%s", L("WhatsApp session invalidated — re-pair with: cc2 gw login ws --relogin",
			"WhatsApp 会话已失效 —— 重新配对: cc2 gw login ws --relogin"))
	}
}
