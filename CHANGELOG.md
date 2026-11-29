# Changelog

All notable changes to Lawang are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/).

Lawang is pre-alpha and nothing is released yet. Until v0.1.0, the item-by-item record of what
merged is the log in [docs/backlog.md](docs/backlog.md).

## [Unreleased]

### Added

- The `/v1` operator API (B14): operator credentials (`lawang operator issue|revoke <tenant>`),
  the providers and their capabilities, and a connection's lifecycle, created, completed and
  deleted. `lawang connect <provider>` drives it from the environment. ClickUp is registered in
  `lawang serve`, with a registrar that updates a webhook in place and deregisters it on delete.

- The `/v1` operator API's spec and reference (#81): `docs/api/openapi.yaml` (OpenAPI 3.1, every
  route, body, error and status code) and `docs/api/README.md`, a `curl` walkthrough whose answers
  a test checks against the API.

- The community files: `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`, issue templates, a pull request
  template and `FUNDING.yml`.
