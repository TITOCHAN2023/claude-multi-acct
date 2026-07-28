package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func call(t *testing.T, method string, params any, kinds []string, channel bool) (rpcResp, bool) {
	t.Helper()
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		raw = b
	}
	resp, send := mcpHandle(rpcReq{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: method, Params: raw}, kinds, channel)
	if !send || resp.Result == nil {
		return resp, send
	}
	// 走一遍 JSON 往返 —— 客户端看到的就是这个形状, 直接断言 Go 值会漏掉序列化问题
	b, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatal(err)
	}
	var generic any
	if err := json.Unmarshal(b, &generic); err != nil {
		t.Fatal(err)
	}
	resp.Result = generic
	return resp, send
}

func TestMCPInitializeEchoesProtocolVersion(t *testing.T) {
	resp, send := call(t, "initialize",
		map[string]any{"protocolVersion": "2025-06-18"}, []string{"tg"}, false)
	if !send {
		t.Fatal("initialize must be answered")
	}
	r := resp.Result.(map[string]any)
	// 回声对端版本, 否则版本协商可能失败
	if r["protocolVersion"] != "2025-06-18" {
		t.Errorf("protocolVersion = %v, want the client's", r["protocolVersion"])
	}
	caps := r["capabilities"].(map[string]any)
	if _, ok := caps["experimental"]; ok {
		t.Error("monitor mode must NOT declare the channel capability")
	}
}

// channel 模式的关键: 少了这条声明, gateChannelServer 直接跳过整个 server
func TestMCPDeclaresChannelCapabilityOnlyInChannelMode(t *testing.T) {
	resp, _ := call(t, "initialize", map[string]any{}, []string{"tg"}, true)
	caps := resp.Result.(map[string]any)["capabilities"].(map[string]any)
	exp, ok := caps["experimental"].(map[string]any)
	if !ok {
		t.Fatalf("channel mode must declare experimental capabilities, got %v", caps)
	}
	if _, ok := exp[channelCapability]; !ok {
		t.Errorf("missing %q capability: %v", channelCapability, exp)
	}
}

func TestMCPToolsList(t *testing.T) {
	resp, _ := call(t, "tools/list", nil, []string{"tg"}, false)
	tools := resp.Result.(map[string]any)["tools"].([]any)
	names := map[string]bool{}
	for _, x := range tools {
		names[x.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"chat_reply", "chat_send_file"} {
		if !names[want] {
			t.Errorf("missing tool %q", want)
		}
	}
	// 只有一个网关时 gateway 参数可省 —— 少一个能填错的字段
	first := tools[0].(map[string]any)["inputSchema"].(map[string]any)
	req := first["required"].([]any)
	for _, r := range req {
		if r == "gateway" {
			t.Error("gateway should be optional when only one gateway is attached")
		}
	}
}

func TestMCPToolsListRequiresGatewayWhenAmbiguous(t *testing.T) {
	resp, _ := call(t, "tools/list", nil, []string{"tg", "ws"}, false)
	tools := resp.Result.(map[string]any)["tools"].([]any)
	schema := tools[0].(map[string]any)["inputSchema"].(map[string]any)
	var found bool
	for _, r := range schema["required"].([]any) {
		if r == "gateway" {
			found = true
		}
	}
	if !found {
		t.Error("with several gateways, gateway must be required")
	}
}

func TestMCPNotificationsGetNoResponse(t *testing.T) {
	_, send := mcpHandle(rpcReq{JSONRPC: "2.0", Method: "notifications/initialized"}, []string{"tg"}, false)
	if send {
		t.Error("notifications must not be answered")
	}
}

func TestMCPUnknownMethod(t *testing.T) {
	resp, send := call(t, "does/not/exist", nil, []string{"tg"}, false)
	if !send || resp.Error == nil {
		t.Fatalf("unknown method should produce an error, got %+v", resp)
	}
	if resp.Error.Code != -32601 {
		t.Errorf("error code = %d, want -32601", resp.Error.Code)
	}
}

// 参数不合法时要返回工具错误 (isError), 而不是 JSON-RPC 层的错误 ——
// 后者会被当成协议故障, 模型看不到原因
func TestMCPToolCallValidation(t *testing.T) {
	for _, c := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"chat_reply", map[string]any{"text": "hi"}, "chat_id"},
		{"chat_reply", map[string]any{"chat_id": "1", "text": "  "}, "text"},
		{"chat_send_file", map[string]any{"chat_id": "1"}, "path"},
		{"nope", map[string]any{"chat_id": "1", "text": "x"}, "unknown tool"},
	} {
		resp, _ := call(t, "tools/call",
			map[string]any{"name": c.name, "arguments": c.args}, []string{"tg"}, false)
		r := resp.Result.(map[string]any)
		if r["isError"] != true {
			t.Errorf("%s%v should be a tool error, got %v", c.name, c.args, r)
			continue
		}
		text := r["content"].([]any)[0].(map[string]any)["text"].(string)
		if !strings.Contains(text, c.want) {
			t.Errorf("%s%v error = %q, want it to mention %q", c.name, c.args, text, c.want)
		}
	}
}

// 挂了多个网关又没指定 gateway 时, 必须报错而不是猜一个发错地方
func TestMCPToolCallAmbiguousGateway(t *testing.T) {
	resp, _ := call(t, "tools/call",
		map[string]any{"name": "chat_reply", "arguments": map[string]any{"chat_id": "1", "text": "x"}},
		[]string{"tg", "ws"}, false)
	r := resp.Result.(map[string]any)
	if r["isError"] != true {
		t.Fatalf("expected an error, got %v", r)
	}
	text := r["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "gateway is required") {
		t.Errorf("error = %q", text)
	}
}
