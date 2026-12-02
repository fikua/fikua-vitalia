# Changelog

Format based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Versions are git tags (`v0.2.0` is the last one).

## [Unreleased]

### Added

- `VITALIA_ENV_LABEL`: optional environment label (for example `DEV`, `STG`). It shows in the header chip, with a colour per environment, and as a suffix of every page title.
- Keycloak directory (`directory.Keycloak`), with the same contract as the Authentik one, through the Admin REST API and `client_credentials`.
- `VITALIA_DIRECTORY_KIND` (`authentik` by default, or `keycloak`), with `VITALIA_DIRECTORY_REALM`, `VITALIA_DIRECTORY_CLIENT_ID` and `VITALIA_DIRECTORY_CLIENT_SECRET` for Keycloak. `VITALIA_DIRECTORY_TOKEN` stays required only for Authentik.
