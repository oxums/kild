# P2 storage: buckets, S3 gateway, snapshot volumes

How the storage agent's part of P2 (OXU-641) fits together. The plan is [08-data-and-storage.md](08-data-and-storage.md) (buckets) and [05-runtime-backends.md](05-runtime-backends.md) (volumes); ownership and shared-file rules are in [23-p2-build.md](23-p2-build.md).

## Pieces and where they live

| Piece | Path | What it is |
|---|---|---|
| Storage contract | `proto/kild/storage/v1/storage.proto` | `kild.storage.v1`: buckets, put/get (ranges)/head/list/delete/copy, multipart. Streams for data |
| `s/local` | `plugins/storage/local/` | Objects as files under a directory on this node |
| `s/fake` | `plugins/storage/fake/` | `s/local` in the component's state directory, for dev mode, UI work and tests |
| `s/s3` | `plugins/storage/s3/` | Any S3-compatible store (AWS, MinIO, Garage, RustFS, SeaweedFS…), through minio-go |
| `s/r2` | `plugins/storage/r2/` | Cloudflare R2: `s/s3` with R2's endpoint, region `auto` and R2's limits |
| Conformance | `test/conformance/storage.go` | Golden scenarios for `kind: storage` |
| S3 gateway | `core/s3gw/` | The S3 HTTP protocol: SigV4 (header, presigned query, `aws-chunked` streaming with and without signatures, trailers), XML, errors, CORS |
| Kild buckets | `core/s3gw/buckets/` | Bucket records, per-bucket keys, the resolver the gateway uses, usage cache, quota, deleted-bucket grace |
| Volume snapshots | `proto/kild/volume/v1` (`ListSnapshots`, `DeleteSnapshot`, labels), `plugins/volume/cow/` (shared driver), `plugins/volume/btrfs/`, `plugins/volume/zfs/` | Copy-on-write volume drivers with snapshots |
| API | `core/api/ops_buckets*.go`, `core/api/ops_snapshots*.go` | Documented, token-auth HTTP API |
| CLI | `cmd/kild/cli_buckets.go` | `kild buckets [ls\|get\|put\|presign\|keys [create\|revoke\|rotate]]`, `kild snapshots [take\|delete\|restore\|clone]` |
| UI | `web/src/buckets/` (and `web/src/buckets/snapshots/`) | Bucket node and panel, object browser, keys, usage; volume snapshots list |

## Storage components

- Backend bucket names are chosen by the gateway: `kild-<26-char lowercase ulid>` (31 chars, valid S3). A component never sees the names clients use.
- `s/local` layout under its root: `<root>/<bucket>/bucket.json`, objects under `<root>/<bucket>/objects/` keyed by a hash of the key (so any key, including `..`, `//`, very long keys and keys that are prefixes of others, is safe) with a sidecar metadata file holding the real key, size, etag, headers and user metadata. Listing reads an index (one small file per object or an append-only index) sorted by key; it must be correct for 100k objects. Multipart parts under `<root>/<bucket>/uploads/<upload id>/`. Writes go to a temp file, fsync, rename: a crash never leaves a half object visible.
- `s/s3` config: `endpoint`, `region`, `accessKeyId`, `secretAccessKey` (x-secret), `pathStyle` (auto/on/off), `bucketPrefix` (default `kild-`; created buckets are `<prefix><gateway name minus "kild-">`) or `sharedBucket` (one existing bucket, Kild buckets become key prefixes `<gateway name>/`), `tlsSkipVerify` (advanced, warns), `testBucket` used by TestConfig. `s/r2` config: `accountId`, `accessKeyId`, `secretAccessKey`, `jurisdiction` (default/eu/fedramp), same bucket modes; endpoint is derived (`https://<account>.r2.cloudflarestorage.com`, `…eu.r2…` for EU), region `auto`.
- R2 specifics (documented in the component and here): region is always `auto`; no object ACLs and no per-object storage classes beyond Standard/Infrequent Access; multipart parts (except the last) must all be the same size (R2 rule) and at least 5 MiB; max 10,000 parts; `CopyObject` limited to 5 GiB per call; bucket-scoped API tokens are made in the Cloudflare dashboard (R2 → Manage API tokens → "Object Read & Write" for specific buckets) — with `sharedBucket` mode one bucket-scoped token is enough; jurisdiction-restricted buckets use the jurisdiction endpoint.

## S3 gateway

- Own listener `s3.gateway.listen` (default `:7690`), and also served on the main listener when the request's host equals `s3.gateway.host` (empty: off). Path-style always; virtual-host style when `s3.gateway.host` is set and the host is `<bucket>.<s3.gateway.host>`.
- Region: `s3.gateway.region` (default `kild`); requests signed for any region are accepted only if they name this region or `us-east-1` (SDK default) — configurable `s3.gateway.accept_any_region` (default true).
- Auth: AWS SigV4 in the `Authorization` header, presigned query (`X-Amz-*`, expiry ≤ `s3.gateway.presign.max_expiry`, default 7 days), `STREAMING-AWS4-HMAC-SHA256-PAYLOAD` (per-chunk signatures), `STREAMING-UNSIGNED-PAYLOAD-TRAILER` and `STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER` (the default framing of recent AWS SDKs, with `x-amz-checksum-*` trailers verified), `UNSIGNED-PAYLOAD`, clock skew `s3.gateway.max_skew` (15 min). SigV2 is refused with a message saying to use SigV4. Anonymous requests only on public buckets (D164): GetObject and HeadObject (only under `publicPrefixes` when set), HeadBucket and GetBucketLocation, and ListObjects(V2) only with `publicList` (and a `prefix` inside the public folders); never writes. `s3.gateway.public.allowed` off refuses them all.
- Operations: ListBuckets (the key's bucket only), HeadBucket, GetBucketLocation, GetBucketVersioning (always unversioned), ListObjects (v1) and ListObjectsV2 (with `encoding-type=url`, delimiter, prefix, start-after, continuation, fetch-owner ignored), GetObject (Range incl. suffix and open ranges, `If-Match`/`If-None-Match`/`If-Modified-Since`/`If-Unmodified-Since`, `response-*` overrides on presigned GETs), HeadObject, PutObject (Content-MD5, `x-amz-checksum-*`, `x-amz-meta-*`, system headers), CopyObject (`x-amz-copy-source`, `x-amz-metadata-directive`, copy-source conditionals), DeleteObject, DeleteObjects (quiet mode), CreateMultipartUpload, UploadPart, UploadPartCopy, CompleteMultipartUpload, AbortMultipartUpload, ListParts, ListMultipartUploads, OPTIONS preflight, GetBucketCors, GetBucketPolicy (the policy equivalent to the public settings) and GetBucketPolicyStatus. CORS: a bucket's own rules (`config.cors`, S3 semantics: first rule matching origin, method and requested headers answers; none matching means no CORS headers and a 403 preflight), else the origins in `s3.gateway.cors.origins`. Anything else: `501 NotImplemented` with the operation named; PutBucketCors, PutBucketPolicy and PutPublicAccessBlock point at the Access tab and `PUT …/access`, since bucket config is staged. Errors are S3 XML (`Code`, `Message`, `Resource`, `RequestId`) with Kild's what/why/fix in `Message`.
- Quota: a bucket's `maxBytes` (0 = none) checked before PutObject/UploadPart/Copy with cached usage plus the request's declared size: `403 QuotaExceeded`-style `EntityTooLarge`… with a message naming the limit and where to raise it. Teams' `core/quota` is consulted too once it exists.
- Package API (`core/s3gw`): `New(Options{Resolver, Config, Logger}) *Gateway` (an `http.Handler`), `Resolver` interface (`Key(ctx, accessKeyID) (*Key, error)`, `Bucket(ctx, name) (*Bucket, error)`, `Usage(ctx, bucket) (int64, error)`), `Presign(PresignInput) (string, error)` for the API and UI.

## Kild buckets (`core/s3gw/buckets`)

- A bucket is a `bucket` resource in the environment document, bound to a storage instance by the `storage` binding aspect (resource, then environment, then the `s3.instance` default setting, then the default `s` instance).
- Bucket record, kept in the generic records store (`store.Record`, kind `s3.bucket`, id = S3 name, scope = environment; no migration and no Store interface change): environment, resource, a copy of the resource for Restore, S3 name (unique, `<slug(name)>-<6 random a-z0-9>`, kept on rename), backend name (`kild-<ulid>`), storage instance, created, deleted (grace), public flag.
- Keys: per bucket, many. Access key id `KILD` + 16 base32 chars, secret 40 chars, sealed at rest with the project's data key (records store, kind `s3.key`, scope = bucket). Permission `read` or `readwrite`. Optional expiry, last used, revoked. The first key is made with the bucket and written to the bucket resource's variables (`BUCKET`, `ENDPOINT`, `REGION`, `ACCESS_KEY_ID`, `SECRET_ACCESS_KEY` sealed, plus `AWS_ENDPOINT_URL_S3`, `AWS_REGION`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `S3_BUCKET`) so `${{ Media.ACCESS_KEY_ID }}` works and draws a wire. Rotate: make a new key, stage the variables, keep the old key working until revoked (overlap).
- Deleting a bucket resource and deploying leaves the data for `s3.buckets.delete_grace` (7 days); Restore re-stages the resource with the same id. After the grace a job deletes the backend bucket.

## Volume snapshots

- Contract additions (backwards compatible): `ListSnapshots`, `DeleteSnapshot`, `SnapshotRequest.labels`, `SnapshotResponse.snapshot`, `VolumeSnapshot`. `capabilities.snapshots` now covers all five calls.
- `plugins/volume/cow`: one driver for copy-on-write filesystems with a `Backend` interface (create data, delete data, snapshot, clone, restore, delete snapshot, usage, quota). Same on-disk layout as `v/dir` (`<root>/<id>/meta.json`, data at `<root>/<id>/data`), so `c/container` mounts it unchanged with its `volumeRoot` pointed at the driver's root. Leases and generations behave exactly like `v/dir`.
- `v/btrfs`: `data` is a subvolume; snapshots are read-only subvolumes under `<root>/.snapshots/<id>`; clone and restore are writable snapshots of a snapshot; sizes enforced with qgroups when quotas are on (else advisory, said in the diagnostics). Needs `btrfs-progs`.
- `v/zfs`: `data` is the dataset `<parent>/<id>` mounted at `<root>/<id>/data`; snapshots are `<dataset>@<id>`; Clone is `zfs clone` (the snapshot is pinned), Restore is clone then `zfs promote` (independent of the source, so the old volume can be deleted); sizes are `refquota`. Deleting a snapshot that clones depend on defers it (`zfs destroy -d`). Needs `zfsutils-linux` and the zfs kernel module.
- Restore is staged: a new volume resource in the user's draft, and with `replace` the service's attachment moves to it at the same mount path. Nothing changes until the draft is deployed.
- Missing tools are reported with the exact fix: `sudo apt-get install -y btrfs-progs`, `sudo apt-get install -y zfsutils-linux`, `sudo modprobe zfs`, the dnf/pacman equivalents, and "WSL's kernel has no zfs module" where that is the case.

## HTTP API (token auth, all under `/v1`)

Buckets (`{env}` environment id, `{id}` bucket resource id):

| Method and path | What |
|---|---|
| `GET /environments/{env}/buckets` | Buckets of the environment: name, S3 name, endpoint, region, storage instance, usage (objects, bytes, measured at), maxBytes, public, publicList, publicPrefixes, publicBlocked, publicUrls, cors, keys count, deletedAt for buckets in their grace period |
| `GET /environments/{env}/buckets/{id}` | One bucket, same view |
| `GET /environments/{env}/buckets/{id}/objects?prefix=&delimiter=/&after=&limit=` | Objects and folders (common prefixes), next cursor |
| `GET /environments/{env}/buckets/{id}/objects/content?key=` | Download (streams; `Range` honoured) |
| `PUT /environments/{env}/buckets/{id}/objects/content?key=` | Upload the raw body (streams; `Content-Type` kept) |
| `POST /environments/{env}/buckets/{id}/objects/delete` | `{keys: [...]}` or `{prefix}` with `confirm: true` (deletes everything under a folder) |
| `POST /environments/{env}/buckets/{id}/objects/copy` | `{from, to}` (rename = copy + delete with `move: true`) |
| `PUT /environments/{env}/buckets/{id}/access` | `{publicRead?, publicList?, publicPrefixes?, cors?}` → stages them into your draft (validated: origins, methods, one `*`, limits); returns the draft |
| `POST /environments/{env}/buckets/{id}/presign` | `{key, method: GET\|PUT, expiresSeconds}` → `{url, expiresAt}` |
| `GET /environments/{env}/buckets/{id}/keys` | Keys (never secrets) |
| `POST /environments/{env}/buckets/{id}/keys` | `{name, permission, expiresAt?}` → the key with its secret, shown once |
| `DELETE /environments/{env}/buckets/{id}/keys/{keyId}` | Revoke |
| `POST /environments/{env}/buckets/{id}/keys/rotate` | New key, staged into the bucket's variables; the old one keeps working until revoked |
| `POST /environments/{env}/buckets/{id}/restore` | Re-stage a bucket deleted within the grace period |
| `POST /environments/{env}/buckets/{id}/empty` | Delete every object, `confirm` = the bucket's name or S3 name → `{deleted, truncated}` (repeat while `truncated`; `s3.api.bulk_max` per call) |
| `DELETE /environments/{env}/buckets/{id}/data?confirm=<s3Name>` | Erase a deleted bucket's data now instead of at the end of its grace period (Manage) |

`GET …/objects/content` takes `?download=1` (attachment) and is served with a sandboxing CSP and `nosniff`; `presign` takes `download: true` for the same. Revoking the key in the bucket's variables needs `?confirm=true` (409 `key_in_use` otherwise). Live metrics for a bucket resource ride the normal metrics topic: `netRxBps`/`netTxBps` are gateway traffic, `diskUsedBytes`/`diskLimitBytes` stored bytes and max; the same are stored as telemetry series `net_rx_bps`, `net_tx_bps`, `bucket_stored_bytes`.

Snapshots (`{id}` volume resource id):

| Method and path | What |
|---|---|
| `GET /environments/{env}/volumes/{id}/snapshots` | Snapshots, newest first: id, name, reason, created, sizes, who took it |
| `POST /environments/{env}/volumes/{id}/snapshots` | `{name?, reason?}` → the snapshot. Backups call this with `reason: backup` |
| `DELETE /environments/{env}/volumes/{id}/snapshots/{snapId}?confirm=true` | Delete |
| `POST /environments/{env}/volumes/{id}/snapshots/{snapId}/restore` | `{mode?: new (default)\|replace, name?}` → `{volumeId}`; the new volume (sized as the snapshotted one) is staged into your draft |
| `POST /environments/{env}/volumes/{id}/snapshots/{snapId}/clone` | `{name?}` → a new unattached volume resource; staged |
| `GET /environments/{env}/volumes/{id}/snapshots/capability` | Whether the bound driver takes snapshots, and if not why and how to switch |

## Settings added

`s3.gateway.*` (listen, host, region, accept_any_region, max_skew, presign max/default expiry, CORS origins, max age and max rules per bucket, public buckets allowed and max public prefixes, max object/metadata/XML/chunk/header bytes, request timeouts, shutdown grace, endpoint), `s3.buckets.*` (delete_grace, usage_refresh, default_max_bytes, reconcile_interval, key_touch_interval, rate_interval, op_timeout), `s3.api.*` (list_max, bulk_max, usage_timeout), `s3.instance` (default storage instance), `storage.stream.chunk_bytes`, `ui.buckets.*` (page_size, upload_concurrency, preview_max_bytes, filter_debounce, typed_delete_threshold, presign_expiries, row_height, usage_warn, usage_refresh), `ui.snapshots.undo_window`, `volumes.snapshots.*` (timeout, default_name). Component tunables are in each component's instance schema.

## Research used

- S3 API reference (AWS docs: SigV4 header and query auth, `aws-chunked` streaming payloads, trailing checksums, ListObjectsV2, multipart rules, error codes).
- MinIO's gateway and `cmd/signature-v4*.go`, `cmd/streaming-signature-v4.go` (how a compatible server verifies chunk signatures and trailers); Garage's `src/api/s3` (a small, multi-tenant S3 server with per-bucket keys: the model for Kild's key and bucket split); SeaweedFS's `s3api` (filer-backed gateway, how IAM identities map to buckets).
- ceph/s3-tests (the de facto compatibility suite: the operations and edge cases covered by the gateway tests: ranges, conditionals, multipart ordering and sizes, delimiter listing, URL encoding).
- Cloudflare R2 docs (S3 API compatibility table, `auto` region, uniform part sizes, bucket-scoped tokens, jurisdictions).
- btrfs: subvolumes, read-only snapshots, `btrfs subvolume snapshot -r`, qgroups (btrfs wiki and kernel docs). ZFS: snapshots, clones, `zfs promote`, deferred destroy, `refquota` vs `quota` (OpenZFS man pages). Snapper and Docker's btrfs/zfs graph drivers for layout and cleanup patterns.

## Provider divergences seen in conformance

`plugins/storage/s3/testdata/minio-conformance.sh` and `seaweedfs-conformance.sh` run the storage suite for `s/s3` and `s/r2` against local stand-ins. Scenarios are never skipped for a provider; these are the known failures, also noted at each scenario in `test/conformance/storage.go`:

| Divergence | MinIO (source build, 2026-12) | SeaweedFS 4.57 | AWS S3 / R2 |
|---|---|---|---|
| Object and prefix of the same name (`a` and `a/b`) | Both puts succeed, one is hidden from listings (`list`, `hostile-keys`) | Second put refused, 409 `ExistingObjectIsFile` (`list`) | Both kept |
| ListMultipartUploads without an exact key | Empty (`multipart`, `multipart-paging`, `usage` in sharedBucket mode) | Lists by prefix | Lists by prefix |
| PutObject into a deleted bucket | NoSuchBucket | Creates the bucket (`bucket-lifecycle`, bucketPrefix mode) | NoSuchBucket |
| Key normalisation | `.`/`..` segments refused | Rewrites `a//b`, `/lead`, `\` (`hostile-keys`) | Keys kept byte for byte |
| Completing an upload twice | NoSuchUpload | Succeeds again (`multipart`) | NoSuchUpload |

The driver passes keys and requests through unchanged and maps the providers' refusals (`XMinioInvalidResourceName`, `XMinioParentIsObject`, `ExistingObjectIsFile`, …) to InvalidArgument with the provider's message. All other scenarios pass on both stand-ins.

## Later (out of P2)

- Cleaning up the driver volume when staging a restore or clone fails (the volume reconciler should collect volumes no document references).
- Moving a bucket to another storage instance.
- Routing `s3.gateway.host` on the main listener (virtual-host style on the dashboard port); the gateway has its own listener (`s3.gateway.listen`).
- Storage contract additions the gateway would use: conditional PutObject, server-side UploadPartCopy, delimiter on ListMultipartUploads, stored checksums.

Quota checks fail open when the storage component can't report usage, with a warning in the log each time (gateway and API uploads).
