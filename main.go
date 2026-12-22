package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"lanroom/internal/server"
)

func main() {
	log.SetFlags(log.LstdFlags)
	port := flag.Int("port", server.DefaultPort, "HTTP 服务端口")
	dataDirFlag := flag.String("data-dir", "", "数据目录（默认：程序旁的 lanroom-data/）")
	noOpen := flag.Bool("no-open", false, "启动时不自动打开房主控制台")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "LanRoom %s — 局域网房间：文字、图片、文件\n\n用法：lanroom [选项]\n\n选项：\n", server.AppVersion)
		flag.PrintDefaults()
		fmt.Fprintf(flag.CommandLine.Output(), "\n环境变量：LANROOM_DATA_DIR 指定数据目录（--data-dir 优先）。\n")
	}
	flag.Parse()
	if *port < 1 || *port > 65535 {
		fmt.Fprintln(os.Stderr, "端口必须在 1-65535 之间")
		os.Exit(2)
	}

	// Preflight loopback too: on macOS a wildcard 0.0.0.0 bind can succeed even while
	// another app already listens on 127.0.0.1:<port>, which would steal the host console URL.
	if probe, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", *port)); err == nil {
		_ = probe.Close()
	} else {
		if url, ok := probeRunningInstance(*port); ok {
			fmt.Printf("LanRoom 已在运行。\n控制台入口：%s\n", url)
			if !*noOpen {
				if err := openBrowser(url); err != nil {
					fmt.Fprintf(os.Stderr, "无法自动打开浏览器，请手动复制上面的入口地址：%v\n", err)
				}
			}
			return
		}
		fmt.Fprintf(os.Stderr, "无法监听 127.0.0.1:%d：%v\n", *port, err)
		fmt.Fprintf(os.Stderr, "端口 %d 可能已被其他程序占用。请关闭占用程序，或使用 --port 指定其他端口（换端口后访客需要重新扫码，设备身份会重新建立）。\n", *port)
		os.Exit(1)
	}

	// Bind before touching runtime data so a second launch never interferes with a running instance.
	listenAddr := fmt.Sprintf("0.0.0.0:%d", *port)
	ln, err := net.Listen("tcp4", listenAddr)
	if err != nil {
		if url, ok := probeRunningInstance(*port); ok {
			fmt.Printf("LanRoom 已在运行。\n控制台入口：%s\n", url)
			if !*noOpen {
				if err := openBrowser(url); err != nil {
					fmt.Fprintf(os.Stderr, "无法自动打开浏览器，请手动复制上面的入口地址：%v\n", err)
				}
			}
			return
		}
		fmt.Fprintf(os.Stderr, "无法监听 %s：%v\n", listenAddr, err)
		fmt.Fprintf(os.Stderr, "端口 %d 可能已被其他程序占用。请关闭占用程序，或使用 --port 指定其他端口（换端口后访客需要重新扫码，设备身份会重新建立）。\n", *port)
		os.Exit(1)
	}

	// Resolve/create the data directory only after the port is ours, so a second launch
	// or a failed bind never touches/creates data folders.
	chosen := strings.TrimSpace(*dataDirFlag)
	if chosen == "" {
		chosen = strings.TrimSpace(os.Getenv("LANROOM_DATA_DIR"))
	}
	dataDir, source, err := resolveDataDir(chosen)
	if err != nil {
		_ = ln.Close()
		fmt.Fprintf(os.Stderr, "无法准备数据目录：%v\n", err)
		os.Exit(1)
	}

	launchToken := server.NewLaunchToken()
	srv, err := server.NewServer(server.Config{
		Port:        *port,
		DataDir:     dataDir,
		LaunchToken: launchToken,
	})
	if err != nil {
		_ = ln.Close()
		fmt.Fprintf(os.Stderr, "启动 LanRoom 失败：%v\n", err)
		os.Exit(1)
	}

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	serveErr := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	authURL := fmt.Sprintf("http://127.0.0.1:%d/auth/host?k=%s", *port, launchToken)
	printStartup(srv, dataDir, source, *port)

	opened := false
	if !*noOpen {
		if err := openBrowser(authURL); err != nil {
			fmt.Fprintf(os.Stderr, "未能自动打开浏览器（%v）。请手动复制下面的控制台入口到浏览器：\n%s\n", err, authURL)
		} else {
			opened = true
		}
	}
	if !opened {
		if *noOpen {
			fmt.Println("已按 --no-open 跳过自动打开浏览器；去掉该参数重启即可自动进入房主控制台。")
		}
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	exitCode := 0
	select {
	case <-sigCh:
		fmt.Println("\n收到退出信号，正在关闭 LanRoom…")
	case <-srv.ShutdownChan():
		fmt.Println("\n房主已退出房间，正在关闭 LanRoom…")
	case err := <-serveErr:
		fmt.Fprintf(os.Stderr, "HTTP 服务异常退出：%v\n", err)
		exitCode = 1
	}

	// Graceful shutdown: notify clients, abort uploads/connections, stop HTTP, release data.
	srv.NotifyStopping()
	time.Sleep(80 * time.Millisecond)
	srv.CloseUploads()
	srv.CloseConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	if err := httpSrv.Shutdown(ctx); err != nil {
		_ = httpSrv.Close()
	}
	cancel()
	srv.Close()
	fmt.Println("LanRoom 已停止。数据已保存，可关闭此页面。")
	os.Exit(exitCode)
}

func probeRunningInstance(port int) (string, bool) {
	client := &http.Client{Timeout: 2 * time.Second}
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/api/local/relaunch", port), nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("X-LanRoom", "1")
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", false
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.URL == "" {
		return "", false
	}
	return out.URL, true
}

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func printStartup(srv *server.Server, dataDir, source string, port int) {
	fmt.Printf("\nLanRoom %s 已启动\n", server.AppVersion)
	fmt.Printf("数据目录：%s（%s）\n", dataDir, source)
	fmt.Printf("本机控制台：http://127.0.0.1:%d/ （仅本机可访问）\n", port)
	nets := srv.Networks()
	if len(nets) == 0 {
		fmt.Println("未检测到局域网 IPv4 地址；请检查 Wi-Fi/有线网络连接。")
	} else {
		fmt.Println("访客加入地址（同一局域网，扫码或打开链接）：")
		for _, n := range nets {
			u := srv.InviteURL(n.IP)
			if u == "" {
				continue
			}
			primary := ""
			if n.Primary {
				primary = "  ← 默认"
			}
			fmt.Printf("  [%s] %s%s\n", n.Name, u, primary)
		}
	}
	fmt.Println("按 Ctrl+C 退出；房主也可以在浏览器控制台点击“退出 LanRoom”。")
	fmt.Println()
}
