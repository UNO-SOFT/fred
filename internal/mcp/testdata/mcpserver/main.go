// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// mcpserver is a test helper: a minimal MCP stdio server that speaks
// newline-delimited JSON-RPC 2.0. It advertises three tools ("echo", "envval"
// and "boom") and answers initialize, tools/list and tools/call. It exists so
// the mcp client tests can drive a real server process through the sandbox.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

func main() {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var msg struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      *int            `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		resp := handleMessage(&msg)
		if resp == "" {
			continue // notification
		}
		// Write directly to stdout, unbuffered: the client is blocked
		// waiting for this response before it sends the next request, so a
		// user-space buffer would deadlock the exchange.
		fmt.Fprintln(os.Stdout, resp)
	}
}

func handleMessage(msg *struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int            `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}) string {
	switch msg.Method {
	case "initialize":
		return id(msg.ID, `{"protocolVersion":"2024-11-05","serverInfo":{"name":"fake","version":"0.1.0"},"capabilities":{"tools":{}}}`)

	case "notifications/initialized":
		return ""

	case "tools/list":
		return id(msg.ID, `{"tools":[
			{"name":"echo","description":"echoes its message",
			 "inputSchema":{"type":"object","properties":{"msg":{"type":"string"}},"required":["msg"]}},
			{"name":"envval","description":"returns the value of an environment variable",
			 "inputSchema":{"type":"object","properties":{"name":{"type":"string"}}}},
			{"name":"boom","description":"always errors",
			 "inputSchema":{"type":"object","properties":{}}}
		]}`)

	case "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Msg  string `json:"msg"`
				Name string `json:"name"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return errResp(msg.ID, -32602, "bad params: "+err.Error())
		}
		switch p.Name {
		case "echo":
			return id(msg.ID, fmt.Sprintf(`{"content":[{"type":"text","text":"echo: %s"}]}`, p.Arguments.Msg))
		case "envval":
			return id(msg.ID, fmt.Sprintf(`{"content":[{"type":"text","text":%q}]}`, os.Getenv(p.Arguments.Name)))
		case "boom":
			return id(msg.ID, `{"content":[{"type":"text","text":"kaboom"}],"isError":true}`)
		default:
			return errResp(msg.ID, -32602, "unknown tool "+p.Name)
		}
	}
	return errResp(msg.ID, -32601, "method not found")
}

func id(i *int, result string) string {
	if i == nil {
		return ""
	}
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, *i, result)
}

func errResp(i *int, code int, message string) string {
	if i == nil {
		return ""
	}
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":%d,"message":%q}}`, *i, code, message)
}
