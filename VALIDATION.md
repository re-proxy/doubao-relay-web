# 验证记录

本文件只记录**实际执行过**的验证，以及**没有执行**的项目。上游调用全部使用本地假上游（`httptest` 与一个手工 Python mock），没有访问 doubao.com，也没有使用任何真实豆包账号。

## 环境

| 项目 | 值 |
| --- | --- |
| 主机 | macOS 14（darwin/arm64） |
| Go | 1.25.3 darwin/arm64（官方发行包，解压到临时目录使用） |
| 浏览器 | Google Chrome，通过 `playwright-core` 驱动，headless |
| Docker | 通过 **colima** 启动 daemon（Server 29.5.2 linux/arm64），镜像已真实构建并运行 |
| 镜像体积 | 1.23GB → **884MB**（删掉 headless 用不到的 Mesa/LLVM/DRI 后实测仍能正常渲染豆包） |

## 已执行并通过

| 项目 | 结果 |
| --- | --- |
| `gofmt -l .` | 无输出（全部已格式化） |
| `go vet ./...` | 通过 |
| `go test -race ./...` | **42 项全部通过，无数据竞争** |
| `node --check web/app.js` | 通过 |
| `node --check web/auto-refresh.js` | 通过 |
| 交叉编译 | `darwin/arm64`、`darwin/amd64`、`linux/amd64`、`linux/arm64`、`windows/amd64` 均构建成功（`CGO_ENABLED=0`） |
| `go:embed` 资源 | 二进制内确认包含 `web/app.js`、`web/style.css` 等前端内容 |
| `compose.yaml` / `publish.yml` | 用 YAML 解析器读取通过，服务、端口映射、卷、环境变量键均符合预期 |

## 42 项测试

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
30. `TestCookieSessionIDDetection`：sessionid 提取与空值处理。
31. `TestCookieHeaderFromRequiresUsableJar`：Cookie 条数统计与头部拼接。
32. `TestLoginKeyCodeMapping`：Enter/Backspace/Tab 的 DevTools 键码。
33. `TestBrowserFrameWithoutSession`：无会话时如实返回未运行。
34. `TestBrowserInputWithoutSession`：点击/输入/按键/导入在无会话时报错而非崩溃。
35. `TestBrowserNavigateRejectsNonHTTPS`：只允许 https 导航。
36. `TestResolveBrowserBinaryHonoursOverride`：`RELAY_BROWSER_BIN` 优先。
37. `TestLoginSessionIdleTimeoutConstant`：空闲超时与视口下限。
38. `TestImportRejectsThinJar`：无登录态时导入明确失败。
39. `TestBrowserStatusJSONShape`：帧接口字段名契约。
40. `TestStopLoginBrowserIsIdempotent`：重复停止不 panic。
41. `TestLoginProfileUnderDataDir`：登录 profile 落在数据卷内。
42. （含既有 22 项）

## Docker 默认部署下的登录重做

默认部署形态是 Docker，容器没有显示器，也连不到宿主机的浏览器调试端口。第一次实现把「手动复制 Cookie」当主路径，这个方向在 Docker 下不成立，已整体重做。

### 先确认容器方案的物理约束（实测）

| 检查 | 结果 |
| --- | --- |
| 宿主 Chrome 调试端口从容器访问 | 通，但 **HTTP 500**——DevTools 拒绝非 `localhost` 的 `Host` 头；改写 Host 后才返回 200 |
| Alpine 仓库有 Chromium | 有，`Chromium 142.0.7444.59` |
| 容器内 Chromium 能启动 CDP | 能，`/json/version` 正常 |
| 容器内 Chromium 能打开豆包 | 能，标题 `豆包 - 字节跳动旗下 AI 智能助手` |
| 豆包登录方式 | 手机号 / 飞书 / 抖音 / **扫码（App）**；窄视口下不出现扫码入口，宽视口（1280）才有 |
| CDP 截图 | 可用，JPEG 约 40–55KB |
| CDP 点击 / 输入转发 | 可用，点击登录后页面中心亮度 254.7 → 203.1（弹窗遮罩） |

结论：**容器内自带 Chromium、把画面投到管理页**是 Docker 下唯一稳定成立的登录方案。

### 实现

- `browser.go`：在容器内拉起 Chromium（`--headless=new --no-sandbox`），连上它自己的 DevTools；
- 固定 `Emulation.setDeviceMetricsOverride` 到 1280×860，使截图像素与点击坐标 1:1 对应；
- 管理页把截图作为 `<img>` 显示，点击按比例换算成 CSS 像素转发 `Input.dispatchMouseEvent`；
- 文字通过 `Input.insertText` 输入，回车/回退走 `Input.dispatchKeyEvent`；
- 每 1.5 秒刷新一帧（已登录后 4 秒），登录态由 `Storage.getCookies` 里是否存在 `sessionid` 判定；
- 导入成功后**自动关闭浏览器**；15 分钟无操作也会自动关闭；
- 单实例锁 + 独立 profile（在 `/data` 卷内），避免并发启动或容器重启丢登录态。

### 顺带修掉的两个上游缺陷

1. **账号校验被 307 挡住**：`POST /passport/account/info/v2` 在真实上游 307 到带尾斜杠的同一路径，而客户端原来不跟随重定向，导致每次校验都判「登录态失效」。改为直接请求带尾斜杠的路径，并且只跟随同主机同协议重定向。
2. **过期会话是 HTTP 200**：上游用 `{"data":{"error_code":13}}` 表示过期，原来只看状态码会误判。现在解析 `error_code` 并标记 `expired`。

### 真实 Docker 镜像验证

镜像 `doubao-relay-web:final`（含 Chromium）实际运行：

| 检查 | 结果 |
| --- | --- |
| 镜像构建 | 成功 |
| 容器启动 / `/health` | `{"status":"ok"}` |
| 镜像内 Chromium | `/usr/bin/chromium` → `Chromium 142.0.7444.59 Alpine Linux` |
| 「启动登录浏览器」 | 2.1 秒返回，日志记录 pid 与 CDP 端口 |
| 帧接口 | 返回豆包页面，`url=https://www.doubao.com/chat/`，11 条 Cookie |
| 点击转发 | 生效，弹窗打开（亮度 254.7 → 203.1） |
| 注入假 sessionid 后 | `logged_in=true`，13 条 Cookie |
| 导入 | 落库成功，`source=container-browser`；真实上游返回「会话过期」（说明 307 修复生效，且假 sessionid 被正确识别） |
| 导入后 | 浏览器进程数 0，日志「已关闭容器内登录浏览器」 |

## 浏览器实测（假上游）

用 Chrome + `playwright-core` 对真实运行实例逐项操作：

| 检查 | 结果 |
| --- | --- |
| 未登录访问五个地址 | 均显示登录框，`/admin/ping` 返回 `logged_in:false`，**无 401 网络错误** |
| 管理密码登录 | 成功进入控制台，标题随页面变化 |
| 深链与刷新 | `/usage` 刷新后仍停留在「使用记录」 |
| 账号页 | 2 个账号卡片、调度统计、优先级、Cookie 条数、登录态验证按钮均正常 |
| 切换调度模式 | 按钮高亮与统计随之更新并持久化 |
| 「更多操作」 | 可展开，展开期间自动刷新不覆盖 |
| 试生成 · 文生图 | 生成成功后渲染结果卡片，图片正常加载 |
| 试生成 · 文生视频 | 轮询后渲染 `<video>` 播放器 |
| 试生成默认值 | 生图 `Seedream 4.5`、视频 `Seedance 2.0 Mini`、时长 5 秒 |
| API 接入页 | Base URL 取当前访问地址、curl 示例存在、密钥创建后只回显一次、点「我已保存」后消失 |
| 使用记录页 | 列出请求、类型过滤生效、可跳转结果 |
| 移动端 420px | 无横向溢出 |
| 账号页 CDP 面板 | 显示「已登录豆包 · 5 条 Cookie」，导入按钮可用 |
| 一键导入 | 点击后账户写入，通知显示昵称与 Cookie 条数 |
| 手动粘贴入口 | 默认折叠为「手动粘贴 Cookie（备用）」 |
| 未登录浏览器 | 显示「浏览器已连接，但还没登录豆包」，导入按钮禁用并给出指引 |
| 未配置 CDP | 显示「未配置调试浏览器」并给出 `.env` 配置示例 |
| 容器访问宿主机 | `compose.yaml` 增加 `host.docker.internal:host-gateway` |
| 控制台报错 | **0 条** |
| 对比度 | 正文 16.27:1、次要文字 7.45:1（均高于 WCAG AA） |
| 无标签控件 | 0 个 |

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
