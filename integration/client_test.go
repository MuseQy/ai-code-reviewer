package integration_test

import (
	"ai-code-reviewer/internal/model"
	"context"       // 命令行端到端演示的总预算。
	"encoding/json" // 检查客户端保存的最终记录。
	"net"           // 只选择空闲临时端口，不打断用户现有服务。
	"net/http"
	"os"      // 临时目录、样例文件读取。
	"os/exec" // 构建与启动自己的命令程序。
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestDemoClientAgainstSeparateProcesses 运行 README 的命令程序，检查用户实际看见的输入输出。
func TestDemoClientAgainstSeparateProcesses(t *testing.T) {
	db, options := isolatedDB(t)
	mustMigrate(t, db)
	raw, prefix, _ := brokerFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	binaries := make(map[string]string)
	for _, name := range []string{"server", "relay", "worker", "fake-github", "send-webhook"} {
		path := filepath.Join(t.TempDir(), name+suffix)
		command := exec.CommandContext(ctx, filepath.Join(runtime.GOROOT(), "bin", "go"+suffix), "build", "-o", path, "../cmd/"+name)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v %s", name, err, output)
		}
		binaries[name] = path
	}
	admin, webhook, githubAddr := freeAddress(t), freeAddress(t), freeAddress(t)
	env := []string{"DATABASE_URL=" + options.URL, "RABBITMQ_URL=" + raw, "QUEUE_PREFIX=" + prefix,
		"HTTP_ADDR=" + admin, "WEBHOOK_ADDR=" + webhook, "GITHUB_API_URL=http://" + githubAddr,
		"GITHUB_WEBHOOK_SECRET=reviewer-cli-test-secret", "GITHUB_ALLOWED_REPOS=acme/demo", "GITHUB_TOKEN=",
		"REVIEW_MODE=demo", "DEMO_DELAY=0s", "LLM_TIMEOUT=2s", "GITHUB_TIMEOUT=2s", "DB_TIMEOUT=3s",
		"TASK_TIMEOUT=8s", "TASK_LEASE=20s", "DB_MAX_OPEN_CONNS=4", "DB_MAX_IDLE_CONNS=2"}
	// fake-github 使用单独的命令参数控制端口；其余命令通过环境变量配置。
	fakeLog, err := os.Create(filepath.Join(t.TempDir(), "fake.log"))
	if err != nil {
		t.Fatal(err)
	}
	fake := exec.CommandContext(ctx, binaries["fake-github"], "-addr", githubAddr)
	fake.Stdout, fake.Stderr = fakeLog, fakeLog
	if err := fake.Start(); err != nil {
		fakeLog.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fake.Process.Kill(); _ = fake.Wait(); _ = fakeLog.Close() })
	stopAPI := backgroundProcess(t, binaries["server"], env)
	defer stopAPI()
	stopRelay := backgroundProcess(t, binaries["relay"], env)
	defer stopRelay()
	stopWorker := backgroundProcess(t, binaries["worker"], env)
	defer stopWorker()
	client := &http.Client{Timeout: time.Second}
	waitClientAPI(t, ctx, client, admin) // 等待可查询，再发送业务请求。

	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "examples"), 0700); err != nil {
		t.Fatal(err)
	}
	runClient := func(fixture string, expectedFailure bool, args ...string) {
		t.Helper()
		path, err := filepath.Abs(filepath.Join("../examples", fixture))
		if err != nil {
			t.Fatal(err)
		}
		baseArgs := []string{"-url", "http://" + webhook + "/webhook/github", "-admin", "http://" + admin, "-file", path}
		command := exec.CommandContext(ctx, binaries["send-webhook"], append(baseArgs, args...)...)
		command.Dir = dir
		command.Env = append(os.Environ(), env...)
		output, err := command.CombinedOutput()
		t.Logf("client %s: %s", fixture, output)
		if (err != nil) != expectedFailure {
			t.Fatalf("unexpected client result: %v", err)
		}
	}
	runClient("push.json", false)
	success, err := os.ReadFile(filepath.Join(dir, "examples/.last-review.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved model.Review
	if err := json.Unmarshal(success, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Status != model.StatusCompleted || saved.Attempts != 1 || saved.Result == nil {
		t.Fatalf("bad saved success: %+v", saved)
	}
	t.Logf("sample_success=%s", success)
	runClient("pull-request.json", false, "-event", "pull_request")
	runClient("push.json", false, "-tamper")
	runClient("ping.json", false, "-event", "ping")
	stopAPI()
	stopAPI = backgroundProcess(t, binaries["server"], env)
	defer stopAPI()
	waitClientAPI(t, ctx, client, admin) // 重启速度不固定，观察 ready 而非猜测启动时间。
	runClient("push.json", false, "-check-saved")
	stopWorker()
	stopWorker = backgroundProcess(t, binaries["worker"], append(env, "REVIEW_MODE=demo-failure"))
	defer stopWorker()
	runClient("push.json", true)
	failure, err := os.ReadFile(filepath.Join(dir, "examples/.last-review.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(failure, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Status != model.StatusFailed || saved.Attempts != 3 {
		t.Fatalf("bad failure: %+v", saved)
	}
	t.Logf("sample_failure=%s", failure)
}

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	return address // 释放到子进程绑定存在很小竞争窗口，冲突应让测试明确失败。
}

// waitClientAPI 只轮询本测试拥有的 API；总 context 到期会明确失败，不无限等待。
func waitClientAPI(t *testing.T, ctx context.Context, client *http.Client, address string) {
	t.Helper()
	for {
		response, err := client.Get("http://" + address + "/ready")
		if err == nil {
			response.Body.Close() // 每一轮都释放响应体，避免用光连接。
			if response.StatusCode == http.StatusOK {
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("API not ready before test deadline")
		case <-time.After(50 * time.Millisecond): // 短轮询等待；不影响服务端运行。
		}
	}
}
