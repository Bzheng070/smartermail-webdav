# SmarterMail WebDAV Bridge (`smartermail-webdav`)

將 CraneMail / SmarterMail 的 File Storage（網頁雲端空間）封裝成標準 **WebDAV** 服務，內建 **網頁管理後台（`/_admin`）** 可直接在瀏覽器填寫帳密與測試連線，底層走 SmarterMail HTTPS REST API 與 **2 MiB 分塊串流上傳（Resumable.js 協議）**，專為搭配 **CloudDrive2**、`rclone` 等工具處理數 GB 大檔設計。

---

## 核心特色

- **內建網頁設定介面（`/_admin`）**：免手動編輯 `.env`，直接在瀏覽器填 SmarterMail 帳密、WebDAV 帳密、一鍵測試連線並查看空間使用率，儲存後立刻熱重載免重啟容器。
- **2 MiB 即時串流分塊上傳**：收到 WebDAV `PUT`（含 `Content-Length`）時邊收邊切 2 MiB 送往 SmarterMail `/api/upload`，傳數 GB 大檔僅佔約 4 MB 記憶體、**0 硬碟暫存**。
- **CloudDrive2 / FUSE 完整相容**：
  - 自動處理 `0-byte` 佔位檔（避免 SmarterMail `minFileSize: 1` 拒收）。
  - 透過 `/api/v1/filestorage/disk-usage-summary` 回報 WebDAV `quota-used-bytes` / `quota-available-bytes`，讓 CloudDrive2 正確顯示剩餘空間。
  - 下載（`GET`）透傳 `Range` header，支援大檔斷點續傳與影片拖曳播放。
- **自動 Token 管理**：自動登入與 `/api/v1/auth/refresh-token` 續簽，遇到 `401` 自動重試。
- **輕量跨架構**：純 Go 標準函式庫編譯，支援 `amd64` 與 `arm64`/`armv7`（Armbian、樹莓派、一般 VPS 皆可直接編譯），Docker 映像檔約 25 MB。

---

## 完整操作步驟（適用 Armbian / Linux 小主機 / VPS）

### 步驟一：下載專案並啟動容器

#### 方式 A：使用 Docker Compose（推薦）

如果系統尚未安裝 Docker Compose（例如部分 Armbian 系統），先執行安裝：

```bash
apt-get update && (apt-get install -y docker-compose-plugin || apt-get install -y docker-compose-v2 || apt-get install -y docker-compose)
```

接著下載專案並建置啟動（預設使用 **`18080`** port）：

```bash
git clone https://github.com/Bzheng070/smartermail-webdav.git
cd smartermail-webdav
docker compose up -d --build || docker-compose up -d --build
```

> 若之後要從 GitHub 拉取最新版更新：
> ```bash
> cd ~/smartermail-webdav
> git pull
> docker compose up -d --build || docker-compose up -d --build
> ```

#### 方式 B：不裝 Compose，直接用純 Docker 指令

```bash
git clone https://github.com/Bzheng070/smartermail-webdav.git
cd smartermail-webdav
docker build -t smartermail-webdav .
docker rm -f smartermail-webdav 2>/dev/null || true
docker run -d --name smartermail-webdav --restart unless-stopped \
  -p 18080:8080 \
  -v smartermail-webdav-data:/data \
  smartermail-webdav
```

#### 確認容器已正常啟動

```bash
docker ps | grep smartermail-webdav
```

看到狀態為 `Up` 且對應 `0.0.0.0:18080->8080/tcp` 即代表啟動完成。

---

### 步驟二：打開網頁後台填入帳密

1. 確認主機的 **區網 IP** 或 **Tailscale IP**（也就是你平常打開 CloudDrive2 網頁時用的那個 IP，或在主機終端機執行 `hostname -I` 查看）。
2. 在電腦或手機瀏覽器打開：
   ```
   http://<你的主機IP>:18080/_admin
   ```
3. 填入以下欄位：
   - **SmarterMail 網址**：預設 `https://us2.workspace.org`（CraneMail）
   - **SmarterMail 帳號 / 密碼**：你的 SmarterMail 登入 Email 與密碼
   - **WebDAV 使用者名稱 / 密碼**：自訂一組強密碼（同時用於保護 WebDAV 與 `/_admin` 管理後台）
4. 先點 **「測試 SmarterMail 連線」**，確認顯示連線成功與空間資訊。
5. 再點 **「儲存並立即套用」**，設定會持久保存在 Docker volume 的 `/data/config.json`（權限 `0600`），重啟或更新容器都不會遺失。

> **安全建議**：設好 WebDAV 帳密後，`/_admin` 會立刻加上 Basic Auth 密碼保護；如果之後只有同台主機上的 CloudDrive2 要存取，也可以把 `docker-compose.yml` 的 `"18080:8080"` 改成 `"127.0.0.1:18080:8080"` 再重跑 `docker compose up -d`。

---

### 步驟三：在 CloudDrive2 掛載 WebDAV

打開 CloudDrive2 管理頁面 → **新增雲端儲存** → 選擇 **WebDAV**：

- **伺服器網址**：
  - 填 `http://<你的主機IP>:18080/`（或若 CloudDrive2 使用 `host` 網路，也可直接填 `http://127.0.0.1:18080/`）
- **使用者名稱 / 密碼**：填步驟二在 `/_admin` 設好的 **WebDAV 使用者名稱與密碼**。

掛載完成後，就能像一般硬碟一樣在 CloudDrive2 裡瀏覽、上傳與下載 SmarterMail 的檔案。

---

## 注意事項與常見問題

### 1. Cloudflare Tunnel（CF Tunnel）使用提醒
- **CloudDrive2 填寫的 WebDAV 位址請務必填內網 / Tailscale IP（不要填 CF Tunnel 域名）**。
- Cloudflare 免費／Pro 方案對單一 HTTP 上傳有 **100 MB 上限**（超過會回 `413`）；走內網／Tailscale 直連則完全不受此限制，可正常傳數 GB 大檔。
- 若想透過 CF Tunnel 映射域名來開 `/_admin` 管理網頁（有免費 HTTPS），是完全沒問題的（記得設好 WebDAV 強密碼或搭配 Cloudflare Access）。

### 2. 更換 Port
編輯 `docker-compose.yml`，把 `"18080:8080"` 左邊的 `18080` 改成你想要的 port（例如 `"19090:8080"`），再執行：
```bash
docker compose up -d
```

### 3. 查看日誌與除錯
```bash
docker logs -f --tail 100 smartermail-webdav
```
若遇到特定檔案無法上傳或操作異常，可在 `/_admin` 的「進階選項」勾選 **「開啟 Debug 日誌」** 並儲存，即可在日誌中看到詳細的 WebDAV 請求與 SmarterMail 回應錯誤。

### 4. SmarterMail 伺服器端限制
- 若上傳特定副檔名（如 `.exe`、`.bat` 或無副檔名檔案）被伺服器拒絕（HTTP `400/403/415`），屬於主機商 SmarterMail 後台的副檔名黑名單或單檔上限限制，可將檔案打包成 `.zip` / `.7z` / `.tar` 後再上傳。

---

## 選配：環境變數部署
若偏好用環境變數而非網頁後台設定，可複製 `.env.example` 為 `.env` 填入參數，並在 `docker-compose.yml` 取消 `env_file` 註解即可（一旦透過網頁後台按「儲存」，將以 `/data/config.json` 為準）。
