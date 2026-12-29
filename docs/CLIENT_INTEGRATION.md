# KinelumRelay 客户端接入与签名协议规范

本文档定义 `Kinelum`（Swift 6 / Apple 平台）调用 `KinelumRelay` 的完整网络协议、签名算法、错误恢复机制与配置模式。

---

## 1. 客户端三档模式设计

`Kinelum` 的 `TMDBConfiguration` 必须支持以下三种模式，确保开箱即用的同时不把用户锁死在官方中转上：

| 模式 | 默认状态 | 说明 |
| --- | --- | --- |
| **官方中转（`officialRelay`）** | **默认开启** | 指向 `https://<custom-domain>`，使用本文档定义的防重放签名协议，无需用户申请 TMDB Key，国内直连可用 |
| **自定义中转（`customRelay`）** | 可选 | 用户自建部署 `KinelumRelay` 实例，填入自定义域名与自定义 `Signing Secret` |
| **直连模式（`directWithUserToken`）** | 可选 | 直连 `https://api.themoviedb.org/3` 与 `https://image.tmdb.org/t/p`，使用用户自带的 TMDB Read Access Token（App 内加密存储） |

---

## 2. 请求签名协议（HMAC-SHA256）

### 2.1 必备 HTTP 请求头

所有 `/v1/tmdb/*`、`/v1/img/*`、`/v1/imdb/*` 与 `/v1/danmu/*` 请求必须携带以下 5 个头：

| Header | 格式与约束 | 示例 |
| --- | --- | --- |
| `X-Kinelum-Key-Id` | 密钥版本号 | `v1` |
| `X-Kinelum-Timestamp` | 当前校准后 Unix 时间戳（整数秒） | `1798115000` |
| `X-Kinelum-Nonce` | 每次请求全新生成的随机 UUID（小写，无重复） | `7f4c9a12-3b6e-4d8a-9c21-8a1f2e3b4c5d` |
| `X-Kinelum-Client-Id` | App 首次安装生成的持久 UUID（存 Keychain） | `2c1a9f00-1122-4333-8444-5566778899aa` |
| `X-Kinelum-Signature` | Base64URL（无 `=` 填充）编码的 HMAC-SHA256 摘要 | `K9x2mP...` |

### 2.2 规范签名串构造规则

服务端与客户端必须按以下完全一致的规则拼接待签名 UTF-8 字符串：

```text
canonicalString =
  HTTP_METHOD + "\n" +
  URL_PATH + "\n" +
  SORTED_QUERY_STRING + "\n" +
  X_OLY_TIMESTAMP + "\n" +
  X_OLY_NONCE + "\n" +
  X_OLY_CLIENT_ID
```

各字段构造细则：
1. `HTTP_METHOD`：固定大写，如 `GET`。
2. `URL_PATH`：以 `/` 开头的规范路径，不含域名与 Query，如 `/v1/tmdb/movie/693134`。
3. `SORTED_QUERY_STRING`：
   - 将所有 Query 参数按 `key` 的 ASCII 字节序升序排列（若 `key` 相同按 `value` 升序）；
   - 每个键值按 RFC 3986（`urlQueryAllowed` 去除 `&`、`=`、`+`）进行百分比编码，拼接为 `k1=v1&k2=v2`；
   - 无 Query 参数时为空字符串 `""`（但前后的 `\n` 必须保留）。
4. `X_OLY_TIMESTAMP`、`X_OLY_NONCE`、`X_OLY_CLIENT_ID`：与请求头完全一致。

### 2.3 Swift 6 (`CryptoKit`) 签名参考实现

```swift
import CryptoKit
import Foundation

nonisolated enum RelayRequestSigner {
  static func sign(
    request: inout URLRequest,
    keyID: String,
    secret: Data,
    clientID: String,
    clockOffsetSeconds: TimeInterval = 0
  ) {
    guard let url = request.url,
          let components = URLComponents(url: url, resolvingAgainstBaseURL: false)
    else { return }

    let method = (request.httpMethod ?? "GET").uppercased()
    let path = components.percentEncodedPath
    let sortedQuery = canonicalSortedQuery(from: components.queryItems ?? [])
    let timestamp = String(Int((Date.now.timeIntervalSince1970 + clockOffsetSeconds).rounded()))
    let nonce = UUID().uuidString.lowercased()

    let canonical = [method, path, sortedQuery, timestamp, nonce, clientID].joined(separator: "\n")
    let mac = HMAC<SHA256>.authenticationCode(
      for: Data(canonical.utf8),
      using: SymmetricKey(data: secret)
    )
    let signature = Data(mac)
      .base64EncodedString()
      .replacingOccurrences(of: "+", with: "-")
      .replacingOccurrences(of: "/", with: "_")
      .replacingOccurrences(of: "=", with: "")

    request.setValue(keyID, forHTTPHeaderField: "X-Kinelum-Key-Id")
    request.setValue(timestamp, forHTTPHeaderField: "X-Kinelum-Timestamp")
    request.setValue(nonce, forHTTPHeaderField: "X-Kinelum-Nonce")
    request.setValue(clientID, forHTTPHeaderField: "X-Kinelum-Client-Id")
    request.setValue(signature, forHTTPHeaderField: "X-Kinelum-Signature")
  }

  private static func canonicalSortedQuery(from items: [URLQueryItem]) -> String {
    guard !items.isEmpty else { return "" }
    let allowed = CharacterSet.alphanumerics.union(CharacterSet(charactersIn: "-._~"))
    return items
      .map { item -> (String, String) in
        let k = item.name.addingPercentEncoding(withAllowedCharacters: allowed) ?? item.name
        let v = (item.value ?? "").addingPercentEncoding(withAllowedCharacters: allowed) ?? (item.value ?? "")
        return (k, v)
      }
      .sorted { lhs, rhs in
        lhs.0 != rhs.0 ? lhs.0 < rhs.0 : lhs.1 < rhs.1
      }
      .map { "\($0.0)=\($0.1)" }
      .joined(separator: "&")
  }
}
```

---

## 3. 错误码与客户端自动恢复规范

服务端所有异常均返回统一 JSON 结构：

```json
{
  "error": {
    "code": "ERR_TIMESTAMP_EXPIRED",
    "message": "Request timestamp outside allowed window",
    "serverTime": 1798115042
  }
}
```

| HTTP 状态码 | 错误码 | 含义 | 客户端标准处理策略 |
| --- | --- | --- | --- |
| `401` | `ERR_TIMESTAMP_EXPIRED` | 客户端系统时间与服务端偏差超过 ±60 秒 | 读取 `error.serverTime`（或 `X-Kinelum-Server-Time`）计算 `clockOffsetSeconds = serverTime - localNow`，**自动用新 Nonce 重新签名并静默重试 1 次** |
| `401` | `ERR_NONCE_REPLAYED` | 同一 Nonce 被重复使用 | 绝不复用旧 `URLRequest`；重试时必须生成全新 Nonce 并重新签名 |
| `401` | `ERR_INVALID_SIGNATURE` | 签名不匹配或密钥版本已废弃 | 检查是否为旧版 App 密钥下线，提示用户更新版本或核对自定义中转密钥 |
| `403` | `ERR_PATH_NOT_ALLOWED` | 请求了未在白名单内的路径或图片尺寸（如 `original`） | 客户端代码逻辑缺陷，记录告警日志 |
| `429` | `ERR_RATE_LIMITED` | 触发客户端/IP 限流或上游 TMDB 429 | 尊重 `Retry-After` 响应头，执行指数退避重试 |
| `502` / `504` | `ERR_UPSTREAM_UNAVAILABLE` | 上游 TMDB 不可达且无过期缓存可降级 | 展示本地磁盘缓存并提示用户稍后重试 |
| `503` | `ERR_IMDB_UNAVAILABLE` | IMDb 评分数据集尚未就绪或功能关闭 | 按 `Retry-After` 指数退避重试；其余接口不受影响 |
| `503` | `ERR_DANMU_UNAVAILABLE` | 未配置 danmu_api 上游（功能关闭） | 按 `Retry-After` 退避；其余接口不受影响 |

---

## 4. 海报与剧照尺寸选择规范（配合高命中率）

为保证客户端体验流畅且充分利用 Relay 边缘缓存，`Kinelum` 必须严格收敛图片尺寸，**禁止随意拼接非白名单尺寸**：

| UI 场景 | 请求尺寸 | 典型单图体积 |
| --- | --- | --- |
| 演职员头像 / 列表小缩略图 | `w185` | ~15 KB |
| 电影/剧集海报墙卡片（2:3） | `w342` | ~40 KB |
| 详情页主海报 / 合集海报 | `w500` | ~80 KB |
| 分集剧照（16:9） / 继续观看卡片 | `w780` | ~110 KB |
| 详情页顶部背景剧照 / Hero Banner | `w1280` | ~220 KB |

---

## 5. TMDB 合规署名提醒

无论通过官方 Relay 还是直连模式，`Kinelum` 均须在“设置 → 关于”页面展示 TMDB 官方 Logo 与合规声明：

> *This product uses the TMDB API but is not endorsed or certified by TMDB.*

---

## 6. IMDb 评分查询

所有 `/v1/imdb/*` 请求使用与 `/v1/tmdb/*` 相同的签名协议（时间窗 + HMAC-SHA256 + 一次性 Nonce）与限流，无需额外配置。

| 路由 | 说明 |
| --- | --- |
| `GET /v1/imdb/ratings/{tconst}` | 查询单个 IMDb ID（`^tt\d{5,12}$`）的平均分与票数 |
| `GET /v1/imdb/ratings?ids=tt0111161,tt0068646` | 批量查询，逗号分隔，最多 100 个唯一 ID |

单条响应（未找到返回 `404 ERR_NOT_FOUND`）：

```json
{"id":"tt0111161","averageRating":9.3,"numVotes":2900000}
```

批量响应（缺失 ID 省略；全部缺失时 `ratings` 为空对象）：

```json
{"ratings":{"tt0111161":{"averageRating":9.3,"numVotes":2900000}}}
```

- 批量参数 `ids` 为空、包含非法 ID 或超过 100 个唯一 ID 时返回 `400 ERR_BAD_REQUEST`。
- 数据集尚未就绪或功能关闭时返回 `503 ERR_IMDB_UNAVAILABLE`，请按 `Retry-After` 退避。
- 数据来源：IMDb 官方数据集（`https://www.imdb.com/interfaces/`），仅限非商业使用。

## 7. danmu_api 中继

所有 `/v1/danmu/*` 请求使用与 `/v1/tmdb/*` 相同的签名协议（时间窗 + HMAC-SHA256 + 一次性 Nonce）与 API 限流器（默认 120 次 / 60 秒）。`danmu_api` 的 `TOKEN` 由中继在服务端按上游注入，客户端无需携带。完整请求/响应示例与实测字段定义见 [`API.md` 第 6 节](API.md#6-danmu_api-弹幕中继-api)。

| 方法与路由 | 允许的 Query 参数 | 说明 |
| --- | --- | --- |
| `GET /v1/danmu/api/v2/search/anime` | `keyword`（必填） | 关键词搜索作品 |
| `GET /v1/danmu/api/v2/search/episodes` | `keyword`, `anime`（至少其一） | 搜索剧集 |
| `GET /v1/danmu/api/v2/bangumi/{animeId}` | 无 | 作品详情与分集列表（ID 匹配 `^\d{1,12}$`） |
| `GET /v1/danmu/api/v2/comment/{commentId}` | `format`, `duration`, `segmentflag` | 获取弹幕（ID 匹配 `^\d{1,12}$`） |
| `GET /v1/danmu/api/v2/comment` | `url`（必填）, `format`, `duration`, `segmentflag` | 通过视频 URL 获取弹幕 |
| `POST /v1/danmu/api/v2/match` | 无 | 自动匹配（JSON 请求体） |
| `POST /v1/danmu/api/v2/segmentcomment` | `format` | 分片弹幕（JSON 请求体） |

客户端实现要点（基于线上 `danmu_api` 实测）：
- 路径剥离 `/v1/danmu` 前缀后原样透传到上游 `danmu_api`；未在白名单内的路径或**方法与路由不匹配**均返回 `403 ERR_PATH_NOT_ALLOWED`；缺失必填参数返回 `400 ERR_BAD_REQUEST`。
- 签名规范串的 `HTTP_METHOD` 使用实际方法（`GET` 或 `POST`）；POST 请求体不参与签名，请求体上限 `1 MiB`；上游响应体上限 `16 MiB`。
- 常见官方参数 `withRelated`、`chConvert`、`from` 不在白名单内，会被 Relay 静默丢弃；`duration` 与 `segmentflag` 仅接受 `"true"` / `"false"`。
- 超时预算：服务端单次上游超时默认 `30s`（多上游主备切换总预算更长），客户端对 `/v1/danmu/*` 建议单独设置 ≥ `35s` 超时（高于目录接口的 `15s`），并始终异步加载、失败静默降级以免阻塞起播。
- 解码避坑：
  - `GET /v1/danmu/api/v2/comment/{id}` JSON **不含** `errorCode`/`success`/`errorMessage` 外壳（仅 `count`、`comments` 与可选 `videoDuration`），而 `GET /v1/danmu/api/v2/comment?url=` **包含**该外壳；
  - `comments[].t` 同时出现 `int` 与 `float`，应按 `Double` 解码；`bangumi.episodes[].episodeNumber` 为 `String`；
  - `POST /v1/danmu/api/v2/match` 对不存在的文件名仍可能返回 `isMatched: true`（`animeId: 0`、`typeDescription: "链接解析"`），客户端须过滤该假匹配；
  - 单集热门剧弹幕可达数万条（实测 ~`4 MB` JSON），解码与排布务必在后台线程执行；
  - `fongmi/danmaku` 因上游响应会暴露 `danmu_api` 真实域名与 `token`，已在 Relay 侧下线（调用返回 `403 ERR_PATH_NOT_ALLOWED`）。
- `/health` 已新增 `danmu` 字段：`{"enabled": true, "upstreams": 1}`，客户端可用于提前探测弹幕功能是否启用。
- GET 响应经中继缓存（搜索 15 分钟、详情 12 小时、弹幕 6 小时，支持 SWR），POST 不缓存（`X-Kinelum-Cache: BYPASS`）。
- 多上游按配置顺序主备切换；全部失败返回 `502`/`504 ERR_UPSTREAM_UNAVAILABLE`，上游限流返回 `429 ERR_RATE_LIMITED`。
