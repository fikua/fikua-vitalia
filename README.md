# Clínica Vitalia

A **fictitious clinic** used to test, end to end, how a real healthcare organisation integrates with DoctorID. The clinic has its own physicians and wants them to sign in to its systems with their DoctorID:

1. **Enrolment.** HR registers each physician and enrols them through the enrolment API, server to server. When the physician has a DoctorID, HR reviews the registry data and confirms it.
2. **Sign-in.** Physicians enter the professional area with **"Acceder con DoctorID"**. In the deployed instances the clinic is an OpenID Connect client of its Keycloak realm, which redirects to the DoctorID identity provider. The clinic can also be a client of the DoctorID provider directly (Authorization Code Flow, PKCE S256, `private_key_jwt`), as in `make demo`. Access is granted when the registration number in the ID Token belongs to a physician whose enrolment is `COMPLETED` and whose DoctorID is not revoked.

**Synthetic data only.** Two live instances, each against one EUDIStack environment (see [Deployment](#deployment)): DEV at `https://vitalia-dev.fikua.com` and STG at `https://vitalia-stg.fikua.com`. Test accounts; credentials are not in this repo.

## Areas

| Path | Who | What |
| --- | --- | --- |
| `/` | Anyone | The clinic's public website. |
| `/profesional` | Physicians | Sign in with DoctorID; their space (agenda, verified identity). |
| `/gestion` | HR (sign in through the realm; username and password only as a test account) | Register physicians, enrolment, data review, delete a physician, technical log. |
| `/webhooks/enrollments` | Enrolment API | Signed notifications (server to server). |
| `/.well-known/jwks.json` | Identity provider | Public key of the clinic's client assertions. |

## Enrolment (server to server)

| Step | Management UI | API call |
| --- | --- | --- |
| Register a physician | *Alta*: name, DNI/NIE/passport, 9-digit registration number | `POST /api/v1/enrollments` (`201` new, `200` existing open one) |
| Wait for the physician | Shows the issuance portal address to send | — |
| Receive notices | Activity per physician | `POST /webhooks/enrollments` (signed, see below) |
| Review the DoctorID data | Our record next to the DoctorID data; confirm or reject | `POST …/{id}/confirmation` |
| Cancel / refresh | Buttons; the GET is the source of truth | `POST …/{id}/cancellation`, `GET …/{id}` |
| Delete a physician | *Eliminar médico*, with a confirmation page. Per enrolment: read it, then cancel an open one or withdraw a completed one. Then the physician is deleted in the clinic and in the directory | `GET …/{id}`, then `POST …/{id}/cancellation` (`INITIATED`, `PENDING_AUTH_SOURCES`, `PENDING_CONFIRMATION`) or `POST …/{id}/withdrawal` (`COMPLETED`, contract 1.5.0) |

### Delete a physician

HR can delete a physician so the same test physician can be registered and enrolled again.

- Enrolments in a final state (`CANCELLED`, `EXPIRED`, `REJECTED_BY_REGISTRY`, `WITHDRAWN`, `DOCTORID_REVOKED`) need nothing. An enrolment the adapter answers `404` for is already gone and is skipped.
- Any other adapter error (5xx, timeout, an unexpected `409`) stops the delete. Nothing is deleted and the page shows the reason.
- If the adapter has no withdrawal yet (the route answers `404` without the `enrollment_not_found` type, or `405` or `501`), a page says so. Its button *Eliminar solo en la clínica* deletes in the clinic only. The adapter keeps the `COMPLETED` enrolment and returns it again when the physician is registered again.
- The local delete is one transaction: the physician, their enrolments, the webhook events and adapter calls of those enrolments, and their sign-in events. The ids of the deleted enrolments stay in `deleted_enrollments`, so a late webhook for one is ignored and does not create the physician again. Registering the same pair again later makes a new physician row.
- Then the directory user (username = registration number) is deleted. If that fails, the physician stays deleted and HR gets a warning that names the directory. The user is kept when another physician has the same registration number.
- The audit event `practitioner.deleted` has the internal id and the outcome (`withdrawn`, `cancelled`, `none`, `local_only`).

### Data retention

The clinic deletes the personal data it no longer needs. The clean-up runs at startup and every 24 hours.

| Data | Kept for |
| --- | --- |
| `webhook_events`, `adapter_calls`, denied sign-ins | 30 days |
| Granted sign-ins | 90 days |
| A physician, their enrolments and their directory user | 90 days without activity |
| `deleted_enrollments` (ids only) | No limit: a late webhook must not create the physician again |

- Activity is the registration (also when HR registers or enrols the physician again), a granted sign-in or a change in an enrolment. A refresh that changes nothing does not count.
- Registering or enrolling a physician again sets their registration date (*Alta*) to that moment. The clean-up counts from there.
- Registrations, sign-ins and enrolment changes wait while the clean-up deletes a physician, so none is lost. The lock is in memory: run one process per database.
- The clean-up never calls the adapter. The enrolment stays there, and the adapter returns it if HR registers the physician again.
- If the directory fails, that physician is kept and the next run tries again. The log has the internal id only.
- The directory user is kept while another physician has the same registration number.
- `vitalia retention-count` logs how many rows per table the clean-up would delete now. It deletes nothing.

### Webhook receiver

- `X-EUDIStack-Signature: t=<unix>,v1=<hex>`, `v1 = HMAC-SHA256(secret, "<t>.<raw body>")`. The signature is checked on the raw bytes before parsing, with a constant-time comparison. Several `v1` values are accepted, so the secret can be rotated.
- The timestamp must be within `VITALIA_SIGNATURE_TOLERANCE` (default 5 minutes) of the server clock, in either direction.
- A bad or missing signature gets `401`. The request is kept (truncated) for diagnosis and never processed.
- Deduplication is by `event_id`. The receiver stores the event and answers right away, and a background processor applies it afterwards.
- An event older than the stored state (by `updated_at`) is not applied. An event for an enrolment not known yet waits until that enrolment appears.

## Sign-in with DoctorID (OIDC)

In the deployed instances, sign-in goes through the instance's Keycloak realm (`vitalia-dev`, `vitalia-stg`):

- HR signs in to `/gestion` through the realm (client `vitalia`). The token must list the group `Vitalia RRHH`.
- Physicians sign in to `/profesional` through the realm, which redirects straight to the DoctorID identity provider: the EUDIStack Verifier of that environment.
- Keycloak takes the claims from the ID token only and maps `personal_administrative_number` to the username. Its first-login flow only links accounts that already exist. HR registers the physician first. An unregistered DoctorID gets a clear message in the realm's theme.
- The clinic's access rule is unchanged. The OIDC relying party details below apply to the clinic as a client of the realm (client secret) or of the DoctorID provider directly (`private_key_jwt`).

- Redirect to the identity provider with `state`, `nonce` and a PKCE S256 challenge. The `state` is bound to the browser with a cookie.
- On the callback, the clinic checks `state`, rejects an `iss` (RFC 9207) that is not its issuer, and redeems the code with a `private_key_jwt` assertion (ES256, audience the token endpoint). It then verifies the ID Token (signature, `iss`, `aud`, expiry, `nonce`).
- The access rule reads `personal_administrative_number`, which holds the registration number in DoctorID v1:
  - no physician with that number: `not_registered`;
  - the enrolment is not `COMPLETED`: `not_verified`;
  - the DoctorID was revoked or is being renewed: `doctorid_invalidated`.
- The first sign-in binds the DoctorID identity (`iss`, `sub`) to the physician's record, and later sign-ins must present the same one. HR can unbind it.
- Every attempt is logged with its outcome and the ID Token claims.

## Layout

```
cmd/vitalia          the clinic
cmd/sendhook         sends a signed test webhook to a running instance
cmd/cgcomkey         generates the CGCOM platform key; prints the public JWK
cmd/fakeadapter      local simulator of the enrolment API (REST and SCIM 2.0) and the identity provider, plus /_sim; not deployed
deploy/authentik     Authentik for local development: compose file and blueprint; not deployed
internal/cgcom       CGCOM integration: enrolment API client and types, platform key (ES256 JWK),
                     API token by private_key_jwt, webhook signature
internal/webhook     the clinic's webhook receiver (stores signed events)
internal/enrollment  enrol / refresh / decide / cancel / delete, webhook processor
internal/doctorlogin OIDC relying party and the access rule
internal/idpstub     simulated OpenID Provider (tests and demos)
internal/store       PostgreSQL (pgx), embedded migrations; cmd/sqlite2pg is the one-off copy from the old SQLite
internal/web         website, professional area, management area
```

## Run locally

```sh
make demo          # clinic on :8080 (HR: rrhh / pruebas), simulators on :8090 and :8091
make test vet
```

In `/_sim` (http://localhost:8091/_sim) you act as the physician, the registry and the clock:

- **obtain** issues the DoctorID, with the registry name you type.
- Then sign in at http://localhost:8080/profesional. The simulated IdP lets you pick which DoctorID to present, including an outsider to test the refusal.

Scenarios depend on the registration number: one ending in `0` already has a DoctorID, and one starting with `999` gets `503 issuer_unavailable`.

## Local development with Authentik

**Not deployed.** The Authentik instance was retired (its database is kept until 2026-12-09, fikua-platform-iac#159). The deployed instances use Keycloak. The Authentik directory implementation is still in the code and `deploy/authentik` and `fakeadapter` stay for local development (`make demo`, `make demo-authentik`).

Locally the clinic can keep its staff and physicians in [Authentik](https://goauthentik.io) (2026.8), as a real organisation keeps them in Entra ID or Okta. Everything on the Authentik side is configuration, in [`deploy/authentik/blueprints/vitalia.yaml`](deploy/authentik/blueprints/vitalia.yaml):

| What | How |
| --- | --- |
| Directory | Group `Vitalia RRHH` (account `rrhh`) and group `Vitalia Médicos` (five synthetic physicians). A physician's username is their registration number. Their attributes hold `collegiate_number` and `administrative_number`. |
| Enrolment by SCIM 2.0 | A SCIM provider sends the `Vitalia Médicos` group to the enrolment service. A property mapping adds the extension `urn:eudistack:params:scim:schemas:extension:doctorid:1.0:User` (`collegiateNumber`, `administrativeNumber`). An organisation that keeps those values elsewhere changes the mapping, not code. |
| DoctorID federation | The DoctorID identity provider (CGCOM Verifier) is an OIDC source with a **DoctorID** button on the login page. The sign-in is linked to the account whose username is the presented `personal_administrative_number`. There is no enrolment flow, so a DoctorID from outside the clinic is refused by Authentik. |
| Vitalia | OIDC client with a client secret. HR signs in to `/gestion` with their account, and the token must list `Vitalia RRHH`. Physicians sign in to `/profesional` through Authentik and DoctorID. A `doctorid` scope puts the registration number in `personal_administrative_number`, so the clinic's access rule is unchanged. |

The SCIM front of the enrolment service was a **proposal**, simulated only in `fakeadapter` (`/scim/v2`). There is no SCIM in the deployed instances (Keycloak 26.8 does not push SCIM):

- creating a user enrols the physician;
- `active=false` or `DELETE` cancels the open enrolment;
- reactivating, or changing the identifiers, opens a new enrolment;
- each enrolment opened or cancelled this way is notified with the usual signed webhook.

The clinic did not open those enrolments, so it adopts them by registration number. If an event's enrolment is still unknown after 15 seconds, the clinic attaches it to the physician with that number, or creates the physician if there is none.

```sh
make authentik-env     # once: deploy/authentik/.env with random secrets (admin and HR passwords in it)
make demo-authentik    # terminal 1: simulators + Vitalia wired to Authentik
make authentik-up      # terminal 2: Authentik on http://localhost:9000
```

Start `demo-authentik` first: Authentik reads the DoctorID JWKS from the simulator when it applies the blueprint. The physicians are provisioned on the first SCIM sync, and the simulator's `/_sim` lists them. Locally, Authentik reaches the simulators through `host.docker.internal`, while the browser uses `localhost`.

## Configuration

Environment variables, read once at startup; the process refuses to start if one is missing or invalid. See [`.env.example`](.env.example). No secret goes in this repo or in the logs.

### Environment label

`VITALIA_ENV_LABEL` (optional, for example `DEV` or `STG`; 1 to 16 letters, digits or hyphens) names the environment. The header chip reads `Entorno <LABEL> · datos sintéticos` and each page title ends with ` · <LABEL>`. `DEV` and `STG` have their own chip colour. Empty keeps the plain chip.

### Directory kinds

When `VITALIA_DIRECTORY_URL` is set, each physician HR registers is created or updated in the clinic's directory: username = registration number, attributes `collegiate_number`, `administrative_number`, `specialty` and `provisioned_by=vitalia`, member of the group `VITALIA_DIRECTORY_GROUP` (default `Vitalia Médicos`). `VITALIA_DIRECTORY_KIND` picks the implementation:

| Kind | Variables | Notes |
| --- | --- | --- |
| `authentik` (default; local development only) | `VITALIA_DIRECTORY_URL`, `VITALIA_DIRECTORY_TOKEN` | API token of a service account that can view, add and delete users and add them to groups. |
| `keycloak` (both deployed instances) | `VITALIA_DIRECTORY_URL`, `VITALIA_DIRECTORY_REALM`, `VITALIA_DIRECTORY_CLIENT_ID` (default `vitalia-directory`), `VITALIA_DIRECTORY_CLIENT_SECRET` | Admin REST API with `client_credentials`. In production the URL is the internal `http://keycloak:8080`, as the public host does not serve `/admin`. |

The Keycloak client is confidential and has a service account with the `realm-management` roles `view-users`, `manage-users` (also needed to delete users) and `query-groups`. The group must exist. The full name goes in `firstName`, so the realm's user profile must make `lastName` optional. Attributes other than the ones above are kept on update.

### Moving to another directory

The clinic's database is the source of truth of the physicians HR registered. To move to another directory (for example, from Authentik to a Keycloak realm, as done for DEV), point the `VITALIA_DIRECTORY_*` variables at the new one and run, with the same environment as the server:

```sh
vitalia directory-sync --dry-run                         # only log what it would do
vitalia directory-sync --reset-doctorid-bindings         # sync, then clear the DoctorID bindings
```

- Each physician is created or updated as when HR registers them. The command continues after a failure and exits with a non-zero code if any physician failed.
- `--reset-doctorid-bindings` clears the stored DoctorID identity (`iss`, `sub`) of every physician. Do it when the issuer changes: otherwise the first sign-in is refused as a different identity. The next sign-in binds again.
- The log has one line per physician (internal id, registration number and outcome) and a summary. It has no names or administrative numbers.
- It is idempotent: a second run changes nothing. Run it as a one-off job, for example `docker compose run --rm vitalia directory-sync`, and stop the old directory only after it succeeds.

Telemetry and audit follow the Fikua observability convention (fikua-docs `conv-observability.md`): with `OTEL_EXPORTER_OTLP_ENDPOINT` set, both binaries (`vitalia`, `fakeadapter` as `vitalia-sim`) send traces, metrics and logs to the platform Collector; without it, logs only go to stdout. Set `OTEL_RESOURCE_ATTRIBUTES=service.namespace=vitalia,deployment.environment=prd`. The audit catalogue (registrations, enrolment decisions, deletions, sign-ins, refusals; internal identifiers only) is in [`internal/audit`](internal/audit/audit.go), and every operation is counted in `vitalia.business.operations`.

## Deployment

The image is `fikua/vitalia`, built by [`release.yml`](.github/workflows/release.yml) on every push to `main`. It runs on the Fikua VPS behind Traefik and Cloudflare. There are two instances, both on the platform Keycloak (fikua-docs ADR 0013, amended). Each one works against one EUDIStack environment:

| | DEV | STG |
| --- | --- | --- |
| Clinic | `https://vitalia-dev.fikua.com` | `https://vitalia-stg.fikua.com` |
| Realm | `vitalia-dev` (`https://auth.fikua.com/realms/vitalia-dev`) | `vitalia-stg` |
| EUDIStack | adapter `https://cgcom.dev.eudistack.net/cgcom-adapter`, Verifier `https://cgcom.dev.eudistack.net/verifier` | adapter and Verifier on `cgcom.stg.eudistack.net` |
| Config in `fikua-platform-iac` | `projects/fikua-vitalia` | `projects/fikua-vitalia-stg` |

- `https://vitalia.fikua.com` answers `301` to `vitalia-dev`.
- The realms are defined in `tofu/keycloak/vitalia.tf` of `fikua-platform-iac` (module `modules/vitalia-realm`).
- Both instances use `VITALIA_DIRECTORY_KIND=keycloak`: physicians are created, updated and deleted in the realm.
- The header chip shows the environment (`VITALIA_ENV_LABEL`).
- The simulator `fakeadapter` is no longer deployed.

To check a deployment (TLS, routing, secret):

```sh
export VITALIA_WEBHOOK_SECRET=...   # same value as on the host
make sendhook     URL=https://vitalia-dev.fikua.com/webhooks/enrollments   # expects 200
make sendhook-bad URL=https://vitalia-dev.fikua.com/webhooks/enrollments   # expects 401
```

Use `vitalia-stg` for STG, with that instance's secret.

## License

MIT
