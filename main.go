package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"virtual_escpos_printer/internal/escpos"
	"virtual_escpos_printer/internal/printer"
	"virtual_escpos_printer/internal/web"
)

func defaultConfigPath() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".virtual_escpos_printer.json")
	}
	return "virtual_escpos_printer.json"
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

func main() {
	webPort := flag.Int("web", 8088, "Port for Web Control Panel")
	basePort := flag.Int("base-port", 9100, "Starting TCP port for default virtual printers")
	configPath := flag.String("config", defaultConfigPath(), "Path to JSON printer config file")
	noOpen := flag.Bool("no-open", false, "Do not auto-open browser on start")
	flag.Parse()

	hub := printer.NewHub()
	defer hub.Close()

	loaded, err := hub.LoadConfig(*configPath)
	if err != nil {
		log.Printf("warning: cannot load config %s: %v", *configPath, err)
	}
	if !loaded {
		defaults := []printer.PrinterConfig{
			{ID: "bill", Name: "Máy Bill Quầy", Port: *basePort, Kind: escpos.KindReceipt, PaperSize: "80mm", Mode: escpos.FaultOK, DelayMs: 0, Enabled: true},
			{ID: "kitchen", Name: "Máy Bếp", Port: *basePort + 1, Kind: escpos.KindReceipt, PaperSize: "80mm", Mode: escpos.FaultOK, DelayMs: 0, Enabled: true},
			{ID: "label", Name: "Máy Tem Trà Sữa", Port: *basePort + 2, Kind: escpos.KindLabel, PaperSize: "50x30", Mode: escpos.FaultOK, DelayMs: 0, Enabled: true},
		}
		for _, cfg := range defaults {
			if err := hub.AddPrinter(cfg); err != nil {
				log.Printf("warning: %v", err)
			}
		}
	}
	hub.SetConfigPath(*configPath)

	// Start discovery AFTER config is loaded so each distinct BindIP gets its own SNMP UDP 161 responder.
	discovery := printer.StartDiscovery(hub)
	defer discovery.Close()

	webSrv := web.NewServer(hub)
	addr := fmt.Sprintf(":%d", *webPort)

	snap := hub.Snapshot()
	webURL := fmt.Sprintf("http://localhost:%d", *webPort)
	fmt.Println("========================================")
	fmt.Println(" Virtual ESC/POS Printer đang chạy!")
	fmt.Printf(" Web UI:  %s\n", webURL)
	for _, ip := range snap.LocalIPs {
		fmt.Printf(" LAN UI:  http://%s:%d\n", ip, *webPort)
	}
	fmt.Printf(" Printers: :%d (Bill), :%d (Bếp), :%d (Tem)\n", *basePort, *basePort+1, *basePort+2)
	fmt.Println("========================================")

	if !*noOpen {
		go func() {
			time.Sleep(250 * time.Millisecond)
			openBrowser(webURL)
		}()
	}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		<-sigCh
		fmt.Println("\nĐang dừng...")
		hub.Close()
		os.Exit(0)
	}()

	log.Fatal(http.ListenAndServe(addr, webSrv.Handler()))
}
