import { Fragment, type ReactNode } from "react";
import type { QuotaInfo } from "../types";
import { useApp } from "../store";
import { t } from "../i18n";
import { Modal } from "./Modal";
import { Button, copyText } from "./ui";

/* ───────── wire types (GET /admin/config) ───────── */

export interface KeyUsageTotals {
  requests?: number;
  total_tokens?: number;
}
export interface KeyAccountRouting {
  mode?: string;
  accounts?: string[];
  weights?: Record<string, number>;
  shared?: boolean;
}

export interface KeyModelAccountRouting extends KeyAccountRouting {
  model: string;
}

export interface KeyLimits {
  policy?: { name?: string; models?: string[]; expires_at?: number; daily_requests?: number; total_tokens?: number; max_concurrent?: number; rpm?: number; allowed_ips?: string[]; billing_mode?: string; billing_no_cache?: boolean; account_routing?: KeyAccountRouting | null; model_account_routing?: KeyModelAccountRouting[] | null } | null;
  usage?: { day_requests?: number; requests?: number; tokens?: number };
  today?: KeyUsageTotals;
  month?: KeyUsageTotals;
  blocked?: string;
}
export interface KeyList {
  keys: { id: string; masked: string; limits?: KeyLimits }[];
  locked_by?: string;
  from_file?: boolean;
}

export interface KeyRoutingAccount {
  id: string;
  email?: string;
  display_name?: string;
  provider?: string;
  edition?: string;
  quota?: QuotaInfo;
  region?: string;
  disabled?: boolean;
  state?: string;
  tags?: string[];
  exclusive_key?: { id: string; masked?: string; name?: string };
}

export interface KeyRoutingModelOption {
  name: string;
  tier?: string;
  kind: "tier" | "route";
}

export interface KeyRoutingOptions {
  accounts: KeyRoutingAccount[];
  models?: KeyRoutingModelOption[];
}

/** The billing modes of billing_mode and of a key's limits. */
export const BILLING_MODES: [string, string][] = [
  ["upstream", t("上游用量")],
  ["local", t("本地计数")],
];

/**
 * Fills the {name} placeholders of an already translated sentence with elements, so a sentence
 * that carries a link or a styled span still stays one translatable key:
 * rich(t(<sentence with {path}>), { path: <span className="mono">/admin/*</span> }).
 */
export function rich(text: string, parts: Record<string, ReactNode>): ReactNode {
  return text.split(/(\{\w+\})/).map((seg, i) => {
    const name = /^\{(\w+)\}$/.exec(seg)?.[1];
    return name !== undefined && name in parts ? <Fragment key={i}>{parts[name]}</Fragment> : seg;
  });
}

/** The one time a freshly generated key is shown in full. */
export function NewKeyDialog({ value, onClose }: { value: string; onClose: () => void }) {
  const { toast } = useApp();
  return (
    <Modal open={!!value} onClose={onClose} className="dialog dialog-sm" label={t("新 Key 已生成")}>
      <div className="dialog-head"><h2 className="t-section">{t("新 Key 已生成")}</h2></div>
      <div className="dialog-body">
        <p>{rich(t("这是完整 Key {once}显示，关闭后只能看到打码形式。请现在复制保存。"), { once: <strong>{t("唯一一次")}</strong> })}</p>
        <div className="copy-row">
          <input id="new-key" name="new_key" className="mono-input" readOnly value={value} aria-label={t("新 Key")} onFocus={(e) => e.target.select()} autoFocus />
          <Button onClick={async () => toast((await copyText(value)) ? t("已复制") : t("剪贴板不可用，请手动复制"))}>{t("复制")}</Button>
        </div>
      </div>
      <div className="dialog-foot"><Button variant="primary" onClick={onClose}>{t("我已保存")}</Button></div>
    </Modal>
  );
}
