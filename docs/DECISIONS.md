# Architecture & Technical Decisions

Why this system looks the way it does — stack choices, trade-offs accepted,
and where the implementation diverged from the original plan and why. See
[`docs/plans/2026-08-03-001-feat-document-to-structured-data-system-plan.md`](plans/2026-08-03-001-feat-document-to-structured-data-system-plan.md)
for the original design and [`docs/DEPLOYMENT.md`](DEPLOYMENT.md) for the
hosting runbook this feeds into.

---

## Backend language & framework: Go + chi

Plain `net/http` (Go 1.22+'s method-aware routing) is enough for this API's
surface. `chi` was added on top purely for route grouping and middleware
chaining as a thin layer directly on `http.Handler` — it doesn't introduce
its own request/response context types the way Gin, Echo, or Fiber would.
For a small, short-timeline API, a framework that adds a new mental model to
learn and document wasn't worth it. Paired with stdlib `encoding/json`
rather than a serialization library, for the same reason.

## Database driver: pgx + pgxpool, not `database/sql`

`pgx` is the modern Postgres driver for Go, and `pgxpool` gives connection
pooling against Supabase out of the box. `pgvector-go` ships a purpose-built
`pgx` adapter (`pgvector-go/pgx`), registered via `pgxvec.RegisterTypes` as a
pool `AfterConnect` hook — every connection the pool opens gets the vector
type registered automatically, rather than needing to remember to do it
per-query.

## Database: Postgres + pgvector (via Supabase), not a separate vector DB

The app needs two things from its data layer: relational storage for
documents/fields/status, and vector similarity search for RAG retrieval.
Running both in one Postgres instance (via the `pgvector` extension) instead
of a dedicated vector database (Pinecone, Weaviate, etc.) means:

- One connection pool, one backup/restore story, one thing to host.
- Fields, chunks, and embeddings can be joined in a single SQL query when
  needed (e.g. citation lookups), instead of round-tripping between two
  systems.
- No index tuning (HNSW/IVFFlat) is needed at this scale — exact
  nearest-neighbor search over a few thousand rows is simple and fast
  enough; that overhead only pays for itself at much larger corpus sizes.

Supabase specifically (over self-hosting Postgres) was chosen for hosting
because it gives a free-tier Postgres instance with `pgvector` pre-available
and a managed connection pooler (Supavisor) — no server to patch or back up
for a project of this scope.

## Structured fields: JSONB column on `documents`, not a normalized table

Fields are stored as a single `fields JSONB` column rather than a separate
`document_fields(document_id, key, value)` table. This was a deliberate
scope-driven trade-off: nested or repeating field structures (e.g. line
items within an invoice) are explicitly out of scope, so every document's
fields are always a flat key-value map. A join table would add a join to
every table/filter read (U5's browse/filter endpoint) for a normalization
benefit that doesn't exist here — there's never more than one fields-object
per document to normalize away.

The trade-off this accepts: filtering/sorting by field value happens via
Postgres JSONB operators (`fields->>$1`) rather than indexed relational
columns. At "dozens of documents" scale this is fast enough without an
index; it would need revisiting (e.g. a GIN index, or a real column-based
schema) if the corpus grew by orders of magnitude.

## Filter operators: parameterized JSONB comparisons, not a query language

The Table/browse view supports `=`, `contains`, `>`, `>=`, `<`, `<=` against
any field. Because fields are free-text JSONB values (LLM-extracted, so a
"amount" field might be `"$4,756.54"`), a naive `::numeric` cast on `>`/`<`
comparisons would 500 the entire query the moment any row's value isn't
cleanly numeric (e.g. a date string in an unrelated row matching the same
field name). The actual implementation:

- Strips everything except digits, `.`, and `-` from the value
  (`regexp_replace(..., '[^0-9.\-]', '', 'g')`).
- Validates the cleaned result against a numeric regex before casting; rows
  that still aren't numeric after cleanup evaluate to `NULL` (excluded from
  the comparison) instead of erroring the query.
- All values are bound as query parameters — never string-concatenated —
  regardless of operator.

This keeps `>`/`<` usable on realistically messy LLM output without either
crashing on bad data or requiring a schema/type system for extracted fields
that the scope doesn't call for.

## LLM provider: migrated from OpenAI to Gemini

The original plan specified OpenAI (Structured Outputs for extraction,
`text-embedding-3-small` for embeddings, Chat Completions for Q&A
synthesis) — a single-provider choice made to avoid reconciling two
different structured-output mechanisms in a small codebase. The
implementation later migrated fully to Gemini instead. Concretely:

- Extraction uses Gemini's `generationConfig.responseSchema` in place of
  OpenAI's `response_format: json_schema`.
- Embeddings use `gemini-embedding-001` (3072-dim — the `chunks.embedding`
  column is `vector(3072)`, not the plan's original `vector(1536)`).
- Q&A synthesis and the grounding check use Gemini's `generateContent`.
- Gemini has no single `refusal` field like OpenAI's Structured Outputs
  response; a decline is instead inferred from `promptFeedback.blockReason`
  (input rejected pre-generation) or a `finishReason` other than `STOP`/
  `MAX_TOKENS` (generation cut short) — see `backend/internal/gemini/client.go`.

One concrete cost of the migration: the RAG "no relevant documents"
distance threshold (`qa.DistanceThreshold`) was originally carried over
unchanged at `0.35` from OpenAI's embedding space, and turned out to be
measurably too tight for `gemini-embedding-001` — legitimately relevant
short questions were landing just above it and getting incorrectly
rejected as out-of-corpus. It's now `0.75`. This threshold is intentionally
loose; the real semantic gate against irrelevant-but-nearby questions is
the secondary LLM grounding check (below), not the distance cutoff itself.

## Automatic model fallback chain (not a single hardcoded model)

Gemini's free tier rate-limits per model name (each model is its own quota
bucket). Rather than hardcoding one model and failing on the first 429, both
extraction and Q&A synthesis use a priority-ordered fallback chain
(`gemini.FallbackClient`): a rate limit on one model falls through to the
next. The default chain is ordered by real observed per-model daily quota
(the "lite" tier models have a far deeper free RPD ceiling than the
standard Flash tier), and the whole chain is overridable via
`GEMINI_EXTRACTION_MODEL` / `GEMINI_SYNTHESIS_MODEL` env vars without a
rebuild — necessary because Gemini's model lineup (and which models are
currently rate-limited on a given account) changes over time.

## "No relevant documents": distance threshold + LLM grounding check, not either alone

A distance threshold alone is not reliable at small-corpus scale: with only
a few dozen documents on a narrow set of topics, an out-of-domain question
can still land within a generic threshold by chance, producing a
fabricated-sounding "relevant" answer instead of correctly reporting no
match. The actual check is two-stage:

1. **Retrieval-stage threshold** (`qa.DistanceThreshold`) — short-circuits
   immediately if the corpus is empty (zero rows, no distance to compare)
   or if the closest chunk's cosine distance exceeds the threshold. No LLM
   call is spent on an obviously-empty or obviously-unrelated case.
2. **LLM grounding check** — if the threshold passes, a lightweight LLM
   call confirms the retrieved chunk(s) actually support the question
   before synthesis proceeds. If it fails, the API still returns "no
   relevant documents found" rather than synthesizing from weakly-related
   context.

This is why the threshold above is set loose rather than tight: it exists
to avoid wasting an LLM call on clearly-nothing cases, not to be the
precise semantic filter — that's the grounding check's job.

## Ingest pipeline: asynchronous background goroutine, not the original synchronous design

The original plan deliberately chose a **synchronous** ingest pipeline
(extract text → LLM field extraction → chunk/embed, all within the upload
request handler) specifically to avoid adding a fourth service (a job
queue/worker) on top of an already three-service free-tier footprint. The
implementation evolved past that: the upload handler now persists the
document as `status=processing`, responds `201` immediately, and runs
extraction + embedding in a background goroutine
(`runPipelineInBackground`, bounded by a 5-minute timeout) rather than
blocking the HTTP response on the full LLM round-trip.

This was a direct response to Gemini's real-world latency variance —
individual `generateContent` calls occasionally taking 20-90s+ even in
normal operation — which made blocking the upload response on that latency
a poor experience (and risked hitting host-level request timeouts on a
free-tier platform). The trade-off this reintroduces exactly what the
original plan was trying to avoid: work that outlives the HTTP
request/response cycle. It's mitigated by **not** adding a separate
worker/queue service — the goroutine still runs inside the same API
process — but it does mean the hosting platform must keep that process
alive and scheduled after the response is sent, which is the direct reason
scale-to-zero serverless (e.g. Cloud Run without paid always-on CPU) was
ruled out for hosting (see below). A document can be left in
`status=processing` if the process is killed mid-pipeline (e.g. a deploy,
or a host restart); `POST /documents/{id}/retry` re-runs the same
pipeline against the already-stored `raw_text` so this is recoverable
without re-uploading, and the frontend surfaces a "taking a while" +
retry state for anything stuck past a threshold rather than an indefinite
spinner.

## Document status model: explicit `processing` / `ready` / `failed`, not a bare boolean

Every pipeline failure leaves a real row with `status=failed` and a stored
error message — never a silently missing or blank row. `status=ready` is
set only after **both** field extraction and embedding succeed; neither
stage sets it independently, since marking a document ready before its
embeddings exist would let it appear "done" in the table while being
unretrievable in Q&A. This is also why retry exists as a first-class
endpoint rather than requiring re-upload: a stuck or failed document is a
recoverable state, not a dead end, which matters in particular right after
upload — the first flow anyone exercises.

## Frontend: Vite + React + TypeScript, not Next.js or CRA

This is a pure SPA talking to a separately-hosted API — no server-side
rendering requirement that would justify Next.js's added complexity, and
CRA is deprecated upstream. Vite's dev server proxies API calls locally
(avoiding CORS configuration for local dev), but that proxy is dev-only —
the production build calls the deployed API URL directly via
`VITE_API_BASE_URL`, baked in at build time, which is why CORS on the
deployed backend must allow the deployed frontend's exact origin (see
Hosting below).

## Frontend testing: Vitest + React Testing Library

The default pairing for a Vite-scaffolded app — Vitest shares Vite's own
config and transform pipeline, so there's no second build toolchain
required just to run tests.

## Upload UX: auto-upload on file select/drop, no separate Upload button

Originally the dropzone required picking a file, then pressing a separate
"Upload" button. Since the dropzone already implies drag-and-drop intent to
upload, the extra confirmation step was pure friction with no corresponding
benefit (there's nothing to review or configure before upload — the next
review step is the Review page, after extraction). Selecting or dropping a
file now starts the upload immediately.

## Browse/filter result display: show the matched value, not just the document

When a filter is active, each matching document card surfaces the actual
matched field value as the primary visual content (mirroring how the Ask
page leads with its synthesized answer, not raw source excerpts) rather
than just showing generic document metadata the user would have to
cross-reference against their filter manually.

---

## Hosting: Supabase + Render + Vercel/Netlify (all free tier)

The three-way split follows directly from what each component actually
needs, and rules out otherwise-tempting single-platform options:

- **Supabase (Postgres + pgvector)** — the DB needs `pgvector` and a real
  Postgres instance; Supabase's free tier provides both without needing to
  self-host and patch Postgres.
- **Render (Go API)** — the backend's background-goroutine ingest pipeline
  (see above) does real work *after* the HTTP response returns. This rules
  out naive scale-to-zero serverless platforms (e.g. Cloud Run on the free
  tier) which freeze the process's CPU once the response completes unless
  you pay for always-allocated CPU — a background goroutine there would
  simply stop running mid-extraction. Render's free web service stays a
  real, persistently-scheduled process (short of the 15-minute idle
  spin-down, which only affects *starting* new work, not work already in
  flight).
- **Vercel/Netlify (static frontend)** — the built frontend is static
  assets calling a separately-hosted API; no compute is needed beyond a
  CDN, so a dedicated static host is strictly simpler than serving it from
  the API process.

### Supabase pooler mode: Session mode (port 5432), not Transaction mode or the direct connection

This was a real bug found and fixed post-initial-setup, not a first-pass
choice:

- The **direct connection** host is IPv6-only, which Render's free tier
  cannot reach at all.
- **Transaction mode** (port 6543) is incompatible with `pgx`'s default
  per-connection prepared-statement caching: transaction-mode pooling can
  hand a client a different backend connection between transactions, so a
  statement prepared in one transaction may not exist in the next —
  producing intermittent "prepared statement does not exist" errors under
  real usage.
- **Session mode** (port 5432 on the pooler host) dedicates one backend
  connection per client connection for its lifetime, avoiding both
  problems, and this app's connection volume (a handful of pooled
  connections at this scale) is well within what session mode comfortably
  handles.

### CORS: explicit origin only, never a wildcard

`backend/internal/config.Load` treats `CORS_ORIGIN` as a required env var
and refuses to start without it — there is no wildcard fallback. This
creates an unavoidable ordering dependency (the backend needs to know the
frontend's URL, but the frontend needs the backend's URL to be built
against), resolved by deploying the frontend first, then pointing
`CORS_ORIGIN` at its exact deployed origin and redeploying the backend.

### Deferred rather than built: CI/CD, background job queue, file storage bucket

- **No automated CI/CD pipeline** — manual deploys to Render/Vercel/Supabase
  are sufficient for this project's scope; not worth the setup cost here.
- **No separate job queue/worker service** — even after the pipeline became
  asynchronous (see above), it stayed inside the API process as a goroutine
  rather than moving to a dedicated queue (e.g. a Redis-backed worker) —
  that's a real scaling axis to revisit if ingest volume grows well past
  "dozens of documents," not before.
- **No file storage bucket for original uploads** — no requirement calls
  for viewing or downloading the original file after upload; only the
  extracted text and structured fields are needed downstream, so storing
  the original binary would be pure overhead against this project's scope.
