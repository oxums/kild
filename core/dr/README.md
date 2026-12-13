# core/dr: instance export, import and disaster recovery

`kild export` writes the whole instance into one encrypted file; `kild import`
restores it onto a fresh host (docs/08-data-and-storage.md, "Backups" › "The
Kild instance"). The server makes the same exports on demand or on a schedule
(`/v1/instance/exports`, Settings › Backups).

## Archive format (`kild-export-<instance>-<time>.kildx`, format 1)

```
KILDX/1\n                      magic line
{…header JSON…}\n              cleartext header, one line
<payload>                      chunked AEAD stream of a tar archive
```

**Header** (cleartext, so `kild import` can say what the file is, whether this
binary can restore it and which key opens it, before any key is given):
`format`, `kildVersion`, `created`, `instanceId`, `instanceName`, `engine`,
`schemaVersion`, `includes` (`db`, `config`, `components`, `volumes`), `sizes`
(uncompressed bytes per part, tables, rows), `redacted` (instance.yaml keys left
out), `cipher` (`AES-256-GCM-STREAM-64K`), `nonce` (16 random bytes) and
`recipients`.

**Recipients** each wrap the same random 256-bit data key with AES-256-GCM
(random nonce, body = nonce ‖ ciphertext ‖ tag):

- `master` (always): wrap key = HKDF-SHA-256(master key, info `kildx/v1 wrap
  master`), associated data `master <keyId>`; `keyId` is `secrets.MasterKeyID`,
  the id printed on the recovery key file.
- `scrypt` (with `--passphrase-file`): wrap key = scrypt(passphrase,
  `kildx/v1/scrypt` ‖ salt, N = 2^logN, r = 8, p = 1). Readers refuse logN
  outside 10…22. Unlike age, it sits next to the master recipient.

**Payload**: payload key = HKDF-SHA-256(data key, salt = SHA-256(the exact
header line), info `kildx/v1 payload`), so editing any header byte makes the
first chunk fail. The tar is cut into 64 KiB plaintext chunks, each sealed with
AES-256-GCM; nonce = 11-byte big-endian chunk counter ‖ last-chunk flag (1 on the
final chunk). The final chunk may be short and is empty only for an empty
payload. A reader that reaches the end of the file without a valid final chunk
reports the file as truncated (age's STREAM construction).

**Tar contents** (regular files only, mode 0600):

| Path | What |
|---|---|
| `db/manifest.json`, `db/<table>.ndjson` | `dbfile.Export`: one consistent read snapshot, tables parents first; sealed secrets stay ciphertext with their data key ids |
| `config/instance.yaml` | if present; secret settings removed (declared `IsSecret`, secret-looking names, URLs with a password) unless `--include-config-secrets` |
| `components/<id>/caddy/**` | the router's ACME certificates and account (re-issuing on a new host hits rate limits); all component state with `--include-component-state` |
| `volumes/**` | with `--include-volumes`, from core/backup (seam: `VolumeSource`) |
| `SHA256SUMS` | last entry: `<sha256>  <path>` per file, checked after extraction |

Never included: the master key (and keys/previous), the registry, build caches,
telemetry data, helper binaries, the node agent's state (each node has its own).

## Import steps

Read-only first: header, key (wrong key → names the key id and where the
recovery file was offered), schema version (newer → exact upgrade command),
target (empty, or `--force` moves it to `<dir>.before-import-<time>`; refused
while a server has the database open), free disk (`backup.instance.import_space_factor`
× uncompressed size). Then, each idempotent and recorded in
`<dataDir>/import.journal.json`:

`extract` (decrypt everything into `import.staging/` and verify, before anything
is written) → `key` (`keys/master.key`, 0600; never overwrites a different key) →
`config` (instance.yaml with `store.engine`/`store.url` of the target) → `db`
(`dbfile.Import` into a freshly migrated store of any engine, one transaction; the
exported instance id tells whether a stopped run already loaded it) → `secrets`
(`Keyring.Verify`) → `components` → `finish`.

`--resume` continues, `--rollback` removes what the journal says was written and
puts a moved-aside directory back, a rerun after success is a no-op, `--check`
verifies an export without writing (restore drills).

## Sources

- age file format, C2SP/age.md: header with recipient stanzas, HKDF-derived
  payload key, STREAM with 64 KiB chunks, counter nonce and last-chunk flag.
- GitLab backup/restore docs: the secrets file is kept out of the backup because
  "storing encrypted information in the same location as its key defeats the
  purpose of using encryption"; restore requires the same version.
- restic repository keys (restic.readthedocs.io, "Keys, Encryption and MAC"): a
  master key wrapped by several scrypt-derived keys, one per password.
- Vault/Consul snapshots with unseal/recovery keys; Gitea `dump`; Discourse and
  Mastodon restore guides (one file, one command, explicit post-restore steps).
- The 3-2-1 backup rule and DR runbook practice (RPO/RTO, regular restore drills).
