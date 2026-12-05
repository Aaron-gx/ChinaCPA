// 补齐工具：把 total_tokens 为 0 但有 prompt/completion 的记录补成 p+c。
// 只补这一个字段，其它字段原样保留（用 map 保真）。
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
		fmt.Println("用法: filltotal -target <db> [-apply]")
		os.Exit(1)
	}

	db, err := bolt.Open(*target, 0o644, &bolt.Options{Timeout: 15 * time.Second})
	if err != nil {
		fmt.Println("打开失败:", err)
		os.Exit(1)
	}
	defer db.Close()

	var fixed, scanned int
	err = db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("requests"))
		if b == nil {
			return fmt.Errorf("无 requests bucket")
		}
		c := b.Cursor()
		type upd struct {
			k   []byte
			raw []byte
		}
		var pending []upd
		for k, v := c.First(); k != nil; k, v = c.Next() {
			scanned++
			var m map[string]any
			if json.Unmarshal(v, &m) != nil {
				continue
			}
			p, _ := m["prompt_tokens"].(float64)
			cp, _ := m["completion_tokens"].(float64)
			t, hasT := m["total_tokens"].(float64)
			if p <= 0 && cp <= 0 {
				continue
			}
			if hasT && t >= p+cp-1 {
				continue
			}
			m["total_tokens"] = int64(p + cp)
			kc := make([]byte, len(k))
			copy(kc, k)
			nb, _ := json.Marshal(m)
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
		fmt.Println("处理失败:", err)
		os.Exit(1)
	}
	fmt.Printf("扫描 %d 条，需补 total_tokens %d 条\n", scanned, fixed)
	if !*apply {
		fmt.Println("[预览] 加 -apply 写入")
	} else {
		fmt.Println("✓ 已写入")
	}
}
