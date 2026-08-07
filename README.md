# Docly

Upload a document, get structured fields back automatically, then browse, filter,
and ask questions across everything you've uploaded — grounded in the actual
document text, not guessed.

- **Upload** — PDF, DOC, DOCX, or TXT. A background pipeline extracts structured
  fields (vendor, amounts, dates, etc.) via Gemini and chunks + embeds the text
  for search.
- **Review** — inspect and correct the extracted fields per document.
- **Browse** — filter documents by field value (`=`, `contains`, `>`, `>=`, `<`, `<=`).
- **Ask** — natural-language Q&A over your documents (RAG), with an explicit
  "no relevant documents found" response when nothing grounds the answer,
  instead of a fabricated one.

## Stack

- **Backend**: Go (chi router), Postgres + pgvector (`pgxpool`), Gemini API for
  extraction/embeddings/Q&A synthesis.
- **Frontend**: React 19 + Vite + TypeScript.
- **Local dev**: Docker Compose (Postgres, backend, frontend all wired together).

## Prerequisites

- A [Gemini API key](https://ai.google.dev/gemini-api/docs/api-key).
- Either **Docker + Docker Compose** (recommended — one command, nothing else
  to install), or, for running services natively: **Go 1.25+**, **Node 20+**,
  and a local **Postgres with the `vector` extension** available.

## Quickstart (Docker Compose)

```sh
cp .env.example .env
# edit .env and set GEMINI_API_KEY

docker compose up
```

This starts:
- `db` — Postgres with pgvector, schema applied automatically from
  `backend/migrations/0001_init.sql` on first run.
- `backend` — the Go API on [http://localhost:8080](http://localhost:8080).
- `frontend` — the React app on [http://localhost:5173](http://localhost:5173), with
  live reload against `frontend/src`.

Open [http://localhost:5173](http://localhost:5173) and upload a file. Sample documents
to try are in [`samples/`](samples/README.md), along with example questions to ask
about each one.

To reset the database (e.g. after a schema change), stop the stack and drop the
volume:

```sh
docker compose down -v
```

## Running without Docker

**Database** — start a local Postgres with the `vector` extension available,
then apply the schema:

```sh
createdb appdb
psql appdb -c "create extension if not exists vector;"
psql appdb -f backend/migrations/0001_init.sql
```

**Backend**:

```sh
cd backend
export DATABASE_URL="postgres://<user>:<password>@localhost:5432/appdb?sslmode=disable"
export GEMINI_API_KEY="your-gemini-api-key"
export CORS_ORIGIN="http://localhost:5173"
go run ./cmd/api
```

**Frontend** (separate terminal):

```sh
cd frontend
npm install
npm run dev
```

The Vite dev server proxies API requests to the backend — no `VITE_API_BASE_URL`
needed locally (that variable is only used for production builds; see
`frontend/.env.production.example`).

### Environment variables (backend)

| Variable | Required | Default | Notes |
|---|---|---|---|
| `DATABASE_URL` | yes | — | Postgres connection string (pgvector must be enabled on the target DB). |
| `GEMINI_API_KEY` | yes | — | Used for extraction, embeddings, and Q&A synthesis. |
| `CORS_ORIGIN` | yes | — | Exact frontend origin; the API never allows a wildcard. |
| `PORT` | no | `8080` | HTTP listen port. |
| `GEMINI_EXTRACTION_MODEL` | no | built-in fallback list | Comma-separated priority list of models for field extraction. |
| `GEMINI_EMBEDDING_MODEL` | no | built-in default | Model used for chunk/query embeddings. |
| `GEMINI_SYNTHESIS_MODEL` | no | built-in fallback list | Comma-separated priority list of models for Q&A grounding + synthesis. |

## Tests

```sh
# Backend
cd backend && go test ./...

# Frontend
cd frontend && npm test
```

## Deploying

See [`docs/DEPLOYMENT.md`](docs/DEPLOYMENT.md) for a full runbook — Supabase
(Postgres + pgvector) + Render (Go API) + Vercel/Netlify (static frontend), all
on free tiers.

## Why it's built this way

See [`docs/DECISIONS.md`](docs/DECISIONS.md) for the reasoning behind the
stack choices, the Postgres+pgvector data layer, the LLM provider migration,
the async ingest pipeline, and the hosting split.

## Project structure

```
backend/    Go API — cmd/api entrypoint, internal/ packages, migrations/
frontend/   React app (Vite + TypeScript)
docs/       Deployment runbook, brainstorm/plan docs
samples/    Sample documents + example questions for trying the app
```
