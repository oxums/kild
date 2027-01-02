# Teams: members, invites, grants, quotas, SSO and the audit log (P2, OXU-640)

How Kild shares one instance between people. Code: `core/teams`, `core/quota`, `core/sso`, `core/audit`; API in `core/api/ops_team*.go`, `ops_sso.go`, `ops_audit.go`; UI in `web/src/team/` and `web/src/audit/`. Decision: D56.

## Members and roles

Roles stay as in [11-platform-core.md](11-platform-core.md): one instance role (owner, admin, user), workspace roles (admin, member, deployer, viewer), project roles (owner, editor, deployer, viewer). The rules that keep an instance safe:

- A workspace always keeps an admin. Demoting, removing or deleting its only admin is refused (`409 last_admin`) and says who to promote first.
- Anyone may leave a workspace or project (`DELETE …/members/{me}`); leaving a workspace also drops the person's project roles in it.
- Instance admins manage users; only the owner makes or changes admins; nobody changes the owner or themselves. Disabling a user signs them out everywhere. Ownership transfer is not offered yet (`422 owner_transfer_unsupported`).
- Members lists cost two queries (memberships, then users by id), never one per row.

## Invites

An invite is a link carrying a `kild_inv_…` secret (about 190 random bits, stored as its SHA-256), with an optional email, roles, a note and an expiry (`teams.invite.ttl`, at most `teams.invite.max_ttl`). The link is `…/invite#token=…`: a fragment never reaches server logs or `Referer` headers.

- Who may invite: workspace admins to their workspace, project managers to their project, instance admins to anything, including account-only and admin invites. `teams.invite.new_accounts = instance_admins` lets workspace admins invite only people who already have an account.
- `teams.invite.max_pending` caps unused invites per workspace. Revoke: the creator, a workspace admin or an instance admin.
- Accepting signed in adds the roles to that account and never downgrades a higher role it already has. An email-bound invite only works for that address, and the error masks it (`j•••@example.com`). Accepting signed out creates a password account, which is refused in SSO-only mode, and refused when the email already has an account (sign in first).
- Wrong links are rate-limited per address (`teams.invite.inspect_max_failures` in `teams.invite.inspect_window`).
- Emails go through `core/notify` once it delivers; until then the dialog shows the link to copy.

## Passwords

People change theirs with the one they have. A link sets a new one: an admin makes it (for admins only the owner, for the owner nobody), or the sign-in page mails it. The owner's way back is the server itself, `sudo kild password reset`. The decision is D435, the threats and edge cases are in [36-p4b-build.md](36-p4b-build.md), the guide is `guides/passwords.mdx`.

- The link carries a `kild_pwd_…` secret behind the `#`, stored as its SHA-256. It works once, for `auth.password.link_ttl`, and ends with any new password.
- `setPassword` in `core/auth/reset.go` is the only place that changes a password. The links end there, and the sessions, here and at instances that use this one (D388). Tokens, SSH keys, terminal links and linked accounts stay.
- The answer of `/v1/password-links/request` is the same for every address. A job looks the account up and mails, to its own address and with `server.public_url` in the link (or `sso.redirect_base_url`, where that is set). Only people with the role user get a link by mail: every admin can change where mail goes.
- An account whose address nobody checked (D388) gets no link until an admin marks it as checked.
- In SSO-only mode nobody gets a password that would open nothing. The session and the list of people say whom that concerns (`passwordOff`).
- Audited as `auth.password_changed`, `auth.password_change_failed`, `auth.password_link_created`, `auth.password_link_revoked` and `auth.password_reset`. The person hears of it (`auth.password`).

## Component grants

A component instance with no grants is usable by everyone. With grants, only the listed workspaces, projects and users may bind it (Railway's and Vercel's team-scoped integrations work the same way). Deployments are checked at creation through the deploy engine's `Admit` hook in one query: `teams.AdmitBindings`. A refusal fails the deployment visibly with `component_not_granted` and the fix ("Settings → Components → <instance> → Access"). `sources.github.share` (members | admins | grants, per instance or workspace) applies the same grants to the GitHub App's repositories (`Teams().MayUseSource`).

## Quotas

Quotas are settings, so they get scoped overrides, the settings UI and the API for free. `quota.workspace.<dim>` applies at instance and workspace scope; `quota.project.<dim>` applies at instance, workspace and project scope; 0 means unlimited, and both levels apply. Dimensions: cpu, memory, gpus (D381; those of dev boxes count too), replicas, services, volumes, volume_bytes, bucket_bytes, database_bytes. A service without limits counts `quota.unset.cpu` and `quota.unset.memory`, so leaving limits off doesn't bypass a quota (Kubernetes ResourceQuota with LimitRange defaults works the same way). Deploys are admitted when the workspace and project totals after the change fit, and lowering usage is always allowed. A refusal says which limit, the current use, what the change adds and which setting to raise (`403 quota_exceeded`). `GET /v1/workspaces/{id}/quota` reports usage in three queries.

Other areas call `Server.Quota().Allow(ctx, quota.Scope{WorkspaceID, ProjectID}, quota.BucketBytes, quota.Use{Workspace, Project}, delta)`.

## Single sign-on

Providers are any OpenID Connect issuer (discovery is checked before saving) and GitHub. GitHub sign-in uses the instance's single GitHub App (D16, [07-build-and-source.md](07-build-and-source.md)), the `g/github` instance named by the provider, not a separate OAuth app. The flow follows RFC 9700 and OIDC Core:

- Authorization code with PKCE S256, state bound to an HttpOnly `SameSite=Lax` cookie (one use, `sso.flow.ttl`), and an OIDC nonce. A forged callback does not consume the real flow.
- One callback per provider (`/v1/sso/{id}/callback`) plus a check of the RFC 9207 `iss` parameter, both against mix-up attacks. GitHub uses the fixed `/v1/sso/github/callback` registered in the App.
- ID tokens are verified for issuer, audience, expiry and signature. Post-login redirects are same-origin paths only.
- Accounts are found by `(provider, subject)`. An existing account is linked by email only when the provider says the address is verified (`sso.link_by_email`); otherwise the person signs in with their password once and links the provider from their account. The owner always does it that way: every admin can add a provider, and it says what they like. For the same reason the owner's link ends when a provider's kind, issuer or GitHub App changes. Linking starts from the dashboard only (`Sec-Fetch-Site`), not from a link on another page. `allowedDomains` requires a verified address in those domains. `autoCreate` decides whether unknown people get accounts.
- Group mappings give instance (admin or user) or workspace roles from a groups claim (OIDC) or orgs and `org/team` (GitHub). `syncRemove` takes mapped roles away again, but never from the owner, and never a workspace's only admin.
- GitHub user-to-server tokens are sealed and refreshed (`SSO().GitHubUserToken`), so the repository picker can act as the person.
- Creating or adopting a GitHub App also creates its GitHub provider with sign-in off: anyone can "Connect GitHub" (the link flow works with sign-in off), and admins turn GitHub sign-in on in Team → Single sign-on. Deleting the App removes the provider and its links; with SSO-only on, deleting the App that holds the last enabled provider is refused.

**SSO-only mode** refuses password sign-in. It can only be turned on from a session that signed in through an enabled provider, which proves the provider works (Vercel's rule), plus a typed confirmation. The owner links the provider under Linked accounts first. The owner always keeps a password sign-in as break-glass, and each use is audited (`auth.break_glass`); admins keep one only with `sso.break_glass.admins`. The last enabled provider can't be disabled or deleted while the mode is on. If the provider is down, `kild sso unlock` on the server host turns the mode off (access to the data directory is the root of trust), as GitHub's IdP-unavailable recovery does.

## Audit log

Append-only rows: actor (user, token or system, with IP and user agent), action, target, workspace and project, plus JSON before/after/meta. Writers call `audit.Record(ctx, tx, audit.Entry{…})` inside their own transaction, so a rolled-back change leaves no entry. Values whose keys look secret are redacted, and oversized values are summarised (`audit.value.max_bytes`).

Tamper evidence: a SQLite trigger refuses `UPDATE`, and each row stores the SHA-256 of its content and of the previous row's hash. `GET /v1/audit/verify` finds an edited or deleted row. Retention (`audit.retention.age`) prunes the oldest rows and the chain continues from what remains. The UI filters by actor, action (prefix such as `member.`), target, workspace, project and time. Export is CSV (cells starting `= + - @` are quoted against formula injection, per OWASP) or JSONL, up to `audit.export.max_rows`. Instance admins see everything, workspace admins see their workspace. Live: topic `audit`.

## Sources

- RFC 9700, OAuth 2.0 Security Best Current Practice: https://www.rfc-editor.org/rfc/rfc9700
- RFC 9207, OAuth 2.0 Authorization Server Issuer Identification: https://www.rfc-editor.org/rfc/rfc9207
- RFC 7636, PKCE; OpenID Connect Core 1.0 (nonce, ID token validation)
- Vercel, SAML SSO and enforcement: https://vercel.com/docs/saml
- GitHub, accessing your organization if your IdP is unavailable: https://docs.github.com/en/enterprise-cloud@latest/organizations/managing-saml-single-sign-on-for-your-organization/accessing-your-organization-if-your-identity-provider-is-unavailable
- WorkOS, "Audit logs are a product feature": https://workos.com/blog/audit-logs-are-a-product-feature
- Mattermost, tamper-proof audit logs: https://mattermost.com/blog/compliance-by-design-18-tips-to-implement-tamper-proof-audit-logs/
- OWASP Logging Cheat Sheet and CSV Injection
- Kubernetes ResourceQuota and LimitRange
