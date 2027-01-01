# SmarterMail WebDAV Bridge (`smartermail-webdav`)

將 CraneMail / SmarterMail 的 File Storage（網頁雲端空間）封裝成標準 **WebDAV** 介面，內建 **網頁管理後台（`/_admin`）** 可直接在瀏覽器填寫帳密與測試連線，並透過 SmarterMail 網頁底層的 HTTPS REST API 與 **2 MiB 分塊上傳（Resumable.js 協議）** 運作，專為搭配 **CloudDrive2**、`rclone` 上傳數 GB 大檔設計。

## 特色
- **內建網頁設定介面（`/_admin`）**：不用手動寫 `.env`，直接在瀏覽器填 SmarterMail 帳密、WebDAV 帳密、一鍵測試連線並即時顯示剩餘空間，儲存後立刻熱重載免重啟。
- **2 MiB 即時串流分塊上傳**：收到 `PUT`（含 `Content-Length`）時邊收邊切 2 MiB 傳給 SmarterMail `/api/upload`，傳數 GB 大檔也只佔約 4 MB 記憶體、**0 硬碟暫存**。
- **CloudDrive2 / FUSE 完整相容**：
  - 自動處理 `0-byte` 佔位檔（避免 SmarterMail `minFileSize: 1` 拒收）。
  - 透過 `/api/v1/filestorage/disk-usage-summary` 回報 WebDAV `quota-used-bytes` / `quota-available-bytes`，讓 CloudDrive2 正確顯示剩餘空間。
  - 下載（`GET`）透傳 `Range` header，支援大檔斷點下載與影片拖曳播放。
- **自動 Token 管理**：自動登入與 `refresh-token` 續簽，遇到 401 自動重試。
- **零外部相依**：純 Go 標準函式庫靜態編譯，Docker 映像檔約 25 MB。

---

## VPS 快速部署（免填 `.env`，直接開網頁設定）

1. 將整個 `smartermail-webdav` 資料夾放到你的 VPS 上，直接啟動：
   ```bash
   docker compose up -d --build
   ```
2. 開啟網頁管理後台填寫帳密：
   - **最安全方式（推薦，不用對外開 port）**：在本機開 SSH 隧道連進 VPS：
     ```bash
     ssh -L 8080:127.0.0.1:8080 root@你的VPS_IP
     ```
     然後在本機瀏覽器打開 `http://127.0.0.1:8080/_admin`。
   - **或直接對外開 port / 反代**：把 `docker-compose.yml` 的 `127.0.0.1:8080:8080` 改成 `8080:8080`（或前面套 Nginx/Caddy HTTPS），在瀏覽器打開 `http://你的VPS_IP:8080/_admin`。
3. 在網頁裡填入：
   - **SmarterMail 網址**：預設 `https://us2.workspace.org`
   - **SmarterMail 帳號 / 密碼**：你的 CraneMail 帳密
   - **WebDAV 使用者名稱 / 密碼**：自訂一組強密碼（會同時保護 WebDAV 與 `/_admin` 管理後台）
4. 先按 **「測試 SmarterMail 連線」** 確認能看到資料夾與空間，再按 **「儲存並立即套用」**！設定會寫入持久化 volume `/data/config.json`（權限 `0600`），重啟容器也不會遺失。

> 如果你偏好全用環境變數部署，仍然可以照 `.env.example` 建立 `.env` 並在 `docker-compose.yml` 啟用 `env_file`。

---

## 在 CloudDrive2 掛載

打開 CloudDrive2 網頁 → 新增雲端儲存 → 選擇 **WebDAV**：

- **如果 CloudDrive2 使用 `network_mode: host`**：
  - 伺服器網址：`http://127.0.0.1:8080/`
- **如果 CloudDrive2 跑在 Docker bridge network**：
  - 把 `smartermail-webdav` 加入與 CloudDrive2 相同的 Docker network，網址填 `http://smartermail-webdav:8080/`。
- **使用者名稱 / 密碼**：填你在 `/_admin` 網頁設定的 **WebDAV 使用者名稱與密碼**。
