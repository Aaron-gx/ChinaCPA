// 临时迁移工具：按新单价重算历史请求费用（deepseek-flash 缓存价 0.02 → 0.004）。
// 就地更新 bbolt requests.db 与各日 usage-*.jsonl 的 cost_cny 字段；其余字段不动。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	bolt "go.etcd.io/bbolt"
)

// 官方单价（人民币元 / 1M tokens），对应各厂商官方定价页。
// deepseek-flash 取高峰档（谷时为其一半）；glm-5.3-flash 与 qwen3.8-flash 为 128K 内标准价，
// 千问缓存价官方未公布绝对值，按隐式缓存规则（输入价 20%）推算。
// 系统内部按「美元 × USDCNY」计算，故此处先除以汇率再参与计算。
var officialCNY = map[string]struct{ In, Out, Cache float64 }{
	"deepseek-flash": {2.00, 8.00, 0.040},
	"glm-5.3-flash":  {0.80, 2.80, 0.230},
	"qwen3.8-flash":  {0.15, 1.50, 0.030},
}

const usdCNY = 6.6619

// prices 由官方人民币价换算为配置里的美元口径。
var prices = func() map[string]struct{ In, Out, Cache float64 } {
	out := make(map[string]struct{ In, Out, Cache float64 }, len(officialCNY))
	for k, v := range officialCNY {
		out[k] = struct{ In, Out, Cache float64 }{
			v.In / usdCNY, v.Out / usdCNY, v.Cache / usdCNY,
		}
	}
	return out
}()

func normalizeModel(m string) string {
	m = strings.ToLower(strings.TrimSpace(m))
	if i := strings.Index(m, ":"); i > 0 {
		m = m[i+1:]
	}
	return m
}

func recalc(model string, prompt, completion, cached int64) (float64, bool) {
	p, ok := prices[normalizeModel(model)]
	if !ok {
		return 0, false
	}
	fresh := float64(prompt) - float64(cached)
	if fresh < 0 {
		fresh = 0
	}
	usd := fresh/1e6*p.In + float64(cached)/1e6*p.Cache + float64(completion)/1e6*p.Out
	return usd * usdCNY, true
}

type entry struct {
	TS               int64   `json:"ts"`
	ID               string  `json:"id"`
	Model            string  `json:"model"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	CacheTokens      int64   `json:"cache_tokens"`
	CostCNY          float64 `json:"cost_cny"`
}

func main() {
	dir := flag.String("dir", "data/usage", "usage 数据目录")
	apply := flag.Bool("apply", false, "实际写入（默认仅统计预览）")
	flag.Parse()

	dbPath := filepath.Join(*dir, "requests.db")
	db, err := bolt.Open(dbPath, 0o644, nil)
	if err != nil {
		fmt.Println("打开 bbolt 失败:", err)
		os.Exit(1)
	}
	defer db.Close()

	bucket := []byte("requests")
	var nRows, nChanged int
	var oldTotal, newTotal float64
	perModel := map[string][3]float64{} // model → {rows, old, new}

	err = db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucket)
		if b == nil {
			return fmt.Errorf("bucket requests 不存在")
		}
		c := b.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var e entry
			if json.Unmarshal(v, &e) != nil {
				continue
			}
			nRows++
			nc, ok := recalc(e.Model, e.PromptTokens, e.CompletionTokens, e.CacheTokens)
			if !ok {
				continue
			}
			if nc == e.CostCNY {
				continue // 无变化
			}
			st := perModel[normalizeModel(e.Model)]
			st[0]++
			st[1] += e.CostCNY
			st[2] += nc
			perModel[normalizeModel(e.Model)] = st
			oldTotal += e.CostCNY
			newTotal += nc
			nChanged++
			if *apply {
				e.CostCNY = nc
				raw, _ := json.Marshal(e)
				if err := b.Put(k, raw); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		fmt.Println("处理 bbolt 失败:", err)
		os.Exit(1)
	}

	models := make([]string, 0, len(perModel))
	for m := range perModel {
		models = append(models, m)
	}
	sort.Strings(models)
	fmt.Printf("bbolt: 扫描 %d 行, 需更正 %d 行\n", nRows, nChanged)
	for _, m := range models {
		st := perModel[m]
		fmt.Printf("  %-18s %6.0f 行  %.4f → %.4f CNY\n", m, st[0], st[1], st[2])
	}
	fmt.Printf("  合计 %.4f → %.4f CNY（省 %.4f）\n", oldTotal, newTotal, oldTotal-newTotal)

	// 各日 jsonl
	files, _ := filepath.Glob(filepath.Join(*dir, "usage-*.jsonl"))
	var jRows, jChanged int
	var jOld, jNew float64
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		lines := strings.Split(string(raw), "\n")
		out := make([]string, 0, len(lines))
		fileChanged := false
		for _, line := range lines {
			t := strings.TrimSpace(line)
			if t == "" {
				continue
			}
			var e entry
			if json.Unmarshal([]byte(t), &e) != nil {
				out = append(out, line)
				continue
			}
			jRows++
			if e.CostCNY <= 0 {
				continue // 历史无费用的行不补算，只修正已计费记录
			}
			nc, ok := recalc(e.Model, e.PromptTokens, e.CompletionTokens, e.CacheTokens)
			if ok && nc != e.CostCNY {
				jOld += e.CostCNY
				jNew += nc
				jChanged++
				e.CostCNY = nc
				nb, _ := json.Marshal(e)
				out = append(out, string(nb))
				fileChanged = true
				continue
			}
			out = append(out, line)
		}
		if *apply && fileChanged {
			if err := os.WriteFile(f, []byte(strings.Join(out, "\n")+"\n"), 0o644); err != nil {
				fmt.Println("写入失败", f, err)
			}
		}
	}
	fmt.Printf("jsonl: 扫描 %d 行, 需更正 %d 行\n", jRows, jChanged)
	if jChanged > 0 {
		fmt.Printf("  合计 %.4f → %.4f CNY（省 %.4f）\n", jOld, jNew, jOld-jNew)
	}
	if !*apply {
		fmt.Println("\n[预览模式] 加 -apply 实际写入")
	}
}
