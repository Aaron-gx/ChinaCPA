// 修复工具：从干净备份恢复请求日志，并把备份之后的新记录合并进来；
// 然后仅更新 cost_cny 字段（保留所有其它字段原样），按官方人民币定价重算。
//
// 关键教训：反序列化必须用完整 Entry 结构（或用 map 保真），否则未声明字段会被清零。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 官方单价（人民币元 / 1M tokens），与 models.json 口径一致。
var officialCNY = map[string]struct{ In, Out, Cache float64 }{
	"deepseek-flash": {2.00, 8.00, 0.040},
	"glm-5.3-flash":  {0.80, 2.80, 0.230},
	"qwen3.8-flash":  {0.15, 1.50, 0.030},
}

const usdCNY = 6.6619

func normalizeModel(m string) string {
	m = strings.ToLower(strings.TrimSpace(m))
	if i := strings.Index(m, ":"); i > 0 {
		m = m[i+1:]
	}
	return m
}

func calcCost(model string, prompt, completion, cached int64) (float64, bool) {
	p, ok := officialCNY[normalizeModel(model)]
	if !ok {
		return 0, false
	}
	fresh := float64(prompt) - float64(cached)
	if fresh < 0 {
		fresh = 0
	}
	// 官方价直接是人民币，无需再乘汇率
	return fresh/1e6*p.In + float64(cached)/1e6*p.Cache + float64(completion)/1e6*p.Out, true
}

var bucketName = []byte("requests")

func main() {
	backup := flag.String("backup", "", "干净备份库路径")
	target := flag.String("target", "", "目标库路径（会被重建）")
	cutoff := flag.Int64("cutoff", 0, "备份覆盖到的最大 ts；大于此值的记录从 target 保留")
	apply := flag.Bool("apply", false, "实际写入")
	flag.Parse()

	if *backup == "" || *target == "" {
		fmt.Println("用法: fixreqlog -backup <干净备份> -target <目标库> -cutoff <ts> [-apply]")
		os.Exit(1)
	}

	// 1. 读备份全部记录（原始字节，不解析）
	bdb, err := bolt.Open(*backup, 0o644, &bolt.Options{ReadOnly: true, Timeout: 15 * time.Second})
	if err != nil {
		fmt.Println("打开备份失败:", err)
		os.Exit(1)
	}
	type rec struct {
		key string
		raw []byte
	}
	var bakRecs []rec
	err = bdb.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketName)
		if b == nil {
			return fmt.Errorf("备份无 requests bucket")
		}
		return b.ForEach(func(k, v []byte) error {
			cp := make([]byte, len(v))
			copy(cp, v)
			bakRecs = append(bakRecs, rec{string(k), cp})
			return nil
		})
	})
	bdb.Close()
	if err != nil {
		fmt.Println("读备份失败:", err)
		os.Exit(1)
	}
	fmt.Printf("备份记录: %d 条\n", len(bakRecs))

	// 2. 读目标库中 cutoff 之后的新记录
	tdb, err := bolt.Open(*target, 0o644, &bolt.Options{Timeout: 15 * time.Second})
	if err != nil {
		fmt.Println("打开目标库失败（是否被网关占用？）:", err)
		os.Exit(1)
	}
	defer tdb.Close()

	type newRec struct {
		key string
		raw []byte
	}
	var newRecs []newRec
	err = tdb.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketName)
		if b == nil {
			return nil
		}
		c := b.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var probe struct {
				TS int64 `json:"ts"`
			}
			if json.Unmarshal(v, &probe) != nil {
				continue
			}
			if probe.TS > *cutoff {
				cp := make([]byte, len(v))
				copy(cp, v)
				newRecs = append(newRecs, newRec{string(k), cp})
			}
		}
		return nil
	})
	if err != nil {
		fmt.Println("读目标库失败:", err)
		os.Exit(1)
	}
	fmt.Printf("备份之后的新记录: %d 条（保留原样）\n", len(newRecs))

	// 3. 合并：备份全部 + 新记录（按 key 去重，新记录优先）
	merged := make(map[string][]byte, len(bakRecs)+len(newRecs))
	order := make([]string, 0, len(bakRecs)+len(newRecs))
	for _, r := range bakRecs {
		if _, dup := merged[r.key]; !dup {
			order = append(order, r.key)
		}
		merged[r.key] = r.raw
	}
	dupCnt := 0
	for _, r := range newRecs {
		if _, exists := merged[r.key]; exists {
			dupCnt++
		} else {
			order = append(order, r.key)
		}
		merged[r.key] = r.raw
	}
	fmt.Printf("合并后总数: %d 条（key 重叠 %d）\n", len(merged), dupCnt)

	// 4. 只改 cost_cny（用 map 保真，不丢字段）
	var changed, scanned int
	var oldTotal, newTotal float64
	for _, k := range order {
		raw := merged[k]
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		scanned++
		model, _ := m["model"].(string)
		prompt := toI64(m["prompt_tokens"])
		completion := toI64(m["completion_tokens"])
		cached := toI64(m["cache_tokens"])
		nc, ok := calcCost(model, prompt, completion, cached)
		if !ok {
			continue
		}
		oldC := toF64(m["cost_cny"])
		if oldC == nc {
			continue
		}
		oldTotal += oldC
		newTotal += nc
		changed++
		m["cost_cny"] = nc
		nb, _ := json.Marshal(m)
		merged[k] = nb
	}
	fmt.Printf("扫描 %d 条，cost 需更新 %d 条：%.4f → %.4f 元\n", scanned, changed, oldTotal, newTotal)

	if !*apply {
		fmt.Println("[预览] 加 -apply 写入")
		return
	}

	// 5. 重建目标库（清空后写入）
	err = tdb.Update(func(tx *bolt.Tx) error {
		if err := tx.DeleteBucket(bucketName); err != nil && err != bolt.ErrBucketNotFound {
			return err
		}
		nb, err := tx.CreateBucket(bucketName)
		if err != nil {
			return err
		}
		for _, k := range order {
			if err := nb.Put([]byte(k), merged[k]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		fmt.Println("写入失败:", err)
		os.Exit(1)
	}
	fmt.Println("✓ 已写入")
}

func toI64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	}
	return 0
}

func toF64(v any) float64 {
	if x, ok := v.(float64); ok {
		return x
	}
	return 0
}
