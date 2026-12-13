# Contributing to Yabanin Core

Pull requests are welcome. Keep changes focused and use conventional commit
messages such as `fix:`, `feat:`, `docs:`, and `test:`. Write documentation and
explanatory code comments in English.

Keep comments short and explain constraints that names and tests cannot show.
For example, document why retries require an idempotency key. Put task IDs,
review notes and implementation history in commits or pull requests. When
editing a block, remove redundant narration and preserve API contracts,
license notices and tool directives.

## Check your changes

Follow [Development](docs/DEVELOPMENT.md) for prerequisites, source builds,
focused tests, and documentation checks. Run `make lint` and the relevant tests
for code changes. Run the [quickstart](docs/quickstart.md) when changing the
installation flow. Include the commands and results in your pull request,
including any checks you could not run.

Discuss new dependencies with a maintainer before adding them. Authentication,
authorization, dependency, and security changes require maintainer review.
Report vulnerabilities through [SECURITY.md](SECURITY.md), not a public issue.

## Contribution rights and attribution

Core accepts commits with or without a `Signed-off-by` trailer. To sign off
under the [Developer Certificate of Origin](DCO), use `git commit -s` with
your real name and email address.

Disclose any employer, contractor, or third-party restrictions. If an employer
owns the contribution, provide its written permission. Preserve copyright and
license notices for copied material and identify its origin. Maintainers cannot
accept contributions whose rights remain unresolved.

Accepted contributions are distributed under Apache-2.0. No separate CLA is
required. Maintainers preserve the original author and any existing sign-offs when importing
or exporting accepted work. A contributor may withdraw a pull request before
it is accepted.
