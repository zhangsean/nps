# NPS

[README](https://github.com/zhangsean/nps/blob/master/README.md)|[中文文档](https://github.com/zhangsean/nps/blob/master/README_zh.md)

# 说明
由于nps已经有二年多的时间没有更新了，存留了不少bug和未完善的功能。

此版本基于 nps 0.26.10的基础上二次开发而来。

***DockerHub***： [NPS](https://hub.docker.com/r/zhangsean/nps) [NPC](https://hub.docker.com/r/zhangsean/npc)

# 交流群
聊天灌水QQ群：770569342,619833483(已满)

# 公益云内网穿透
https://natnps.com/
公益NPS内网穿透服务，长期免费，6M带宽，3条隧道，不限流量，欢迎来嫖，自行注册账号。

# 特价云服务器
国内BGP，游戏开服，虚拟主机 8元/月起、云服务器 15元/月起，游戏云 25元/月起，[专属连接，首月5折](https://www.rainyun.com/MTE4MTAxNA==_)

# 捐赠
![image](image/tip_wx.png)
![image](image/tip_zfb.png)


## 更新日志
- 2026-12-28  v0.27.42
  - **新增**：HTTP 域名代理入站 keep-alive 连接空闲超时 `http_client_idle_timeout_seconds`，默认 **120 秒**，`0` 表示不限制；仅作用于客户端请求之间的空闲期，不影响长请求、流式响应、大文件上传下载与 WebSocket；超时后主动关闭空闲连接，回收长期不关闭的客户端（如异常代理连接池）累积的 TCP 连接/fd，同时 120s 大于常见客户端/代理空闲超时（nginx 75s、Go 90s），尽量减少服务端抢先关闭导致的复用失败。
  - **新增**：HTTP/HTTPS 入口同步设置 `ReadHeaderTimeout` 与 `IdleTimeout`，覆盖建立连接后不发送请求头和未命中域名等未劫持连接的回收；配置项支持在全局参数页面热更新（server 级首包超时需重启生效）。
  - **测试**：新增空闲连接超时关闭、keep-alive 后续请求正常读取、默认值与 HTTP server 超时设置测试。

- 2026-12-21  v0.27.41
  - **修复**：HTTP 上游连接池复用连接写入请求失败（典型错误 `io: write on closed conn`）时返回 502 的问题；将该错误纳入可重试断开判断，复用连接失败后丢弃同目标其余空闲连接并强制下一次尝试新建连接，避免继续命中已关闭的池化连接；幂等请求及未写入任何字节的请求自动重试新连接。
  - **测试**：新增复用连接写入失败重试新连接、丢弃同 key 空闲连接及 `write on closed conn` 可重试判定的回归测试。

- 2026-12-20  v0.27.40
  - **修复**：`nps_mux.NewMux` 不再调用 `(*net.TCPConn).File()` 查询 `SO_RCVBUF`，改用 `syscall.Conn.SyscallConn().Control` 无侵入查询，避免把原 socket 切成 blocking 模式并泄漏 dup fd；该问题会导致 mux `readSession` 阻塞在 `syscall.Read`、`Close` 无法唤醒，客户端重连替换旧连接时持续泄漏 OS 线程、goroutine 和 fd。
  - **修复**：`Mux.Close()` 增加互斥保护，避免并发关闭同一 mux 时重复关闭 channel/阻塞。
  - **测试**：新增 Linux 回归测试校验 `NewMux`/`sysGetSock` 前后原 TCP 连接保持 `O_NONBLOCK`。

- 2026-12-20  v0.27.39
  - **优化**：HTTP 域名代理上游连接池默认探活方式由 `HEAD` 改为 `NONE`，不再向上游发送额外探活请求，兼容任意类型上游服务（含旧版 nps）；仍可通过 `http_upstream_keepalive_probe_method` 显式启用 `HEAD`/`OPTIONS`。
  - **优化**：HTTP 域名代理响应改为完整缓冲后再写回下游（超过 8MiB 自动落临时文件，流式 `text/event-stream` 与协议升级除外），确保分块/分批返回的大 JSON、脚本、样式等完整返回，不再出现半截内容。
  - **修复**：处理过 `HEAD` 请求的上游连接不再放回连接池，避免复用给后续 GET/POST 时被部分旧版上游按 HEAD 语义解析而丢失响应体。
  - **修复**：复用连接在读取上游响应体阶段断开时按幂等规则自动换新连接重试；重试仍失败则返回完整 502 错误页，避免向客户端输出残缺 JSON；访问日志新增 `response_body` 阶段。
  - **测试**：补充分块 JSON 完整缓冲、复用连接响应体截断重试、HEAD 后不复用连接、响应缓冲落临时文件与默认不探活等回归测试。
- 2026-12-20  v0.27.38
  - **优化**：重构 NPS 桥接客户端连接生命周期管理：`bridge.Client` 的 `signal` / `tunnel` / `file` / 版本等字段加锁访问；同一 clientId 重新建立 `signal`、`tunnel` 或 `file` 连接时主动关闭旧连接，避免旧连接成为孤儿后继续响应 mux ping，导致 NPC 进程在线但服务端已丢失客户端注册的假死状态。
  - **修复**：`GetHealthFromClient` 退出清理改为仅在当前 `signal` 仍归属该连接时删除 Client，旧连接清理不会再误删或关闭新重连的客户端；`Bridge.ping` 在连接恢复后重置重试计数；`SendLinkInfo` 发现 tunnel 已关闭时主动清理客户端并促使其重连；新增 signal 连接看门狗，发现连接不再是当前注册连接时自动关闭。
  - **修复**：NPC 客户端支持处理服务端 `RES_CLOSE` 控制帧并主动关闭重连；修复 `WORK_CHAN` 连接失败后直接返回导致主连接在线但 tunnel 为空、永不重连的问题；对客户端 tunnel 读写加锁，并修复 ping 监控 goroutine 无法正常退出的泄漏。
  - **测试**：新增 signal 替换关闭旧连接、旧健康检查清理不删除新客户端、孤儿 signal 看门狗关闭、ping 重试计数恢复、客户端 `RES_CLOSE` 处理及 WORK_CHAN 连接失败自动关闭等回归测试。

- 2026-12-19  v0.27.37
  - **新增**：HTTP 域名代理（host 模式，含 NPS LocalProxy 和 npc 出口）增加上游 TCP/TLS 连接池复用，默认开启；复用连接前按配置发送 `HEAD`/`OPTIONS` 轻量探活请求并设置短响应头超时，探活超时、EOF/RST 或上游返回 `Connection: close` 时自动丢弃旧连接并新建连接，避免 POST 等业务请求复用到被 NAT 静默回收或公网断链的陈旧连接；复用连接在响应头阶段失败时按幂等规则自动换新连接重试（非幂等请求仍受 `response_header_retry_non_idempotent` 控制）。
  - **新增**：`nps.conf` 增加 `http_upstream_keepalive`、`http_upstream_keepalive_idle_timeout_seconds`、`http_upstream_keepalive_max_ttl_seconds`、`http_upstream_keepalive_max_idle_per_target`、`http_upstream_keepalive_probe_method`、`http_upstream_keepalive_probe_path`、`http_upstream_keepalive_probe_timeout_ms` 配置，并支持在全局参数页面热更新；通过连接复用减少上游 TCP/TLS 建连次数、NAT 连接数和 NAT CU 开销。
  - **优化**：HTTP 访问日志新增 `upstream_conn`（`new`/`reused`）、`upstream_pool_event`、`upstream_probe`、`upstream_probe_method`、`upstream_probe_status`、`upstream_probe_ms`、`upstream_probe_error` 字段；探活失败、复用连接失败重试时同步输出运行日志，便于排查连接池命中率、探活耗时和失效重连情况。
  - **修复**：npc HTTP 出口复用同一上游连接处理多个请求时在请求循环外保持统一 `bufio.Reader`，避免复用连接时丢失预读数据。

- 2026-12-19  v0.27.36
  - **新增**：支持 nps 统一接管 HTTPS 证书：配置 `https_just_proxy=false` 与 `https_default_cert_file`/`https_default_key_file` 后，未单独上传证书的域名由 nps 使用全局证书（如通配符证书）终止 TLS；域名单独上传的证书仍优先；证书文件更新后按修改时间和大小自动重载，无需重启；默认证书缺失或非法时自动回退到原有 TLS 透传。
  - **新增**：域名转发目标支持 `http://` / `https://` 前缀，可在同一域名下混合配置 HTTP 与 HTTPS 后端；转发到 `https://` 后端时自动以 TLS 连接并忽略后端证书校验（自签、过期、域名不匹配均可正常访问），目标为 IP 时使用前端域名作为 SNI；本地代理、npc 客户端模式及 WebSocket 代理均支持（远程 npc 需同步升级）。目标健康检查同样支持 `https://` 并忽略证书校验。
  - **新增**：新增 `http_trust_forwarded_proto` 配置（默认 `false`），开启后信任前端 SLB/nginx 传入的 `X-Forwarded-Proto`，用于前端终止 TLS 后以 HTTP 转发到 nps 的场景，使 `Scheme=https` 的域名匹配、访问日志 scheme 及 `AutoHttps` 判断按 HTTPS 处理。
  - **新增**：类似 nginx `proxy_pass` 尾斜杠规则的路径重写：域名目标地址以 `/` 结尾时，转发给后端的路径会去掉命中的 `Location` 前缀并保留查询参数；未以 `/` 结尾则保持原路径透传；HTTP 与 WebSocket 代理均支持（例如 Location 为 `/app/`、目标为 `http://127.0.0.1:8080/` 时，`/app/foo?x=1` 转发为 `/foo?x=1`）。
  - **优化**：转发给后端的请求自动处理 `X-Forwarded-Proto`（HTTP、HTTPS 终止及 WebSocket 代理均生效）：nps 本地 TLS 连接强制设为 `https`，普通 HTTP 请求在缺少该头时按 `http` 补齐，上游 nginx/SLB 已传入的值保持不变，域名 `HeaderChange` 仍可覆盖；用于替代前端 nginx 的 `proxy_set_header X-Forwarded-Proto $scheme`。

- 2026-11-26  v0.27.35
  - **新增**：HTTP 代理（`mode=httpProxy`）和 SOCKS5 代理（`mode=socks5`）隧道支持单独配置代理认证用户名和密码——Web 管理端新增/编辑隧道时可直接填写「代理认证用户名/密码」，客户端配置也可用 `auth_user`/`auth_password`。配置后仅接受该账号；未配置时继续沿用客户端级别的 `basic_username`/`basic_password`，SOCKS5 的 `multi_account` 多账号配置仍可用，优先级为隧道认证 > 多账号 > 客户端认证。
  - **修复**：HTTP 代理认证失败改为返回标准 `407 Proxy Authentication Required`（带 `Proxy-Authenticate`），且先校验认证再回 `200 Connection established`，修复浏览器通过 HTTPS（CONNECT）使用代理时认证不生效的问题；转发请求时不再把 `Proxy-Authorization` 请求头带给目标服务器。

- 2026-11-25  v0.27.34
  - **修复**：文件访问服务（`Mode=file`）存在开放重定向——请求路径以双斜杠开头时（如 `GET //evil.com%2f..`），该路径被原样拼进 `Location` 响应头，客户端按协议相对 URL 直接跳到外部站点，可被用于钓鱼/SSRF。现所有跳转统一经 `sameOriginRedirect()` 规整为单斜杠开头的站内路径，覆盖目录补尾斜杠、`strip_pre` 前缀补尾斜杠，以及 `notice`/`login_error`/`browse_login_error` 三类回跳，query 原样保留。
  - **测试**：新增按真实 HTTP 请求行（裸 TCP，`httptest.Server`）构造两条 POC 的回归用例，修复前返回 `Location: //evil1737891b.com/../`，修复后为 `/`。
  - **升级**：控制台内置 jQuery 3.4.1 → 3.7.1。3.4.1 命中 CVE-2020-11022 / CVE-2020-11023（DOM 操作可将不可信 HTML 当代码执行），医院上线安全扫描会按「存在漏洞的JavaScript库」报中危。已用浏览器实测登录页、仪表盘、各列表页（bootstrap-table）正常。

- 2026-11-14  v0.27.33
  - **修复**：HTTPS 反向代理在 ClientHello 跨多个 TCP 段到达时（现代浏览器 TLS 1.3 后量子密钥交换、OpenSSL 3.x 等大体积 ClientHello）只读取第一段数据，导致 SNI 解析失败、域名匹配不到并直接断开连接，浏览器表现为 `ERR_CONNECTION_CLOSED`；改为按 TLS record 长度完整读取并支持跨 record 重组握手消息，同时增加 10 秒读超时和 64KB 大小上限。

- 2026-11-10  v0.27.32
  - **优化**：客户端 IP 归属地查询改为内置多接口轮询（ip.cn、百度 opendata、太平洋电脑网、ip.sb、ipinfo、ip-api、ipwho.is），单个接口失败或触发限流后自动进入冷却并切换其他接口，避免单一接口被拉黑后归属地完全不可用。
  - **优化**：默认成功缓存由 24 小时延长到 7 天，失败缓存由 60 分钟延长到 6 小时；客户端列表加载不再同步请求第三方接口，改为后台按默认 5 秒最小间隔逐个补齐，避免集中请求触发封禁。
  - **新增**：支持 `ip_location_apis` 自定义多接口列表（逗号分隔，支持 `%s`/`{ip}` 占位符），新增 `ip_location_min_interval_seconds`、`ip_location_api_cooldown_minutes`、`ip_location_max_attempts` 配置项，并兼容旧的 `ip_location_api` 单项配置。
  - **优化**：归属地解析兼容 JSON/HTML 与 GBK/UTF-8 编码，覆盖百度、太平洋电脑网、ip-api 等接口返回格式，并统一去掉省/市后缀。

- 2026-11-09  v0.27.31
  - **新增**：客户端、域名和各类端口隧道列表的后台搜索支持拼音检索，无需中文输入法即可用全拼（`zhangsan`）、拼音首字母（`zs`）或汉字/拼音混合（`z三`）匹配中文备注，客户端归属地同样可按拼音搜索；多音字（如重庆/长沙）按多种读音匹配，拼音输入中途即可过滤，匹配在服务端完成并缓存拼音结果，列表分页与接口行为不变。
  - **优化**：列表搜索框提示文案标注支持拼音（随界面语言切换）。

- 2026-09-18  v0.27.30
  - **修复**：同步 SDK 入口与 `NewRPClient` 的公网 IP 上报参数，恢复 Windows/Linux `npc_sdk` 构建；发布脚本遇到任一构建或上传失败时立即退出，避免再次发布空制品。

- 2026-09-18  v0.27.29
  - **优化**：HTTP 代理最终返回 502/504 时，运行日志增加 `status_code`、`host`、`client_id`、`target`、`phase` 和 `remote_addr`；`remote_addr` 优先记录 `X-Forwarded-For`，缺失时回退到连接来源地址，便于快速区分内网直连与公网 DNS 回退链路。
  - **优化**：HTTP 502/504 错误页面只展示异常 target 和必要状态，不展示可能经过加密隧道或多级代理的客户端地址；来源链路仍保留在运行日志和 access.log 中供后台排查。
  - **优化**：远程 NPC 客户端已断开或无法建立 mux 子连接时，HTTP 502 错误页面显示 `Client is disconnected`，并与普通后端 target 连接失败明确区分。
  - **修复**：目标熔断拨号改用带 generation 的许可令牌回报结果，较早发起的旧拨号即使稍后成功，也不会误关闭新一代已经打开的熔断状态。
  - **优化**：目标熔断状态增加机会式回收，空闲状态默认保留 15 分钟并以 4096 条为软上限；在途拨号、半开探测和仍处于隔离窗口的状态不会被回收。
  - **新增**：管理端增加 `/index/targetmetrics` 只读 JSON 接口，按 target 展示 nps LocalProxy 的熔断状态、在途拨号、成功/失败/超时/快速失败/打开次数及最近错误；远程 npc 指标保留在各 npc 进程内，不包含在此接口中。
  - **优化**：目标连接重试默认增加 1～250ms 随机退避，降低异常后端恢复时的同步重试冲击；`target_connect_retry_interval_ms=0` 可显式关闭。

- 2026-09-04  v0.27.28
  - **优化**：HTTP/HTTPS access.log 将目标熔断快速失败记录为 `error_type=target_fast_fail`，并单独输出 `retry_after_ms`，错误文本保持稳定不再携带动态倒计时，便于日志聚合检索。
  - **优化**：目标连接熔断期间的快速失败不再在普通告警日志里反复输出动态倒计时，只在目标刚被隔离等关键事件记录稳定日志，降低高并发请求命中异常 target 时的日志噪声。
  - **优化**：目标连接熔断失败计数增加 10 秒窗口，只有同一 target 在 10 秒内连续失败 3 次才触发隔离，超过 10 秒的旧失败不再累计，降低偶发网络抖动导致误熔断的概率。
  - **优化**：目标连接熔断从固定等待调整为自适应半开探测，连续失败后 5 秒起步、失败逐步退避并最多隔离 30 秒，窗口到期只放行一个真实探测，成功后立即恢复，兼顾高并发保护和后端恢复后的快速回切。
  - **优化**：目标连接连续失败的短暂隔离策略扩展到 nps LocalProxy 和 npc 出口拨号，覆盖 TCP、HTTP、HTTPS passthrough、SOCKS5 和 UDP 等转发场景，避免任一协议下的单个异常后端拖垮其他正常服务。
  - **优化**：nps LocalProxy 目标被短暂隔离后，HTTP 502 错误页面展示 `Fast fail: retry in x seconds`，便于区分真实拨号失败和熔断快速失败。
  - **修复**：nps LocalProxy 按目标地址记录连续连接失败并短暂隔离异常 target，避免单个后端不可达时大量 `DialTimeout` 和重试占满进程资源，导致其他正常域名转发被连带拖成 502。

- 2026-08-14  v0.27.27
  - **修复**：限速器按令牌桶容量分段消费超大单次读写，避免 HTTP 代理大请求体一次性写入超过默认桶上限后永久等待，导致请求 goroutine 持续持有整包缓冲并推高内存。
  - **修复**：从某个客户端的 TCP 代理列表点击新增时，复用编辑/克隆代理的同一套表单，保持客户端 ID、服务端 IP、端口选择器和字段布局一致。

- 2026-08-03  v0.27.26
  - **修复**：新增或编辑代理时保留页面已回填的客户端 ID，避免初始化本地代理选项时将其清空并在保存时误报客户端不存在。

- 2026-08-01  v0.27.25
  - **修复**：HTTP 代理按标准清理仅适用于相邻连接的 hop-by-hop 请求头，不再将入口代理的 `Connection: close` 传递给上游；同时保留下游关闭语义和 `TE: trailers`，避免 gzip、chunked 响应已返回正文但连接无法正确结束，导致页面和静态资源持续加载。

- 2026-07-27  v0.27.24
  - **修复**：HTTP 代理返回 502 或 504 时生成与状态码一致的错误页面，502 正文显示更明确的 `Bad Upstream` 并附带本轮目标地址，避免响应状态已经是上游错误但页面正文仍显示 `[404] Url not match`，便于快速定位异常后端。

- 2026-07-25  v0.27.23
  - **优化**：后台、登录和注册页面的版权区域同步展示当前 NPS 版本号，版本信息直接跟随服务端版本常量更新。
  - **新增**：全局参数页面提供管理员专属的红色 NPS 重启按钮和危险操作二次确认；系统服务模式交由服务管理器重启，直接运行模式安全替换或重新拉起进程，并在页面中检测新实例恢复。
  - **新增**：Web 管理端“全局参数”页面集成管理员专属的 `nps.conf` 在线编辑器，保存前校验并生成备份；连接超时、目标重试、上游响应超时、权限开关和全局 IP 黑名单可立即热加载。
  - **调整**：全局 IP 黑名单改由 `global_black_ip_list` 配置项保存，旧 `global.json` 数据会自动迁移；配置页面移除独立入口并精简生效说明。
  - **优化**：配置编辑器使用可视区域内的独立滚动，桌面端消除页面外层重复滚动条，左上角直接显示配置文件完整路径；保存按钮和精简后的“热生效配置 / 重启生效配置”说明固定在右侧，编辑长配置时无需滚动页面寻找操作区。
  - **优化**：管理端采用固定应用壳布局，左侧导航保持在视口内，仅右侧核心内容区域滚动。
  - **安全**：端口、协议、证书路径等启动配置仅保存并明确归入“重启生效配置”，避免误报为热更新成功。

- 2026-07-24  v0.27.22
  - **优化**：文件管理上传改为 8 MB 分片传输，展示总进度、单文件进度、速度和预计剩余时间；支持暂停、失败自动重试，以及重新选择同一文件后的断点续传，降低大文件长请求触发 504 的概率。
  - **新增**：文件访问隧道增加 `browse_url` 浏览地址配置，浏览页路径展示对外地址，并为每个文件提供“链接”按钮；复制链接保留中文路径原文。

- 2026-07-21  v0.27.21
  - **修复**：HTTP 代理上游断连时按阶段记录错误，避免异常日志缺少 `phase`。
  - **优化**：上游请求写入断开时自动重试；读取响应头断开默认仅重试 `GET`、`HEAD`、`OPTIONS`，域名转发可单独开启非幂等请求重试。
  - **修复**：编辑或克隆域名隧道时保留原客户端 ID，避免保存表单时客户端 ID 丢失。

- 2026-07-17  v0.27.20
  - **优化**：默认连接参数调整为 `client_connect_timeout_seconds=2`、`target_connect_timeout_seconds=2`、`target_connect_retry_count=2`，缩短单次等待并增加目标连接重试机会。
  - **新增**：`nps.conf` 增加 `upstream_response_timeout_seconds`，用于限制 nps HTTP 代理等待上游响应头的时间，默认 0 不限制；超时返回 504。
  - **优化**：HTTP/HTTPS 访问日志在异常、错误响应和目标连接重试事件中增加 `phase`、`slowest_phase`、`slowest_phase_ms`、`target_connect_ms`、`request_write_ms`、`response_header_ms`、`response_write_ms`，普通成功请求保持轻量字段。
  - **新增**：文件访问模式支持类似 nginx autoindex 的目录浏览，文件目录默认 `/files`；选择代理到服务端本地时客户端 ID 自动固定为 `1`，并由 nps 直接提供本地目录访问。
  - **新增**：文件访问模式支持浏览认证和管理功能，配置 `allow_browse=true` 和 `browse_password` 后，目录列表和直接文件下载都必须先登录查看；配置 `allow_upload=true` 和 `upload_password` 后，输入管理密码可浏览、创建文件夹、上传和删除文件。
  - **优化**：文件访问列表将目标列显示为本地目标路径，并在端口后新增访问前缀列，便于直接确认目录访问配置。
  - **修复**：文件访问本地路径支持 Windows 下 `/d/tmp` 这类 Git Bash/MSYS 风格路径，保存后保持原始写法，并在运行时正确映射到 `D:\tmp`；兼容已保存成 `\d\tmp` 的历史配置。
  - **优化**：Web 页面版权年份自动显示当前年份，避免每年手动维护。
  - **优化**：登录页用户名或密码错误、验证码错误提示改为 i18n 文案。
  - **优化**：登录页密码框按 Tab 直接跳转到验证码输入框，登录失败后自动刷新验证码并清空验证码输入。
  - **修复**：隧道端口选择器首次打开时默认使用表单当前端口所在百位端口段作为起始端口，例如当前端口 `6188` 时从 `6100` 加载。
  - **修复**：新增或编辑域名、隧道保存后返回列表时保留当前搜索框内容，避免列表被重置为空搜索。

- 2026-07-16  v0.27.19
  - **优化**：当前域名或隧道配置多个 target 时，目标连接重试会在当前 target 列表内继续轮询尝试，避免单个 target 不可达时反复重试同一地址。
  - **优化**：nps LocalProxy 本地代理目标连接重试同样支持按当前 target 列表轮询，保持与 npc 目标连接重试策略一致。
  - **修复**：修正 SOCKS5 UDP 日志中端口输出方式，避免将端口号按单个字符输出。

- 2026-07-15  v0.27.18
  - **新增**：`nps.conf` 增加 `target_connect_retry_interval_ms`，支持目标连接失败后、下一次重试前随机等待；当前默认上限为 250ms，配置 0 可关闭；nps LocalProxy 触发目标连接重试时会写入 `event=target_connect_retry` 的 access.log 事件。
  - **修复**：HTTP 代理连接目标后端失败时返回 502，等待后端响应超时时返回 504，避免将上游错误误报为 404。

- 2026-07-14  v0.27.17
  - **修复**：nps LocalProxy 本地代理连接目标服务器时复用 `target_connect_timeout_seconds` 和 `target_connect_retry_count`，避免本地直连目标不可达时被系统 TCP connect 默认超时拖到百秒级。
  - **新增**：HTTP/HTTPS 访问日志增加 `http_access_log_exclude_errors` 和 `http_access_log_exclude_error_types`，支持按错误文本或错误类型过滤无效 CONNECT 扫描等噪声日志。
  - **新增**：`nps.conf` 增加 `client_connect_timeout_seconds`，可配置 nps 发起代理转发时等待 npc 接受新转发连接的秒数，默认 5 秒，便于后端不可达或客户端异常时快速失败。
  - **新增**：`nps.conf` 增加 `target_connect_timeout_seconds` 和 `target_connect_retry_count`，支持 npc 连接目标服务器失败或超时时按目标连接超时和重试次数配置重试并记录重试日志，默认重试 1 次，配置 0 可关闭。
  - **修复**：修复 HTTP/HTTPS 代理 Host 未匹配或连接目标后端失败并返回 404 时未写入访问日志的问题。

- 2026-07-13  v0.27.16
  - **新增**：`npc` 支持通过 `-cip_url`、环境变量 `NPC_CIP_URL` 或 `npc.conf` 的 `cip_url` 定时获取公网 IP，并在 IP 变化时自动上报到服务端；默认接口为 `http://www.3322.org/dyndns/getip`，默认检测频率为 1 小时，响应内容会用正则提取 IPv4 地址以兼容非纯 IP 文本。
  - **新增**：`nps.conf` 增加 `http_access_log_path`，HTTP/HTTPS 代理请求会以 JSON Lines 写入独立访问日志文件，记录时间戳、请求方法、URL、响应状态码、请求/响应字节数和处理耗时，并支持异步写入、按大小轮转压缩、路径排除、慢请求阈值、query 脱敏和字段白名单，便于 Promtail/Loki 采集。
  - **新增**：HTTP/HTTPS 访问日志增加 `http_access_log_exclude_hosts`，支持按 Host 过滤日志，支持 `*.example.com` 这类通配，未配置端口时可匹配带端口的请求 Host。
  - **修复**：修复 nps Docker 镜像缺少时区数据库导致无法识别 `Asia/Shanghai`、日志时间不符合当前时区的问题。

- 2026-07-07  v0.27.15
  - **新增**：客户端列表支持手动刷新公网 IP 归属地，刷新结果会写入持久化缓存，便于修正第三方接口返回的错误地域。
  - **优化**：HTTP/HTTPS 空 Host/SNI 解析失败日志降级为 Trace，减少扫描和探测流量带来的后台日志噪声。
  - **优化**：管理后台统一使用 3 秒自动消失的提示框和站内确认弹窗，替换浏览器原生 `alert` / `confirm`。
  - **优化**：客户端、隧道、域名等列表页操作成功后只刷新当前表格，并保留当前分页，避免跳转到后续页时被刷新回第 1 页。

- 2026-07-07  v0.27.14
  - **新增**：`npc` 支持通过 `-cip`、环境变量 `NPC_CIP` 或 `npc.conf` 的 `cip` 手动上报客户端展示 IP，便于 Docker/gost 转发场景在服务端客户端列表显示公网 IP。
  - **新增**：客户端列表支持在公网 IP 后显示归属地，并增加内存缓存、失败短缓存和第三方接口限流暂停，避免频繁调用 IP 归属地接口。
  - **优化**：客户端归属地结果持久化到 `clients.json` 的 `ClientRegion`、`ClientIp` 字段，重启后优先复用已保存结果，并将默认归属地查询切换为 `ip.cn`，展示精简为省市。

- 2026-07-03  v0.27.13
  - **修复**：修复客户端列表、隧道列表、域名列表中模板 JS 拼接导致的浏览器语法错误，避免列表页无法正常渲染。
  - **优化**：统一内联 JS 中 `web_base_url`、`bridge_type` 等模板变量的字符串渲染方式，降低后续模板解析风险。
  - **优化**：减少 HTTPS 连接相关的噪声日志。

- 2026-06-30  v0.27.12
  - **修复**：修复 nps mux 接收队列可能空转导致资源占用异常的问题。
  - **优化**：优化镜像体积与构建流程，增加前端资源压缩和二进制压缩。
  - **优化**：更新默认配置项和默认值。
  - **CI**：修复发布流程中的 Go 模板压缩处理、废弃 `go get` 用法和 Docker 镜像预构建流程。

- 2026-05-27  v0.27.11
  - **优化**：改进端口选择逻辑，返回更合理的可用端口结果。
  - **优化**：优化列表展示与搜索功能，并补充时间单位翻译。

- 2026-05-07  v0.27.9
  - **新增**：添加端口选择器功能，包含前端界面和后端逻辑。
  - **CI**：升级 GitHub Actions 相关版本，优化构建和发布流程。
  - **CI**：修复 Dockerfile 中 `entrypoint.sh` 可执行权限问题。
  - **CI**：优化 spk 构建流程，添加本地分发包生成和处理逻辑。
  - **CI**：重构 GitHub Release 创建流程，并改进 GitHub CLI 安装方式。

- 2024-10-27  v0.26.21
  - **特性**：Http和TCP代理支持克隆功能，方便快捷复制代理
  - **特性**：相同客户端的Http和TCP代理列表便捷切换
  - **特性**：NPS默认启动一个本地代理客户端，不需要额外启动客户端，即可象 Nginx 一样配置Http和TCP代理，这个本地代理模式有配置界面还实时生效比 Nginx 更方便

- 2024-06-01  v0.26.19
  - golang 版本升级到 1.22.
  - 增加自动https，自动将http 重定向（301）到 https.
  - 客户端命令行方式启动支持多个隧道ID，使用逗号拼接，示例：`npc -server=xxx:8024 -vkey=ytkpyr0er676m0r7,iwnbjfbvygvzyzzt` .
  - 移除 nps.conf 参数 `https_just_proxy` , 调整 https 处理逻辑，如果上传了 https 证书，则由nps负责SSL (此方式可以获取真实IP)，
      否则走端口转发模式（使用本地证书,nps 获取不到真实IP）， 如下图所示。
    ![image](image/new/https.png)



- 2024-02-27  v0.26.18
  ***新增***：nps.conf 新增 `tls_bridge_port=8025` 参数，当 `tls_enable=true` 时，nps 会监听8025端口，作为 tls 的连接端口。
             客户端可以选择连接 tls 端口或者非 tls 端口： `npc.exe  -server=xxx:8024 -vkey=xxx` 或 `npc.exe  -server=xxx:8025 -vkey=xxx -tls_enable=true`


- 2024-01-31  v0.26.17
  ***说明***：考虑到 npc 历史版本客户端众多，版本号不同旧版本客户端无法连接，为了兼容，仓库版本号将继续沿用 0.26.xx


- 2024-01-02  v0.27.01  (已作废，功能移动到v0.26.17 版本)
  ***新增***：tls 流量加密，(客户端忽略证书校验，谨慎使用，客户端与服务端需要同时开启，或同时关闭)，使用方式：
             服务端：nps.conf `tls_enable=true`;
             客户端：npc.conf `tls_enable=true` 或者 `npc.exe  -server=xxx -vkey=xxx -tls_enable=true`


- 2023-06-01  v0.26.16
  ***修复***：https 流量不统计 Bug 修复。
  ***新增***：新增全局黑名单IP，用于防止被肉鸡扫描端口或被恶意攻击。
  ***新增***：新增客户端上次在线时间。


- 2023-02-24  v0.26.15
  ***修复***：更新程序 url 更改到当前仓库中
  ***修复***：nps 在外部路径启动时找不到配置文件
  ***新增***：增加 nps 启动参数，`-conf_path=D:\test\nps`,可用于加载指定nps配置文件和web文件目录。
  ***window 使用示例：***
  直接启动：`nps.exe -conf_path=D:\test\nps`
  安装：`nps.exe install -conf_path=D:\test\nps`
  安装启动：`nps.exe start`

  ***linux 使用示例：***
  直接启动：`./nps -conf_path=/app/nps`
  安装：`./nps install -conf_path=/app/nps`
  安装启动：`nps start -conf_path=/app/nps`



- 2022-12-30  v0.26.14
  ***修复***：API 鉴权漏洞修复


- 2022-12-19
***修复***：某些场景下丢包导致服务端意外退出
***优化***：新增隧道时，不指定服务端口时，将自动生成端口号
***优化***：API返回ID, `/client/add/, /index/addhost/，/index/add/ `
***优化***：域名解析、隧道页面，增加[唯一验证密钥]，方便搜查


- 2022-10-30
***新增***：在管理面板中新增客户端时，可以配置多个黑名单IP，用于防止被肉鸡扫描端口或被恶意攻击。
***优化***：0.26.12 版本还原了注册系统功能，使用方式和以前一样。无论是否注册了系统服务，直接执行 nps 时只会读取当前目录下的配置文件。


- 2022-10-27
***新增***：在管理面板登录时开启验证码校验，开启方式：nps.conf `open_captcha=true`，感谢 [@dongFangTuring](https://github.com/dongFangTuring) 提供的PR


- 2022-10-24:
***修复***：HTTP协议支持WebSocket(稳定性待测试)


- 2022-10-21:
***修复***：HTTP协议下实时统计流量，能够精准的限制住流量（上下行对等）
***优化***：删除HTTP隧道时，客户端已用流量不再清空


- 2022-10-19:
***BUG***：在TCP协议下，流量统计有问题，只有当连接断开时才会统计流量。例如，限制客户端流量20m,当传输100m的文件时，也能传输成功。
***修复***：TCP协议下实时统计流量，能够精准的限制住流量（上下行对等）
***优化***：删除TCP隧道时，客户端已用流量不再清空
![image](image/new/tcp_limit.png)


- 2022-09-14:
修改NPS工作目录为当前可执行文件目录（即配置文件和nps可执行文件放在同一目录下，直接执行nps文件即可），去除注册系统服务，启动、停止、升级等命令
