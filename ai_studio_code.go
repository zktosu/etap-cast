package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	installBinPath = "/usr/local/bin/pardus-miracast"
	servicePath    = "/etc/systemd/system/pardus-miracast.service"
	runtimeDir     = "/run/pardus-miracast"
	controlSock    = "/run/pardus-miracast/control.sock"
	wpaCtrlDir     = "/run/pardus-miracast/wpa_ctrl"
	wpaConf        = "/run/pardus-miracast/wpa.conf"
	leaseFile      = "/run/pardus-miracast/dnsmasq.leases"
	p2pGoIP        = "192.168.49.1"
	rtpPort        = 1028
)

var requiredPackages = []string{
	"iw",
	"wpasupplicant",
	"dnsmasq",
	"iproute2",
	"rfkill",
	"gstreamer1.0-tools",
	"gstreamer1.0-plugins-base",
	"gstreamer1.0-plugins-good",
	"gstreamer1.0-plugins-bad",
	"gstreamer1.0-plugins-ugly",
	"gstreamer1.0-libav",
}

// Daemon <-> Client JSON Mesajları
type clientRequest struct {
	Cmd   string `json:"cmd"` // "start" | "stop"
	Name  string `json:"name,omitempty"`
	Iface string `json:"iface,omitempty"`
}

type daemonEvent struct {
	Type     string `json:"type"` // "log" | "ready" | "connected" | "disconnected" | "error"
	Msg      string `json:"msg,omitempty"`
	PeerIP   string `json:"peer_ip,omitempty"`
	PeerPort int    `json:"peer_port,omitempty"`
}

func main() {
	checkFlag := flag.Bool("check", false, "Sistem gereksinimlerini, P2P desteğini ve servis durumunu kontrol eder")
	installFlag := flag.Bool("install", false, "Paketleri yükler ve sistem servisini kurar (root gerekir)")
	startFlag := flag.Bool("start", false, "Miracast alıcısını başlatır (yetkisiz kullanıcı çalıştırabilir)")
	daemonFlag := flag.Bool("daemon", false, "Arka plan sistem servisi modunda çalıştırır (systemd içindir)")
	ifaceFlag := flag.String("iface", "", "Kullanılacak Wi-Fi arayüzü (boş bırakılırsa otomatik bulunur)")
	nameFlag := flag.String("name", "Pardus-ETAP-Tahta", "Android cihazlarda görünecek tahta adı")

	flag.Parse()

	if !*checkFlag && !*installFlag && !*startFlag && !*daemonFlag {
		fmt.Println("Pardus ETAP Miracast Alıcı (Wi-Fi Direct) CLI")
		fmt.Println("Kullanım:")
		flag.PrintDefaults()
		os.Exit(1)
	}

	if *daemonFlag {
		if err := runDaemon(); err != nil {
			fmt.Fprintf(os.Stderr, "[DAEMON HATA] %v\n", err)
			os.Exit(1)
		}
		return
	}

	if *checkFlag {
		if !runCheck(*ifaceFlag) {
			os.Exit(1)
		}
	}

	if *installFlag {
		if err := runInstall(); err != nil {
			fmt.Fprintf(os.Stderr, "[HATA] Kurulum başarısız: %v\n", err)
			os.Exit(1)
		}
	}

	if *startFlag {
		if err := runStartClient(*ifaceFlag, *nameFlag); err != nil {
			fmt.Fprintf(os.Stderr, "[HATA] %v\n", err)
			os.Exit(1)
		}
	}
}

// ---------------------------------------------------------
// 1. SİSTEM UYUMLULUK KONTROLÜ (--check)
// ---------------------------------------------------------

func runCheck(iface string) bool {
	fmt.Println("=== Pardus ETAP Miracast Sistem Kontrolü ===")
	allOK := true

	if osRelease, err := os.ReadFile("/etc/os-release"); err == nil {
		for _, line := range strings.Split(string(osRelease), "\n") {
			if strings.HasPrefix(line, "PRETTY_NAME=") {
				fmt.Printf("[BİLGİ] İşletim Sistemi: %s\n", strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), `"`))
			}
		}
	}

	// Ekran sunucusu kontrolü (Normal kullanıcı oturumunda önemli)
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		fmt.Println("[UYARI] DISPLAY/WAYLAND_DISPLAY bulunamadı. Grafik masaüstü oturumu içinden çalıştırın.")
	} else {
		fmt.Printf("[OK] Masaüstü ekran oturumu algılandı (DISPLAY=%s, WAYLAND=%s)\n", os.Getenv("DISPLAY"), os.Getenv("WAYLAND_DISPLAY"))
	}

	// Wi-Fi arayüzü
	if iface == "" {
		detected, err := detectWifiInterface()
		if err != nil {
			fmt.Printf("[HATA] Wi-Fi arayüzü bulunamadı: %v\n", err)
			allOK = false
		} else {
			iface = detected
			fmt.Printf("[OK] Wi-Fi arayüzü: %s\n", iface)
		}
	} else {
		fmt.Printf("[BİLGİ] Seçilen Wi-Fi arayüzü: %s\n", iface)
	}

	// iw list ile P2P donanım desteği (/usr/sbin yolunu da kontrol eder)
	iwPath, err := findTool("iw")
	if err != nil {
		fmt.Println("[HATA] 'iw' aracı bulunamadı (--install çalıştırın).")
		allOK = false
	} else {
		out, err := exec.Command(iwPath, "list").CombinedOutput()
		if err != nil {
			fmt.Printf("[HATA] 'iw list' çalıştırılamadı: %v\n", err)
			allOK = false
		} else {
			txt := string(out)
			if strings.Contains(txt, "P2P-client") && strings.Contains(txt, "P2P-GO") {
				fmt.Println("[OK] Wi-Fi kartı donanımsal Wi-Fi Direct (P2P-client & P2P-GO) destekliyor.")
			} else {
				fmt.Println("[HATA] Wi-Fi kartı/sürücüsü P2P (Wi-Fi Direct) desteklemiyor!")
				allOK = false
			}
		}
	}

	// Paket kontrolü
	fmt.Println("\n--- Paket Durumları ---")
	missing := 0
	for _, pkg := range requiredPackages {
		if isPackageInstalled(pkg) {
			fmt.Printf("[OK] %s\n", pkg)
		} else {
			fmt.Printf("[EKSİK] %s\n", pkg)
			missing++
			allOK = false
		}
	}

	// Sistem servisi ve soket erişim kontrolü
	fmt.Println("\n--- Arka Plan Servis Durumu ---")
	svcOut, svcErr := exec.Command("systemctl", "is-active", "pardus-miracast.service").Output()
	if svcErr == nil && strings.TrimSpace(string(svcOut)) == "active" {
		fmt.Println("[OK] pardus-miracast.service aktif ve çalışıyor.")
	} else {
		fmt.Println("[EKSİK] pardus-miracast.service çalışmıyor (sudo ile --install çalıştırın).")
		allOK = false
	}

	if conn, err := net.DialTimeout("unix", controlSock, 2*time.Second); err == nil {
		_ = conn.Close()
		fmt.Printf("[OK] Yetkisiz kullanıcı servis soketine erişebiliyor (%s).\n", controlSock)
	} else {
		fmt.Printf("[EKSİK] Servis soketine erişilemedi (%s): %v\n", controlSock, err)
		allOK = false
	}

	if missing > 0 || !allOK {
		fmt.Println("\n[SONUÇ] Eksikler var. Root ile kurulum için: sudo ./pardus-miracast --install")
	} else {
		fmt.Println("\n[SONUÇ] Sistem hazır! Yetkisiz kullanıcı ile 'pardus-miracast --start' çalıştırabilirsiniz.")
	}
	return allOK
}

func isPackageInstalled(pkg string) bool {
	cmd := exec.Command("dpkg-query", "-W", "-f=${Status}", pkg)
	out, err := cmd.Output()
	return err == nil && strings.Contains(string(out), "install ok installed")
}

func findTool(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	for _, dir := range []string{"/usr/sbin", "/sbin", "/usr/bin", "/bin"} {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s bulunamadı", name)
}

func detectWifiInterface() (string, error) {
	entries, err := filepath.Glob("/sys/class/net/*/wireless")
	if err != nil || len(entries) == 0 {
		return "", errors.New("kablosuz ağ adaptörü algılanamadı")
	}
	parts := strings.Split(entries[0], string(os.PathSeparator))
	if len(parts) < 5 {
		return "", errors.New("arayüz adı çözümlenemedi")
	}
	return parts[4], nil
}

// ---------------------------------------------------------
// 2. KURULUM: PAKETLER + SYSTEMD SERVİSİ (--install)
// ---------------------------------------------------------

func runInstall() error {
	if os.Geteuid() != 0 {
		return errors.New("kurulum için root yetkisi gerekir (sudo ./pardus-miracast --install)")
	}

	// Eksik apt paketlerini yükle
	var toInstall []string
	for _, pkg := range requiredPackages {
		if !isPackageInstalled(pkg) {
			toInstall = append(toInstall, pkg)
		}
	}

	if len(toInstall) > 0 {
		fmt.Println("[BİLGİ] Paket listesi güncelleniyor (apt-get update)...")
		upd := exec.Command("apt-get", "update")
		upd.Stdout = os.Stdout
		upd.Stderr = os.Stderr
		if err := upd.Run(); err != nil {
			return fmt.Errorf("apt-get update hatası: %w", err)
		}

		fmt.Printf("[BİLGİ] Eksik paketler yükleniyor: %s\n", strings.Join(toInstall, ", "))
		args := append([]string{"install", "-y"}, toInstall...)
		inst := exec.Command("apt-get", args...)
		inst.Stdout = os.Stdout
		inst.Stderr = os.Stderr
		if err := inst.Run(); err != nil {
			return fmt.Errorf("paket kurulum hatası: %w", err)
		}
	} else {
		fmt.Println("[OK] Gerekli tüm apt paketleri zaten kurulu.")
	}

	// Çalışan servis varsa güncelleme için durdur
	_ = exec.Command("systemctl", "stop", "pardus-miracast.service").Run()

	// Binary dosyasını /usr/local/bin/pardus-miracast yoluna kopyala
	selfPath, err := os.Executable()
	if err != nil {
		return err
	}
	selfReal, _ := filepath.EvalSymlinks(selfPath)
	if selfReal != installBinPath {
		fmt.Printf("[BİLGİ] Uygulama %s konumuna kuruluyor...\n", installBinPath)
		if err := copyFile(selfReal, installBinPath, 0755); err != nil {
			return fmt.Errorf("binary kopyalanamadı: %w", err)
		}
	}

	// Systemd servis dosyasını oluştur
	unitContent := fmt.Sprintf(`[Unit]
Description=Pardus ETAP Miracast Wi-Fi Direct Daemon
After=network.target NetworkManager.service

[Service]
Type=simple
ExecStart=%s --daemon
Restart=on-failure
RestartSec=3

[Install]
WantedBy=multi-user.target
`, installBinPath)

	if err := os.WriteFile(servicePath, []byte(unitContent), 0644); err != nil {
		return fmt.Errorf("systemd servis dosyası yazılamadı: %w", err)
	}

	// Servisi etkinleştir ve başlat
	for _, args := range [][]string{
		{"daemon-reload"},
		{"enable", "--now", "pardus-miracast.service"},
	} {
		cmd := exec.Command("systemctl", args...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("systemctl %v hatası: %w", args, err)
		}
	}

	// UFW aktifse RTP/DHCP portlarına izin ver
	if ufwPath, err := findTool("ufw"); err == nil {
		out, _ := exec.Command(ufwPath, "status").Output()
		if strings.Contains(string(out), "Status: active") {
			fmt.Println("[BİLGİ] UFW güvenlik duvarı aktif, Miracast portları (1028/udp, 67/udp) açılıyor...")
			_ = exec.Command(ufwPath, "allow", fmt.Sprintf("%d/udp", rtpPort)).Run()
			_ = exec.Command(ufwPath, "allow", "67/udp").Run()
		}
	}

	fmt.Println("\n[BAŞARILI] Kurulum tamamlandı!")
	fmt.Println("Artık normal (yetkisiz) kullanıcı ile şu komutu çalıştırabilirsiniz:")
	fmt.Println("  pardus-miracast --start")
	return nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, in)
	return err
}

// ---------------------------------------------------------
// 3. YETKİSİZ KULLANICI İSTEMCİSİ (--start)
// ---------------------------------------------------------

func runStartClient(iface, deviceName string) error {
	conn, err := net.Dial("unix", controlSock)
	if err != nil {
		return fmt.Errorf("arka plan servisine bağlanılamadı (%s). Servis kurulu mu? ('pardus-miracast --check' ile kontrol edin): %w", controlSock, err)
	}
	defer conn.Close()

	// Başlatma isteği gönder
	req := clientRequest{
		Cmd:   "start",
		Name:  deviceName,
		Iface: iface,
	}
	reqBytes, _ := json.Marshal(req)
	if _, err := conn.Write(append(reqBytes, '\n')); err != nil {
		return err
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	var playMu sync.Mutex
	var playCancel context.CancelFunc

	stopPlayback := func() {
		playMu.Lock()
		defer playMu.Unlock()
		if playCancel != nil {
			playCancel()
			playCancel = nil
		}
	}
	defer stopPlayback()

	// Ctrl+C yakalandığında servise durdur komutu gönder
	go func() {
		<-sigCh
		fmt.Println("\n[BİLGİ] Kapatılıyor...")
		stopBytes, _ := json.Marshal(clientRequest{Cmd: "stop"})
		_, _ = conn.Write(append(stopBytes, '\n'))
		stopPlayback()
		_ = conn.Close()
	}()

	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		var ev daemonEvent
		if err := json.Unmarshal(scanner.Bytes(), &ev); err != nil {
			continue
		}

		switch ev.Type {
		case "log":
			fmt.Println(ev.Msg)
		case "ready":
			fmt.Printf("\n[HAZIR] %s\n", ev.Msg)
			fmt.Println("[BİLGİ] Android cihazınızdan 'Kablosuz Ekran / Smart View / Yayınla' menüsünü açın. (Çıkmak için Ctrl+C)")
		case "error":
			return errors.New(ev.Msg)
		case "connected":
			stopPlayback()
			playMu.Lock()
			ctx, cancel := context.WithCancel(context.Background())
			playCancel = cancel
			playMu.Unlock()

			fmt.Printf("[RTSP] Android kaynağına bağlanılıyor (%s:%d)...\n", ev.PeerIP, ev.PeerPort)
			go func(c context.Context, ip string, port int) {
				gstCmd := startGStreamer()
				if err := runWFDRTSP(c, ip, port); err != nil && c.Err() == nil {
					fmt.Printf("[RTSP] Oturum sonlandı: %v\n", err)
				}
				if gstCmd != nil && gstCmd.Process != nil {
					_ = gstCmd.Process.Kill()
					_ = gstCmd.Wait()
				}
			}(ctx, ev.PeerIP, ev.PeerPort)
		case "disconnected":
			fmt.Println("[BİLGİ] Yansıtma bağlantısı kesildi. Yeni bağlantı bekleniyor...")
			stopPlayback()
		}
	}

	return nil
}

// ---------------------------------------------------------
// 4. ROOT ARKA PLAN SERVİSİ (--daemon)
// ---------------------------------------------------------

func runDaemon() error {
	if os.Geteuid() != 0 {
		return errors.New("--daemon modu root yetkisiyle çalışmalıdır")
	}

	_ = os.RemoveAll(runtimeDir)
	if err := os.MkdirAll(runtimeDir, 0755); err != nil {
		return err
	}

	listener, err := net.Listen("unix", controlSock)
	if err != nil {
		return err
	}
	// Yetkisiz kullanıcıların sokete bağlanabilmesi için izin ver
	if err := os.Chmod(controlSock, 0666); err != nil {
		return err
	}
	defer func() {
		_ = listener.Close()
		_ = os.RemoveAll(runtimeDir)
	}()

	fmt.Printf("[DAEMON] Dinleniyor: %s\n", controlSock)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		_ = listener.Close()
		os.Exit(0)
	}()

	var sessionMu sync.Mutex
	activeSession := false

	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}

		go func(c net.Conn) {
			defer c.Close()

			sessionMu.Lock()
			if activeSession {
				sessionMu.Unlock()
				sendEvent(c, daemonEvent{Type: "error", Msg: "Tahtada zaten aktif bir Miracast oturumu var."})
				return
			}
			activeSession = true
			sessionMu.Unlock()

			defer func() {
				sessionMu.Lock()
				activeSession = false
				sessionMu.Unlock()
			}()

			handleDaemonClient(c)
		}(conn)
	}
}

func sendEvent(conn net.Conn, ev daemonEvent) {
	b, _ := json.Marshal(ev)
	_, _ = conn.Write(append(b, '\n'))
}

func handleDaemonClient(conn net.Conn) {
	scanner := bufio.NewScanner(conn)
	if !scanner.Scan() {
		return
	}

	var req clientRequest
	if err := json.Unmarshal(scanner.Bytes(), &req); err != nil || req.Cmd != "start" {
		sendEvent(conn, daemonEvent{Type: "error", Msg: "Geçersiz başlatma komutu"})
		return
	}

	deviceName := strings.TrimSpace(req.Name)
	if deviceName == "" {
		deviceName = "Pardus-ETAP-Tahta"
	}

	iface := strings.TrimSpace(req.Iface)
	if iface == "" {
		var err error
		iface, err = detectWifiInterface()
		if err != nil {
			sendEvent(conn, daemonEvent{Type: "error", Msg: err.Error()})
			return
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// İstemci bağlantıyı keserse veya "stop" gönderirse P2P oturumunu temizle
	go func() {
		for scanner.Scan() {
			var r clientRequest
			if json.Unmarshal(scanner.Bytes(), &r) == nil && r.Cmd == "stop" {
				break
			}
		}
		cancel()
	}()

	runDaemonP2PSession(ctx, conn, iface, deviceName)
}

func runDaemonP2PSession(ctx context.Context, client net.Conn, iface, deviceName string) {
	sendEvent(client, daemonEvent{Type: "log", Msg: fmt.Sprintf("[BİLGİ] Arayüz: %s | Tahta Adı: %s", iface, deviceName)})

	if rfkillPath, err := findTool("rfkill"); err == nil {
		_ = exec.Command(rfkillPath, "unblock", "wifi").Run()
	}

	// NetworkManager arayüzü yönetiyorsa geçici olarak unmanaged yap
	nmManaged := false
	if nmcliPath, err := findTool("nmcli"); err == nil {
		out, err := exec.Command(nmcliPath, "-t", "-f", "DEVICE,STATE", "device").Output()
		if err == nil && strings.Contains(string(out), iface+":") && !strings.Contains(string(out), iface+":unmanaged") {
			sendEvent(client, daemonEvent{Type: "log", Msg: fmt.Sprintf("[BİLGİ] %s geçici olarak NetworkManager kontrolünden çıkarılıyor...", iface)})
			if exec.Command(nmcliPath, "device", "set", iface, "managed", "no").Run() == nil {
				nmManaged = true
				time.Sleep(1 * time.Second)
			}
		}
	}

	var wpaCmd, dnsCmd *exec.Cmd
	defer func() {
		if dnsCmd != nil && dnsCmd.Process != nil {
			_ = dnsCmd.Process.Kill()
			_ = dnsCmd.Wait()
		}
		if wpaCmd != nil && wpaCmd.Process != nil {
			_ = wpaCmd.Process.Kill()
			_ = wpaCmd.Wait()
		}
		_ = os.RemoveAll(wpaCtrlDir)
		_ = os.Remove(wpaConf)
		_ = os.Remove(leaseFile)
		if nmManaged {
			if nmcliPath, err := findTool("nmcli"); err == nil {
				_ = exec.Command(nmcliPath, "device", "set", iface, "managed", "yes").Run()
			}
		}
	}()

	_ = os.RemoveAll(wpaCtrlDir)
	if err := os.MkdirAll(wpaCtrlDir, 0700); err != nil {
		sendEvent(client, daemonEvent{Type: "error", Msg: err.Error()})
		return
	}

	confContent := fmt.Sprintf(`ctrl_interface=%s
update_config=0
device_name=%s
device_type=7-0050F204-1
p2p_go_intent=15
config_methods=virtual_push_button physical_display keypad
`, wpaCtrlDir, deviceName)

	if err := os.WriteFile(wpaConf, []byte(confContent), 0600); err != nil {
		sendEvent(client, daemonEvent{Type: "error", Msg: err.Error()})
		return
	}

	ipPath, _ := findTool("ip")
	wpaPath, err := findTool("wpa_supplicant")
	if err != nil {
		sendEvent(client, daemonEvent{Type: "error", Msg: "wpa_supplicant bulunamadı"})
		return
	}

	if ipPath != "" {
		_ = exec.Command(ipPath, "link", "set", iface, "up").Run()
	}

	wpaCmd = exec.Command(wpaPath, "-i", iface, "-c", wpaConf, "-D", "nl80211,wext")
	if err := wpaCmd.Start(); err != nil {
		sendEvent(client, daemonEvent{Type: "error", Msg: fmt.Sprintf("wpa_supplicant başlatılamadı: %v", err)})
		return
	}

	sockPath := filepath.Join(wpaCtrlDir, iface)
	if err := waitForFile(sockPath, 8*time.Second); err != nil {
		sendEvent(client, daemonEvent{Type: "error", Msg: "wpa_supplicant kontrol soketi oluşmadı"})
		return
	}

	ctrl, err := newWpaCtrl(sockPath)
	if err != nil {
		sendEvent(client, daemonEvent{Type: "error", Msg: fmt.Sprintf("wpa_supplicant soketine bağlanılamadı: %v", err)})
		return
	}
	defer ctrl.Close()

	cmds := []string{
		"SET wifi_display 1",
		"WFD_SUBELEM_SET 0 000600111c4400c8",
		"P2P_FLUSH",
		"P2P_SET listen_channel 1",
		"P2P_LISTEN",
	}
	for _, c := range cmds {
		resp, err := ctrl.Command(c)
		if err != nil || !strings.HasPrefix(resp, "OK") {
			sendEvent(client, daemonEvent{Type: "error", Msg: fmt.Sprintf("wpa komutu başarısız (%s): %s %v", c, resp, err)})
			return
		}
	}

	if err := ctrl.Attach(); err != nil {
		sendEvent(client, daemonEvent{Type: "error", Msg: fmt.Sprintf("event dinleme hatası: %v", err)})
		return
	}

	sendEvent(client, daemonEvent{Type: "ready", Msg: fmt.Sprintf("'%s' artık Android cihazlara görünür durumda!", deviceName)})

	events := make(chan string, 32)
	go ctrl.ReadEvents(events)

	wfdPorts := make(map[string]int)

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				sendEvent(client, daemonEvent{Type: "error", Msg: "wpa_supplicant bağlantısı koptu"})
				return
			}

			if strings.Contains(ev, "P2P-DEVICE-FOUND") {
				if mac := extractMAC(ev); mac != "" {
					if p := extractWfdPort(ev); p > 0 {
						wfdPorts[mac] = p
					}
				}
			} else if strings.Contains(ev, "P2P-PROV-DISC-PBC-REQ") || strings.Contains(ev, "P2P-GO-NEG-REQUEST") {
				if mac := extractMAC(ev); mac != "" {
					sendEvent(client, daemonEvent{Type: "log", Msg: fmt.Sprintf("[BAĞLANTI] Android cihaz bağlanıyor (%s)...", mac)})
					_, _ = ctrl.Command(fmt.Sprintf("P2P_CONNECT %s pbc go_intent=15", mac))
				}
			} else if strings.Contains(ev, "P2P-GROUP-STARTED") {
				p2pIface, role := parseGroupStarted(ev)
				sendEvent(client, daemonEvent{Type: "log", Msg: fmt.Sprintf("[P2P] Grup kuruldu (%s | Rol: %s)", p2pIface, role)})

				if dnsCmd != nil && dnsCmd.Process != nil {
					_ = dnsCmd.Process.Kill()
					_ = dnsCmd.Wait()
					dnsCmd = nil
				}

				var peerIP string
				if role == "GO" {
					_ = exec.Command(ipPath, "addr", "flush", "dev", p2pIface).Run()
					_ = exec.Command(ipPath, "addr", "add", p2pGoIP+"/24", "dev", p2pIface).Run()
					_ = exec.Command(ipPath, "link", "set", p2pIface, "up").Run()

					_ = os.Remove(leaseFile)
					dnsmasqPath, err := findTool("dnsmasq")
					if err != nil {
						sendEvent(client, daemonEvent{Type: "error", Msg: "dnsmasq bulunamadı"})
						continue
					}
					dnsCmd = exec.Command(dnsmasqPath,
						"--no-daemon",
						"--interface="+p2pIface,
						"--bind-interfaces",
						"--dhcp-range=192.168.49.10,192.168.49.50,12h",
						"--dhcp-leasefile="+leaseFile,
						"--port=0",
					)
					if err := dnsCmd.Start(); err != nil {
						sendEvent(client, daemonEvent{Type: "log", Msg: fmt.Sprintf("[HATA] dnsmasq başlatılamadı: %v", err)})
						continue
					}
					sendEvent(client, daemonEvent{Type: "log", Msg: "[AĞ] DHCP sunucusu hazır, Android IP alması bekleniyor..."})
					peerIP, err = waitForDHCPLease(ctx, leaseFile, 20*time.Second)
					if err != nil {
						sendEvent(client, daemonEvent{Type: "log", Msg: fmt.Sprintf("[HATA] %v", err)})
						continue
					}
				} else {
					if dhclientPath, err := findTool("dhclient"); err == nil {
						_ = exec.Command(dhclientPath, "-1", p2pIface).Run()
					}
					peerIP = p2pGoIP
				}

				peerPort := 7236
				for _, p := range wfdPorts {
					peerPort = p
					break
				}
				sendEvent(client, daemonEvent{Type: "connected", PeerIP: peerIP, PeerPort: peerPort})

			} else if strings.Contains(ev, "P2P-GROUP-REMOVED") {
				if dnsCmd != nil && dnsCmd.Process != nil {
					_ = dnsCmd.Process.Kill()
					_ = dnsCmd.Wait()
					dnsCmd = nil
				}
				sendEvent(client, daemonEvent{Type: "disconnected"})
				_, _ = ctrl.Command("P2P_LISTEN")
			}
		}
	}
}

// ---------------------------------------------------------
// WPA_SUPPLICANT KONTROL SOKETİ
// ---------------------------------------------------------

type wpaCtrl struct {
	conn      *net.UnixConn
	localSock string
}

func newWpaCtrl(remoteSock string) (*wpaCtrl, error) {
	localSock := filepath.Join(runtimeDir, fmt.Sprintf("wpa_go_%d.sock", os.Getpid()))
	_ = os.Remove(localSock)
	laddr := &net.UnixAddr{Name: localSock, Net: "unixgram"}
	raddr := &net.UnixAddr{Name: remoteSock, Net: "unixgram"}
	conn, err := net.DialUnix("unixgram", laddr, raddr)
	if err != nil {
		return nil, err
	}
	return &wpaCtrl{conn: conn, localSock: localSock}, nil
}

func (w *wpaCtrl) Close() {
	_ = w.conn.Close()
	_ = os.Remove(w.localSock)
}

func (w *wpaCtrl) Command(cmd string) (string, error) {
	if _, err := w.conn.Write([]byte(cmd)); err != nil {
		return "", err
	}
	buf := make([]byte, 4096)
	_ = w.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := w.conn.Read(buf)
	_ = w.conn.SetReadDeadline(time.Time{})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(buf[:n])), nil
}

func (w *wpaCtrl) Attach() error {
	resp, err := w.Command("ATTACH")
	if err != nil {
		return err
	}
	if !strings.HasPrefix(resp, "OK") {
		return fmt.Errorf("ATTACH reddedildi: %s", resp)
	}
	return nil
}

func (w *wpaCtrl) ReadEvents(ch chan<- string) {
	buf := make([]byte, 4096)
	for {
		n, err := w.conn.Read(buf)
		if err != nil {
			close(ch)
			return
		}
		msg := strings.TrimSpace(string(buf[:n]))
		if strings.HasPrefix(msg, "<") {
			if idx := strings.Index(msg, ">"); idx != -1 {
				msg = msg[idx+1:]
			}
		}
		ch <- msg
	}
}

// ---------------------------------------------------------
// WFD RTSP (M1 - M7) İSTEMCİ MOTORU & GSTREAMER (YETKİSİZ)
// ---------------------------------------------------------

func runWFDRTSP(ctx context.Context, ip string, port int) error {
	var conn net.Conn
	var err error
	addr := net.JoinHostPort(ip, strconv.Itoa(port))

	for i := 0; i < 10; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		conn, err = net.DialTimeout("tcp", addr, 2*time.Second)
		if err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("TCP bağlantısı kurulamadı: %w", err)
	}

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()
	defer conn.Close()

	reader := bufio.NewReader(conn)
	cseq := 1
	presentationURL := fmt.Sprintf("rtsp://%s/wfd1.0", ip)
	sessionID := ""
	sentM2 := false

	for {
		head, body, err := readRTSPMessage(reader)
		if err != nil {
			return err
		}

		if strings.HasPrefix(head, "OPTIONS ") || strings.HasPrefix(head, "GET_PARAMETER ") || strings.HasPrefix(head, "SET_PARAMETER ") {
			reqCSeq := extractHeader(head, "CSeq")

			if strings.HasPrefix(head, "OPTIONS ") {
				resp := fmt.Sprintf("RTSP/1.0 200 OK\r\nCSeq: %s\r\nPublic: org.wfa.wfd1.0, GET_PARAMETER, SET_PARAMETER\r\n\r\n", reqCSeq)
				_, _ = conn.Write([]byte(resp))

				if !sentM2 {
					sentM2 = true
					m2 := fmt.Sprintf("OPTIONS * RTSP/1.0\r\nCSeq: %d\r\nRequire: org.wfa.wfd1.0\r\n\r\n", cseq)
					cseq++
					_, _ = conn.Write([]byte(m2))
				}
			} else if strings.HasPrefix(head, "GET_PARAMETER ") {
				if strings.TrimSpace(body) == "" {
					resp := fmt.Sprintf("RTSP/1.0 200 OK\r\nCSeq: %s\r\n\r\n", reqCSeq)
					_, _ = conn.Write([]byte(resp))
				} else {
					wfdCaps := fmt.Sprintf(
						"wfd_video_formats: 00 00 02 02 0001ffff 3fffffff 00000fff 00 0000 0000 00 none none\r\n"+
							"wfd_audio_codecs: LPCM 00000003 00, AAC 0000000f 00\r\n"+
							"wfd_client_rtp_ports: RTP/AVP/UDP;unicast %d 0 mode=play\r\n", rtpPort)
					resp := fmt.Sprintf("RTSP/1.0 200 OK\r\nCSeq: %s\r\nContent-Type: text/parameters\r\nContent-Length: %d\r\n\r\n%s",
						reqCSeq, len(wfdCaps), wfdCaps)
					_, _ = conn.Write([]byte(resp))
				}
			} else if strings.HasPrefix(head, "SET_PARAMETER ") {
				resp := fmt.Sprintf("RTSP/1.0 200 OK\r\nCSeq: %s\r\n\r\n", reqCSeq)
				_, _ = conn.Write([]byte(resp))

				for _, line := range strings.Split(body, "\n") {
					line = strings.TrimSpace(line)
					if strings.HasPrefix(line, "wfd_presentation_URL:") {
						fields := strings.Fields(strings.TrimPrefix(line, "wfd_presentation_URL:"))
						if len(fields) > 0 && strings.HasPrefix(fields[0], "rtsp://") {
							presentationURL = fields[0]
						}
					}
					if strings.Contains(line, "wfd_trigger_method:") && strings.Contains(line, "SETUP") {
						m6 := fmt.Sprintf("SETUP %s/streamid=0 RTSP/1.0\r\nCSeq: %d\r\nTransport: RTP/AVP/UDP;unicast;client_port=%d\r\n\r\n",
							presentationURL, cseq, rtpPort)
						cseq++
						_, _ = conn.Write([]byte(m6))
					}
				}
			}
		} else if strings.HasPrefix(head, "RTSP/1.0 200 OK") {
			if sess := extractHeader(head, "Session"); sess != "" && sessionID == "" {
				sessionID = strings.Split(sess, ";")[0]
				m7 := fmt.Sprintf("PLAY %s/streamid=0 RTSP/1.0\r\nCSeq: %d\r\nSession: %s\r\n\r\n",
					presentationURL, cseq, sessionID)
				cseq++
				_, _ = conn.Write([]byte(m7))
				fmt.Println("[YAYIN] Miracast akışı başladı! Görüntü tahtaya aktarılıyor...")
			}
		}
	}
}

func startGStreamer() *exec.Cmd {
	args := []string{
		"udpsrc", fmt.Sprintf("port=%d", rtpPort),
		"caps=application/x-rtp,media=(string)video,clock-rate=(int)90000,encoding-name=(string)MP2T",
		"!", "rtpjitterbuffer", "latency=50",
		"!", "rtpmp2tdepay",
		"!", "tsdemux", "name=demux",
		"demux.", "!", "queue", "!", "h264parse", "!", "avdec_h264", "!", "videoconvert", "!", "autovideosink", "sync=false",
		"demux.", "!", "queue", "!", "aacparse", "!", "avdec_aac", "!", "audioconvert", "!", "autoaudiosink", "sync=false",
	}

	cmd := exec.Command("gst-launch-1.0", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Printf("[HATA] GStreamer başlatılamadı: %v\n", err)
		return nil
	}
	return cmd
}

func readRTSPMessage(r *bufio.Reader) (string, string, error) {
	var headBuf bytes.Buffer
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return "", "", err
		}
		headBuf.WriteString(line)
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	head := headBuf.String()
	contentLen := 0
	if cl := extractHeader(head, "Content-Length"); cl != "" {
		contentLen, _ = strconv.Atoi(cl)
	}
	body := ""
	if contentLen > 0 {
		buf := make([]byte, contentLen)
		if _, err := io.ReadFull(r, buf); err != nil {
			return head, "", err
		}
		body = string(buf)
	}
	return head, body, nil
}

func extractHeader(head, key string) string {
	for _, line := range strings.Split(head, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(line), strings.ToLower(key)+":") {
			return strings.TrimSpace(line[len(key)+1:])
		}
	}
	return ""
}

func waitForFile(path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return errors.New("zaman aşımı")
}

func waitForDHCPLease(ctx context.Context, path string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		data, err := os.ReadFile(path)
		if err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				fields := strings.Fields(line)
				if len(fields) >= 3 && strings.HasPrefix(fields[2], "192.168.49.") {
					return fields[2], nil
				}
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	return "", errors.New("Android cihaza DHCP IP verilemedi (zaman aşımı)")
}

func extractMAC(s string) string {
	re := regexp.MustCompile(`([0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}`)
	return re.FindString(s)
}

func extractWfdPort(s string) int {
	re := regexp.MustCompile(`wfd_dev_info=0x([0-9a-fA-F]{12})`)
	m := re.FindStringSubmatch(s)
	if len(m) == 2 {
		p, err := strconv.ParseInt(m[1][4:8], 16, 32)
		if err == nil && p > 0 {
			return int(p)
		}
	}
	return 7236
}

func parseGroupStarted(ev string) (iface, role string) {
	fields := strings.Fields(ev)
	if len(fields) >= 3 {
		return fields[1], fields[2]
	}
	return "", ""
}
