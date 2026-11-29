# OpenAPI 3.1 meta-schemas

The JSON Schemas that describe an OpenAPI 3.1 document, published by the OpenAPI Initiative under
the Apache License 2.0 (the license this repository uses too). `openapi_test.go` validates
`docs/api/openapi.yaml` against them, offline, so `make check` never fetches anything.

| File | Published at |
|---|---|
| `schema.json` | `https://spec.openapis.org/oas/3.1/schema/2022-10-07` |
| `schema-base.json` | `https://spec.openapis.org/oas/3.1/schema-base/2022-10-07` |
| `dialect-base.json` | `https://spec.openapis.org/oas/3.1/dialect/base` |
| `meta-base.json` | `https://spec.openapis.org/oas/3.1/meta/base` |

**Why 2022-10-07.** The spec says `openapi: 3.1.0`, and 2022-10-07 is the last iteration of these
schemas published for 3.1.0. spec.openapis.org also has later iterations (2024-11-14 and after),
which describe 3.1.1 and later. Move to one of those only together with the spec's `openapi`
field.

`schema-base` is the one the test compiles: it is `schema` plus the rule that every Schema Object
in the document is a valid schema of the OpenAPI dialect, which `schema` alone does not check. The
files are copied byte for byte; replace them together, from the same publication, and never edit
one by hand.
