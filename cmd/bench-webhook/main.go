// bench-webhook 压测 Webhook 入站吞吐（QPS/P99）与高并发同 Delivery ID 幂等风暴。
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	endpoint := flag.String("url", "http://127.0.0.1:8092/webhook/github", "Webhook 入站地址")
	payloadPath := flag.String("file", "examples/push.json", "Webhook 载荷 JSON 文件")
	event := flag.String("event", "push", "X-GitHub-Event 请求头")
	mode := flag.String("mode", "throughput", "压测模式：throughput（唯一投递吞吐）或 idempotency（并发同 ID 风暴）")
	concurrency := flag.Int("c", 20, "并发 goroutine 数")
	total := flag.Int("n", 500, "throughput 模式总请求数")
	deliveryID := flag.String("delivery", "", "idempotency 模式使用的固定 Delivery ID（留空自动生成）")
	flag.Parse()

	secret := os.Getenv("GITHUB_WEBHOOK_SECRET")
	if secret == "" {
		return fmt.Errorf("请先加载环境变量（例如 . ./scripts/demo-env.ps1），设置 GITHUB_WEBHOOK_SECRET")
	}
	raw, err := os.ReadFile(*payloadPath)
	if err != nil {
		return fmt.Errorf("read payload: %w", err)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(raw)
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	// 调大单 Host 空闲连接池，避免 Go 默认 MaxIdleConnsPerHost=2 导致压测端成为瓶颈或耗尽 TIME_WAIT 端口。
	transport := &http.Transport{
		MaxIdleConns:        *concurrency * 2,
		MaxIdleConnsPerHost: *concurrency * 2,
		IdleConnTimeout:     30 * time.Second,
	}
	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: transport,
	}
	defer transport.CloseIdleConnections()

	switch *mode {
	case "throughput":
		return runThroughput(client, *endpoint, *event, signature, raw, *concurrency, *total)
	case "idempotency":
		id := *deliveryID
		if id == "" {
			id = fmt.Sprintf("storm-%d", time.Now().UnixNano())
		}
		return runIdempotencyStorm(client, *endpoint, *event, signature, raw, *concurrency, id)
	default:
		return fmt.Errorf("不支持的 -mode=%s，请使用 throughput 或 idempotency", *mode)
	}
}

func sendOnce(client *http.Client, endpoint, event, signature, delivery string, raw []byte) (int, string, time.Duration, error) {
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return 0, "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	req.Header.Set("X-Hub-Signature-256", signature)

	started := time.Now()
	resp, err := client.Do(req)
	latency := time.Since(started)
	if err != nil {
		return 0, "", latency, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	var receipt struct {
		TaskID string `json:"task_id"`
	}
	_ = json.Unmarshal(body, &receipt)
	return resp.StatusCode, receipt.TaskID, latency, nil
}

func runThroughput(client *http.Client, endpoint, event, signature string, raw []byte, concurrency, total int) error {
	runPrefix := fmt.Sprintf("bench-%d", time.Now().UnixNano())
	var seq atomic.Int64
	latencies := make([]time.Duration, total)

	var (
		mu       sync.Mutex
		statuses = map[int]int{}
		netErrs  int
		wg       sync.WaitGroup
	)
	started := time.Now()
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				idx := int(seq.Add(1) - 1)
				if idx >= total {
					return
				}
				delivery := fmt.Sprintf("%s-%d", runPrefix, idx)
				code, _, dur, err := sendOnce(client, endpoint, event, signature, delivery, raw)
				latencies[idx] = dur
				mu.Lock()
				if err != nil {
					netErrs++
				} else {
					statuses[code]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(started)

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	qps := float64(total) / elapsed.Seconds()

	fmt.Printf("=== Webhook Throughput Benchmark ===\n")
	fmt.Printf("Concurrency : %d\n", concurrency)
	fmt.Printf("Requests    : %d\n", total)
	fmt.Printf("Duration    : %s\n", elapsed.Round(time.Millisecond))
	fmt.Printf("Throughput  : %.1f req/s (QPS)\n", qps)
	fmt.Printf("Status Map  : %v (network_errors=%d)\n", statuses, netErrs)
	fmt.Printf("Latency     : Min=%s  P50=%s  P95=%s  P99=%s  Max=%s\n",
		latencies[0].Round(100*time.Microsecond),
		percentile(latencies, 0.50).Round(100*time.Microsecond),
		percentile(latencies, 0.95).Round(100*time.Microsecond),
		percentile(latencies, 0.99).Round(100*time.Microsecond),
		latencies[len(latencies)-1].Round(100*time.Microsecond),
	)
	return nil
}

func runIdempotencyStorm(client *http.Client, endpoint, event, signature string, raw []byte, concurrency int, delivery string) error {
	startCh := make(chan struct{})
	var (
		mu       sync.Mutex
		statuses = map[int]int{}
		taskIDs  = map[string]int{}
		netErrs  int
		readyWG  sync.WaitGroup
		doneWG   sync.WaitGroup
	)
	latencies := make([]time.Duration, concurrency)

	for i := 0; i < concurrency; i++ {
		idx := i
		readyWG.Add(1)
		doneWG.Add(1)
		go func() {
			defer doneWG.Done()
			readyWG.Done()
			<-startCh // 所有 goroutine 同一瞬间起跑，构造极限竞态。
			code, taskID, dur, err := sendOnce(client, endpoint, event, signature, delivery, raw)
			latencies[idx] = dur
			mu.Lock()
			if err != nil {
				netErrs++
			} else {
				statuses[code]++
				if taskID != "" {
					taskIDs[taskID]++
				}
			}
			mu.Unlock()
		}()
	}

	readyWG.Wait()
	started := time.Now()
	close(startCh)
	doneWG.Wait()
	elapsed := time.Since(started)

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	fmt.Printf("=== Webhook Concurrent Idempotency Storm ===\n")
	fmt.Printf("Delivery ID      : %s\n", delivery)
	fmt.Printf("Concurrency      : %d simultaneous requests\n", concurrency)
	fmt.Printf("Elapsed          : %s\n", elapsed.Round(time.Millisecond))
	fmt.Printf("Status Breakdown : %v (network_errors=%d)\n", statuses, netErrs)
	fmt.Printf("Unique Task IDs  : %d (%v)\n", len(taskIDs), taskIDs)
	fmt.Printf("Latency          : P50=%s  P95=%s  P99=%s\n",
		percentile(latencies, 0.50).Round(100*time.Microsecond),
		percentile(latencies, 0.95).Round(100*time.Microsecond),
		percentile(latencies, 0.99).Round(100*time.Microsecond),
	)
	if len(taskIDs) != 1 || statuses[202] > 1 {
		return fmt.Errorf("幂等校验异常：unique_tasks=%d, http_202=%d", len(taskIDs), statuses[202])
	}
	fmt.Printf("PASS: %d 并发重复投递严格仅创建 1 条任务！\n", concurrency)
	fmt.Printf("PostgreSQL 核验命令：docker compose exec postgres psql -U review -d ai_code_reviewer -c \"SELECT count(*) FROM review_tasks WHERE github_source->>'delivery_id' = '%s';\"\n", delivery)
	return nil
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}
