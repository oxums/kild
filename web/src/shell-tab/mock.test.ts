import { describe, expect, it } from "vitest";
import { mockShellApi } from "./mock";
import { ShellSession, type ShellSnapshot } from "./protocol";

const until = async (f: () => boolean) => {
  for (let i = 0; i < 100 && !f(); i++) await new Promise((r) => setTimeout(r, 10));
  expect(f()).toBe(true);
};

describe("mock shell (?mock=1)", () => {
  it("speaks the protocol: prompt, echo, resume, exit", async () => {
    const api = mockShellApi();
    let out = "";
    let snap: ShellSnapshot | undefined;
    const opts = { resourceId: "res_1", factory: api.socket, cols: 80, rows: 24, base: "http://localhost/", delays: [10], window: 1000, ping: 0, onChange: (s: ShellSnapshot) => (snap = s) };
    const s = new ShellSession({ ...opts, onOutput: (b) => (out += new TextDecoder().decode(b)) });
    s.connect();
    await until(() => out.includes(":/app# "));
    s.send("echo kild-mock\r");
    await until(() => out.includes("kild-mock\r\nroot@"));
    expect(await api.sessions()).toHaveLength(1);

    // A second tab resumes from offset 0 and gets the whole history; the first is detached.
    let replay = "";
    const t = new ShellSession({ ...opts, sessionId: snap!.sessionId, onOutput: (b) => (replay += new TextDecoder().decode(b)), onChange: () => {} });
    t.connect();
    await until(() => replay === out);
    await until(() => snap?.phase === "detached");

    t.send("exit\r");
    await until(() => t.state.phase === "ended");
    expect(await api.sessions()).toHaveLength(0);
  });
});
