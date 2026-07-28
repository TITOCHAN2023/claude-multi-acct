package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSafeName(t *testing.T) {
	// 附件名来自对端, 不能让它拼出别的路径
	for in, want := range map[string]string{
		"report.pdf":       "report.pdf",
		"../../etc/passwd": "passwd",
		"/abs/path/x.png":  "x.png",
		"a b c.txt":        "a_b_c.txt",
		"...hidden":        "hidden",
		"":                 "",
	} {
		if got := safeName(in); got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
	if got := safeName(strings.Repeat("x", 200) + ".png"); len(got) > 60 {
		t.Errorf("long name not clamped: %d chars", len(got))
	}
}

func TestExtForMime(t *testing.T) {
	for _, c := range []struct{ mime, name, want string }{
		{"image/jpeg", "", ".jpg"},
		{"image/png", "", ".png"},
		{"application/pdf", "", ".pdf"},
		{"audio/ogg; codecs=opus", "", ".ogg"},
		{"application/octet-stream", "", ".bin"},
		{"image/png", "given.tar.gz", ".gz"}, // 有原名就用原名的后缀
	} {
		if got := extForMime(c.mime, c.name); got != c.want {
			t.Errorf("extForMime(%q,%q) = %q, want %q", c.mime, c.name, got, c.want)
		}
	}
}

func TestSaveMedia(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	stamp := time.Date(2026, 7, 28, 9, 30, 0, 0, time.UTC)

	path, err := saveMedia("tg", gwMedia{Mime: "image/png", Data: []byte("fake png")}, stamp)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Ext(path) != ".png" { // Claude Code 按后缀认图片, 后缀不能丢
		t.Errorf("saved as %q, want a .png suffix", path)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("perm = %o, want 600", fi.Mode().Perm())
	}

	if _, err := saveMedia("tg", gwMedia{Data: nil}, stamp); err == nil {
		t.Error("empty attachment should be rejected")
	}
	big := make([]byte, gwMaxMediaBytes+1)
	if _, err := saveMedia("tg", gwMedia{Mime: "image/png", Data: big}, stamp); err == nil {
		t.Error("oversized attachment should be rejected")
	}
}

func TestSaveMediaSanitisesName(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	path, err := saveMedia("ws", gwMedia{Name: "../../evil.pdf", Data: []byte("x")}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(path, gwMediaDir("ws")) {
		t.Fatalf("attachment escaped the media dir: %q", path)
	}
	if strings.Contains(path, "..") {
		t.Errorf("path still contains ..: %q", path)
	}
}

func TestPruneMedia(t *testing.T) {
	t.Setenv("CMA_HOME", t.TempDir())
	dir := gwMediaDir("tg")
	os.MkdirAll(dir, 0o700)
	fresh := filepath.Join(dir, "fresh.png")
	stale := filepath.Join(dir, "stale.png")
	os.WriteFile(fresh, []byte("a"), 0o600)
	os.WriteFile(stale, []byte("b"), 0o600)
	old := time.Now().Add(-gwMediaTTL - time.Hour)
	os.Chtimes(stale, old, old)

	pruneMedia("tg")
	if _, err := os.Stat(fresh); err != nil {
		t.Error("fresh attachment should survive")
	}
	if _, err := os.Stat(stale); err == nil {
		t.Error("stale attachment should have been pruned")
	}
}

func TestBuildPrompt(t *testing.T) {
	if got := buildPrompt("hi", nil); got != "hi" {
		t.Errorf("no attachments should pass the text through, got %q", got)
	}
	got := buildPrompt("what is wrong here?", []string{"/m/a.png"})
	if !strings.Contains(got, "[attachment: /m/a.png]") || !strings.Contains(got, "what is wrong here?") {
		t.Errorf("prompt = %q", got)
	}
	// 只发图不配文字也要有个明确意图, 否则 claude 无从下手
	got = buildPrompt("  ", []string{"/m/a.png"})
	if !strings.Contains(got, "/m/a.png") || len(got) < 30 {
		t.Errorf("captionless prompt should carry a default intent, got %q", got)
	}
}

func TestOutboundFiles(t *testing.T) {
	dir := t.TempDir()
	png := filepath.Join(dir, "chart.png")
	os.WriteFile(png, []byte("img"), 0o644)
	os.WriteFile(filepath.Join(dir, "secret.key"), []byte("k"), 0o644)

	got := outboundFiles("here it is ![chart](chart.png) done", dir)
	if len(got) != 1 || got[0] != png {
		t.Errorf("relative markdown image not resolved: %v", got)
	}
	if got := outboundFiles("![abs]("+png+")", dir); len(got) != 1 {
		t.Errorf("absolute path should work: %v", got)
	}
	// 只认 markdown 图片语法 + 白名单后缀 —— 否则一句注入就能传走任意文件
	if got := outboundFiles("![k](secret.key)", dir); len(got) != 0 {
		t.Errorf("non-image extension must not be sent: %v", got)
	}
	if got := outboundFiles("see "+png, dir); len(got) != 0 {
		t.Errorf("a bare path is not an instruction to send: %v", got)
	}
	if got := outboundFiles("![x](https://example.com/a.png)", dir); len(got) != 0 {
		t.Errorf("remote images should be left to the chat client: %v", got)
	}
	if got := outboundFiles("![gone](missing.png)", dir); len(got) != 0 {
		t.Errorf("missing files should be skipped: %v", got)
	}
	// 同一个文件引用多次只发一次, 且有条数上限
	many := strings.Repeat("![c](chart.png)", 10)
	if got := outboundFiles(many, dir); len(got) != 1 {
		t.Errorf("duplicates should collapse: %v", got)
	}
}

func TestOutboundFilesRespectsSizeCap(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.png")
	os.WriteFile(big, make([]byte, gwMaxMediaBytes+1), 0o644)
	if got := outboundFiles("![b](big.png)", dir); len(got) != 0 {
		t.Errorf("oversized file should not be sent: %v", got)
	}
}

func TestMimeOfPath(t *testing.T) {
	for in, want := range map[string]string{
		"a.png": "image/png", "b.JPG": "image/jpeg", "c.pdf": "application/pdf",
		"d.bin": "application/octet-stream",
	} {
		if got := mimeOfPath(in); got != want {
			t.Errorf("mimeOfPath(%q) = %q, want %q", in, got, want)
		}
	}
}
