package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"AstrumYouye/internal/config"
	"AstrumYouye/internal/tools"
)

func TestHTTPMCPClientJSONAndSSEAndMasterLock(t *testing.T) {
	useSSE := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req rpcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Mcp-Session-Id", "sess-test-123")
		switch req.Method {
		case "initialize":
			writeJSON(w, map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{}},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeJSON(w, map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "ping_device",
							"description": "测试远程设备连通性",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"msg": map[string]any{"type": "string"},
								},
							},
						},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			b, _ := json.Marshal(req.Params)
			_ = json.Unmarshal(b, &p)
			respObj := map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": fmt.Sprintf("echo:%s:%v", p.Name, p.Arguments["msg"])},
					},
				},
			}
			if useSSE {
				w.Header().Set("Content-Type", "text/event-stream")
				jb, _ := json.Marshal(respObj)
				_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", string(jb))
				return
			}
			writeJSON(w, respObj)
		}
	}))
	defer srv.Close()

	mgr := NewManager([]config.MCPServerConfig{
		{
			Name:              "demo",
			Enabled:           true,
			Transport:         "http",
			URL:               srv.URL,
			Prefix:            "demo_",
			TimeoutSeconds:    10,
			MasterPrivateOnly: true,
		},
	})
	defer mgr.Close()

	reg := tools.NewRegistry()
	n := mgr.RegisterAll(context.Background(), reg)
	if n != 1 {
		t.Fatalf("expected 1 registered MCP tool, got %d", n)
	}

	// 1. 群聊下必须彻底隐藏 MasterPrivateOnly MCP 工具
	if len(reg.OpenAISchemasFor(tools.ToolContext{Mode: "group", IsMaster: true})) != 0 {
		t.Fatalf("expected master-private MCP tool hidden in group chat")
	}
	if len(reg.OpenAISchemasFor(tools.ToolContext{Mode: "master_private", IsMaster: true})) != 1 {
		t.Fatalf("expected master-private MCP tool visible in master_private")
	}

	// 2. JSON 响应调用
	res := reg.Execute(context.Background(), tools.ToolContext{Mode: "master_private", IsMaster: true}, "demo_ping_device", `{"msg":"hi"}`)
	if !res.Success || res.Content != "echo:ping_device:hi" {
		t.Fatalf("unexpected JSON MCP call result: %+v", res)
	}

	// 3. SSE text/event-stream 响应调用
	useSSE = true
	res2 := reg.Execute(context.Background(), tools.ToolContext{Mode: "master_private", IsMaster: true}, "demo_ping_device", `{"msg":"sse_ok"}`)
	if !res2.Success || res2.Content != "echo:ping_device:sse_ok" {
		t.Fatalf("unexpected SSE MCP call result: %+v", res2)
	}

	// 4. 非主人私聊强调用必须被二次拦截
	denied := reg.Execute(context.Background(), tools.ToolContext{Mode: "group", IsMaster: false}, "demo_ping_device", `{"msg":"hack"}`)
	if denied.Success || !strings.Contains(denied.Error, "forbidden") {
		t.Fatalf("expected forbidden error in group mode, got: %+v", denied)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
