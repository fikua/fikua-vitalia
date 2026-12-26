# Changelog

Format based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Versions are git tags (`v0.2.0` is the last one).

## [Unreleased]

Proposed version: v0.4.0.

### Documentation

- README: two live instances on the platform Keycloak (DEV `vitalia-dev.fikua.com`, STG `vitalia-stg.fikua.com`) with their realms, EUDIStack environments and `fikua-platform-iac` config; sign-in through the realm; Authentik section renamed "Local development with Authentik" and marked as not deployed; SCIM noted as simulated only; removed the phase 1 and `vitalia-idp.fikua.com` references.

### Added

- Data retention: a clean-up at startup and every 24 hours deletes webhook events, adapter calls and denied sign-ins after 30 days, granted sign-ins after 90, and physicians (with their enrolments and directory user) after 90 days without activity. It never calls the adapter (fikua-platform-iac#114).
- `vitalia retention-count`: logs how many rows per table the clean-up would delete, and deletes nothing.
- The DoctorID sign-in page warns not to use a credential with real data.
- Outcome `expired` of the audit event `practitioner.deleted`.
- `vitalia directory-sync [--reset-doctorid-bindings] [--dry-run]`: one-off command to move to another directory. It creates or updates every physician of the clinic's database in the configured directory, and with `--reset-doctorid-bindings` it clears every stored DoctorID binding. It logs the internal id and outcome per physician, continues after a failure and exits non-zero if any failed. It is idempotent. New `Store.ResetAllDoctorIDBindings`.
- Delete a physician (`/gestion/profesionales/{id}/eliminar`): a danger button on the physician page, a confirmation page, then for each enrolment a read, a cancellation (open) or a withdrawal (`COMPLETED`), then a local delete in one transaction and the delete of the directory user. If the adapter cannot withdraw yet, a page offers *Eliminar solo en la clínica*. A directory failure after the delete is a warning.
- `Client.Withdraw`: `POST /api/v1/enrollments/{id}/withdrawal` (contract 1.5.0, recorded in `adapter_calls` as `withdrawEnrollment`), and the final states `WITHDRAWN` and `DOCTORID_REVOKED`.
- `DeletePhysician` in the Authentik and Keycloak directories. A user that does not exist is a success.
- Migration `0002_deleted_enrollments`: ids of enrolments deleted with their physician. A late webhook for one is ignored and never adopts it.
- Audit event `practitioner.deleted` (internal id and outcome) and the operation `practitioner.delete` in `vitalia.business.operations`.
- The fake adapter supports the withdrawal. `FAKE_NO_WITHDRAWAL=true` plays an adapter that does not.

- `VITALIA_ENV_LABEL`: optional environment label (for example `DEV`, `STG`). It shows in the header chip, with a colour per environment, and as a suffix of every page title.
- Keycloak directory (`directory.Keycloak`), with the same contract as the Authentik one, through the Admin REST API and `client_credentials`.
- `VITALIA_DIRECTORY_KIND` (`authentik` by default, or `keycloak`), with `VITALIA_DIRECTORY_REALM`, `VITALIA_DIRECTORY_CLIENT_ID` and `VITALIA_DIRECTORY_CLIENT_SECRET` for Keycloak. `VITALIA_DIRECTORY_TOKEN` stays required only for Authentik.
