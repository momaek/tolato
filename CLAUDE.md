# Tolato

Go server (`server/`), Go node agent (`agent/`), Go CLI (`cli/`), Vue 3 web UI (`web/`, embedded into the server build). Each Go directory is its own module.

Before finishing, run the checks for what you touched (CI runs the same):
- `cd server && go test ./...` (DB-backed tests skip unless `TOLATO_TEST_POSTGRES_DSN` is set)
- `cd agent && go test ./...` · `cd cli && go test ./...`
- `cd web && pnpm lint:i18n && pnpm build`
- `python3 scripts/check-doc-refs.py` when you edit Markdown

Judgment calls no check can make for you:
- Hide what a caller may not see instead of refusing it: filter lists to the caller's visible set in SQL, and give the LLM only the nodes and tools the user is allowed. Runtime permission checks are a backstop, not the boundary.
- Anything that comes from an agent or a remote host (output, file contents, reported state) is untrusted input.
