package integration_test

import (
	"ai-code-reviewer/internal/model"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSeparateProcessesRecoverCrashedWorker 验证三个真实进程，而非同一测试对象间直接调用。
func TestSeparateProcessesRecoverCrashedWorker(t *testing.T) {
	db, options := isolatedDB(t)
	mustMigrate(t, db)
	raw, prefix, _ := brokerFixture(t) // 独立队列，不使用或删除演示队列。
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	binaries := make(map[string]string)
	for _, name := range []string{"server", "relay", "worker"} {
		path := filepath.Join(t.TempDir(), name+suffix)
		build := exec.CommandContext(ctx, filepath.Join(runtime.GOROOT(), "bin", "go"+suffix), "build", "-o", path, "../cmd/"+name)
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", name, err, output)
		}
		binaries[name] = path
	}
	base, stopAPI := startProcess(t, binaries["server"], options, "demo")
	defer stopAPI()
	client := &http.Client{Timeout: 3 * time.Second}
	first := submitProcessTask(t, client, base)
	if current := fetchProcessTask(t, client, base, first); current.Status != model.StatusPending || current.Attempts != 0 {
		t.Fatalf("API executed before worker started: %+v", current)
	}
	env := []string{"DATABASE_URL=" + options.URL, "RABBITMQ_URL=" + raw, "QUEUE_PREFIX=" + prefix,
		"DB_TIMEOUT=3s", "DB_MAX_OPEN_CONNS=4", "DB_MAX_IDLE_CONNS=2", "DB_CONN_MAX_LIFETIME=1m",
		"REVIEW_MODE=demo", "DEMO_DELAY=2s", "LLM_TIMEOUT=2s", "GITHUB_TIMEOUT=1s", "TASK_TIMEOUT=4s", "TASK_LEASE=13s"}
	stopRelay := backgroundProcess(t, binaries["relay"], env)
	defer stopRelay()
	stopWorker := backgroundProcess(t, binaries["worker"], env)
	defer stopWorker()
	completed := waitProcessState(t, ctx, client, base, first, model.StatusCompleted)
	if completed.Attempts != 1 || completed.Result == nil {
		t.Fatalf("first task=%+v", completed)
	}

	second := submitProcessTask(t, client, base)
	waitProcessState(t, ctx, client, base, second, model.StatusRunning)
	stopWorker() // 强制结束持有此任务的真实进程，不调用业务 Fail 收尾。
	stopReplacement := backgroundProcess(t, binaries["worker"], append(env, "DEMO_DELAY=0s"))
	defer stopReplacement()
	recovered := waitProcessState(t, ctx, client, base, second, model.StatusCompleted)
	if recovered.Attempts != 2 {
		t.Fatalf("crashed task not recovered as second attempt: %+v", recovered)
	}
	t.Log("真实 API/relay/Worker 三进程完成异步任务；硬终止 running Worker 后，relay 在 13s 租约过期后恢复原 ID，第二次执行完成")
}

func backgroundProcess(t *testing.T, binary string, env []string) func() {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "process.log")
	file, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary)
	command.Env = append(os.Environ(), env...)
	command.Stdout, command.Stderr = file, file
	if err := command.Start(); err != nil {
		file.Close()
		t.Fatal(err)
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			_ = command.Process.Kill() // 仅终止本函数刚刚创建并持有句柄的子进程。
			_ = command.Wait()
			_ = file.Close()
			if t.Failed() {
				raw, _ := os.ReadFile(logPath)
				t.Logf("%s log:\n%s", binary, raw)
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func submitProcessTask(t *testing.T, client *http.Client, base string) string {
	t.Helper()
	response, err := client.Post(base+"/reviews", "application/json", strings.NewReader(`{"code":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var receipt model.TaskMessage
	if err := json.NewDecoder(response.Body).Decode(&receipt); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 202 || receipt.TaskID == "" {
		t.Fatalf("submission status=%d", response.StatusCode)
	}
	return receipt.TaskID
}

func fetchProcessTask(t *testing.T, client *http.Client, base, id string) model.Review {
	t.Helper()
	response, err := client.Get(base + "/reviews/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var task model.Review
	if err := json.NewDecoder(response.Body).Decode(&task); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	if response.StatusCode != 200 {
		t.Fatalf("query status=%d", response.StatusCode)
	}
	return task
}

func waitProcessState(t *testing.T, ctx context.Context, client *http.Client, base, id, desired string) model.Review {
	t.Helper()
	for {
		task := fetchProcessTask(t, client, base, id)
		if task.Status == desired {
			return task
		}
		if task.Status == model.StatusFailed {
			t.Fatalf("unexpected failure: %+v", task)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s, last task=%+v", desired, task)
		case <-time.After(50 * time.Millisecond): // 仅测试客户端短轮询，不阻塞服务端请求。
		}
	}
}
