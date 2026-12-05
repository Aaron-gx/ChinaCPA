// 修复残余损坏记录：补齐可推断字段（protocol/provider/attempts），
// 无法恢复的（原始 error 文本）标记为已知丢失。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	bolt "go.etcd.io/bbolt"
)

func main() {
	target := flag.String("target", "", "目标库")
	apply := flag.Bool("apply", false, "实际写入")
	flag.Parse()
	if *target == "" {
		fmt.Println("用法: repairleft -target <db> [-apply]")
		os.Exit(1)
	}

	db, err := bolt.Open(*target, 0o644, &bolt.Options{Timeout: 15 * time.Second})
	if err != nil {
		fmt.Println("打开失败:", err)
		os.Exit(1)
	}
	defer db.Close()

	var fixed int
	err = db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("requests"))
		if b == nil {
			return fmt.Errorf("无 requests bucket")
		}
		c := b.Cursor()
		type upd struct{ k, raw []byte }
		var pending []upd
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var m map[string]any
			if json.Unmarshal(v, &m) != nil {
				continue
			}
			// 只处理"有 token 但 protocol 为空"的记录
			if proto, _ := m["protocol"].(string); proto != "" {
				continue
			}
			p, _ := m["prompt_tokens"].(float64)
			if p <= 0 {
				continue
			}
			m["protocol"] = "messages" // 该时段仅 messages 协议
			if _, ok := m["provider"]; !ok || m["provider"] == "" {
				m["provider"] = "workbuddy"
			}
			if att, ok := m["attempts"]; !ok || att == nil {
				m["attempts"] = []string{"（历史记录字段丢失，原始错误信息不可恢复）"}
			}
			if e, ok := m["error"]; !ok || e == nil || e == "" {
				m["error"] = "历史记录字段丢失（旧版重算工具缺陷）"
			}
			nb, _ := json.Marshal(m)
			kc := make([]byte, len(k))
			copy(kc, k)
			pending = append(pending, upd{kc, nb})
		}
		fixed = len(pending)
		if *apply {
			for _, u := range pending {
				if err := b.Put(u.k, u.raw); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		fmt.Println("失败:", err)
		os.Exit(1)
	}
	fmt.Printf("需修复 %d 条\n", fixed)
	if !*apply {
		fmt.Println("[预览] 加 -apply")
	} else {
		fmt.Println("✓ 已写入")
	}
}
