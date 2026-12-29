# danmu_api 多上游中继设计规格

日期：2026-12-29
状态：已确认
范围：KinelumRelay 新增针对 `danmu_api`（[huangxd-/danmu_api](https://github.com/huangxd-/danmu_api)）的 API 中继，支持配置多个服务地址与主备故障切换

## 1. 目标

- 为客户端提供统一的 `danmu_api` 访问入口 `/v1/danmu/*`，服务端可配置多个 `danmu_api` 服务地址，按主备顺序故障切换。
- 隐藏各上游的 `TOKEN`：客户端只使用 KinelumRelay 现有 HMAC 签名协议，`danmu_api` token 由中继在服务端按上游注入路径前缀 `/{TOKEN}`。
- 复用现有 JSON 缓存（内存 + 磁盘）、SWR、singleflight、Stale-If-Error 与诊断响应头体系。
- 零第三方依赖（仅 Go 标准库）。

## 2. 非目标

- 不代理 `danmu_api` 的管理/写接口：`/api/logs`、`/api/cache/animes`、`/api/v2/favorite/*`、`/api/v2/local-danmu/*` 与门户 UI 页面不开放。
- 不改动现有 `/v1/tmdb/*`、`/v1/img/*`、`/v1/imdb/*` 的行为与签名规范串。
- 不做上游健康检查定时任务；故障切换基于真实请求结果与短暂冷却。
- 不引入负载均衡（轮询/加权）；多上游仅按配置顺序主备切换。

## 3. 架构与模块

| 包 | 职责 |
| --- | --- |
| `internal/danmu`（新增） | 上游列表解析后的客户端、主备故障切换、失败冷却、token 路径注入、POST 直通转发 |
| `internal/canonical` | 新增 `ResolveDanmu` 路径白名单、参数白名单与规范化、缓存键、`PolicyFor` 新增弹幕类别 |
| `internal/relay` | 将 `*upstream.Client` 抽象为 `Fetcher` 接口，供 TMDB 与 danmu 共享缓存编排 |
| `internal/httpapi` | 管线接入 `/v1/danmu/*`、POST 请求体处理、响应透传、错误码、`/health` 状态字段 |
| `internal/config` | 新增 `DANMU_API_*` 配置项解析与校验 |
| `cmd/relay` | 创建 `danmu.Client` 与第二个 `relay.Service`，接线到 `httpapi` |

请求管线顺序保持不变：

公开路由 → 方法检查（全局仅 GET；`/v1/danmu/*` 额外允许 POST）→ URL 超长 `414` → 白名单 `403` → 限流 `429` → 鉴权 `401`（含 Nonce）→ 缓存/回源。

- `/v1/danmu/*` 与 `/v1/tmdb/*` 共用 API 限流器与完整鉴权（时间窗 + HMAC-SHA256 + Nonce 防重放）。
- 签名规范串不变：`METHOD\nPATH\nSORTED_QUERY\nTIMESTAMP\nNONCE\nCLIENT_ID`。POST 请求的 `HTTP_METHOD` 为 `POST`，请求体不参与签名（保持 Swift 客户端 `RelayRequestSigner` 兼容）。

## 4. 路由与协议

### 4.1 路径映射

- 前缀 `/v1/danmu/`，剥离 `/v1/danmu` 后的路径**原样透传**到上游：`/{TOKEN}` + 剩余路径 + 规范化 Query。
- 示例：`GET /v1/danmu/api/v2/search/anime?keyword=火影忍者` → 上游 `GET {base}/{token}/api/v2/search/anime?keyword=...`。
- 路径必须命中白名单，未知路径返回 `403 ERR_PATH_NOT_ALLOWED`。
- 路由解析同时校验方法：`ResolveDanmu(path, method)`，GET 路由收到 POST 或 POST 路由收到 GET 视为未命中白名单，返回 `403 ERR_PATH_NOT_ALLOWED`（`fongmi/danmaku` 同时允许 GET 与 POST）。

### 4.2 白名单

GET：

| 中继路径 | 允许 Query 参数 | 说明 |
| --- | --- | --- |
| `/v1/danmu/api/v2/search/anime` | `keyword` | 关键词搜索动漫 |
| `/v1/danmu/api/v2/search/episodes` | `keyword`、`anime` | 搜索剧集 |
| `/v1/danmu/api/v2/bangumi/{animeId}` | 无 | `animeId` 为 `^\d{1,12}$` |
| `/v1/danmu/api/v2/comment/{commentId}` | `format`、`duration`、`segmentflag` | `commentId` 为 `^\d{1,12}$` |
| `/v1/danmu/api/v2/comment` | `url`、`format`、`duration`、`segmentflag` | 通过视频 URL 获取弹幕，`url` 必填 |
| `/v1/danmu/api/v2/fongmi/danmaku` | `name`、`episode`、`format` | FengMi 弹幕接口 GET 形式 |

POST：

| 中继路径 | 允许 Query 参数 | 请求体 |
| --- | --- | --- |
| `/v1/danmu/api/v2/match` | 无 | JSON，原样透传 |
| `/v1/danmu/api/v2/segmentcomment` | `format` | JSON，原样透传 |
| `/v1/danmu/api/v2/fongmi/danmaku` | `name`、`episode`、`format` | 原样透传 |

- Query 白名单外参数丢弃；重复参数取最后一个（与现有 TMDB 规范化约定一致）。
- 规范化：`keyword`/`url`/`name` 去首尾空白；`format` 仅允许小写字母、数字、点、下划线（如 `json`、`xml`、`ddplay.json`）；`duration`/`segmentflag` 仅允许 `true`/`false`；`episode` 去空白；未知值按空处理丢弃。
- 空值参数不进入上游 Query 与缓存键。
- `GET /v1/danmu/api/v2/comment` 缺少 `url`、`GET /v1/danmu/api/v2/search/anime` 与 `search/episodes` 同时缺少 `keyword` 与 `anime` 时返回 `400 ERR_BAD_REQUEST`。
- POST 请求体：读取上限 1 MiB，超出返回 `400 ERR_BAD_REQUEST`；转发时携带 `Content-Type: application/json`（请求体为 JSON 时透传客户端 `Content-Type`，默认 `application/json`）。

### 4.3 缓存键与 TTL

- GET 缓存键：`https://cache.kinelum.internal` + 原始 `/v1/danmu/...` 路径 + 规范化 Query；与鉴权头、IP、UA、上游选择无关。
- POST 请求不走缓存，响应头 `X-Kinelum-Cache: BYPASS`。
- 新增 `canonical.Category` 与策略：

| 类别 | 路由 | Fresh | Stale | 落盘 |
| --- | --- | --- | --- | --- |
| `CategoryDanmuSearch` | `search/anime`、`search/episodes` | 15 分钟 | 25 分钟 | 否 |
| `CategoryDanmuDetail` | `bangumi/{id}` | 12 小时 | 3 天 | 是 |
| `CategoryDanmuComment` | `comment/{id}`、`comment?url=`、`fongmi/danmaku` | 6 小时 | 24 小时 | 是 |

- 404 沿用现有 5 分钟负缓存；Stale-If-Error、SWR 后台刷新、singleflight 复用现有逻辑。

### 4.4 响应与错误码

- 上游 2xx：透传状态码、`Content-Type` 与响应体（JSON/XML 等）；响应头带 `X-Kinelum-Cache`（`HIT-MEM`/`HIT-DISK`/`STALE`/`MISS`/`BYPASS`）、`X-Kinelum-Server-Time`、`X-Kinelum-Request-Id`。
- 上游 404：`404 ERR_NOT_FOUND`（GET 走负缓存）。
- 上游 429：尝试下一上游；全部失败时返回 `429 ERR_RATE_LIMITED`（带 `Retry-After`，若上游提供）。
- 全部上游失败：超时归因 `504 ERR_UPSTREAM_UNAVAILABLE`，其余 `502 ERR_UPSTREAM_UNAVAILABLE`。
- 未配置任何上游（功能关闭）：`503 ERR_DANMU_UNAVAILABLE`，带 `Retry-After: 60`。
- 新增错误码 `ERR_DANMU_UNAVAILABLE`（`httpapi` 常量）。

### 4.5 `/health`

增加可选字段（现有字段不变）：

```json
{
  "status": "ok",
  "ts": 1798115000,
  "danmu": { "enabled": true, "upstreams": 2 }
}
```

`upstreams` 为已配置的上游数量（不暴露地址与 token）。

## 5. 上游客户端（`internal/danmu`）

### 5.1 配置解析

- 上游列表：`DANMU_API_UPSTREAMS`，逗号分隔，按顺序即优先级；每项格式 `baseURL` 或 `baseURL|token`。
  - `baseURL` 仅允许 `http://` 或 `https://`，去掉尾部斜杠；非法条目启动报错。
  - token 缺省时回退到 `DANMU_API_TOKEN`；两者都为空时启动报错（`danmu_api` 必须携带 token 路径）。
  - token 仅允许 `[A-Za-z0-9._-]`，避免路径注入；不合法时启动报错。
- 条目去重：相同 `baseURL` 重复配置只保留第一条。
- 全部未配置时功能关闭，不创建客户端。

### 5.2 故障切换与冷却

- 按配置顺序遍历上游；每个上游使用单次请求超时（`DANMU_API_TIMEOUT_SECONDS`，默认 30 秒），受请求 `context` 取消控制。
- 触发切换的条件：网络错误、超时、HTTP 401/403（token 配置错误）、HTTP 5xx、其他非 2xx/404/429 状态。
- 失败的上游进入 30 秒冷却（`Now func() time.Time` 注入可测）；后续请求跳过冷却中的上游；若所有上游都在冷却，则忽略冷却按顺序尝试全部上游。
- 成功响应重置该上游冷却状态。
- 返回结果分类：`OK`（2xx，含状态码/响应体/Content-Type）、`NotFound`（404）、`RateLimited`（429，带 `Retry-After`）、`Unavailable`（全部失败，含是否全部超时）。
- 请求 URL 构造：`{baseURL}/{token}{upstreamPath}` + Query；设置 `Accept: application/json, application/xml, text/xml, */*`。
- 响应体上限 16 MiB（与 TMDB JSON 一致），超限视为该上游失败并切换。
- 日志只记录上游序号/baseURL 主机与状态，绝不记录 token 与请求头。

### 5.3 POST 直通

- POST 请求由 `httpapi` 读取请求体（上限 1 MiB）后交给 `danmu.Client`，按同样主备顺序与冷却规则转发。
- 成功时返回上游状态码与响应体；不写入缓存。

## 6. 编排层改动（`internal/relay`）

- 新增接口：

```go
type Fetcher interface {
    FetchJSON(ctx context.Context, path, query string) (*upstream.JSONResponse, error)
}
```

- `relay.Config.Upstream` 类型由 `*upstream.Client` 改为 `Fetcher`；`upstream.Client` 已实现 `FetchJSON(ctx, path, query)`，TMDB 行为不变。
- `cmd/relay` 创建第二个 `relay.Service`（danmu 实例）：
  - 共享同一个 `*cache.Store`（缓存键以 `/v1/danmu/` 前缀隔离）；
  - `Upstream` 为 `danmu.Client` 适配器，实现 `FetchJSON`：内部将 `danmu.Client` 的 `NotFound`/`RateLimited`/`Unavailable` 映射为 `*upstream.JSONResponse` 状态（404/429/502）或 error（超时映射为 timeout error 供 `upstream.IsTimeout` 识别）。
- 现有 `relay.Service` 的 SWR、singleflight、404 负缓存、Stale-If-Error 逻辑不改。

## 7. 配置项

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `DANMU_API_UPSTREAMS` | 空 | 逗号分隔上游列表，每项 `baseURL` 或 `baseURL\|token`；空 = 功能关闭 |
| `DANMU_API_TOKEN` | 空 | 上游条目未携带 token 时的默认 token |
| `DANMU_API_TIMEOUT_SECONDS` | `30` | 单次上游请求超时（正整数） |

- 同步更新 `.env.example`、`README.md` 配置表、`cmd/relay/main.go` 接线、`internal/config/config_test.go`。
- 正整数解析失败、上游 URL/token 非法时启动报错，与现有配置行为一致。

## 8. HTTP 管线改动（`internal/httpapi`）

- 方法检查：公开路由不变；API 路径中全局仍仅允许 GET，仅当路径以 `/v1/danmu/` 开头时额外允许 POST；其余方法返回 `405 ERR_METHOD_NOT_ALLOWED`（`Allow` 头按路径返回 `GET` 或 `GET, POST`）。
- 白名单判定新增 `isDanmu := strings.HasPrefix(path, "/v1/danmu/")`，调用 `canonical.ResolveDanmu`。
- 限流沿用 `APILimiter`（不区分 GET/POST）。
- 鉴权调用 `Auth.Verify(r, true)`（POST 同样要求 Nonce）。
- `serveDanmu`：
  - GET：`canonical.CanonicalizeDanmu` → `danmuRelay.GetJSON` → 响应输出（同 `serveTMDB`）。
  - POST：读取并校验请求体 → `danmu.Client.Forward` → 输出上游响应；`X-Kinelum-Cache: BYPASS`。
  - 功能关闭：`503 ERR_DANMU_UNAVAILABLE` + `Retry-After: 60`。
- `/health` 增加 `danmu` 字段。
- 未配置 `danmu` 客户端时（测试/关闭），`/v1/danmu/*` 白名单仍通过但返回 503。

## 9. 测试

- `internal/canonical`：`ResolveDanmu` 合法/非法路径、方法不匹配（GET 路由用 POST / POST 路由用 GET）、参数白名单过滤与规范化、必填参数缺失、缓存键与 TTL 策略。
- `internal/config`：上游列表解析（单项、多项、带/不带 token、回退默认 token、去重）、非法 URL/token/超时、空列表关闭。
- `internal/danmu`：
  - 主备切换：第一上游网络错误/超时/500/401 时切到第二上游；
  - 冷却：失败后 30 秒内跳过，冷却结束恢复；全部冷却时仍按顺序尝试；
  - 404/429/全部失败的状态分类与错误映射；
  - token 注入路径、Query 透传、POST 请求体透传；
  - 并发请求（`go test -race`）。
- `internal/relay`：`Fetcher` 接口适配后现有测试通过；danmu 实例缓存命中/Stale-If-Error。
- `internal/httpapi`（`httptest` 模拟两个 danmu 上游）：
  - GET 搜索缓存命中（`HIT-MEM`/`MISS`）与 TTL；
  - 主上游 500 时透明切换并成功返回；
  - POST `/v1/danmu/api/v2/match` 签名（`POST` 方法）与转发、请求体超限 400；
  - 未签名 401、Nonce 重放 401、未知路径 403、方法不允许 405；
  - 上游全挂 502/504、无上游 503 `ERR_DANMU_UNAVAILABLE`；
  - `/health` 的 `danmu` 字段；
  - 日志不含 token。

## 10. 文档与门户

- `README.md`：接口概览新增 `/v1/danmu/*`、配置表、项目结构。
- `docs/CLIENT_INTEGRATION.md`：新增 `/v1/danmu/*` 章节（路径映射、白名单、GET/POST、签名说明、缓存 TTL、错误码 `ERR_DANMU_UNAVAILABLE`、POST 请求体不参与签名的说明）。
- `.env.example`：新增 `DANMU_API_*` 配置与示例。
- `web/index.html`：接口目录新增 danmu_api 中继路由与说明。
- `AGENTS.md`：更新代码结构、管线白名单前缀、修改指引与不变量（仅 `/v1/danmu/*` 允许 POST）。
- `deploy/kinelum-relay.service`：如需示例环境变量文件引用，保持现有方式不变。

## 11. 边界与风险

- POST 请求体不参与签名，存在中间人篡改请求体的理论风险；Nonce 防重放与 HTTPS 传输层仍生效，且该取舍用于保持现有 Swift 客户端签名实现不变。
- `danmu_api` 上游可能返回 HTTP 200 但响应体 `success:false`（业务错误）；中继原样透传，不解析业务语义。
- 弹幕响应体积可能达到数 MB；单响应上限 16 MiB，缓存受 `CACHE_MAX_BYTES` / `DISK_JSON_CACHE_MAX_BYTES` 约束。
- 上游冷启动（如 Vercel）可能超过 10 秒；`DANMU_API_TIMEOUT_SECONDS` 默认 30 秒以降低超时概率。
- 主备切换期间若第一上游慢超时，首个请求需等待超时后才切换；冷却机制避免后续请求持续等待。
