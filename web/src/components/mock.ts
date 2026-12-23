// Mock drop-in packages (?mock=1): a verified egress package in use, an
// experimental native library, a chat component in WebAssembly, and one refused for a bad signature, so every
// row state shows. Uploads are "verified" by name: *.kpkg loads, anything else is refused.
import { ApiError } from "@/api/api";
import type { ComponentPackage, PackageList, PackagesApi } from "./api";
import { tiers } from "./TierBadge";

const now = () => new Date().toISOString();
const sha = (s: string) => Array.from({ length: 64 }, (_, i) => "0123456789abcdef"[(s.charCodeAt(i % s.length) + i) % 16]).join("");

export function mockPackages(): PackagesApi {
  let items: ComponentPackage[] = [
    {
      file: "wg-gateway-1.4.2.kpkg", sha256: sha("wg"), signer: "trusted", keyId: "3F1A9C2E7B44D015", publisher: "Acme Networks", version: "1.4.2",
      state: "loaded", id: "e/wg-gateway", kind: "egress", stability: "stable", description: "WireGuard egress through your own gateway.", mode: "process",
      platform: "linux/amd64", platforms: ["linux/amd64", "linux/arm64"], contracts: { component: "1.0", egress: "1.0" }, tier: "verified", size: 9_430_112, instances: 1, checkedAt: now(),
    },
    {
      file: "geoip-0.2.0.kpkg", sha256: sha("geo"), version: "0.2.0", publisher: "you",
      state: "loaded", id: "o/geoip", kind: "telemetry", stability: "experimental", description: "Native GeoIP enrichment (a C library through the shim).", mode: "native",
      platform: "linux/amd64", platforms: ["linux/amd64"], contracts: { component: "1.0", telemetry: "1.0" }, tier: "experimental", size: 1_204_221, instances: 0, checkedAt: now(),
    },
    {
      file: "matrix-1.0.3.kpkg", sha256: sha("matrix"), signer: "trusted", keyId: "3F1A9C2E7B44D015", publisher: "Acme Networks", version: "1.0.3",
      state: "loaded", id: "chat/matrix", kind: "chat", stability: "stable", description: "Kild's notifications and commands in Matrix rooms.", mode: "wasm",
      sandbox: { internet: true, hosts: ["matrix.org", "*.matrix.org"], memoryBytes: 128 * 2 ** 20, callTimeoutMs: 30_000 },
      platform: "linux/amd64", platforms: ["wasm"], contracts: { component: "1.0", chat: "1.0" }, tier: "verified", size: 1_310_720, instances: 0, checkedAt: now(),
    },
    {
      file: "s3-mirror-2.0.0.kpkg", sha256: sha("s3"), version: "2.0.0", keyId: "AA01BC22DD33EE44",
      state: "rejected", error: "s3-mirror-2.0.0.kpkg is signed by key AA01BC22DD33EE44, which this server does not trust. To trust its publisher, add their public key (RW…) to Settings › component.packages.trusted_keys, then rescan.",
      platform: "linux/amd64", size: 12_002_004, instances: 0, checkedAt: now(),
    },
  ];
  const list = (): PackageList => ({ items, dir: "/var/lib/kild/components/drop-in", platform: "linux/amd64", allowUnsigned: false, trustedKeys: 1, tiers });
  return {
    list: async () => list(),
    rescan: async () => {
      items = items.map((p) => ({ ...p, checkedAt: now() }));
      return list();
    },
    async upload(f, replace, name = f.name) {
      if (items.some((p) => p.file === name) && !replace) throw new ApiError(409, "Already there", `${name} is already in the drop-in folder: repeat with ?replace=true.`, "package_refused");
      const ok = name.endsWith(".kpkg");
      const p: ComponentPackage = ok
        ? { file: name, sha256: sha(name), version: "1.0.0", state: "loaded", id: `e/${name.replace(/[-.].*$/, "")}`, kind: "egress", mode: "process", tier: "community",
            platform: "linux/amd64", platforms: ["linux/amd64"], contracts: { component: "1.0", egress: "1.0" }, size: f.size, instances: 0, checkedAt: now() }
        : { file: name, sha256: sha(name), version: "", state: "rejected", error: `${name} is not a valid package: it is not a tar archive. Build one with: kild components pack <folder>`,
            platform: "linux/amd64", size: f.size, instances: 0, checkedAt: now() };
      items = [...items.filter((x) => x.file !== name), p];
      return p;
    },
    async remove(file) {
      const p = items.find((x) => x.file === file);
      if (!p) throw new ApiError(404, "Not found", `${file} is not in the drop-in folder.`);
      if (p.instances > 0) throw new ApiError(409, "In use", `${p.id} has ${p.instances} instance(s): delete them in Components first.`, "package_in_use");
      items = items.filter((x) => x !== p);
    },
  };
}
