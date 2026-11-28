// 本命令模拟 GitHub 的发送端：原样读 JSON → 计算 HMAC → HTTP POST → 用返回 ID 查询真实数据库记录。
package main

import (
	"bytes"         // []byte 包装成 HTTP 请求体。
	"crypto/hmac"   // 发送方与接收方使用相同签名算法。
	"crypto/sha256" // SHA-256 摘要。
	"encoding/hex"  // 摘要转成请求头需要的十六进制。
	"encoding/json" // 读取响应中的任务 ID。
	"flag"          // 参数解析。
	"fmt"           // 输出结果和错误。
	"io"            // 读取有界 HTTP 响应。
	"net/http"      // 真实本机 HTTP 客户端。
	"os"            // 读取示例文件、环境变量，保存验收快照。
	"strings"       // 拼接用户显式指定的服务地址。
	"time"          // 唯一演示投递编号和客户端超时。

	"ai-code-reviewer/internal/model"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	} // 把失败映射成非零退出码。
}

func run() error {
	file := flag.String("file", "examples/push.json", "事件 JSON 文件")
	event := flag.String("event", "push", "X-GitHub-Event")
	endpoint := flag.String("url", "http://127.0.0.1:8092/webhook/github", "Webhook 地址")
	admin := flag.String("admin", "http://127.0.0.1:8091", "本机查询 API 根地址")
	delivery := flag.String("delivery", fmt.Sprintf("local-%d", time.Now().UnixNano()), "投递 ID；重复此值应返回同一任务")
	tamper := flag.Bool("tamper", false, "签名后追加空格，演示签名验证失败")
	noWait := flag.Bool("no-wait", false, "只提交并输出 task_id，不等待审查，方便停 Worker / MQ 演示")
	waitLimit := flag.Duration("wait", 2*time.Minute, "等待终态的最长时间")
	check := flag.Bool("check-saved", false, "只查上次保存的 ID，验证重启后报告未改变")
	flag.Parse()
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	const savedPath = "examples/.last-review.json" // 这是客户端验收快照，不是服务端数据库。
	var id string
	var original []byte
	if *check {
		var err error
		original, err = os.ReadFile(savedPath)
		if err != nil {
			return err
		}
		var saved model.Review
		if err := json.Unmarshal(original, &saved); err != nil {
			return err
		}
		id = saved.ID // 不再次 POST，避免用新建记录冒充重启持久化。
	} else {
		secret := os.Getenv("GITHUB_WEBHOOK_SECRET")
		if secret == "" {
			return fmt.Errorf("请先在当前终端设置与服务端相同的 GITHUB_WEBHOOK_SECRET")
		}
		raw, err := os.ReadFile(*file)
		if err != nil {
			return err
		}
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(raw)
		signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if *tamper {
			raw = append(raw, ' ')
		} // JSON 仍合法，但原始字节已经改变，应得到 401。
		req, err := http.NewRequest(http.MethodPost, *endpoint, bytes.NewReader(raw))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", *event)
		req.Header.Set("X-GitHub-Delivery", *delivery)
		req.Header.Set("X-Hub-Signature-256", signature)
		started := time.Now() // 接收耗时与整个任务耗时分开观察。
		response, err := client.Do(req)
		if err != nil {
			return err
		}
		body, err := readBody(response)
		if err != nil {
			return err
		}
		fmt.Printf("Webhook HTTP %d; acceptance=%s\n%s\n", response.StatusCode, time.Since(started).Round(time.Millisecond), body)
		if *tamper {
			if response.StatusCode != 401 {
				return fmt.Errorf("篡改测试应返回 401")
			}
			fmt.Println("Tamper check passed: signature rejected")
			return nil
		}
		var receipt struct {
			TaskID string `json:"task_id"`
			Error  struct {
				TaskID string `json:"task_id"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &receipt); err != nil {
			return err
		}
		id = receipt.TaskID
		if id == "" {
			id = receipt.Error.TaskID
		} // 同步失败也可查到 failed 任务。
		if id == "" {
			if response.StatusCode != 200 {
				return fmt.Errorf("Webhook 未创建任务，HTTP %d", response.StatusCode)
			}
			return nil // ping/ignored 不创建审查记录。
		}
	}
	if *noWait && !*check {
		fmt.Printf("Accepted task_id=%s; query %s/reviews/%s\n", id, *admin, id)
		return nil
	}
	if id == "" || strings.ContainsAny(id, "/?#") {
		return fmt.Errorf("响应没有合法 task_id")
	}
	deadline := time.Now().Add(*waitLimit)
	var result []byte
	for { // 入站请求已经结束；这些 GET 仅查询，不会再次触发审查。
		response, err := client.Get(strings.TrimRight(*admin, "/") + "/reviews/" + id)
		if err != nil {
			return err
		}
		result, err = readBody(response)
		if err != nil {
			return err
		}
		if response.StatusCode != 200 {
			return fmt.Errorf("查询 HTTP %d", response.StatusCode)
		}
		var current model.Review
		if err := json.Unmarshal(result, &current); err != nil {
			return err
		}
		fmt.Printf("task=%s status=%s attempts=%d last_error=%s\n", id, current.Status, current.Attempts, current.LastErrorCode)
		if *check || current.Status == model.StatusCompleted || current.Status == model.StatusFailed {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("等待超时，任务仍已保存；请检查 relay/worker 并按 ID 继续查询")
		}
		time.Sleep(500 * time.Millisecond) // 只在演示客户端短轮询，HTTP 服务不阻塞等审查。
	}
	fmt.Printf("Database record\n%s\n", result)
	if *check {
		if !bytes.Equal(original, result) {
			return fmt.Errorf("重启后记录发生变化")
		}
		fmt.Println("Restart check passed: full JSON unchanged")
		return nil
	}
	if err := os.WriteFile(savedPath, result, 0600); err != nil {
		return err
	}
	var task model.Review
	if err := json.Unmarshal(result, &task); err != nil {
		return err
	}
	if task.Status != model.StatusCompleted {
		return fmt.Errorf("任务已保存但审查未完成，当前状态 %s", task.Status)
	}
	fmt.Println("Demo passed: completed task persisted and queried")
	return nil
}

func readBody(response *http.Response) ([]byte, error) {
	defer response.Body.Close() // 所有返回路径都释放连接资源。
	data, err := io.ReadAll(io.LimitReader(response.Body, 2*1024*1024+1))
	if len(data) > 2*1024*1024 {
		return nil, fmt.Errorf("响应超过演示客户端上限")
	}
	return data, err
}
