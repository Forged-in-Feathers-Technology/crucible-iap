# Crucible IAP — Operator Guide

## Contents

1. [Requirements](#requirements)
2. [First-time deployment](#first-time-deployment)
   - [Client IP and trusted proxies](#client-ip-and-trusted-proxies)
3. [Configuration reference](#configuration-reference)
4. [Cloud OIDC workload identity federation](#cloud-oidc-workload-identity-federation)
5. [External worker agents](#external-worker-agents)
6. [Infracost cost estimation](#infracost-cost-estimation)
7. [VCS integrations — Bitbucket Cloud and Azure DevOps](#vcs-integrations)
8. [ChatOps approvals](#chatops-approvals)
9. [SIEM audit log streaming](#siem-audit-log-streaming)
10. [Multi-org administration](#multi-org-administration)
11. [Compliance packs](#compliance-packs)
12. [Continuous validation](#continuous-validation)
13. [Upgrading](#upgrading)
14. [Backup and restore](#backup-and-restore)
15. [Monitoring](#monitoring)
16. [Troubleshooting](#troubleshooting)

---

## Requirements

| Component      | Minimum                                          |
| -------------- | ------------------------------------------------ |
| Docker Engine  | 24+ (29.8.2 or later recommended, see below)     |
| Docker Compose | v2.20+                                           |
| RAM            | 2 GB                                             |
| Disk           | 20 GB (state + plan artifacts grow over time)    |
| CPU            | 2 cores                                          |

Crucible runs entirely inside Docker. No other runtime dependencies are needed on the host.

Docker Engine 24+ is the minimum Crucible supports. Run Engine **29.8.2 or later** if you can: it is the first release that fixes the daemon-side advisories published against the Docker/Moby daemon (plugin install privilege checks, the container archive upload endpoint, two `docker cp` races, and forged frames on encrypted Swarm overlay networks). Crucible's own binaries only link the Docker client packages, so these advisories live on the host's Engine, not in Crucible, and only you can patch them.

### Do I need a DNS domain?

Not for trying it out. Yes for most production scenarios. Specifically:

| Scenario | Domain required? | Why |
| --- | --- | --- |
| Quickstart on your laptop | **No** | `https://localhost` with self-signed cert works fine; accept the browser warning |
| Local-auth only, manual run triggers | **No** | Same as quickstart — no external systems need to reach Crucible |
| Internal use behind a VPN with a private hostname | **No** | A `crucible.internal` or LAN IP works; provide your own TLS cert via the external-proxy profile, or run on HTTP if your network is trusted |
| Let's Encrypt automatic TLS via bundled Caddy | **Yes (public DNS)** | Let's Encrypt needs to validate a real DNS-resolvable hostname |
| VCS webhooks from cloud-hosted GitHub / GitLab / Bitbucket | **Yes (publicly reachable)** | The VCS POSTs to Crucible from the internet; the URL must resolve and connect from there |
| OIDC SSO via Okta, Auth0, GitHub, etc. | **Usually yes** | Most IdPs require HTTPS with a trusted cert for the redirect URL |
| Cloud OIDC workload identity federation (AWS / GCP / Azure) | **Yes** | AWS / GCP / Azure fetch the JWKS from `<CRUCIBLE_BASE_URL>/.well-known/jwks.json` — the URL must be publicly reachable |
| ChatOps approvals from Slack / Teams / Discord | **Yes** | Approval links in the notification must be clickable from inside the chat client |

A subdomain like `crucible.example.com` is the typical setup. Set `CRUCIBLE_BASE_URL` to that hostname and `CADDY_ACME_EMAIL` to your email — Caddy will provision a Let's Encrypt cert on first start.

---

## First-time deployment

### 1. Clone and configure

```bash
git clone https://github.com/Forged-in-Feathers-Technology/crucible-iap.git
cd crucible-iap
cp .env.example .env
```

Edit `.env`. At minimum set:

```env
CRUCIBLE_BASE_URL=https://crucible.example.com
CRUCIBLE_SECRET_KEY=<random 32+ char string>
POSTGRES_PASSWORD=<strong password>
MINIO_SECRET_KEY=<strong password>
```

Generate a secret key:

```bash
openssl rand -hex 32
```

### 2. Choose an authentication method

**Option A — Local auth** (no IdP, single operator account):

```env
LOCAL_AUTH_ENABLED=true
LOCAL_AUTH_EMAIL=admin@example.com
LOCAL_AUTH_PASSWORD=<strong password>
```

**Option B — OIDC** (Authentik, Keycloak, Okta, GitHub, etc.):

```env
OIDC_ISSUER_URL=https://authentik.example.com/application/o/crucible/
OIDC_CLIENT_ID=crucible
OIDC_CLIENT_SECRET=<from your IdP>
OIDC_REDIRECT_URL=https://crucible.example.com/auth/callback
```

Both can be enabled simultaneously.

### OIDC account linking

Crucible identifies an OIDC user by email address the first time, then remembers the provider's subject identifier and uses that from then on.

- A sign-in with no email, or with `email_verified: false`, is refused. authentik 2025.10 and later sends `false` by default: either [adjust its `email` scope mapping](https://docs.goauthentik.io/add-secure-apps/providers/oauth2/verify-email-address/) so verified users are reported as such, or set `OIDC_ALLOW_UNVERIFIED_EMAIL=true`. Only do the latter if users cannot change their own email address at the provider.
- A different subject presenting the email of an already linked account is refused. If the subject changed for a legitimate reason (the account was recreated at the provider, or the provider issues per-client subjects and you changed the client ID), clear the link and have the user sign in again:

  ```sql
  UPDATE users SET oidc_issuer = NULL, oidc_subject = NULL WHERE email = 'user@example.com';
  ```

  Changing `OIDC_ISSUER_URL` re-links accounts automatically by email.

### SSO group → role mapping

When OIDC is configured, Crucible reads the `groups` claim from the ID token on every login and automatically provisions org membership based on pre-configured group maps.

**How it works:**

1. Your IdP includes a `groups` claim in the ID token (a JSON array of strings). Configure your IdP application to include it — in Authentik this is done with a property mapping; in Okta via a Group Profile attribute; in Keycloak it is sent automatically when `groups` scope is requested.
2. In **Settings → Organization → SSO Group Mapping** (admin-only), add one or more `group claim → role` entries.
3. On each login Crucible matches the user's token groups against all orgs' maps. For each matching org the user receives the highest mapped role. If a user matches `platform-team → admin` and `everyone → viewer` in the same org, they get `admin`.
4. Mappings are **authoritative on every login** — if a group map is later changed or removed, the next login re-evaluates and can downgrade a previously elevated role.
5. A membership granted or matched by a group map is removed at the next sign-in once no map matches it, because the user left the group, the map was deleted, or the provider stopped sending the `groups` claim.
6. Manual invites and direct role edits continue to work for memberships no map has matched. A membership that a map does match is managed by the map from then on.

Removal takes effect when the user next signs in through the provider; to cut access immediately, also remove the member in Crucible. Memberships whose group was removed **before** upgrading to this version are not recognised as SSO-granted, so review your member lists once after upgrading.

**Authentik example** — send groups in the ID token:

1. In Authentik, navigate to your Crucible OAuth2/OIDC provider → **Property mappings**.
2. Add the built-in **authentik default OAuth Mapping: OpenID 'groups'** mapping (or create a custom one with expression `return user.ak_groups.values_list("name", flat=True)`).
3. The `groups` claim will be included in all ID tokens automatically — no extra scope needed.

**Keycloak example:**

1. In your Crucible client, go to **Client scopes → Add client scope → groups** (built-in).
2. The claim is sent under the `groups` key with full group path strings (e.g. `/platform-team`). Enter the exact path string in the Crucible group map.

**Okta example:**

1. In your OIDC app, go to **Sign On → OpenID Connect ID Token → Groups claim**. Set the claim name to `groups` and a filter (e.g. `Matches regex .*`).
2. Enter the Okta group names exactly as they appear in the claim.

### 3. Start

```bash
docker compose up -d
```

Crucible will:
- Run database migrations automatically on first start
- Provision TLS via Let's Encrypt (set `CADDY_ACME_EMAIL` for production)
- Be available at `https://crucible.example.com`
- Expose Grafana at `https://crucible.example.com/grafana`, for signed-in Crucible users only

Grafana has no login of its own. It opens only with a signed-in Crucible session; see [Grafana access](#grafana-access).

### 4. External reverse proxy

If you use your own Caddy, nginx, or Traefik:

```bash
docker compose --profile external-proxy up -d
```

See [`deploy/proxy-examples/`](../deploy/proxy-examples/) for ready-to-use configs including OPNsense Caddy plugin notes.

### Client IP and trusted proxies

Crucible records the caller's address in the audit log and keys its rate limits on it. Behind a reverse proxy the TCP peer is the proxy, so Crucible reads the client from the `X-Forwarded-For` header, but only when the peer is a proxy you trust.

**`TRUSTED_PROXIES`** is a comma-separated list of CIDRs (for example `10.0.0.0/8,203.0.113.7/32`; write a single address as `a.b.c.d/32`).

- **Unset (default):** peers in loopback, link-local and private ranges (RFC 1918 and `fc00::/7`) are trusted. This is correct for the bundled Caddy and for a proxy on the same private network.
- **Set:** only the listed ranges are trusted, replacing the private-range default. Include every hop that sits between the client and the API, including the proxy that connects to Crucible directly. A peer outside the list is recorded under its own address and its forwarding headers are ignored.
- **Invalid entry:** `crucible-iap serve` refuses to start and names the entry.

How the address is chosen: when the peer is trusted, Crucible walks `X-Forwarded-For` from right to left and takes the first address that is not itself a trusted proxy. A client cannot choose its own address by sending a header of its own, as long as every trusted proxy adds the address it sees.

**Run containers are never trusted.** Code in a run container can reach the API, so whatever `X-Forwarded-For` or `X-Real-IP` it sends is ignored, whatever `TRUSTED_PROXIES` says. Such requests are recorded under the container's own address and rate-limited per container. The worker records the runner network's subnets and gateways in the database when it starts (the network is `RUNNER_NETWORK`, default `crucible-runner`), and the API reloads them every 30 seconds. After you delete and recreate the runner network, restart the worker so it records the new ranges. Until a worker has started, nothing is recorded and no exclusion applies, but no runs exist either.

**An external proxy must overwrite, not append to, a client-supplied `X-Forwarded-For`.** When every hop in the header is trusted, Crucible uses the left-most entry, which is whatever the client sent. The nginx example in [`deploy/proxy-examples/nginx.conf`](../deploy/proxy-examples/nginx.conf) sets `X-Forwarded-For $remote_addr`. If your proxy sits behind another trusted proxy (a CDN or cloud load balancer), see the guide for that platform instead: [AWS ECS](guides/deploy-aws-ecs.md#client-ip-behind-the-alb), [GCP Cloud Run](guides/deploy-gcp-cloudrun.md#client-ip-behind-cloud-run), [Cloudflare](guides/cloudflare.md#putting-crucible-itself-behind-cloudflare).

**`X-Forwarded-Proto` and webhook URLs.** The web framework (echo 4.16) trusts `X-Forwarded-Proto` only from loopback, link-local and private peers, independent of `TRUSTED_PROXIES`. Behind a proxy that connects from a public address, the webhook URLs Crucible shows in the UI are built as `http://`. Register them with `https://` instead.

Check the result after any proxy change: log in from another machine and confirm the **Audit log** row shows that machine's address.

---

## Configuration reference

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `CRUCIBLE_BASE_URL` | yes | — | Public URL (e.g. `https://crucible.example.com`) |
| `CRUCIBLE_SECRET_KEY` | yes | — | JWT signing key — minimum 32 characters |
| `CRUCIBLE_ENV` | no | `production` | `production` or `development` |
| `POSTGRES_PASSWORD` | yes | — | PostgreSQL password |
| `POSTGRES_SSLMODE` | no | `disable` | TLS mode used with the `POSTGRES_*` settings |
| `DATABASE_URL` | no | — | Full connection string; replaces the `POSTGRES_*` settings. See [Database connection](#database-connection) |
| `MINIO_SECRET_KEY` | yes | — | MinIO root password |
| `LOCAL_AUTH_ENABLED` | no | `false` | Enable email/password login |
| `LOCAL_AUTH_EMAIL` | if local | — | Admin email for local auth |
| `LOCAL_AUTH_PASSWORD` | if local | — | Admin password for local auth |
| `OIDC_ISSUER_URL` | if OIDC | — | OIDC provider discovery URL |
| `OIDC_CLIENT_ID` | if OIDC | — | OIDC client ID |
| `OIDC_CLIENT_SECRET` | if OIDC | — | OIDC client secret |
| `OIDC_REDIRECT_URL` | if OIDC | — | Callback URL (`/auth/callback`) |
| `OIDC_ALLOW_UNVERIFIED_EMAIL` | no | `false` | Accept sign-ins the provider marks `email_verified: false` |
| `RUNNER_MAX_CONCURRENT` | no | `5` | Max parallel job containers |
| `RUNNER_JOB_TIMEOUT_MINUTES` | no | `60` | Per-job hard timeout |
| `RUNNER_MEMORY_LIMIT` | no | `2g` | Memory cap per runner container |
| `RUNNER_CPU_LIMIT` | no | `1.0` | CPU cap per runner container |
| `CRUCIBLE_GRAFANA_EXPOSE` | no | `127.0.0.1` | Host address Grafana's port is published on. **`0.0.0.0` makes Grafana anonymously readable on your network** unless a firewall limits the port to the proxy. See [Grafana access](#grafana-access) |
| `CADDY_ACME_EMAIL` | no | — | Blank = self-signed certificates from Caddy's local CA; an address = Let's Encrypt certificates with that email |
| `CRUCIBLE_INSTANCE_ADMIN_EMAIL` | no | — | Email of the user who receives `is_instance_admin` on login. Blank = the local auth account. See [Bootstrapping an instance admin](#bootstrapping-an-instance-admin) |
| `CRUCIBLE_DISABLE_PERSONAL_ORGS` | no | `false` | Set `true` to skip auto-creating a personal org on login (MSP mode) |
| `TRUSTED_PROXIES` | no | — (loopback, link-local and private ranges) | Comma-separated CIDRs of proxies trusted to report the client in `X-Forwarded-For`; replaces the default when set. See [Client IP and trusted proxies](#client-ip-and-trusted-proxies) |

### Database connection

By default the API and worker connect to the bundled Postgres, using the `POSTGRES_*`
settings without TLS. Set `POSTGRES_SSLMODE` to change the TLS mode.

`DATABASE_URL` takes precedence: when it is set it is used as written and every `POSTGRES_*`
connection setting, including `POSTGRES_SSLMODE`, is ignored by the API, the worker and
migrations. Each process logs which of the two it used, never the value.

```bash
DATABASE_URL=postgres://crucible:<password>@db1:5432,db2:5432/crucible?sslmode=verify-full&sslrootcert=/certs/ca.pem&target_session_attrs=read-write&pool_max_conns=10
```

- **Several hosts:** list them comma-separated. `target_session_attrs=read-write` picks the writable one.
- **TLS:** `sslmode=verify-full` checks the certificate and host name. An `sslrootcert` path is read
  inside the container, so mount the file into both `crucible-api` and `crucible-worker`.
- **Pool size:** `pool_*` parameters apply to the application pool and are not used by migrations.
- **Special characters:** percent-encode them in the user name and password.

With Compose the bundled `postgres` service still starts and is still required by
`depends_on`, even when `DATABASE_URL` points elsewhere.

At start the API and worker wait for Postgres, retrying with a growing delay of up to 60 seconds
and logging a warning each time. After five minutes they exit with an error.

### Runtime settings (UI-configurable)

The following are managed via **Settings → Runner** and **Settings → Retention** in the UI and stored in the database — no restart required:

| Setting                 | Default        | Description                                                                                                          |
| ----------------------- | -------------- | -------------------------------------------------------------------------------------------------------------------- |
| Runner default image    | runner default | Docker image used when a stack has no custom image set                                                               |
| Max concurrent runs     | `5`            | Hard cap on parallel runner containers                                                                               |
| Job timeout             | `60 min`       | Per-job hard timeout; containers are killed after this                                                               |
| Memory / CPU limit      | `2g` / `1.0`   | Resource caps per runner container                                                                                   |
| Artifact retention days | `0` (forever)  | Plan files and run logs older than this are deleted daily. Set a value (e.g. `90`) to prevent unbounded MinIO growth |

### Provider caching

Crucible caches OpenTofu/Terraform provider binaries in the artifacts bucket. Before `init`, the runner restores the org's cached providers into the workspace. After a successful `init`, any newly downloaded providers are uploaded back to the cache.

This is transparent to stacks, with no configuration required. The first run for a given provider version in an org downloads from the registry; later runs in that org skip the download when the stack repository commits its `.terraform.lock.hcl` (OpenTofu and Terraform only take a cached provider that a lock file lets them verify; without one they fetch from the registry again, and the cache still fills).

**Layout.** Entries are stored per org under `provider-cache/<orgID>/<hostname>/<namespace>/<type>/<version>/<os>_<arch>/`. The org always comes from the run's job token (the token names the stack, the stack belongs to one org); nothing the run sends, such as a path, query string or header, can select another org. A run can list, read and overwrite only its own org's entries, so one org cannot plant a provider binary that another org's runs then execute.

**Key checks.** The API validates every cache key before touching storage: only plain relative paths made of letters, digits and `. _ + : @ ~ -` are accepted, and `..`, empty segments, backslashes, percent-encoded bytes, control characters and keys over 1024 bytes are refused. The runner applies the same rule to the keys it restores and uploads, so a bad list response cannot write outside the cache directory.

**After upgrading.** Each org's first run downloads its providers from the registry again, because the cache is empty until it is filled under the new per-org prefix. Objects that earlier versions left directly under `provider-cache/<hostname>/` (without an org ID) are no longer read, listed or served, because any org could have written them. They are not deleted for you. To reclaim the space, list and remove them with `mc` once you have confirmed nothing else uses them:

```bash
mc alias set crucible http://<minio-host>:9000 <access-key> <secret-key>
mc ls crucible/<artifacts-bucket>/provider-cache/
mc rm --recursive --force crucible/<artifacts-bucket>/provider-cache/<hostname>/
```

Only remove the old `<hostname>` directories (for example `registry.opentofu.org`). Directories named with an org ID hold the live per-org cache.

**Residual risk.** The boundary is the org, not the stack: any stack in an org can write that org's cache, so a stack with a hostile repository could plant a provider that other stacks in the same org then run. Keep stacks that need different trust levels in different orgs.

Entries are never evicted automatically. Delete objects under an org's prefix if you need to force a fresh download. Before v0.9.11 the cache routes did not work at all (the runner could not store or fetch anything), so no earlier version actually served cached providers.

### Tool versions and checksum verification

Every tool binary the runner uses is checked against a SHA-256 value before it runs.

**Baked versions.** The runner image ships these versions, each pinned by SHA-256 in `runner/Dockerfile` (`amd64` only for now). A wrong pin, or a version bumped without its pin, fails the image build at the `sha256sum -c` step, so no image can contain an unchecked binary.

| Tool | Baked version |
|------|---------------|
| OpenTofu | 1.9.0 |
| Terraform | 1.10.5 |
| Terragrunt | 0.72.1 |
| Pulumi | 3.154.0 |
| Infracost | 0.10.40 |
| Ansible | 12.3.0 |

**Per-stack versions.** A stack can set `tool_version` as `MAJOR.MINOR.PATCH` with an optional pre-release suffix (for example `1.8.8` or `1.10.0-rc1`), without a leading `v`. An empty value means the baked version. Only OpenTofu, Terraform and Terragrunt can switch versions per stack. A version equal to the baked one uses the baked binary with no download. External agents always use the versions baked into their image.

**Run-time verification.** For any other version the runner downloads the binary first, then fetches the vendor's checksum file from the same release, finds the line for the exact filename and compares SHA-256. The run stops with one line when:

| Failure line | Cause |
|--------------|-------|
| `failed to download <tool> v<version>` | the release or the binary does not exist, or the download failed |
| `no checksum file is published for <tool> v<version>` | the release has no checksum file (the binary alone is not trusted) |
| `checksum file for <tool> v<version> could not be fetched (HTTP <code>)` | the checksum file could not be reached: network error (`000`), rate limit, or any status other than 200 |
| `checksum file has no entry for <filename>` | the file exists but has no line for this exact filename (or only conflicting duplicates, reported as `conflicting hashes`) |
| `checksum mismatch for <filename>` | the download does not match the published value |

Every line ends with the remedy: clear this stack's `tool_version` to use the baked version, or choose a version that publishes checksums. Old releases are the usual cause; for example Terragrunt v0.18.0 ships the binary but no checksum file, so a stack set to `0.18.0` fails with `no checksum file is published for terragrunt v0.18.0`.

A failed verification never falls back to the baked binary or to any other version, and there is no setting that turns verification off or changes where tools are downloaded from. This is deliberate.

**What this proves.** The checksum file comes from the same release origin as the binary, so the check proves the download is intact and is the file the vendor published. It does not prove who published it; signature checks are not part of this release.

**Bumping a baked version (maintainers).** Take the new hash from the vendor's published checksum file and compare it with an independent `sha256sum` of the file you downloaded. Update the `*_VERSION` and `*_SHA256_AMD64` build args together in `runner/Dockerfile`, then rebuild the image.

**Ansible install.** Ansible is installed from the hash-locked `runner/requirements-ansible.txt` with `pip3 install --require-hashes --only-binary=:all:`, so a changed or substituted package fails the image build and no source package build script runs. Ansible stacks always use the baked version; switching the Ansible version at run time is not supported. Maintainers regenerate the file with `uv pip compile <file containing only ansible==VERSION> --generate-hashes --python-platform x86_64-unknown-linux-musl --python-version 3.12 --no-header --exclude-newer "$(date -u -d '14 days ago' +%Y-%m-%d)" -o runner/requirements-ansible.txt`. The 14-day cutoff keeps a freshly published, possibly compromised release out of the lock. Then update `ARG ANSIBLE_VERSION` in `runner/Dockerfile` to the same version, and check each package name and version on PyPI before committing.

### Custom run hooks

Each stack supports four optional bash lifecycle hooks, configured in **Stacks** → *stack name* → **Edit** → **Run hooks**:

| Hook | Runs |
| --- | --- |
| Pre-plan | Before `tofu plan` |
| Post-plan | After plan, before the artifact is uploaded |
| Pre-apply | Before `tofu apply` (after user confirmation) |
| Post-apply | After `tofu apply` completes successfully |

Hooks are stored as text in the database and injected into the runner container as environment variables (`CRUCIBLE_HOOK_PRE_PLAN`, `CRUCIBLE_HOOK_POST_PLAN`, `CRUCIBLE_HOOK_PRE_APPLY`, `CRUCIBLE_HOOK_POST_APPLY`). The entrypoint executes them with `bash -c`. A non-zero exit code fails the run and logs the error.

Hooks run with the same environment as the rest of the run (all stack env vars, cloud credentials, OIDC tokens). Use them for things like notifying external systems, validating prerequisites, or running custom linters.

### Org-level Cloud OIDC default

**Settings → General → Cloud OIDC Default** lets you configure a single OIDC federation identity that all stacks inherit. Supported providers: AWS, GCP, Azure.

When a run starts, the worker checks for a per-stack Cloud OIDC configuration first. If none is set, it falls back to the org default. Per-stack configuration always takes precedence.

This is useful when all (or most) of your stacks deploy to the same cloud account — configure the role ARN once in Settings and skip per-stack OIDC setup entirely. Stacks that need a different role can override it with their own configuration.

---

## Cloud OIDC workload identity federation

Crucible acts as its own OIDC identity provider. On every run, it mints a short-lived signed JWT and injects it into the runner container. Each cloud provider can be configured to exchange that token for temporary credentials — no static cloud secrets stored in Crucible.

**OIDC issuer:** `CRUCIBLE_BASE_URL` (must be publicly reachable so cloud providers can fetch the JWKS)

**Discovery endpoint:** `https://crucible.example.com/.well-known/openid-configuration`

**JWKS endpoint:** `https://crucible.example.com/.well-known/jwks.json`

Configure federation on the stack detail page → **Cloud OIDC federation**. For an org-wide default identity shared across stacks, see [Org-level Cloud OIDC default](#org-level-cloud-oidc-default).

### AWS

1. In IAM → **Identity providers** → **Add provider**
   - Provider type: **OpenID Connect**
   - Provider URL: `https://crucible.example.com`
   - Audience: `sts.amazonaws.com`
2. Create an IAM role with a trust policy:

   ```json
   {
     "Effect": "Allow",
     "Principal": { "Federated": "arn:aws:iam::<ACCOUNT>:oidc-provider/crucible.example.com" },
     "Action": "sts:AssumeRoleWithWebIdentity",
     "Condition": {
       "StringLike": {
         "crucible.example.com:sub": "stack:<your-stack-slug>"
       }
     }
   }
   ```

3. On the stack: set **Cloud provider** to `AWS`, paste the **IAM Role ARN**.

The runner receives `AWS_WEB_IDENTITY_TOKEN_FILE` and `AWS_ROLE_ARN` — the AWS SDK picks these up automatically.

### Google Cloud

1. In IAM → **Workload Identity Federation** → **Create pool**, then **Add provider**
   - Provider type: **OpenID Connect**
   - Issuer URL: `https://crucible.example.com`
   - Audience: leave as-is or customise
2. Grant the pool permission to impersonate a service account:

   ```bash
   gcloud iam service-accounts add-iam-policy-binding runner@PROJECT.iam.gserviceaccount.com \
     --role=roles/iam.workloadIdentityUser \
     --member="principalSet://iam.googleapis.com/projects/PROJECT_NUMBER/locations/global/workloadIdentityPools/POOL_ID/attribute.sub/stack:<your-stack-slug>"
   ```

3. On the stack: set **Cloud provider** to `GCP`, paste the **Workload identity audience** and **Service account email**.

The runner receives a GCP External Account credential config at `GOOGLE_APPLICATION_CREDENTIALS` — the GCP SDK picks this up automatically.

### Azure

1. In Entra ID → **App registrations** → your app → **Certificates & secrets** → **Federated credentials** → **Add credential**
   - Scenario: **Other issuer**
   - Issuer: `https://crucible.example.com`
   - Subject identifier: `stack:<your-stack-slug>`
   - Audience: `api://AzureADTokenExchange`
2. Assign the app the necessary Azure RBAC roles on your subscription/resource group.
3. On the stack: set **Cloud provider** to `Azure`, paste **Tenant ID**, **Client (App) ID**, and **Subscription ID**.

The runner receives `AZURE_FEDERATED_TOKEN_FILE`, `AZURE_CLIENT_ID`, `AZURE_TENANT_ID`, and `AZURE_SUBSCRIPTION_ID` — the Azure SDK picks these up automatically.

### HashiCorp Vault

Uses Vault's [JWT/OIDC auth method](https://developer.hashicorp.com/vault/docs/auth/jwt). The runner exchanges the Crucible token for a Vault token; your entrypoint script can then use `VAULT_TOKEN` to pull secrets or credentials.

1. Enable the JWT auth method and configure it to trust the Crucible issuer:

   ```bash
   vault auth enable jwt

   vault write auth/jwt/config \
     oidc_discovery_url="https://crucible.example.com" \
     default_role="crucible-runner"

   vault write auth/jwt/role/crucible-runner \
     role_type="jwt" \
     bound_audiences="https://crucible.example.com" \
     user_claim="sub" \
     bound_claims='{"sub":"stack:<your-stack-slug>"}' \
     policies="crucible-runner-policy" \
     ttl="1h"
   ```

2. On the stack: set **OIDC provider** to `HashiCorp Vault`, enter the **Vault address**, **JWT auth role**, and (if not the default `jwt`) the **JWT auth mount**.

The runner receives:

| Env var | Value |
| --- | --- |
| `VAULT_ADDR` | Vault server URL |
| `CRUCIBLE_OIDC_VAULT_ROLE` | JWT auth role name |
| `CRUCIBLE_OIDC_VAULT_MOUNT` | Auth mount path (default: `jwt`) |
| `CRUCIBLE_OIDC_TOKEN_FILE` | `/tmp/oidc-token` |

**Example entrypoint snippet:**

```bash
VAULT_TOKEN=$(vault write -field=token \
  auth/${CRUCIBLE_OIDC_VAULT_MOUNT}/login \
  role="${CRUCIBLE_OIDC_VAULT_ROLE}" \
  jwt="$(cat ${CRUCIBLE_OIDC_TOKEN_FILE})")
export VAULT_TOKEN
```

### Authentik

Uses Authentik's [JWT source](https://docs.goauthentik.io/docs/sources/oauth/) to trust the Crucible-issued token and exchange it for an Authentik session.

1. In Authentik → **Directory** → **Federation & Social login** → **Create** → **JWT source**
   - Issuer URL: `https://crucible.example.com`
   - JWKS URL: `https://crucible.example.com/.well-known/jwks.json`
   - Note the **slug** — this becomes the client ID.
2. On the stack: set **OIDC provider** to `Authentik`, enter the **Authentik URL** and the **JWT source slug** as the client ID.

The runner receives:

| Env var | Value |
| --- | --- |
| `AUTHENTIK_URL` | Authentik base URL |
| `CRUCIBLE_OIDC_AUTHENTIK_CLIENT_ID` | JWT source slug / client ID |
| `CRUCIBLE_OIDC_TOKEN_FILE` | `/tmp/oidc-token` |

### Generic (Keycloak, Zitadel, Dex, custom IdP)

Any OIDC-compatible identity provider that supports token exchange or direct JWT bearer flows. Configure the token endpoint and optional client ID / scope; your runner entrypoint script performs the exchange.

1. Configure your IdP to trust the Crucible OIDC issuer (`https://crucible.example.com`) and accept the issued JWT as a bearer or exchange token.
2. On the stack: set **OIDC provider** to `Generic`, enter the **token exchange endpoint**, and optionally a **client ID** and **scope**.

The runner receives:

| Env var | Value |
| --- | --- |
| `CRUCIBLE_OIDC_TOKEN_URL` | Token exchange endpoint |
| `CRUCIBLE_OIDC_CLIENT_ID` | Client ID (if set) |
| `CRUCIBLE_OIDC_SCOPE` | Scope (if set) |
| `CRUCIBLE_OIDC_TOKEN_FILE` | `/tmp/oidc-token` |

**Keycloak example** (token exchange):

```bash
ACCESS_TOKEN=$(curl -s -X POST "${CRUCIBLE_OIDC_TOKEN_URL}" \
  -d "grant_type=urn:ietf:params:oauth:grant-type:token-exchange" \
  -d "client_id=${CRUCIBLE_OIDC_CLIENT_ID}" \
  -d "subject_token=$(cat ${CRUCIBLE_OIDC_TOKEN_FILE})" \
  -d "subject_token_type=urn:ietf:params:oauth:token-type:jwt" \
  | jq -r '.access_token')
```

### Default audience for self-hosted providers

For Vault, Authentik, and Generic providers the default JWT audience (`aud` claim) is the **Crucible base URL**. Configure your IdP to accept this audience, or use the **Audience override** field to set a custom value.

### JWT claims reference

| Claim | Value |
| ----- | ----- |
| `iss` | Crucible base URL |
| `sub` | `stack:<slug>` |
| `aud` | Cloud-specific (see above) or custom audience override |
| `stack_id` | Stack UUID |
| `stack_slug` | Stack slug |
| `org_id` | Org UUID |
| `run_id` | Run UUID |
| `run_type` | `tracked` / `proposed` / `destroy` / `apply` |
| `branch` | Repository branch |

---

## Infracost cost estimation

The Infracost integration adds Terraform/OpenTofu cost estimates to every plan. When enabled, the runner runs `infracost breakdown` against the saved plan JSON; the cost delta is displayed on the run detail page and aggregated in the **Dashboard → Analytics** view.

**To enable:** Navigate to **Settings → Integrations** and paste your Infracost API key. Obtain a free key at [infracost.io](https://www.infracost.io/). The key is stored encrypted in the database and injected into runner containers as `INFRACOST_API_KEY`.

A self-hosted pricing endpoint can be configured alongside the key — leave blank to use the default public API.

**Per-stack budget threshold:** Set a monthly cost threshold in the stack **Settings** tab. When a planned cost delta exceeds it, a warning appears on the run and a notification is sent to the configured webhook.

**Known limitation:** Resources that do not map to Infracost's pricing database — such as `null_resource`, `local_file`, and some provider-specific types — show `$0`. The total displayed is a plan-time estimate, not actual cloud spend.

---

## VCS integrations

In addition to GitHub, GitLab, and Gitea, Crucible supports **Bitbucket Cloud** and **Azure DevOps** as first-class VCS providers.

Set the provider on the stack detail page → **Settings** tab → **VCS provider** dropdown. The org-wide default is configured in **Settings → General → Default VCS provider**.

### Bitbucket Cloud

Set **VCS provider** to `Bitbucket`. For private repositories, also set **VCS username** to the Bitbucket workspace username — the runner clones using `https://<vcs_username>:<token>@bitbucket.org/...`.

Webhook setup: Repository → **Settings** → **Webhooks** → **Add webhook**

- URL: copy from the stack detail page
- Active: enabled
- Triggers: **Repository push**, **Pull request created**, **Pull request updated**, **Pull request fulfilled**

Bitbucket signs payloads with `X-Hub-Signature` (HMAC-SHA256) — the same format as GitHub. Enter the stack's webhook secret in the **Secret** field of the Bitbucket webhook. Deliveries without a valid signature are rejected.

### Azure DevOps

Set **VCS provider** to `Azure DevOps`. Repo URL format:

```text
https://dev.azure.com/<org>/<project>/_git/<repo>
```

Webhook setup: Project → **Project Settings** → **Service hooks** → **Web Hooks**

- Trigger on: **Code pushed**, **Pull request created**, **Pull request updated**
- URL: copy from the stack detail page
- Basic auth: set username to `crucible` and password to the webhook secret from the stack settings

Azure DevOps sends an `Authorization: Basic <base64>` header for authentication rather than an HMAC signature header.

---

## Pull request runs

A plan is not read-only: code on a branch can execute commands during it, for example through an `external` data source. A pull request run therefore has the same reach as an apply, to the stack's secrets, repository token and cloud identity.

Each stack has a **Pull request runs** setting under **Edit → Pull requests**:

| Setting | Behaviour |
| --- | --- |
| Wait for approval (default) | The run is held as `awaiting_approval` until someone with write access to the stack approves it, from the run page or with `crucible runs approve <run-id>`. |
| Start automatically | The run starts when the webhook arrives. Choose this only if everyone who can push a branch is trusted with the stack's credentials. |
| Off | Pull request events start nothing. |

- An approval covers one commit. The runner checks out exactly that commit, even if the branch has moved, and a new push replaces the held run with a new one.
- Pull requests from forks are ignored.
- Redelivering a stored pull request event follows the same setting.
- PR preview environments follow the source stack's setting. Approving a preview run needs write access to the source stack too, and webhooks sent to a preview stack itself are ignored. A preview that never ran is removed when the pull request closes; otherwise it is destroyed using the last commit that ran.
- Held runs expire with the same timeout as other runs waiting for approval. No commit status or notification is sent while a run is held.
- A run pinned to a commit needs a runner image with contract 4 or later, including per-stack images. Upgrade external agents too: an older agent does not enforce the pin.

## What a confirmation applies

- The runner records the commit it plans before anything from the repository runs, and the apply checks out that commit, even if the branch has moved since. To apply newer code, start a new run.
- OpenTofu and Terraform apply the saved plan. Terragrunt, Ansible and Pulumi work out their changes again at apply time from the same commit, so changes made to the infrastructure since the preview can still alter what happens.
- The pin covers this repository. Module, role or package references that point at a moving branch or version in another repository are resolved again at apply time; pin those too.
- A destroy is previewed and waits for confirmation for every tool, including scheduled and TTL destroys. Terragrunt previews with `run-all plan -destroy`; Ansible runs `CRUCIBLE_ANSIBLE_DESTROY_PLAYBOOK` in check mode, then runs that playbook once confirmed.
- Plan files, plan summaries and cost estimates are accepted only while a run is planning.
- Terragrunt, Ansible and Pulumi runs need a runner image with contract 5 or later, including per-stack images. Upgrade external agents too.

## ChatOps approvals

Crucible embeds signed approval links in every run notification. Clicking **Confirm**, **Discard**, or **Approve destroy** in a Slack, Teams, or Discord message performs the action immediately — no bot token or app installation required.

### How it works

Links point to `GET /api/v1/runs/:id/chatops/:action?token=<token>`.

The token is `<expiry_unix>.<HMAC-SHA256(runID:action:expiry, CRUCIBLE_SECRET_KEY)>`. Tokens are valid for **24 hours** and are single-use per action. If a run is already confirmed when the link is clicked, the endpoint returns a clear status message rather than an error.

Valid actions: `confirm`, `discard`, `approve_destroy`, `cancel`.

The endpoint is public (no session cookie required) because the HMAC provides equivalent authentication scoped to the specific run and action.

### Setup

1. **Org-wide default:** Settings → General → **Default Slack webhook** — all stacks with no per-stack webhook inherit this.
2. **Per-stack:** Stack detail → **Settings** → **Notification webhook** — overrides the org default for that stack.

Both fields accept any standard incoming webhook URL (Slack, Teams, Discord). Crucible posts a JSON payload; the approval links are included in the notification body automatically. No additional configuration is needed.

---

## SIEM audit log streaming

Crucible can forward all audit events to an external SIEM in near-real-time. Configure destinations in **Settings → Audit → SIEM streaming**.

### Supported destinations

| Type | Description |
| --- | --- |
| `splunk` | HTTP Event Collector — configure URL, HEC token, index, and sourcetype |
| `datadog` | Logs API — configure API key and site (`datadoghq.com`, `datadoghq.eu`, `us3.datadoghq.com`) |
| `elasticsearch` | REST `_bulk` API — supports Basic auth or API key (`base64(id:key)`) |
| `webhook` | Generic JSON POST — optional HMAC-SHA256 request signing |
| `chronicle` | GCP SecOps / Chronicle — requires a GCP service account JSON |
| `wazuh` | REST API or TCP syslog fallback (set `syslog_address` to `host:port` for syslog mode) |
| `graylog` | GELF HTTP endpoint |

### Delivery

Each destination config is stored **encrypted** in the vault. Use the **Test connection** button to send a synthetic ping event before saving.

The streaming worker delivers events fan-out to all active destinations with up to 3 retries and exponential backoff. Delivery outcomes are recorded in the delivery log at **Settings → Audit → Delivery log**. Failed events are not retried after the backoff window — if your SIEM is down for an extended period, those events will not be replayed.

---

## Multi-org administration

Instance admins can create, manage, and archive organizations across the entire Crucible deployment. This is intended for MSP and shared-platform deployments where a single Crucible instance serves multiple teams or customers.

### Bootstrapping an instance admin

Only an instance admin can view or change system settings (runner, retention, notification defaults, cloud OIDC default, scanning, Infracost, AI) or send system test notifications. Being an admin of an organization is not enough.

- **Local auth:** with `CRUCIBLE_INSTANCE_ADMIN_EMAIL` blank, the `LOCAL_AUTH_EMAIL` account becomes instance admin at its next local login.
- **OIDC:** set `CRUCIBLE_INSTANCE_ADMIN_EMAIL` in `.env`, restart the API and log in as that user.

The flag stays on the account once granted. Further instance admins are granted via **Admin → Users**.

### MSP mode

Set `CRUCIBLE_DISABLE_PERSONAL_ORGS=true` to prevent Crucible from auto-creating a personal organization on each user's first login. In this mode, users must be invited to an existing org before they can access any resources. Recommended for deployments where personal workspaces are not desired.

### Instance admin capabilities

- **Admin → Organizations** — list all orgs (active and archived), create orgs, archive and restore orgs
- **Admin → Users** — grant or revoke instance-admin on any user account

When creating an organization, you can specify a name, a URL slug, and optionally the email address of a first admin. That user must already exist in the system (have logged in at least once).

Archived organizations retain all data but are hidden from all members. Restore restores full access.

### JWT claim

Instance admins carry the `iadm: true` claim in their access JWT. The admin panel routes require this claim; all other routes treat it as a regular org member within each org context.

---

## Compliance packs

Compliance packs are curated sets of OPA policies that enforce common regulatory controls. They are distributed as part of the Crucible binary (seeded on install) and optionally kept in sync with the [Forged-in-Feathers-Technology/crucible-policies](https://github.com/Forged-in-Feathers-Technology/crucible-policies) repository.

### Available packs

| Slug | Name | Policies included |
| --- | --- | --- |
| `soc2` | SOC 2 | Approval-required changes (CC6), unencrypted storage detection (CC6.7), logging requirements (CC7.2) |
| `cis-aws` | CIS AWS Foundations | No root access keys, S3 block public access, IAM password policy |
| `hipaa` | HIPAA | PHI encryption at rest, audit logging requirements |
| `pci-dss` | PCI-DSS | No public ingress, TLS enforcement |

### Installing and attaching

1. Navigate to **Policies → Compliance packs**.
2. Click **Install** on the desired pack. Policies are seeded immediately from the embedded bundle and a policy git source is registered for ongoing sync.
3. To attach a pack to a stack: Stack detail → **Policies** → **Attach compliance pack** → select the pack.

All policies in a pack are evaluated on every plan for that stack, alongside any custom policies. A pack policy `deny` blocks the run like any other denial.

### Keeping packs up to date

Installed packs sync periodically from `Forged-in-Feathers-Technology/crucible-policies`. The last sync timestamp and SHA are shown on the Compliance packs page. Trigger a manual sync with the **Sync now** button. If sync fails (e.g. the upstream repo is unreachable), the previously installed policy versions continue to run.

---

## Continuous validation

Continuous validation runs OPA `validation` policies against the **live Terraform state** of a stack on a schedule — no push or plan required. Use it to detect drift from your compliance baseline between runs.

### Validation schedule

A background worker queries all stacks where `validation_interval > 0` and whose `last_validated_at + interval` has elapsed. For each, it reads the current state from the state backend, passes `input.state` to all `validation` policies attached to the stack, stores the result, and fires a notification if the pass/fail status changed.

### Configuring the interval

Stack detail → **Settings** → **Continuous validation** → set interval in minutes. `0` disables validation for that stack. Minimum useful interval is around 15 minutes; most stacks use 60 minutes or more.

### Writing validation policies

Use policy type `validation` (not `post_plan`) — these policies receive state instead of a plan. The `input` document contains:

| Key | Value |
| --- | --- |
| `input.state` | Full Terraform state JSON (same schema as `terraform.tfstate`) |
| `input.stack_id` | Stack UUID |
| `input.stack_slug` | Stack slug |

Example — flag S3 buckets missing a required tag:

```rego
package crucible

plan := result if {
  result := {
    "deny":    deny_msgs,
    "warn":    warn_msgs,
    "trigger": [],
  }
}

deny_msgs contains msg if {
  resource := input.state.resources[_]
  resource.type == "aws_s3_bucket"
  not resource.instances[_].attributes.tags["Environment"]
  msg := sprintf("S3 bucket %q is missing the Environment tag", [resource.name])
}

warn_msgs := []
```

Validation results appear in the stack detail → **Validation** tab. Status changes (`pass → fail` or `fail → pass`) trigger webhook notifications.

---

## Upgrading

Crucible runs database migrations automatically on startup. Configuration lives in the checkout (`deploy/caddy/Caddyfile`, `docker-compose.yml`), so update the checkout to the release tag first. Pulling images alone does not apply the Grafana gate.

```bash
git fetch --tags && git checkout <tag>
docker compose pull
docker compose up -d
```

Pull the new image first — the migration files are embedded in the binary, so the new image must be running before migrations are applied. Zero-downtime rolling upgrades are not yet supported — expect a few seconds of downtime during restart.

**Before upgrading:** read the release notes for breaking changes to `.env` variables.

A blank `CADDY_ACME_EMAIL` used to stop the bundled Caddy from starting. From v0.9.11 it starts with self-signed certificates from Caddy's local CA, and a set email works as before. There is nothing new to set: `docker-compose.yml` derives `CRUCIBLE_CADDY_TLS` from `CADDY_ACME_EMAIL`, so do not set `CRUCIBLE_CADDY_TLS` in `.env`.

### Image path moved to the organisation

From v0.10.0, the Compose files and default image settings use `ghcr.io/forged-in-feathers-technology`. Installs using the legacy `ghcr.io/ponack` path continue to receive every release with the same image digests.

To move an existing install, update the checkout to pick up the Compose files. Update any `RUNNER_DEFAULT_IMAGE` in your `.env` and any per-stack runner image overrides that reference the legacy path. Migration 085 updates the runner image stored in Settings only when it exactly matches the old default.

Use the organisation path to check image signatures and SBOM attestations, including when you pulled an image from the legacy path. See [Verifying images](security.md#verifying-images).

### Runner image refresh

Runs execute in the runner image, so an upgrade only takes effect once the new runner image is on the Docker host. The worker and every agent handle this for you:

- When the worker or an agent starts, it re-pulls the default runner image (`RUNNER_DEFAULT_IMAGE`) in the background. `docker compose pull && docker compose up -d` is enough; the restart triggers the pull. A registry that is down at start never stops the worker, and a run that arrives during the pull waits for it instead of pulling again.
- After that, an image referenced by tag is re-checked at most every 24 hours, on the next run. It is never pulled before every run. A failed pull is retried no sooner than 15 minutes later.
- Per-stack custom runner images are not known at start. They are pulled on their first run after a start and then at most every 24 hours.
- An image referenced by digest (`@sha256:...`) is never re-pulled when a local copy exists, so a pinned image stays exactly what you pinned.
- A failed pull with a local copy is a warning in the worker log and the run log, and the run continues on the local image. Air-gapped installs keep working: load the image with `docker load` (or serve it from a local registry) and set `RUNNER_DEFAULT_IMAGE` to it. A failed pull with no local copy fails the run with the pull error.

The default runner image carries a contract label, `io.crucible.runner-contract`, and the worker needs the value to be at least 2. An older or unlabelled default image fails the run with:

```text
runner image too old (contract none, need 2); pull <image>
```

`contract` shows the label value found, or `none` when the label is missing. Fix it with `docker pull <image>` (or `docker compose pull`) on the host that runs the worker or agent, then run again. Local development builds use `docker build -t <tag> runner/`.

A per-stack custom `runner_image` without the label, or below the minimum, only gets a warning line in the run log and the run proceeds. Images built `FROM` the official runner inherit the label.

Pull the current runner image to get graceful cancellation. On cancel, the current entrypoint forwards an interrupt to the running tool, allowing up to 30 seconds to release its state lock before the container is killed. A runner image from before this release does not forward that interrupt and may be killed after the grace period with a state lock still held. Custom images inherit this behavior only if they are built from the official runner and keep its entrypoint.

### Pulumi state

Crucible holds the state of a Pulumi stack unless you give it a backend of your own. There is nothing to configure beyond the passphrase.

- **Default:** leave `PULUMI_BACKEND_URL` unset (or blank). The run reaches Crucible with its own short-lived job token; no storage credential enters the run.
- **External backend:** set `PULUMI_BACKEND_URL`, plus the credentials it needs, as stack env vars or in a variable set. A stack env var wins over a variable set.
- **Passphrase:** `PULUMI_CONFIG_PASSPHRASE` is required either way, as a secret env var. Keep it stable: state written with one passphrase cannot be read with another, and Crucible cannot recover it.

Terragrunt, Ansible and Pulumi runs need contract 5 or later (see [What a confirmation applies](#what-a-confirmation-applies)). Pull request runs need a runner image with contract 4 or later (see [Pull request runs](#pull-request-runs)). Managed runs need a runner image with contract 3 or later, including pinned `RUNNER_DEFAULT_IMAGE` values, per-stack images and external agents. An older image fails the run instead of falling back to local state.

The stack's **State** tab shows the current checkpoint and anything waiting for a decision.

#### State left in MinIO by v0.9.10 and earlier

Leave it where it is. On the stack's first managed run, a checkpoint under the default stack name (`crucible-<stackID>`) is copied into Crucible automatically; the original is not changed. An **instance admin** has to confirm the adoption on the State tab when it is doubtful: a custom `CRUCIBLE_PULUMI_STACK`, more than one candidate, a stack that has used another backend, or runs newer than the stored file. Old state that cannot be read or validated blocks the run until the file or storage access is repaired.

If a stack has run before and no state can be found, the run stops. Upload an export, or have an administrator choose **Start empty** if you accept that earlier resources are no longer tracked and may be created again.

#### Changing backends

Crucible never copies state between backends. A run that would switch backend stops, and the State tab shows the proposed change for an administrator to approve. Approval covers that destination and that state revision only; if either changes, run again and review again. After approving, start a new preview and check it shows no unexpected changes before you confirm.

**Crucible to external:**

1. On the State tab, download the state (audited; the file holds every output and encrypted secret).
2. In a checkout of the program, with the same passphrase: `pulumi login <backend URL>`, `pulumi stack init <stack name> --secrets-provider passphrase`, then `pulumi stack import --stack <stack name> --file <export>`. Delete the export afterwards.
3. Set `PULUMI_BACKEND_URL` and its credentials on the stack and start a proposed run. Approve the switch, run again, and check the preview.

**External to Crucible:**

1. Export from the external backend with `pulumi stack export`.
2. If Crucible holds no state for the stack, upload the export on the State tab with its project and stack name. The next run needs no further approval.
3. If Crucible still holds a checkpoint from before the stack moved out, it cannot be overwritten by an upload. Approving the switch returns to that exact checkpoint, which does not include anything done on the external backend. Compare them first.
4. Remove `PULUMI_BACKEND_URL` and start a proposed run. If the stack has run before and you uploaded nothing, approving the switch is not enough: the next run stops because the state is missing, and an administrator has to choose **Start empty** on the State tab. Resources created on the external backend are then not tracked, so upload an export unless there are none.

#### Blocked applies

- **Changed state:** an apply is refused if state changed since its preview. Start a new run.
- **Interrupted operations:** check the cloud account, import or delete anything orphaned, acknowledge on the State tab, then run a new preview.
- **External apply not confirmed stopped:** canceling a run stops its container, first with an interrupt and up to 30 seconds to finish, then by force. An external backend's credentials outlive Crucible's token, and an older agent or a lost host may still be unable to confirm that execution stopped. Until Crucible has evidence that the container stopped, the stack cannot switch backend or start another apply. The built-in worker and current agents report this themselves. After the run's deadline, or for an older agent that cannot report it, check the runner host, then use **I have checked it stopped** on the State tab. Upgrade agents to avoid doing this after every external apply.

### Move Pulumi state out of MinIO

> These are the v0.9.11 instructions, when every Pulumi stack needed its own backend. Later releases hold state for you again: see [Pulumi state](#pulumi-state). You only need the steps below to move old state to a backend of your own.

From v0.9.11, no run receives storage credentials and run containers cannot reach MinIO (the bundled `minio` service is no longer on the runner network). A Pulumi stack therefore needs its own state backend: set `PULUMI_BACKEND_URL` (and the credentials that backend needs) as stack env vars. A Pulumi run without it stops before it clones the repository, with this line:

```text
PULUMI_BACKEND_URL is not set: Crucible no longer stores Pulumi state for you. ...
```

Crucible-held Pulumi state returns in a later release. Until then, state is yours to keep, and Crucible offers no endpoint that hands out the old state: moving it is a manual step on your side, described here.

**Who is affected:** Pulumi stacks that ran on the built-in worker without their own `PULUMI_BACKEND_URL`. Stacks that already set it are not affected. Because the MinIO root key was exposed to every Pulumi run before this release, also rotate `MINIO_ACCESS_KEY` / `MINIO_SECRET_KEY` after the move: see [Rotate MinIO credentials](#rotate-minio-credentials).

**Where the old state is:** under `.pulumi/` in the state bucket (`MINIO_BUCKET_STATE`, default `crucible-state`). The Pulumi stack is named `crucible-<stackID>` unless you set `CRUCIBLE_PULUMI_STACK` on the stack, and its file is `.pulumi/stacks/<project>/<stack>.json`, where `<project>` is the `name` in your `Pulumi.yaml`.

Do this before the first run on v0.9.11. Placeholders below are in angle brackets; substitute your own values and never paste real keys into shared notes.

#### Option A: copy the `.pulumi/` tree with mc

The MinIO container ships `mc` (see [MinIO backup](#minio-backup)). Copy the tree out of MinIO to the host:

```bash
docker compose exec minio mc alias set crucible http://localhost:9000 <MINIO_ACCESS_KEY> <MINIO_SECRET_KEY>
docker compose exec minio mc mirror crucible/crucible-state/.pulumi /tmp/pulumi-state/.pulumi
docker compose cp minio:/tmp/pulumi-state/. <dir>
```

`<dir>/.pulumi` now holds the full state of every Pulumi stack. Copy that tree into the target bucket, keeping the `.pulumi/` prefix, with your provider's own tool (for S3: `aws s3 sync <dir>/.pulumi s3://<new-bucket>/.pulumi`). If the target is another S3-compatible server, `mc mirror` does the same from a second alias:

```bash
mc alias set target <TARGET_URL> <TARGET_ACCESS_KEY> <TARGET_SECRET_KEY>
mc mirror <dir>/.pulumi target/<new-bucket>/.pulumi
```

Then set `PULUMI_BACKEND_URL` on the stack to that bucket, for example `s3://<new-bucket>?region=<region>`.

#### Option B: move one stack with the pulumi CLI

Use this when you want a single stack, or the target is not a plain object store. Run it in a checkout of the stack's repository (the directory with `Pulumi.yaml`), with the same passphrase the stack has always used, after Option A's first part has put the tree in `<dir>`:

```bash
export PULUMI_CONFIG_PASSPHRASE='<the stack passphrase>'
pulumi login file://<dir>
pulumi stack export --stack crucible-<stackID> --file stack.json
pulumi login <new backend URL>
pulumi stack init crucible-<stackID> --secrets-provider passphrase
pulumi stack import --stack crucible-<stackID> --file stack.json
pulumi stack ls
```

`stack.json` holds the full stack state; treat it as a secret and delete it afterwards. Then set `PULUMI_BACKEND_URL` (and its credentials) as stack env vars, and run a proposed run: the preview must show no changes you did not expect before you confirm anything.

**Do not use `file://` as the stack's `PULUMI_BACKEND_URL`.** Runs execute in a throwaway workspace, so a local state directory is discarded when the run ends and the next run starts from an empty stack. Use a bucket or another remote backend.

### Rotate MinIO credentials

From v0.4.9 to v0.9.10, Pulumi runs on the built-in worker received the MinIO root credentials (`MINIO_ACCESS_KEY` and `MINIO_SECRET_KEY`) in their environment and could reach MinIO over the runner network. If any Pulumi stack ever ran on the built-in worker, treat the MinIO root key as exposed and rotate it. OpenTofu, Terraform and Ansible runs, and external agents, did not receive it by this path. Do the rotation after [moving Pulumi state out of MinIO](#move-pulumi-state-out-of-minio).

MinIO reads its root credentials from `MINIO_ROOT_USER` / `MINIO_ROOT_PASSWORD` on every start, so rotating means changing them and restarting MinIO. Existing buckets and objects are kept. In this stack `MINIO_ROOT_PASSWORD` is `MINIO_SECRET_KEY` and `MINIO_ROOT_USER` is `MINIO_ACCESS_KEY`, and the API and worker read the same two values, so all three services must change together:

1. Wait for active runs to finish.
2. Stop the services that use the key:

   ```bash
   docker compose stop crucible-worker crucible-api
   ```

3. In `.env`, set a new strong `MINIO_SECRET_KEY` (for example the output of `openssl rand -base64 36`). Optionally set a new `MINIO_ACCESS_KEY` too. Never reuse the old value.
4. Recreate MinIO with the new values and wait until it is healthy:

   ```bash
   docker compose up -d minio
   docker compose ps minio
   ```

5. Start everything else:

   ```bash
   docker compose up -d
   ```

You can do this together with the v0.9.11 upgrade: `docker compose up -d` recreates `minio` anyway (the v0.9.11 compose file moves it to the backend network only), so expect brief storage downtime. Compose overrides that relied on runs reaching MinIO will stop working, which is intended.

Notes:

- Installs on external S3 (`MINIO_ENDPOINT` points elsewhere) rotate the access key at their provider, then update `.env` and restart the API and worker.
- Extra MinIO users created with `mc admin` are separate from the root key and are not affected.
- If you used the root key in other places (backup scripts, `mc` aliases), update them too.

### v0.2.x → v0.3.0

No `.env` changes required. The following runner-layer bugs are fixed in this release — all changes are in the ephemeral job container, not the API.

- **State backend empty-state handling (v0.2.7)** — fresh stacks with no prior state returned HTTP 500 instead of 204. Fixed by buffering the MinIO read before committing the response status. If you saw `giving up after 3 attempt(s)` in runner logs on a first run, upgrade resolves it.
- **Runner /tmp read-only (v0.2.8)** — provider plugins are extracted to `/tmp` at init time; the runner container's root filesystem is read-only. Fixed by mounting a 256 MB tmpfs at `/tmp` (in addition to the existing `/workspace` mount). Symptoms: `open /tmp/terraform-provider-*: read-only file system` in runner logs.
- **Runner tmpfs noexec (v0.2.9)** — the `/workspace` and `/tmp` tmpfs mounts were previously created with Docker's `TmpfsOptions` struct which does not expose mount flags, causing Docker to apply the default `noexec` flag. Provider binaries cannot execute under `noexec`. Fixed by switching to the `HostConfig.Tmpfs` string-option form with an explicit `exec` flag. Symptoms: `fork/exec /tmp/terraform-provider-*: permission denied` in runner logs.
- **Plan download auth (v0.3.0)** — the apply phase downloads the saved plan from the API using the runner's job JWT. The endpoint was previously only exposed under user auth (`/api/v1/runs/`). The runner JWT (audience `runner`) is not accepted there, so the download returned 401 and the apply failed. Fixed by adding `GET /api/v1/internal/runs/:id/plan` under the runner-auth group. Symptoms: `failed to download plan artifact` in runner logs immediately after confirming a run.

### v0.1.5 → v0.2.0

No `.env` changes required. Migrations 017 and 018 run automatically on startup:

- **017** — adds `is_secret` column to `stack_env_vars` (existing env vars default to `secret = true`)
- **018** — adds the missing `river_job_state_in_bitmask` function required by the River job queue. If you upgraded to v0.1.5 and runs were failing with `SQLSTATE 42883`, this migration fixes it.

New in v0.2.0:

- **Destroy runs** — trigger a `tofu destroy` from the stack detail page. The full plan is shown before anything is deleted; a name-confirmation modal and explicit approval gate are required.
- **Env var secret flag** — each stack environment variable can be marked as `Secret` (value masked in the UI, default) or `Plain` (value visible). Toggle the flag when adding or updating a variable.

---

## Backup and restore

### What to back up

| Data | Location | Method |
|------|----------|--------|
| All application state | PostgreSQL `crucible` database | `pg_dump` |
| Terraform state files | MinIO `crucible-state` bucket | MinIO client or S3 sync |
| Plan artifacts + logs | MinIO `crucible-artifacts` bucket | MinIO client or S3 sync |
| Configuration | `.env` file | Copy to secure location |

### PostgreSQL backup

```bash
docker compose exec postgres pg_dump -U crucible crucible | gzip > crucible_$(date +%Y%m%d).sql.gz
```

### PostgreSQL restore

```bash
gunzip -c crucible_20260101.sql.gz | docker compose exec -T postgres psql -U crucible crucible
```

### MinIO backup

Using the MinIO client (`mc`). MinIO no longer publishes `mc` for download (see
[Object storage: MinIO image pinning](#object-storage-minio-image-pinning)), so run it from
inside the container — the image ships the binary:

```bash
docker compose exec minio mc alias set crucible http://localhost:9000 minioadmin <MINIO_SECRET_KEY>
docker compose exec minio mc mirror crucible/crucible-state     /backup/state
docker compose exec minio mc mirror crucible/crucible-artifacts /backup/artifacts
```

Mount a host directory at `/backup` in the `minio` service first, or use `docker compose cp`
to retrieve the files afterwards.

### Move the bundled object store to RustFS

New `.env.example` files select a pinned RustFS image and the separate `rustfs_data` volume.
An existing `.env` without `OBJECT_STORAGE_*` settings continues to use MinIO and `minio_data`.
To migrate an existing installation, plan for downtime while the API and worker are stopped.
Keep a separate backup as described above before starting.

1. Stop the application services and the old object store so no writes can race the copy:

   ```bash
   docker compose stop crucible-api crucible-worker minio
   ```

2. Add these settings to `.env` (the image is pinned by digest):

   ```dotenv
   OBJECT_STORAGE_IMAGE=rustfs/rustfs@sha256:69bd3c4d8d79b74723bfd68c9fbd9085155d4d4b44a5a136d87502f3075cc68c
   OBJECT_STORAGE_DATA_VOLUME=rustfs_data
   OBJECT_STORAGE_HEALTHCHECK=curl -fsS http://127.0.0.1:9000/health/ready
   ```

3. Start RustFS on its new volume and start the old MinIO volume as a read source:

   ```bash
   docker compose up -d --wait minio
   docker compose --profile storage-migration up -d --wait minio-migration-source
   ```

   `minio-migration-source` mounts `minio_data`; RustFS mounts `rustfs_data`. Do not mount
   `minio_data` into both servers at once.

4. Preview the copy, then apply it:

   ```bash
   scripts/storage-migrate.sh
   scripts/storage-migrate.sh --apply
   ```

   The command copies current objects from the configured state and artifact buckets, verifies
   each copied object by byte count and SHA-256, checks the target key inventory, and enables
   versioning on the state bucket. It never deletes or modifies source objects. Crucible's
   snapshot keys are ordinary current objects and are copied. Historical MinIO object versions
   are not copied; keep the original `minio_data` volume and an independent backup.

5. Stop the migration source and start Crucible again:

   ```bash
   docker compose --profile storage-migration stop minio-migration-source
   docker compose up -d crucible-api crucible-worker
   ```

The `minio` service name and `MINIO_*` application settings stay in place for compatibility;
only the server image and data volume change. To roll back before RustFS accepts writes, stop the
application and RustFS, remove the three `OBJECT_STORAGE_*` settings (or set them back to the
MinIO image, `minio_data`, and `mc ready local`), then start MinIO and Crucible. After RustFS has
accepted new writes, those writes are not present in the preserved MinIO volume; reconcile or
copy them back before switching the application to MinIO.

### Object storage: MinIO image pinning

On 2025-10-15 MinIO became a source-only distribution and removed its published container
images from Docker Hub and quay.io ([minio/minio#21647](https://github.com/minio/minio/issues/21647)).
`minio/minio`, `minio/mc`, and `bitnami/minio` can no longer be pulled.

Crucible therefore pins `coollabsio/minio:RELEASE.2025-10-15T17-29-55Z`, a community rebuild of
the final upstream release. It is byte-for-byte that release: same entrypoint, same environment
variables, both `minio` and `mc` binaries, amd64 and arm64.

**This is a stopgap.** The mirror is frozen at October 2025 and will receive no further security
fixes. Crucible's application code is unaffected either way — the API talks plain S3 via
`minio-go`, so any S3-compatible server works. Operators who would rather not run a frozen image
can point `MINIO_ENDPOINT` at their own S3-compatible storage (AWS S3, Garage, RustFS, SeaweedFS,
Ceph RGW) and remove the `minio` service entirely. Tracking a durable default in
[issue #387](https://github.com/Forged-in-Feathers-Technology/crucible-iap/issues/387).

### Full restore procedure

1. Stop the stack: `docker compose down`
2. Restore PostgreSQL data into the `postgres_data` volume
3. Restore MinIO data into the `minio_data` volume (or replay `mc mirror` in reverse)
4. Restore `.env`
5. Start: `docker compose up -d`

### Restore missing state

A run, the Resources tab or continuous validation reports `state missing: ...` when a stack has
recorded state versions but its current state file is gone from the state store. Crucible
refuses to treat that as an empty state, because a run would then plan to create everything
again over live infrastructure. The message gives the number of recorded versions, the last
serial and when it was written. Runs stop before `init`; the Resources tab and continuous
validation show the same message (validation status `state_missing`).

Nothing is lost while the state history in PostgreSQL (`state_versions`) is intact: every state
write also stores a snapshot at `<stackID>/versions/<versionID>.json` in Crucible's MinIO state
bucket (default `crucible-state`), including for stacks that use an external backend. Put the
newest snapshot back and the next run continues as normal. All values below in angle brackets are
placeholders.

**Find the newest snapshot.** The stack page's state history lists the versions. From the
command line:

```bash
docker compose exec postgres psql -U crucible crucible -c \
  "SELECT serial, storage_key, created_at FROM state_versions
   WHERE stack_id = '<stackID>' ORDER BY created_at DESC, serial DESC LIMIT 1"
```

**Option 1: restore from your MinIO backup.** Restore the `crucible-state` bucket from the backup
described in [MinIO backup](#minio-backup), then run again.

**Option 2: copy the newest snapshot back.** Set the `mc` alias as in
[MinIO backup](#minio-backup), then copy the snapshot over the live key:

```bash
docker compose exec minio mc alias set crucible http://localhost:9000 minioadmin <MINIO_SECRET_KEY>
docker compose exec minio mc cp \
  crucible/crucible-state/<stackID>/versions/<versionID>.json \
  crucible/crucible-state/<stackID>/terraform.tfstate
```

**Option 3: use an earlier MinIO object version.** The state bucket has versioning enabled, so a
deleted or overwritten `terraform.tfstate` may still be recoverable:

```bash
docker compose exec minio mc ls --versions crucible/crucible-state/<stackID>/terraform.tfstate
docker compose exec minio mc cp --version-id <versionID> \
  crucible/crucible-state/<stackID>/terraform.tfstate \
  crucible/crucible-state/<stackID>/terraform.tfstate
```

A delete marker at the top of the list means the object was deleted; copy the newest real
version (not the marker) back as shown.

**External state backends (S3, GCS, Azure).** The live state sits in your own bucket at
`<key_prefix><stackID>/terraform.tfstate`, but the snapshots still live in Crucible's MinIO.
Fetch the snapshot with the `mc cp` command above (to a local file), then upload it to
`<key_prefix><stackID>/terraform.tfstate` with the provider's own tool (`aws s3 cp`,
`gcloud storage cp`, `az storage blob upload`).

**Switching backends.** Changing or removing a stack's external backend does not move state. If
the stack has history, saving the change shows a warning: copy the current state to the new
location first (the same snapshot copy as above, to the new backend's key), or the next run stops
with `state missing`. The change itself never resets or purges anything.

**Deliberately starting fresh.** If the state is gone for good and you want an empty state, send
a `DELETE` to the state endpoint with a stack token (HTTP Basic, token ID as the user name):

```bash
curl -X DELETE -u '<tokenID>:<tokenSecret>' https://<crucible-host>/api/v1/state/<stackID>
```

This is recorded in the audit log as `state.purged`. The version history stays, and the next
state write arms the guard again.

**Older runner images.** Runner images from before this release do not print the one-line
message; they fail in OpenTofu with `Unexpected HTTP response code 409`. The meaning is the same:
restore the state as above. Pull the current runner image to get the readable message.

---

## Monitoring

Crucible ships Prometheus and Grafana. Open Grafana at `/grafana` while signed in to Crucible; see [Grafana access](#grafana-access).

### Grafana access

Grafana serves dashboards (stack names, run counts, metrics), so it must not be readable without signing in.

- **The gate.** Every request under `/grafana/` is checked against your Crucible session. The check uses a cookie named `crucible_grafana`, scoped to `/grafana`, set when you sign in, renewed when your session refreshes and cleared when you sign out. Any signed-in user can open Grafana. Without the cookie, assets and API calls get `401`, and opening Grafana in a new tab sends you through sign-in and back.
- **Grafana's own login is off.** The compose file turns off Grafana's login form, basic auth and initial admin creation, and sets no admin user or password. A new install has no Grafana admin at all, and an existing install's old password stops working after the upgrade.
- **External proxies must apply the gate.** The bundled Caddy does it for you. If you run your own Caddy, nginx or Traefik, copy the gate from [`deploy/proxy-examples`](../deploy/proxy-examples/README.md#grafana-access-gate-required), or Grafana is anonymously readable by anyone who can reach it.
- **Keep `CRUCIBLE_GRAFANA_EXPOSE` at `127.0.0.1`** unless your proxy runs on another host. Setting it to `0.0.0.0` publishes Grafana with no gate, so anyone on your network can read it anonymously unless a firewall limits that port to the proxy host.
- **Grafana is pinned** to version 13.4 (and Prometheus to v3.17.0), so a new major version cannot change these settings.

**Admin work (existing installs).** Grafana's admin tasks use its command line inside the container. To set an admin password on a volume that already has the old admin:

```bash
docker compose exec grafana grafana cli admin reset-admin-password '<a new strong password>'
```

Make a password with `openssl rand -base64 24`. The old password cannot be used while the login is off, and the reset replaces it anyway. Crucible never resets it for you on upgrade. On a fresh volume there is no admin, and the command prints "Admin user cannot be found".

**Turning Grafana's login back on.** Only do this with your own strong password. Put this in `docker-compose.override.yml` next to `docker-compose.yml`:

```yaml
services:
  grafana:
    environment:
      GF_AUTH_DISABLE_LOGIN_FORM: "false"
      GF_AUTH_BASIC_ENABLED: "true"
```

Then run the reset command above (for a volume that already has the admin) and `docker compose up -d grafana`. On a fresh volume there is no admin to reset. Before the first start, also add `GF_SECURITY_DISABLE_INITIAL_ADMIN_CREATION: "false"` and `GF_SECURITY_ADMIN_PASSWORD: "<your strong password>"` to the same override file. Grafana rejects weak passwords.

### Key metrics

| Metric | Description |
|--------|-------------|
| `crucible_http_requests_total` | Request count by method, path, status |
| `crucible_http_request_duration_seconds` | Latency histogram |
| `crucible_runs_total` | Run completions by status and type |
| `crucible_queue_depth` | Pending River jobs |

### Health check

```bash
curl https://crucible.example.com/health
# {"status":"ok","db":"ok","uptime":"2h30m","version":"1.0.0"}
```

A `status` of `"degraded"` means the database is unreachable.

---

## External worker agents

By default every run executes inside an ephemeral Docker container on the same host as the Crucible server. **Worker pools** let you offload run execution to one or more external hosts — useful when:

- Runs need network access to private infrastructure not reachable from the Crucible host.
- You want to isolate blast radius (e.g. production runs on a dedicated host).
- You need more Docker capacity than the Crucible host can provide.

### Agent claim loop

1. You create a **worker pool** in the UI (Settings → Worker Pools) and receive a one-time bearer token.
2. You run one or more `crucible-agent` processes on any host that has Docker access.
3. Each agent polls `POST /api/v1/agent/claim` every 5 seconds. When a queued run is available the server marks it `preparing` and returns a job spec.
4. The agent executes the run in a Docker container (same runner images as the built-in worker), streams logs back in real time, and reports the outcome.
5. While the run executes, the agent asks the API every few seconds whether it was canceled. Cancellation stops the container with the same 30-second grace period as the built-in worker. This requires an agent and an API of this release; with an older one on either side, the container runs to its end.
6. The server drives all post-execution logic — policy evaluation, auto-apply, downstream triggers, drift remediation — exactly as it does for built-in runs.

There is **no server-side limit** on how many agent processes connect to a pool. Multiple agents race for work via `FOR UPDATE SKIP LOCKED`; only one wins each claim. Each agent enforces its own per-process concurrency cap via `CRUCIBLE_CAPACITY`.

### Creating a pool

1. Navigate to **Worker Pools** in the sidebar.
2. Click **New pool**, enter a name, optional description, and indicative capacity.
3. Copy the token shown — **it is displayed only once**. Store it in a secrets manager or pass it directly to the agent via the environment.

To rotate a compromised token: click **Rotate token** on the pool row. The old token is invalidated immediately; update all running agents before dismissing the new token.

### Running the agent

The agent is published as the image `ghcr.io/forged-in-feathers-technology/crucible-agent`. It is **amd64 only**. It is a distroless image that runs as a non-root user, and it needs access to the Docker socket on its host. The compose files grant that access by adding the group that owns the socket (`group_add`), which you set as `DOCKER_GID`:

```bash
stat -c '%g' /var/run/docker.sock
```

Without `DOCKER_GID` the compose files use `999`. Hosts differ, so always set it.

The agent has its own config file (`.env.agent`) that is entirely separate from the main Crucible stack's `.env`. Copy `.env.agent.example` to `.env.agent` on the target host and fill in the three required values.

Find your org ID in **Settings → General** or from the URL of any stack page.

Check the published agent version with:

```bash
docker run --rm ghcr.io/forged-in-feathers-technology/crucible-agent:latest --version
```

See [Verifying images](security.md#verifying-images) for signature verification.

#### Option A — Separate host (recommended for isolation)

Copy `docker-compose.agent.yml` and `.env.agent.example` from the Crucible repo to the target host — no other files needed.

```bash
cp .env.agent.example .env.agent
# Set CRUCIBLE_API_URL, CRUCIBLE_ORG_ID, CRUCIBLE_POOL_TOKEN in .env.agent.
# Set DOCKER_GID in .env.agent to the group printed by this command.
stat -c '%g' /var/run/docker.sock

docker compose --env-file .env.agent -f docker-compose.agent.yml up -d
```

`--env-file` supplies `DOCKER_GID` when Compose evaluates `group_add`. Both the agent and its runner containers must be able to reach `CRUCIBLE_API_URL`. Use an HTTPS URL in production. Set `RUNNER_API_URL` if runner containers need a different callback URL.

#### Option B — Same host as Crucible

The main `docker-compose.yml` includes a `worker-agent` profile that adds the agent as a service on the existing `backend` and `runner` networks. `CRUCIBLE_API_URL` is overridden automatically to the internal `http://crucible-api:8080` service name.

1. Copy the agent config and set `CRUCIBLE_ORG_ID` and `CRUCIBLE_POOL_TOKEN` in it (`CRUCIBLE_API_URL` is set automatically):

   ```bash
   cp .env.agent.example .env.agent
   ```

2. In the main stack's `.env`, set `DOCKER_GID` to the number this prints:

   ```bash
   stat -c '%g' /var/run/docker.sock
   ```

3. Create the runner network if you have not already (the main install creates it too):

   ```bash
   docker network create crucible-runner
   ```

4. Start the agent and check its log. It shows `crucible-agent starting` with its version:

   ```bash
   docker compose --profile worker-agent up -d crucible-agent
   docker compose logs crucible-agent
   ```

#### Agent environment variables

| Variable | Default | Description |
| -------- | ------- | ----------- |
| `CRUCIBLE_API_URL` | required | Base URL of your Crucible instance (no trailing slash) |
| `CRUCIBLE_ORG_ID` | required | UUID of your organisation |
| `CRUCIBLE_POOL_TOKEN` | required | Bearer token issued when the pool was created |
| `CRUCIBLE_CAPACITY` | `3` | Maximum number of runs this agent process executes concurrently |
| `CRUCIBLE_POLL_INTERVAL` | `5s` | How often to poll for new work (Go duration string, e.g. `10s`) |
| `RUNNER_JOB_TIMEOUT_MINUTES` | `60` | Hard timeout per run |
| `DOCKER_GID` | `999` | Docker socket group ID, used by Compose to grant the agent access |
| `RUNNER_DEFAULT_IMAGE` | `ghcr.io/forged-in-feathers-technology/crucible-iap-runner:latest` | Image used when the stack has no runner image override |
| `RUNNER_API_URL` | `CRUCIBLE_API_URL` | Callback URL used by runner containers |
| `RUNNER_NETWORK` | *(Docker default)* | Docker network name to attach runner containers to |
| `RUNNER_MEMORY_LIMIT` | *(unlimited)* | Docker memory limit for runner containers (e.g. `2g`) |
| `RUNNER_CPU_LIMIT` | *(unlimited)* | Docker CPU quota for runner containers (e.g. `1.5`) |

#### Scaling out

Run multiple agent processes against the same pool — on the same host or across several hosts. Each agent claims work independently; there is no coordination required between agents. To increase throughput, either raise `CRUCIBLE_CAPACITY` per agent or add more agent containers.

#### Graceful shutdown

The agent handles `SIGTERM` and `SIGINT`. On signal it stops claiming new work and waits for all in-flight runs to finish before exiting. Kubernetes `preStop` hooks and `docker stop` both trigger this path.

### Assigning a stack to a pool

In the stack's **Settings** tab, scroll to **Runner** and select the pool from the **Worker pool** dropdown. Save. All subsequent runs for that stack are routed to the pool instead of the built-in runner. Set the dropdown back to **Built-in runner (default)** to revert.

Stacks assigned to a deleted pool fall back to the built-in runner automatically (the FK is set to `NULL` on delete).

### Security considerations

- Pool tokens are stored bcrypt-hashed in the database. A stolen database dump does not expose usable tokens.
- Each claimed run receives a short-lived JWT (valid for the job timeout + 5 minutes) for internal callbacks. This token also lets the agent read the status of that one run. The pool token is never forwarded to runner containers.
- Agents receive decrypted environment variables and VCS tokens at claim time over TLS. Ensure `CRUCIBLE_API_URL` uses HTTPS in production.
- The agent host must be able to reach `CRUCIBLE_API_URL`. The Crucible server does not initiate outbound connections to agents.

### Auto-scaling agents via Prometheus

Crucible cannot spawn agent processes on your infrastructure — agents run wherever you deploy them. What Crucible can do is expose **per-pool demand signals** as Prometheus metrics so your platform (Kubernetes HPA, Docker Compose orchestration, CloudWatch alarms, etc.) can scale agents up and down automatically.

Three gauges are published every 30 seconds at `/metrics`, labelled by `pool_id` and `pool_name`:

| Metric | Meaning |
| --- | --- |
| `crucible_worker_pool_queue_depth` | Runs in `queued` status assigned to this pool, waiting for an agent to claim |
| `crucible_worker_pool_running_runs` | Runs actively executing on this pool (`preparing`, `planning`, or `applying`) |
| `crucible_worker_pool_seen` | `1` if any agent in the pool checked in within the last 60s, else `0` |

Disabled pools are excluded from the scrape; deleted pools have their labels cleared on the next poll.

#### Kubernetes — HorizontalPodAutoscaler

With `prometheus-adapter` exposing `crucible_worker_pool_queue_depth` as a custom external metric, scale a Deployment of agent pods:

```yaml
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: crucible-agent
spec:
  scaleTargetRef:
    apiVersion: apps/v1
    kind: Deployment
    name: crucible-agent
  minReplicas: 1
  maxReplicas: 10
  metrics:
    - type: External
      external:
        metric:
          name: crucible_worker_pool_queue_depth
          selector:
            matchLabels:
              pool_name: production-pool
        target:
          type: AverageValue
          averageValue: "2"   # add one agent for every 2 queued runs
```

#### Docker Compose — manual or scripted scale

Compose doesn't autoscale natively. Either scale on demand:

```bash
docker compose -f docker-compose.agent.yml up -d --scale crucible-agent=N
```

…or wire a small script to a Prometheus alert (Alertmanager webhook → `docker compose up --scale`) that watches `crucible_worker_pool_queue_depth > threshold`.

#### Designing your scaling rule

Crucible publishes signals; the operator chooses policy. A reasonable starting point:

- **Scale up** when `queue_depth > 0` AND `running_runs >= configured pool capacity`. Avoids over-provisioning during normal throughput.
- **Scale down** to `min_replicas` when `queue_depth == 0` AND `running_runs == 0` for several consecutive intervals.
- **Alert** (don't auto-scale below zero) when `crucible_worker_pool_seen == 0` for more than a few minutes — that means no agent is heart-beating and queued work will stall.

---

## Troubleshooting

| Worker agent symptom | What to check |
| --- | --- |
| Agent exits at startup because it cannot reach the Docker socket | Set `DOCKER_GID` to the socket's numeric group. For a standalone agent, start Compose with `--env-file .env.agent`. |
| A run fails when reading or writing state | Check that runner containers can reach `CRUCIBLE_API_URL`, or `RUNNER_API_URL` if you set it. |

### API keeps restarting

Check logs:

```bash
docker compose logs crucible-api --tail 50
```

Common causes:

- `CRUCIBLE_SECRET_KEY` shorter than 32 characters → extend it
- `MINIO_ENDPOINT` not reachable → ensure MinIO is healthy: `docker compose ps`
- `pull access denied for minio/minio` on `docker compose pull` → you are on a compose file predating
  the image pin; upstream removed the image. See [Object storage: MinIO image pinning](#object-storage-minio-image-pinning)
- `POSTGRES_PASSWORD` mismatch → check `.env` matches the volume's initialised password

### Migrations fail on startup

```bash
docker compose run --rm crucible-api migrate
```

If a migration has partially applied, you may need to roll back manually:

```bash
docker compose run --rm crucible-api migrate --down
```

### Runner containers not starting

Verify the Docker socket is mounted on the worker (not the API):

```bash
docker compose exec crucible-worker ls /var/run/docker.sock
```

Ensure the `crucible-runner` network exists:

```bash
docker network ls | grep crucible-runner
```

### Grafana shows no data

Verify Prometheus is scraping:

- Open `https://crucible.example.com/grafana`. A JSON `unauthorized` in a panel means the Grafana gate cookie expired; reload the Monitoring page or sign in again
- Go to **Explore** → select **Prometheus** datasource → query `up`
- If no data, check: `docker compose logs prometheus`

### Runner: "giving up after N attempt(s)" on state backend

The runner cannot reach the state backend before handing off to OpenTofu/Terraform. The pre-flight connectivity check in the runner reports the real HTTP status before the go-retryablehttp opaque error.

Common causes:

- **401/403** — `CRUCIBLE_SECRET_KEY` in the API does not match the key used when the runner JWT was minted. Redeploy API and runner from the same image/config.
- **000 / connection refused** — The `CRUCIBLE_API_URL` env var (injected by the dispatcher) is not reachable from inside the runner container. The runner container runs on the `crucible-runner` Docker network; the API must be reachable by its Docker service name (e.g. `http://crucible-api:8080`), not `localhost`. Verify: `docker compose exec crucible-api curl http://crucible-api:8080/health`.
- **500 on first run** — fixed in v0.2.7. A fresh stack with no prior state returned 500 instead of 204. Upgrade resolves it.

### Runner: "read-only file system" during provider install

Fixed in v0.2.8. OpenTofu/Terraform extracts provider binaries to `/tmp`. The runner container uses a read-only root filesystem; without an explicit `/tmp` tmpfs mount, writes fail. If you are running a pre-v0.2.8 image, upgrade.

Verify the mount is present in a running runner container:

```bash
docker inspect <runner-container-id> | grep -A5 Tmpfs
```

You should see `/tmp` and `/workspace` both listed.

### Runner: "permission denied" executing provider binary

Fixed in v0.2.9. Docker's `TmpfsOptions` struct does not expose mount flags, so the created tmpfs received the kernel default `noexec`. Provider binaries cannot be executed under `noexec`. Upgrade to v0.2.9+ resolves it; no config change needed.

Symptom: `fork/exec /tmp/terraform-provider-*: permission denied` appearing immediately after the provider is downloaded successfully.

### Runner: "failed to download plan artifact" on apply

Fixed in v0.3.0. The runner fetches the saved plan in the apply phase using its job JWT (audience `runner`). Before v0.3.0, the plan download endpoint was only exposed under user auth, which rejects the runner JWT. The run would succeed planning but fail immediately on confirm.

Ensure you are running v0.3.0+. The endpoint `GET /api/v1/internal/runs/:id/plan` was added in this release specifically for the runner apply phase.

### Run detail page buttons don't update after a run ends

Fixed in v0.3.0. The SSE log stream channel was never closed when the worker goroutine finished, so the browser kept a hung connection and never saw the terminal `[DONE]` event. Buttons (Cancel → Delete, plan → confirm/discard) stayed in their mid-run state until page reload.

Upgrade to v0.3.0+; no config change needed.
