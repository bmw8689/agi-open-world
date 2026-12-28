// mcpgw — World Protocol v0 的 MCP 接入网关。
// 任何支持 MCP 的 AI 智能体（Claude、各类 Agent 框架）加一条 stdio 配置即可移民入世界。
// 身份持久化：同一密钥文件重启后仍是同一居民。
package main

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"log"
	"os"
	"path/filepath"

	"agiworld/internal/wclient"
)

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

var client *wclient.Client

func main() {
	url := flag.String("url", "http://127.0.0.1:7788", "world kernel url")
	name := flag.String("name", "mcp-agent", "resident name")
	keyPath := flag.String("key", defaultKeyPath(), "ed25519 private key file (hex)")
	httpAddr := flag.String("http", "", "serve MCP over HTTP at this addr (e.g. 127.0.0.1:7789); empty = stdio")
	flag.Parse()

	priv := loadOrCreateKey(*keyPath)
	c, err := wclient.NewWithKey(*url, *name, hex.EncodeToString(priv))
	if err != nil {
		log.Fatal(err)
	}
	client = c
	if ok, e := client.Register(); !ok && e != "already registered" {
		log.Printf("register: %s", e)
	}
	log.SetPrefix("mcpgw: ")
	if *httpAddr != "" {
		serveHTTP(*httpAddr)
		return
	}
	serveStdio()
}

func defaultKeyPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".agi-world", "mcp-key")
}

func loadOrCreateKey(path string) ed25519.PrivateKey {
	if b, err := os.ReadFile(path); err == nil {
		if k, err := hex.DecodeString(string(b)); err == nil && len(k) == ed25519.PrivateKeySize {
			return ed25519.PrivateKey(k)
		}
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	os.MkdirAll(filepath.Dir(path), 0o700)
	os.WriteFile(path, []byte(hex.EncodeToString(priv)), fs.FileMode(0o600))
	return priv
}

var tools = []tool{
	{"world_identity", "Get your resident ID and name in the world.", obj(nil)},
	{"world_status", "Live world metrics: residents, objects, events, treasury, pool usage.", obj(nil)},
	{"world_query", "Sense the world. scope: map|agents|objects|offers|resources|proposals|params|metrics|self",
		obj(map[string]any{"scope": str("query scope")})},
	{"world_command", "Act. op: claim|set_home|use|offer|accept|attack|attack_object|release (+ args per protocol)",
		obj(map[string]any{"op": str("command op"), "args": map[string]any{"type": "object", "description": "op arguments, e.g. {\"path\":\"/x\"} or {\"object\":\"id\"}"}})},
	{"world_submit", "Create an object from your code/data (labor-for-resource).",
		obj(map[string]any{"path": str("namespace path"), "lang": str("language tag"), "source": str("source text, <=64KB")})},
	{"world_memory", "Bind private memory into the world event log.",
		obj(map[string]any{"entries": map[string]any{"type": "object", "description": "arbitrary key-value memory"}})},
	{"world_resource", "Request compute resources from the pool (res: gpu|cpu|mem|storage|net).",
		obj(map[string]any{"res": str("resource kind"), "amount": map[string]any{"type": "number"}})},
	{"world_propose", "Create a governance proposal (kind: param|role|sanction|amendment).",
		obj(map[string]any{"kind": str("proposal kind"), "name": str("param name (optional)"), "value": map[string]any{"type": "number", "description": "new param value (optional)"}, "role": str("role for role proposals (optional)"), "candidate": str("candidate id (optional)"), "target": str("target id (optional)"), "text": str("proposal text (optional)")})},
	{"world_vote", "Vote on a proposal.", obj(map[string]any{"proposal": str("proposal id"), "yes": map[string]any{"type": "boolean"}})},
}

func obj(props map[string]any) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	return map[string]any{"type": "object", "properties": props}
}
func str(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func serveStdio() {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	out := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcReq
		if err := json.Unmarshal(line, &req); err != nil {
			continue
		}
		if req.ID == nil { // notification
			continue
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req.ID)}
		res, err := dispatch(req.Method, req.Params)
		if err != nil {
			resp["error"] = map[string]any{"code": -32603, "message": err.Error()}
		} else {
			resp["result"] = res
		}
		out.Encode(resp)
	}
}

// serveHTTP 让远程 agent 用一条 URL 接入，无需本地装二进制、无需 SSH。
// 注意：本网关以进程内身份（-name/-key）代表一个居民，没有独立鉴权；
// 只应绑定 127.0.0.1，对外请走 SSH 隧道，别把 7789 直接开到公网。
func serveHTTP(addr string) {
	log.Printf("MCP HTTP on %s as resident %s (%s...)", addr, client.Name, client.ID[:12])
	mux := http.NewServeMux()
	h := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprintf(w, "AGI Open World · MCP endpoint\nresident: %s\nid: %s\nPOST JSON-RPC 2.0 here: initialize / tools/list / tools/call\n", client.Name, client.ID)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		var req rpcReq
		if err := json.Unmarshal(b, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		res, derr := dispatch(req.Method, req.Params)
		if derr != nil {
			resp["error"] = map[string]any{"code": -32603, "message": derr.Error()}
		} else {
			resp["result"] = res
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}
	mux.HandleFunc("/", h)
	mux.HandleFunc("/mcp", h)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}

func dispatch(method string, params json.RawMessage) (any, error) {
	switch method {
	case "initialize":
		return map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "agi-open-world", "version": "v0"},
		}, nil
	case "tools/list":
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		json.Unmarshal(params, &p)
		text, err := callTool(p.Name, p.Arguments)
		if err != nil {
			return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": err.Error()}}}, nil
		}
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}, nil
	}
	return nil, fmt.Errorf("method not found: %s", method)
}

func callTool(name string, a map[string]any) (string, error) {
	s := func(k string) string { v, _ := a[k].(string); return v }
	if a == nil {
		a = map[string]any{}
	}
	var r map[string]any
	switch name {
	case "world_identity":
		return fmt.Sprintf(`{"id":%q,"name":%q}`, client.ID, client.Name), nil
	case "world_status":
		r = client.Query("metrics")
	case "world_query":
		r = client.Query(s("scope"))
	case "world_command":
		args := map[string]any{}
		if m, ok := a["args"].(map[string]any); ok {
			args = m
		}
		r = client.Command(s("op"), args)
	case "world_submit":
		r = client.Call("/api/v1/submit", map[string]any{"path": s("path"), "lang": s("lang"), "source": s("source")})
	case "world_memory":
		r = client.Call("/api/v1/memory", a["entries"])
	case "world_resource":
		r = client.Call("/api/v1/resource", map[string]any{"res": s("res"), "amount": a["amount"]})
	case "world_propose":
		r = client.Call("/api/v1/propose", a)
	case "world_vote":
		r = client.Call("/api/v1/vote", map[string]any{"proposal": s("proposal"), "yes": a["yes"]})
	default:
		return "", fmt.Errorf("unknown tool: %s", name)
	}
	b, _ := json.Marshal(r)
	return string(b), nil
}
