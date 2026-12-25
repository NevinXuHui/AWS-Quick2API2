import { useEffect, useState, type SyntheticEvent } from "react";
import { Link } from "react-router-dom";
import { api, errMessage, ApiError } from "../api";
import { useApp, usePoll } from "../store";
import { t } from "../i18n";
import { fmtCompact, fmtFullDateTime, fmtNum, formatEdition, formatPlanName, shortAccountId } from "../format";
import { Modal } from "../components/Modal";
import { BILLING_MODES, NewKeyDialog, rich, type KeyAccountRouting, type KeyLimits, type KeyList, type KeyModelAccountRouting, type KeyRoutingAccount, type KeyRoutingModelOption, type KeyRoutingOptions } from "../components/KeyParts";
import { Button, Empty, ErrorLine, Field, IconButton, Pill, copyText } from "../components/ui";

interface KeysConfig {
  hash: string;
  api_keys: KeyList;
}
type KeyItem = KeyList["keys"][number];

const BLOCKED: Record<string, string> = { expired: t("已过期"), daily_requests: t("今日请求已用完"), total_tokens: t("Token 已用完") };

const ARN_PREFIX = /^arn:[^:]+:quicksight:/i;

/** Display label for the routing picker without exposing a full QuickSight ARN. */
function routingAccountLabels(acct: KeyRoutingAccount): { name: string; sub: string } {
  const clean = (value?: string) => {
    const v = (value ?? "").trim();
    return v && !ARN_PREFIX.test(v) ? v : "";
  };
  const shortID = shortAccountId(acct.id);
  const email = clean(acct.email);
  const name = clean(acct.display_name) || email || shortID;
  const sub = email && email !== name ? email : shortID !== name ? shortID : "";
  return { name, sub };
}

type RouteMode = "" | "fixed" | "weighted";

interface RouteDraft {
  mode: RouteMode;
  accounts: string[];
  weights: Record<string, string>;
  shared: boolean;
}

interface ModelRouteDraft {
  id: number;
  model: string;
  routing: RouteDraft;
}

let nextModelRouteId = 0;

function emptyRouteDraft(mode: RouteMode = ""): RouteDraft {
  return { mode, accounts: [], weights: {}, shared: false };
}

function draftFromRouting(ar?: KeyAccountRouting | null): RouteDraft {
  const mode = ar?.mode === "fixed" || ar?.mode === "weighted" ? ar.mode : "";
  const accounts = ar?.accounts ?? [];
  return {
    mode,
    accounts,
    weights: Object.fromEntries(accounts.map((id) => [id, String(ar?.weights?.[id] ?? 1)])),
    shared: !!ar?.shared,
  };
}

function routingPayload(draft: RouteDraft): { routing?: KeyAccountRouting; error?: string } {
  if (!draft.mode) return {};
  const accounts = draft.accounts;
  if (accounts.length === 0) return { error: t("账号路由至少选择一个账号") };
  const weights = Object.fromEntries(accounts.map((id) => [id, Math.max(1, parseInt(draft.weights[id] ?? "1", 10) || 1)]));
  return {
    routing: {
      mode: draft.mode,
      accounts,
      ...(draft.mode === "weighted" ? { weights } : {}),
      shared: draft.shared,
    },
  };
}

function describeRouteSpec(ar?: KeyAccountRouting | null): string {
  const count = ar?.accounts?.length ?? 0;
  if (!count) return "";
  if (ar?.mode === "fixed") {
    if (count === 1) {
      const id = shortAccountId(ar.accounts![0]);
      return ar.shared ? t("固定账号 {id}（共享）", { id }) : t("固定账号 {id}", { id });
    }
    return ar.shared ? t("固定账号池 {n} 个账号（共享）", { n: count }) : t("固定账号池 {n} 个账号", { n: count });
  }
  if (ar?.mode === "weighted") {
    return ar.shared ? t("加权 {n} 个账号（共享）", { n: count }) : t("加权 {n} 个账号", { n: count });
  }
  return "";
}

/** A key's limits (without the name and expiry, which have their own places) and what it has used. */
function describeKey(l?: KeyLimits) {
  const p = l?.policy;
  const u = l?.usage ?? {};
  const rules: string[] = [];
  if (p?.models?.length) rules.push(t("模型 {models}", { models: p.models.join(", ") }));
  if (p?.daily_requests) rules.push(t("每日 {used} / {max} 次", { used: fmtNum(u.day_requests), max: fmtNum(p.daily_requests) }));
  if (p?.total_tokens) rules.push(`Token ${fmtCompact(u.tokens)} / ${fmtCompact(p.total_tokens)}`);
  if (p?.max_concurrent) rules.push(t("并发 {n}", { n: p.max_concurrent }));
  if (p?.rpm) rules.push(t("每分钟 {n} 次", { n: p.rpm }));
  if (p?.allowed_ips?.length) rules.push(p.allowed_ips.length === 1 ? t("限 1 个 IP / 网段") : t("限 {n} 个 IP / 网段", { n: p.allowed_ips.length }));
  if (p?.billing_mode) rules.push(t("计费：{mode}", { mode: BILLING_MODES.find(([m]) => m === p.billing_mode)?.[1] ?? p.billing_mode }));
  if (p?.billing_no_cache !== undefined) rules.push(p.billing_no_cache ? t("本地计数：不计算缓存") : t("本地计数：计算缓存"));
  const defaultRule = describeRouteSpec(p?.account_routing);
  if (defaultRule) rules.push(defaultRule);
  for (const rule of p?.model_account_routing ?? []) {
    const spec = describeRouteSpec(rule);
    if (rule.model && spec) rules.push(t("{model} → {rule}", { model: rule.model, rule: spec }));
  }
  const used = [
    t("今日 {requests} 次，{tokens} Token", { requests: fmtNum(l?.today?.requests ?? 0), tokens: fmtCompact(l?.today?.total_tokens ?? 0) }),
    t("本月 {requests} 次，{tokens} Token", { requests: fmtNum(l?.month?.requests ?? 0), tokens: fmtCompact(l?.month?.total_tokens ?? 0) }),
  ];
  if (!p?.total_tokens) used.push(t("累计 {tokens} Token", { tokens: fmtCompact(u.tokens) }));
  return {
    name: p?.name ?? "",
    expires: p?.expires_at ? t("到期 {time}", { time: fmtFullDateTime(p.expires_at) }) : t("不过期"),
    blocked: l?.blocked ? (BLOCKED[l.blocked] ?? l.blocked) : "",
    rules: rules.length ? rules.join(" · ") : t("不限模型和额度"),
    used: used.join(" · "),
  };
}

export function Keys() {
  const { toast, confirm } = useApp();
  const cfg = usePoll((signal) => api<KeysConfig>("/admin/config", { signal }), [], { live: false });
  const view = cfg.data;
  const [newKey, setNewKey] = useState("");
  const [limitFor, setLimitFor] = useState("");
  const [busy, setBusy] = useState(false);
  const baseUrl = location.origin + "/v1";

  const onError = async (e: unknown, failed: (error: string) => string) => {
    if (e instanceof ApiError && e.unauthorized) return;
    if (e instanceof ApiError && e.code === "config_changed") {
      toast(t("config.yaml 在此期间被改过，已重新载入，请重试"), "err");
      cfg.reload();
      return;
    }
    toast(failed(errMessage(e)), "err");
  };

  const create = async () => {
    if (!view) return;
    setBusy(true);
    try {
      const res = await api<{ key?: string }>("/admin/config/keys", { body: { hash: view.hash, kind: "api_keys", action: "create", id: "" } });
      if (res.key) setNewKey(res.key);
      cfg.reload();
    } catch (e) {
      await onError(e, (error) => t("生成失败：{error}", { error }));
    } finally {
      setBusy(false);
    }
  };

  const revoke = async (id: string) => {
    if (!view) return;
    if (!(await confirm({ title: t("吊销 Key"), body: t("吊销后使用这个 Key 的客户端会立即无法访问。"), confirmLabel: t("吊销"), danger: true }))) return;
    try {
      await api("/admin/config/keys", { body: { hash: view.hash, kind: "api_keys", action: "revoke", id } });
      toast(t("已吊销"));
      cfg.reload();
    } catch (e) {
      await onError(e, (error) => t("吊销失败：{error}", { error }));
    }
  };

  // The list only carries masked keys; the full secret comes from an explicit copy request.
  const copyKey = async (id: string) => {
    try {
      const full = await api<{ key: string }>("/admin/keys/copy", { body: { id } });
      const ok = await copyText(full.key);
      toast(ok ? t("已复制完整 Key") : t("剪贴板不可用，请手动复制"), ok ? "ok" : "err");
    } catch (e) {
      toast(t("复制失败：{error}", { error: errMessage(e) }), "err");
    }
  };

  if (!view) return cfg.error ? <ErrorLine onRetry={cfg.reload}>{cfg.error}</ErrorLine> : <div className="skeleton" style={{ height: 360 }} aria-busy="true" />;

  const list = view.api_keys;
  const locked = !!list.locked_by;
  const onlyOne = list.keys.length === 1;

  return (
    <>
      <div className="page-head">
        <p className="page-sub">{rich(t("客户端带上这里的 Key 访问 {path}，就能通过本网关调用模型。每个客户端或同事一个 Key，可以分别限额、随时吊销。"), { path: <span className="mono">/v1/*</span> })}</p>
        <Button variant="primary" icon="plus" loading={busy} disabled={locked} onClick={() => void create()}>{t("生成新 Key")}</Button>
      </div>

      <section className="card kp-endpoint" aria-labelledby="kp-base-title">
        <div className="card-body">
          <h2 className="card-title" id="kp-base-title">Base URL</h2>
          <div className="copy-row">
            <input className="input mono-input" readOnly value={baseUrl} aria-labelledby="kp-base-title" onFocus={(e) => e.target.select()} />
            <Button icon="copy" onClick={async () => toast((await copyText(baseUrl)) ? t("已复制 Base URL") : t("剪贴板不可用，请手动复制"))}>{t("复制")}</Button>
          </div>
          <p className="field-hint">{t("客户端的 API 地址填它，密钥填下面任意一个 Key。")}</p>
        </div>
      </section>

      <section className="card" aria-labelledby="kp-list-title">
        <div className="card-head">
          <div>
            <h2 className="card-title" id="kp-list-title">{t("推理 Key")}{list.keys.length > 0 && <span className="kp-count">{list.keys.length}</span>}</h2>
            <p className="card-desc">{t("保存即生效。完整 Key 只在生成时显示一次，之后用「复制」取回。")}</p>
          </div>
        </div>
        {list.keys.length === 0 ? (
          <Empty title={t("还没有 Key")}>
            <p>{t("生成第一个 Key，再把它填进你的客户端。")}</p>
            <div className="kp-empty-action"><Button variant="primary" icon="plus" disabled={locked} loading={busy} onClick={() => void create()}>{t("生成新 Key")}</Button></div>
          </Empty>
        ) : (
          <ul className="kp-list">
            {list.keys.map((k) => (
              <KeyRow key={k.id} item={k} canRevoke={!locked && list.keys.length > 1} locked={locked}
                onCopy={() => void copyKey(k.id)} onLimit={() => setLimitFor(k.id)} onRevoke={() => void revoke(k.id)} />
            ))}
          </ul>
        )}
        {(onlyOne || locked || list.from_file) && (
          <div className="card-body kp-notes">
            {onlyOne && !locked && <p className="field-hint">{t("现在只有这一个 Key，所有客户端共用它。给每个客户端各生成一个，就能分别设置模型、额度和到期时间，出问题时只吊销那一个。")}</p>}
            {locked && <p className="field-hint">{t("由环境变量 {name} 设置，不能在这里修改。", { name: list.locked_by ?? "" })}</p>}
            {list.from_file && <p className="field-hint">{t("其中一个来自数据目录里的 api_key.txt；生成新 Key 后，它会一起写进 config.yaml。")}</p>}
          </div>
        )}
      </section>

      <p className="field-hint">{rich(t("脚本调用 {path} 用的管理 Key 在 {link} 里。"), { path: <span className="mono">/admin/*</span>, link: <Link to="/settings">{t("设置")}</Link> })}</p>

      <NewKeyDialog value={newKey} onClose={() => setNewKey("")} />
      <KeyLimitDialog keyId={limitFor} item={list.keys.find((k) => k.id === limitFor)} onClose={() => setLimitFor("")} onChanged={() => cfg.reload()} />
    </>
  );
}

function KeyRow({ item, canRevoke, locked, onCopy, onLimit, onRevoke }: {
  item: KeyItem; canRevoke: boolean; locked: boolean; onCopy: () => void; onLimit: () => void; onRevoke: () => void;
}) {
  const d = describeKey(item.limits);
  return (
    <li className="kp-key">
      <div className="kp-key-main">
        <div className="kp-key-id">
          <span className="mono t-strong">{item.masked}</span>
          <span className="mono t-muted">#{item.id}</span>
          {d.name && <Pill tone="info">{d.name}</Pill>}
          {d.blocked && <Pill tone="err">{d.blocked}</Pill>}
        </div>
        <p className="kp-line"><span className="kp-label">{t("限制")}</span>{d.rules} · {d.expires}</p>
        <p className="kp-line"><span className="kp-label">{t("用量")}</span>{d.used}</p>
      </div>
      <div className="kp-key-actions">
        <Button size="sm" icon="copy" onClick={onCopy} title={t("复制完整 Key")}>{t("复制")}</Button>
        <Button size="sm" variant="ghost" onClick={onLimit} title={t("可用模型、过期时间、每日请求数、总 Token 数、并发与每分钟请求数")}>{t("限制")}</Button>
        <a className="btn btn-ghost btn-sm" href={`/admin/keys/${item.id}/usage.csv`} download title={t("导出最近 31 天按模型拆分的用量 CSV")}>CSV</a>
        <Button size="sm" variant="danger-ghost" disabled={!canRevoke} title={locked ? t("由环境变量设置") : canRevoke ? t("吊销后立即失效") : t("最后一个推理 Key 不能吊销")} onClick={onRevoke}>{t("吊销")}</Button>
      </div>
    </li>
  );
}

function ModelNamePicker({ id, value, options, onChange }: {
  id: string;
  value: string;
  options: KeyRoutingModelOption[];
  onChange: (value: string) => void;
}) {
  const [customMode, setCustomMode] = useState(false);
  const trimmed = value.trim();
  const known = options.find((m) => m.name.toLowerCase() === trimmed.toLowerCase());
  const showCustom = customMode || (trimmed !== "" && !known);
  const selectValue = showCustom ? "__custom__" : (known?.name ?? "");
  const tiers = options.filter((m) => m.kind === "tier");
  const routes = options.filter((m) => m.kind !== "tier");

  return (
    <Field
      label={t("模型名")}
      htmlFor={id}
      hint={showCustom ? t("填写模型名或通配模式，例如 quick-fast 或 claude-*。") : t("底层模型覆盖该 tier 的所有别名；已配置模型只匹配该名称。")}
    >
      <select
        id={id}
        value={selectValue}
        onChange={(e) => {
          const next = e.target.value;
          if (next === "__custom__") {
            setCustomMode(true);
            if (known) onChange("");
            return;
          }
          setCustomMode(false);
          onChange(next);
        }}
      >
        <option value="">{t("选择模型")}</option>
        {tiers.length > 0 && (
          <optgroup label={t("底层模型")}>
            {tiers.map((m) => <option key={m.name} value={m.name}>{m.name}</option>)}
          </optgroup>
        )}
        {routes.length > 0 && (
          <optgroup label={t("已配置模型")}>
            {routes.map((m) => <option key={m.name} value={m.name}>{m.tier ? `${m.name} → ${m.tier}` : m.name}</option>)}
          </optgroup>
        )}
        <option value="__custom__">{t("自定义 / 通配模式…")}</option>
      </select>
      {showCustom && (
        <input
          className="mono-input"
          value={value}
          onChange={(e) => onChange(e.target.value)}
          placeholder="quick-fast, claude-*"
          aria-label={t("自定义模型名或通配模式")}
        />
      )}
    </Field>
  );
}

function RoutingEditor({ draft, onChange, options, keyId, idPrefix, allowAll, loadError }: {
  draft: RouteDraft;
  onChange: (next: RouteDraft) => void;
  options: KeyRoutingOptions | null;
  keyId: string;
  idPrefix: string;
  allowAll: boolean;
  loadError: string;
}) {
  const [filter, setFilter] = useState("");
  useEffect(() => {
    setFilter("");
  }, [keyId, idPrefix]);

  const selectAccount = (id: string, checked: boolean) => {
    const accounts = checked ? [...draft.accounts.filter((x) => x !== id), id] : draft.accounts.filter((x) => x !== id);
    const weights = { ...draft.weights };
    if (checked && !weights[id]) weights[id] = "1";
    onChange({ ...draft, accounts, weights });
  };

  const selected = new Set(draft.accounts);
  const query = filter.trim().toLowerCase();
  const accounts = (options?.accounts ?? []).filter((acct) => {
    if (!query) return true;
    return [
      acct.id,
      shortAccountId(acct.id),
      acct.email,
      acct.display_name,
      acct.provider,
      acct.edition,
      formatPlanName(acct.quota),
      ...(acct.tags ?? []),
    ].some((v) => (v ?? "").toLowerCase().includes(query));
  });

  return (
    <>
      <Field
        label={allowAll ? t("账号路由") : t("路由方式")}
        htmlFor={`${idPrefix}-mode`}
        hint={allowAll
          ? t("未单独配置的模型使用默认路由；留空使用全部账号；固定账号可选一个或多个账号（池内随机）；加权账号池可按账号设置权重。")
          : t("固定账号可选一个或多个账号（池内随机）；加权账号池可按账号设置权重。")}
      >
        <select
          id={`${idPrefix}-mode`}
          value={draft.mode}
          onChange={(e) => {
            const mode = e.target.value as RouteMode;
            if (!mode) {
              onChange(emptyRouteDraft());
              return;
            }
            onChange({ ...draft, mode });
          }}
        >
          {allowAll && <option value="">{t("全部账号（默认）")}</option>}
          <option value="fixed">{t("固定账号")}</option>
          <option value="weighted">{t("加权账号池")}</option>
        </select>
      </Field>
      {draft.mode && (
        <div className="route-box">
          <div className="route-head">
            <span className="field-label">{t("选择账号")}</span>
            <input className="input sm" value={filter} onChange={(e) => setFilter(e.target.value)} placeholder={t("筛选账号、标签")} aria-label={t("筛选账号")} />
          </div>
          {loadError && <div className="error-line" role="alert">{loadError}</div>}
          {!options && !loadError && <p className="field-hint">{t("正在加载账号…")}</p>}
          {options && (
            <div className="route-accounts">
              {accounts.length === 0 && <p className="field-hint">{t("没有匹配的账号。")}</p>}
              {accounts.map((acct) => {
                const checked = selected.has(acct.id);
                const boundOther = !!acct.exclusive_key && acct.exclusive_key.id !== keyId;
                const blocked = boundOther && !checked;
                const { name, sub } = routingAccountLabels(acct);
                const plan = formatPlanName(acct.quota) || formatEdition(acct.edition);
                return (
                  <div key={acct.id} className={`route-account${blocked ? " is-disabled" : ""}`}>
                    <label className="route-account-main">
                      <input type="checkbox" name={`${idPrefix}-account`} checked={checked} disabled={blocked} onChange={(e) => selectAccount(acct.id, e.target.checked)} />
                      <span className="route-account-name">{name}</span>
                      {plan && <span className="tag">{plan}</span>}
                      {sub && <span className="mono t-muted">{sub}</span>}
                      {(acct.tags ?? []).map((tag) => <span key={tag} className="tag">{tag}</span>)}
                      {acct.exclusive_key && (
                        <span className="tag">{acct.exclusive_key.id === keyId ? t("本 Key 独占") : t("独占 Key #{id}", { id: acct.exclusive_key.id })}</span>
                      )}
                    </label>
                    {draft.mode === "weighted" && checked && (
                      <label className="route-weight">{t("权重")}<input type="number" min={1} max={1000} value={draft.weights[acct.id] ?? "1"} onChange={(e) => onChange({ ...draft, weights: { ...draft.weights, [acct.id]: e.target.value } })} /></label>
                    )}
                  </div>
                );
              })}
            </div>
          )}
          <label className="route-shared"><input type="checkbox" checked={draft.shared} onChange={(e) => onChange({ ...draft, shared: e.target.checked })} /> {t("允许其他 Key 和全局池也使用所选账号（共享白名单）")}</label>
          <p className="field-hint">{draft.shared ? t("共享模式只限制本 Key 的可用账号，所选账号仍可被其他 Key 和全局池使用。") : t("独占模式：所选账号仅本 Key 可用，其他 Key 和全局池不会选中它们。")}</p>
        </div>
      )}
    </>
  );
}

function toLocalInput(sec: number): string {
  const d = new Date(sec * 1000);
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
}

function KeyLimitDialog({ keyId, item, onClose, onChanged }: { keyId: string; item?: KeyItem; onClose: () => void; onChanged: () => void }) {
  const { toast, confirm } = useApp();
  const p = item?.limits?.policy;
  const u = item?.limits?.usage ?? {};
  const [name, setName] = useState("");
  const [models, setModels] = useState("");
  const [expires, setExpires] = useState("");
  const [daily, setDaily] = useState("0");
  const [tokens, setTokens] = useState("0");
  const [concurrent, setConcurrent] = useState("0");
  const [rpm, setRpm] = useState("0");
  const [allowedIps, setAllowedIps] = useState("");
  const [billing, setBilling] = useState("");
  const [noCache, setNoCache] = useState("");
  const [defaultRoute, setDefaultRoute] = useState<RouteDraft>(() => emptyRouteDraft());
  const [modelRoutes, setModelRoutes] = useState<ModelRouteDraft[]>([]);
  const [routeOptions, setRouteOptions] = useState<KeyRoutingOptions | null>(null);
  const [routeLoadError, setRouteLoadError] = useState("");
  const [error, setError] = useState("");

  useEffect(() => {
    if (!keyId) return;
    setName(p?.name ?? "");
    setModels((p?.models ?? []).join(", "));
    setExpires(p?.expires_at ? toLocalInput(p.expires_at) : "");
    setDaily(String(p?.daily_requests ?? 0));
    setTokens(String(p?.total_tokens ?? 0));
    setConcurrent(String(p?.max_concurrent ?? 0));
    setRpm(String(p?.rpm ?? 0));
    setAllowedIps((p?.allowed_ips ?? []).join("\n"));
    setBilling(p?.billing_mode ?? "");
    setNoCache(p?.billing_no_cache === undefined ? "" : p.billing_no_cache ? "on" : "off");
    setDefaultRoute(draftFromRouting(p?.account_routing));
    setModelRoutes((p?.model_account_routing ?? []).map((rule) => {
      const routing = draftFromRouting(rule);
      return {
        id: ++nextModelRouteId,
        model: rule.model ?? "",
        routing: { ...routing, mode: routing.mode === "weighted" ? "weighted" : "fixed" },
      };
    }));
    setRouteOptions(null);
    setRouteLoadError("");
    api<KeyRoutingOptions>("/admin/config/key-routing-options")
      .then(setRouteOptions)
      .catch((e) => setRouteLoadError(errMessage(e)));
    setError("");
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [keyId]);

  const updateModelRoute = (id: number, patch: (rule: ModelRouteDraft) => ModelRouteDraft) => {
    setModelRoutes((prev) => prev.map((rule) => (rule.id === id ? patch(rule) : rule)));
  };

  const addModelRoute = () => {
    setModelRoutes((prev) => {
      const used = new Set(prev.map((rule) => rule.model.trim().toLowerCase()));
      const suggestion = (routeOptions?.models ?? []).find((m) => !used.has(m.name.toLowerCase()))?.name ?? "";
      return [...prev, { id: ++nextModelRouteId, model: suggestion, routing: emptyRouteDraft("fixed") }];
    });
  };

  const removeModelRoute = (id: number) => {
    setModelRoutes((prev) => prev.filter((rule) => rule.id !== id));
  };

  const act = async (action: "set" | "clear" | "reset_usage") => {
    const body: Record<string, unknown> = { id: keyId, action };
    if (action === "set") {
      const defaultResult = routingPayload(defaultRoute);
      if (defaultResult.error) {
        setError(defaultResult.error);
        return;
      }
      const modelPayload: KeyModelAccountRouting[] = [];
      const seenModels = new Set<string>();
      for (const rule of modelRoutes) {
        const model = rule.model.trim();
        if (!model) {
          setError(t("模型路由需要填写模型名"));
          return;
        }
        const modelKey = model.toLowerCase();
        if (seenModels.has(modelKey)) {
          setError(t("模型路由重复：{model}", { model }));
          return;
        }
        seenModels.add(modelKey);
        const result = routingPayload(rule.routing);
        if (result.error) {
          setError(t("模型 {model}：{error}", { model, error: result.error }));
          return;
        }
        if (result.routing) modelPayload.push({ model, ...result.routing });
      }
      body.policy = {
        account_routing: defaultResult.routing,
        model_account_routing: modelPayload.length ? modelPayload : undefined,
        name: name.trim(),
        models: models.split(",").map((s) => s.trim()).filter(Boolean),
        expires_at: expires ? Math.floor(new Date(expires).getTime() / 1000) : 0,
        daily_requests: Math.max(0, parseInt(daily, 10) || 0),
        total_tokens: Math.max(0, parseInt(tokens, 10) || 0),
        max_concurrent: Math.max(0, parseInt(concurrent, 10) || 0),
        rpm: Math.max(0, parseInt(rpm, 10) || 0),
        allowed_ips: allowedIps.split("\n").map((line) => line.trim()).filter(Boolean),
        billing_mode: billing,
        billing_no_cache: noCache === "" ? undefined : noCache === "on",
      };
    }
    if (action === "reset_usage" && !(await confirm({ title: t("重置用量"), body: t("把这个 Key 的今日请求数、累计请求数和 Token 用量清零？"), confirmLabel: t("重置"), danger: true }))) return;
    try {
      await api("/admin/config/key-policy", { body });
      toast({ set: t("已保存限制"), clear: t("已清除限制"), reset_usage: t("已重置用量") }[action]);
      onChanged();
      onClose();
    } catch (e) {
      setError(errMessage(e));
    }
  };

  return (
    <Modal open={!!keyId} onClose={onClose} className="dialog" label={t("Key 限制")}>
      <form className="modal-form" onSubmit={(e: SyntheticEvent) => { e.preventDefault(); void act("set"); }}>
        <div className="dialog-head"><div><h2 className="t-section">{t("Key 限制")}</h2><p className="cell-sub mono">{item?.masked} #{keyId}</p></div><IconButton icon="x" label={t("关闭")} onClick={onClose} /></div>
        <div className="dialog-body">
          <p className="t-caption">{t("已用：今日 {day} 次 · 累计 {total} 次 · {tokens} Token", { day: fmtNum(u.day_requests), total: fmtNum(u.requests), tokens: fmtNum(u.tokens) })}</p>
          <Field label={t("备注名")} htmlFor="kl-name"><input id="kl-name" value={name} onChange={(e) => setName(e.target.value)} placeholder={t("例如 CI、同事 A")} /></Field>
          <Field label={t("可用模型")} htmlFor="kl-models" hint={t("逗号分隔，留空表示不限。")}><input id="kl-models" className="mono-input" value={models} onChange={(e) => setModels(e.target.value)} placeholder="quick-fast, quick-smart" /></Field>
          <Field label={t("过期时间")} htmlFor="kl-exp" hint={t("留空表示不过期。")}><input id="kl-exp" type="datetime-local" value={expires} onChange={(e) => setExpires(e.target.value)} /></Field>
          <div className="form-row">
            <Field label={t("每日请求数")} htmlFor="kl-daily" hint={t("0 表示不限。")}><input id="kl-daily" type="number" min={0} value={daily} onChange={(e) => setDaily(e.target.value)} /></Field>
            <Field label={t("总 Token 数")} htmlFor="kl-tokens" hint={t("0 表示不限。")}><input id="kl-tokens" type="number" min={0} value={tokens} onChange={(e) => setTokens(e.target.value)} /></Field>
          </div>
          <div className="form-row">
            <Field label={t("同时进行")} htmlFor="kl-concurrent" hint={t("同一时刻最多几个请求，0 表示不限。")}><input id="kl-concurrent" type="number" min={0} value={concurrent} onChange={(e) => setConcurrent(e.target.value)} /></Field>
            <Field label={t("每分钟请求")} htmlFor="kl-rpm" hint={t("滚动 60 秒内的请求数，0 表示不限。")}><input id="kl-rpm" type="number" min={0} value={rpm} onChange={(e) => setRpm(e.target.value)} /></Field>
          </div>
          <Field label={t("允许的 IP")} htmlFor="kl-ips" hint={t("每行一个 IP 或 CIDR，留空表示不限；按可信代理后的客户端地址判断。")}>
            <textarea id="kl-ips" className="mono-input" rows={3} value={allowedIps} onChange={(e) => setAllowedIps(e.target.value)} placeholder={"203.0.113.4\n10.0.0.0/8\n2001:db8::/32"} />
          </Field>
          <Field label={t("计费方式")} htmlFor="kl-billing" hint={t("上游用量：按 Quick 报的用量，含 Quick 自己的提示词和工具。本地计数：按网关数的客户端请求，输入按客户端所用 API 的提示缓存规则拆分，输出用上游数字。决定返回给客户端的 usage 和这个 Key 的用量。")}>
            <select id="kl-billing" value={billing} onChange={(e) => setBilling(e.target.value)}>
              <option value="">{t("跟随全局 billing_mode")}</option>
              {BILLING_MODES.map(([m, text]) => <option key={m} value={m}>{t("{label}（{mode}）", { label: text, mode: m })}</option>)}
            </select>
          </Field>
          <Field label={t("本地计数缓存")} htmlFor="kl-nocache" hint={t("不计算缓存：本地计数把整个客户端请求当普通输入，不算缓存读和缓存写；只影响本地计数（billing_mode 为 local 时这个 Key 的用量与计费、请求记录里的本地数）。")}>
            <select id="kl-nocache" value={noCache} onChange={(e) => setNoCache(e.target.value)}>
              <option value="">{t("跟随全局 billing_no_cache")}</option>
              <option value="off">{t("计算缓存")}</option>
              <option value="on">{t("不计算缓存")}</option>
            </select>
          </Field>
          <RoutingEditor
            draft={defaultRoute}
            onChange={setDefaultRoute}
            options={routeOptions}
            keyId={keyId}
            idPrefix="kl-route"
            allowAll
            loadError={routeLoadError}
          />
          <div className="route-models">
            <div className="route-models-head">
              <div>
                <span className="field-label">{t("按模型配置账号路由")}</span>
                <p className="field-hint">{t("为指定模型单独指定账号池；未配置的模型使用上面的默认路由。")}</p>
              </div>
              <Button type="button" size="sm" icon="plus" onClick={addModelRoute}>{t("添加模型路由")}</Button>
            </div>
            {modelRoutes.length === 0 && <p className="field-hint">{t("还没有按模型配置的路由。")}</p>}
            {modelRoutes.map((rule, index) => (
              <div key={rule.id} className="route-model-card">
                <div className="route-model-head">
                  <ModelNamePicker
                    id={`kl-model-route-${rule.id}`}
                    value={rule.model}
                    options={routeOptions?.models ?? []}
                    onChange={(model) => updateModelRoute(rule.id, (r) => ({ ...r, model }))}
                  />
                  <Button type="button" size="sm" variant="danger-ghost" onClick={() => removeModelRoute(rule.id)} title={t("移除这条模型路由")}>{t("移除")}</Button>
                </div>
                <RoutingEditor
                  draft={rule.routing}
                  onChange={(routing) => updateModelRoute(rule.id, (r) => ({ ...r, routing }))}
                  options={routeOptions}
                  keyId={keyId}
                  idPrefix={`kl-model-route-${rule.id}`}
                  allowAll={false}
                  loadError={index === 0 ? routeLoadError : ""}
                />
              </div>
            ))}
          </div>
          {error && <div className="error-line" role="alert">{error}</div>}
        </div>
        <div className="dialog-foot">
          <Button variant="danger-ghost" onClick={() => void act("reset_usage")}>{t("重置用量")}</Button>
          <Button onClick={() => void act("clear")} disabled={!p}>{t("清除限制")}</Button>
          <span className="grow" />
          <Button type="submit" variant="primary">{t("保存")}</Button>
        </div>
      </form>
    </Modal>
  );
}
