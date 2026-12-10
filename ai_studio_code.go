package main

import (
	"bufio"
	"bytes"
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
	"syscall"
	"time"
)

const (
	wpaCtrlDir = "/var/run/wpa_supplicant_miracast"
	wpaConf    = "/tmp/pardus-miracast-wpa.conf"
	leaseFile  = "/tmp/pardus-miracast-leases.conf"
	p2pGoIP    = "192.168.49.1"
	rtpPort    = 1028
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

func main() {
	checkFlag := flag.Bool("check", false, "Sistem gereksinimlerini ve Wi-Fi P2P uyumluluğunu kontrol eder")
	installFlag := flag.Bool("install", false, "Gerekli eksik paketleri apt ile sisteme yükler")
	startFlag := flag.Bool("start", false, "Miracast alıcısını başlatır ve tahtayı Android'e görünür kılar")
	ifaceFlag := flag.String("iface", "", "Kullanılacak Wi-Fi arayüzü (boş bırakılırsa otomatik bulunur)")
	nameFlag := flag.String("name", "Pardus-ETAP-Tahta", "Android cihazlarda görünecek tahta adı")
	fullscreenFlag := flag.Bool("fullscreen", true, "Görüntüyü tam ekran aç")

	flag.Parse()

	if !*checkFlag && !*installFlag && !*startFlag {
		fmt.Println("Pardus ETAP Miracast Alıcı (Wi-Fi Direct) CLI")
		fmt.Println("Kullanım:")
		flag.PrintDefaults()
		os.Exit(1)
	}

	if *checkFlag {
		ok := runCheck(*ifaceFlag)
		if !ok {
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
		if err := runStart(*ifaceFlag, *nameFlag, *fullscreenFlag); err != nil {
			fmt.Fprintf(os.Stderr, "[HATA] Miracast başlatılamadı: %v\n", err)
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

	// OS Kontrolü
	if osRelease, err := os.ReadFile("/etc/os-release"); err == nil {
		for _, line := range strings.Split(string(osRelease), "\n") {
			if strings.HasPrefix(line, "PRETTY_NAME=") {
				fmt.Printf("[BİLGİ] İşletim Sistemi: %s\n", strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), `"`))
			}
		}
	}

	// Root kontrolü
	if os.Geteuid() != 0 {
		fmt.Println("[UYARI] Root yetkisi yok. --install ve --start için 'sudo -E' gereklidir.")
	} else {
		fmt.Println("[OK] Root yetkisi mevcut.")
	}

	// Ekran sunucusu kontrolü
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		fmt.Println("[UYARI] DISPLAY/WAYLAND_DISPLAY tanımlı değil! Tahta masaüstünde görüntü açmak için 'sudo -E' ile çalıştırın.")
	} else {
		fmt.Printf("[OK] Ekran ortamı tespit edildi (DISPLAY=%s, WAYLAND=%s).\n", os.Getenv("DISPLAY"), os.Getenv("WAYLAND_DISPLAY"))
	}

	// Wi-Fi arayüzü ve P2P donanım desteği
	if iface == "" {
		detected, err := detectWifiInterface()
		if err != nil {
			fmt.Printf("[HATA] Wi-Fi arayüzü bulunamadı: %v\n", err)
			allOK = false
		} else {
			iface = detected
			fmt.Printf("[OK] Wi-Fi arayüzü tespit edildi: %s\n", iface)
		}
	} else {
		fmt.Printf("[BİLGİ] Seçilen Wi-Fi arayüzü: %s\n", iface)
	}

	// iw list ile P2P-client ve P2P-GO desteği
	if _, err := exec.LookPath("iw"); err != nil {
		fmt.Println("[HATA] 'iw' aracı kurulu değil. P2P donanım desteği kontrol edilemedi (--install çalıştırın).")
		allOK = false
	} else {
		out, err := exec.Command("iw", "list").CombinedOutput()
		if err != nil {
			fmt.Printf("[HATA] 'iw list' çalıştırılamadı: %v\n", err)
			allOK = false
		} else {
			txt := string(out)
			hasClient := strings.Contains(txt, "P2P-client")
			hasGO := strings.Contains(txt, "P2P-GO")
			if hasClient && hasGO {
				fmt.Println("[OK] Wi-Fi kartı donanımsal Wi-Fi Direct (P2P-client & P2P-GO) destekliyor.")
			} else {
				fmt.Println("[HATA] Wi-Fi kartı veya sürücüsü P2P (Wi-Fi Direct) desteklemiyor! Miracast çalışmayabilir.")
				allOK = false
			}
		}
	}

	// Paket kontrolü
	fmt.Println("\n--- Paket Durumları ---")
	missing := 0
	for _, pkg := range requiredPackages {
		if isPackageInstalled(pkg) {
			fmt.Printf("[OK] %s kurulu\n", pkg)
		} else {
			fmt.Printf("[EKSİK] %s kurulu değil\n", pkg)
			missing++
			allOK = false
		}
	}

	if missing > 0 {
		fmt.Printf("\n[SONUÇ] %d eksik paket var. Yüklemek için: sudo %s --install\n", missing, os.Args[0])
	} else if allOK {
		fmt.Println("\n[SONUÇ] Sistem Miracast ekran yansıtma için hazır!")
	}
	return allOK
}

func isPackageInstalled(pkg string) bool {
	cmd := exec.Command("dpkg-query", "-W", "-f=${Status}", pkg)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "install ok installed")
}

func detectWifiInterface() (string, error) {
	entries, err := filepath.Glob("/sys/class/net/*/wireless")
	if err != nil || len(entries) == 0 {
		return "", errors.New("kablosuz ağ adaptörü algılanamadı")
	}
	// /sys/class/net/<iface>/wireless
	parts := strings.Split(entries[0], string(os.PathSeparator))
	if len(parts) < 5 {
		return "", errors.New("arayüz adı çözümlenemedi")
	}
	return parts[4], nil
}

// ---------------------------------------------------------
// 2. EKSİK PAKETLERİ YÜKLEME (--install)
// ---------------------------------------------------------

func runInstall() error {
	if os.Geteuid() != 0 {
		return errors.New("paket yüklemek için root yetkisi gerekir (sudo ile çalıştırın)")
	}

	var toInstall []string
	for _, pkg := range requiredPackages {
		if !isPackageInstalled(pkg) {
			toInstall = append(toInstall, pkg)
		}
	}

	if len(toInstall) == 0 {
		fmt.Println("[OK] Gerekli tüm paketler zaten kurulu.")
		return nil
	}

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
	return inst.Run()
}

// ---------------------------------------------------------
// 3. MİRACAST ALICISINI BAŞLATMA (--start)
// ---------------------------------------------------------

func runStart(iface, deviceName string, fullscreen bool) error {
	if os.Geteuid() != 0 {
		return errors.New("Wi-Fi P2P ve ağ yönetimi için 'sudo -E' ile çalıştırmalısınız")
	}
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		fmt.Println("[UYARI] DISPLAY değişkeni boş. Görüntü açılmayabilir, 'sudo -E' kullanmanız önerilir.")
	}

	var err error
	if iface == "" {
		iface, err = detectWifiInterface()
		if err != nil {
			return err
		}
	}

	fmt.Printf("[BİLGİ] Arayüz: %s | Tahta Adı: %s\n", iface, deviceName)

	// Wi-Fi kilidini aç
	_ = exec.Command("rfkill", "unblock", "wifi").Run()

	// NetworkManager arayüzü yönetiyorsa geçici olarak devre dışı bırak
	nmManaged := false
	if _, err := exec.LookPath("nmcli"); err == nil {
		out, err := exec.Command("nmcli", "-t", "-f", "DEVICE,STATE", "device").Output()
		if err == nil && strings.Contains(string(out), iface+":") && !strings.Contains(string(out), iface+":unmanaged") {
			fmt.Printf("[BİLGİ] %s geçici olarak NetworkManager kontrolünden çıkarılıyor...\n", iface)
			if err := exec.Command("nmcli", "device", "set", iface, "managed", "no").Run(); err == nil {
				nmManaged = true
			}
			time.Sleep(1 * time.Second)
		}
	}

	// Temizlik fonksiyonu
	var wpaCmd, dnsCmd, gstCmd *exec.Cmd
	cleanup := func() {
		fmt.Println("\n[BİLGİ] Miracast kapatılıyor ve ağ ayarları geri yükleniyor...")
		if gstCmd != nil && gstCmd.Process != nil {
			_ = gstCmd.Process.Kill()
		}
		if dnsCmd != nil && dnsCmd.Process != nil {
			_ = dnsCmd.Process.Kill()
		}
		if wpaCmd != nil && wpaCmd.Process != nil {
			_ = wpaCmd.Process.Kill()
		}
		_ = os.RemoveAll(wpaCtrlDir)
		_ = os.Remove(wpaConf)
		_ = os.Remove(leaseFile)
		if nmManaged {
			_ = exec.Command("nmcli", "device", "set", iface, "managed", "yes").Run()
			fmt.Printf("[OK] %s tekrar NetworkManager yönetimine verildi.\n", iface)
		}
	}
	defer cleanup()

	// Ctrl+C / SIGTERM yakala
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	// wpa_supplicant konfigürasyonu oluştur
	_ = os.RemoveAll(wpaCtrlDir)
	_ = os.MkdirAll(wpaCtrlDir, 0755)
	confContent := fmt.Sprintf(`ctrl_interface=%s
update_config=0
device_name=%s
device_type=7-0050F204-1
p2p_go_intent=15
config_methods=virtual_push_button physical_display keypad
`, wpaCtrlDir, deviceName)

	if err := os.WriteFile(wpaConf, []byte(confContent), 0600); err != nil {
		return err
	}

	// Arayüzü hazırla ve wpa_supplicant başlat
	_ = exec.Command("ip", "link", "set", iface, "up").Run()
	wpaCmd = exec.Command("wpa_supplicant", "-i", iface, "-c", wpaConf, "-D", "nl80211,wext")
	if err := wpaCmd.Start(); err != nil {
		return fmt.Errorf("wpa_supplicant başlatılamadı: %w", err)
	}

	sockPath := filepath.Join(wpaCtrlDir, iface)
	if err := waitForFile(sockPath, 8*time.Second); err != nil {
		return fmt.Errorf("wpa_supplicant kontrol soketi oluşmadı: %w", err)
	}

	ctrl, err := newWpaCtrl(sockPath)
	if err != nil {
		return fmt.Errorf("wpa_supplicant soketine bağlanılamadı: %w", err)
	}
	defer ctrl.Close()

	// WFD (Wi-Fi Display) ayarlarını yükle ve dinlemeyi başlat
	cmds := []string{
		"SET wifi_display 1",
		"WFD_SUBELEM_SET 0 000600111c4400c8", // Primary Sink, Session Available, Port 7236, 200Mbps
		"P2P_FLUSH",
		"P2P_SET listen_channel 1",
		"P2P_LISTEN",
	}
	for _, c := range cmds {
		resp, err := ctrl.Command(c)
		if err != nil || !strings.HasPrefix(resp, "OK") {
			return fmt.Errorf("wpa komutu başarısız (%s): %s %v", c, resp, err)
		}
	}

	if err := ctrl.Attach(); err != nil {
		return fmt.Errorf("event dinleme başlatılamadı: %w", err)
	}

	fmt.Printf("\n[HAZIR] '%s' artık Android cihazlarda 'Kablosuz Ekran / Smart View / Cast' listesinde görünür durumda!\n", deviceName)
	fmt.Println("[BİLGİ] Bağlantı bekleniyor... (Çıkmak için Ctrl+C)")

	events := make(chan string, 32)
	go ctrl.ReadEvents(events)

	wfdPorts := make(map[string]int) // MAC -> WFD TCP Port (varsayılan 7236)

	for {
		select {
		case <-sigCh:
			return nil
		case ev, ok := <-events:
			if !ok {
				return errors.New("wpa_supplicant bağlantısı koptu")
			}
			// Olayları işle
			if strings.Contains(ev, "P2P-DEVICE-FOUND") {
				mac := extractMAC(ev)
				if mac != "" {
					if p := extractWfdPort(ev); p > 0 {
						wfdPorts[mac] = p
					}
				}
			} else if strings.Contains(ev, "P2P-PROV-DISC-PBC-REQ") || strings.Contains(ev, "P2P-GO-NEG-REQUEST") {
				mac := extractMAC(ev)
				if mac != "" {
					fmt.Printf("[BAĞLANTI] Android cihaz bağlanmak istiyor (%s), kabul ediliyor...\n", mac)
					_, _ = ctrl.Command(fmt.Sprintf("P2P_CONNECT %s pbc go_intent=15", mac))
				}
			} else if strings.Contains(ev, "P2P-GROUP-STARTED") {
				p2pIface, role := parseGroupStarted(ev)
				fmt.Printf("[P2P] Grup kuruldu -> Arayüz: %s | Rol: %s\n", p2pIface, role)

				// Önceki servisleri temizle
				if gstCmd != nil && gstCmd.Process != nil {
					_ = gstCmd.Process.Kill()
				}
				if dnsCmd != nil && dnsCmd.Process != nil {
					_ = dnsCmd.Process.Kill()
				}

				var peerIP string
				if role == "GO" {
					_ = exec.Command("ip", "addr", "flush", "dev", p2pIface).Run()
					_ = exec.Command("ip", "addr", "add", p2pGoIP+"/24", "dev", p2pIface).Run()
					_ = exec.Command("ip", "link", "set", p2pIface, "up").Run()

					_ = os.Remove(leaseFile)
					dnsCmd = exec.Command("dnsmasq",
						"--no-daemon",
						"--interface="+p2pIface,
						"--bind-interfaces",
						"--dhcp-range=192.168.49.10,192.168.49.50,12h",
						"--dhcp-leasefile="+leaseFile,
						"--port=0",
					)
					if err := dnsCmd.Start(); err != nil {
						fmt.Printf("[HATA] dnsmasq başlatılamadı: %v\n", err)
						continue
					}
					fmt.Println("[AĞ] DHCP sunucusu başlatıldı, Android'in IP alması bekleniyor...")
					peerIP, err = waitForDHCPLease(leaseFile, 20*time.Second)
					if err != nil {
						fmt.Printf("[HATA] %v\n", err)
						continue
					}
				} else {
					fmt.Println("[AĞ] İstemci rolünde IP alınıyor...")
					_ = exec.Command("dhclient", "-1", p2pIface).Run()
					peerIP = p2pGoIP
				}

				// WFD Portunu belirle
				peerPort := 7236
				for _, p := range wfdPorts {
					peerPort = p
					break
				}

				fmt.Printf("[RTSP] Android kaynağına bağlanılıyor (%s:%d)...\n", peerIP, peerPort)
				go func(ip string, port int) {
					gstCmd = startGStreamer(fullscreen)
					if err := runWFDRTSP(ip, port); err != nil {
						fmt.Printf("[RTSP] Oturum sonlandı: %v\n", err)
					}
					if gstCmd != nil && gstCmd.Process != nil {
						_ = gstCmd.Process.Kill()
					}
					fmt.Println("[BİLGİ] Yeni bağlantı için tekrar dinlemeye geçiliyor...")
					_, _ = ctrl.Command("P2P_LISTEN")
				}(peerIP, peerPort)

			} else if strings.Contains(ev, "P2P-GROUP-REMOVED") {
				fmt.Println("[P2P] Yansıtma grubu sonlandırıldı. Tekrar dinleniyor...")
				if gstCmd != nil && gstCmd.Process != nil {
					_ = gstCmd.Process.Kill()
				}
				if dnsCmd != nil && dnsCmd.Process != nil {
					_ = dnsCmd.Process.Kill()
				}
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
	localSock := fmt.Sprintf("/tmp/wpa_go_ctrl_%d.sock", os.Getpid())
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
// WFD RTSP (M1 - M7) İSTEMCİ MOTORU
// ---------------------------------------------------------

func runWFDRTSP(ip string, port int) error {
	var conn net.Conn
	var err error
	addr := net.JoinHostPort(ip, strconv.Itoa(port))

	// Android'in RTSP sunucusunun ayağa kalkması için birkaç deneme yap
	for i := 0; i < 10; i++ {
		conn, err = net.DialTimeout("tcp", addr, 2*time.Second)
		if err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("TCP bağlantısı kurulamadı: %w", err)
	}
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

		// Kaynak (Android) tarafından gelen RTSP İstekleri (M1, M3, M4, M5, M16)
		if strings.HasPrefix(head, "OPTIONS ") || strings.HasPrefix(head, "GET_PARAMETER ") || strings.HasPrefix(head, "SET_PARAMETER ") {
			reqCSeq := extractHeader(head, "CSeq")

			if strings.HasPrefix(head, "OPTIONS ") {
				// M1 Yanıtı
				resp := fmt.Sprintf("RTSP/1.0 200 OK\r\nCSeq: %s\r\nPublic: org.wfa.wfd1.0, GET_PARAMETER, SET_PARAMETER\r\n\r\n", reqCSeq)
				_, _ = conn.Write([]byte(resp))

				if !sentM2 {
					sentM2 = true
					// M2 Gönder (Sink -> Source)
					m2 := fmt.Sprintf("OPTIONS * RTSP/1.0\r\nCSeq: %d\r\nRequire: org.wfa.wfd1.0\r\n\r\n", cseq)
					cseq++
					_, _ = conn.Write([]byte(m2))
				}
			} else if strings.HasPrefix(head, "GET_PARAMETER ") {
				if strings.TrimSpace(body) == "" {
					// M16 Keep-Alive
					resp := fmt.Sprintf("RTSP/1.0 200 OK\r\nCSeq: %s\r\n\r\n", reqCSeq)
					_, _ = conn.Write([]byte(resp))
				} else {
					// M3 Yanıtı (Tahtanın desteklediği WFD video/ses formatları)
					wfdCaps := fmt.Sprintf(
						"wfd_video_formats: 00 00 02 02 0001ffff 3fffffff 00000fff 00 0000 0000 00 none none\r\n"+
							"wfd_audio_codecs: LPCM 00000003 00, AAC 0000000f 00\r\n"+
							"wfd_client_rtp_ports: RTP/AVP/UDP;unicast %d 0 mode=play\r\n", rtpPort)
					resp := fmt.Sprintf("RTSP/1.0 200 OK\r\nCSeq: %s\r\nContent-Type: text/parameters\r\nContent-Length: %d\r\n\r\n%s",
						reqCSeq, len(wfdCaps), wfdCaps)
					_, _ = conn.Write([]byte(resp))
				}
			} else if strings.HasPrefix(head, "SET_PARAMETER ") {
				// M4 veya M5 Yanıtı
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
						// M6 Gönder (SETUP)
						m6 := fmt.Sprintf("SETUP %s/streamid=0 RTSP/1.0\r\nCSeq: %d\r\nTransport: RTP/AVP/UDP;unicast;client_port=%d\r\n\r\n",
							presentationURL, cseq, rtpPort)
						cseq++
						_, _ = conn.Write([]byte(m6))
					}
				}
			}
		} else if strings.HasPrefix(head, "RTSP/1.0 200 OK") {
			// Kaynaktan gelen 200 OK yanıtları (M2, M6, M7 yanıtları)
			if sess := extractHeader(head, "Session"); sess != "" && sessionID == "" {
				sessionID = strings.Split(sess, ";")[0]
				// M6 onaylandı, şimdi M7 (PLAY) gönder!
				m7 := fmt.Sprintf("PLAY %s/streamid=0 RTSP/1.0\r\nCSeq: %d\r\nSession: %s\r\n\r\n",
					presentationURL, cseq, sessionID)
				cseq++
				_, _ = conn.Write([]byte(m7))
				fmt.Println("[YAYIN] Miracast akışı başladı! Görüntü tahtaya aktarılıyor...")
			}
		}
	}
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

// ---------------------------------------------------------
// GSTREAMER OYNATICI & YARDIMCI FONKSİYONLAR
// ---------------------------------------------------------

func startGStreamer(fullscreen bool) *exec.Cmd {
	sink := "autovideosink sync=false"
	if fullscreen {
		sink = "videoconvert ! autovideosink sync=false"
	}
	pipeline := fmt.Sprintf(
		"udpsrc port=%d caps=\"application/x-rtp,media=(string)video,clock-rate=(int)90000,encoding-name=(string)MP2T\" ! "+
			"rtpjitterbuffer latency=50 ! rtpmp2tdepay ! tsdemux name=demux "+
			"demux. ! queue ! h264parse ! avdec_h264 ! %s "+
			"demux. ! queue ! aacparse ! avdec_aac ! audioconvert ! autoaudiosink sync=false",
		rtpPort, sink,
	)

	args := strings.Fields(pipeline)
	// caps tırnaklı argümanı koruyarak başlatmak için sh -c kullanıyoruz
	cmd := exec.Command("sh", "-c", "gst-launch-1.0 "+pipeline)
	_ = args
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Printf("[HATA] GStreamer başlatılamadı: %v\n", err)
		return nil
	}
	return cmd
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

func waitForDHCPLease(path string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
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
		// 5-8. hex karakterler kontrol portudur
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