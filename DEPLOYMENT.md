# KinelumRelay 部署文档

本文档描述如何将 KinelumRelay 以「单二进制 + systemd + 反向代理」的形式部署到一台自有 Linux 服务器上。

- 运行形态：单个静态二进制，无数据库、无外部依赖
- 前端门户页通过 `go:embed` 打包在二进制内，服务器上不需要 `web/` 目录
- 持久化数据仅有本地缓存目录（可随时删除重建）和一份环境变量配置文件

---

## 1. 部署前准备

| 项目 | 要求 |
| --- | --- |
| 服务器 | 任意 Linux 发行版（systemd），x86_64 或 arm64，建议 1 vCPU / 1 GB 内存起 |
| 域名 | 一个指向服务器公网 IP 的 A/AAAA 记录（如 `relay.example.com`），用于 HTTPS |
| 端口 | 对外仅开放 `80` / `443`；`8787` 只监听 `127.0.0.1` |
| 上游连通性 | 服务器需能访问 `api.themoviedb.org`、`image.tmdb.org` 与 `datasets.imdbws.com`（443 出站；不访问 IMDb 时可设 `IMDB_RATINGS_ENABLED=false` 或使用本地文件） |
| 构建环境 | 本地安装 Go 1.27+ 与 `make` |
| 凭据 | TMDB API v3 的 Read Access Token（TMDB 账号 Settings → API 页面获取） |

确认服务器 CPU 架构：

```bash
uname -m
# x86_64  -> GOARCH=amd64
# aarch64 -> GOARCH=arm64
```

---

## 2. 本地构建

在项目根目录执行交叉编译：

```bash
# x86_64 服务器
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 make build

# ARM64 服务器
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 make build
```

产物为 `bin/kinelum-relay`（约 7 MB）。`CGO_ENABLED=0` 保证生成静态二进制，不依赖服务器 glibc 版本。

同时生成签名密钥：

```bash
openssl rand -base64 48   # 用作 SIGNING_SECRET_CURRENT
openssl rand -base64 48   # 用作 IMG_TOKEN_SECRET（预留字段，可留空）
```

> `SIGNING_SECRET_CURRENT` 是 App 与 Relay 共享的 HMAC 密钥，字符串本身的 UTF-8 字节即密钥，必须与客户端内置密钥完全一致。上线后不要随意更改；需要更换时按第 10 节做双密钥轮换。

---

## 3. 上传文件

需要上传到服务器的只有 3 个文件：

| 本地文件 | 服务器位置 | 说明 |
| --- | --- | --- |
| `bin/kinelum-relay` | `/opt/kinelum-relay/kinelum-relay` | 二进制（含内嵌门户页） |
| `.env.example` | `/etc/kinelum-relay/env` | 配置模板，上传后编辑 |
| `deploy/kinelum-relay.service` | `/etc/systemd/system/kinelum-relay.service` | systemd unit |

```bash
scp bin/kinelum-relay            user@server:/tmp/kinelum-relay
scp .env.example                    user@server:/tmp/oly-relay.env
scp deploy/kinelum-relay.service user@server:/tmp/kinelum-relay.service
```

---

## 4. 服务器初始化

以下命令在服务器上以具有 `sudo` 权限的用户执行。

### 4.1 创建运行用户与目录

```bash
sudo useradd --system --home /opt/kinelum-relay --shell /usr/sbin/nologin kinelum
sudo mkdir -p /opt/kinelum-relay /etc/kinelum-relay /var/lib/kinelum-relay
sudo install -m 755 /tmp/kinelum-relay /opt/kinelum-relay/kinelum-relay
sudo install -m 600 /tmp/oly-relay.env /etc/kinelum-relay/env
sudo chown -R kinelum:kinelum /var/lib/kinelum-relay /etc/kinelum-relay
```

目录用途：

- `/opt/kinelum-relay`：二进制所在目录（只读）
- `/etc/kinelum-relay/env`：配置与密钥（权限 `600`）
- `/var/lib/kinelum-relay`：缓存数据根目录（`DATA_DIR`）
  - `cache/json/`：JSON 磁盘缓存
  - `cache/images/`：图片磁盘缓存
  - `imdb/`：IMDb 评分数据集缓存（`title.ratings.tsv.gz`，可删除重建）

### 4.2 编辑配置

```bash
sudo vim /etc/kinelum-relay/env
```

生产环境至少需要修改以下项（其余保持默认即可，完整说明见第 5 节）：

```dotenv
LISTEN_ADDR=127.0.0.1:8787
DATA_DIR=/var/lib/kinelum-relay
ENVIRONMENT=production
TRUST_PROXY=true

TMDB_READ_ACCESS_TOKEN="<你的 TMDB Read Access Token>"
SIGNING_SECRET_CURRENT="<openssl rand -base64 48 的输出>"
SIGNING_KEY_ID_CURRENT=v1
```

要点：

- `LISTEN_ADDR=127.0.0.1:8787`：只监听本机回环，由反向代理对外提供 HTTPS
- `DATA_DIR=/var/lib/kinelum-relay`：必须与 systemd unit 中的 `ReadWritePaths` 一致
- `TRUST_PROXY=true`：部署在 Nginx/Caddy 之后时开启，限流才能按真实客户端 IP 统计
- 若服务器直连公网、不挂反向代理，可改为 `LISTEN_ADDR=:8787` 并保持 `TRUST_PROXY=false`（注意此时没有 HTTPS，不建议用于生产）

### 4.3 安装 systemd 服务

```bash
sudo install -m 644 /tmp/kinelum-relay.service /etc/systemd/system/kinelum-relay.service
sudo systemctl daemon-reload
sudo systemctl enable --now kinelum-relay
sudo systemctl status kinelum-relay --no-pager
```

查看启动日志：

```bash
sudo journalctl -u kinelum-relay -n 50 --no-pager
```

正常启动后日志中应出现类似：

```json
{"level":"INFO","msg":"server starting","addr":"127.0.0.1:8787","environment":"production","data_dir":"/var/lib/kinelum-relay","disk_cache_enabled":true,"key_id_current":"v1","key_id_previous":""}
```

日志为 JSON 行，输出到 stdout 并由 journald 收集；不会打印任何密钥或 `Authorization` 头。

---

## 5. 配置项参考

配置文件为 `/etc/kinelum-relay/env`（`KEY=VALUE` 格式，支持 `#` 注释与引号）。所有项均可被真实环境变量覆盖。

### 5.1 基础

| 变量 | 默认值 | 生产建议 | 说明 |
| --- | --- | --- | --- |
| `LISTEN_ADDR` | `:8787` | `127.0.0.1:8787` | 监听地址 |
| `DATA_DIR` | `./data` | `/var/lib/kinelum-relay` | 缓存数据根目录，需在 systemd `ReadWritePaths` 内 |
| `ENVIRONMENT` | `production` | `production` | 环境标识，仅写入启动日志 |

### 5.2 密钥与签名

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `TMDB_READ_ACCESS_TOKEN` | 必填 | TMDB API v3 Read Access Token |
| `SIGNING_SECRET_CURRENT` | 必填 | 当前签名密钥（UTF-8 字节即 HMAC-SHA256 密钥） |
| `SIGNING_KEY_ID_CURRENT` | `v1` | 当前密钥版本号，对应客户端 `X-Kinelum-Key-Id` |
| `SIGNING_SECRET_PREVIOUS` | 空 | 上一版本签名密钥（仅轮换期填写） |
| `SIGNING_KEY_ID_PREVIOUS` | 空（填写 secret 时默认 `v0`） | 上一版本密钥版本号，不能与 current 相同 |
| `IMG_TOKEN_SECRET` | 空 | 预留字段，当前版本图片复用请求签名，不使用票据 |
| `MAX_TIMESTAMP_SKEW_SECONDS` | `60` | 请求时间窗（±秒），超窗返回 `ERR_TIMESTAMP_EXPIRED` |

### 5.3 限流与请求限制

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `RATE_LIMIT_API` | `120` | 每窗口 JSON API 请求上限（按 IP 与 `X-Kinelum-Client-Id` 双维度分别计数） |
| `RATE_LIMIT_IMG` | `300` | 每窗口图片请求上限 |
| `RATE_LIMIT_WINDOW_SECONDS` | `60` | 限流窗口长度（秒） |
| `MAX_URL_LENGTH` | `2048` | 超过则返回 `414 ERR_URL_TOO_LONG` |
| `TRUST_PROXY` | `false` | `true` 时信任 `CF-Connecting-IP` / `X-Forwarded-For` 作为客户端 IP |

### 5.4 缓存

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `KV_CACHE_ENABLED` | `true` | 是否启用 JSON 磁盘缓存（重启恢复）；`false` 时仅用内存 |
| `CACHE_MAX_BYTES` | `268435456`（256 MiB） | JSON 内存 LRU 上限 |
| `DISK_JSON_CACHE_MAX_BYTES` | `536870912`（512 MiB） | JSON 磁盘缓存上限（按字节 LRU 淘汰） |
| `IMAGE_CACHE_MAX_BYTES` | `2147483648`（2 GiB） | 图片磁盘缓存上限（按字节 LRU 淘汰） |

### 5.5 上游

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `TMDB_API_BASE` | `https://api.themoviedb.org/3` | TMDB API 基址 |
| `TMDB_IMAGE_BASE` | `https://image.tmdb.org/t/p` | TMDB 图片基址 |
| `UPSTREAM_TIMEOUT_SECONDS` | `10` | 单次上游请求超时（秒） |

### 5.6 IMDb 评分

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `IMDB_RATINGS_ENABLED` | `true` | 是否启用 IMDb 评分数据集加载与 `/v1/imdb/*` 路由 |
| `IMDB_RATINGS_URL` | `https://datasets.imdbws.com/title.ratings.tsv.gz` | 数据集下载地址 |
| `IMDB_RATINGS_FILE` | 空 | 设置后从本地文件加载（不联网），按刷新周期检查 mtime；需 `kinelum` 用户可读，建议放在 `/var/lib/kinelum-relay/` 或 `/opt/kinelum-relay/` 下 |
| `IMDB_RATINGS_REFRESH_HOURS` | `24` | 数据集刷新间隔（小时，正整数） |

- 默认启用：启动后在后台下载并解析数据集（首次下载约 8.8 MB），写入 `DATA_DIR/imdb/title.ratings.tsv.gz`；解析后索引驻留内存（约 40 MB，刷新期间新旧索引短暂共存约 80 MB），不占用 JSON / 图片缓存配额。
- 数据集未就绪或功能关闭时，`/v1/imdb/*` 返回 `503 ERR_IMDB_UNAVAILABLE`（带 `Retry-After: 60`），其余接口不受影响；服务启动不因下载失败而中止，失败后 10 分钟重试。
- 本地文件模式不发起网络下载；替换文件后在下个刷新周期（或重启）生效。
- 数据来源：IMDb 官方数据集（`https://www.imdb.com/interfaces/`），仅限非商业使用。

### 5.7 danmu_api 中继

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `DANMU_API_UPSTREAMS` | 空 | 逗号分隔的上游列表，按顺序主备切换；每项为 `baseURL` 或 `baseURL\|token`；留空则关闭 `/v1/danmu/*`（返回 `503 ERR_DANMU_UNAVAILABLE`） |
| `DANMU_API_TOKEN` | 空 | 上游条目未携带 token 时的默认 `danmu_api` token |
| `DANMU_API_TIMEOUT_SECONDS` | `30` | 单次 `danmu_api` 上游请求超时（秒，正整数） |

- `baseURL` 仅允许 `http://` 或 `https://`，尾部 `/` 自动去除；`token` 仅允许 `[A-Za-z0-9._-]`，在服务端以 `/{token}/api/v2/...` 路径前缀注入，客户端无需携带；日志不会打印 token。
- 示例：`DANMU_API_UPSTREAMS=https://danmu-api-one-dusky.vercel.app|你的token,https://danmu-b.example.com|tokenB`。
- 失败上游（网络错误、超时、401/403、5xx）进入 30 秒冷却，期间自动切换下一个上游；全部上游失败返回 `502`/`504 ERR_UPSTREAM_UNAVAILABLE`。
- GET 响应经 JSON 缓存（搜索 15 分钟、详情 12 小时、弹幕 6 小时）；POST（`match`、`segmentcomment`、`fongmi/danmaku`）不缓存，请求体上限 1 MiB。
- 配置非法（URL 协议错误、缺少 token、超时非正整数）时服务启动失败并输出明确错误。

---

## 6. 反向代理与 HTTPS

### 6.1 Caddy（推荐，自动 HTTPS）

安装 Caddy 后编辑 `/etc/caddy/Caddyfile`：

```caddyfile
relay.example.com {
    reverse_proxy 127.0.0.1:8787
}
```

```bash
sudo systemctl reload caddy
```

Caddy 会自动申请并续期 Let's Encrypt 证书，并自动添加 `X-Forwarded-For`。此时确认 `/etc/kinelum-relay/env` 中 `TRUST_PROXY=true`，然后重启服务：

```bash
sudo systemctl restart kinelum-relay
```

### 6.2 Nginx

```nginx
server {
    listen 80;
    server_name relay.example.com;
    return 301 https://$host$request_uri;
}

server {
    listen 443 ssl http2;
    server_name relay.example.com;

    ssl_certificate     /etc/letsencrypt/live/relay.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/relay.example.com/privkey.pem;

    client_max_body_size 1m;

    location / {
        proxy_pass http://127.0.0.1:8787;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout 120s;
        proxy_send_timeout 120s;
    }
}
```

证书可用 certbot 申请：

```bash
sudo certbot --nginx -d relay.example.com
sudo nginx -t && sudo systemctl reload nginx
```

同样需要 `TRUST_PROXY=true` 并重启 `kinelum-relay`。

> 若在 Cloudflare 代理之后使用，Cloudflare 会附带 `CF-Connecting-IP`，本服务在 `TRUST_PROXY=true` 时优先采用该头。

### 6.3 防火墙

```bash
# 以 ufw 为例
sudo ufw allow 22/tcp
sudo ufw allow 80,443/tcp
sudo ufw enable
```

不要对外放行 `8787`。若使用云厂商安全组，同样只放行 22/80/443。

---

## 7. 部署验证

### 7.1 基础检查

```bash
# 服务器本机
curl -s http://127.0.0.1:8787/health
# 期望：{"status":"ok","ts":1798118268,"imdb":{"ready":true,"titles":1600000,"updatedAt":1798110000},"danmu":{"enabled":true,"upstreams":1}}
# 首次启动下载/解析完成前 imdb.ready 为 false，属正常现象
# 未配置 DANMU_API_UPSTREAMS 时 danmu.enabled 为 false、upstreams 为 0，属正常现象

# 外部
curl -s https://relay.example.com/health
curl -sI https://relay.example.com/ | head -8
```

浏览器打开 `https://relay.example.com/`，应看到门户页；右上状态胶囊显示「在线 · xx ms · 时钟偏移 ±x.xx s」。同时检查：

- `/assets/style.css`、`/assets/app.js` 正常加载（均来自二进制内嵌资源）
- 未签名访问 API 返回 `401 ERR_INVALID_SIGNATURE`（属正常行为）
- `POST https://relay.example.com/v1/tmdb/configuration` 返回 `405`

### 7.2 带签名的真实请求

在服务器或本地用 `openssl` 手工签名验证完整链路（把 `SECRET` 换成你的 `SIGNING_SECRET_CURRENT`）：

```bash
BASE="https://relay.example.com"
SECRET='替换为 SIGNING_SECRET_CURRENT'
TS=$(date +%s)
NONCE=$(uuidgen | tr 'A-Z' 'a-z')
CLIENT_ID='2c1a9f00-1122-4333-8444-5566778899aa'

# 无 Query 时第三行为空行
CANONICAL=$(printf 'GET\n/v1/tmdb/configuration\n\n%s\n%s\n%s' "$TS" "$NONCE" "$CLIENT_ID")
SIG=$(printf '%s' "$CANONICAL" | openssl dgst -sha256 -hmac "$SECRET" -binary \
  | openssl base64 -A | tr '+/' '-_' | tr -d '=')

curl -s -D - \
  -H "X-Kinelum-Key-Id: v1" \
  -H "X-Kinelum-Timestamp: $TS" \
  -H "X-Kinelum-Nonce: $NONCE" \
  -H "X-Kinelum-Client-Id: $CLIENT_ID" \
  -H "X-Kinelum-Signature: $SIG" \
  "$BASE/v1/tmdb/configuration"
```

期望结果：`HTTP/2 200`，响应头 `X-Kinelum-Cache: MISS`（首次）或 `HIT-MEM` / `HIT-DISK`（再次），响应体为 TMDB configuration JSON。

紧接着用相同命令再发一次：由于 `TS` 与 `NONCE` 每次重新生成，应正常返回；如果手工复用同一个 Nonce，则返回 `401 ERR_NONCE_REPLAYED`，说明防重放生效。

### 7.3 图片接口

```bash
# 需要先用上一节方式对 /v1/img/w342/<文件名> 签名
# 首次 X-Kinelum-Cache: MISS，第二次 HIT-DISK；Cache-Control: public, max-age=2592000, immutable
```

### 7.4 danmu_api 中继验证

先确认 `/health` 中 `danmu.enabled` 为 `true`、`danmu.upstreams` 等于配置的上游数量，且启动日志 `server starting` 包含 `"danmu_api_upstreams": N`（不输出 token）。

再按 7.2 的签名方式请求一条 danmu_api 搜索接口（注意 Query 需按 RFC 3986 编码后同时用于请求与签名）：

```bash
BASE="https://relay.example.com"
SECRET='替换为 SIGNING_SECRET_CURRENT'
KEY_ID='v1'
CLIENT_ID='2c1a9f00-1122-4333-8444-5566778899aa'
TS=$(date +%s)
NONCE=$(uuidgen | tr 'A-Z' 'a-z')
PATH_PART='/v1/danmu/api/v2/search/anime'
QUERY='keyword=%E7%81%AB%E5%BD%B1%E5%BF%8D%E8%80%85'

CANONICAL=$(printf 'GET\n%s\n%s\n%s\n%s\n%s' "$PATH_PART" "$QUERY" "$TS" "$NONCE" "$CLIENT_ID")
SIG=$(printf '%s' "$CANONICAL" | openssl dgst -sha256 -hmac "$SECRET" -binary \
  | openssl base64 -A | tr '+/' '-_' | tr -d '=')

curl -s -D - \
  -H "X-Kinelum-Key-Id: $KEY_ID" \
  -H "X-Kinelum-Timestamp: $TS" \
  -H "X-Kinelum-Nonce: $NONCE" \
  -H "X-Kinelum-Client-Id: $CLIENT_ID" \
  -H "X-Kinelum-Signature: $SIG" \
  "$BASE$PATH_PART?$QUERY"
```

期望结果：`HTTP 200`，响应头 `X-Kinelum-Cache: MISS`（首次）或 `HIT-MEM`（再次），响应体为 `danmu_api` 返回的 JSON（含 `animes` 数组）。若返回 `502`/`504 ERR_UPSTREAM_UNAVAILABLE`，在服务器上直接验证上游与 token：

```bash
curl -s -o /dev/null -w '%{http_code}\n' \
  "https://danmu-api-one-dusky.vercel.app/<TOKEN>/api/v2/search/anime?keyword=test"
# 期望 200；返回 401 说明 token 错误或缺失
```

POST 接口（如 `/v1/danmu/api/v2/match`）签名时 `HTTP_METHOD` 使用 `POST`，请求体不参与签名，响应头 `X-Kinelum-Cache` 固定为 `BYPASS`。

---

## 8. 日常运维

### 8.1 日志

```bash
# 实时日志
sudo journalctl -u kinelum-relay -f

# 最近 200 行
sudo journalctl -u kinelum-relay -n 200 --no-pager

# 按状态码过滤（JSON 行可用 grep）
sudo journalctl -u kinelum-relay --since "1 hour ago" | grep '"status":401'
```

每条请求日志包含：`method`、`path`、`status`、`cache`、`duration_ms`、`request_id`。日志不包含 Query 内容、密钥或上游 Token。

### 8.2 缓存目录

```bash
du -sh /var/lib/kinelum-relay/cache/json /var/lib/kinelum-relay/cache/images /var/lib/kinelum-relay/imdb
```

- 缓存均为可重建数据，超过上限会自动按 LRU 淘汰
- `imdb/title.ratings.tsv.gz` 可删除重建（重启或下次刷新自动重新下载；本地文件模式除外）
- 需要强制清空时先停服务再删除目录内容，避免与正在写入的文件冲突：

```bash
sudo systemctl stop kinelum-relay
sudo rm -rf /var/lib/kinelum-relay/cache/*
sudo systemctl start kinelum-relay
```

### 8.3 重启与停止

```bash
sudo systemctl restart kinelum-relay   # 重启（磁盘缓存保留并自动恢复）
sudo systemctl stop kinelum-relay      # 停止（SIGTERM，优雅关闭，等待在途请求最多 15 秒）
```

### 8.4 备份

只需要备份 `/etc/kinelum-relay/env`（含密钥与配置）。缓存目录无需备份。

---

## 9. 升级与回滚

### 9.1 升级

```bash
# 本地
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 make build
scp bin/kinelum-relay user@server:/tmp/kinelum-relay.new

# 服务器
sudo systemctl stop kinelum-relay
sudo cp /opt/kinelum-relay/kinelum-relay /opt/kinelum-relay/kinelum-relay.prev
sudo install -m 755 /tmp/kinelum-relay.new /opt/kinelum-relay/kinelum-relay
sudo systemctl start kinelum-relay
sudo systemctl status kinelum-relay --no-pager
curl -s http://127.0.0.1:8787/health
```

> 新增 IMDb 评分功能后升级：无数据库/缓存结构迁移，无需新增必填环境变量，替换二进制并重启即可。首次启动会在后台下载 IMDb 数据集，完成前 `/v1/imdb/*` 返回 `503 ERR_IMDB_UNAVAILABLE`；就绪后可观察 `/health` 的 `imdb.ready` 为 `true`，日志出现 `imdb ratings loaded` / `imdb ratings updated`。旧版 `/etc/kinelum-relay/env` 可直接沿用（新配置项见第 5.6 节）。
>
> 新增 danmu_api 中继后升级：同样无数据迁移，旧版 env 可直接沿用（不配置 `DANMU_API_UPSTREAMS` 时 `/v1/danmu/*` 返回 `503 ERR_DANMU_UNAVAILABLE`，其余接口不受影响）。要启用时在 `/etc/kinelum-relay/env` 追加 `DANMU_API_UPSTREAMS`（配置项见第 5.7 节），重启后按第 7.4 节验证。

### 9.2 回滚

```bash
sudo systemctl stop kinelum-relay
sudo cp /opt/kinelum-relay/kinelum-relay.prev /opt/kinelum-relay/kinelum-relay
sudo systemctl start kinelum-relay
```

---

## 10. 签名密钥轮换（主/备双密钥）

当需要更换客户端共享密钥（例如 App 大版本升级）时，利用 `SIGNING_SECRET_PREVIOUS` 实现无缝过渡：

1. 生成新密钥：`openssl rand -base64 48`
2. 编辑 `/etc/kinelum-relay/env`：

   ```dotenv
   SIGNING_KEY_ID_CURRENT=v2
   SIGNING_SECRET_CURRENT="<新密钥>"
   SIGNING_KEY_ID_PREVIOUS=v1
   SIGNING_SECRET_PREVIOUS="<旧密钥>"
   ```

3. 重启：`sudo systemctl restart kinelum-relay`。此时 `v1`（旧 App）与 `v2`（新 App）请求均可用。
4. 等旧版本 App 完成下线后，清空 `SIGNING_KEY_ID_PREVIOUS` 与 `SIGNING_SECRET_PREVIOUS`，再次重启，旧密钥即彻底失效。

注意：`SIGNING_KEY_ID_PREVIOUS` 不能与 `SIGNING_KEY_ID_CURRENT` 相同，否则服务拒绝启动。

---

## 11. 故障排查

| 现象 | 排查方向 |
| --- | --- |
| 服务启动失败，日志提示 `TMDB_READ_ACCESS_TOKEN is required` / `SIGNING_SECRET_CURRENT is required` | `/etc/kinelum-relay/env` 缺少必填项；确认 systemd 中 `EnvironmentFile` 路径正确、文件可读 |
| 日志提示 `permission denied` 且与缓存目录相关 | `/var/lib/kinelum-relay` 属主不是 `kinelum`；或修改了 `DATA_DIR` 但未同步更新 unit 的 `ReadWritePaths` |
| 启动即退出，提示 `address already in use` | 端口被占用：`sudo ss -ltnp | grep 8787` |
| 访问返回 502 | 服务未运行或反向代理端口不一致：`systemctl status kinelum-relay`、`curl http://127.0.0.1:8787/health` |
| 所有 API 返回 `401 ERR_INVALID_SIGNATURE` | 客户端密钥与 `SIGNING_SECRET_CURRENT` 不一致；或 `X-Kinelum-Key-Id` 与 `SIGNING_KEY_ID_CURRENT` 不一致 |
| 偶发 `401 ERR_TIMESTAMP_EXPIRED` | 客户端系统时间偏差超过 ±60 秒；客户端会读取 `serverTime` 自动校准并重试一次。服务器自身时钟也建议启用 NTP：`timedatectl set-ntp true` |
| 大量 `429 ERR_RATE_LIMITED` | 触发 IP/ClientId 限流或上游 TMDB 429。检查是否有异常重放；必要时调高 `RATE_LIMIT_API` / `RATE_LIMIT_IMG`，并确认 `TRUST_PROXY=true` 时反向代理确实传了 `X-Forwarded-For` |
| 大量 `502 / 504 ERR_UPSTREAM_UNAVAILABLE` | 服务器无法访问 `api.themoviedb.org` / `image.tmdb.org`。在服务器上测试：`curl -sI https://api.themoviedb.org/3/configuration`；必要时配置服务器出站网络 |
| `/v1/imdb/*` 返回 `503 ERR_IMDB_UNAVAILABLE` | IMDb 数据集尚未下载/解析完成或功能关闭。检查 `/health` 的 `imdb.ready` 与 `journalctl` 中的 `imdb ratings refresh failed`；确认服务器可访问 `https://datasets.imdbws.com/title.ratings.tsv.gz`（`curl -sI`）；无法出网时设置 `IMDB_RATINGS_ENABLED=false` 或 `IMDB_RATINGS_FILE` 指向本地文件 |
| `/v1/danmu/*` 返回 `503 ERR_DANMU_UNAVAILABLE` | 未配置 `DANMU_API_UPSTREAMS`（或 env 未生效）。检查 `/health` 的 `danmu.enabled` / `danmu.upstreams`，确认 `/etc/kinelum-relay/env` 已保存并重启服务 |
| `/v1/danmu/*` 返回 `502` / `504 ERR_UPSTREAM_UNAVAILABLE` | 中继无法访问任何 `danmu_api` 上游或 token 错误。在服务器上直接请求上游验证：`curl -s -o /dev/null -w '%{http_code}\n' "https://<danmu-host>/<TOKEN>/api/v2/search/anime?keyword=test"`（200 正常，401 表示 token 错）；检查 `journalctl -u kinelum-relay` 中 `danmu upstream failed/bad status` 日志（仅含上游序号、主机、原因/状态，不含 token）；必要时调高 `DANMU_API_TIMEOUT_SECONDS` |
| 启动失败，日志提示 `DANMU_API_UPSTREAMS entry ... must be an http(s) base URL` / `requires a token` / `token ... is invalid` | `DANMU_API_UPSTREAMS` 格式非法：检查 URL 协议、是否缺少 token（且未设置 `DANMU_API_TOKEN`）、token 是否含非法字符（仅允许 `[A-Za-z0-9._-]`） |
| `/v1/danmu/*` 返回 `403 ERR_PATH_NOT_ALLOWED` | 路径不在白名单，或方法不匹配（`match`、`segmentcomment` 仅 POST；搜索/详情/弹幕接口仅 GET） |
| 日志提示 `dataset contains no ratings`、`downloaded dataset contains no ratings` 或 `imdb ratings refresh failed` | 本地文件/下载内容不是有效 TSV（或为空）。删除 `/var/lib/kinelum-relay/imdb/title.ratings.tsv.gz` 后重启重新下载；本地文件模式请检查文件格式与 `kinelum` 用户读权限 |
| 门户页正常但 API 返回 `403 ERR_PATH_NOT_ALLOWED` | 请求了未在白名单内的路径、非法 ID 或非白名单图片尺寸（如 `original`） |
| 磁盘持续增长 | 检查 `du -sh /var/lib/kinelum-relay/cache/*`，按需调低 `IMAGE_CACHE_MAX_BYTES` / `DISK_JSON_CACHE_MAX_BYTES` 后重启 |

查看某次请求的完整上下文时，用响应头 `X-Kinelum-Request-Id` 在日志中搜索即可（若经过 Cloudflare，该值取 `CF-Ray`）。

---

## 12. 安全清单

- [ ] `/etc/kinelum-relay/env` 权限为 `600`，未提交到 Git
- [ ] `LISTEN_ADDR=127.0.0.1:8787`，安全组/防火墙只放行 22/80/443
- [ ] 已启用 HTTPS，App 使用 `https://` 域名
- [ ] `TRUST_PROXY=true` 仅在确实位于可信反向代理之后时开启
- [ ] 定期轮换 `SIGNING_SECRET_CURRENT`（使用双密钥流程）
- [ ] `DANMU_API_TOKEN` 与 `DANMU_API_UPSTREAMS` 内联 token 视为密钥，仅保存在权限 `600` 的 env 文件中，不写入客户端或日志
- [ ] 服务器启用 NTP，避免客户端因时钟偏差频繁触发重试
- [ ] 关注 journald 中 `401` / `429` 的异常突增

---

## 13. 卸载

```bash
sudo systemctl disable --now kinelum-relay
sudo rm -f /etc/systemd/system/kinelum-relay.service
sudo systemctl daemon-reload
sudo rm -rf /opt/kinelum-relay /etc/kinelum-relay /var/lib/kinelum-relay
sudo userdel kinelum
```

如配置了反向代理，同时删除对应的 Caddyfile / Nginx server 配置并重载。
