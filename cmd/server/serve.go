package main

import (
	"context"   // 监听生命周期与停机预算。
	"errors"    // 正常关闭不视为故障。
	"fmt"       // 对启动错误补充说明。
	"log"       // 输出安全的监听和停机信息。
	"net"       // 先绑定所有端口，任一失败就释放已经绑定的端口。
	"net/http"  // 两个监听器共用业务依赖，各自提供不同路由。
	"os"        // Ctrl+C 信号。
	"os/signal" // 把操作系统信号转换成 context 取消。
	"sync"      // 停机时等待全部 Serve goroutine 彻底退出。
	"syscall"   // 兼容服务管理器的 SIGTERM。
	"time"      // 有限等待正在处理的请求。
)

func serve(logger *log.Logger, budget time.Duration, servers ...*http.Server) error {
	listeners := make([]net.Listener, 0, len(servers))
	for _, server := range servers {
		listener, err := net.Listen("tcp", server.Addr)
		if err != nil {
			for _, opened := range listeners {
				_ = opened.Close()
			}
			return fmt.Errorf("listen: %w", err)
		}
		listeners = append(listeners, listener)
	}
	stopCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	results := make(chan error, len(servers)) // 每个 Serve 最多写一次，退出时不会阻塞发送者。
	var serveWG sync.WaitGroup
	for i, server := range servers {
		srv, ln := server, listeners[i]
		serveWG.Add(1)
		go func() {
			defer serveWG.Done()
			results <- srv.Serve(ln)
		}()
		logger.Printf("listening at %s", srv.Addr)
	}
	var failure error
	select {
	case <-stopCtx.Done():
		stop() // 再按 Ctrl+C 可让系统直接退出。
	case err := <-results:
		failure = err // 某个监听意外失败也需要停止其他监听器。
	}
	logger.Print("shutting down; waiting for active requests")
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	shutdowns := make(chan error, len(servers))
	for _, server := range servers {
		srv := server
		go func() { shutdowns <- srv.Shutdown(ctx) }()
	} // 同时停止接收新请求。
	for range servers {
		if err := <-shutdowns; err != nil && failure == nil {
			failure = err
		}
	}
	for _, server := range servers {
		_ = server.Close()
	} // Shutdown 超时后强制关闭本程序的连接。
	serveWG.Wait()
	if failure != nil && !errors.Is(failure, http.ErrServerClosed) {
		return fmt.Errorf("serve/shutdown: %w", failure)
	}
	logger.Print("server stopped")
	return nil
}
