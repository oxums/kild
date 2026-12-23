# A Kild component index

This repository is a list of components for Kild: who publishes them, what each
version asks for, and the checksum of every package. Servers read one signed file
made from it. The packages themselves stay with their publishers.

    settings.json                     name of the index, how long a signed list is valid
    publishers/<publisher>.json       who they are and the key they sign with
    components/<kind>/<name>.json     one component and all its versions
    revoked.json                      versions servers must not install and warn about
    dist/index.json, .minisig         what servers read; made by the owner, never by hand

## Publish a component

1. Make a key, once: `minisign -G -E`. Keep the secret key to yourself. (Without
   `-E`, new versions of minisign make a kind of key Kild cannot check yet.)
2. Say in the package's `manifest.yaml` what it does outside its own folder:

       permissions:
         - name: internet
           values: [api.example.com]
           why: Sends the messages.

   The names are root, files, programs, network, secrets, devices, listen and
   internet. For files, programs and devices list which ones under `values`;
   `write: true` says that it changes files.
3. Pack and sign it: `kild components pack ./my-component --sums`, then
   `minisign -Sm ./my-component/SHA256SUMS`, then `kild components pack ./my-component`.
4. Put the `.kpkg` where it stays, for example a GitHub release.
5. Open a pull request here that adds two files.

`publishers/acme.json`:

    {
      "name": "Acme",
      "url": "https://acme.example",
      "key": "RW…"
    }

`components/e/acme-proxy.json`:

    {
      "id": "e/acme-proxy",
      "kind": "egress",
      "name": "Acme proxy",
      "summary": "Sends outgoing requests through Acme.",
      "publisher": "acme",
      "icon": "globe",
      "source": "https://github.com/acme/kild-proxy",
      "license": "MIT",
      "readme": "Plain text. No pictures, no HTML.",
      "versions": [
        {
          "version": "1.0.0",
          "published": "2026-12-22T10:00:00Z",
          "changes": "First version.",
          "contracts": { "component": "1", "egress": ">=1.0 <2" },
          "permissions": [
            { "name": "internet", "values": ["api.example.com"], "why": "Sends the messages." }
          ],
          "packages": [
            {
              "platforms": ["linux/amd64", "linux/arm64"],
              "sha256": "<sha256sum of the .kpkg>",
              "size": 12345678,
              "urls": ["https://github.com/acme/kild-proxy/releases/download/v1.0.0/e-acme-proxy-1.0.0.kpkg"]
            }
          ]
        }
      ]
    }

A package in WebAssembly (`run.mode: wasm`) has `"platforms": ["wasm"]` and fits every server.
Servers call it "Sandboxed", so the check refuses it for anything else.

`contracts` and `permissions` are the ones of the manifest. `icon` is the name of a
[lucide](https://lucide.dev/icons) icon or `svgl:<name>`; addresses of pictures are refused.

A new version is a new entry in `versions`. A published one never changes.

**A new key.** Run `kild components index key-change acme <old key> <new key>`, sign the
file it writes with the old key, set the new `key` and add

    "keyChanges": [{ "from": "<old key>", "to": "<new key>", "signature": "<content of key-change.txt.minisig>" }]

Versions from before keep their key: the next build writes it into them. Sign new ones with
the new key only; the check refuses the old one from then on.

When the old key is lost, the owner of the index makes sure it is still you and
writes how under `"reviewed"` instead of `"signature"`. Servers show that to their admins.

## For the owner

Read a pull request as if it ran on your own server, because it will. The check
finds what a machine can find. Whether the publisher is who they say, and whether the
permissions fit what the component does, is yours to judge.

To publish what is on the main branch:

    kild components index build .            # writes dist/index.json with the next number
    minisign -Sm dist/index.json            # with the index's own key, offline
    git add dist && git commit -m "Index <number>" && git push

- Make the index's key with `minisign -G -E` too. Keep it off this repository, off CI
  and off GitHub, with a copy somewhere safe. It is another key than the one you sign packages with.
- Publish both files together. Any https address works: GitHub's raw address of
  `dist/index.json`, GitHub Pages, your own server.
- Do it again before `validDays` are over, even when nothing changed. Servers warn once a list
  is too old, because somebody could be holding back a newer one.
- The number never goes down. A server that saw number 12 refuses 11 for ever.

**Withdraw a version** by adding to `revoked.json`, then publish at once:

    [
      {
        "component": "e/acme-proxy",
        "versions": ["1.0.0"],
        "type": "vulnerability",
        "reason": "Anybody could use it as an open proxy.",
        "date": "2026-12-22T10:00:00Z",
        "fixed": "1.0.1",
        "url": "https://github.com/acme/kild-proxy/security/advisories/…"
      }
    ]

`type` is malware, vulnerability or withdrawn. Leave `versions` out for all of them, or name a
`publisher` instead of a `component` for everything of theirs. Never remove an entry.

Servers use this index once their admin adds its address and public key:

    kild config set component.index.urls "official, https://example.com/index.json RW…"

A folder works as well, for servers without internet: copy `index.json`,
`index.json.minisig` and the packages as `packages/<sha256>.kpkg` into it.
