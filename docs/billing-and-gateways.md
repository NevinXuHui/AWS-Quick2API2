# 计费、网关与指标

接入 new-api 等聚合网关、`upstream` / `local` 两种计费方式、用量导出与对账、Prometheus 指标。　[← 返回 README](../README.md) · [文档索引](README.md)

本页包含：[接入 new-api 等聚合网关](#接入-new-api-等聚合网关)（渠道配置，以及建议设置与计量里的 `upstream` / `local` 两种计费方式）、[用量导出与对账](#用量导出与对账)、[Prometheus 指标](#prometheus-指标metrics)。`billing_mode` 和 `billing_no_cache` 本身是 `config.yaml` 的配置项，见[配置说明](configuration.md#configyaml-配置项)；单个 Key 可在控制台 [API Key 页](console.md#api-key-页)的「限制」里另设（计费方式和本地计数缓存）。


## 接入 new-api 等聚合网关

把 AWS-Quick2API 作为渠道接入 [new-api](https://github.com/QuantumNous/new-api)、One API、CLIProxyAPI 等聚合网关，让自己的应用或团队用一个入口、一套 Key 统一调用时，建议按下面配置。原因来自对 new-api 当前实现的核对：渠道错误会触发自动禁用和重试，用量字段决定计量。AWS-Quick2API 不提供账号，使用的 Quick 账号须是自己持有的，并遵守 AWS 的服务条款（见页首的合规声明）。

### 渠道配置

- **渠道类型**：OpenAI Compatible
- **Base URL**：`http://127.0.0.1:18082/v1`（若聚合网关运行在 Docker 容器内，可在 `listen_addrs` 中增加宿主机在 docker 默认网桥 `docker0` 上的地址如 `172.17.0.1:18082`，或直接填公网 HTTPS 地址；这与 `compose.yaml` 里本服务自己的网段无关，网关在自己的 compose 网络里时用 `docker network inspect <网络名>` 查到的网关地址）
- **API Key**：网关的推理 Key（`data/api_key.txt` 里自动生成的值，或 `api_keys` 中配置的值）
- **模型列表**：可直接拉取 `/v1/models`，或按需映射 `quick-fast`、`quick-balanced`、`quick-smart`；想让某个名字固定跑某个思考强度，在控制台"模型名称映射"里给对应行配一个固定强度即可（见[「思考强度」](models.md#思考强度)）

> 响应里的 `model` 是上游实际模型（如 `us.anthropic.claude-opus-5-5`），不是请求的 `quick-smart`。若聚合网关按响应的 `model` 计费或做模型映射，需要为这些名字配置对应规则，或改用请求的模型名计费。

### 建议设置与计量

- **自动禁用**：把 `401` 从该渠道的自动禁用状态码里去掉（默认只禁用 `401`），或直接关闭该渠道的自动禁用。AWS-Quick2API 的 `401` 只表示调用方 Key 过期或填错，不代表渠道失效；换 Key 或重启后第一次请求就可能把整条渠道禁用。
- **重试次数**：`RetryTimes` 至少设为 `1`。new-api 默认不重试；AWS-Quick2API 在账号轮换、临时超时等情况下需要一次重试才能落到健康的账号上。
- **`504` 不会重试**：new-api 把 `504` 列为永不重试。AWS-Quick2API 的 `504` 表示请求超过了时限（10 分钟，`max` 强度 30 分钟）或回复长时间没有进展，属于可重试的临时失败；在 new-api 的重试状态码里加上 `504`。
- **`Retry-After` 不被遵守**：AWS-Quick2API 在全部账号冷却时返回 `429` 并带 `Retry-After`，new-api 的重试不看这个头，会立即重试。把 `RetryTimes` 控制在 1–2 次，避免在冷却期空转。
- **渠道测试阈值**：`ChannelDisableThreshold` 默认 `5.0`，渠道测试连续失败会禁用渠道；AWS-Quick2API 的健康检查依赖至少一个可用账号，新部署或账号全部冷却时测试会失败，调大阈值或先加好账号再启用自动测试。
- **计费方式**（`billing_mode`，单个 Key 可另设）：
  - `upstream`（默认）把 Quick 报的用量原样转给客户端、记进 Key。其中有不少不是客户端发的：Quick 自己的提示词和工具每次模型调用约 5.8 万 token；大请求分段发送时每一段都再算一遍；会话导入、换账号、过期重建都要重新写一遍缓存；工具名和工具结果也被 Quick 包装过。
  - `local` 改用网关自己数的客户端请求：工具定义、系统提示、每条消息的文字、工具调用和工具结果，以及 `/v1/messages` 里客户端随助手消息发回的思考块（Anthropic 从 Claude Opus 4.5 起把之前各轮的思考留在上下文里，照提示计费），按下面的计数器数；图片按 Anthropic 的规则，宽 × 高 / 750，长边先缩到 1568 像素，最多 1600，拿不到图片原始字节时按 1600 算。数出的输入再按客户端所用 API 的提示缓存规则拆开，每个 Key 每个模型一份：`/v1/messages` 照 Anthropic，只缓存 `cache_control` 断点标记的前缀，最少 1024 token，在断点及其前 19 个块里找已缓存的最长前缀算缓存读，断点之间新增的算缓存写，`ttl: "1h"` 的写入单独报在 `cache_creation.ephemeral_1h_input_tokens`，5 分钟内（1 小时断点 1 小时内）没再用到就过期，每次命中重新计时；Chat Completions 和 Responses 照 OpenAI，自动缓存所有前缀，按 128 token 一档算缓存读，写入不另收费。最后一个断点之后的部分算普通输入：Claude Code 这类把断点打在最后一条消息上的客户端，输入通常是 0，每轮新增的内容都在缓存写里，和 Anthropic 官方 API 报的一样（官方报个位数）；完全不打断点的请求不缓存，每轮整段都算输入。请求详情的「缓存断点」一行列出请求带了几个 `cache_control`、计费用了几个：带 0 个说明断点没到网关，客户端没发或中转删了；带的比用的多，是有断点落在网关不用的地方（思考块、服务端工具块、对话中间的 `system` 消息、工具结果内部），或和别的断点合并了（系统提示的几个块、相邻的文字块）。输出仍用 Quick 报的数字，包括思考过程，只扣掉分段发送时 Quick 对每一段的确认回复。`count_tokens` 也改用同一个计数器。
 - 两种方式下都不计费的情况不变：本地应答的旁路请求和重复短请求、Quick 没跑模型就交出的排队工具调用（只报 1 / 1）、失败且 Quick 没报用量的请求。失败的请求不写虚拟缓存，下一次照样算缓存写入。失败或换号重试的 attempt 如果 Quick 已经报了用量，也累加进该请求的上游用量（`turn_end` 的 `usage` 与各 `attempt_end` 的 `usage` 都能看到；`upstream` 计费的 Key 按合计用量计费，`local` 仍只按本地计数计费）。
  - 计数器是在 Quick 上实测拟合的：把一段文本放进系统提示发一次，Quick 报的提示总量减去空文本时的总量，就是这段文本的 token 数。内置的校准测了 240 段真实文本（Go、TS/JS、Python、Markdown、中文文档、JSON、diff、命令输出、实际客户端的系统提示）和 28 段生成的特殊字符文本，5 折交叉验证：合计误差 −0.6%，单段平均误差 4.3%，90% 的文本在 8.8% 以内，最差 23.8%（TypeScript 声明文件）。Quick 各档位共用一个分词器。Quick 换了模型或分词方式后，用 `quick2api calibrate` 重新测，见 [「重新测量计数器」](accounts.md#重新测量计数器quick2api-calibrate)。
  - 注意：`local` 下记到 Key 上的用量少于账号池实际消耗的量，差额是 Quick 自身的开销；规划账号池容量时按统计页的上游用量，不要按 `local` 的计量。多个实例时同一个 Key 要固定落在同一个实例上。
  - 对照：两种方式下网关都算一份本地计数，`upstream` 的 Key 只记录、不计费，切到 `local` 之前可以先看两边差多少。控制台「请求记录」在上游 Token 旁多一列本地 Token，按本地计数计费的请求标「计费」，鼠标停在数字上显示输入、缓存读、缓存写、输出的拆分；「请求详情」两份都列出。请求日志的 `turn_end` 里 `usage` 是 Quick 报的，`local` 是本地计数，`billed_local: true` 表示按 `local` 计费。
  - 虚拟缓存跨重启：每分钟和退出时写进数据目录的 `prompt_cache.bin`，启动时读回并丢掉已过期的前缀，所以更新或重启后，进行中的对话照常按缓存读计。进程被强杀或断电时丢掉最近一分钟的写入，这些对话下一轮按缓存写入计。文件只存前缀的哈希、过期时间和「Key + 模型 + 协议」的哈希，没有对话内容和 Key；文件损坏时启动日志告警，缓存从空开始。
- **用量与计费**：OpenAI 格式的 `prompt_tokens` 已包含缓存读取与缓存写入，`prompt_tokens_details.cached_tokens`、`cache_creation_input_tokens` 和 `cache_write_tokens` 给出拆分；Anthropic 格式的 `input_tokens` 不含缓存，`cache_read_input_tokens` / `cache_creation_input_tokens` 单独计费。没有 5 分钟/1 小时缓存写入的拆分时，new-api 会把全部写入按 5 分钟档计价，1 小时缓存写入会少算。Quick 按每次模型调用报用量：分段发送时每一段是一条单独的用户消息，各报各的，网关逐项相加；同一条回复里有几帧用量时（中间调用了内置工具），只有一帧的每一项计数都不小于这条回复已计的用量、且费用在 1e-9 容差内不小于已计费用（小数额取绝对值，大数额按已计费用的相对值），才当作累计值替换，否则相加，同一笔用量不会算两次；判断不看 message id，同一 id 的两帧可能正是两次调用。反过来，后一帧若在每一项上都盖过前一帧，会被当作累计值而少算，这种情形没有在抓到的帧里出现过。回复被停止词或输出上限截断、或客户端在回复中途断开时，Quick 已报的用量（含分段）照常计入，还没报的那次调用按已收到的文字估算输出；Quick 一次都没报时，输入也按 `count_tokens` 的估算计入（`billing_mode: local` 时输入按本地计数和虚拟缓存计）。客户端断开的请求记为 `client_gone`（HTTP 499）。
- **调用方之间的数据隔离**：多个用户或应用共用同一个网关时，同一个 Quick 账号会轮流服务它们。网关建的会话都是无痕的，Quick 不会从中提取记忆（抽查过的账号里，每个只有 7 条账号自带的种子记忆，没有一条来自对话）；但模型文件工具写的 Agent Files 跨对话保留，一个调用方存的文件别的调用方能列出、读出。网关会在用过 Quick 自带工具的那一轮结束后、以及每 30 分钟删掉这些文件，所以池里只能放网关专用的账号。空间（Spaces）、应用等账号级资源要模型按调用方指示专门去建，网关没有清理。
- **`max` 强度的超时**：`max` 请求最长可运行 30 分钟，new-api 的渠道超时要不小于 1800 秒，否则 new-api 先断开。
- **错误文案**：发给客户端的错误只说明失败类型并带 `(request id: …)`，不含上游厂商、账号或凭据信息；原始错误在服务端日志和「请求日志」里按该 request id 可查。


## 用量导出与对账

用量数据有三个出口，都不含令牌或密钥，接口的完整参数见 [HTTP 接口速查](api.md#web-控制台与管理接口)：

- **Key 自查**：`GET /v1/key`（`Bearer <api_key>`）返回**本 Key** 的限额与用量：模型白名单、到期时间、日请求数、Token 配额、并发与 RPM、实际生效的计费方式（`billing_mode`），以及今日 / 本月用量；没有策略的 Key，各项 limit 为 `null`（不限）。
- **按 Key 导出 CSV**：`GET /admin/keys/<id>/usage.csv` 导出该推理 Key 最近 31 天按实际服务模型拆分的每日用量（`day,model,requests,input_tokens,cache_read_tokens,cache_write_tokens,output_tokens`）；控制台 [API Key 页](console.md#api-key-页)每个 Key 旁有「CSV」按钮，列表同时显示今日和本月合计。
- **与上游对账**：`GET /admin/usage/reconcile` 把账号的配额读数和两条拟合公式的预测对照，用来核对网关统计与 Quick 实际扣减的差距（比值 = 实际 ÷ 预测，约为 1 即对得上）。月度（agent 分钟）：用量（秒）= 0.75 × 首字前耗时 + 0.50 × 首字后耗时 + 缓存读 Token ÷ 160000 + 缓存写 Token ÷ 12500，每 60 秒为 1 单位（首字前耗时从尝试开始算到第一段回复文字，思考也算在内；首字后耗时从第一段文字算到尝试结束）；会话是 5 小时滚动窗口（Quick 不报告重置时间，旧的用量会自己滚出窗口）：用量（秒）= 0.00475 × 输出 Token + 1.93e-5 × 缓存读 Token + 1.30e-4 × 缓存写 Token，每 180 秒为 1%，每个读数都和滚动 5 小时的预测值相比，账号要有满 5 小时的请求记录才算样本。两条公式按每次尝试算在实际跑它的账号上，失败的、被重试换到别的账号的尝试也算。月度用量是 Quick 晚几分钟、成批记上的：最后一次请求之后不久涨上来的用量记作「晚记账」（`late_units`），归到之前的流量上，计入比值；更晚、期间没有请求的才是网关外用量（网页版 Quick 或别的网关），不计入比值。公式的系数来自对试用账号的探测，是近似值，比值只作参考。`GET /admin/usage/accounts` 则给出每个账号用过哪些模型，以及各自的请求、输入/输出/缓存 Token、缓存命中率、成本和耗时；控制台「用量统计」页的「账号 × 模型」视图用的就是它。


## Prometheus 指标（`/metrics`）

`GET /metrics` 输出 Prometheus 文本格式（无第三方依赖），只接受管理员会话或管理 Key（`admin_api_keys`），抓取端用 Bearer：

```yaml
scrape_configs:
  - job_name: quick2api
    metrics_path: /metrics
    authorization:
      credentials: "<admin_api_key>"
    static_configs:
      - targets: ["127.0.0.1:18082"]
```

指标：`quick2api_build_info`、`quick2api_requests_total`（protocol/status/code/model，模型标签在 Quick 报告实际模型时用它，否则用请求解析到的档位 ID（如 `quick-smart`），两者都没有时用 `unknown`；绝不使用客户端自己写的模型名，标签值会截断清洗）、`quick2api_request_duration_seconds` 与 `quick2api_ttft_seconds`（按 protocol 的直方图，桶 0.5–600 秒）、`quick2api_tokens_total`（kind=input/cache_read/cache_write/output, model）、`quick2api_accounts{state}`、`quick2api_connections_active`、`quick2api_capacity_monthly_units_left` / `_burn_per_hour` / `_runway_hours`（未知时不输出该样本）、`quick2api_alerts_sent_total{event}`。请求计数只覆盖进入完成流程的请求；在 `internal/quick` 里没有新增计数器。

计数器在请求结束时记录。`POST /admin/metrics/reset` 清空控制台的统计与请求列表，但**不清空** Prometheus 计数器：它们是只增不减的累计值，由 Prometheus 自己按抓取区间求速率，重启进程后才从零开始。

示例告警规则：

```yaml
groups:
  - name: quick2api
    rules:
      - alert: Quick2APIRunwayLow
        expr: quick2api_capacity_runway_hours < 24
        for: 30m
        annotations:
          summary: "Quick 月度额度跑道不足 24 小时"

      - alert: Quick2APIHigh5xx
        expr: |
          sum(rate(quick2api_requests_total{status=~"5.."}[10m]))
            / sum(rate(quick2api_requests_total[10m])) > 0.10
        for: 10m
        annotations:
          summary: "Quick2API 5xx 比例超过 10%"
```
