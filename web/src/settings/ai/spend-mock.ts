// AI spend in the browser (?mock=1): the demo providers of ./mock.ts and the
// demo team (team/mock.ts) with some usage this month, a few overrides and a
// price table. Lives only in the session. A dollar limit over $1M is refused,
// to try the error path.
import { ApiError } from "@/api/api";
import { addAmount, type AIAmount, type AILimit, type AIPrice, type AIPriceRow, type AIProviderBudget, type AISpend, type AISpendUser, type SpendApi } from "./spend";

const wait = <T>(v: T) => new Promise<T>((r) => setTimeout(() => r(structuredClone(v)), 150 + Math.random() * 250));
const usd = (n: number) => Math.round(n * 1e6);
const amt = (tokens: number, cost: number, unpriced = 0): AIAmount => ({ tokens, costMicros: usd(cost), unpricedTokens: unpriced });
const price = (input: number, output: number, cacheWrite: number, cacheRead: number): AIPrice => ({ input: usd(input), output: usd(output), cacheWrite: usd(cacheWrite), cacheRead: usd(cacheRead) });

export function mockSpendApi(): SpendApi {
  const now = new Date();
  const month = `${now.getUTCFullYear()}-${String(now.getUTCMonth() + 1).padStart(2, "0")}`;
  const resetsAt = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth() + 1, 1)).toISOString();
  const defaultLimit: AILimit = { tokens: 0, usdMicros: usd(5) };
  const users: AISpendUser[] = [
    { userId: "usr_owner", name: "Ada Lovelace", email: "ada@example.com", used: amt(1_840_000, 4.12), own: amt(90_000, 0.4), limit: { tokens: 0, usdMicros: usd(20) }, override: { tokens: 0, usdMicros: usd(20) } },
    { userId: "usr_grace", name: "Grace Hopper", email: "grace@example.com", used: amt(1_020_000, 4.31, 120_000), own: amt(0, 0), limit: defaultLimit },
    { userId: "usr_linus", name: "Linus T", email: "linus@example.com", used: amt(310_000, 0.92), own: amt(0, 0), limit: defaultLimit },
    { userId: "usr_bot", name: "Deploy bot", used: amt(44_000, 0.0031), own: amt(0, 0), limit: { tokens: 100_000, usdMicros: 0 }, override: { tokens: 100_000, usdMicros: 0 } },
    { userId: "usr_ken", name: "Ken Thompson", email: "ken@example.com", used: amt(8_000, 0.02), own: amt(0, 0), limit: defaultLimit },
    { userId: "usr_margaret", name: "Margaret Hamilton", email: "margaret@example.com", used: amt(2_000, 0.004), own: amt(0, 0), limit: defaultLimit },
  ];
  const budgets: Record<string, AIProviderBudget & { name: string; component: string; used: AIAmount }> = {
    cmp_ai_openai: {
      name: "OpenAI",
      component: "ai/openai",
      used: amt(1_900_000, 6.2),
      limit: { tokens: 0, usdMicros: usd(50) },
      prices: [
        { model: "gpt-5", name: "GPT-5", price: price(1.25, 10, 0, 0.125), default: price(1.25, 10, 0, 0.125), source: "models.dev" },
        { model: "gpt-5-mini", name: "GPT-5 mini", price: price(0.2, 1.6, 0, 0.02), default: price(0.25, 2, 0, 0.025), source: "override" },
        { model: "gpt-4.1", name: "GPT-4.1", price: price(2, 8, 0, 0.5), default: price(2, 8, 0, 0.5), source: "built-in" },
        { model: "llama3.1:8b", name: "Llama 3.1 8B (local)", source: "none" },
      ],
    },
    cmp_ai_anthropic: {
      name: "Anthropic",
      component: "ai/anthropic",
      used: amt(1_180_000, 3.17, 120_000),
      limit: { tokens: 0, usdMicros: 0 },
      prices: [
        { model: "claude-sonnet-5-5", name: "Claude Sonnet 5.5", price: price(3, 15, 3.75, 0.3), default: price(3, 15, 3.75, 0.3), source: "models.dev" },
        { model: "claude-haiku-5-5", name: "Claude Haiku 5.5", price: price(1, 5, 1.25, 0.1), default: price(1, 5, 1.25, 0.1), source: "models.dev" },
        { model: "claude-preview", name: "Claude preview", source: "none" },
      ],
    },
    cmp_ai_gemini: { name: "Gemini", component: "ai/gemini", used: amt(0, 0), limit: { tokens: 5_000_000, usdMicros: 0 }, prices: [{ model: "gemini-2.5-pro", name: "Gemini 2.5 Pro", source: "none" }] },
  };
  const workspaceLimit: AILimit = { tokens: 20_000_000, usdMicros: usd(25) };
  const sum = (xs: AIAmount[]) => xs.reduce(addAmount, amt(0, 0));
  const refuse = (status: number, title: string, detail: string) => Promise.reject(new ApiError(status, title, detail));
  const checkLimit = (l: AILimit) => (l.usdMicros > usd(1_000_000) ? refuse(422, "That limit is too high", "The demo refuses dollar limits over $1,000,000: type a smaller amount.") : undefined);
  const budgetOf = (id: string) => budgets[id] ?? null;

  return {
    spend: () => {
      const me = users[0]!;
      return wait<AISpend>({
        month,
        resetsAt,
        canManageWorkspace: true,
        canManageProviders: true,
        ownKeyCounts: false,
        notifyPercent: 80,
        workspace: { used: sum(users.map((u) => u.used)), limit: workspaceLimit },
        me,
        users: [...users].sort((a, b) => b.used.costMicros - a.used.costMicros || b.used.tokens - a.used.tokens),
        providers: Object.entries(budgets).map(([id, b]) => ({ id, name: b.name, component: b.component, used: b.used, limit: b.limit, priced: b.prices.some((r) => r.price) })),
      });
    },
    setUserLimit: (_ws, userId, limit) => {
      const bad = checkLimit(limit);
      if (bad) return bad;
      let u = users.find((x) => x.userId === userId);
      if (!u) {
        u = { userId, name: userId, used: amt(0, 0), own: amt(0, 0), limit };
        users.push(u);
      }
      u.override = limit;
      u.limit = limit;
      return wait(u);
    },
    removeUserLimit: (_ws, userId) => {
      const u = users.find((x) => x.userId === userId);
      if (u) {
        delete u.override;
        u.limit = defaultLimit;
      }
      return wait(undefined);
    },
    budget: (id) => {
      const b = budgetOf(id);
      return b ? wait({ limit: b.limit, prices: b.prices }) : refuse(404, "Provider not found", "It may have been deleted. Reload Settings → AI.");
    },
    setBudget: (id, body) => {
      const b = budgetOf(id);
      if (!b) return refuse(404, "Provider not found", "It may have been deleted. Reload Settings → AI.");
      const bad = checkLimit(body.limit);
      if (bad) return bad;
      b.limit = body.limit;
      const known = new Set(b.prices.map((r) => r.model));
      const rows: AIPriceRow[] = b.prices.map((r) => {
        const o = body.prices[r.model];
        if (o) return { ...r, price: o, source: "override" };
        return { ...r, price: r.default, source: r.default ? (r.source === "override" ? "models.dev" : r.source) : "none" };
      });
      for (const [model, p] of Object.entries(body.prices)) if (!known.has(model)) rows.push({ model, price: p, source: "override" });
      // A custom model with no default and no override any more drops off the list.
      b.prices = rows.filter((r) => r.price || r.default || b.prices.some((x) => x.model === r.model && x.source === "none"));
      return wait({ limit: b.limit, prices: b.prices });
    },
  };
}
