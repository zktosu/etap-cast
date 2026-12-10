### Kurulum ve Kullanım Adımları

1. **Derleyin:**
   ```bash
   go build -o pardus-miracast main.go
   ```

2. **Yetkili (Root) ile Sistemi ve Servisi Kurun (Sadece 1 Kez):**
   ```bash
   sudo ./pardus-miracast --install
   ```
   *Bu komut eksik apt paketlerini yükler, uygulamayı `/usr/local/bin/pardus-miracast` yoluna kurar ve `pardus-miracast.service` servisini otomatik başlatır.*

3. **Normal (Yetkisiz) Kullanıcı İle Kontrol Edin:**
   ```bash
   pardus-miracast --check
   ```

4. **Normal (Yetkisiz) Kullanıcı İle Ekran Yansıtmayı Başlatın:**
   ```bash
   pardus-miracast --start --name "Sinif-10A-Tahta"
   ```
   *(Artık `sudo`, `sudo -E` veya şifre gerekmez. Kullanıcı pencereyi kapatsa veya `Ctrl+C` yapsa bile arka plan servisi bağlantının koptuğunu algılayıp tahtanın Wi-Fi ayarlarını otomatik olarak `NetworkManager` yönetimine geri verir.)*
