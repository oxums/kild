// Mock local CA (?mock=1), shaped like GET /v1/ingress/local-ca: the n/caddy
// default suffixes, and a placeholder PEM served as a data: URL so Download
// works without a server (the real one is GET /v1/ingress/local-ca.crt).
// Every probe fails in the mock (nothing answers at *.kild.localhost), so the
// "isn't trusted yet" hint shows on generated domains.
import type { LocalCa, LocalCaApi } from "@/forms/widgets/local-ca";

const PEM = "-----BEGIN CERTIFICATE-----\nTW9jayBLaWxkIExvY2FsIENBOiBub3QgYSByZWFsIGNlcnRpZmljYXRlLg==\n-----END CERTIFICATE-----\n";

export function mockLocalCa(): LocalCaApi {
  const ca: LocalCa = {
    available: true,
    certificateUrl: `data:application/x-pem-file;base64,${btoa(PEM)}`,
    internalSuffixes: [".localhost", ".internal", ".test", ".local", ".lan", ".home.arpa"],
    allInternal: false,
    plainHttpSuffixes: [".localhost"],
    sha256: "3F:9A:1C:7E:52:B0:D4:88:0E:6B:A1:47:C2:19:F5:3D:8E:20:7A:B6:91:4C:E3:05:DD:72:18:A9:6F:C0:3B:E4",
    routerId: "n_caddy",
  };
  return { get: async () => ca };
}
