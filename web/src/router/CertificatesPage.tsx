// /p/$projectId/certificates: a project's uploaded certificates and its
// default error pages. A domain of the project covered by an uploaded
// certificate is served with it (uploaded wins, as on Fly.io; automatic
// certificates are the fallback once it is deleted or expired). Upload a
// chain and key, or generate a signing request here and upload what the CA
// issues. Rows: right-click (or the ⋯ button) for copy, replace and delete.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { BadgeCheck, Copy, FileKey2, FileSignature, MoreHorizontal, RefreshCw, ShieldAlert, ShieldCheck, Trash2, Upload } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ChangeEvent } from "react";
import { certificatesRoute } from "@/app/router";
import { setAppContext } from "@/app/context";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { inOrder } from "@/ui/in-order";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { cn } from "@/lib/cn";
import { routerApi, type Certificate } from "./api";
import { PagesEditor } from "./PagesEditor";
import { ExposuresPanel } from "./Tunnels";
import { SettingLink, SettingText } from "@/settings/SettingLink";

const certsKey = (pid: string) => ["router.certs", pid] as const;
const day = 86_400_000;

type Dlg = { mode: "upload" } | { mode: "replace"; cert: Certificate } | { mode: "csr" } | null;

export function CertificatesPage() {
  const { projectId } = certificatesRoute.useParams();
  useEffect(() => setAppContext({ projectId, view: "settings", selection: [] }), [projectId]);
  const qc = useQueryClient();
  const list = useQuery({ queryKey: certsKey(projectId), queryFn: () => routerApi.certificates(projectId) });
  const pages = useQuery({ queryKey: ["router.pages", projectId], queryFn: () => routerApi.projectPages(projectId) });
  const format = useQuery({ queryKey: ["router.format", projectId], queryFn: () => routerApi.format(projectId), staleTime: 60_000 });
  const [dlg, setDlg] = useState<Dlg>(null);
  const spring = useSpring("gentle");
  const reduce = useReduce();
  const refresh = () => qc.invalidateQueries({ queryKey: certsKey(projectId) });

  const remove = async (c: Certificate) => {
    if (
      !(await confirm({
        title: `Delete ${c.name}?`,
        body: `Its private key is destroyed. ${c.inUse?.length ? `${c.inUse.join(", ")} go back to automatic certificates.` : "No domain uses it now."}`,
        confirmLabel: "Delete certificate",
        danger: true,
        typeToConfirm: c.inUse?.length ? c.name : undefined,
      }))
    )
      return;
    await toast.promise(routerApi.deleteCertificate(c.id), { loading: "Deleting…", success: "Certificate deleted", error: (e) => ({ title: "Couldn't delete it", description: errorText(e) }) });
    void refresh();
  };
  const menu = (e: { clientX: number; clientY: number; preventDefault?(): void }, c: Certificate) =>
    openContextMenu(e, [
      c.pending
        ? { kind: "item", label: "Upload the issued certificate…", icon: Upload, onSelect: () => setDlg({ mode: "replace", cert: c }) }
        : { kind: "item", label: "Replace with a renewed one…", icon: RefreshCw, onSelect: () => setDlg({ mode: "replace", cert: c }) },
      c.csr ? { kind: "item", label: "Copy signing request", icon: FileSignature, onSelect: () => void copy(c.csr!, "Signing request") } : { kind: "item", label: "Copy fingerprint", icon: Copy, onSelect: () => void copy(c.fingerprint, "Fingerprint") },
      { kind: "item", label: "Copy hosts", icon: Copy, onSelect: () => void copy((c.hosts ?? []).join("\n"), "Hosts") },
      { kind: "separator" },
      { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void remove(c) },
    ]);

  return (
    <div ref={inOrder} className="mx-auto flex w-full max-w-3xl flex-col gap-6 px-2 pt-5 pb-10">
      <header className="flex items-center justify-between gap-4">
        <div>
          <h1 className="font-display text-2xl font-semibold">Certificates and pages</h1>
          <p className="text-xs text-fg-muted">Your own TLS certificates, and the pages the router shows while a service can't answer.</p>
        </div>
        <div className="flex gap-2">
          <Button size="sm" variant="ghost" icon={FileSignature} onClick={() => setDlg({ mode: "csr" })}>
            Signing request
          </Button>
          <Button size="sm" variant="primary" icon={Upload} onClick={() => setDlg({ mode: "upload" })}>
            Upload certificate
          </Button>
        </div>
      </header>

      <section aria-label="Certificates" className="flex flex-col gap-2">
        {list.isPending ? (
          [0, 1].map((i) => <Skeleton key={i} className="h-[68px] rounded-[12px]" />)
        ) : list.error ? (
          <EmptyState icon={ShieldAlert} title="Couldn't load the certificates" body={errorText(list.error)} action={<Button onClick={() => list.refetch()}>Try again</Button>} />
        ) : !list.data?.length ? (
          <EmptyState
            icon={ShieldCheck}
            title="Automatic certificates only"
            body="Kild gets certificates for your domains by itself. Upload your own (an EV or organisation certificate, a Cloudflare origin certificate) and it serves those domains with it instead."
          />
        ) : (
          <AnimatePresence initial={false}>
            {list.data.map((c) => (
              <motion.div
                key={c.id}
                layout={!reduce}
                initial={reduce ? false : { opacity: 0, y: 6 }}
                animate={{ opacity: 1, y: 0 }}
                exit={reduce ? { opacity: 0 } : { opacity: 0, scale: 0.98 }}
                transition={spring}
              >
                <CertRow c={c} onMenu={(e) => menu(e, c)} />
              </motion.div>
            ))}
          </AnimatePresence>
        )}
      </section>

      <ExposuresPanel />

      {pages.data && (
        <PagesEditor
          title="Default error pages"
          description="For every service of this project without its own page (service › Router). Empty: Kild's page."
          pages={pages.data}
          builtin={format.data?.builtinPages}
          maxBytes={format.data?.limits.maxPageBytes}
          building={format.data?.building}
          onSave={(p) =>
            toast.promise(
              routerApi.setProjectPages(projectId, p).then((v) => qc.setQueryData(["router.pages", projectId], v)),
              { loading: "Saving…", success: "Pages saved: the routers use them now", error: (e) => ({ title: "Couldn't save the pages", description: errorText(e) }) },
            )
          }
        />
      )}

      {pages.data && (
        <p className="-mt-3 text-2xs text-fg-muted">
          Building page for services with nothing serving yet: <SettingLink k="router.pages.building" scope={`project:${projectId}`} />, checking again every{" "}
          <SettingLink k="router.pages.deploying_retry" scope={`project:${projectId}`} />. Error pages retry by themselves: <SettingLink k="router.pages.auto_retry" scope={`project:${projectId}`} />.
        </p>
      )}

      <CertDialog projectId={projectId} dlg={dlg} onClose={() => setDlg(null)} onDone={() => void refresh()} />
    </div>
  );
}

function CertRow({ c, onMenu }: { c: Certificate; onMenu(e: { clientX: number; clientY: number; preventDefault?(): void }): void }) {
  const warnDays = useSetting("ui.router.cert_warn_days");
  const [now] = useState(Date.now);
  const left = Math.floor((new Date(c.notAfter).getTime() - now) / day);
  const tone = c.pending ? "neutral" : left < 0 ? "danger" : left < warnDays ? "warn" : "ok";
  return (
    <div onContextMenu={onMenu} className="flex items-center gap-3 rounded-[12px] bg-surface-2 px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      <div className={cn("grid size-8 shrink-0 place-items-center rounded-md", tone === "danger" ? "bg-danger/14 text-danger" : tone === "warn" ? "bg-warning/15 text-warning" : "bg-surface-3 text-fg-muted")}>
        {c.pending ? <FileKey2 size={16} /> : c.trusted ? <BadgeCheck size={16} /> : <ShieldAlert size={16} />}
      </div>
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-2">
          <span className="truncate text-[13px] font-medium">{c.name}</span>
          <span className={cn("shrink-0 rounded-full px-1.5 text-2xs leading-4", tone === "danger" ? "bg-danger/14 text-danger" : tone === "warn" ? "bg-warning/15 text-warning" : "bg-tint/[0.07] text-fg-muted")}>
            {c.pending ? "Waiting for the certificate" : left < 0 ? "Expired" : `${left} days left`}
          </span>
          {!c.pending && !c.trusted && <span className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 text-2xs leading-4 text-fg-muted">{c.selfSigned ? "Self-signed" : "Not publicly trusted"}</span>}
        </div>
        <div className="truncate text-2xs text-fg-muted">
          {(c.hosts ?? []).join(", ")}
          {c.inUse?.length ? ` · serving ${c.inUse.join(", ")}` : c.pending ? "" : " · not in use"}
        </div>
      </div>
      <Button size="icon-sm" variant="ghost" aria-label={`Actions for ${c.name}`} onClick={(e) => onMenu(e)}>
        <MoreHorizontal size={14} />
      </Button>
    </div>
  );
}

function readFile(e: ChangeEvent<HTMLInputElement>, set: (s: string) => void) {
  const f = e.target.files?.[0];
  if (f) void f.text().then(set);
  e.target.value = "";
}

function CertDialog({ projectId, dlg, onClose, onDone }: { projectId: string; dlg: Dlg; onClose(): void; onDone(): void }) {
  const [name, setName] = useState("");
  const [cert, setCert] = useState("");
  const [key, setKey] = useState("");
  const [hosts, setHosts] = useState("");
  const [keyType, setKeyType] = useState<"ecdsa" | "rsa">("ecdsa");
  const [err, setErr] = useState<string | null>(null);
  const [made, setMade] = useState<Certificate | null>(null);
  const [seen, setSeen] = useState<Dlg>(null);
  if (dlg !== seen) {
    setSeen(dlg);
    setName(dlg?.mode === "replace" ? dlg.cert.name : "");
    setCert("");
    setKey("");
    setHosts("");
    setErr(null);
    setMade(null);
  }
  const replace = dlg?.mode === "replace" ? dlg.cert : null;

  const submit = async () => {
    setErr(null);
    try {
      if (dlg?.mode === "csr") {
        const list = hosts.split(/[,\s]+/).filter(Boolean);
        setMade(await routerApi.createCSR(projectId, list, keyType, name || undefined));
        onDone();
        return;
      }
      const body = { name: name || undefined, certificate: cert, privateKey: key || undefined };
      const c = replace ? await routerApi.replaceCertificate(replace.id, body) : await routerApi.uploadCertificate(projectId, body);
      toast({ tone: "success", title: `${c.name} saved`, description: c.warnings?.length ? c.warnings.join(" ") : `Covers ${(c.hosts ?? []).join(", ")}. The routers use it within a moment.` });
      onDone();
      onClose();
    } catch (e) {
      setErr(errorText(e));
    }
  };

  const title = dlg?.mode === "csr" ? "Generate a signing request" : replace?.pending ? "Upload the issued certificate" : replace ? `Replace ${replace.name}` : "Upload a certificate";
  return (
    <Dialog
      open={!!dlg}
      onOpenChange={(o) => !o && onClose()}
      title={title}
      description={
        dlg?.mode === "csr"
          ? "Kild makes the private key and keeps it sealed; give the request to your certificate authority, then upload what it issues on the new row."
          : "PEM text: your certificate first, then its intermediates. The key is stored encrypted and never shown again."
      }
      size="lg"
      footer={
        made ? (
          <Button variant="primary" onClick={onClose}>
            Done
          </Button>
        ) : (
          <>
            <Button variant="ghost" onClick={onClose}>
              Cancel
            </Button>
            <Button variant="primary" onClick={submit} disabled={dlg?.mode === "csr" ? !hosts.trim() : !cert.trim() || (!replace && !key.trim())}>
              {dlg?.mode === "csr" ? "Generate" : "Check and save"}
            </Button>
          </>
        )
      }
    >
      {made ? (
        <div className="flex flex-col gap-2">
          <Textarea readOnly value={made.csr ?? ""} mono className="h-48" aria-label="Signing request" />
          <Button size="sm" icon={Copy} className="self-start" onClick={() => copy(made.csr ?? "", "Signing request")}>
            Copy signing request
          </Button>
        </div>
      ) : (
        <div className="flex flex-col gap-3">
          <Input value={name} onChange={(e) => setName(e.target.value)} placeholder="Name (default: its first host)" aria-label="Name" />
          {dlg?.mode === "csr" ? (
            <>
              <Input value={hosts} onChange={(e) => setHosts(e.target.value)} placeholder="app.example.com, *.example.com" mono aria-label="Hosts" />
              <Segmented
                size="sm"
                aria-label="Key type"
                value={keyType}
                onChange={setKeyType}
                items={[
                  { value: "ecdsa", label: "ECDSA P-256" },
                  { value: "rsa", label: "RSA 2048" },
                ]}
              />
            </>
          ) : (
            <>
              <PemField label="Certificate chain" value={cert} onChange={setCert} placeholder="-----BEGIN CERTIFICATE-----" />
              {!replace?.pending && (
                <PemField label={replace ? "Private key (leave empty to keep the current one)" : "Private key"} value={key} onChange={setKey} placeholder="-----BEGIN PRIVATE KEY-----" />
              )}
            </>
          )}
          <p className={cn("min-h-4 text-xs", err ? "text-danger" : "text-transparent")} role={err ? "alert" : undefined}>
            {err ? <SettingText text={err} /> : "."}
          </p>
        </div>
      )}
    </Dialog>
  );
}

function PemField({ label, value, onChange, placeholder }: { label: string; value: string; onChange(v: string): void; placeholder: string }) {
  return (
    <label className="flex flex-col gap-1 text-xs font-medium text-fg-muted">
      <span className="flex items-center justify-between">
        {label}
        <span className="relative cursor-pointer text-accent">
          Choose file…
          <input type="file" accept=".pem,.crt,.cer,.key,text/plain" className="absolute inset-0 cursor-pointer opacity-0" onChange={(e) => readFile(e, onChange)} />
        </span>
      </span>
      <Textarea value={value} onChange={(e) => onChange(e.target.value)} placeholder={placeholder} mono spellCheck={false} className="h-32" />
    </label>
  );
}
