// Add or edit an identity provider: OpenID Connect (issuer checked with
// "Test discovery" before saving) or GitHub (the instance's GitHub App), group
// mappings, allowed domains and the switches. The redirect URI to register at
// the provider is shown with a copy button.
import { useQueryClient } from "@tanstack/react-query";
import { Plus, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { useGitHubSources } from "@/sources/queries";
import { CodeBlock, PassMark, ProblemCard, problemOf, type Problem } from "@/tokens/parts";
import { Button, IconButton } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { teamApi, type Discovery, type GroupMapping, type SsoProviderBody, type SsoProviderView, type Workspace } from "./api";
import { hasErrors, parseDomains, roleLabel, validateMappings, WORKSPACE_ROLES } from "./logic";
import { bodyOf } from "./ops";
import { tm, upsert } from "./queries";

export function ProviderDialog({ open, onClose, edit, workspaces }: { open: boolean; onClose(): void; edit?: SsoProviderView; workspaces: Workspace[] }) {
  const qc = useQueryClient();
  const gh = useGitHubSources();
  const apps = gh.data?.apps ?? [];
  const [b, setB] = useState<SsoProviderBody>(() => (edit ? bodyOf(edit) : { kind: "oidc", name: "", enabled: true, autoCreate: false, syncRemove: false, scopes: [], mappings: [], allowedDomains: [] }));
  const [scopes, setScopes] = useState((b.scopes ?? []).join(" "));
  const [domains, setDomains] = useState((b.allowedDomains ?? []).join(", "));
  const [secret, setSecret] = useState("");
  const [disc, setDisc] = useState<{ ok: Discovery } | { err: Problem } | null>(null);
  const [error, setError] = useState<Problem | null>(null);
  const [tried, setTried] = useState(false);
  const set = (p: Partial<SsoProviderBody>) => setB((x) => ({ ...x, ...p }));
  const mappings = b.mappings ?? [];
  const mapErrors = validateMappings(mappings, workspaces);
  const dom = parseDomains(domains);
  const oidc = b.kind === "oidc";
  const missing = !b.name.trim() ? "Give it a name for the sign-in button" : oidc ? (!b.issuer?.trim() ? "Enter the issuer URL" : !b.clientId?.trim() ? "Enter the client id" : !edit?.hasSecret && !secret ? "Enter the client secret" : "") : !b.sourceInstanceId ? "Pick the GitHub App" : "";
  const invalid = !!missing || hasErrors(mapErrors) || dom.invalid.length > 0;
  const redirect = edit?.redirectUri ?? (oidc ? null : `${location.origin}/v1/sso/github/callback`);

  const discover = async () => {
    try {
      setDisc({ ok: await teamApi.discover(b.issuer!.trim()) });
    } catch (err) {
      setDisc({ err: problemOf(err) });
    }
  };

  const save = async () => {
    setTried(true);
    if (invalid) return;
    const body: SsoProviderBody = {
      ...b,
      name: b.name.trim(),
      issuer: oidc ? b.issuer?.trim() : undefined,
      clientId: oidc ? b.clientId?.trim() : undefined,
      clientSecret: oidc && secret ? secret : undefined,
      sourceInstanceId: oidc ? undefined : b.sourceInstanceId,
      scopes: oidc ? scopes.split(/[\s,]+/).filter(Boolean) : [],
      groupsClaim: oidc ? b.groupsClaim?.trim() || undefined : undefined,
      allowedDomains: dom.domains,
      mappings: mappings.map((m) => ({ ...m, group: m.group.trim(), workspaceId: m.scope === "workspace" ? m.workspaceId : undefined })),
    };
    try {
      const saved = edit ? await teamApi.updateProvider(edit.id, body) : await teamApi.createProvider(body);
      upsert(qc, tm.providers, saved, (x) => x.id === saved.id);
      void qc.invalidateQueries({ queryKey: tm.ssoOptions });
      toast({ title: edit ? `Saved “${saved.name}”` : `Added “${saved.name}”`, description: edit ? undefined : `Register ${saved.redirectUri} at the provider if you haven't yet.`, tone: "success", duration: 8000 });
      onClose();
    } catch (err) {
      setError(problemOf(err));
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="lg"
      title={edit ? `Edit “${edit.name}”` : "Add an identity provider"}
      description="People sign in with it from the sign-in page. Group mappings hand out roles from the provider's groups."
      footer={
        <>
          {tried && missing && <span className="mr-auto text-xs text-danger">{missing}</span>}
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" onClick={save} disabled={tried && invalid}>
            {edit ? "Save" : "Add provider"}
          </Button>
        </>
      }
    >
      {error && <ProblemCard problem={error} className="mb-3" />}
      {!edit && (
        <Segmented
          className="mb-3"
          value={b.kind}
          onChange={(kind) => set({ kind })}
          aria-label="Provider kind"
          items={[
            { value: "oidc", label: "OpenID Connect" },
            { value: "github", label: "GitHub" },
          ]}
        />
      )}
      <div className="grid grid-cols-2 gap-x-4">
        <Field label="Name" htmlFor="sso-name" hint={`The button reads “Sign in with ${b.name.trim() || "…"}”`}>
          <Input id="sso-name" value={b.name} maxLength={100} placeholder={oidc ? "Okta" : "GitHub"} onChange={(e) => set({ name: e.target.value })} />
        </Field>
        {oidc ? (
          <Field label="Issuer URL" htmlFor="sso-issuer" hint="Discovery is read from <issuer>/.well-known/openid-configuration">
            <div className="flex gap-1.5">
              <Input id="sso-issuer" mono spellCheck={false} value={b.issuer ?? ""} placeholder="https://acme.okta.com" onChange={(e) => (set({ issuer: e.target.value }), setDisc(null))} />
              <Button onClick={discover} disabled={!b.issuer?.trim()}>
                Test discovery
              </Button>
            </div>
          </Field>
        ) : (
          <Field label="GitHub App" hint={gh.isError ? "Couldn't read the GitHub Apps" : apps.length ? "Sign-in uses this App's client id and secret" : "No GitHub App yet: create one under Settings → Sources"}>
            <Select
              value={b.sourceInstanceId ?? ""}
              onChange={(v) => set({ sourceInstanceId: v })}
              aria-label="GitHub App"
              placeholder={gh.isPending ? "Loading…" : "Pick an App"}
              items={apps.map((a) => ({ value: a.instanceId, label: a.appName || a.name, description: `${a.owner} · ${a.name}`, badge: a.running ? undefined : "stopped", badgeTone: "warn" as const }))}
            />
          </Field>
        )}
      </div>
      <AnimatePresence initial={false}>{oidc && disc && <DiscoveryResult key="disc" d={disc} />}</AnimatePresence>
      {oidc && (
        <div className="grid grid-cols-2 gap-x-4">
          <Field label="Client id" htmlFor="sso-client">
            <Input id="sso-client" mono spellCheck={false} autoComplete="off" value={b.clientId ?? ""} onChange={(e) => set({ clientId: e.target.value })} />
          </Field>
          <Field label="Client secret" htmlFor="sso-secret" hint={edit?.hasSecret ? "Stored and sealed. Leave empty to keep it." : "Sealed at rest; never shown again."}>
            <Input id="sso-secret" type="password" mono autoComplete="new-password" value={secret} placeholder={edit?.hasSecret ? "••••••••" : ""} onChange={(e) => setSecret(e.target.value)} />
          </Field>
          <Field label="Extra scopes" htmlFor="sso-scopes" hint="On top of openid, email and profile; e.g. groups">
            <Input id="sso-scopes" mono spellCheck={false} value={scopes} placeholder="groups" onChange={(e) => setScopes(e.target.value)} />
          </Field>
          <Field label="Groups claim" htmlFor="sso-claim" hint="The ID token claim with group names">
            <Input id="sso-claim" mono spellCheck={false} value={b.groupsClaim ?? ""} placeholder="groups" onChange={(e) => set({ groupsClaim: e.target.value })} />
          </Field>
        </div>
      )}
      <div className="mb-3">
        <div className="mb-1.5 text-xs font-medium text-fg-muted">Redirect URI to register at the provider</div>
        {redirect ? (
          <CodeBlock code={redirect} what="redirect URI" />
        ) : (
          <p className="text-2xs text-pretty text-fg-subtle">It contains the provider's id, so it appears here once you save. Most providers let you add it to the app registration afterwards.</p>
        )}
      </div>
      <Field label="Allowed email domains" htmlFor="sso-domains" hint="Comma-separated; empty allows any verified address" error={dom.invalid.length ? `Not a domain: ${dom.invalid.join(", ")}` : undefined}>
        <Input id="sso-domains" mono spellCheck={false} value={domains} placeholder="acme.com, acme.io" onChange={(e) => setDomains(e.target.value)} />
      </Field>
      <MappingEditor list={mappings} errors={mapErrors} workspaces={workspaces} onChange={(m) => set({ mappings: m })} kind={b.kind} />
      <div className="mt-3 flex flex-col gap-2.5 rounded-md bg-bg/50 p-3 shadow-[0_0_0_1px_var(--color-line)]">
        <Toggle label="Create accounts on first sign-in" hint="Off: only people who already have an account or an invite can sign in." checked={!!b.autoCreate} onChange={(v) => set({ autoCreate: v })} />
        <Toggle label="Remove mapped roles people lose" hint="At each sign-in. Never the owner, never a workspace's only admin." checked={!!b.syncRemove} onChange={(v) => set({ syncRemove: v })} />
        <Toggle label="Enabled" hint="Shown on the sign-in page." checked={b.enabled} onChange={(v) => set({ enabled: v })} />
      </div>
    </Dialog>
  );
}

function Toggle({ label, hint, checked, onChange }: { label: string; hint: string; checked: boolean; onChange(v: boolean): void }) {
  return (
    <div className="flex items-center gap-3">
      <div className="min-w-0 flex-1">
        <div className="text-[13px] text-fg">{label}</div>
        <div className="text-2xs text-fg-subtle">{hint}</div>
      </div>
      <Switch checked={checked} onCheckedChange={onChange} aria-label={label} />
    </div>
  );
}

/** What discovery found: each check the flow relies on, with a springy pass/fail mark. */
export function DiscoveryResult({ d }: { d: { ok: Discovery } | { err: Problem } }) {
  const spring = useSpring("snappy");
  return (
    <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
      <div className="mb-3">
        {"err" in d ? (
          <ProblemCard problem={d.err} />
        ) : (
          <div className="flex flex-col gap-1.5 rounded-md bg-live/6 p-3 text-xs shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-live)_25%,transparent)]">
            {[
              [true, `Issuer ${d.ok.issuer}`],
              [!!d.ok.authorizationEndpoint && !!d.ok.tokenEndpoint, "Authorization and token endpoints"],
              [!!d.ok.jwksUri, "Signing keys (JWKS)"],
              [(d.ok.codeChallengeMethods ?? []).includes("S256"), (d.ok.codeChallengeMethods ?? []).includes("S256") ? "PKCE S256" : "PKCE S256 not advertised (Kild sends it anyway)"],
              [d.ok.authorizationResponseIssParameterSupported, d.ok.authorizationResponseIssParameterSupported ? "Names itself in answers (RFC 9207)" : "No RFC 9207 iss parameter (per-provider callbacks still protect against mix-up)"],
            ].map(([pass, text], i) => (
              <div key={i} className="flex items-center gap-2">
                <PassMark pass={pass as boolean} delay={i * 0.05} />
                <span className={cn("truncate", pass ? "text-fg" : "text-fg-muted")}>{text as string}</span>
              </div>
            ))}
          </div>
        )}
      </div>
    </motion.div>
  );
}

function MappingEditor({ list, errors, workspaces, onChange, kind }: { list: GroupMapping[]; errors: ReturnType<typeof validateMappings>; workspaces: Workspace[]; onChange(m: GroupMapping[]): void; kind: string }) {
  const spring = useSpring("snappy");
  const put = (i: number, p: Partial<GroupMapping>) => onChange(list.map((m, j) => (j === i ? { ...m, ...p } : m)));
  // Stable row keys, so removing a middle row animates that row out (not the last one).
  const [keys, setKeys] = useState<number[]>(() => list.map((_, i) => i));
  const add = () => {
    setKeys((k) => [...k, Math.max(-1, ...k) + 1]);
    onChange([...list, { group: "", scope: "workspace", workspaceId: workspaces[0]?.id, role: "member" }]);
  };
  const remove = (i: number) => {
    setKeys((k) => k.filter((_, j) => j !== i));
    onChange(list.filter((_, j) => j !== i));
  };
  return (
    <div className="mt-1">
      <div className="mb-1.5 flex items-center gap-2">
        <span className="text-xs font-medium text-fg-muted">Group mappings</span>
        <span className="text-2xs text-fg-subtle">{kind === "github" ? "Groups are orgs (acme) or teams (acme/platform)" : "Groups come from the groups claim"}</span>
        <span className="flex-1" />
        <Button size="xs" icon={Plus} onClick={add}>
          Add mapping
        </Button>
      </div>
      {!list.length && <p className="rounded-md bg-bg/50 px-3 py-2.5 text-2xs text-fg-subtle shadow-[0_0_0_1px_var(--color-line)]">No mappings: people get roles from invites and admins only.</p>}
      <AnimatePresence initial={false}>
        {list.map((m, i) => {
          const e = errors[i] ?? {};
          return (
            <motion.div key={keys[i] ?? `new${i}`} layout="position" initial={{ opacity: 0, y: -4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, height: 0 }} transition={spring} className="grid grid-cols-[minmax(0,1fr)_112px_minmax(0,1fr)_120px_28px] items-start gap-2 pb-1">
              <Field error={e.group}>
                <Input mono spellCheck={false} aria-label={`Group of mapping ${i + 1}`} value={m.group} placeholder={kind === "github" ? "acme/platform" : "kild-admins"} onChange={(ev) => put(i, { group: ev.target.value })} aria-invalid={!!e.group || undefined} />
              </Field>
              <Select
                value={m.scope}
                onChange={(scope) => put(i, { scope, role: scope === "instance" ? "user" : "member" })}
                aria-label={`Scope of mapping ${i + 1}`}
                items={[
                  { value: "workspace", label: "Workspace" },
                  { value: "instance", label: "Instance" },
                ]}
              />
              <Field error={e.workspace}>
                {m.scope === "workspace" ? (
                  <Select value={m.workspaceId ?? ""} onChange={(workspaceId) => put(i, { workspaceId })} aria-label={`Workspace of mapping ${i + 1}`} placeholder="Pick a workspace" items={workspaces.map((w) => ({ value: w.id, label: w.name }))} />
                ) : (
                  <span className="flex h-8 items-center text-2xs text-fg-subtle">Whole instance</span>
                )}
              </Field>
              <Field error={e.role}>
                <Select value={m.role} onChange={(role) => put(i, { role })} aria-label={`Role of mapping ${i + 1}`} items={(m.scope === "instance" ? ["admin", "user"] : WORKSPACE_ROLES).map((r) => ({ value: r, label: roleLabel(r) }))} />
              </Field>
              <IconButton label="Remove mapping" icon={Trash2} size="icon-sm" className="mt-0.5" onClick={() => remove(i)} />
            </motion.div>
          );
        })}
      </AnimatePresence>
    </div>
  );
}
