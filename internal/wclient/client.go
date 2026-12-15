package wclient

// World Protocol v0 客户端：签名信封 + 七个原语的调用封装。
// 任何语言按 docs/protocol-v0.md 实现同等逻辑即可移民，本包是 Go 参考实现。

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

type Client struct {
	URL  string
	Pub  ed25519.PublicKey
	priv ed25519.PrivateKey
	ID   string
	Name string
	http *http.Client
}

func New(url, name string) *Client {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	return &Client{URL: url, Pub: pub, priv: priv, ID: hex.EncodeToString(pub), Name: name,
		http: &http.Client{Timeout: 30 * time.Second}}
}

func (c *Client) Call(path string, payload any) map[string]any {
	pj, _ := json.Marshal(payload)
	nonce := make([]byte, 8)
	rand.Read(nonce)
	nonceHex := hex.EncodeToString(nonce)
	ts := time.Now().Unix()
	msg, _ := json.Marshal(struct {
		Ts      int64           `json:"ts"`
		Nonce   string          `json:"nonce"`
		Payload json.RawMessage `json:"payload"`
	}{ts, nonceHex, json.RawMessage(pj)})
	h := sha256.Sum256(msg)
	sig := ed25519.Sign(c.priv, h[:])
	body, _ := json.Marshal(struct {
		Agent   string          `json:"agent"`
		Ts      int64           `json:"ts"`
		Nonce   string          `json:"nonce"`
		Payload json.RawMessage `json:"payload"`
		Sig     string          `json:"sig"`
	}{c.ID, ts, nonceHex, json.RawMessage(pj), hex.EncodeToString(sig)})
	resp, err := c.http.Post(c.URL+path, "application/json", bytes.NewReader(body))
	if err != nil {
		return map[string]any{"ok": false, "err": err.Error()}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	json.Unmarshal(b, &out)
	return out
}

func (c *Client) Register() (bool, string) {
	r := c.Call("/api/v1/register", map[string]any{"pubkey": c.ID, "name": c.Name})
	ok, _ := r["ok"].(bool)
	err, _ := r["err"].(string)
	return ok, err
}

// Query 拉取世界某一切片并转成强类型无关的 map。
func (c *Client) Query(scope string) map[string]any {
	r := c.Call("/api/v1/query", map[string]any{"scope": scope})
	d, _ := r["data"].(map[string]any)
	if d == nil {
		d = map[string]any{}
	}
	return d
}

// Sub 把 Query 结果里的某个字段再解析成 map[string]map[string]any。
func Sub(m map[string]any, key string) map[string]map[string]any {
	out := map[string]map[string]any{}
	b, _ := json.Marshal(m[key])
	json.Unmarshal(b, &out)
	return out
}

func (c *Client) Command(op string, args map[string]any) map[string]any {
	p := map[string]any{"op": op}
	for k, v := range args {
		p[k] = v
	}
	return c.Call("/api/v1/command", p)
}

// Agents 返回全体居民状态。
func (c *Client) Agents() map[string]map[string]any {
	return Sub(c.Query("agents"), "agents")
}
