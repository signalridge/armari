# Contributing to armari

Contributions are welcome. Read [AGENTS.md](AGENTS.md) (English & 中文) and [docs/code-standards.md](docs/code-standards.md) before making changes.

- Run `make check` before opening a pull request.
- Use Conventional Commits (`feat:`, `fix:`, `docs:`, etc.) for pull request titles and commit messages, as described in [docs/release.md](docs/release.md).
- Regenerate contracts, catalogs, and operations reference pages (`go run ./internal/tools/armari-gen`) whenever operations or CLI flags change.
