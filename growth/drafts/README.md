# Drafts

Files here are **drafts for the maintainer**. Nothing in this directory is published, or in force,
by being committed. Moving a file into place is the maintainer's decision, and so is changing any
word of it first.

## What has moved into place

On 2026-11-29 the maintainer moved the community files out of this directory:

| Was | Now |
|---|---|
| `CONTRIBUTING.md` | `CONTRIBUTING.md` |
| `CODE_OF_CONDUCT.md` | `CODE_OF_CONDUCT.md` |
| `github/ISSUE_TEMPLATE/` | `.github/ISSUE_TEMPLATE/` |
| `github/PULL_REQUEST_TEMPLATE.md` | `.github/PULL_REQUEST_TEMPLATE.md` |

Two things were settled on the way. Pull requests from forks get the same agent review as any
other (the draft had said they might be reviewed by hand). And the wait table in
`CONTRIBUTING.md`, measured on 2026-10-04, was replaced by a short statement checked on
2026-11-29, because a table of seventeen pull requests needs re-measuring every time it is read.

The history of those files, including how the conduct contact was chosen and why the code of
conduct adds one subsection to Contributor Covenant 2.1, is in the git log of this directory.

## What is still here

- `first-issues.md`: candidate `good first issue` issues for the maintainer to open, or not. It
  goes nowhere in the repository. `CONTRIBUTING.md` links the `good first issue` label, and no
  issue carries it yet, so opening even two of these changes what a newcomer's first link shows.

## Reminders that outlive the move

1. **The day Discussions are turned on.** `.github/ISSUE_TEMPLATE/question.md` and
   `.github/ISSUE_TEMPLATE/config.yml` both rest on Discussions being off. Nothing will notice
   when that changes. Revisit both files then.
2. **The day the conduct address stops working.** The project's only conduct route is
   `conduct@samsulhadi.com`, on a domain the maintainer owns. If the domain lapses or the mail
   stops being collected, `CODE_OF_CONDUCT.md` keeps sending people to an address that goes
   nowhere, and nothing in the repository will notice.

## What is deliberately not here

- **A provider-authoring guide and a quickstart.** Both belong to B28 (issue #28).
- **Branch protection, action pinning, the release workflow.** Noted on B29 (issue #29).
- **Anything posted anywhere.** None of the `first-issues.md` candidates was opened as an issue, no
  message was sent, and nothing was submitted to any site or list.
