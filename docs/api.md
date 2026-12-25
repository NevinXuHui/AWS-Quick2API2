# 客户端调用与 HTTP 接口

curl / Python 调用示例、Claude Code 与 Codex 的兼容说明，以及公开接口与 `/admin/*` 管理接口速查。　[← 返回 README](../README.md) · [文档索引](README.md)

## 客户端调用示例

以下示例的 Key 都是推理 Key（`data/api_key.txt` 里自动生成的值，或 `api_keys` 中配置的值）。Claude Code 与 Codex 的配置片段见[快速开始](getting-started.md#接入-claude-code-与-codex)；接入 new-api 等聚合网关见[计费、网关与指标](billing-and-gateways.md#接入-new-api-等聚合网关)。

### `curl` 流式调用（含思考过程）

```bash
# API_KEY：data/api_key.txt 里自动生成的 Key，或 api_keys 里配置的 Key
export API_KEY="$(cat data/api_key.txt)"

curl -N http://127.0.0.1:18082/v1/chat/completions \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "quick-smart",
    "reasoning_effort": "high",
    "stream": true,
    "stream_options": {"include_usage": true},
    "messages": [
      {"role": "user", "content": "简述 Go 中 channel 与 mutex 的选型原则"}
    ]
  }'
```

### Python（OpenAI SDK）

```python
import os

from openai import OpenAI

client = OpenAI(
    base_url="https://quick.example.com/v1",
    api_key=os.environ["QUICK2API_API_KEY"],  # 推理 Key
)

resp = client.chat.completions.create(
    model="quick-balanced",
    reasoning_effort="medium",
    messages=[{"role": "user", "content": "Hello!"}],
)
print(resp.choices[0].message.content)
```


## HTTP 接口速查

### 公开 / 兼容接口

| 方法与路径 | 鉴权 | 说明 |
| :--- | :--- | :--- |
| `GET /healthz` | 无（输出按调用方不同） | 匿名的远程调用者只得到 `{"status","service"}`。完整信息（版本、可用账号数 `enabled_accounts`、活跃连接数、复用中的云端会话数与上游状态）只返回给：直接来自本机回环地址、且不带转发头的请求；已登录的控制台会话；带管理 Key（`admin_api_keys`）的请求。经反向代理转发的匿名请求带有转发头，同样只得到精简输出 |
| `GET /v1/models` | `Bearer <api_key>` | 返回可用模型列表 |
| `GET /v1/models/{id}` | `Bearer <api_key>` | 查询单个模型信息 |
| `GET /v1/key` | `Bearer <api_key>` | 查询**本 Key** 的限额与用量：模型白名单、到期时间、日请求数、Token 配额、并发与 RPM、实际生效的计费方式（`billing_mode`）和本地计数缓存开关（`billing_no_cache`），以及今日 / 本月用量。没有策略的 Key，各项 limit 为 `null`（不限）；不会返回 Key 本身或其他 Key |
| `POST /v1/chat/completions` | `Bearer <api_key>` | OpenAI Chat Completions（流式/非流式） |
| `POST /v1/messages` | `Bearer <api_key>` 或 `x-api-key` | Anthropic Messages（流式/非流式，Claude Code 可用） |
| `POST /v1/messages/count_tokens` | 同上 | token 估算（响应头 `x-quick2api-token-count: estimated`）：计费方式为 `upstream` 的 Key 得到按字节的保守估算，`local` 的 Key 得到计费用的本地计数 |
| `POST /v1/responses` | `Bearer <api_key>` | OpenAI Responses（流式/非流式，Codex 可用） |
| `GET /v1/responses/{id}` | `Bearer <api_key>` | 取回由同一 Key 创建、仍在内存中的 Responses 响应；保留期是最后一次使用后 1 小时，读一次就重新计时（`get` 把整条链上的每个条目都延长，按 `previous_response_id` 回溯时同样如此） |
| `DELETE /v1/responses/{id}` | `Bearer <api_key>` | 删除该响应；之后再用它的 `previous_response_id` 会返回 `previous_response_not_found` |

三个对话接口共用同一条会话通道：工具调用是 Quick 的结构化 `tool_call`，历史前缀命中后复用同一个云端会话。工具调用 ID 原样是 Quick 给的 UUID；前面的转发层或客户端给它加上 `toolu_`、`call_` 或 `fc_` 前缀、去掉连字符或改了大小写再发回来时，匹配历史和对应工具结果都按原 ID 算，发回 Quick 的仍是它自己的 ID，会话照常复用。历史别处被客户端改动、哈希对不上时，只要最后一条的工具结果正好回答某个等待中会话的全部工具调用，且账号、档位、system 与工具定义相同，也接着用那个会话（请求日志里 `reason` 记为 `tool_ids`），之后按客户端的历史续接。客户端压缩过历史时例外：请求里发起这些调用之前的历史和那个会话对不上，消息变少了，或者更早的消息被改过（pi 自动压缩后只留摘要和最近的消息，等待中的工具调用也在其中；Kilo 在两次工具调用之间把旧的工具结果清空），会话里却还留着原来的内容，接着用的话模型照旧读它们，报回的用量也降不下来，客户端看到上下文没有变小，每轮都再压缩一次。这时网关关掉那个会话，把客户端的历史导入新会话（`reason` 记为 `compacted`）。只是回显的回复不一样（Claude Code 会去掉 Bash 命令开头的 `cd <目录> && `），或者发起调用的那条消息有改动，仍接着用原会话。这个判断不认任何客户端的摘要格式，只比对历史。

未命中时历史导入新的云端会话。Quick 的历史只能表示「助手先文本后工具调用、下一条用户消息先给出全部工具结果再写文本」的形状：有 `tool_use` 却缺对应 `tool_result`、同一轮助手消息在 `tool_use` 之后还有文本、用户文本插在工具结果之前、工具结果含文本和图片以外的块、同一轮重复的 `tool_use` ID，都会直接返回 400（`invalid_request`）而不是改写历史，也不会换账号重试。思考块（含签名 / `redacted_thinking`）照常丢弃；历史中的图片无法回放，纯图片的用户消息以占位文本导入。

Quick 拒绝登记请求里的工具时（`putOutpost` 返回 401、403、429 以外的 4xx），网关换一个账号再试一次；还被拒绝就返回 400（`invalid_request`，提示工具定义被拒），不再继续换号。Quick 给出的原因记在服务端日志和请求日志里。

### 客户端兼容说明

Claude Code 与 Codex 的接入配置见[快速开始](getting-started.md#接入-claude-code-与-codex)。下面是网关为这两类客户端做的兼容处理。

**Claude Code**（新版本）：对话中的 `role: "system"` 消息会以 `<system-reminder>` 文本并入相邻的 user 轮（位于 `tool_result` 之后），不改动系统提示词以保持会话复用；带 `clear_at: "next_user_message"` 且之后已有 user 轮的会被丢弃，剩余运行预算（`<total_tokens>…`）提示被忽略，`tool_addition` 声明的工具会追加注册。`cache_control`、`context_management`、`mcp_servers`、`container` 等第一方字段被忽略；纯文本 `document` 转为正文，PDF 等无法读取的文档保留占位提示；`thinking` / `redacted_thinking` 与服务端工具块（`server_tool_use`、`web_search_tool_result` 等）不回放。

**Codex**：`previous_response_id` 现在可用：网关在内存里保留响应，只记录本轮新增的输入并指向上一轮，按需回溯整条链；保留期是最后一次使用后 1 小时，每次回溯或 GET 都把整条链重新计时，所以进行中的 agent 不会丢掉根响应。总量 64 MB，单个 Key 最多 16 MB；超出时先丢该 Key 最旧的条目，仍超出再按全局最旧丢。单个响应超过一个 Key 的份额（16 MB）时不存储，它的 id 当作不存在：`previous_response_id` 返回 400 `previous_response_not_found`，GET 返回 404，该 Key 的其他条目不受影响。回溯没有固定的跳数上限，只受存储的条目数限制。条目只对创建它的 Key 可见，过期、被淘汰或祖先已被淘汰时同样返回 400 `previous_response_not_found`，此时请重发完整输入。`conversation` / `prompt` 这类需要服务端状态的字段仍返回 400。

Codex 的工具会按 Quick 能接受的形式展开后注册：`namespace` 工具（如 MCP 服务器）中的每个子工具扁平化为 `<namespace>__<name>`（命名空间以 `_` 结尾时直接拼接；含非法字符或超过 64 字符的名字会替换字符并追加哈希后缀），模型发起的调用会还原为原始的 `name` + `namespace` 与 `function_call` / `custom_tool_call` 类型；`custom`（自由格式）工具改为单个 `input` 字符串参数，其 `format` 中的语法（如 lark grammar）会写入工具描述供模型遵循。`web_search`、`file_search` 等托管工具由 OpenAI 服务端执行，会被直接忽略；扁平化后名字冲突、嵌套命名空间返回 400。

### Web 控制台与管理接口

以下 `/admin/*` 接口支持 **管理员会话 Cookie（非 GET 需附带 `X-Requested-With: quick2api-ui`，且 `Origin` / `Referer` 必须是控制台自身地址）** 或 **`Authorization: Bearer <admin_api_key>`**（`x-api-key` 亦可，Key 来自 `admin_api_keys`）。`api_keys` 中的推理 Key 不能调用这些接口：旧版本允许，升级后脚本需改用 `admin_api_keys`。标「**仅管理员会话**」的几项例外——它们能读取或交出密钥、对话正文、更新程序，管理 API Key 会被拒绝（`403 admin_session_required`）。

| 方法与路径 | 说明 |
| :--- | :--- |
| `GET /`、`GET /admin`、`GET /admin/` | Web 管理控制台入口 |
| `POST /admin/auth/login` | 管理员登录（`{"username":"root","password":"...","remember":false}`） |
| `POST /admin/auth/logout` | 退出登录并吊销当前会话 |
| `GET /admin/auth/me` | 查询当前登录状态 |
| `GET /admin/status` | 获取账号池实时状态与配额快照（附加 `?usage=1` 立即向远端拉取最新配额） |
| `POST /admin/keys/copy` | `{"id":"<key id>"}`，返回 `{"key":"…"}` 完整推理 Key；仅限控制台登录会话（管理 Key 会被拒绝），仅在点「复制」时调用 |
| `GET /admin/info` | 控制台用的常量：版本、提交、`request_log`、`request_log_content`、`request_log_content_days`、是否管理员会话；不含账号列表，几乎没有开销 |
| `GET /admin/accounts` | 账号列表，服务端筛选/排序/分页：`q`（邮箱、名称、ID、代理、区域、错误的子串）、`state`（逗号分隔：`available` `rate_limited` `session_quota` `monthly_quota` `subscription_expired` `auth` `disabled`）、`region`、`sort`（`email` `state` `monthly_percent` `session_percent` `cooldown` `access_expires` `preload_miss`）、`order`、`page`、`page_size`（默认 50，最大 500）。每项带派生的 `state`，不含租户、内置技能、设备记录（用 `/detail` 取）；同时返回全池 `summary` |
| `GET /admin/accounts/detail?id=` | 单个账号的完整状态，含租户、内置技能、设备记录 |
| `GET /admin/accounts/summary` | 全池摘要：各状态数量、配额合计、区域分布、下次配额重置时间、刷新令牌即将到期数、提醒列表（`pool_empty` `pool_low` `quota_exhausted` `auth_attention` `subscription_expired` `refresh_expiring` `preload_misses` `upstream_degraded` `served_model_drift:<mode>`），以及活跃连接/会话与上游健康；轮询用它代替 `/admin/status` |
| `POST /admin/accounts/bulk` | 批量操作（`{"action":"enable" \| "disable" \| "delete" \| "reset-cooldown" \| "set-proxy" \| "refresh-usage" \| "clean-outposts","ids":[…]}` 或 `"filter":{"q","state","region"}`，二选一；`set-proxy` 另带 `proxy_url`）。一次最多 1000 个 id；`delete` 按筛选时筛选不能为空；`refresh-usage` 一次最多 100 个。`clean-outposts` 在后台清理这些账号的设备记录，规则与后台定期清理相同，同时清理 4 个账号；马上返回 `202`，`succeeded` 是已排队的账号数，`skipped` 是跳过的（`busy` 正在读取或清理、`unusable` 不存在、已禁用或需重新登录），进度看账号状态里的 `outposts_busy` 和 `/admin/accounts/summary` 的 `outposts_busy`（正在读取或清理的账号数）。部分失败也返回 200，失败项在 `failed`（最多 50 条，总数见 `failed_total`） |
| `GET /admin/accounts/export` | 按与列表相同的筛选导出账号清单：`format=csv`（默认，带 UTF-8 BOM）或 `json`；不含令牌与密钥 |
| `GET /admin/metrics` / `POST /admin/metrics/reset` | 查询或重置 24h 趋势、模型与账号用量统计（重启后保留） |
| `GET /admin/usage/accounts` | 每个账号用了哪些模型，以及各自的请求、输入/输出/缓存 Token、缓存命中率、成本、流式和带工具请求数、耗时；参数 `q`（邮箱、名称或 ID 的一部分）、`account_id`（精确一个）、`sort`（`output_ms` 默认、`requests`、`tokens`、`cost`、`errors`、`avg_output_ms`、`avg_latency_ms`）、`limit`（默认 50，最多 500）。耗时分首字延迟（请求到第一个字）和输出耗时（第一个字到回复结束），没有产出的请求只计入总耗时。每个账号最多保留 64 个模型名，超出的并入 `(other)`。按模型记录上线前的请求只有账号合计，作为 `legacy: true` 的一行（`(pre-breakdown)`）列在模型里，没有成本和耗时拆分，所以账号合计与 `GET /admin/metrics` 的 `by_account` 一致 |
| `GET /admin/usage/reconcile` | 把账号的配额读数和两条拟合公式的预测对照，返回 `model`（当前使用的系数）、`monthly` 与 `session` 两份汇总、按模型的行和按账号的行；比值 `ratio` = 实际 ÷ 预测，约为 1 说明对得上。月度（agent 分钟）：用量（秒）= 0.75 × 首字前耗时 + 0.50 × 首字后耗时 + 缓存读 Token ÷ 160000 + 缓存写 Token ÷ 12500，每 60 秒为 1 单位（首字前耗时从尝试开始算到第一段回复文字，思考也算在内；首字后耗时从第一段文字算到尝试结束）；会话是 5 小时滚动窗口（Quick 不报告重置时间，旧的用量会自己滚出窗口）：用量（秒）= 0.00475 × 输出 Token + 1.93e-5 × 缓存读 Token + 1.30e-4 × 缓存写 Token，每 180 秒为 1%，每个读数都和滚动 5 小时的预测值相比，账号要有满 5 小时的请求记录才算样本。两条公式按每次尝试算在实际跑它的账号上，失败的、被重试换到别的账号的尝试也算。月度用量是 Quick 晚几分钟、成批记上的：最后一次请求之后不久涨上来的用量记作「晚记账」（`late_units`），归到之前的流量上，计入比值；更晚、期间没有请求的才是网关外用量（网页版 Quick 或别的网关），不计入比值（`outside_*` 为网关外用量）。公式的系数来自对试用账号的探测，是近似值，比值只作参考。参数 `q`、`account_id`、`limit` 只缩小账号列表，汇总与按模型的行始终覆盖全部账号；`sort`：`units` 默认、`ratio`、`windows`、`outside` |
| `GET /admin/keys/<id>/usage.csv` | 导出该推理 Key 最近 31 天按实际服务模型拆分的每日用量（`day,model,requests,input_tokens,cache_read_tokens,cache_write_tokens,output_tokens`）。`<id>` 是控制台 Key 后面的 `#id`（Key 的哈希前缀）；管理员会话或管理 Key 均可。Key 列表同时显示今日和本月合计 |
| `GET /admin/logs` / `POST /admin/logs/clear` | 查询（支持 `since`/`level`/`tag`/`q`/`limit`）或清空脱敏运行日志 |
| `POST /admin/reload` | 零停机热重载账号目录；返回中的 `skipped` 列出无法读取的文件及原因 |
| `GET /admin/config` | 读取 `config.yaml` 各项的当前值、生效方式、环境变量锁定与文件哈希；API Key 只返回打码形式，不返回管理员密码 |
| `PUT /admin/config` | 修改配置项（`{"hash","values":{"key":value}}`）：校验、只改写对应行、生效；返回 `applied`（已生效）与 `restart`（重启后生效）；文件在读取后被改过返回 `409` |
| `POST /admin/config/reload` | 按磁盘上的 `config.yaml` 重新应用配置（手工编辑后使用），返回同上 |
| `POST /admin/config/retired` | 从 `config.yaml` 删掉已停用的配置项和写在它们上面的注释（`{"hash"}`），其余内容原样保留，返回同上；已停用的环境变量不在文件里，不受影响 |
| `POST /admin/config/keys` | 生成或吊销推理 / 管理 Key（`{"hash","kind":"api_keys" \| "admin_api_keys","action":"create" \| "revoke","id"}`）；新 Key 只在本次响应中返回（**仅管理员会话**） |
| `POST /admin/config/password` | 修改管理员密码（`{"hash","current","new"}`，新密码至少 12 个字符），其他控制台会话退出（**仅管理员会话**） |
| `POST /admin/oauth/login` | 发起一次登录（`{"id","proxy_url","provider","region"}`，均可选；`provider` 为 `social` 默认或 `enterprise`，企业 SSO 时 `region` 默认 `us-east-1`），返回 `login_id`、登录链接 `url`、`provider` 与 `redirect_uri`；个人账号默认作用域 `quicksight:read_write`，企业 SSO 使用 AIDP PKCE 发现流程 |
| `GET /admin/oauth/login?login_id=` | 查询登录进度：`phase` 为 `login` / `authorize` / `saving` / `done` / `failed`，`callback_port` 为本次登录的回环端口，`authorize` 阶段附 `authorize_url`，`done` 时附入库的账号、`added` 与初始配额结果 |
| `POST /admin/oauth/paste` | 浏览器不在网关机器上时提交它停住的本机地址（`{"login_id","url"}`），返回同上；不属于当前步骤的地址（另一个登录、顺序颠倒、授权页本身、登录链接本身、缺 `code`）返回 400 `oauth_paste_rejected`，登录继续 |
| `POST /admin/oauth/cancel` | 取消一次登录（`{"login_id"}`） |
| `POST /admin/accounts/import` | 导入账号（`{"payload": ..., "files":[{"name","payload"}], "proxy_url": "..."}`）：`payload` 为粘贴的 JSON，`files` 为选择的文件，每项可以是单账号对象、数组或 `{"accounts":[...]}`；出错时指出具体文件 |
| `POST /admin/accounts/proxy` | 修改单账号出口代理（`{"id","proxy_url"}`）并立即断开旧连接 |
| `POST /admin/accounts/probe-proxy` | 经指定账号出口探测公网 IP 与延迟（`{"id"}`） |
| `POST /admin/accounts/toggle` | 启用或禁用指定账号（`{"id","disabled"}`） |
| `POST /admin/accounts/delete` | 永久删除指定账号（`{"id"}`）并原子持久化 |
| `POST /admin/accounts/reset-cooldown` | 清除单个账号（`{"id"}`）或全部账号（`{}`）的冷却状态 |
| `POST /admin/accounts/cloud-skills` | 检查、全部关闭或还原账号的 Quick 内置技能（`{"id","action":"check" \| "disable" \| "restore"}`）；关闭约需 1 分钟，同一账号同时只运行一个操作 |
| `POST /admin/accounts/outposts` | 只读：读取账号在 Quick 里的全部设备记录并按类型计数（`{"id"}`），结果放进账号状态的 `outposts` 字段，控制台「账号池」的「设备记录」一行用它；不删除任何记录，同一账号同时只运行一个读取或清理，记录多时约需 1 分钟 |
| `POST /admin/accounts/outposts/clean` | 立即清理单个账号（`{"id"}`）里已确认无用的设备记录，规则与后台定期清理相同（离线超过 1 小时的网关设备和空记录；官方客户端、在线的、其他名字的、本网关仍持有的一律保留）。清理在后台进行（每条约 1 秒，最长 2 小时），马上返回 `202`，账号状态里 `outposts_busy` 为 `true`，`outposts` 的数字随进度更新，结束后 `outposts_busy` 消失。该账号的设备记录正被读取或清理时返回 `409`；网关退出时清理中止 |
| `GET /admin/logs/export?days=` | 下载运行日志缓冲与最近 `days`（默认 1）天请求日志元数据的 ZIP；不含对话正文 |
| `GET /admin/debug/pprof/` | Go 运行时性能分析（标准库 `net/http/pprof`）：根路径列出各项；`profile?seconds=60` 采集 60 秒 CPU（默认 30 秒），另有 `heap`、`allocs`、`goroutine?debug=2`、`trace?seconds=5` 等，用法同标准库；采集期间多占少量 CPU。例：`curl -H "Authorization: Bearer <admin_api_key>" -o cpu.pprof "http://127.0.0.1:18082/admin/debug/pprof/profile?seconds=60"`，再 `go tool pprof -top cpu.pprof` |
| `POST /admin/logs/clear` | 清空运行日志缓冲 |
| `POST /admin/metrics/reset` | 清零请求计数与延迟统计（`/admin/metrics` 的累计值），账号与 Key 的用量不受影响 |
| `POST /admin/config/key-policy` | 设置或清除一个推理 Key 的限制，或重置其用量（`{"id","action":"set" \| "clear" \| "reset_usage","policy":{...}}`，Key 以控制台 id 指定；**仅管理员会话**）。`policy.account_routing` 可选：`{"mode":"fixed"\|"weighted","accounts":["账号ID"],"weights":{"账号ID":3},"shared":false}`；默认独占绑定，所选账号从全局池及其他 Key 候选中移除；`shared: true` 为共享白名单；`fixed` 允许一个或多个账号且不带权重（池内按现有调度权重随机），`weighted` 允许一个或多个账号并可为所选账号设置正整数权重。`policy.model_account_routing` 可选数组为按模型覆盖：`[{"model":"quick-fast","mode":"weighted","accounts":["账号ID"],"weights":{"账号ID":3},"shared":false}]`；`model` 支持 `*`/`?` 通配，按请求模型名或解析后的 tier ID 匹配（精确匹配优先于通配），未匹配的模型使用 `account_routing` 默认路由；独占账号仍按 Key 汇总绑定并参与全局冲突校验 |
| `GET /admin/config/key-routing-options` | 列出控制台账号路由选择器可用的账号、状态、标签、独占绑定到的 Key（`exclusive_key`），以及模型选项列表（`models`：`{name,tier?,kind}`，`kind` 为 `tier` 的三个底层模型或 `route` 的已配置模型别名）；**仅管理员会话** |
| `GET /admin/playground/models` | 控制台 Playground 的模型列表，不消耗推理 Key（**仅管理员会话**） |
| `POST /admin/playground/chat` | 控制台 Playground 发起一轮对话（请求体同 `/v1/chat/completions`，可用 `stream` 和 `reasoning_effort`），不消耗推理 Key；响应头 `X-Request-Id` 可在请求详情里查到这一轮由哪个账号处理（**仅管理员会话**） |
| `GET /admin/requests/media?id=&digest=` | 取回某条请求携带的图片或文件，按正文行里的摘要定位，受 `request_log_content` 约束（**仅管理员会话**） |
| `GET /admin/update/check` | 查询当前版本与最新 Release，以及能否一键更新（**仅管理员会话**） |
| `POST /admin/update/apply` | 安装控制台展示过的 Release（`{"tag"}`，必须仍是最新），随后重启（**仅管理员会话**） |
| `GET /admin/requests` | 分页查看请求历史（只有元数据，不含对话正文），按时间从新到旧，保留 `request_history_days` 天（默认 14）。参数都可选：`limit`（默认 50，最大 200）、`cursor`（上一页返回的 `next_cursor`，原样传回）、`model`（精确匹配请求模型或统计模型标签）、`status`（`ok`、`err` 或 `interrupted`）、`session`（会话 ID）、`q`（不区分大小写，匹配请求 ID、账号、会话、模型、请求模型、实际服务模型）。返回 `entries`（与 `/admin/metrics` 的 `recent` 同结构；`requested_model` 是客户端请求的模型名，`model` 是统计分组标签，`served_model` 是 Quick 实际返回的原始模型 ID）、`next_cursor`（空表示没有更早的记录）、`retention_days`、`scan_limited`（为 `true` 表示筛选条件太严、扫描到上限就停了，用 `next_cursor` 继续找）。`cursor` 无效返回 `400 invalid_cursor`。重置统计不影响请求历史 |
| `GET /admin/requests/inflight` | 查看正在处理、还没结束的请求（只在内存里，不落盘）。返回 `in_flight`（最久的在前，最多 200 条；每条有 `id`、`started_at`（Unix 秒）、`elapsed_ms`、`model`、`account_id`、`stream`、`session_id`，没选定账号或没开请求日志时对应字段为空）、`total`（总数）和 `server_time`（Unix 毫秒）。不含对话正文。请求结束就从列表里消失，再去 `/admin/requests` 里找 |
| `GET /admin/requests/detail?id=&session=` | 查看单个请求的日志元数据：该请求的全部事件行、所用的推理 Key（名称、脱敏后的 Key 和编号；已吊销的只有编号）与所在会话最近 200 轮概览，不含对话正文。只按 `id` 只能查本次启动以来最近 4096 个请求；重启之前的请求带上它所在的会话 ID（`session`，格式 `[A-Za-z0-9_-]{1,64}`，格式不对返回 `400 invalid_session`），就从该会话的日志文件里找，日志过期后查不到 |
| `GET /admin/requests/content?id=` | 查看单个请求记录的对话正文（管理员会话或管理 Key，需开启 `request_log_content`） |
| `GET /admin/requests/search?q=` | 在已记录的对话正文里搜索（管理员会话或管理 Key，需开启 `request_log_content`）：`q`（必填，最长 200 字，不区分大小写的子串）、`scope`（空 / `input` / `reply`）、`since`（Unix 秒，只搜这之后写入的正文）、`limit`（默认 50，最大 200）。返回 `hits`（每处命中：`req`、`sid`、`t`、`role`、`reply`、`message`（在请求里的位置，与 `/requests/detail` 的消息事件一一对应）、`block`、`block_type`、`before` / `match` / `after`、`count`、`detail`）、`scanned_files`、`total_files`、`truncated`（空，或 `hits` / `files` / `bytes` / `timeout`，说明为什么没搜完）、`mode`、`content_days`、`elapsed_ms`。最多同时 2 个搜索，超出返回 `429 search_busy`。每个命中都会登记到请求索引，重启之前的请求也能用 `/requests/detail` 打开 |
