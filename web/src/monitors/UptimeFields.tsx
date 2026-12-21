// The uptime part of the monitor editor (D218, D283): HTTP, TCP, DNS or
// certificate, each with only its own fields, plus retries before down.
// The type switch keeps the host when it can (https://shop.example.com →
// shop.example.com), so trying another check costs no retyping.
import { FileLock2, Globe, Network, Waypoints } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useReduce, useSpring } from "@/lib/motion";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { changeCheck } from "./logic";
import type { CheckType, MonitorInput, RecordType } from "./types";

const TYPES: { value: CheckType; label: string; icon: typeof Globe; title: string }[] = [
  { value: "http", label: "HTTP", icon: Globe, title: "Fetch a URL: status code, body text, response time" },
  { value: "tcp", label: "TCP", icon: Network, title: "A port accepts connections; optionally send a line and expect a reply" },
  { value: "dns", label: "DNS", icon: Waypoints, title: "A name resolves, optionally to the records you expect" },
  { value: "cert", label: "Certificate", icon: FileLock2, title: "A TLS certificate is valid, trusted, for the name, and not expiring soon" },
];
const RECORDS: RecordType[] = ["A", "AAAA", "CNAME", "MX", "NS", "TXT"];
const WANT_HINT: Record<string, string> = {
  A: "An address among the answers, like 93.184.215.14",
  AAAA: "An address among the answers",
  CNAME: "The target name, like shop.example.net",
  MX: "A mail host, or “10 mx.example.com”",
  NS: "A name server, like ns1.example.com",
  TXT: "Text one record contains, like v=spf1",
};

const num = (v: string) => (v.trim() === "" ? undefined : Number(v));

export function UptimeFields({ d, set, setD, show }: { d: MonitorInput; set(p: Partial<MonitorInput>): void; setD(d: MonitorInput): void; show(k: keyof MonitorInput): string | undefined }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const t = (d.checkType || "http") as CheckType;
  return (
    <>
      <Field label="Check">
        <Segmented aria-label="Check type" size="sm" value={t} onChange={(v) => setD(changeCheck(d, v))} items={TYPES} />
      </Field>
      {/* One frame per type; the swap is a quick cross-fade, so the timing fields below move only by the height difference. */}
      <AnimatePresence initial={false} mode="popLayout">
        <motion.div
          key={t}
          initial={reduce ? { opacity: 0 } : { opacity: 0, y: -4, filter: "blur(2px)" }}
          animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
          exit={{ opacity: 0, transition: { duration: 0.1 } }}
          transition={spring}
        >
          {t === "http" ? (
            <>
              <div className="grid grid-cols-[96px_1fr] gap-2">
                <Field label="Method">
                  <Select className="w-full min-w-0" aria-label="Method" value={d.method ?? "GET"} onChange={(method) => set({ method })} items={["GET", "HEAD", "POST"].map((m) => ({ value: m as "GET", label: m }))} />
                </Field>
                <Field label="URL" htmlFor="mon-url" error={show("url")} hint="Checked from the Kild server and any probes">
                  <Input id="mon-url" mono value={d.url ?? ""} onChange={(e) => set({ url: e.target.value })} placeholder="https://example.com/health" spellCheck={false} />
                </Field>
              </div>
              <div className="grid grid-cols-3 gap-2">
                <Field label="Accepted status" htmlFor="mon-status" hint="200-399 or 200,204">
                  <Input id="mon-status" mono value={d.expectStatus ?? ""} onChange={(e) => set({ expectStatus: e.target.value })} placeholder="200-399" />
                </Field>
                <Field label="Body contains" htmlFor="mon-kw" hint="Optional">
                  <Input id="mon-kw" value={d.keyword ?? ""} onChange={(e) => set({ keyword: e.target.value || undefined })} placeholder="ok" />
                </Field>
                <Field label="Slowest, ms" htmlFor="mon-slow" hint="0: any">
                  <Input id="mon-slow" mono inputMode="numeric" value={d.threshold ?? ""} onChange={(e) => set({ threshold: Number(e.target.value) || undefined })} placeholder="2000" />
                </Field>
              </div>
            </>
          ) : t === "tcp" ? (
            <>
              <div className="grid grid-cols-[1fr_96px] gap-2">
                <Field label="Host" htmlFor="mon-host" error={show("host")} hint="A name or an IP address">
                  <Input id="mon-host" mono value={d.host ?? ""} onChange={(e) => set({ host: e.target.value.trim() })} placeholder="db.example.com" spellCheck={false} />
                </Field>
                <Field label="Port" htmlFor="mon-port" error={show("port")}>
                  <Input id="mon-port" mono inputMode="numeric" value={d.port ?? ""} onChange={(e) => set({ port: num(e.target.value) })} placeholder="5432" />
                </Field>
              </div>
              <div className="grid grid-cols-2 gap-2">
                <Field label="Send" htmlFor="mon-send" hint="Optional; \n \r \t \xNN work">
                  <Input id="mon-send" mono value={d.send ?? ""} onChange={(e) => set({ send: e.target.value || undefined })} placeholder="PING\r\n" spellCheck={false} />
                </Field>
                <Field label="Reply contains" htmlFor="mon-expect" hint="Empty: an open port is enough">
                  <Input id="mon-expect" mono value={d.expect ?? ""} onChange={(e) => set({ expect: e.target.value || undefined })} placeholder="+PONG" spellCheck={false} />
                </Field>
              </div>
            </>
          ) : t === "dns" ? (
            <>
              <div className="grid grid-cols-[1fr_96px] gap-2">
                <Field label="Name" htmlFor="mon-host" error={show("host")}>
                  <Input id="mon-host" mono value={d.host ?? ""} onChange={(e) => set({ host: e.target.value.trim() })} placeholder="example.com" spellCheck={false} />
                </Field>
                <Field label="Record">
                  <Select className="w-full min-w-0" aria-label="Record type" value={(d.record || "A") as RecordType} onChange={(record) => set({ record })} items={RECORDS.map((r) => ({ value: r, label: r }))} />
                </Field>
              </div>
              <div className="grid grid-cols-2 gap-2">
                <Field label="Expect" htmlFor="mon-expect" hint={WANT_HINT[d.record || "A"]}>
                  <Input id="mon-expect" mono value={d.expect ?? ""} onChange={(e) => set({ expect: e.target.value || undefined })} spellCheck={false} />
                </Field>
                <Field label="Resolver" htmlFor="mon-res" hint="Empty: the server's own">
                  <Input id="mon-res" mono value={d.resolver ?? ""} onChange={(e) => set({ resolver: e.target.value.trim() || undefined })} placeholder="1.1.1.1" spellCheck={false} />
                </Field>
              </div>
            </>
          ) : (
            <div className="grid grid-cols-[1fr_96px_1fr] gap-2">
              <Field label="Host" htmlFor="mon-host" error={show("host")}>
                <Input id="mon-host" mono value={d.host ?? ""} onChange={(e) => set({ host: e.target.value.trim() })} placeholder="example.com" spellCheck={false} />
              </Field>
              <Field label="Port" htmlFor="mon-port" error={show("port")}>
                <Input id="mon-port" mono inputMode="numeric" value={d.port ?? ""} onChange={(e) => set({ port: num(e.target.value) })} placeholder="443" />
              </Field>
              <Field label="Down within, days" htmlFor="mon-days" hint="Empty: monitors.cert.expires_within">
                <Input id="mon-days" mono inputMode="numeric" value={d.expiresWithinDays ?? ""} onChange={(e) => set({ expiresWithinDays: num(e.target.value) })} placeholder="14" />
              </Field>
            </div>
          )}
        </motion.div>
      </AnimatePresence>
      <Field label="Retries before down" htmlFor="mon-retries" error={show("retries")} hint="Tried again this many times first, so one dropped packet does not alert. Empty: monitors.uptime.retries">
        <Input id="mon-retries" mono inputMode="numeric" className="w-24" value={d.retries ?? ""} onChange={(e) => set({ retries: num(e.target.value) })} placeholder="1" />
      </Field>
    </>
  );
}
