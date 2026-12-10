# Untitled prompt

---

## You

pardus etap üzerinde bir uygulama ihtiyacım var. bu uygulama miracast (direct wifi) özelliğini kullanarak tahtaya android lerin internet paylaşımı olmadan ekran yansıtmasını sağlamalı. bunun için bir golang ile uygulama yazar mısın? cli olacak, ayrıca gerekli paketlerin sisteme yüklenmesi, sistemin gereksinimleri kaşılayıp karşılamadıklarını da kontrol edecek flag lar olmalı. ben bu uygulama ile sistemin uygunluk kontrolünü yapacağım, bir başka flag ile gerekli eksik paketleri yükleyeceğm, bir başka flag ile ekran yansıtmanın aktif olmasını android in tahtayı yansıtılabilir ekran olarak görmesini sağlayabilmeliyim.

---

## AI Studio

Pardus ETAP (Debian tabanlı) akıllı tahtalarda, internet paylaşımı (hotspot) açmadan doğrudan **Wi-Fi Direct (Wi-Fi P2P) / Miracast (WFD Sink)** üzerinden Android ekran yansıtma alabilmek için Go (Golang) ile yazılmış, harici Go paketi bağımlılığı olmayan tek dosyalık bir CLI uygulaması hazırladım.

### Uygulamanın Mimari Mantığı
Linux/Pardus tarafında bir cihazın Android tarafından **"Kablosuz Ekran / Cast / Smart View"** alıcısı olarak görünebilmesi için şu adımlar gerekir:
1. **Wi-Fi P2P + WFD IE:** `wpa_supplicant` üzerinden arayüzün P2P modunda dinlemeye (`P2P_LISTEN`) geçmesi ve kendini *Primary Sink* (`WFD_SUBELEM_SET`) olarak yayınlaması.
2. **Ağ İzolasyonu:** Pardus ETAP'ta Wi-Fi normalde `NetworkManager` tarafından yönetilir. Yansıtma başlatıldığında ilgili arayüz geçici olarak `nmcli` ile unmanaged moda alınır, program kapatıldığında (`Ctrl+C`) eski haline döndürülür.
3. **IP Dağıtımı:** P2P grubu kurulduğunda `dnsmasq` ile Android cihaza yerel IP verilir.
4. **RTSP (M1-M7) & GStreamer:** Android ile Miracast RTSP el sıkışması yapılır ve gelen RTP/MPEG-TS (H.264 + AAC) akışı `gst-launch-1.0` ile tam ekran oynatılır.

---

### Derleme ve Kullanım

1. **Projeyi derleyin:**
   ```bash
   go build -o pardus-miracast main.go
   ```

2. **Sistemin ve Wi-Fi kartının uyumluluğunu kontrol edin (`--check`):**
   ```bash
   ./pardus-miracast --check
   ```
   > **Kritik Kontrol:** Çıktıda `[OK] Wi-Fi kartı donanımsal Wi-Fi Direct (P2P-client & P2P-GO) destekliyor.` satırını görmelisiniz. Tahtadaki USB/Dahili Wi-Fi adaptörünün sürücüsü P2P desteklemiyorsa Miracast çalışmaz.

3. **Eksik paketleri yükleyin (`--install`):**
   ```bash
   sudo ./pardus-miracast --install
   ```

4. **Tahtayı yansıtılabilir ekran olarak başlatın (`--start`):**
   Pardus ETAP masaüstü oturumundayken GStreamer'ın X11/Wayland ekranına pencere açabilmesi için **`sudo -E`** (ortam değişkenlerini koruyarak) çalıştırın:
   ```bash
   sudo -E ./pardus-miracast --start --name "Sinif-10A-Tahta"
   ```
   * İsteğe bağlı olarak belirli bir Wi-Fi arayüzü belirtmek için: `--iface wlan0` ekleyebilirsiniz.

### Pardus ETAP İçin Önemli Notlar
* **X11 Yetkisi:** Eğer `sudo -E` ile görüntü penceresi açılırken `Authorization required` veya `cannot open display` hatası alırsanız, tahta kullanıcısı ile bir kez `xhost +SI:localuser:root` komutunu çalıştırmanız yeterlidir.
* **İnternet ve Kablolu Ağ:** Tahta internete **Ethernet (kablo)** ile bağlıysa, yansıtma sırasında Wi-Fi arayüzünün `NetworkManager` yönetiminden çıkması tahtanın internetini kesmez. Kapatırken `Ctrl+C` yaptığınızda Wi-Fi arayüzü otomatik olarak eski haline döner.
* **Donanım Desteği:** Bazı akıllı tahtalarda Wi-Fi kartı bulunmaz veya Realtek tabanlı sürücüler `P2P-GO` modunu desteklemez. `--check` aşaması bunu önceden tespit etmeniz içindir. Intel (iwlwifi) veya Atheros (ath9k/ath10k) çipsetli adaptörler Miracast P2P konusunda en sorunsuz çalışanlardır.
