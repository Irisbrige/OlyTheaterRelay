# KinelumRelay API 参考

本文档描述 KinelumRelay 当前版本提供的全部 HTTP 接口，包括公开端点、TMDB 只读中转、图片加速、IMDb 评分查询、鉴权、缓存、限流与错误码。

- 签名算法与客户端恢复策略见 [`CLIENT_INTEGRATION.md`](CLIENT_INTEGRATION.md)
- 配置项与部署方式见 [`README.md`](../README.md) 与 [`DEPLOYMENT.md`](../DEPLOYMENT.md)

---

## 1. 通用约定

### 1.1 基础信息

| 项目 | 说明 |
| --- | --- |
| Base URL | 部署实例的 HTTPS 域名，例如 `https://relay.example.com` |
| 协议 | HTTP/1.1 或 HTTP/2，生产环境应启用 HTTPS |
| 方法 | 仅支持 `GET`；其它方法返回 `405 ERR_METHOD_NOT_ALLOWED` 与 `Allow: GET` |
| 字符编码 | 请求与响应均为 UTF-8 |
| 版本前缀 | `/v1/tmdb/*`、`/v1/img/*`、`/v1/imdb/*` |

### 1.2 鉴权

`/v1/tmdb/*`、`/v1/img/*` 与 `/v1/imdb/*` 必须携带以下 5 个请求头：

| Header | 约束 | 示例 |
| --- | --- | --- |
| `X-Kinelum-Key-Id` | 密钥版本号，必须匹配服务端当前或备用密钥 | `v1` |
| `X-Kinelum-Timestamp` | 当前 Unix 时间戳（秒），与服务端偏差不得超过 `MAX_TIMESTAMP_SKEW_SECONDS`（默认 ±60 秒） | `1798115000` |
| `X-Kinelum-Nonce` | 随机唯一值，匹配 `^[A-Za-z0-9_-]{16,64}$` | `7f4c9a12-3b6e-4d8a-9c21-8a1f2e3b4c5d` |
| `X-Kinelum-Client-Id` | 客户端持久 ID，匹配 `^[A-Za-z0-9_-]{8,64}$` | `2c1a9f00-1122-4333-8444-5566778899aa` |
| `X-Kinelum-Signature` | Base64URL（无 `=` 填充）编码的 HMAC-SHA256 摘要 | `K9x2mP...` |

签名规范串：

```text
METHOD\nPATH\nSORTED_QUERY\nTIMESTAMP\nNONCE\nCLIENT_ID
```

- `PATH` 为以 `/` 开头的规范路径（不含域名与 Query）。
- `SORTED_QUERY` 对**原始 Query** 按 key/value 的 ASCII 字节序排序，并按 RFC 3986 编码（仅保留 `A-Z a-z 0-9 - . _ ~`）；无 Query 时为空字符串。
- 签名使用 `SIGNING_SECRET_CURRENT`（或轮换期的 `SIGNING_SECRET_PREVIOUS`）的 UTF-8 字节作为 HMAC 密钥。
- JSON 路由（`/v1/tmdb/*`、`/v1/imdb/*`）校验 Nonce 一次性；图片路由（`/v1/img/*`）仍校验时间窗与签名，但不记录/不拒绝重复 Nonce。
- 公开端点 `/health`、`/`、`/assets/*` 无需鉴权。

### 1.3 请求处理顺序

API 请求按以下顺序处理，命中即返回，不再继续：

1. 方法检查：非 `GET` → `405 ERR_METHOD_NOT_ALLOWED`
2. URL 长度检查：`len(RequestURI) > MAX_URL_LENGTH`（默认 2048）→ `414 ERR_URL_TOO_LONG`
3. 路径白名单与路径参数校验 → `403 ERR_PATH_NOT_ALLOWED`
4. 限流（IP 与 `X-Kinelum-Client-Id` 双维度）→ `429 ERR_RATE_LIMITED`
5. 鉴权（时间窗、HMAC 签名、Nonce）→ `401`
6. 路由处理（缓存/回源/本地索引查询）

> 因此，未签名访问不存在的路径会先得到 `403`；超限流量的未签名请求会先得到 `429`。

### 1.4 通用响应头

所有响应都会携带：

| Header | 说明 |
| --- | --- |
| `X-Kinelum-Server-Time` | 服务端当前 Unix 时间戳（秒），用于客户端时钟校准 |
| `X-Kinelum-Request-Id` | 请求 ID；若存在 `CF-Ray` 头则复用其值，否则为随机 16 位十六进制字符串 |
| `X-Kinelum-Cache` | 缓存状态：`HIT-MEM`、`HIT-DISK`、`STALE`、`MISS`、`BYPASS` |

`X-Kinelum-Cache` 语义：

| 值 | 含义 |
| --- | --- |
| `HIT-MEM` | 命中内存缓存 / 本地内存索引（IMDb） |
| `HIT-DISK` | 命中磁盘缓存（JSON 缓存恢复或图片磁盘缓存） |
| `STALE` | 返回过期但可用的旧缓存（同时后台刷新或上游失败降级） |
| `MISS` | 未命中，本次从上游获取 |
| `BYPASS` | 不经过缓存（公开端点、错误响应等） |

### 1.5 错误响应

错误统一返回 JSON：

```json
{
  "error": {
    "code": "ERR_TIMESTAMP_EXPIRED",
    "message": "Request timestamp outside allowed window",
    "serverTime": 1798115042
  }
}
```

错误响应头包含 `Content-Type: application/json; charset=utf-8`、`Cache-Control: no-store`、`X-Kinelum-Cache: BYPASS`（IMDb 单条 404 例外，为 `HIT-MEM`）；`429` 与 `503` 会附带 `Retry-After`（秒）。

| HTTP | 错误码 | 触发条件 |
| --- | --- | --- |
| `400` | `ERR_BAD_REQUEST` | Query 百分号编码非法；IMDb 批量 `ids` 为空、含非法 ID 或超过 100 个唯一 ID |
| `401` | `ERR_INVALID_SIGNATURE` | 缺少或格式错误的鉴权头、未知 Key Id、签名不匹配 |
| `401` | `ERR_TIMESTAMP_EXPIRED` | 时间戳超出允许窗口（响应含 `serverTime` 与 `X-Kinelum-Server-Time`） |
| `401` | `ERR_NONCE_REPLAYED` | JSON 路由重复使用同一 Nonce |
| `403` | `ERR_PATH_NOT_ALLOWED` | 路径不在白名单、路径参数非法、图片尺寸/文件名非法、非法 IMDb `tconst` |
| `404` | `ERR_NOT_FOUND` | 上游 TMDB/图片 404；IMDb 单条未收录；不存在的静态资源 |
| `405` | `ERR_METHOD_NOT_ALLOWED` | 非 `GET` 请求（响应含 `Allow: GET`） |
| `414` | `ERR_URL_TOO_LONG` | API 请求 URI 超过 `MAX_URL_LENGTH` |
| `429` | `ERR_RATE_LIMITED` | 触发本地限流，或上游 TMDB 返回 429（透传 `Retry-After`） |
| `500` | `ERR_INTERNAL` | 门户页不可用或响应编码失败（罕见） |
| `502` | `ERR_UPSTREAM_UNAVAILABLE` | 上游 TMDB/图片 CDN 返回异常状态或不可达 |
| `503` | `ERR_IMDB_UNAVAILABLE` | IMDb 评分数据集尚未就绪或功能关闭（`Retry-After: 60`） |
| `504` | `ERR_UPSTREAM_UNAVAILABLE` | 上游 TMDB 请求超时 |

---

## 2. 公开端点

以下端点无需签名，但仍受方法检查约束。

### 2.1 `GET /health`

健康检查与时钟基准，同时返回 IMDb 数据集状态。

响应头：`Content-Type: application/json; charset=utf-8`、`Cache-Control: no-store`、`X-Kinelum-Cache: BYPASS`。

```json
{
  "status": "ok",
  "ts": 1798115000,
  "imdb": {
    "ready": true,
    "titles": 1600000,
    "updatedAt": 1798110000
  }
}
```

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `status` | string | 固定为 `ok` |
| `ts` | integer | 服务端当前 Unix 时间戳（秒） |
| `imdb.ready` | boolean | IMDb 评分数据集是否已加载可用 |
| `imdb.titles` | integer | 已加载的评分条目数；未就绪或关闭时为 `0` |
| `imdb.updatedAt` | integer | 数据集加载时间（Unix 秒）；未就绪或关闭时为 `0` |

### 2.2 `GET /`

内嵌服务门户页（HTML），包含接入文档与实时状态探测。

响应头：`Content-Type: text/html; charset=utf-8`、`Cache-Control: no-cache`、`X-Kinelum-Cache: BYPASS`。

### 2.3 `GET /assets/{name}`

门户静态资源，仅允许：

| 路径 | Content-Type | Cache-Control |
| --- | --- | --- |
| `/assets/style.css` | `text/css; charset=utf-8` | `public, max-age=3600` |
| `/assets/app.js` | `text/javascript; charset=utf-8` | `public, max-age=3600` |

其它资源名返回 `404 ERR_NOT_FOUND`。

---

## 3. TMDB JSON API

`/v1/tmdb/*` 为 TMDB v3 API 的只读白名单中转：校验签名与限流后，按规范化 Query 查询缓存或回源 TMDB，响应体为 TMDB 原始 JSON。

### 3.1 路由白名单

路径参数约束：`{id}` 与 `{season_number}` 匹配 `^\d{1,9}$`；`{external_id}` 匹配 `^(tt\d{5,12}|\d{1,9})$`。

| Relay 路由 | 上游 TMDB 路径 | 缓存类别 | 分页 | 说明 |
| --- | --- | --- | --- | --- |
| `GET /v1/tmdb/configuration` | `/3/configuration` | configuration | 否 | 图片基础配置与支持语言 |
| `GET /v1/tmdb/genre/{movie\|tv}/list` | `/3/genre/{type}/list` | configuration | 否 | 类型字典 |
| `GET /v1/tmdb/trending/{all\|movie\|tv}/{day\|week}` | `/3/trending/{type}/{window}` | trending | 是 | 趋势榜 |
| `GET /v1/tmdb/movie/{popular\|top_rated\|now_playing\|upcoming}` | `/3/movie/{list}` | list | 是 | 电影榜单 |
| `GET /v1/tmdb/tv/{popular\|top_rated\|on_the_air\|airing_today}` | `/3/tv/{list}` | list | 是 | 剧集榜单 |
| `GET /v1/tmdb/discover/{movie\|tv}` | `/3/discover/{type}` | discover | 是 | 多维筛选；强制 `include_adult=false` |
| `GET /v1/tmdb/movie/{id}` | `/3/movie/{id}` | detail | 否 | 电影详情（支持 `append_to_response`） |
| `GET /v1/tmdb/tv/{id}` | `/3/tv/{id}` | detail | 否 | 剧集详情（支持 `append_to_response`） |
| `GET /v1/tmdb/tv/{id}/season/{season_number}` | `/3/tv/{id}/season/{n}` | season | 否 | 季与分集详情 |
| `GET /v1/tmdb/collection/{id}` | `/3/collection/{id}` | detail | 否 | 合集详情 |
| `GET /v1/tmdb/person/{id}` | `/3/person/{id}` | detail | 否 | 人物详情（支持 `append_to_response`） |
| `GET /v1/tmdb/person/{id}/combined_credits` | `/3/person/{id}/combined_credits` | detail | 否 | 人物全部电影与剧集作品 |
| `GET /v1/tmdb/search/{multi\|movie\|tv\|person\|collection}` | `/3/search/{type}` | search | 是 | 全局搜索；强制 `include_adult=false` |
| `GET /v1/tmdb/find/{external_id}` | `/3/find/{external_id}` | search | 否 | 通过外部 ID 反查（配合 `external_source`） |

未列入上表的路径或非法路径参数返回 `403 ERR_PATH_NOT_ALLOWED`。

### 3.2 Query 参数白名单与规范化

未在白名单内的参数会被丢弃，不参与上游请求与缓存键。重复参数取最后一个值。

| 参数组 | 参数 | 规范化规则 |
| --- | --- | --- |
| 通用 | `language` | 归一化到固定语言集合（见下表） |
| 分页 | `page` | 仅分页路由生效；默认 `1`，夹在 `1..500` |
| 地区 | `region`、`watch_region` | 去空白并转大写，必须匹配 `^[A-Z]{2}$`，否则丢弃 |
| 搜索 | `query` | 去首尾空白、折叠连续空白并转小写；空值丢弃 |
| 搜索 | `external_source`、`year`、`primary_release_year`、`first_air_date_year` | 去空白，非空保留 |
| 附加数据 | `append_to_response` | 仅保留白名单子项，小写、去重、排序 |
| 逗号列表 | `with_genres`、`without_genres`、`with_people`、`without_people`、`with_companies`、`without_companies`、`with_keywords`、`without_keywords`、`with_cast`、`with_crew`、`with_networks`、`with_watch_providers`、`with_watch_monetization_types`、`with_release_type`、`monetization_types` | 按逗号拆分，小写去空白、去重、排序 |
| 其它筛选 | `sort_by`、`with_original_language`、`with_status`、`with_type`、`with_runtime.gte`、`with_runtime.lte`、`vote_average.gte`、`vote_average.lte`、`vote_count.gte`、`vote_count.lte`、`primary_release_date.gte`、`primary_release_date.lte`、`first_air_date.gte`、`first_air_date.lte`、`release_date.gte`、`release_date.lte`、`air_date.gte`、`air_date.lte`、`certification`、`certification.gte`、`certification.lte`、`include_video`、`include_null_first_air_dates`、`timezone` | 去空白，非空保留 |
| 成人内容 | `include_adult` | 仅在 `discover/*` 与 `search/*` 强制为 `false`；其它路由丢弃 |

`append_to_response` 白名单：`credits`、`combined_credits`、`movie_credits`、`tv_credits`、`images`、`videos`、`external_ids`、`recommendations`、`similar`、`release_dates`、`content_ratings`。

`language` 归一化映射：

| 输入主语言 | 归一化结果 |
| --- | --- |
| `zh`（含 `hant`/`tw`/`hk`/`mo`） | `zh-TW` |
| `zh`（其它） | `zh-CN` |
| `en` | `en-US` |
| `ja` / `ko` / `fr` / `de` / `es` / `it` / `pt` / `ru` / `hi` | `ja-JP` / `ko-KR` / `fr-FR` / `de-DE` / `es-ES` / `it-IT` / `pt-BR` / `ru-RU` / `hi-IN` |
| 其它或空值 | `en-US` |

规范化后的参数按键名字典序排序、按 RFC 3986 编码后发往 TMDB，并作为缓存键的一部分。缓存键与 `X-Kinelum-*` 头、客户端 IP、User-Agent 无关。

### 3.3 缓存策略与响应头

缓存分为内存 LRU 与磁盘持久化两层；`fresh` 内直接命中，`fresh..stale` 之间返回 `STALE` 并后台刷新（SWR），上游失败时若存在旧条目则降级返回 `STALE`。

| 路由类别 | Fresh | 总有效期（Stale 上限） | 落盘 |
| --- | --- | --- | --- |
| configuration / genre | 7 天 | 31 天 | 是 |
| trending | 2 小时 | 5 小时 | 是 |
| 榜单（movie/tv list） | 3 小时 | 7 小时 | 是 |
| discover（page ≤ 5） | 2 小时 | 5 小时 | 是 |
| discover（page > 5） | 1 小时 | 90 分钟 | 否 |
| detail（movie/tv/collection/person） | 24 小时 | 7 天 12 小时 | 是 |
| season | 12 小时 | 3 天 6 小时 | 是 |
| search / find | 15 分钟 | 25 分钟 | 否 |
| 上游 404 负缓存 | 5 分钟 | 5 分钟 | 否 |

成功响应（`200`）：

- `Content-Type`：沿用上游值；缺失时 `application/json; charset=utf-8`
- `ETag`：上游返回时透传
- `X-Kinelum-Cache`：`HIT-MEM` / `HIT-DISK` / `STALE` / `MISS`
- 响应体：TMDB 原始 JSON

上游 `404` 会以负缓存保存 5 分钟，客户端收到 `404 ERR_NOT_FOUND`（首次 `X-Kinelum-Cache: MISS`，负缓存命中时为 `HIT-MEM`）。

### 3.4 请求与响应示例

```http
GET /v1/tmdb/movie/693134?language=zh-Hans-CN&append_to_response=videos,credits&_=rand HTTP/1.1
Host: relay.example.com
X-Kinelum-Key-Id: v1
X-Kinelum-Timestamp: 1798115000
X-Kinelum-Nonce: 7f4c9a12-3b6e-4d8a-9c21-8a1f2e3b4c5d
X-Kinelum-Client-Id: 2c1a9f00-1122-4333-8444-5566778899aa
X-Kinelum-Signature: K9x2mP...
```

发往上游的规范化 Query 为 `append_to_response=credits%2Cvideos&language=zh-CN`（`_` 参数被丢弃，`language` 被归一化，`append_to_response` 被排序）。

```http
HTTP/1.1 200 OK
Content-Type: application/json; charset=utf-8
X-Kinelum-Cache: MISS
X-Kinelum-Server-Time: 1798115000
X-Kinelum-Request-Id: 5b0e2c7f9a1d4e63

{"id":693134,"title":"沙丘2",...}
```

### 3.5 上游错误映射

| 上游情况 | Relay 响应 |
| --- | --- |
| `404` | `404 ERR_NOT_FOUND`（负缓存 5 分钟） |
| `429` | `429 ERR_RATE_LIMITED`，透传上游 `Retry-After` |
| 超时 | `504 ERR_UPSTREAM_UNAVAILABLE` |
| 其它非 200 状态或网络错误 | `502 ERR_UPSTREAM_UNAVAILABLE` |

若存在过期缓存条目，上述错误会降级为 `200` + `X-Kinelum-Cache: STALE`。

---

## 4. 图片 API

### 4.1 路由与尺寸

```text
GET /v1/img/{size}/{file}
```

- 允许尺寸：`w185`、`w342`、`w500`、`w780`、`w1280`；`original` 等其它尺寸返回 `403 ERR_PATH_NOT_ALLOWED`。
- `{file}` 必须匹配 `^[A-Za-z0-9_-]{10,64}\.(jpg|png|webp)$`。
- 鉴权：需要完整 5 个请求头，校验时间窗与签名，但**不校验 Nonce 一次性**。

| 场景 | 建议尺寸 |
| --- | --- |
| 演职员头像 / 列表小缩略图 | `w185` |
| 海报墙卡片（2:3） | `w342` |
| 详情页主海报 / 合集海报 | `w500` |
| 分集剧照 / 继续观看卡片 | `w780` |
| 详情页背景 / Hero Banner | `w1280` |

### 4.2 缓存与响应头

图片缓存在 `DATA_DIR/cache/images/{size}/{file}`，按字节上限 LRU 淘汰。

| 情况 | 状态码 | `X-Kinelum-Cache` | 说明 |
| --- | --- | --- | --- |
| 磁盘命中 | `200` | `HIT-DISK` | 直接返回本地文件 |
| 磁盘命中且 `If-None-Match` 匹配 | `304` | `HIT-DISK` | 条件请求 |
| 未命中，回源成功 | `200` | `MISS` | 流式返回并原子写入磁盘缓存 |

响应头：

- `Content-Type`：按扩展名推断 `image/jpeg` / `image/png` / `image/webp`
- `Cache-Control: public, max-age=2592000, immutable`
- `ETag: "<file>"`
- `Content-Length`：上游提供时返回

### 4.3 错误

| 情况 | 响应 |
| --- | --- |
| 上游图片 `404` | `404 ERR_NOT_FOUND` |
| 上游图片 `429` | `429 ERR_RATE_LIMITED`（透传 `Retry-After`） |
| 上游超时 | `504 ERR_UPSTREAM_UNAVAILABLE` |
| 上游其它错误 | `502 ERR_UPSTREAM_UNAVAILABLE` |

---

## 5. IMDb 评分 API

基于 IMDb 官方 `title.ratings.tsv.gz` 数据集提供评分查询。数据集由服务端在进程内下载/解析并按刷新周期更新，查询命中本地内存索引，不回源 TMDB。

- 鉴权与限流：与 `/v1/tmdb/*` 完全一致（时间窗 + HMAC-SHA256 + 一次性 Nonce；使用 API 限流器）。
- 响应头：`Content-Type: application/json; charset=utf-8`、`X-Kinelum-Cache: HIT-MEM`。
- 数据集未就绪或功能关闭时，以下两个路由均返回 `503 ERR_IMDB_UNAVAILABLE`，并带 `Retry-After: 60`。

### 5.1 单条查询

```text
GET /v1/imdb/ratings/{tconst}
```

`{tconst}` 必须匹配 `^tt\d{5,12}$`，否则返回 `403 ERR_PATH_NOT_ALLOWED`。

命中（`200`）：

```json
{
  "id": "tt0111161",
  "averageRating": 9.3,
  "numVotes": 2900000
}
```

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `id` | string | IMDb ID |
| `averageRating` | number | 平均评分 |
| `numVotes` | integer | 投票数 |

未收录：`404 ERR_NOT_FOUND`，`X-Kinelum-Cache: HIT-MEM`。

### 5.2 批量查询

```text
GET /v1/imdb/ratings?ids=tt0111161,tt0068646,...
```

参数规则：

- 仅识别 `ids` 参数，其它 Query 参数忽略；重复 `ids` 取最后一个值。
- 按逗号拆分，去除首尾空白与空项，去重并保持首次出现顺序。
- 每个 ID 必须匹配 `^tt\d{5,12}$`。
- 唯一 ID 数量上限为 `100`。
- `ids` 为空、包含非法 ID 或超过 100 个唯一 ID → `400 ERR_BAD_REQUEST`。
- 签名时按原始 Query 排序编码（逗号编码为 `%2C`）。

响应（`200`），缺失 ID 直接省略；全部缺失时 `ratings` 为空对象 `{}`：

```json
{
  "ratings": {
    "tt0111161": { "averageRating": 9.3, "numVotes": 2900000 },
    "tt0068646": { "averageRating": 9.2, "numVotes": 2000000 }
  }
}
```

---

## 6. 限流

| 维度 | 覆盖路由 | 默认上限 | 配置项 |
| --- | --- | --- | --- |
| API 限流器 | `/v1/tmdb/*`、`/v1/imdb/*` | 120 次 / 60 秒 | `RATE_LIMIT_API`、`RATE_LIMIT_WINDOW_SECONDS` |
| 图片限流器 | `/v1/img/*` | 300 次 / 60 秒 | `RATE_LIMIT_IMG`、`RATE_LIMIT_WINDOW_SECONDS` |

- 同时按 `ip:<客户端IP>` 与 `cid:<X-Kinelum-Client-Id>` 两个 key 计数，任一超限即返回 `429 ERR_RATE_LIMITED` 并附带 `Retry-After`（剩余秒数）。
- 客户端 IP 默认取 TCP 对端地址；当 `TRUST_PROXY=true` 时依次信任 `CF-Connecting-IP`、`X-Forwarded-For` 的首个地址。
- 上游 TMDB 返回 429 时，JSON 路由同样返回 `429 ERR_RATE_LIMITED`（`Retry-After` 来自上游）。

---

## 7. 与 API 行为相关的配置项

完整配置见 [`README.md`](../README.md)。以下配置直接影响 API 行为：

| 配置项 | 默认值 | 影响 |
| --- | --- | --- |
| `MAX_URL_LENGTH` | `2048` | API 请求 URI 长度上限，超出返回 `414 ERR_URL_TOO_LONG` |
| `MAX_TIMESTAMP_SKEW_SECONDS` | `60` | 签名时间窗（±秒） |
| `RATE_LIMIT_API` | `120` | JSON/IMDb API 每窗口限流 |
| `RATE_LIMIT_IMG` | `300` | 图片接口每窗口限流 |
| `RATE_LIMIT_WINDOW_SECONDS` | `60` | 限流窗口秒数 |
| `TRUST_PROXY` | `false` | 是否信任代理 IP 头 |
| `KV_CACHE_ENABLED` | `true` | 是否启用 JSON 磁盘缓存 |
| `CACHE_MAX_BYTES` | `268435456` | JSON 内存缓存上限（字节） |
| `DISK_JSON_CACHE_MAX_BYTES` | `536870912` | JSON 磁盘缓存上限（字节） |
| `IMAGE_CACHE_MAX_BYTES` | `2147483648` | 图片磁盘缓存上限（字节） |
| `UPSTREAM_TIMEOUT_SECONDS` | `10` | 上游 TMDB 请求超时 |
| `IMDB_RATINGS_ENABLED` | `true` | 是否启用 `/v1/imdb/*` 路由与数据集加载 |
| `IMDB_RATINGS_REFRESH_HOURS` | `24` | IMDb 数据集刷新间隔（小时） |

---

## 8. 合规声明

> This product uses the TMDB API but is not endorsed or certified by TMDB.

IMDb ratings data courtesy of IMDb (https://www.imdb.com/interfaces/), non-commercial use only.
