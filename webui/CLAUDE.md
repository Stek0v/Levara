@AGENTS.md

# Levara WebUI

Next.js 16.4.6 (App Router) + TypeScript + Tailwind CSS.
[Next rewrites](next.config.ts) proxy API and health requests to
`LEVARA_API_URL` (default `http://127.0.0.1:8081`). Use the backend origin
without `/api/v1`. Set it at build and start time for production.

## Dev

Follow the [local setup and test guide](README.md) to match the backend's
allowed browser origin. For the SQLite example on port 8080, run from
`webui/` after installing dependencies.

```bash
LEVARA_API_URL=http://127.0.0.1:8080 npm run dev -- -H 127.0.0.1 -p 3000
```

Run the mocked Playwright suite with
`LEVARA_API_URL=http://127.0.0.1:1 npm run test:e2e`. The wider
`npm run test:e2e:integration` suite requires an isolated test backend.

## Structure

- `src/app/(dashboard)/` — all authenticated pages (sidebar layout)
- `src/app/(auth)/login/` — login/register page (no sidebar)
- `src/components/ui/` — reusable components (Button, Input, Badge, Toast, Modal, etc.)
- `src/components/layout/` — Sidebar navigation
- `src/hooks/use-levara.ts` — React Query hooks (shared cache, auto-invalidation)
- `src/hooks/use-sse.ts` — SSE client with auto-reconnect
- `src/lib/api.ts` — Levara API client (typed SDK, error handling, traceId)
- `e2e/` — Playwright E2E tests

## Key patterns

- Prefer React Query hooks for data fetching (useDatasets, useCollections, etc.)
- Mutations invalidate related queries automatically
- Dataset uploads start cognify. Check the processing result before reporting readiness.
- Collection selector in Chat/Search (filter out internal Triplet_text, _community_summaries)
- Theme/locale persist in localStorage
