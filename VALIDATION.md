# 验证记录

本文件只记录**实际执行过**的验证，以及**没有执行**的项目。上游调用全部使用本地假上游（`httptest` 与一个手工 Python mock），没有访问 doubao.com，也没有使用任何真实豆包账号。

## 环境

| 项目 | 值 |
| --- | --- |
| 主机 | macOS 14（darwin/arm64） |
| Go | 1.25.3 darwin/arm64（官方发行包，解压到临时目录使用） |
| 浏览器 | Google Chrome，通过 `playwright-core` 驱动，headless（仅用于驱动管理页做前端验证） |
| Docker | 通过 **colima** 启动 daemon（Server 29.5.2 linux/arm64），镜像已真实构建并运行 |
| 镜像体积 | **26.4MB**（纯 Go 二进制 + ca-certificates + tzdata，无浏览器） |

## 已执行并通过

| 项目 | 结果 |
| --- | --- |
| `gofmt -l .` | 无输出（全部已格式化） |
| `go vet ./...` | 通过 |
| `go test -race ./...` | **43 项全部通过，无数据竞争** |
| `node --check web/app.js` | 通过 |
| `node --check web/auto-refresh.js` | 通过 |
| 交叉编译 | `darwin/arm64`、`darwin/amd64`、`linux/amd64`、`linux/arm64`、`windows/amd64` 均构建成功（`CGO_ENABLED=0`） |
| `go:embed` 资源 | 二进制内确认包含 `web/app.js`、`web/style.css` 等前端内容 |
| `compose.yaml` / `publish.yml` | 用 YAML 解析器读取通过，服务、端口映射、卷、环境变量键均符合预期 |

## 43 项测试

1. `TestEncryptedPersistence`：AES-GCM 恢复；明文凭据不出现在 `state.enc`；错误主密钥与篡改文件均失败关闭。
2. `TestAccountLifecycle`：重命名、置顶、上下移、耗尽恢复、启停、删除。
3. `TestAuthSeparationAndCSRF`：管理密码不能调 `/v1`，API Key 不能调 `/admin`；非 JSON 写操作 415；外站 Origin 403；同站 Origin 通过。
4. `TestKeyLifecycle`：创建只回显一次密钥；`/admin/state` 不含完整密钥；停用后失效；删除后失效。
5. `TestSSEParsing`：双层转义 SSE、`conversation_id` 提取、`2003` 终止帧识别。
6. `TestDetectBlocked`：`710022004` → 限流；额度文案 → 耗尽；正常帧不误报。
7. `TestChatCompletionProtocol`：上游路径、Cookie 与 `x-tt-passport-csrf-token`、查询串 `aid/samantha_web`、多轮合并为单条带角色标记的提示词。
8. `TestChatStreamingShape`：`chat.completion.chunk` 分片与 `data: [DONE]` 终止。
9. `TestImageGenerationProtocol`：`content_type=2009` 载荷、`model`/`ratio` 落到上游、参考图字段、出图去重。
10. `TestImageURLShapes`：`2010` 与 `2074` 两种出图结构，同 key 重复图片折叠。
11. `TestVideoGenerationPollsAsyncTask`：任务号提取、异步轮询、成片 url 返回。
12. `TestVideoHardFailureIsNotSuccess`：上游明确失败返回错误码，不伪装成「处理中」。
13. `TestPoolFailoverOnRateLimit`：限流后换号成功，原账号进入冷却而非标记耗尽。
14. `TestPoolQuotaMarksExhausted`：额度耗尽返回 429 并标记账号。
15. `TestNoAccountReturns503`：空池返回 `no_enabled_account`。
16. `TestPoolBalanceRotates`：负载均衡 2 个账号 4 次请求各 2 次。
17. `TestNormalizeSessionAndCookie`：裸 sessionid、整段 Cookie、`Bearer` 前缀整形。
18. `TestModelCatalogueAndAlias`：目录包含三种默认模型、隐藏后消失、别名可反查。
19. `TestRatioFromSize`：`size` → `ratio` 换算与无法识别时回退。
20. `TestConsoleAssetsServed`：五个页面路径与三个静态资源，CSP 含媒体放行指令。
21. `TestHealthcheckPortResolution`：`RELAY_LISTEN` 覆盖端口时健康检查端口一致。
22. `TestKeygenOutputShape`：`keygen` 输出是单个不含空白的 32 字节 Base64。
23. `TestProbeAccountRequestsTrailingSlashPath`：校验请求直接用带尾斜杠路径，不依赖重定向。
24. `TestHTTPClientFollowsSameHostRedirect`：同主机重定向被跟随且 307 保留 POST。
25. `TestProbeAccountDetectsExpiredSession`：HTTP 200 + `error_code:13` 识别为过期。
26. `TestProbeAccountRejectsCrossHostRedirect`：跨主机重定向按失效处理且不跟随。
27. `TestCDPImportReadsCookieJar`：真实 WebSocket 握手 + `Storage.getCookies`，只保留 doubao 域。
28. `TestCDPFallsBackToNetworkCookies`：`Storage` 失败时回退 `Network.getCookies`。
29. `TestProbeCDPStates` / `TestProbeCDPReportsLogin`：未配置/连不上/未登录/已登录四态。
30. `TestQRLoginParsesRealPayload`：解码线上录制的 `get_qrcode` 响应；图片是合法 PNG data URI。
31. `TestQRLoginExposesNoToken`：管理页拿到的状态里**不含**二维码 token。
32. `TestQRLoginPollsThroughScannedToConfirmed`：`new` → `scanned` → `confirmed` 三态推进；确认后跟随 `redirect_url` 取到 `sessionid` 等 ≥2 条 Cookie。
33. `TestQRLoginPollPresentsCSRFToken`：连续轮询 3 次，图片**不换**（`get_qrcode` 只被调 1 次）——漏掉 CSRF 头就会挂这条。
34. `TestQRLoginCSTokenFallsBackToDefaultCookie`：只有 `passport_csrf_token_default` 时也能取到。
35. `TestQRLoginRotatesOnExpiredToken`：上游返回 2035 时不报错，自动换一张新码。
36. `TestQRLoginRotatesOnAgeingOutInsideTTL`：超过本地 TTL 时直接换码，不再白跑一次轮询。
37. `TestQRLoginReportsUpstreamFailure`：上游拒绝时把上游原因（如「非法应用」）带出来。
38. `TestQRLoginImportRequiresConfirmation`：未确认扫码就导入会被拒绝。
39. `TestQRLoginSessionIdleExpires`：放弃的登录会话会被回收。
40. `TestSessionIDFromHeader`：从 Cookie 头里提取 sessionid，缺省返回空。
41. `TestSetBrowserHeadersMatchPassportExpectations`：passport 需要的 Referer/Origin/UA 齐全。
42. `TestDecodeQRImageRejectsNonDataURI`：非 data URI 明确报错，编码往返正确。
43. `TestCDPImportReadsCookieJar` 等 4 项：`DOUBAO_CDP_URL` 可选路径的 CDP 行为保持可用。

## 登录重做：从容器内浏览器到纯接口扫码

这一节记录登录方案的两次返工，以及为什么最后停在「不跑浏览器」。

### 第一版：手动复制 Cookie（已废弃）

默认部署是 Docker，第一次实现把「打开 DevTools 复制 Cookie」当主路径。这个方向在容器场景下等于要求运维在本地装浏览器、翻开发者工具，不可接受。

### 第二版：容器内 Chromium + 画面投屏（已废弃）

改成在容器里跑 headless Chromium，把画面投到管理页，点画面里的「扫码登录」。功能上是成立的：

| 检查 | 结果 |
| --- | --- |
| Alpine 仓库有 Chromium | 有，`142.0.7444.59` |
| 容器内 Chromium 能启动 CDP | 能，`/json/version` 正常 |
| 容器内能打开豆包 | 能，标题 `豆包 - 字节跳动旗下 AI 智能助手` |
| 窄视口下没有扫码入口 | 确认，需 1280 宽才有 |
| CDP 截图 | 可用，JPEG 约 40–55KB |
| CDP 点击转发 | 可用，点击后中心亮度 254.7 → 203.1 |

但代价是镜像 **884MB**、需要 `shm_size: 1gb`、每次登录常驻一个浏览器进程。对一个「静态二进制 + 一个页面」的小服务来说太重，最终整体删除（`browser.go`、`browser_test.go`、五个 `/admin/login-browser/*` 路由、投屏前端全部移除）。

### 第三版：直接调用 passport 扫码接口（当前实现）

顺着「浏览器到底做了什么」去查，发现它的作用只有两个：调接口拿二维码图片、把图片显示出来。于是中继直接调接口。

对着线上豆包实测（`aid=497858`，桌面 Chrome UA + `Referer: https://www.doubao.com/chat/`）：

| 检查 | 结果 |
| --- | --- |
| `GET /passport/web/get_qrcode/?aid=497858&next=…` | 返回 PNG data URI + `token` + `expire_time`（约 60s） |
| 二维码不是占位图 | `file` 确认 PNG 512×512；像素分析定位图案比例为标准 1:1:3:1:1 |
| `GET /passport/web/check_qrconnect/…&token=` | `{"status":"new"}` |
| 不带 `x-tt-passport-csrf-token` 轮询 | `{"error_code":2035,"description":"非法请求"}` |
| 带上 CSRF 头轮询 | `{"error_code":0,"status":"new"}` |
| 缺 `next` 参数 | `error_code:3` 缺少参数 |
| 缺少 `aid` | `error_code:22` 非法应用 |
| 真正过期的 token | `error_code:2035` 非法请求，不返回新码 |
| 未知/伪造 token | `error_code:0` + 重新下发一份二维码（自动续期） |

**踩到的坑**：`2035` 同时表示「CSRF 缺失」和「token 过期」，两者无法从响应区分。第一版实现没有带 CSRF 头，结果每次轮询都被判成过期 → 每次都换一张新二维码 → 页面上倒计时永远停在 55 秒、二维码永远扫不上。这个 bug 是在真实容器里连轮询三次、发现 `expires_in` 不下降才暴露的，随后补上 CSRF 头并加了回归测试 `TestQRLoginPollPresentsCSRFToken`（假上游在没有 CSRF 头时同样返回 2035，因此漏掉就会挂测试）。

### 真实 Docker 镜像验证

镜像 `doubao-relay-web:qr`（26.4MB，无浏览器）：

| 检查 | 结果 |
| --- | --- |
| 镜像体积 | **26.4MB**（改造前 884MB） |
| 容器启动 / 登录 | `{"ok":true}` |
| `POST /admin/qr/start` | 200，`running=true status=new expires_in=55`，返回真实 PNG data URI |
| 二维码解码 | 512×512 RGB，2657 字节，定位图案 run 为 `1:1:3:1:1` |
| 连续 4 次轮询（间隔 2s） | 图片 hash **始终不变**，`expires_in` 55→52→50→48 正常递减 |
| 等待 50s 后再轮询 | 图片 hash 变化（自动换新），`status=new`，无报错 |
| 前端接入 | Playwright 驱动真实 Chrome：二维码 `<img>` 可见、`src` 为 data URI、220×220 渲染、无 console 错误 |
| 截图校验 | 裁出二维码区域，暗像素占比 51%，行 run 为 `1:1:3:1:1` |

### 顺带修掉的两个上游缺陷

1. **账号校验被 307 挡住**：`POST /passport/account/info/v2` 在真实上游 307 到带尾斜杠的同一路径，而客户端原来不跟随重定向，导致每次校验都判「登录态失效」。改为直接请求带尾斜杠的路径，并且只跟随同主机同协议重定向。
2. **过期会话是 HTTP 200**：上游用 `{"data":{"error_code":13}}` 表示过期，原来只看状态码会误判。现在解析 `error_code` 并标记 `expired`。

### 仍然没有验证的部分

`scanned` / `confirmed` 两个状态以及确认后拿到的 `sessionid`，都需要真人用手机扫一次才会出现，我无法自己产生。这段的落地逻辑按 passport 标准行为实现，并在 `qrlogin_test.go` 里用录制的响应验证（扫码后跟随 `redirect_url` 取 Cookie、要求 `sessionid` + ≥2 条 Cookie）。**真机扫码这一步需要你自己走一遍确认。**

## 端到端接口实测（假上游）

| 请求 | 结果 |
| --- | --- |
| `POST /v1/chat/completions` | 200，`choices[0].message.content` 为上游文本 |
| 同上 `stream:true` | 200，`text/event-stream`，末帧 `data: [DONE]` |
| `POST /v1/images/generations` | 200，`data[].url` 与 `images[]` 各一张且不重复 |
| `POST /v1/videos/generations` | 200，轮询后 `status=completed`，含 `provider_task_id` |
| `GET /v1/models` | 200，列出 8 个模型 |
| 无 API Key | 401 `invalid_api_key` |
| 空账号池 | 503 `no_enabled_account` |
| 空 `messages` | 400 `missing_messages` |
| `/`、`/accounts`、`/studio`、`/keys`、`/access`、`/usage`、`/favicon.svg` | 均 200 |

## 未执行

| 项目 | 原因 / 现状 |
| --- | --- |
| `docker compose up` | 用 `docker run` 等价参数验证过；compose 文件本身已用 YAML 解析器校验，未执行 `docker compose up` |
| 真实豆包账号 | 没有登录、没有读取宿主凭据、没有发起消耗额度的请求 |
| 参考图上传（ImageX/TOS） | 需要真实登录态才能拿到上传凭证；本机未验证 |
| 真人扫码登录 | 需要你的豆包 App；自动化只能验证到「浏览器就绪 + 截图 + 点击 + 识别 sessionid + 落库」 |
| 宿主机浏览器直连（`DOUBAO_CDP_URL`） | 保留为原生部署的可选路径，Docker 下不推荐 |
| CDP 调用传输 | 只实现了「登录读取 Cookie」，上游调用仍走服务端 HTTP |
| 上游协议真实性 | 依据参考项目源码与其实测结论实现，**未经真实上游对话验证** |

## 实测中发现并修复的问题

| 问题 | 处置 |
| --- | --- |
| `relay keygen` 输出到 stderr，`$(...)` 拿到空值，文档流程会直接失败 | 改为 `fmt.Println` 输出到 stdout |
| `relay healthcheck` 只认 `PORT`，`RELAY_LISTEN` 改端口后误报不健康 | 改为从 `RELAY_LISTEN` 解析端口并加回归测试 |
| CSP `default-src 'self'` 拦截豆包 CDN 的图片与视频，试生成预览空白 | 放行 `img-src`/`media-src` 的 `https:`，并加断言 |
| 试生成模型下拉框取 `m.ID` 但 JSON 是 `id`，选项值为 `undefined` | 改为 `m.id`；比例/时长改为读取具名控件 |
| 未登录首屏请求 `/admin/state` 在浏览器留下 401 错误 | 新增 `/admin/ping`，首屏先探测会话 |
| 视频成功响应里的 `message` 仍是「仍在生成」 | 改用提交阶段的消息 |
| 测试用修改 `Upstream.base` 的方式复跑请求，与后台 goroutine 竞争（`-race` 抓到） | 改为检查假上游已记录的请求 |
| 账号校验请求被 307 挡住，登录态永远判失效（**「用不了」的直接原因**） | 改用带尾斜杠路径，并只跟随同主机重定向；4 项测试覆盖 |
| 过期会话（HTTP 200 + `error_code:13`）被当成解析失败 | 解析 `error_code` 并标记 `expired` |
| 登录只能手动翻 DevTools 复制 Cookie | 改为容器内浏览器 + 管理页内嵌画面，扫码登录；手动方式降级为备用 |
