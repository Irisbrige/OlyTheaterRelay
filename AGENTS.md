# AGENTS.md

面向 AI 编码代理的项目指南。仓库文档以中文为主，提交信息也使用中文。

## 项目概览

KinelumRelay 是面向 `Kinelum`（Swift 6 / Apple 平台）的 TMDB 只读中转服务，用 Go 实现：

- **仅使用 Go 标准库，零第三方依赖**（不要引入外部模块；`go.mod` 无 `require`）
- **单二进制交付**：`cmd/relay` 入口，门户页通过 `web/embed.go` 的 `go:embed` 打包进二进制
- 存储全部在进程内 + 本地磁盘（`DATA_DIR` 下 `cache/json` 与 `cache/images`），无 Redis / 数据库
- 请求处理：仅 `/v1/danmu/*` 额外允许白名单内 `POST`，其余只允许 `GET`；路径/参数白名单 → 限流 → HMAC-SHA256 验签（时间窗 + Nonce）→ 规范化缓存键 → 缓存/回源
- 合规声明必须保留：`This product uses the TMDB API but is not endorsed or certified by TMDB.`

## 常用命令

要求 Go 1.27+（见 `go.mod`）。

```bash
make build      # go build -trimpath -ldflags="-s -w" -o bin/kinelum-relay ./cmd/relay
make test       # go test ./...
make test-race  # go test -race ./...
make vet        # go vet ./...
make check      # vet + test（提交前至少跑这个）
make fmt        # gofmt -w .
make run        # 构建并运行（读取 .env，其次 .dev.vars；也可 -env-file 指定）
make clean      # 删除 bin/
```

配置示例见 `.env.example`（运行配置）与 `.dev.vars.example`（本地密钥）。`TMDB_READ_ACCESS_TOKEN` 与 `SIGNING_SECRET_CURRENT` 为必填；真实环境变量优先于 env 文件。

## 代码结构

```text
cmd/relay/            入口：加载 env 文件与配置、组装依赖、优雅关闭
internal/config/      环境变量解析（Config + FromLookup），env 文件加载
internal/canonical/   路由白名单 ResolveTMDB / ResolveIMDB / ParseBatchIDs / ResolveDanmu、Query 规范化、语言归一、缓存键、TTL 策略 PolicyFor
internal/auth/        HMAC 验签、时间窗、主/备双密钥、NonceGuard 防重放
internal/ratelimit/   进程内固定窗口限流（IP + X-Kinelum-Client-Id 双维度）
internal/cache/       JSON 缓存：内存 LRU + 磁盘持久化（保留过期条目供 Stale-If-Error）
internal/imagecache/  图片磁盘缓存（按字节上限 LRU 淘汰，临时文件 + 原子 rename）
internal/upstream/    TMDB v3 JSON / 图片上游客户端
internal/imdb/        IMDb 评分数据集下载、解析、内存索引与刷新
internal/danmu/       danmu_api 多上游客户端、主备切换与 token 注入
internal/relay/       JSON 编排：SWR 后台刷新、singleflight 合并、404 负缓存、降级
internal/httpapi/     HTTP 管线、统一错误 JSON、诊断响应头、内嵌门户页
web/                  index.html / style.css / app.js（go:embed，无前端构建步骤）
deploy/               systemd unit
docs/                 CLIENT_INTEGRATION.md（签名协议）、TECHNICAL_DESIGN.md（原始设计）
DEPLOYMENT.md         部署文档（位于仓库根目录）
```

注意：`docs/TECHNICAL_DESIGN.md` 描述的是最初的 Cloudflare Workers 方案；当前代码是 Go 自托管实现，架构映射见 `docs/superpowers/specs/2026-12-24-go-selfhosted-relay-design.md`。改动协议行为时以 `docs/CLIENT_INTEGRATION.md` 与代码为准，并同步更新相关文档。

## 修改指引（按改动类型）

- **新增/修改 TMDB 路由**：只改 `internal/canonical/canonical.go` 的 `ResolveTMDB`（路径白名单）与必要时的 `allowedParams` / `appendAllowed` / `PolicyFor`；同步 `internal/canonical/canonical_test.go`、`internal/httpapi/server_test.go`、门户页 `web/index.html`、`README.md` 接口概览。
- **新增/修改 IMDb 路由**：只改 `internal/canonical/canonical.go` 的 `ResolveIMDB` / `ParseBatchIDs` 与 `internal/httpapi/server.go` 的 `serveIMDB`；同步对应测试、`web/index.html`、`README.md` 与 `docs/CLIENT_INTEGRATION.md`。
- **新增/修改 danmu 路由**：改 `internal/canonical/danmu.go` 的 `ResolveDanmu` / `CanonicalizeDanmu`、`internal/danmu/` 的上游客户端与 `internal/httpapi/server.go` 的 `serveDanmu`；同步 `internal/canonical/danmu_test.go`、`internal/danmu/danmu_test.go`、`web/index.html`、`README.md` 与 `docs/CLIENT_INTEGRATION.md`。
- **新增配置项**：`internal/config/config.go` 的 `Config` 与 `FromLookup` → `.env.example` → `README.md` 配置表 → `cmd/relay/main.go` 接线；补 `config_test.go`。
- **新增错误码**：在所属包定义常量（`httpapi` / `auth` / `relay`），`docs/CLIENT_INTEGRATION.md` 错误码表同步，必要时更新 `web/index.html`。
- **调整缓存 TTL**：只改 `canonical.PolicyFor`，并同步 `canonical_test.go` 与文档 TTL 表。
- **前端门户**：`web/` 三个文件直接内嵌，改完重新 `make build` 即可；无 npm/打包步骤，不要引入外部 CDN 资源。

## 必须保持的不变量

- **零第三方依赖**：只用 Go 标准库。若确需依赖，先与维护者确认。
- **管线顺序**（`internal/httpapi/server.go`）：公开路由 `/health`、`/`、`/assets/*` → 非 GET 返回 `405`（仅 `/v1/danmu/*` 额外允许白名单内 `POST`） → URL 超长 `414` → 白名单 `403`（包含 `/v1/tmdb/*`、`/v1/img/*`、`/v1/imdb/*` 与 `/v1/danmu/*`） → 限流 `429` → 鉴权 `401` → 缓存/回源。不要打乱。
- **签名规范串**（`auth.CanonicalString`）：`METHOD\nPATH\nSORTED_QUERY\nTIMESTAMP\nNONCE\nCLIENT_ID`。签名用 Query 由 `canonical.SignatureQuery` 对**原始** Query 排序编码（不做白名单过滤），必须与 Swift 客户端 `RelayRequestSigner` 一致。
- **图片路由不校验 Nonce**：`Auth.Verify(r, !isImage)`；图片仍校验时间窗与签名。
- **缓存键与鉴权解耦**：缓存键由规范化路径 + Query 构造（虚拟域名 `https://cache.kinelum.internal`），与 `X-Kinelum-*` 头、IP、UA 无关。
- **白名单优先于放行**：未知 Query 参数丢弃；`include_adult` 在支持的路由强制为 `false`；`page` 夹在 `1..500`；图片尺寸仅 `w185/w342/w500/w780/w1280`，禁止 `original`。
- **诊断响应头**：`X-Kinelum-Cache`（`HIT-MEM` / `HIT-DISK` / `STALE` / `MISS` / `BYPASS`）、`X-Kinelum-Server-Time`、`X-Kinelum-Request-Id`（优先 `CF-Ray`）。
- **日志安全**：严禁打印 `TMDB_READ_ACCESS_TOKEN`、`SIGNING_SECRET_*`、`DANMU_API_TOKEN`、`DANMU_API_UPSTREAMS` 中内嵌的上游 token、`Authorization` 头。`.env` / `.dev.vars` / `data/` / `bin/` 已在 `.gitignore`，不要提交。
- **磁盘写入原子性**：缓存落盘均先写同目录临时文件再 `os.Rename`，失败清理临时文件。

## 测试约定

- 测试与代码同包（`package foo`），表驱动为主；时间通过注入 `Now func() time.Time` 控制，不要依赖真实时钟。
- HTTP 集成测试用 `httptest.NewServer` 模拟 TMDB 上游，`internal/httpapi/server_test.go` 的 `newEnv` 是参考模板。
- 改动后运行 `make check`（必要时 `make test-race`）并确认通过再提交。
- 提交信息使用中文 Conventional Commits 风格，例如 `feat: 扩展人物详情 append_to_response 与 combined_credits 路由白名单`。
