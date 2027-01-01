import { describe, expect, test } from "vitest";
import { defaultShell, shellLine } from "./logic";

describe("cache logic", () => {
  test("tool cache variables are quoted for each shell like kild cache env", () => {
    expect(shellLine("sh", "A", "it's")).toBe("export A='it'\\''s'");
    expect(shellLine("powershell", "A", "it's")).toBe("$env:A = 'it''s'");
    expect(shellLine("fish", "A", "it's")).toBe("set -gx A 'it\\'s'");
    expect(shellLine("cmd", "A", "x")).toBe('set "A=x"');
    expect(defaultShell("Win32")).toBe("powershell");
    expect(defaultShell("MacIntel")).toBe("sh");
  });
});
