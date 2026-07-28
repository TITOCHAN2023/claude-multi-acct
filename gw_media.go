// 网关的多模态支持。
//
// 入站: 聊天里发来的图片/文档/语音先落盘到 ~/.cc2/.gateways/media/<网关>/,
// 再把路径写进给 claude 的提示词里 —— Claude Code 的 Read 工具本来就能读图片和
// PDF, 所以不需要另外做图像通道, 给它文件路径就够了。
//
// 出站: claude 的回复里若出现 markdown 图片语法 ![](path), 就把那个文件发回聊天。
// 只认 markdown 语法 + 白名单后缀, 是刻意的: 回复内容会被当成"发文件"的指令,
// 不设限的话, 仓库里一句注入就能把任意本地文件传出去。
package main

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// 单个附件上限; 再大就不往聊天里塞了
const gwMaxMediaBytes = 24 << 20 // 24MB

// 落盘的附件保留多久
const gwMediaTTL = 7 * 24 * time.Hour

type gwMedia struct {
	Name string // 建议文件名 (可能为空)
	Mime string
	Data []byte
}

func gwMediaDir(kind string) string { return filepath.Join(gwDir(), "media", kind) }

// 按 mime 猜个扩展名; Claude Code 是按后缀认图片的, 没后缀会当普通文件读
func extForMime(mime, fallbackName string) string {
	if e := filepath.Ext(fallbackName); e != "" {
		return e
	}
	mime, _, _ = strings.Cut(mime, ";")
	switch strings.TrimSpace(strings.ToLower(mime)) {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "application/pdf":
		return ".pdf"
	case "audio/ogg", "audio/ogg; codecs=opus":
		return ".ogg"
	case "audio/mpeg":
		return ".mp3"
	case "audio/mp4", "audio/m4a":
		return ".m4a"
	case "video/mp4":
		return ".mp4"
	case "text/plain":
		return ".txt"
	}
	return ".bin"
}

var unsafeNameRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// 附件名来自对端, 不能直接拿去拼路径
func safeName(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	name = unsafeNameRe.ReplaceAllString(name, "_")
	name = strings.TrimLeft(name, ".")
	if len(name) > 60 {
		name = name[len(name)-60:]
	}
	return name
}

// saveMedia 把附件写进网关的媒体目录, 返回绝对路径。
func saveMedia(kind string, m gwMedia, stamp time.Time) (string, error) {
	if len(m.Data) == 0 {
		return "", fmt.Errorf("%s", L("empty attachment", "空附件"))
	}
	if len(m.Data) > gwMaxMediaBytes {
		return "", fmt.Errorf(L("attachment too large (%d MB, limit %d MB)",
			"附件过大 (%d MB, 上限 %d MB)"), len(m.Data)>>20, gwMaxMediaBytes>>20)
	}
	dir := gwMediaDir(kind)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	base := safeName(m.Name)
	if base == "" || filepath.Ext(base) == "" {
		base = strings.TrimSuffix(base, ".") + extForMime(m.Mime, m.Name)
	}
	path := filepath.Join(dir, stamp.Format("20060102-150405.000")+"-"+base)
	if err := os.WriteFile(path, m.Data, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// pruneMedia 清掉过期附件; 守护进程启动时跑一次, 免得无限堆积。
func pruneMedia(kind string) {
	dir := gwMediaDir(kind)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	n := 0
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil || time.Since(fi.ModTime()) < gwMediaTTL {
			continue
		}
		if os.Remove(filepath.Join(dir, e.Name())) == nil {
			n++
		}
	}
	if n > 0 {
		gwLog(L("pruned %d expired attachment(s)", "清理了 %d 个过期附件"), n)
	}
}

// buildPrompt 把文字与附件路径拼成给 claude 的提示词。
// 附件用一行显式标注, 让 claude 知道有东西可读, 而不是自己去猜。
func buildPrompt(text string, paths []string) string {
	if len(paths) == 0 {
		return text
	}
	var b strings.Builder
	b.WriteString(strings.TrimPrefix(renderAttachments(paths), "\n"))
	b.WriteString("\n")
	if strings.TrimSpace(text) == "" {
		// 只发了张图没配文字 —— 给个合理的默认意图, 否则 claude 无从下手
		b.WriteString(L("(the user sent this with no caption — look at it and say what you see)",
			"(用户只发了附件没配文字 —— 看一下并说说是什么)"))
		return b.String()
	}
	b.WriteString(text)
	return b.String()
}

// ---------- 出站 ----------

// markdown 图片语法; 只认这个, 不去猜回复里裸露的路径
var mdImageRe = regexp.MustCompile(`!\[[^\]]*\]\(([^)\s]+)\)`)

// 允许回传的后缀 —— 挡住 ![](~/.ssh/id_rsa) 这类注入
var sendableExt = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".svg": true, ".pdf": true,
}

// 一条回复最多回传几个文件
const gwMaxOutFiles = 4

// outboundFiles 从回复里挑出可以回传的本地文件。
// cwd 用来解析相对路径 (claude 常给相对于工作目录的路径)。
func outboundFiles(reply, cwd string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range mdImageRe.FindAllStringSubmatch(reply, -1) {
		p := strings.TrimSpace(m[1])
		if p == "" || strings.Contains(p, "://") { // 网络图片交给聊天客户端自己渲染
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		p = filepath.Clean(p)
		if seen[p] || !sendableExt[strings.ToLower(filepath.Ext(p))] {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil || fi.IsDir() || fi.Size() == 0 || fi.Size() > gwMaxMediaBytes {
			continue
		}
		seen[p] = true
		out = append(out, p)
		if len(out) >= gwMaxOutFiles {
			break
		}
	}
	return out
}

// renderAttachments 把附件路径列成给 Claude 看的行。
// 三处入口(headless 提示词 / monitor 事件行 / channel 消息)必须长得一样,
// 否则同一张图在不同模式下要靠不同的写法认。
func renderAttachments(paths []string) string {
	var b strings.Builder
	for _, p := range paths {
		fmt.Fprintf(&b, "\n[attachment: %s]", p)
	}
	return b.String()
}

// mimeOfPath 按后缀给个 mime; 只覆盖会回传的那几类。
func mimeOfPath(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	case ".pdf":
		return "application/pdf"
	}
	return "application/octet-stream"
}

// multipartReq 造一个 multipart/form-data 请求。
// Telegram 发文件、飞书传图/传文件都要这套 buffer→writer→CreateFormFile 的样板。
func multipartReq(method, url string, fields map[string]string, fileField, fileName string, data []byte) (*http.Request, error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			return nil, err
		}
	}
	part, err := w.CreateFormFile(fileField, fileName)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequest(method, url, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req, nil
}
