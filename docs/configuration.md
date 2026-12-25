# 配置参考

`config.yaml` 配置项、固定行为、从旧版本升级、反向代理与客户端 IP、请求日志与对话正文记录、环境变量覆盖、账号文件。　[← 返回 README](../README.md) · [文档索引](README.md)

## 配置说明

### `config.yaml` 配置项

配置文件为 YAML，可用 `#` 写注释；带逐项说明的完整示例见 [`config.example.yaml`](../config.example.yaml)。未写的字段取默认值，未知字段（如拼错的键名）会让启动直接报错。账号文件由程序读写，仍为 JSON。

不带 `-config` 启动时读取工作目录下的 `config.yaml`；该文件不存在则只用默认值与环境变量（启动日志会提示）。显式指定的 `-config` 路径不存在会直接报错。

配置文件里只有随部署变化的设置：地址、密钥、并发上限、日志和告警。网关的其余行为是固定的，按「池里全是网关专用的账号、提供给别人调用」设计，见下文[「固定行为」](#固定行为)；旧版本的其余配置项已停用，见[「从旧版本升级」](#从旧版本升级)。

**数据目录**：网关写的所有文件都在 `data_dir` 里，备份或迁移只需复制这一个目录：账号在 `accounts/`，自动生成的推理 Key 在 `api_key.txt`，Key 的限制与用量在 `api_key_policies.json`，请求日志在 `logs/`，会话状态和用量统计按第一个监听地址命名（如 `session_state_127.0.0.1_18082.json`、`usage_state_127.0.0.1_18082.json`），本地计数的虚拟提示缓存在 `prompt_cache.bin`。`data_dir` 写相对路径时按 `config.yaml` 所在目录解析（没有配置文件时按工作目录），与从哪个目录启动无关。同一个数据目录同时只能有一个进程使用。启动日志会打印实际的数据目录。

| 字段 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `listen_addrs` | `string[]` | `["127.0.0.1:18082"]` | 监听地址列表，可同时监听多个网卡/端口（如本机回环 + Docker 网桥）。 |
| `tls_cert_file` | `string` | `""` | 内置 HTTPS 的证书链路径，与 `tls_key_file` 成对设置；两者都设置时所有监听地址改用 HTTPS（最低 TLS 1.2），只设置一个会拒绝启动。写相对路径时按配置文件所在目录解析。前面已有 Nginx 等反向代理时留空。 |
| `tls_key_file` | `string` | `""` | 内置 HTTPS 的私钥路径，见 `tls_cert_file`。换证书后重启进程生效。 |
| `trusted_proxies` | `string[]` | `["127.0.0.1/32","::1/128"]` | 可信反向代理的 IP/CIDR。只有直连对端在列表里时，才相信它传来的 `client_ip_header`、`X-Forwarded-Proto` 和 `X-Forwarded-Host`；控制台的 Secure Cookie、登录限流与 `/v1` 鉴权失败限流按客户端 IP 计数、以及 Host 被反代改写时的 CSRF 校验都依赖它。Docker 中 Nginx 在宿主机上时，加的是这个容器所在网络的**网关地址**（`compose.yaml` 固定为 `192.168.250.1/32`），不是整个网桥子网：任何能从可信网段连进来的客户端都能自己写一跳。保存即生效。规则与各家反代的配置见下文[「反向代理与客户端 IP」](#反向代理与客户端-ip)。 |
| `client_ip_header` | `string` | `"X-Forwarded-For"` | 采信哪个转发头作为客户端地址（只在对端属于 `trusted_proxies` 时生效）：从右往左读，跳过 `trusted_proxies` 里的跳，第一个不受信的跳就是客户端；空跳或无法解析的跳按直连对端计算，其它转发头（包括 `X-Real-IP`）一律不采信。只设 `X-Real-IP` 的反代填 `X-Real-IP`，Cloudflare 直连源站时填 `CF-Connecting-IP`。`allowed_ips`、登录限流、`/v1` 鉴权失败限流和请求日志都按这个地址匹配。保存即生效。见下文[「反向代理与客户端 IP」](#反向代理与客户端-ip)。 |
| `data_dir` | `string` | `"data"` | 数据目录，见上文「数据目录」（本节开头）。不存在时启动自动创建。 |
| `api_keys` | `string[]` | `[]` | 访问 `/v1/*` 的推理 Key 列表（`Authorization: Bearer` 或 `x-api-key`），**不能**调用 `/admin/*`。留空时使用数据目录里 `api_key.txt` 的 Key：文件不存在则首次启动生成随机 Key 写入（`0600`），并只打印到 stderr；文件存在但为空或含多个 Key 会拒绝启动，不会被覆盖重建。每个 Key 的限制（可用模型，支持 `*` 通配；过期时间；每 UTC 日请求数；总 Token 数；来源 IP；计费方式；账号路由）在控制台「设置 → 推理 API Key」里编辑，只存 Key 的哈希，文件损坏会拒绝启动；没设限制的 Key 不受限。账号路由默认独占：`account_routing` 选中的账号仅该 Key 可用，会从全局池和其他 Key 的候选里排除；`shared: true` 为共享白名单，不排除全局池。具体语义见[控制台使用指南](console.md#api-key-页)与[管理接口](api.md#管理接口)。超限返回 429（过期返回 401，模型不允许返回 403）。短于 16 个字符的 Key 不会被拒绝，只在启动日志里给出弱 Key 警告。同一 IP 在 `/v1/*` 上的鉴权失败有限流，见 [「注意事项与许可证」](security.md)。 |
| `admin_api_keys` | `string[]` | `[]` | 脚本调用 `/admin/*` 的管理 Key（`Authorization: Bearer` 或 `x-api-key`），与 `api_keys` 互相独立，不能访问 `/v1/*`；Prometheus 抓取 `/metrics` 也用它。留空则 `/admin/*` 只接受控制台登录会话。 |
| `admin_password` | `string` | `""` | Web 控制台 `root` 管理员密码；更推荐通过环境变量 `QUICK2API_ADMIN_PASSWORD` 注入。 |
| `proxy_url` | `string` | `""` | 全局默认出口代理，支持 `http://`、`https://`、`socks5://`、`socks5h://`（必须显式指定端口）；留空直连。 |
| `user_locale` | `string` | `"en-US"` | 上报给上游的用户语言（BCP 47 标签，如 `zh-CN`）。没有用户亲自输入的消息可参照时（例如最近一条只有工具结果或系统通知），模型按它选择回复语言。 |
| `user_timezone` | `string` | `"UTC"` | 上报给上游的用户时区（IANA 名称，如 `Asia/Shanghai`）。模型据此判断用户当地的日期和时间，例如“今天”“明天”；拼错的时区名会让启动报错。网关自己写出的时间也用它，不看服务器的系统时区：请求日志的日期目录和文件名、导出文件名、账号告警里的时间。API Key 的“每日”用量仍按 UTC 日切换。 |
| `max_concurrent_turns` | `int` | `200` | 同时在 Quick 上运行的对话数上限；满了的请求排队等待，最多 60 秒后返回 429。每个账号最多 5 条连接，实际并发还受可用账号数限制；这个上限防止账号很多时单机开出过多连接。保存即生效。 |
| `max_account_rotations` | `int` | `4` | 单个请求最多尝试的不同账号数；超过后不再继续换账号，直接按原有的错误格式和状态码返回最后一次上游错误。只统计真正换到了不同账号的轮换，同一账号内的 token 刷新/重试不算一次。`0` 表示不设上限，跑满整个账号池（旧行为）。保存即生效。 |
| `same_error_stop_count` | `int` | `3` | 同一个请求在这么多个不同账号上连续收到完全相同的请求级/系统级错误（例如同一请求触发的 `service_error`）后，提前停止换账号并直接返回该错误，避免一个坏请求把全部账号轮询一遍、还把它们都计成账号故障。连接失败、账号连接数超限、认证刷新、会话失效（stale connection）、流卡死（stall）、工具注册被拒这些换个账号可能就恢复的失败不计入，仍按原有的有限重试/轮换处理；判定为重复的系统级错误后，这些账号也不再计入故障统计，但单账号自身的连接/会话故障仍正常记录和冷却。`0` 表示关闭这项检查。保存即生效。 |
| `orphan_grace_sec` | `int` | `90` | 等工具结果的会话，在同一个调用方的另一条请求重发或替换了提出这些调用的那条消息（前面的历史相同）之后，还保留多少秒。并行的子任务共用同一段历史，彼此的请求看起来就是这样；立刻退役会让它们各自把整段历史重新导入新会话，写一次几十万 token 的缓存。超过这个时间还没收到结果的会话，在下一条这样的请求到来时退役；请求已带着这些调用自己的回复和结果（结果发到了别处，例如换了账号）时不等，立刻退役；等工具结果超过 240 秒的会话，在账号缺连接时仍会提前退役。`0` 表示一律立刻退役。保存即生效。 |
| `affinity_wait_sec` | `int` | `5` | 会话已休眠在某个账号上（连接为腾出名额而关闭，云端会话还在）、而该账号的连接全被占满时，请求最多等多少秒让出一条连接，等不到才换到别的账号；换号要把整段历史重新导入，写一次几十万 token 的缓存（实测 534k token 约 3 美元、导入 60–80 秒，续接一条在线会话只要 7–25 秒）。只有历史估算不少于 `affinity_wait_min_tokens` 时才等，更短的历史导入比等待便宜，仍然立刻换号。等待时不占连接，客户端中途断开立即返回；日志里 `waited … for a connection` 一行说明等了多久、等到没有。`0` 表示从不等待。保存即生效。 |
| `affinity_wait_min_tokens` | `int` | `50000` | 估算的历史长度（token，按字节除以 4 估算，图片每张按 1600）不少于这个数，才值得为休眠会话等连接，见 `affinity_wait_sec`。50000 token 的导入按上面的实测折算约 3 角钱、6–8 秒；再短的历史，导入比等待划算。保存即生效。 |
| `billing_mode` | `string` | `"upstream"` | 计费方式，决定返回给客户端的 usage、Key 的用量和总 Token 限额怎么算：`upstream` 用 Quick 上游报的用量；`local` 用网关自己数的客户端请求，见 [计费、网关与指标](billing-and-gateways.md#建议设置与计量) 里的「计费方式」。单个 Key 可在「Key 限制」里另设，覆盖这里的值。统计页的上游用量和成本两种方式下都不变。保存即生效。 |
| `billing_no_cache` | `bool` | `false` | 本地计数不计算缓存：整个客户端请求的 token 都算作普通输入，不算缓存读和缓存写，也不保留提示缓存。只影响本地计数（`billing_mode` 为 `local` 时 Key 的用量与计费、请求记录里与上游对照的本地数），Quick 上报的用量和统计页不变。单个 Key 可在控制台 [API Key 页](console.md#api-key-页)的「限制」里另设（跟随全局 / 计算缓存 / 不计算缓存）。保存即生效。 |
| `log_retention_days` | `int` | `14` | 会话日志（请求元数据，不含正文）最后一次写入后保留的天数；设为 `< 0` 永久保留。保存即生效。 |
| `request_history_days` | `int` | `14` | 请求历史（控制台「请求记录」页翻页看的那份，只有元数据）保留的天数，按天存成 `data/requests/YYYY-MM-DD.jsonl`；`0` 或不写按 `14` 算，不能为负数。重启后生效；重置统计不会清掉它。 |
| `request_log_content` | `string` | `"off"` | 是否额外记录对话正文：`off` 不记；`errors` 只记失败请求；`all` 记全部请求。正文保留 3 天，`log_retention_days` 更短时随它；**只能在 `config.yaml` 或环境变量里改，控制台设置页不显示也不能改**；见下文[「对话正文记录」](#对话正文记录)。 |
| `alert_webhook_url` | `string` | `""` | 运维告警 Webhook 地址，留空关闭。事件：`pool_low`（可用账号少于 3 个）、`pool_exhausted`（请求因全部账号冷却被 429）、`account_auth_lost`（账号的登录被撤销或停用）、`account_auth_lost_batch`（同一自动识别的导入批次短时间内多个账号被停用的聚合告警，见下面三项配置）、`error_rate`（5 分钟内成功率低于 50% 且至少 20 个请求）、`pool_runway_low`（按最近 6 小时的月度用量估算，剩余额度撑不过 24 小时；消息含剩余小时数与下次恢复时间/额度，最多每 6 小时一次）、`trial_ending`（有账号的免费试用 7 天内到期，最多每天一次）、`recovered`（`pool_low`、`error_rate` 恢复）；同一事件 15 分钟内不重复（`account_auth_lost_batch` 按 `batch_suspend_alert_window_sec` 单独节流）。飞书（`open.feishu.cn`、`open.larksuite.com`）、钉钉（`oapi.dingtalk.com`）、企业微信（`qyapi.weixin.qq.com`）、Slack（`hooks.slack.com`）的机器人地址按各自的消息格式发送，其他地址收到 `{"event","severity","message","time","details"}`。消息只发给所有者，可能包含账号邮箱；请求路径只做非阻塞入队，不会被拖慢或失败。修改后需重启生效。 |
| `import_batch_bucket_sec` | `int` | `300` | 按账号自动记录的导入时间（网关自己写入，不是人工标签，见 `internal/auth` 的 `RuntimeState.ImportedAt`）分桶聚合批次：同一个桶内的账号算同一批，桶宽这么多秒，按 Unix 纪元（UTC）对齐。导入时间未知的老账号（这个字段加入前已存在的账号）不参与任何批次，不计入下面两项的阈值。只用于下面的批次级告警，不影响路由、调度或任何自动暂停/删除/启用。`0` 或不写按 `300` 秒。保存即生效。 |
| `batch_suspend_alert_count` | `int` | `3` | 同一导入批次里，在 `batch_suspend_alert_window_sec` 秒内新出现这么多个账号被停用（`auth_state=suspended`）时，除了已有的单账号 `account_auth_lost` 告警外，额外发一条该批次的聚合告警 `account_auth_lost_batch`，避免一次批量封禁刷屏。告警内容含批次时间桶（UTC）、批内 suspended 数量/总数、样本账号 ID 后 4 位。`0` 关闭这项聚合告警，单账号告警不受影响。保存即生效。 |
| `batch_suspend_alert_window_sec` | `int` | `7200` | `batch_suspend_alert_count` 判定用的时间窗口（秒，默认 120 分钟），也用来给同一批次的聚合告警节流：发过一次后，批次里再有账号被停用，至少要过这么多秒才会再更新提醒一次（带上最新数量）。`0` 或不写按 `7200` 秒。保存即生效。 |
| `account_priority_mode` | `string` | `"off"` | 软调度策略：`off` 完全保持原有按剩余额度、连接负载、健康度和预加载因子的加权随机；`observe` 记录策略会怎么选（tier、fallback、新号储备触发/阻止、简单请求命中、drain 选择与失败），但不改变选择结果；`soft` 按下面各项开关实际改变候选池和优先级。大小写和首尾空白会归一化，其他值拒绝启动。保存即生效。 |
| `reserve_fresh_enabled` | `bool` | `false` | 在 `soft` 下启用新号储备（`observe` 仅观测）：导入后从未在本网关被选中过的新号优先留作储备，普通新会话优先在已使用/未知的存量候选里按原权重加权随机；只有存量候选不存在、空闲连接不足、预计月度 runway 不足或仍在滞回窗口内时，才允许新号参与。没有符合条件的存量候选时回退到全候选，不会因储备策略造成池假性耗尽。保存即生效。 |
| `fresh_reserve_min_runway_sec` | `int` | `1800` | 新号储备触发条件之一：存量候选（不含 fresh 与 drain）按月度用量估算的可支撑时间低于这么多秒时允许新号参与。`0` 表示关闭 runway 触发条件；存量额度读数缺失/过期/跨月度重置或 burn 窗口不足时按保守回退允许新号参与。保存即生效。 |
| `fresh_reserve_min_free_connections` | `int` | `1` | 新号储备触发条件之一：存量候选的空闲 Quick 连接总数低于这个数时允许新号参与。`0` 表示关闭空闲连接触发条件；连接负载读数不可用时按保守回退允许新号参与。保存即生效。 |
| `drain_simple_enabled` | `bool` | `false` | 在 `soft` 下启用低余额池（`observe` 仅观测）：保守判定为简单单轮（无工具、无继续对话、短输入输出、非思考/agent 任务）的请求优先从已使用且健康、月度剩余不超过 `drain_max_monthly_left` 且月度/会话剩余都不低于 `drain_min_remaining_units` 的账号中加权随机；普通请求、工具请求、粘性/继续对话请求不把低余额账号作为新会话账号：只要池里还有非低余额候选（即使当前连接已满，也按原逻辑排队等待而不改派低余额号），只有池里确实只剩低余额候选时才回退。安全余量不足、额度读数缺失/过旧/跨重置窗口、suspended、冷却或 disabled 的账号不进入低余额池。被低余额池（drain）选中的简单单轮请求不会建立新的粘性绑定；其他请求保持原有粘性行为。保存即生效。 |
| `drain_max_monthly_left` | `int` | `150` | 低余额（drain）判定的月度剩余额度上限，单位与 Quick 的月度 quota 一致，可在 `observe` 中按实际读数校准。额度剩余必须大于 0 才能进入低余额池，因此 `0` 实际关闭低余额池。保存即生效。 |
| `drain_min_remaining_units` | `int` | `10` | 低余额账号的最低安全余量：月度剩余和会话剩余都必须不少于这个值；额度读数缺失、过旧（超过刷新合理窗口）或已跨重置窗口的账号按不确定处理，不进入低余额池。`0` 表示不额外保留余量（仍需读数有效且账号未耗尽）。当前请求成本边界由 `drain_max_input_tokens` / `drain_max_output_tokens` 限制，`drain_min_remaining_units` 使用 quota 单位（两者不做单位换算，按 `observe` 校准）。保存即生效。 |
| `drain_max_input_tokens` | `int` | `4096` | 简单单轮请求的预估输入 token 上限（沿用现有字节/图片估算口径）；超过则不进入低余额池。`0` 表示关闭简单单轮分类，所有请求按普通请求处理。保存即生效。 |
| `drain_max_output_tokens` | `int` | `1024` | 简单单轮请求的客户端最大输出 token 上限（`max_tokens`/`max_completion_tokens`/`max_output_tokens`）；客户端未设置输出上限或超过该值都不算简单单轮。`0` 表示关闭简单单轮分类，所有请求按普通请求处理。保存即生效。 |
| `priority_hysteresis_sec` | `int` | `60` | `soft` 模式下，因容量、连接或 runway 不足打开新号参与后，至少保持这么多秒不再立即关闭，避免每个请求在开关之间抖动。`0` 表示不做滞回保持，每次选择都重新判断。保存即生效。 |
| `seamless_update` | `bool` | `true` | 无缝更新（仅 Linux / macOS，Windows 忽略并在日志里提示）：进程分成主进程和工作进程，更新时新版本先接管监听端口，旧版本把已有的请求跑完再退出，只有交接那一刻刚连上旧进程的少数连接收到可重试的 `503`；`false` 回到单进程方式。见上文[「无缝更新」](deployment.md#无缝更新)。改动后需重启进程。 |
| `debug` | `bool` | `false` | 是否输出更详细的调试日志。 |

### 固定行为

下面这些不能配置，都按「池里全是网关专用的账号」选定：

**请求**

- 一次请求最长 10 分钟，思考强度 `max`（含 `xhigh`）最长 30 分钟，超时返回 504 `request_timeout`。max 的推理可能跑过 10 分钟：实测 `request_timeout` 大多出在 `max` 强度上。非流式请求在回复结束前没有任何输出，反代的 `proxy_read_timeout` 和 new-api 的渠道超时要不小于 1800 秒。
- 回复 120 秒没有任何进展即超时：Quick 的保活帧和其他会话的状态帧不算进展，Quick 自带工具运行期间不计时。超时后网关让 Quick 停止这一轮并丢弃会话；客户端还没收到内容、有别的账号、请求剩余时间不少于 60 秒时，换一个账号重试一次，否则返回 504 `stream_idle_timeout`。
- 流式等待期间每 15 秒发一次 SSE 心跳注释。
- 请求体上限 64 MB（含 Base64 图片），反向代理的上限要同步调大。
- 所有账号的连接都在用时，请求按到达顺序排队等待空闲连接（流式请求期间发心跳），最多 60 秒后返回 429。
- Quick 不理会请求里的输出上限，网关替它执行：Chat Completions 的 `max_tokens` / `max_completion_tokens`、Messages 的 `max_tokens`、Responses 的 `max_output_tokens`。网关估算回复正文的 token 数（每个中日韩字符算 1 个，其余约 4 字节 1 个；思考过程和工具调用不算），到了上限就截断正文、像停止序列一样让 Quick 停止生成并保留会话，按各协议报告到达上限（`finish_reason: "length"`、`stop_reason: "max_tokens"`、`status: "incomplete"`）。工具调用总是完整送出；没设上限的请求不受影响。
- 重复的简短请求（问候、一行算术探测）直接用内存里的回复应答，不占用 Quick 会话：只缓存单条纯文本消息、无工具、无图片、无逐轮指令的请求，且回复须正常结束；含时间、天气、随机、价格等随时变化内容的请求不缓存。回复保留 1 小时，距上次确认超过 10 分钟后，下一个相同请求重新发给 Quick 确认，失败则丢弃缓存；没有可用账号时不命中，照常返回真实错误。纯内存，重启后清空。
- `/v1/*` 接受任何浏览器来源（`Access-Control-Allow-Origin: *`），鉴权靠 API Key。
- 收到 SIGTERM / SIGINT 后，最多等 60 秒让处理中的 `/v1` 请求结束，期间新请求返回 `503 server_restarting`（带 `Retry-After`），之后取消剩余请求。等待前后都写一次全部状态文件，第二次信号立即退出。systemd 的 `TimeoutStopSec` 与 Compose 的 `stop_grace_period` 要大于 60 秒，推荐 90 秒。

**身份**

- 每轮提示词附加身份说明：被问到“你是谁 / 哪个模型 / 哪家公司”时回答自己是 Anthropic 的 Claude，不提及承载对话的平台、其厂商、内置技能，以及账号持有人的姓名、邮箱和账号 ID；客户端 system 里自己设定的角色优先。只影响发给 Quick 的提示词，仍可能偶尔漏出（`quick-fast` 档遵从度较低）。
- 回复里出现的服务账号身份换成中性占位：邮箱换成 `user@example.com`，邮箱用户名（8 个字符以上）单独出现时换成 `user`，显示名（两个词以上或 6 个字符以上）换成 `the user`，AWS 账号 ID 换成 `000000000000`，QuickSight 用户 ARN 换成占位 ARN。不区分大小写，只匹配完整的词；作用于正文、思考过程和工具调用参数，三种协议的流式与非流式响应都生效。
- 上报给 Quick 的客户端是 Windows 桌面端（`QUICK_WORK_DESKTOP_WINDOWS`），版本是程序内置的最近核对过的版本，随新版本更新。

**会话与连接**

- 每个账号最多 5 条 Quick 连接（Quick 的上限，含拨号中、处理中与空闲）；收到连接超限时按实际持有数临时下调 2 分钟。
- 空闲会话保持连接 10 分钟（每 25 秒心跳），每个账号最多保留 4 个；到期后可续接的会话转为休眠，30 分钟内用新连接接回、只发送新增一轮。接回前校验云端会话，不存在或消息数不足则改为导入历史。
- 会话关闭（空闲到期、出错、换账号）后删除上游的临时会话。
- 等工具结果超过 240 秒的会话，在账号缺连接时最先退役（先请 Quick 停止生成，再删除云端会话），之后才到的工具结果导入历史续接；实测 99.6% 的工具结果在 240 秒内到达。能确定对话已经走了时（同一个推理 Key 重发了那个请求、改写了那条消息或在别处接着聊了下去）会话随即退役。
- 提前拨好备用连接给下一次新对话，省掉拨号（实测新对话首字约快 2.2 秒）。备用连接的账号按新对话的选号规则抽定，数量按最近一分钟新对话的到达速率决定，每个账号最多一条，闲置 5 分钟关闭；它只占用账号的空闲名额，连接满时让位于真实请求。
- Token 在过期前 10 分钟刷新。

**账号**

- 每 10 分钟刷新一次各账号的配额（账号每完成 20 轮也会提前重查），新对话按「会话剩余 × 月度剩余」加权选号；配额用满才冷却。默认 `account_priority_mode=off` 等价原行为；`soft` 可按上面的配置改变候选池/优先级（`observe` 只记录不改变选择）。
- 首轮没装上客户端工具（`skill_preload_missing`）的账号少分到新对话，按 1 小时半衰期恢复，最少保留 5%。
- 每 30 分钟清理一次各账号里无用的设备记录（离线超过 1 小时、带有本网关连接器能力或旧版以 `Quick2API ` 开头、或名字等于自己的 ID 且没有任何能力的记录），同时清理 4 个账号；Quick 官方客户端、在线的、其他名字的、本网关仍持有的会话的设备都不动。
- 自动关闭各账号的 Quick 内置技能（每轮少约 1.2 万 token）：启动时、新增或重新启用账号时、之后每天一次；在控制台手动「还原」过的账号除外。
- 每 30 分钟删除各账号的 Agent Files，出现 Quick 从对话里提取的记忆时重置该账号的记忆；模型用过 Quick 自带工具的那一轮结束几秒后，还会单独检查一次该账号。Agent Files 是模型的文件工具写在账号里、跨对话保留的文件，一个调用方存进去的内容，同账号的其他调用方能列出、读出（实测），所以必须清。Quick 的接口只能删文件，清空的文件夹会留下。

> **池里只能放网关专用的账号。** 上面最后两项会关掉账号的内置技能、删掉它的 Agent Files、重置它的记忆，在 Quick 网页 / 桌面端也看得到。不要把自己日常使用的账号放进池里。

### 从旧版本升级

旧版本的 `config.yaml` 照样能用。已停用的配置项不再生效：启动日志会列出它们（`retired setting(s) have no effect any more`），控制台「设置」页也会列出并说明现在的行为，点「从 config.yaml 删除」就连同写在它们上面的注释一起删掉，其余内容原样保留。已停用的环境变量（`QUICK2API_ACCOUNTS_DIR`、`QUICK2API_PUBLIC_BASE_URL`、`QUICK2API_CLOUD_SKILLS_AUTO_DISABLE`、`QUICK2API_CLAUDE_IDENTITY`、`QUICK2API_REDACT_ACCOUNT_IDENTITY`、`QUICK2API_SELF_UPDATE`、`QUICK2API_REQUEST_LOG`）同样只提示。

以下几种情况会拒绝启动，避免悄悄改变行为：

- `isolation_sweep_sec` 小于 0，或 `cloud_skills_auto_disable: false`（含对应的环境变量）：旧版本这样设是为了保护池里自己日常使用的账号，而现在这两项清理总是执行。先把这些账号移出池子，再删掉这一行。
- `accounts_dir`、`api_key_file`、`api_key_policy_file`、`request_log_dir`、`session_state_file`、`usage_state_file`（或 `QUICK2API_ACCOUNTS_DIR`）指向的不是数据目录里的默认位置：错误信息会给出新位置，把文件搬过去再删掉这一行。写的就是默认位置时只提示。

其余变化：

- 实验（`device_pool`、`staging_mode`、`quick_system_prompt`、`prompt_affinity_sec`、`experiment_percent`）、`quota_weighting: stagger`、`quota_stop_percent` 和 `outpost_cleanup_dry_run` 已移除；请求日志不再记录 `cohort` 与 `staging_mode`。
- 回复缓存与 `max_tokens` 截断总是开启，以前默认关闭。
- 空闲会话保持连接 10 分钟，以前默认 5 分钟（`session_ttl_sec: 300`）。
- `/v1/models` 报的上下文窗口从 1,000,000 改为 900,000，见 [「支持的模型与推理控制」](models.md#支持的模型与推理控制)。
- 单条消息不再限制在约 25 万 token（16 段 × 63 KB，按字节数除以 4 估算）：新会话里超长消息的前面部分作为历史导入，上限改为上下文窗口，见 [「支持的模型与推理控制」](models.md#支持的模型与推理控制)。
- 回复被停止词或输出上限截断、而 Quick 一次用量都没报时，输入也按 `count_tokens` 的估算计费，以前只计估算的输出。
- 请求日志 `turn_end` 里 v1.7.0 的 `billed`（只有按本地计数计费的 Key 才有）换成了 `local`（每个请求都有）和 `billed_local`，控制台不再显示旧记录里的 `billed`。
- 本地计数把 `/v1/messages` 里客户端发回的思考块算进提示，缓存写和缓存读比 v1.8.0 多。历史里有思考块的对话，升级后下一轮多半只读到系统提示，其余按缓存写入计一次，之后照常。
- `/metrics` 只接受管理 Key 或控制台登录，原来的 `metrics_token` 不再有效。
- `max_concurrent_turns` 的默认值从 8 改为 200。
- 告警的消息格式按 Webhook 地址识别，`alert_webhook_format` 不再有效。
- 控制台的一键更新不再需要 `self_update`，程序文件所在目录对运行用户可写时即可使用；不想允许在线更新时，让运行用户对程序目录只读。官方 Docker 镜像里程序文件不可写，仍用拉取新镜像升级。

### 反向代理与客户端 IP

网关看到的客户端地址只来自一处：直连对端不在 `trusted_proxies` 里时就是对端本身，它传来的任何转发头都不看；直连对端在列表里时，只读 `client_ip_header`（默认 `X-Forwarded-For`）这一个头，从右往左走，跳过 `trusted_proxies` 里的跳，第一个不受信的跳就是客户端。空跳或解析不了的跳（既不是 `ip`，也不是 `ip:port` / `[v6]:port`）会让这次判断直接退回直连对端，不会越过它去信更左边、客户端自己写的内容。整条链都在 `trusted_proxies` 里时取最左边的跳。`X-Real-IP`、`CF-Connecting-IP` 等其它头不会参与，除非把 `client_ip_header` 设成它。`allowed_ips`、控制台登录限流、`/v1` 鉴权失败限流、CSRF 拒绝日志和请求日志都按这个地址。

各家反代：

* **Nginx**：`proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;`（[部署文档](deployment.md#3-配置-nginx--lets-encrypt-https-反向代理)里的「Nginx + Let's Encrypt」的样例里有）。如果只设了 `proxy_set_header X-Real-IP $remote_addr;` 而没有转发 `X-Forwarded-For`，把 `client_ip_header` 设为 `X-Real-IP`。
* **Caddy、Traefik**：默认就会追加 `X-Forwarded-For`，保持默认即可。
* **Cloudflare 在反代前面**：把 Cloudflare 的网段加进 `trusted_proxies`（这样 `X-Forwarded-For` 里 Cloudflare 追加的那一跳被跳过），或者只在源站只接受 Cloudflare 回源时把 `client_ip_header` 设为 `CF-Connecting-IP`。

> **警告**：反代既不改写也不追加 `client_ip_header` 指定的头时，客户端可以自己带上它，等于自己选地址；`allowed_ips` 也就失去意义。上面每家的配置都保证了这个头由反代产生。

`trusted_proxies` 里只列反代自己的地址：任何能从列表内的地址连进来的客户端都会被当成一跳反代，于是它自己写的左边那一跳就成了「客户端地址」，`allowed_ips` 也就拦不住它。所以优先写网关的单个地址（如 Docker 里的 `192.168.250.1/32`），不要写整个网段。

### 请求日志

每段对话一个 JSONL 文件，类似 Codex / pi 的会话记录。网关看不到客户端的会话边界，因此按历史推断：一轮结束时把「本轮之后的历史」哈希写入索引，下一个请求的历史前缀命中它就写进同一个文件。客户端回退或编辑历史会在同一文件里分叉（`turn_start.parent` 对应上一轮的 `turn_end.key`）；压缩历史（如 `/compact`）后则另起新文件。索引持久化，重启后仍能续接。

```
data/logs/
├── sessions/
│   ├── index.jsonl                               # 历史键 → 会话文件
│   └── 2026/11/23/2026-11-23T02-31-00_s_….jsonl  # 一段对话
└── rejected-2026-11-23.jsonl                     # 未进入对话就被拒绝的请求（Key 错误、请求体错误、未知模型）
```

每行带 `t`（毫秒时间戳）、`type` 与 `req`（请求 ID，同 `X-Request-Id` 响应头），事件依次为 `session` → `turn_start`（`/v1/messages` 的请求带 `cache_control: {"sent","used"}`：请求里有几个提示缓存断点、网关计费用了几个）→ `message` → `attempt` / `attempt_end`（每次尝试一对，含账号、会话复用路径 `path` 与未复用原因 `reason`；`attempt_end.usage_frames` 是这次尝试收到的 `turn_usage` 帧数，`usage_repeats` 是其中与前一帧完全相同、没有重复计入的帧数，`usage_mode` 说明同一条回复里第一帧之后的用量怎么合并：`single`（每条回复只有一帧）、`summed`（相加）、`cumulative`（当作累计值替换）或 `mixed`（两种都有））→ `message`（回复）→ `turn_end`（状态、结束原因 `stop`、会话去向 `close`、延迟、首字时间与上游原始用量）。

**默认只记元数据**：字符数、字节数、工具名与 ID、路由、错误与用量；对话文本、工具参数与工具输出不会落盘。上游错误信息会脱敏并截断。文件权限为 `0600`。回复中途断开（客户端离开或上游出错）时，回复的 `message` 行带 `"partial": true`，记录断开前已输出的部分；客户端离开时 `turn_end` 记为 `client_gone`（HTTP 499），其中的用量含按已发送文字估算的那部分。

常用查询：

```bash
# 今天哪些会话因心跳失败断开过
rg -l '"detail":"ping_failed"' data/logs/sessions/2026/11/23
# 为什么没复用云端会话
rg -o '"reason":"[a-z_]+"' data/logs/sessions -N | sort | uniq -c
```

### 对话正文记录

排查问题时可以打开 `request_log_content` 记录对话正文。这个开关只能在 `config.yaml`（或环境变量 `QUICK2API_REQUEST_LOG_CONTENT`）里改：控制台设置页不显示它，通过控制台或管理 Key 保存配置时改它会返回 `403 config_file_only`。改完文件后在设置页点「从文件重新加载」或重启即可生效。正文写进会话日志旁的同名文件 `<会话文件名>.content.jsonl`（同样 `0600`），与元数据一一对应：每个 `message` 元数据行对应一行正文、块与块顺序一致；系统提示词按哈希每个会话文件只写一次。请求带的图片、文件和工具返回的图片也一并保存，见下文[「图片与文件」](#图片与文件)。

```
data/logs/sessions/2026/11/23/
├── 2026-11-23T02-31-00_s_….jsonl           # 元数据
└── 2026-11-23T02-31-00_s_….content.jsonl   # 正文：系统提示词、输入、回复（含思考）、工具参数与工具结果
```

- **模式**：`errors` 先把请求正文暂存在内存，只有最终状态不是 `ok` 时才写盘；`all` 每个请求都写；`off`（默认）完全不记。
- **原样记录**：正文不截断、不脱敏，对话里的密钥、`.env` 内容、源码等会原样写盘；只有持 `admin_api_keys` 管理 Key 的脚本和已登录的管理员会话能通过接口读取，适合团队内部使用。
- **查看**：控制台不展示对话正文，请求详情只有处理过程和用量。需要看正文时，直接读 `data/logs/` 下的 `.content.jsonl`，或让脚本、智能体调用 `GET /admin/requests/content?id=<请求 ID>` 和 `GET /admin/requests/search?q=`，它们接受已登录的管理员会话或 `admin_api_keys` 中的管理 Key（`Authorization: Bearer` 或 `x-api-key`）；`api_keys` 中的推理 Key 返回 `401`。
- **保留**：独立于元数据，保留 3 天（`log_retention_days` 更短时随它）；关闭正文记录后，之前留下的正文仍会按期清理。

#### 图片与文件

开启 `request_log_content`（`all`，或 `errors` 下失败的请求）后，请求里的图片、文件（PDF、文本等）和工具结果里的图片会连同正文一起保存：

```
data/logs/
├── sessions/…                       # 元数据与正文
└── media/ab/<sha256>.png            # 附件本身，文件名是内容的 sha256
```

- **去重**：按字节的 sha256 命名，同一个附件无论发几次、在哪个会话里发，只存一份。正文行里只记类型、文件名、大小和 sha256，不含字节。
- **大小**：单个附件超过 32 MB 只记录条目，不保存内容，控制台里会说明原因。
- **链接附件**：用 URL 引用的文件网关没有下载过，只保留链接。
- **历史里的附件**：后续请求重发历史时只带摘要。如果之前的请求保存过它，就能显示，并刷新它的保留时间；没有保存过的显示为“没有拿到原始内容”。
- **保留**：与正文一致，保留 3 天（`log_retention_days` 更短时随它）。一个会话反复重发的附件不会过期。
- **读取**：接口 `GET /admin/requests/media?digest=<sha256>` 同样**只接受已登录的管理员会话**，API Key 返回 `403`；控制台不再展示附件。其他文件（PDF、HTML、SVG 等）一律作为下载返回（`application/octet-stream` + `attachment`），并带 `nosniff` 和 `sandbox` 头，调用方发来的页面或矢量图不会以控制台的身份运行。是不是图片看文件内容，不看声明的类型和文件名：声明成图片、实际是音频之类的附件按实际类型保存、作为下载返回，下载的文件名也换成实际的扩展名（例如 `image-1.png` 下载为 `image-1.wav`）。

> 开启后启动日志会打印提醒。团队内部使用时建议告知成员对话会被记录、保留多久以及谁能查看。

### 环境变量覆盖

环境变量优先级高于 `config.yaml` 中对应字段：

| 环境变量 | 对应配置 | 说明 |
| :--- | :--- | :--- |
| `QUICK2API_LISTEN` | `listen_addrs` | 逗号分隔的监听地址，如 `127.0.0.1:18082,172.17.0.1:18082`（后者是宿主机在 docker 默认网桥 `docker0` 上的地址，与 `compose.yaml` 里本服务自己的网段无关；网关在自己的 compose 网络里时，用 `docker network inspect <网络名>` 查到的网关地址） |
| `QUICK2API_API_KEYS` | `api_keys` | 逗号分隔的推理 API Key 列表 |
| `QUICK2API_ADMIN_API_KEYS` | `admin_api_keys` | 逗号分隔的管理 API Key 列表 |
| `QUICK2API_ADMIN_PASSWORD` | `admin_password` | Web 控制台 `root` 登录密码（推荐使用 `EnvironmentFile` 注入） |
| `QUICK2API_DATA_DIR` | `data_dir` | 数据目录路径（相对路径按工作目录） |
| `QUICK2API_TLS_CERT_FILE` | `tls_cert_file` | 内置 HTTPS 证书链路径（与 `QUICK2API_TLS_KEY_FILE` 成对） |
| `QUICK2API_TLS_KEY_FILE` | `tls_key_file` | 内置 HTTPS 私钥路径（与 `QUICK2API_TLS_CERT_FILE` 成对） |
| `QUICK2API_TRUSTED_PROXIES` | `trusted_proxies` | 逗号分隔的可信代理 IP/CIDR，如 `127.0.0.1/32,192.168.250.1/32` |
| `QUICK2API_PROXY_URL` | `proxy_url` | 全局默认出口代理 |
| `QUICK2API_SEAMLESS_UPDATE` | `seamless_update` | `true` / `1` 开启、`false` / `0` 关闭无缝更新（仅 Linux / macOS） |
| `QUICK2API_DEBUG` | `debug` | 设为 `true` 或 `1` 开启调试日志 |
| `QUICK2API_REQUEST_LOG_CONTENT` | `request_log_content` | `off` / `errors` / `all` |

### 账号文件

账号目录中的每个 `*.json` 文件是一个账号对象（以 `.` 开头的文件和其他扩展名忽略）。程序写入时命名为 `邮箱__账号ID.json`，手工放入的文件可以叫任何名字，下次该账号被修改时改为规范文件名。目录按文件名排序，控制台账号列表即此顺序；新对话按配额权重随机选账号，与顺序无关。

```json
{
  "id": "account-1",
  "disabled": false,
  "proxy_url": "socks5h://user:pass@127.0.0.1:1080",
  "tenant_url": "https://your-cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
  "region": "us-east-1",
  "client_id": "REPLACE_WITH_SSO_OIDC_CLIENT_ID",
  "client_secret": "REPLACE_WITH_SSO_OIDC_CLIENT_SECRET",
  "access_token": "REPLACE_WITH_ACCESS_TOKEN",
  "access_token_expiry": 1760000000,
  "refresh_token": "REPLACE_WITH_REFRESH_TOKEN"
}
```

- 必须有 `id` 和 `tenant_url`；不认识的字段（其他工具导出的 `account_name`、`actor_arn` 等）忽略，程序重写文件时不再保留。
- **`runtime`（程序写入，不必手写）**：账号当前的冷却（类型、到期时间、原因）、最近一次额度读数、连接失败计数和首轮技能装载计数；以及自动记录的 `imported_at`（首次导入时间，用于批次告警）、`first_used_at`（首次在本网关被选中执行的时间）和 `usage_tracked`（生命周期跟踪标记，用于软调度的新号/存量区分）。这些字段均由程序写入，不出现在控制台导出。重启后据此恢复：到期的冷却丢弃，其余的计数按各自的半衰期继续衰减，所以重启不会让刚被限流或配额用尽的账号立刻重新参与调度。变化先只做标记，约每 30 秒写一次变过的账号文件，退出时再写一次；刷新 Token、启用 / 禁用等本来就要重写文件的操作会顺带带上最新状态。控制台的导出、`/admin/accounts` 等接口不返回这一项。账号重新登录时保留额度读数，但去掉由旧 Token 引起的冷却。如果你手工改了某个账号文件、还没热重载，程序不会用状态写入覆盖它，等热重载读到改动后再写。
- 以下文件会被跳过并在运行日志中给出原因，不影响其他账号：JSON 无效、缺少 `id`、`proxy_url` 无效、一个文件里有多个账号（数组或 `{"accounts":[...]}`，请在控制台导入拆分）、`id` 与排在前面的文件重复。热重载时，原来由该文件提供的账号保持不变。
- 旧版单文件 `accounts.json` 不再读取，`accounts_file` 配置项也已移除（写在 `config.yaml` 里会让启动报未知字段）。迁移方法：启动新版本后在控制台「导入 JSON」中选择旧 `accounts.json` 文件导入，每个账号会拆成一个文件，ID、代理、内置技能状态均保留。
- 从没有 `data_dir` 的版本升级时，原来放在 `config.yaml` 旁边的 `accounts/`、`logs/`、`api_key.txt`、`api_key_policies.json`、`session_state_*.json` 需要移进 `data/`（或把对应配置项改成绝对路径）；请求日志索引里存的是相对路径，整个 `logs/` 目录搬过去后旧会话照常续接。

- **`proxy_url` 语义**：
  - `""`（留空或省略）：继承全局 `config.yaml` 中的 `proxy_url`。
  - `"direct"`：强制直连，绕过全局代理。
  - `"http://..."` / `"https://..."` / `"socks5://..."` / `"socks5h://..."`：该账号独占此出口代理（需包含显式端口）。
