import { describe, expect, it } from "vitest";
import { isStarting, silentReason, startingStep } from "./listen";

describe("a running deployment nothing listens in", () => {
  const starting = "Starting: nothing listens on port 25565 yet. This is usual while an app loads; it turns to Running by itself";
  const silent = "Not answering: nothing listens on port 25565, 5m after it started. Make the app listen on port 25565.";
  it("starts, then is overdue", () => {
    expect(isStarting("active", starting)).toBe(true);
    expect(silentReason("active", starting)).toBeUndefined();
    expect(startingStep(starting)).toBe("Nothing listens on port 25565 yet. This is usual while an app loads; it turns to Running by itself.");
    expect(isStarting("active", silent)).toBe(false);
    expect(silentReason("active", silent)).toBe("Nothing listens on port 25565, 5m after it started. Make the app listen on port 25565.");
  });
  it("says nothing of one that answers or does not run", () => {
    for (const [state, message] of [["active", undefined], ["active", "Running"], ["crashed", silent], ["sleeping", starting]] as const) {
      expect(isStarting(state, message)).toBe(false);
      expect(silentReason(state, message)).toBeUndefined();
    }
  });
});
