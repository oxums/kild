import { describe, expect, it } from "vitest";
import { osGuess } from "./local-ca";

describe("install commands", () => {
  it("guesses the system, Firefox and Chrome on Linux first", () => {
    expect(osGuess({ userAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:133.0) Gecko/20100101 Firefox/133.0", platform: "Win32" })).toBe("firefox");
    expect(osGuess({ userAgent: "Mozilla/5.0 (Windows NT 10.0) Chrome/131.0", userAgentData: { platform: "Windows" } })).toBe("windows");
    expect(osGuess({ userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Version/18.1 Safari/605.1.15", platform: "MacIntel" })).toBe("macos");
    expect(osGuess({ userAgent: "Mozilla/5.0 (X11; Linux x86_64) Chrome/131.0", platform: "Linux x86_64" })).toBe("chrome-linux");
    expect(osGuess({ userAgent: "curl", platform: "Linux x86_64" })).toBe("debian");
    expect(osGuess({})).toBe("debian");
  });
});
