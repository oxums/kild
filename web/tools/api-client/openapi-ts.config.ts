import { defineConfig } from "@hey-api/openapi-ts";

// Input is written by `go run ./cmd/kild openapi` (see web/package.json `gen:api`).
export default defineConfig({
  input: "../../../gen/openapi/kild.json",
  output: { path: "../../src/gen/api" },
  plugins: ["@hey-api/client-fetch", "@hey-api/typescript", "@hey-api/sdk"],
});
