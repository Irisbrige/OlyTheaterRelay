# IMDb 评分支持（含批量查询）设计规格

日期：2026-12-27
状态：已确认
范围：KinelumRelay 新增基于 IMDb 官方数据集的评分查询能力

## 1. 目标

- 通过 `https://datasets.imdbws.com/title.ratings.tsv.gz` 为客户端提供 IMDb 评分（平均分、票数）查询。
- 支持单条查询与批量查询（一次最多 100 个 IMDb ID），沿用现有签名、限流与诊断头体系。
- 零第三方依赖（仅 Go 标准库），不引入数据库。

## 2. 非目标

- 不按 TMDB ID 查询，不注入/修改 `/v1/tmdb/*` 响应体。
- 不提供写接口，不开放 `/v1/imdb/*` 以外的公开数据接口。
- 不解析除 `title.ratings.tsv.gz` 以外的 IMDb 数据集。

## 3. 架构与模块

| 包 | 职责 |
| --- | --- |
| `internal/imdb`（新增） | 数据集下载、gzip/TSV 解析、内存索引、定时刷新、本地文件模式、查询 |
| `internal/canonical` | 新增 `ResolveIMDB` 路径白名单与 `ParseBatchIDs` 批量参数校验 |
| `internal/httpapi` | 管线接入 `/v1/imdb/*`、响应序列化、错误码、`/health` 状态字段 |
| `internal/config` | 新增 IMDb 相关配置项解析 |
| `cmd/relay` | 创建并启动 `imdb.Manager`，优雅关闭 |

请求管线保持既有顺序：
公开路由 → 非 GET `405` → URL 超长 `414` → 白名单 `403` → 限流 `429` → 鉴权 `401`（含 Nonce）→ 处理。

- `/v1/imdb/*` 与 `/v1/tmdb/*` 共用 API 限流器与完整鉴权（时间窗 + HMAC-SHA256 + Nonce 防重放）。
- 客户端现有 `RelayRequestSigner` 无需改动；批量参数以单个 `ids` 查询项传入，逗号按 RFC 3986 编码为 `%2C`。

## 4. 数据层（`internal/imdb`）

### 4.1 数据结构

- `Rating`：`Average float64`、`Votes int64`。
- `entry`：`ID uint64`（`tconst` 去掉 `tt` 前缀后的数字）、`Average float64`、`Votes int32`。
- `Dataset`：不可变快照，`[]entry` 按 `ID` 升序排列；`Lookup(tconst string) (Rating, bool)` 通过二分查找定位。
- `Manager`：持有 `atomic.Pointer[Dataset]`，刷新成功后整体原子替换；刷新失败保留旧快照并记录日志。

内存估算：约 160 万条 × 24 字节 ≈ 40 MB；刷新期间新旧快照短暂共存（峰值约 80 MB）。

### 4.2 解析规则

- 按文件头 `0x1f 0x8b` 判断是否 gzip；同时支持未压缩 TSV。
- 跳过表头 `tconst\taverageRating\tnumVotes`。
- 逐行按 Tab 分割为 3 列：
  - `tconst` 必须匹配 `^tt\d{5,12}$`，去掉 `tt` 后解析为 `uint64`；
  - `averageRating` 解析为 `float64`；
  - `numVotes` 解析为整数。
- 非法行跳过并计数，不中断解析。
- 解析完成后若存在乱序则按 `ID` 升序排序。

### 4.3 获取、刷新与磁盘

- 磁盘缓存路径：`DATA_DIR/imdb/title.ratings.tsv.gz`。
- 下载流程：HTTP GET（超时 60 秒，受 `context` 取消控制）→ 写入同目录临时文件 → `os.Rename` 原子替换；失败时删除临时文件。
- 启动流程：
  1. 若本地文件存在，同步解析并加载索引（重启后立即可用）；
  2. 启动后台刷新循环：本地文件不存在或 mtime 超过刷新间隔时立即下载。
- 定时刷新：默认每 24 小时一次（`IMDB_RATINGS_REFRESH_HOURS`）。成功则解析并替换索引；失败保留旧索引，10 分钟后重试。
- 本地文件模式：配置 `IMDB_RATINGS_FILE` 后不发起网络下载；启动时加载该文件，每个刷新周期检查 mtime，变化才重新解析加载。
- 功能关闭（`IMDB_RATINGS_ENABLED=false`）：不创建/不启动 `Manager`。

### 4.4 可用性

- 数据集未就绪（首次下载中/失败）或功能关闭时，`/v1/imdb/*` 路由仍通过白名单，但返回 `503 ERR_IMDB_UNAVAILABLE`，并带 `Retry-After: 60`。
- 下载失败不阻塞服务启动，不影响 `/v1/tmdb/*`、`/v1/img/*` 与 `/health`。

## 5. 路由与协议

### 5.1 路由白名单

`internal/canonical` 新增：

- `ResolveIMDB(path string) (IMDBRoute, bool)`
  - `GET /v1/imdb/ratings/{tconst}` → 单条查询；`tconst` 匹配 `^tt\d{5,12}$`。
  - `GET /v1/imdb/ratings` → 批量查询。
  - 其他路径或非法 `tconst` 格式 → 白名单拒绝，返回 `403 ERR_PATH_NOT_ALLOWED`。
- `ParseBatchIDs(raw string) ([]string, error)`
  - 按逗号分割，去除首尾空白，去重并保持首次出现顺序。
  - 忽略未知 Query 参数（与现有白名单约定一致）；重复 `ids` 参数取最后一个。
  - 空结果、任一项不匹配 `^tt\d{5,12}$`、或唯一 ID 数超过 100 → `400 ERR_BAD_REQUEST`。

### 5.2 响应

单条命中 `200 OK`：

```json
{
  "id": "tt0111161",
  "averageRating": 9.3,
  "numVotes": 2900000
}
```

单条未命中：`404 ERR_NOT_FOUND`。

批量查询 `200 OK`（缺失 ID 省略；全部缺失时 `ratings` 为空对象）：

```json
{
  "ratings": {
    "tt0111161": { "averageRating": 9.3, "numVotes": 2900000 },
    "tt0068646": { "averageRating": 9.2, "numVotes": 2000000 }
  }
}
```

响应头：

- `Content-Type: application/json; charset=utf-8`
- `X-Kinelum-Cache: HIT-MEM`（本地内存索引命中，含单条 404）；数据集不可用或参数错误时为 `BYPASS`。
- 保留全局 `X-Kinelum-Server-Time`、`X-Kinelum-Request-Id`。

### 5.3 错误码

新增 `ERR_IMDB_UNAVAILABLE`（`httpapi` 常量，HTTP `503`），表示 IMDb 评分数据集未就绪或功能已关闭；同步更新 `docs/CLIENT_INTEGRATION.md` 错误码表。

### 5.4 `/health`

增加可选字段：

```json
{
  "status": "ok",
  "ts": 1798115000,
  "imdb": { "ready": true, "titles": 1600000, "updatedAt": 1798110000 }
}
```

功能关闭或未就绪时 `ready` 为 `false`，`titles` 为 0、`updatedAt` 为 0。现有字段不变。

## 6. 配置项

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `IMDB_RATINGS_ENABLED` | `true` | 是否启用 IMDb 评分数据加载与路由 |
| `IMDB_RATINGS_URL` | `https://datasets.imdbws.com/title.ratings.tsv.gz` | 数据集下载地址 |
| `IMDB_RATINGS_FILE` | 空 | 设置后从本地文件加载（不联网），按刷新周期检查 mtime |
| `IMDB_RATINGS_REFRESH_HOURS` | `24` | 刷新间隔（小时，正整数） |

- 同步更新 `.env.example`、`README.md` 配置表、`cmd/relay/main.go` 接线、`internal/config/config_test.go`。
- 布尔值或正整数解析失败时启动报错，与现有配置行为一致。

## 7. 测试

- `internal/imdb`：
  - gzip 与明文 TSV 解析、表头跳过、非法行跳过；
  - 单条查询命中/未命中、大小写与格式校验；
  - 刷新成功后索引替换、失败保留旧索引；
  - 本地文件模式与 mtime 未变化不重载；
  - 并发查询与刷新（`go test -race`）。
- `internal/canonical`：`ResolveIMDB` 合法/非法路径、`ParseBatchIDs` 去重/上限/非法 ID/空参数。
- `internal/httpapi`：`httptest` 端到端覆盖单条命中与 404、批量部分命中与全部缺失、参数错误 400、未签名 401、Nonce 重放 401、数据集不可用 503、`X-Kinelum-Cache` 头、`/health` 的 `imdb` 字段。
- `internal/config`：新增配置项默认值、自定义值与非法值报错。

## 8. 文档与合规

- `README.md`：接口概览、配置表、项目结构、IMDb 数据来源说明。
- `docs/CLIENT_INTEGRATION.md`：`/v1/imdb/*` 路由与签名说明、响应示例、批量上限、`ERR_IMDB_UNAVAILABLE` 错误码、IMDb 数据非商业使用与署名提示。
- `web/index.html`：接口目录新增 IMDb 评分路由与说明。
- `AGENTS.md`：更新代码结构、管线白名单前缀与修改指引。
- 合规提示：IMDb 数据集仅限非商业使用，需在文档与门户页注明数据来源（`https://www.imdb.com/interfaces/`）。

## 9. 边界与风险

- 首次启动且无本地文件时，`/v1/imdb/*` 在下载解析完成前返回 `503 ERR_IMDB_UNAVAILABLE`，客户端按 `Retry-After` 退避。
- 下载失败保留磁盘旧文件与内存旧索引，并在 10 分钟后重试。
- 批量 100 个 ID 约 1 KB URL，仍在默认 `MAX_URL_LENGTH=2048` 内；超出 URL 长度限制时按既有管线返回 `414`。
- 内存峰值约 80 MB（刷新期间新旧快照共存），不占用 JSON/图片缓存配额。
