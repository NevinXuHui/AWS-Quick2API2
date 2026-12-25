package config

import "strconv"

// defaultComments describe each key on the console's settings page. They
// describe this version, so the comments a file written for an older one
// carries (which may name retired keys or old behavior) are not shown; the
// file keeps them. They follow config.example.yaml.
var defaultComments = map[string]string{
	"listen_addrs": "监听地址，可同时监听多个网卡/端口（如本机回环 + Docker 网桥）。",
	"tls_cert_file": "内置 HTTPS 的证书链路径，与 tls_key_file 成对设置；两者都设置时所有监听地址改用 HTTPS（最低 TLS 1.2）。" +
		"写相对路径时按配置文件所在目录解析；前面已有 Nginx 等反向代理时留空。换证书后重启生效。",
	"tls_key_file": "内置 HTTPS 的私钥路径，见 tls_cert_file。",
	"trusted_proxies": "可信反向代理的 IP / CIDR 列表：只有直连对端在列表里时，才相信它传来的 client_ip_header、X-Forwarded-Proto 和 X-Forwarded-Host。" +
		"默认只信任本机回环；Docker 里 Nginx 在宿主机上时，只加 compose 网络的网关地址，不要加整个网段。",
	"client_ip_header": "只在直连对端属于 trusted_proxies 时采信的转发头，默认 X-Forwarded-For：从右往左读，跳过 trusted_proxies 里的跳，" +
		"第一个不受信的跳就是客户端；空跳或无法解析的跳按对端计算，其它转发头（如 X-Real-IP）一律不采信。" +
		"反代只设 X-Real-IP 而不转发 X-Forwarded-For 时填 X-Real-IP。allowed_ips、登录限流和请求日志都按这个地址匹配。",
	"data_dir": "数据目录：账号（accounts/）、自动生成的 API Key（api_key.txt）、Key 限制（api_key_policies.json）、会话状态、用量统计和请求日志（logs/）都放在这里，" +
		"备份或迁移只需复制这一个目录。相对路径按配置文件所在目录解析；同一个数据目录同时只能有一个进程使用。",
	"proxy_url":     "全局默认出口代理：http:// https:// socks5:// socks5h://，必须带端口；留空直连。在「账号池」里给单个账号设置的代理优先。",
	"user_locale":   "上报给上游的用户语言（BCP 47，如 zh-CN、en-US）。没有用户亲自输入的消息可参照时，模型按它选择回复语言。",
	"user_timezone": "上报给上游的用户时区（IANA 名称，如 Asia/Shanghai、Asia/Tokyo）。模型据此判断用户当地的日期和时间；请求日志的目录和文件名、导出文件名、告警里的时间也按它显示。",
	"max_concurrent_turns": "同时在 Quick 上运行的对话数上限；满了的请求排队等待，最多 60 秒后返回 429。" +
		"每个账号最多 5 条连接，实际并发还受可用账号数限制。",
	"max_account_rotations": "单个请求最多尝试的不同账号数，超过后直接返回最后一次上游错误，不再继续换账号；0 表示不设上限（跑满整个账号池，旧行为）。" +
		"同一账号内的 token 刷新/重试不算一次换账号。保存即生效。",
	"same_error_stop_count": "同一个请求在这么多个不同账号上连续收到完全相同的系统级错误（如 service_error）后提前停止换账号，直接返回该错误：" +
		"这种错误通常是请求内容本身触发的，换账号也不会恢复。连接失败、账号连接数超限、认证刷新、会话失效/卡死、工具注册被拒等" +
		"可能换个账号就恢复的失败不计入，仍按原有的有限重试/轮换处理。0 表示关闭这项检查。保存即生效。",
	"orphan_grace_sec": "等工具结果的会话，在同一个客户的另一条请求重发或替换了提出这些调用的那条消息（前面的历史相同）之后，还保留多少秒。" +
		"并行的子任务共用同一段历史，彼此的请求看起来就是这样；立刻退役会让它们各自把整段历史重新导入新会话，写一次几十万 token 的缓存。" +
		"超过这个时间还没收到结果的会话，在下一条这样的请求到来时退役。请求已带着这些调用自己的回复和结果（结果发到了别处）时不等，立刻退役。0 表示一律立刻退役。保存即生效。",
	"affinity_wait_sec": "会话已休眠在某个账号上、而该账号的连接全被占满时，请求最多等多少秒让出一条连接，等不到才换到别的账号（换号要把整段历史重新导入，写一次缓存）。" +
		"只有历史估算不少于 affinity_wait_min_tokens 时才等，更短的历史导入比等待便宜，仍然立刻换号。0 表示从不等待。保存即生效。",
	"affinity_wait_min_tokens": "估算的历史长度（token，按字节估算）不少于这个数，才值得为休眠会话等连接，见 affinity_wait_sec。保存即生效。",
	"billing_mode": "计费方式，决定返回给客户端的 usage、Key 的用量和总 Token 限额怎么算：" +
		"upstream 用 Quick 上游报的用量，里面含 Quick 自己约 5.8 万 token 的提示词和工具，以及导入、换账号、分段发送产生的缓存写入；" +
		"local 用网关自己数的客户端请求：输入按校准过的计数器数，再按客户端所用 API 的提示缓存规则（Anthropic 看 cache_control 断点，OpenAI 格式自动前缀缓存）" +
		"拆成缓存读、缓存写和输入，输出仍用上游数字。统计页的上游用量和成本两种方式下都不变；本地计数两种方式下都会算，记在请求记录里和上游用量对照。" +
		"单个 Key 可在「Key 限制」里另设。保存即生效。",
	"billing_no_cache": "本地计数不计算缓存：整个客户端请求的 token 都算作普通输入，不算缓存读和缓存写，也不保留提示缓存。" +
		"只影响本地计数（billing_mode 为 local 时 Key 的用量与计费、请求记录里与上游对照的本地数），Quick 上报的用量和统计页不变。保存即生效。",
	"log_retention_days": "请求日志（元数据，不含正文）最后一次写入后保留的天数，小于 0 永久保留。",
	"request_log_content": "额外记录对话正文：off 不记 / errors 只记失败请求 / all 记全部。正文保留 " + strconv.Itoa(ContentRetentionDays) +
		" 天（log_retention_days 更短时随它），连同图片和文件原样落盘、不脱敏，开启前请评估。",
	"request_history_days": "请求记录（Requests 页的历史，仅元数据、不含正文）保留的天数，按整天的文件删除，今天的文件不会被删；0 按 14 天，小于 0 无效。改动后重启生效。",
	"alert_webhook_url": "运维告警 Webhook（可选）：可用账号过少、额度快用完、试用快到期、账号掉线、同一自动识别的导入批次短时间内多个账号被停用等事件推送到这里，留空关闭。" +
		"飞书、钉钉、企业微信、Slack 的机器人地址按各自格式发送，其他地址收到通用 JSON。消息里可能包含账号邮箱。",
	"import_batch_bucket_sec": "自动按账号的导入时间（网关自己记录，不是人工标签）分桶聚合批次：同一个桶内的账号算同一批，桶宽这么多秒，按 UTC 对齐。" +
		"导入时间未知的老账号（这个字段加入前就已存在的账号）不参与任何批次。只影响下面两项批次级告警，不影响路由或调度。0 或不写按 300 秒（5 分钟）。",
	"batch_suspend_alert_count": "同一导入批次里，在 batch_suspend_alert_window_sec 秒内新出现这么多个账号被停用（auth_state=suspended）时，" +
		"额外发一条该批次的聚合告警（而不是刷一屏单账号 account_auth_lost），避免一次批量封禁淹没其它告警；0 关闭这项聚合告警，单账号告警仍然照发。",
	"batch_suspend_alert_window_sec": "batch_suspend_alert_count 判定用的时间窗口（秒），也用来给同一批次的聚合告警节流：" +
		"发过一次后，批次里再有账号被停用，至少要过这么多秒才会再提醒一次（带上最新数量）。0 或不写按 7200 秒（120 分钟）。",
	"account_priority_mode": "软调度策略（默认 off 保持原有按剩余额度、连接负载和健康度加权随机）：" +
		"off 不改变选择；observe 只记录策略会怎么选（tier/fallback、储备触发/阻止、简单请求命中），不改变路由结果；" +
		"soft 按下面各项开关实际改变候选池与优先级。大小写和首尾空白会归一化。保存即生效。",
	"reserve_fresh_enabled": "在 soft（observe 仅观测）下启用新号储备：导入后从未在本网关被选中的新号优先留作储备，" +
		"普通新会话优先在已使用/未知的存量候选里按原权重加权随机；存量不存在、空闲连接不足、预计月度 runway 不足或仍在滞回窗口内时才放开新号参与。" +
		"任何情况下不会因为储备造成池假性耗尽。保存即生效。",
	"fresh_reserve_min_runway_sec": "reserve_fresh_enabled 触发条件之一：存量候选（不含 fresh 与 drain）按月度用量估算的可支撑时间低于这么多秒时允许新号参与。" +
		"0 表示关闭 runway 触发条件；容量/runway 读数不可用时按保守策略允许新号参与。保存即生效。",
	"fresh_reserve_min_free_connections": "reserve_fresh_enabled 触发条件之一：存量候选的空闲 Quick 连接总数低于这个数时允许新号参与。" +
		"0 表示关闭空闲连接触发条件；连接负载读数不可用时按保守策略允许新号参与。保存即生效。",
	"drain_simple_enabled": "在 soft（observe 仅观测）下启用低余额池：保守判定为简单单轮请求（无工具、无继续对话、短输入输出、非思考/agent 任务）" +
		"优先从已使用且健康、月度剩余不超过 drain_max_monthly_left 且月度/会话剩余都不低于 drain_min_remaining_units 的账号里加权随机；" +
		"普通请求与粘性/继续对话请求不选低余额账号作为新会话账号：只要池里还有非低余额候选（即使当前连接已满，会按原逻辑排队等待），就不回退到低余额账号；只有池里确实只剩低余额候选时才回退。" +
		"被低余额池（drain）选中的简单单轮请求不会建立新的粘性绑定；其他请求保持原有粘性行为。保存即生效。",
	"drain_max_monthly_left": "低余额（drain）判定的月度剩余额度上限，单位与 Quick 的月度 quota 一致；默认 150，可在 observe 下按实际读数校准。" +
		"额度剩余必须大于 0 才能进入低余额池，因此 0 实际关闭低余额池。保存即生效。",
	"drain_min_remaining_units": "低余额账号进入 drain 池的最低安全余量：月度剩余和会话剩余都必须不少于这个值；" +
		"额度读数缺失、过旧或已跨重置窗口的账号不进入 drain。0 表示不额外保留余量（仍需读数有效且账号未耗尽）。" +
		"当前请求成本边界由 drain_max_input_tokens / drain_max_output_tokens 限制，drain_min_remaining_units 使用 quota 单位（两者不做单位换算，按 observe 校准）。保存即生效。",
	"drain_max_input_tokens": "简单单轮请求的预估输入 token 上限（沿用项目现有的字节/图片估算口径）；超过则不进入 drain 池。" +
		"0 表示关闭简单单轮分类，所有请求都按普通请求处理。保存即生效。",
	"drain_max_output_tokens": "简单单轮请求的客户端最大输出 token 上限（max_tokens 等）；未设置输出上限或超过该值都不进入 drain 池。" +
		"0 表示关闭简单单轮分类，所有请求都按普通请求处理。保存即生效。",
	"priority_hysteresis_sec": "soft 模式下，因容量、连接或 runway 不足打开新号参与后，至少保持这么多秒不再立即关闭，" +
		"避免每个请求在开关之间抖动。0 表示不做滞回保持，每次选择都重新判断。保存即生效。",
	"seamless_update": "无缝更新（仅 Linux / macOS，其他系统忽略）：进程分成主进程和工作进程，控制台一键更新时新版本先接管监听端口，旧版本继续把已有的请求跑完，更新期间不拒绝新连接，已经在跑的长流也不被掐断。" +
		"ps 里会看到两个进程；手动替换程序后给主进程发 SIGUSR2 触发更新；listen_addrs 和证书路径的改动仍需完整重启。默认开启，改动后重启生效。",
	"debug": "输出调试日志（帧摘要、重试细节），排查问题时打开。",
}

// DefaultComment is the built-in description of a key, or "".
func DefaultComment(key string) string { return defaultComments[key] }
