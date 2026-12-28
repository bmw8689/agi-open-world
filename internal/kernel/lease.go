package kernel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"
)

// StartLease 向仲裁器申请领导权，并持续续租。
// 续租失败 = 我已经不是 leader：立刻停写（fencing），再尝试重新夺回。
// 这是防"双主"的唯一手段：旧 leader 不会在新 leader 上台后继续写。
func (k *Kernel) StartLease(leaseURL, nodeID, token string, ttl time.Duration) error {
	var epoch int64
	call := func(path string, body map[string]any) (map[string]any, int, error) {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", leaseURL+path, bytes.NewReader(b))
		if token != "" {
			req.Header.Set("X-Lease-Token", token)
		}
		req.Header.Set("Content-Type", "application/json")
		c := &http.Client{Timeout: 5 * time.Second}
		resp, err := c.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return out, resp.StatusCode, nil
	}

	out, code, err := call("/acquire", map[string]any{"owner": nodeID, "ttl": int64(ttl.Seconds())})
	if err != nil {
		return err
	}
	if code != 200 {
		return fmt.Errorf("被别人持有：%v", out)
	}
	if e, ok := out["epoch"].(float64); ok {
		epoch = int64(e)
	}
	k.ReadOnly.Store(false)
	log.Printf("lease: leader %s epoch=%d ttl=%s", nodeID, epoch, ttl)

	go func() {
		for {
			time.Sleep(ttl / 3)
			_, code, err := call("/renew", map[string]any{"owner": nodeID, "epoch": epoch, "ttl": int64(ttl.Seconds())})
			if err == nil && code == 200 {
				continue
			}
			if !k.ReadOnly.Load() {
				k.ReadOnly.Store(true)
				log.Printf("lease: 续租失败(%v/%d)，立刻停写自保（fencing）", err, code)
			}
			// 重新夺回：只有租约真的过期才会成功，故不会和新 leader 抢
			for {
				time.Sleep(2 * time.Second)
				out, code, err := call("/acquire", map[string]any{"owner": nodeID, "ttl": int64(ttl.Seconds())})
				if err == nil && code == 200 {
					if e, ok := out["epoch"].(float64); ok {
						epoch = int64(e)
					}
					k.ReadOnly.Store(false)
					log.Printf("lease: 重新获得领导权 epoch=%d", epoch)
					break
				}
			}
		}
	}()
	return nil
}
