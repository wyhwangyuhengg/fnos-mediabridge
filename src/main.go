package main

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	varDir := flag.String("var", "", "TRIM_PKGVAR: persistent data directory")
	appDest := flag.String("appdest", "", "TRIM_APPDEST: application install directory")
	initOnly := flag.Bool("init", false, "initialize config from wizard env and exit")
	applyWizard := flag.Bool("apply-wizard", false, "apply wizard env onto existing config and exit")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("MediaBridge", appVersion)
		return
	}
	if *varDir == "" {
		*varDir = os.Getenv("TRIM_PKGVAR")
	}
	if *appDest == "" {
		*appDest = os.Getenv("TRIM_APPDEST")
	}
	if *varDir == "" {
		fmt.Fprintln(os.Stderr, "错误: 缺少 -var / TRIM_PKGVAR")
		os.Exit(1)
	}
	if *appDest == "" {
		*appDest = filepath.Dir(filepath.Dir(os.Args[0]))
	}
	for _, d := range []string{"logs", "scripts", "state"} {
		_ = os.MkdirAll(filepath.Join(*varDir, d), 0755)
	}

	store := NewStore(*varDir, *appDest)
	if *initOnly {
		if err := store.Init(false); err != nil {
			fmt.Fprintln(os.Stderr, "初始化失败:", err)
			os.Exit(1)
		}
		fmt.Println("config initialized:", store.path)
		return
	}
	if *applyWizard {
		if err := store.Init(false); err != nil {
			fmt.Fprintln(os.Stderr, "初始化失败:", err)
			os.Exit(1)
		}
		if err := store.ApplyWizard(); err != nil {
			fmt.Fprintln(os.Stderr, "应用向导配置失败:", err)
			os.Exit(1)
		}
		fmt.Println("wizard config applied:", store.path)
		return
	}

	if err := store.Init(false); err != nil {
		fmt.Fprintln(os.Stderr, "配置初始化失败:", err)
		os.Exit(1)
	}
	logger, err := NewLogger(*varDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "日志初始化失败:", err)
		os.Exit(1)
	}
	cfg := store.Get()
	logger.Printf("MediaBridge %s 启动 | 数据目录=%s 安装目录=%s 管理端口=%d", appVersion, *varDir, *appDest, cfg.ManagePort)

	dav := NewWebDAVServer(logger, *varDir)
	portmap := NewPortMapper(logger)
	tunnels := NewTunnelManager(*varDir, *appDest, logger, store, portmap)
	tunnels.RestoreStates()
	strm := NewStrmManager(*varDir, store, tunnels, logger)
	// Whenever natmap reports a new mapping, refresh .strm port records.
	tunnels.SetChangeHook(func(id string) { go strm.OnTunnelChange(id) })
	strm.Start()
	app := NewApp(store, logger, dav, tunnels, strm, portmap, *varDir, *appDest)
	app.apply(cfg)
	portmap.Start(store.Get)
	strm.Wake()

	// Poll natmap notify state files (no external tools required on the NAS).
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for range t.C {
			tunnels.PollStates()
		}
	}()

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.ManagePort))
	if err != nil {
		logger.Printf("管理端口 %d 监听失败: %v", cfg.ManagePort, err)
		os.Exit(1)
	}
	h := app.Handler()
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			logger.Printf("管理服务异常退出: %v", err)
		}
	}()
	logger.Printf("管理界面已启动: http://0.0.0.0:%d/", cfg.ManagePort)

	// Unified gateway: same-origin access under the fnOS domain (HTTPS safe).
	const gatewayPrefix = "/app/mediabridge"
	sockPath := filepath.Join(*appDest, "app.sock")
	_ = os.Remove(sockPath)
	var sockSrv *http.Server
	if sockLn, err := net.Listen("unix", sockPath); err != nil {
		logger.Printf("统一网关 Socket 监听失败（端口访问不受影响）: %v", err)
	} else {
		_ = os.Chmod(sockPath, 0777)
		gw := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == gatewayPrefix {
				r2 := r.Clone(r.Context())
				u := *r.URL
				u.Path = "/"
				r2.URL = &u
				h.ServeHTTP(w, r2)
				return
			}
			http.StripPrefix(gatewayPrefix, h).ServeHTTP(w, r)
		})
		sockSrv = &http.Server{Handler: gw, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			if err := sockSrv.Serve(sockLn); err != nil && err != http.ErrServerClosed {
				logger.Printf("统一网关异常退出: %v", err)
			}
		}()
		logger.Printf("统一网关已启动: %s/ -> %s", gatewayPrefix, sockPath)
	}

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	logger.Printf("收到停止信号，正在关闭隧道与服务")
	tunnels.StopAll()
	portmap.Stop()
	strm.Stop()
	dav.Stop()
	if sockSrv != nil {
		_ = sockSrv.Close()
		_ = os.Remove(sockPath)
	}
	_ = srv.Close()
	if err := os.WriteFile(filepath.Join(*varDir, "app.pid"), []byte(""), 0644); err == nil {
		_ = os.Remove(filepath.Join(*varDir, "app.pid"))
	}
	logger.Printf("已退出")
}
