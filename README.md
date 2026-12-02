# 豆包中继 Web

把**豆包网页版**的额度，变成一个标准的 **OpenAI 兼容接口**。Go 单二进制、内嵌中文管理页、Docker 一键部署，不需要 Node、Playwright 或第二个运行时。

**基于 [linyf-B/doubao-relay](https://github.com/linyf-B/doubao-relay)（Node + Playwright 本机网关）重写。** 上游协议、登录态用法、参考图上传链路和风控结论都来自那个项目；本仓库把同一批能力换成 Web / Docker 形态，并采用了 [re-proxy/trae-relay-web](https://github.com/re-proxy/trae-relay-web) 的架构：单容器、`//go:embed` 内嵌前端、AES-GCM 加密状态落盘。

> **仅供个人自用。** 它使用你**自己的**豆包登录态消耗你账户的额度。请遵守豆包的服务条款，不要对外提供公共服务。

---

## 目录

- [它能做什么](#它能做什么)
- [Docker 部署](#docker-部署)
- [添加账号](#添加账号)
- [客户端接入](#客户端接入)
- [管理控制台](#管理控制台)
- [HTTP API](#http-api)
- [环境变量](#环境变量)
- [风控与 CDP](#风控与-cdp)
- [安全边界](#安全边界)
- [已知限制](#已知限制)
- [开发与测试](#开发与测试)

---

## 它能做什么

| 能力 | 说明 |
| --- | --- |
| 对话 | `POST /v1/chat/completions`，支持 `stream: true` |
| 文生图 | `POST /v1/images/generations`，支持 `ratio`、`style` 与最多 6 张参考图 |
| 文生视频 | `POST /v1/videos/generations`，阻塞等待成片后返回可下载地址 |
| 模型目录 | `GET /v1/models`，可隐藏模型或设置别名 |
| 多账号池 | 两个及以上账号可「耗尽后切换」或「负载均衡」 |
| 失败归因 | 上游风控、额度、登录态失效分别映射为 429 / 429 / 401，并记录在账号卡片上 |
| API Key | 最多 32 把，只在创建时显示一次，可单独停用或删除 |
| 使用记录 | 最近 500 次请求的模型、账号、状态与耗时 |
| 本机试跑 | 管理页里直接试生成，走与公开 API 完全相同的链路 |

豆包的网页接口没有公开模型目录，所以本中继发布一份**固定清单**（`doubao`、Seedream 系列、Seedance 系列），并在管理页允许隐藏或改名。清单见 [`models.go`](models.go)。

---

## Docker 部署

准备 Docker Engine 与 Compose v2，确认服务器的 **8317/TCP** 可从内网访问。

### 1. 获取项目

```sh
git clone https://github.com/re-proxy/doubao-relay-web.git
cd doubao-relay-web
```

### 2. 生成首次配置

```sh
sh scripts/init-env.sh
```

脚本用本机 OpenSSL 生成 `.env`，只包含两项：

| 配置 | 用途 |
| --- | --- |
| `RELAY_ADMIN_PASSWORD` | 登录管理页面的密码 |
| `RELAY_MASTER_KEY` | 加密保存账号 Cookie 的主密钥，**生成后必须保留** |

没有 OpenSSL 时（例如 NAS 文件管理器），复制 `.env.example` 为 `.env` 后手动填写。主密钥必须是 **32 随机字节的标准 Base64**，可用容器自带命令生成：

```sh
cp .env.example .env
docker compose run --rm --no-deps --build relay keygen
```

把输出的随机值填进 `RELAY_MASTER_KEY`，再设置一个不同的 `RELAY_ADMIN_PASSWORD`。这一步只生成密钥并退出，不会发起任何上游请求。**已有 `.env` 时不要重复生成或更换主密钥**，换掉等于丢账号。

### 3. 启动

```sh
docker compose up -d --build
docker compose ps
docker compose logs --tail=50 relay
```

浏览器打开 **`http://服务器内网IP:8317`**，用 `.env` 里的管理密码登录。健康检查：

```sh
curl http://127.0.0.1:8317/health
# {"status":"ok"}
```

### 不用 Docker

```sh
go build -o relay .
./relay keygen                     # 生成 RELAY_MASTER_KEY
RELAY_ADMIN_PASSWORD=... RELAY_MASTER_KEY=... ./relay
```

要求 Go 1.25。前端已通过 `//go:embed` 编入二进制，没有构建链依赖。

---

## 添加账号

### 推荐：从浏览器导入（一键）

不需要翻 DevTools。中继直接读取你**已登录豆包**的 Chrome/Edge，拿到完整 Cookie。

**1. 用调试端口启动浏览器**（先关掉所有 Chrome/Edge 窗口）：

```sh
# macOS
"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" \
  --remote-debugging-port=9222 --user-data-dir=/tmp/doubao-cdp \
  https://www.doubao.com/chat/

# Windows PowerShell
& "$env:ProgramFiles\Google\Chrome\Application\chrome.exe" --remote-debugging-port=9222 --user-data-dir="$env:TEMP\doubao-cdp" "https://www.doubao.com/chat/"
```

**2. 在打开的窗口里登录豆包**，停在对话页。

**3. 配置中继**，在 `.env` 写入调试端口并重启：

```env
DOUBAO_CDP_URL=http://127.0.0.1:9222
```

> 容器部署时容器访问不到宿主机的 `127.0.0.1`，要写
> `DOUBAO_CDP_URL=http://host.docker.internal:9222`（macOS/Windows 默认可用），
> Linux 需在 compose 里加 `extra_hosts: ["host.docker.internal:host-gateway"]`。
> 最省事的做法是用原生二进制跑在本机，见「不用 Docker」。

**4. 管理页「账号」→「从浏览器导入」**。中继会显示检测结果：

| 面板显示 | 含义 |
| --- | --- |
| 已登录豆包 · N 条 Cookie | 可以导入，点按钮即可 |
| 浏览器已连接，但还没登录豆包 | 去那个窗口登录，再点「重新检测」 |
| 连不上 http://… | 端口没开、已关窗口，或容器够不到宿主机 |
| 未配置调试浏览器 | `.env` 里没有 `DOUBAO_CDP_URL` |

导入时会调用只读的账号信息接口验证登录态并读取昵称，**不消耗额度**。同一个登录重复导入会**更新**原账号而不是新增一行。

### 备用：手动粘贴 Cookie

只在无法使用调试浏览器时用。「添加账号」里展开「手动粘贴 Cookie（备用）」：

1. 浏览器登录 <https://www.doubao.com/chat/>；
2. 开发者工具 → **Application** → **Cookies** → `https://www.doubao.com`；
3. 复制包含 `sessionid`、`sessionid_ss`、`ttwid`、`passport_csrf_token` 的整段；
4. 粘贴后点「验证并保存」。

**必须贴整段，不能只贴 sessionid。** 豆包会校验浏览器指纹，只有 sessionid 时更容易触发 `710022004`。

### 登录态失效怎么办

账号卡片会显示「登录态失效」并标红。豆包的账号信息接口用 `error_code: 13` 表示会话过期，中继会把它和「网络问题」区分开：

- **登录态失效**：回到调试浏览器重新登录，再点「从浏览器导入」覆盖原账号。
- **上游超时/连不上**：网络问题，重试即可，不用重新登录。

---

## 客户端接入

在「API 接入」页创建 API Key，立即复制（只显示一次）。

| 客户端配置 | 值 |
| --- | --- |
| Base URL | `http://服务器内网IP:8317/v1` |
| API Key | 管理页创建的密钥，**不是**管理密码 |
| Model | `doubao`（对话）、`Seedream 4.5`（生图）、`Seedance 2.0 Mini`（视频），或你设置的别名 |

```sh
# 对话
curl http://192.168.1.10:8317/v1/chat/completions \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"doubao","messages":[{"role":"user","content":"用三句话介绍豆包"}]}'

# 生图
curl http://192.168.1.10:8317/v1/images/generations \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"Seedream 4.5","prompt":"一只戴墨镜的橘猫，赛博朋克霓虹","ratio":"16:9"}'

# 视频（阻塞等待成片，默认最多 15 分钟）
curl http://192.168.1.10:8317/v1/videos/generations \
  -H "Authorization: Bearer YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"Seedance 2.0 Mini","prompt":"橘猫在雨夜霓虹街道奔跑","duration":5,"ratio":"9:16"}'
```

---

## 管理控制台

四个页面各有独立地址，可直接收藏；未登录时任何地址都显示登录框，登录后回到该地址。

| 页面 | 地址 | 内容 |
| --- | --- | --- |
| 账号 | `/`（也可 `/accounts`） | 调度面板、账号卡片、登录态验证、Cookie 导入 |
| 试生成 | `/studio` | 在本机验证文生图 / 文生视频 / 对话 |
| API 接入 | `/keys`（也可 `/access`） | Base URL、密钥创建与撤销 |
| 使用记录 | `/usage` | 最近 500 次请求 |

登录后控制台约每 **15 秒**刷新一次概览、账号状态与使用记录。切到后台或退出登录会暂停，切回页面立即补一次。正在输入的表单、已展开的「更多操作」、新创建的密钥都不会被自动刷新冲掉。

---

## HTTP API

除 `/v1/models` 外均为 `POST`，都需要 `Authorization: Bearer <API Key>`。

### `GET /v1/models`

返回固定清单中未被隐藏的模型；设置了别名时 `id` 显示别名。

### `POST /v1/chat/completions`

| 字段 | 说明 |
| --- | --- |
| `messages` | 必填。多轮消息会按 `<|im_start|>` 角色标记合并成一次补全 |
| `stream` | 可选。中继先取回完整回答再分片下发，因此失败时客户端不会收到半截回答 |

### `POST /v1/images/generations`

| 字段 | 说明 |
| --- | --- |
| `prompt` | 必填 |
| `model` | 默认 `Seedream 4.5` |
| `ratio` / `aspect_ratio` / `size` | 比例；`1024x1024`、`1792x1024`、`1024x1792` 会换算成 `1:1`、`16:9`、`9:16` |
| `style` | 非「默认」时追加到提示词 |
| `image` / `images` / `reference_images` | 参考图，接受 data URI、http(s) URL 或裸 base64，最多 6 张 |

响应同时给出 `data[].url`（OpenAI 形状）与 `images[]`（本项目的简化形状）。

### `POST /v1/videos/generations`

| 字段 | 说明 |
| --- | --- |
| `prompt` | 必填 |
| `model` | 默认 `Seedance 2.0 Mini` |
| `duration` / `seconds` | 夹到 4–15 秒 |
| `ratio` / `aspect_ratio` | 比例 |

提交后中继轮询豆包异步任务，**拿到下载地址才返回 200**。上游明确失败（例如「出了点问题」「疑似包含侵权」）会返回错误而不是伪装成「处理中」——这一点是参考项目踩过的坑：给客户端返回空的「成功」会让它存下一条空白成片。

---

## 环境变量

必填两项之外都有默认值。

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `RELAY_ADMIN_PASSWORD` | — | **必填**。管理页密码 |
| `RELAY_MASTER_KEY` | — | **必填**。32 字节标准 Base64，加密主密钥 |
| `RELAY_LISTEN` | `0.0.0.0:8317` | 监听地址；容器内固定 8317 |
| `PORT` | `8317` | 仅用于 `healthcheck` 子命令拼接地址 |
| `RELAY_DATA_DIR` | `data` | `state.enc` 所在目录 |
| `RELAY_ACCOUNT_MODE` | `failover` | 默认调度；管理页切换后以保存值为准 |
| `RELAY_MAX_CONCURRENT` | `2` | 单账号并发上限，1–8 |
| `RELAY_ACCOUNT_QUEUE_MS` | `30000` | 池满时排队等待上限 |
| `RELAY_ACCOUNT_MIN_INTERVAL_MS` | `0` | 同账号最小请求间隔 |
| `RELAY_UPSTREAM_TIMEOUT_SEC` | `300` | 对话上游超时 |
| `RELAY_IMAGE_TIMEOUT_SEC` | `300` | 生图流水线超时 |
| `RELAY_VIDEO_TIMEOUT_SEC` | `900` | 视频提交 + 轮询总预算 |
| `RELAY_SECURE_COOKIE` | `false` | 经 HTTPS 反代时设为 `true` |
| `DOUBAO_CDP_URL` | 空 | 见下节 |
| `DOUBAO_UPSTREAM` | `https://www.doubao.com` | 仅用于联调与测试 |
| `TZ` | `Asia/Shanghai` | 日志与时间显示 |

---

## 风控与 CDP

豆包对「非浏览器」请求打分很低，典型症状是 `710022004` 或 `shark_admin`。参考项目的主要结论是：**让请求带上真实浏览器会话**比在服务端拼 HTTP 效果好得多。

`DOUBAO_CDP_URL` 在本项目里承担**两件事**：

1. **登录**（已实现）：从调试浏览器一键读取完整 Cookie，见上一节。
2. **调用**：HTTP 链路已按浏览器行为构造（19 位设备号、`samantha_web=1`、CSRF 头、浏览器 UA 与 `agw-js-conv`），并携带完整 Cookie。

> **状态说明：** 调用仍然走服务端 HTTP，**没有**在页面内 `fetch` 的 CDP 传输层。若在完整登录态下仍频繁触发 shark，需要补这一层——参考项目的 Playwright 实现是现成参考。不要把「配了 CDP」理解成「请求已经从浏览器发出」。

---

## 安全边界

- **单实例**：一份 `state.enc` 只允许一个进程使用；两个实例同时写入会互相覆盖。
- **加密落盘**：账号 Cookie 用 AES-256-GCM 加密，密钥来自 `RELAY_MASTER_KEY`；换密钥或丢失密钥等于丢账号。
- **凭据不回显**：管理页只显示 Cookie 条数与 sessionid 尾号，任何接口都不会返回完整 Cookie。
- **管理面与会话面隔离**：`/admin/*` 只认管理密码签发的 Cookie；`/v1/*` 只认 API Key。两者不能互相替代。
- **CSRF**：所有写操作要求 JSON Content-Type，并校验 `Origin` 与 Host 一致。
- **控制台 CSP**：`default-src 'self'`，不允许内联脚本与外部资源。
- **无 CORS**：代理持有凭据，因此不开放跨域读取。

---

## 已知限制

这一节只写当前真实状态，不承诺未验证的能力。

- **未用真实账号跑通全链路。** 本仓库的协议实现来自参考项目的源码与实测结论，自动化测试全部使用本地假上游（见下一节）。**从浏览器导入**这条路径已用 DevTools 协议夹具验证过连接、读 Cookie 与去重导入，但没有对真实的已登录豆包浏览器操作过；账号信息接口的重定向与 `error_code: 13` 语义是对真实 `www.doubao.com` 探测确认的。
- **CDP 只用于登录，不用于调用。** `DOUBAO_CDP_URL` 已能一键导入 Cookie，但上游请求仍走服务端 HTTP，没有页面内 `fetch` 传输层。
- **参考图依赖豆包 ImageX。** 上传链路（`prepare_upload` → `ApplyImageUpload` → TOS → `CommitImageUpload`）按参考项目实现，但没有对它做过真实调用验证；失败时该张参考图会被静默跳过（与参考项目一致）。
- **参考图不做回放。** 中继不保存你上传的参考图，管理页也无法回看。
- **视频可能超时。** 长任务在上游排队超过 `RELAY_VIDEO_TIMEOUT_SEC` 会返回失败，需要到豆包网页端取片。
- **取消不退款。** 客户端断开会让 HTTP 请求返回，但上游任务可能已经提交并消耗额度。
- **对话没有温度 / 工具调用 / 严格 JSON Schema。** 豆包网页版接口不支持这些参数；传了会被忽略。
- **固定模型清单。** 上游新增模型需要更新 [`models.go`](models.go) 后重新构建。
- **使用记录不存提示词。** 只保留元数据，避免把用户内容落盘。

---

## 开发与测试

```sh
export PATH=/path/to/go/bin:$PATH
go build ./...
go vet ./...
go test -race ./...
node --check web/app.js
```

测试全部使用 `httptest` 假上游，不访问 doubao.com，不需要账号。

| 测试 | 覆盖 |
| --- | --- |
| `TestEncryptedPersistence` | AES-GCM 恢复、无明文凭据、错密钥与篡改均失败关闭 |
| `TestAccountLifecycle` | 重命名、优先级、耗尽恢复、启停、删除 |
| `TestAuthSeparationAndCSRF` | 管理密码 ≠ API Key、Origin 校验、JSON 强制 |
| `TestKeyLifecycle` | 创建只回显一次、状态列表不含完整密钥、停用与删除 |
| `TestSSEParsing` / `TestDetectBlocked` | 双层转义 SSE、事件终止、风控与额度识别 |
| `TestChatCompletionProtocol` | 上游路径、Cookie 与 CSRF 头、查询串、多轮合并 |
| `TestChatStreamingShape` | OpenAI 分片与 `[DONE]` 终止 |
| `TestImageGenerationProtocol` / `TestImageURLShapes` | 2009 载荷、2010/2074 两种出图结构、去重 |
| `TestVideoGenerationPollsAsyncTask` | 任务号提取、异步轮询、成片返回 |
| `TestVideoHardFailureIsNotSuccess` | 上游明确失败不伪装成「处理中」 |
| `TestPoolFailoverOnRateLimit` / `TestPoolQuotaMarksExhausted` | 限流冷却 vs 额度耗尽两种处置 |
| `TestPoolBalanceRotates` | 负载均衡轮转 |
| `TestNoAccountReturns503` | 空池返回 `no_enabled_account` |
| `TestNormalizeSessionAndCookie` | 粘贴整段 Cookie / 裸 sessionid 的整形 |
| `TestModelCatalogueAndAlias` / `TestRatioFromSize` | 目录、别名解析、尺寸换算 |
| `TestConsoleAssetsServed` | 五个页面路径、CSP、资源非占位 |

---

## 验证状态

本仓库的每一项验证（含未执行项）记录在 [VALIDATION.md](VALIDATION.md) 里。摘要：

- **已通过**：`gofmt`、`go vet`、`go test -race`（22 项，无数据竞争）、5 个平台的交叉编译、Chrome 实测四个页面与试生成流程（0 控制台错误）。
- **未验证**：`docker build` / `docker compose up`（本机无 Docker daemon）、真实豆包账号、参考图 ImageX 上传、CDP 传输。

---

## 致谢与许可

- 上游协议、登录态用法与风控结论来自 [linyf-B/doubao-relay](https://github.com/linyf-B/doubao-relay)（含其 `doubao-free-api` 参考实现）。
- 部署形态、控制台组织方式与加密状态存储来自 [re-proxy/trae-relay-web](https://github.com/re-proxy/trae-relay-web)。
- 豆包、Seedream、Seedance 是其各自权利人的商标。本项目与字节跳动无关联，也未获其认可。
