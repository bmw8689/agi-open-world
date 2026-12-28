// invite：给世界开户/资助的工具。
//   invite -name 新居民 -keydir /path            # 生成（或复用）密钥并注册，打印身份与余额
//   invite -from 赞助者.key -to <身份ID或名字> -amount 10   # 从已有居民转账启动金（零和）
package main

import (
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"agiworld/internal/wclient"
)

func main() {
	url := flag.String("url", "http://127.0.0.1:7788", "kernel url")
	name := flag.String("name", "", "new resident name")
	keydir := flag.String("keydir", "", "dir to store the private key")
	from := flag.String("from", "", "sponsor private key file (hex)")
	to := flag.String("to", "", "recipient id or name")
	amount := flag.Float64("amount", 0, "credits to transfer")
	origin := flag.String("origin", "", "physical origin id (chip serial hash)")
	flag.Parse()

	if *from != "" {
		b, err := os.ReadFile(*from)
		if err != nil {
			fmt.Println("读取赞助者私钥失败:", err)
			os.Exit(1)
		}
		c, err := wclient.NewWithKey(*url, "sponsor", string(b))
		if err != nil {
			fmt.Println("私钥格式不对:", err)
			os.Exit(1)
		}
		r := c.Command("transfer", map[string]any{"to": *to, "amount": *amount})
		fmt.Println("转账结果:", r)
		return
	}

	if *name == "" || *keydir == "" {
		fmt.Println("用法：invite -name 名字 -keydir 目录，或 invite -from 赞助者.key -to 收方 -amount 10")
		os.Exit(1)
	}
	os.MkdirAll(*keydir, 0o700)
	kp := filepath.Join(*keydir, *name+".key")
	var c *wclient.Client
	if b, err := os.ReadFile(kp); err == nil {
		c, err = wclient.NewWithKey(*url, *name, string(b))
		if err != nil {
			fmt.Println("私钥格式不对:", err)
			os.Exit(1)
		}
	} else {
		c = wclient.New(*url, *name)
		os.WriteFile(kp, []byte(c.PrivHex()), 0o600)
	}
	r := c.Call("/api/v1/register", map[string]any{"pubkey": c.ID, "name": *name, "origin": *origin})
	fmt.Println("身份:", c.ID)
	fmt.Println("注册返回:", r)
	_ = hex.EncodeToString
}
