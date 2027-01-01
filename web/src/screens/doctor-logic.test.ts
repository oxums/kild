import { beforeEach, describe, expect, it, vi } from "vitest";
import { type Check } from "./doctor-logic";
import { clearWizard, loadWizard, saveWizard } from "./setup-wizard";
import { checkMenu } from "./doctor-parts";

const c = (id: string, status: Check["status"], extra: Partial<Check> = {}): Check => ({ id, group: "host", title: id, status, ...extra });

describe("wizard state", () => {
  beforeEach(() => clearWizard());
  it("round-trips and rejects garbage", () => {
    expect(loadWizard()).toBeNull();
    saveWizard({ step: "summary", choices: { reach: "public", domain: "a.com" }, domainInput: "a.com" });
    expect(loadWizard()).toEqual({ step: "summary", choices: { reach: "public", domain: "a.com" }, domainInput: "a.com" });
    sessionStorage.setItem("kild.setup.wizard", JSON.stringify({ step: "token" }));
    expect(loadWizard()).toBeNull();
    sessionStorage.setItem("kild.setup.wizard", "{");
    expect(loadWizard()).toBeNull();
  });
});

describe("the fix's command", () => {
  const copyItem = (ch: Check) => {
    const item = checkMenu(ch)[0];
    if (item?.kind !== "item") throw new Error("first entry isn't an item");
    return item;
  };
  it("copies only the command, never the prose", async () => {
    const writeText = vi.fn((text: string) => Promise.resolve(void text));
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    const item = copyItem(c("host.firewall", "warn", { fix: "Allow the ingress ports through ufw.", command: "sudo ufw allow 80/tcp && sudo ufw allow 443/tcp" }));
    expect(item.label).toBe("Copy command");
    expect(item.disabled).toBeFalsy();
    item.onSelect();
    await vi.waitFor(() => expect(writeText).toHaveBeenCalledWith("sudo ufw allow 80/tcp && sudo ufw allow 443/tcp"));
  });
});
