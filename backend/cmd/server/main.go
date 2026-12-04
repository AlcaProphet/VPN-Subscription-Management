// 程序入口：环境变量解析、日志初始化、数据库迁移、路由装配与优雅退出。
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"vpn-sub/internal/log"
	"vpn-sub/internal/proxytrust"
	"vpn-sub/internal/restore"
)

func main() {
	if len(os.Args) > 1 {
		if len(os.Args) != 3 || os.Args[1] != "restore" {
			fmt.Fprintln(os.Stderr, "用法: server restore open|issue|reauthorize|close")
			os.Exit(1)
		}
		code, err := restore.RunLocalCommand(context.Background(), envOr("DATA_DIR", "./data"), os.Args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if code != "" {
			if _, err := fmt.Fprintln(os.Stdout, code); err != nil {
				fmt.Fprintln(os.Stderr, "无法交付操作码，请重新发码")
				os.Exit(1)
			}
		}
		return
	}
	// 环境变量：APP_MODE(dev|prod 默认 prod)、LOG_LEVEL(默认 info)、LOG_FORMAT(默认 console)、
	// PORT(默认 8080)、TRUST_PROXY(默认 auto)、DATA_DIR(默认 ./data)、
	// RESET_ADMIN_PASSWORD（Build3 Step 6：设置后启动即进入应急模式）
	mode := envOr("APP_MODE", "prod")
	if mode != "dev" && mode != "prod" {
		fmt.Fprintln(os.Stderr, "APP_MODE 仅支持 dev|prod")
		os.Exit(1)
	}
	// 实时日志流：环形缓冲（最近 500 条）接入统一日志管道（stdout + 缓冲并存，Build3 Step 5）
	logBuf := log.NewRingBuffer()
	runtime := log.NewRuntime(envOr("LOG_LEVEL", "info"), envOr("LOG_FORMAT", "console"), logBuf)
	logger := runtime.Logger
	streamSvc := log.NewStreamService(logBuf, logger)

	trustPolicy, err := proxytrust.Parse(envOr("TRUST_PROXY", "auto"), envOr("TRUST_PROXY_CIDRS", ""))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	app := application{
		mode: mode, dataDir: envOr("DATA_DIR", "./data"), port: envOr("PORT", "8080"),
		trust: trustPolicy, runtime: runtime, stream: streamSvc,
	}
	if err := app.run(ctx); err != nil {
		logger.Error("服务退出异常", "err", err)
		os.Exit(1)
	}
	logger.Info("服务已退出")
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
