# AGENTS.md

## Scope and contracts

Self-hosted Go backend and embedded Svelte 5 dashboard for agent usage and pricing. Preserve single-binary deployment with `CGO_ENABLED=0`, exact decimal arithmetic, fail-closed estimates, observed-model-only API exposure, private tokenization and existing security boundaries. Read [invariants](docs/spec/invariants.md) before editing behavior.

## Repository map

- [cmd/server/](cmd/server/): executable and CLI entry points.
- [internal/api/](internal/api/), [internal/config/](internal/config/), [internal/db/](internal/db/): HTTP contracts, runtime configuration, SQLite.
- [internal/ingest/](internal/ingest/), [internal/hooks/](internal/hooks/), [internal/pricing/](internal/pricing/), [internal/tokenizer/](internal/tokenizer/): ingestion, hook integration, cost estimates and private tokenization.
- [internal/security/](internal/security/), [internal/sse/](internal/sse/): boundary controls and event streaming.
- [web/src/](web/src/), [web/e2e/](web/e2e/): Svelte 5 UI and real-browser verification.
- [architecture](docs/spec/architecture.md), [design](DESIGN.md), [deployment](docs/deployment.md), [testing](docs/testing.md): authoritative subsystem guides.
- [CONTRIBUTING.md](CONTRIBUTING.md), [SECURITY.md](SECURITY.md): contribution and vulnerability reporting.

## Conventions

- Go: lowercase filenames; separate descriptive words with underscores where appropriate; retain `*_test.go`, package names, build constraints and exported symbols. Use `gofmt`.
- Svelte: PascalCase component filenames; TypeScript modules use concise lowercase names with hyphens for new multiword names. Retain framework/configuration names and role suffixes such as `.test.ts`, `.svelte.ts`, and `.d.ts`.
- Markdown: retain conventional uppercase root files and established documentation URLs; use lowercase, hyphen-separated descriptive names under `docs/`.
- Preserve JSON keys, SQL schema, HTTP paths, API types, environment variables, command names and flags in naming-only PRs. Update imports, links and path references when renaming internal files.
- Avoid duplication of these instructions in README or subsystem documentation. File functional defects, security reports and dead-code investigations separately; do not fix them in naming-only PRs.

## Validation

From repository root, with Go 1.26+ and Node.js 22+:

```sh
git diff --check
test -z "$(gofmt -l cmd internal web)"
CGO_ENABLED=0 go vet ./...
(cd web && npm ci && npm run check && npm test && npm run build)
CGO_ENABLED=0 go test -count=1 -v ./...
CGO_ENABLED=0 go build -o bin/ai-usage-monitor ./cmd/server
```

For full E2E verification after building the binary:

```sh
(cd web && npx playwright install chromium && npm run test:e2e)
```

Verify relative Markdown links and existing CI on the proposed commit; report tests not run. Use synthetic fixtures and do not expose real session logs, tokens, keys, local paths or databases.
