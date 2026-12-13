import { describe, expect, it } from "vitest";
import { commandIn, proseOf } from "./logic";

describe("commandIn", () => {
  it("finds the command at the end of a fix", () => {
    expect(commandIn("Add a v/btrfs component. v/btrfs needs: sudo apt-get install -y btrfs-progs")).toBe("sudo apt-get install -y btrfs-progs");
    expect(commandIn("Load the module: sudo modprobe zfs")).toBe("sudo modprobe zfs");
    expect(commandIn("dnf install btrfs-progs")).toBe("dnf install btrfs-progs");
  });
  it("stops at the end of the command, not the sentence", () => {
    expect(commandIn("on btrfs (sudo apt-get install -y btrfs-progs) and add v/btrfs")).toBe("sudo apt-get install -y btrfs-progs");
    expect(commandIn("with ZFS (sudo apt-get install -y zfsutils-linux); then bind it")).toBe("sudo apt-get install -y zfsutils-linux");
  });
  it("leaves the prose without the command", () => {
    const fix = "Add v/btrfs. v/btrfs needs: sudo apt-get install -y btrfs-progs";
    expect(proseOf(fix, commandIn(fix))).toBe("Add v/btrfs.");
    expect(proseOf("Put it on btrfs (sudo apt-get install -y btrfs-progs) first.", "sudo apt-get install -y btrfs-progs")).toBe("Put it on btrfs first.");
    expect(proseOf("No command here.", undefined)).toBe("No command here.");
  });
  it("is undefined without one", () => {
    expect(commandIn("Bind the volume to v/zfs in its Settings.")).toBeUndefined();
    expect(commandIn(undefined)).toBeUndefined();
    expect(commandIn("an aptitude problem")).toBeUndefined();
  });
});
