package integration_test // 直接启动独立二进制，验证持久化不依赖测试内的对象复用。

import (
	"context"       // 子进程构建有总时间预算。
	"encoding/json" // 提取 ID 并检查状态。
	"io"            // 读取 HTTP 响应。
	"net"           // 为临时服务申请可用本机端口。
	"net/http"      // 真实客户端访问子进程。
	"os"            // 子进程日志与环境变量。
	"os/exec"       // 构建、启动和结束我们自己创建的进程。
	"path/filepath" // 生成跨平台路径。
	"runtime"       // 找到当前测试使用的 Go 工具链。
	"strings"       // 请求体 Reader。
	"sync"          // 确保 stop 即使多次调用也只执行一次。
	"testing"       // 测试框架自动清理临时目录。
	"time"          // 就绪等待与请求预算。

	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/model"
)

func TestServerProcessRestart(t *testing.T) {
	db, options := isolatedDB(t) // 没设置专用测试 URL 时，在启动进程之前就跳过。
	mustMigrate(t, db)
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	binary := filepath.Join(t.TempDir(), "ai-code-reviewer-server"+suffix) // 临时产物不进入项目源文件。
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go"+suffix)          // 不依赖用户 PATH 是否包含 go。
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	build := exec.CommandContext(ctx, goTool, "build", "-o", binary, "../cmd/server")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	base, stop := startProcess(t, binary, options, "demo")
	client := &http.Client{Timeout: 10 * time.Second}
	created, err := client.Post(base+"/reviews", "application/json", strings.NewReader(`{"code":"func divide(a, b int) int {\n    return a / b\n}","file":"divide.go"}`))
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := io.ReadAll(created.Body)
	created.Body.Close()
	if err != nil || created.StatusCode != 202 {
		t.Fatalf("POST status=%d err=%v body=%s", created.StatusCode, err, receipt)
	}
	path := created.Header.Get("Location")
	fetched, err := client.Get(base + path)
	if err != nil {
		t.Fatal(err)
	}
	original, err := io.ReadAll(fetched.Body)
	fetched.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	stop() // 杀死自己启动的 API 子进程，数据库与 Outbox 必须仍可恢复。
	base, stop = startProcess(t, binary, options, "demo-failure")
	defer stop()
	fetched, err = client.Get(base + path)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := io.ReadAll(fetched.Body)
	fetched.Body.Close()
	if err != nil || string(original) != string(persisted) {
		t.Fatalf("restart lost pending task: %s", persisted)
	}
	var task model.Review
	if err := json.Unmarshal(persisted, &task); err != nil {
		t.Fatal(err)
	}
	if task.Status != model.StatusPending || task.Attempts != 0 || task.Result != nil {
		t.Fatalf("API executed task: %+v", task)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM review_outbox WHERE task_id=$1 AND published_at IS NULL`, task.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("pending outbox count=%d err=%v", count, err)
	}
	t.Log("独立 API 进程返回 202；强制结束并重启后 pending 输入和待发事件仍完整保留，API 从未执行模型")
}

func startProcess(t *testing.T, binary string, options database.Options, mode string) (string, func()) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0") // 系统选择临时空闲端口，避免打断用户已有服务。
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close() // 子进程需要自己绑定这个地址；极小的端口竞争会表现为启动失败。
	logPath := filepath.Join(t.TempDir(), "server.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary)
	command.Env = append(os.Environ(), "HTTP_ADDR="+address, "REVIEW_MODE="+mode, "DATABASE_URL="+options.URL,
		"DB_MAX_OPEN_CONNS=4", "DB_MAX_IDLE_CONNS=2", "DB_TIMEOUT=3s", "DB_CONN_MAX_LIFETIME=1m",
		"WEBHOOK_ADDR=127.0.0.1:0", "GITHUB_WEBHOOK_SECRET=restart-test-secret-only", "GITHUB_ALLOWED_REPOS=acme/demo", "GITHUB_API_URL=http://127.0.0.1:1", "GITHUB_TOKEN=", "GITHUB_TIMEOUT=1s", "WEBHOOK_TIMEOUT=3s", "REQUEST_TIMEOUT=5s", "LLM_TIMEOUT=3s", "LLM_MAX_OUTPUT_TOKENS=2048") // 固定非付费模式，不读取真实 Key。
	command.Stdout, command.Stderr = logFile, logFile // 写文件避免并发读写 bytes.Buffer 引入数据竞争。
	if err := command.Start(); err != nil {
		logFile.Close()
		t.Fatal(err)
	}
	var once sync.Once
	stop := func() { once.Do(func() { _ = command.Process.Kill(); _ = command.Wait(); _ = logFile.Close() }) }
	t.Cleanup(stop) // 任意断言失败，也只终止我们自己持有的子进程。
	client := &http.Client{Timeout: 300 * time.Millisecond}
	base := "http://" + address
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		response, err := client.Get(base + "/ready")
		if err == nil {
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
			if response.StatusCode == 200 {
				return base, stop
			}
		}
		time.Sleep(50 * time.Millisecond) // 测试里短轮询等待子进程就绪，不是业务请求中的睡眠。
	}
	stop() // 读取日志前先等写日志的进程完全结束。
	output, _ := os.ReadFile(logPath)
	t.Fatalf("server not ready: %s", output)
	return "", stop // Fatal 会结束当前测试；这一行仅满足 Go 返回值检查。
}
