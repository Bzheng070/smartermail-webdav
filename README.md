# SmarterMail WebDAV & S3 Bridge (`smartermail-webdav`)

將 CraneMail / SmarterMail 的 File Storage（網頁雲端空間）同時封裝成標準 **WebDAV** 與 **S3 相容介面**，內建 **網頁管理後台（`/_admin`）**，底層走 SmarterMail HTTPS REST API 與 **多線程 2 MiB 分塊上傳（Resumable.js 協議）＋ 上傳後遠端大小核對**，專為搭配 **CloudDrive2**、`rclone`、Restic 等工具處理數 GB 大檔設計。

> **版本保留**：純 WebDAV 舊版已以 Git Tag [`v1.0.0`](https://github.com/Bzheng070/smartermail-webdav/tree/v1.0.0) 永久保留在 GitHub，隨時可用 `git checkout v1.0.0` 切回。

---

## 核心特色

- **WebDAV + S3 雙介面（同容器運行）**：
  - **WebDAV（預設 `18080` port）**：給 CloudDrive2、檔案總管、App 直接掛載，支援 Quota 剩餘空間回報、`0-byte` 佔位檔相容，以及 **`X-Expected-Entity-Length` 0 硬碟串流**（完整相容 CloudDrive2 `.cdcrypto` 加密大檔上傳，不佔小主機系統碟空間）。
  - **S3 相容介面（預設 `19000` port）**：支援 AWS SigV4（含 `aws-chunked` 串流解碼）、`ListObjectsV2`、`GetObject (+Range)`、`PutObject`、`CopyObject`、`DeleteObjects` 與 **Multipart Upload**（單塊 < 100 MB，**可透過 Cloudflare Tunnel 傳數 GB 大檔！**）。
- **單檔多線程分塊加速**：預設同時以 **3 線程** 併發上傳 2 MiB 分塊（可在 `/_admin` 調 1–16），記憶體嚴格封頂在 `線程數 × 2 MiB`，且最後一塊等前面全數成功才送出，避免伺服器合併競態。
- **上傳後自動核對遠端檔案大小**：預設開啟，最後一塊送完後主動向 SmarterMail 查詢確認檔案確實存在且遠端 `size` 與上傳總位元組數 100% 吻合，才會回傳成功。
- **內建網頁管理後台（`/_admin`）**：免手動編輯 `.env`，支援測試 SmarterMail 連線、一鍵產生 S3 金鑰、設定持久化在 `/data/config.json` 並即時熱重載。

---

## 完整操作步驟（Armbian / Linux 小主機 / VPS）

### 步驟一：安裝 Docker Compose（還沒裝才需要）

```bash
apt-get update && (apt-get install -y docker-compose-plugin || apt-get install -y docker-compose-v2 || apt-get install -y docker-compose)
```

### 步驟二：下載或更新並啟動容器

- **第一次下載**：
  ```bash
  git clone https://github.com/Bzheng070/smartermail-webdav.git
  cd smartermail-webdav
  docker compose up -d --build || docker-compose up -d --build
  docker builder prune -af && docker image prune -f
  ```
- **已有舊版要更新**（已儲存在網頁後台的帳密位於 Docker volume，**更新不會遺失**；前後清快取可避免小容量 eMMC 爆碟）：
  ```bash
  cd ~/smartermail-webdav
  docker builder prune -af
  git checkout -- docker-compose.yml
  git pull
  docker compose up -d --build || docker-compose up -d --build
  docker builder prune -af && docker image prune -f
  ```

確認兩個 port 都已啟動（`18080` WebDAV / `/_admin` 與 `19000` S3）以及剩餘磁碟空間：
```bash
docker ps | grep smartermail-webdav && df -h /
```

---

### 步驟三：打開網頁後台填入帳密

在電腦或手機瀏覽器打開（IP 換成你平常開 CloudDrive2 的主機區網或 Tailscale IP）：
```
http://<你的主機IP>:18080/_admin
```

1. **SmarterMail 帳號設定**：填網址（預設 `https://us2.workspace.org`）、Email 與密碼。
2. **WebDAV 存取帳密**：自訂一組強密碼（同時保護 WebDAV 與 `/_admin`）。
3. **S3 相容介面設定**：點 **「一鍵產生隨機金鑰」**（記得複製保存 Access Key 與 Secret Key），Bucket 預設 `smartermail`。
4. **上傳加速與完整性校驗**：預設 `3` 線程併發 + 開啟遠端檔案大小核對（跨國上傳若想更快可試 `4`～`6`）。
5. 先點 **「測試 SmarterMail 連線」**，確認成功後點 **「儲存並立即套用」**。

---

### 步驟四：掛載使用

#### A. CloudDrive2（WebDAV，推薦給小容量主機）
- **伺服器網址**：`http://<你的主機IP>:18080/`（或同機 `host` 模式 `http://127.0.0.1:18080/`；**不要填 Cloudflare Tunnel 域名**，否則超過 100 MB 會被 Cloudflare 擋）
- **帳號 / 密碼**：步驟三設的 WebDAV 帳密。
- 搭配 `v2.0.1+` 支援 `X-Expected-Entity-Length`，連 `.cdcrypto` 加密大檔也能 **0 硬碟暫存** 串流直傳。

#### B. `rclone` / 備份軟體 / 任何 S3 客戶端（S3）
- **Endpoint**：`http://<你的主機IP>:19000`（若掛 Cloudflare Tunnel 可填 `https://s3.你的網域.com`，走 Multipart 上傳每塊 < 100 MB 不受 CF 100 MB 單檔限制！）
- **Bucket**：`smartermail`
- **Region**：`us-east-1`
- **Access Key / Secret Key**：步驟三產生的 S3 金鑰
- **Path-Style**：開啟（`force_path_style = true`）

`rclone.conf` 範例：
```ini
[smartermail-s3]
type = s3
provider = Other
access_key_id = 你的AccessKey
secret_access_key = 你的SecretKey
endpoint = http://<你的主機IP>:19000
region = us-east-1
force_path_style = true
chunk_size = 16M
```

---

## 注意事項與維護指令
- **WebDAV vs S3 硬碟空間需求**：
  - **WebDAV（`18080`）**：帶 `Content-Length` 或 `X-Expected-Entity-Length` 時為 **0 硬碟暫存**，最適合系統碟空間有限的 Armbian 小主機。
  - **S3 Multipart（`19000`）**：單次 `PutObject` 走 0 硬碟串流；Multipart 上傳大檔時各 Part 會先暫存於 `/tmp/smwebdav/s3parts`，合併送往 SmarterMail 成功後立刻刪除。若小主機系統槽空間較小，請在 `docker-compose.yml` 掛載外接硬碟目錄到 `/tmp/smwebdav`。
- **查看效能與記憶體用量**（待機約 10–20 MB RAM，傳檔時約每檔 20–30 MB）：
  ```bash
  docker stats --no-stream smartermail-webdav
  ```
- **查看日誌與除錯**：
  ```bash
  docker logs -f --tail 100 smartermail-webdav
  ```
  （可在 `/_admin` 進階選項勾選「開啟 Debug 日誌」）
- **回退到純 WebDAV 舊版（`v1.0.0`）**：
  ```bash
  cd ~/smartermail-webdav
  git fetch --tags
  git checkout v1.0.0
  docker compose up -d --build || docker-compose up -d --build
  ```

---

## 版本紀錄
- **`v2.0.2`**：修正分塊上傳的 multipart 檔名為與瀏覽器一致的 `blob`（完整相容超長中文 / `.cdcrypto` 加密檔名）、直接解析 `/api/upload` 最後一塊回應進行即時大小核對、強化目錄刷新回退邏輯。
- **`v2.0.1`**：支援讀取 `X-Expected-Entity-Length` 等標頭，讓 CloudDrive2 加密串流上傳走 **0 硬碟暫存**；空間不足時明確回報 `507`。
- **`v2.0.0`**：新增 S3 相容介面（Port `19000`，含 AWS SigV4 與 Multipart Upload）、單檔多線程 2 MiB 分塊加速、上傳後遠端檔案大小核對，以及 `/_admin` 網頁管理後台升級。
- **`v1.0.0`**：初始純 WebDAV 版本（含 `/_admin` 網頁管理後台、2 MiB 分塊串流、0-byte 佔位檔相容與 WebDAV Quota 回報）。
