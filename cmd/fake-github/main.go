// 本命令是可观察的假 GitHub API；真实模式不需要启动它。
package main

import (
	"ai-code-reviewer/internal/model"
	"encoding/json"
	"errors"   // 识别 HTTP 服务正常关闭。
	"flag"     // -addr 允许修改本地测试端口。
	"log"      // 明确输出模拟来源，不打印任何令牌。
	"net/http" // 独立本机假 API 服务。
	"os"
	"time" // 为读写设置上限。

	"ai-code-reviewer/internal/fixture"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8097", "本地假 GitHub 地址")
	changesPath := flag.String("changes", "", "可选的本地 ChangeSet JSON，例如 examples/token-diff.json")
	flag.Parse()
	handler := fixture.GitHubHandler()
	if *changesPath != "" {
		data, err := os.ReadFile(*changesPath)
		if err != nil {
			log.Fatal(err)
		}
		var changes model.ChangeSet
		if err := json.Unmarshal(data, &changes); err != nil {
			log.Fatal(err)
		}
		handler, err = fixture.TokenGitHubHandler(changes)
		if err != nil {
			log.Fatal(err)
		}
	}
	server := &http.Server{Addr: *addr, Handler: handler, ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 5 * time.Second}
	log.Printf("FAKE GitHub API at %s; only acme/demo fixture is available", *addr)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
