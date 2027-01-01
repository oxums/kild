import { describe, expect, it } from "vitest";
import { commandOf } from "./logic";

describe("update logic", () => {
  it("finds the command in a fix", () => {
    expect(commandOf("go back instead: sudo kild update rollback. To downgrade anyway: …")).toBe("sudo kild update rollback");
    expect(commandOf("enable it: sudo systemctl enable --now kild-update.path  (if it does not exist, rerun)")).toBe("sudo systemctl enable --now kild-update.path");
    expect(commandOf("nothing was lost. Read why (journalctl -u kild -n 100 --no-pager), report it")).toBe("journalctl -u kild -n 100 --no-pager");
    // Other init systems (D194).
    expect(commandOf("check it: rc-service kild status; then retry: sudo kild update")).toBe("rc-service kild status");
    expect(commandOf("start it: sudo sv up kild-update (if it does not exist, rerun the installer)")).toBe("sudo sv up kild-update");
    expect(commandOf("check for updates first")).toBeUndefined();
  });
});
