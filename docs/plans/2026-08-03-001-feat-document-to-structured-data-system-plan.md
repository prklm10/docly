---
title: Document-to-Structured-Data System
type: feat
status: completed
date: 2026-08-03
origin: docs/brainstorms/2026-08-03-document-to-structured-data-requirements.md
deepened: 2026-08-03
---

# Document-to-Structured-Data System

## Summary

Build a Go (chi + stdlib `encoding/json`) API and a Vite/React SPA, backed by Supabase Postgres with the `pgvector` extension, implementing a synchronous per-upload ingest pipeline (text extraction → LLM structured-field extraction via JSON-schema-constrained output → chunking + embedding into pgvector) plus a filterable document table and a pgvector-similarity-search RAG endpoint for natural-language Q&A with citations. Frontend deploys to a static host (Vercel/Netlify); API deploys to Render; DB/storage on Supabase — all free tier.

---

## Problem Frame

Origin document frames the product problem and assignment context in full (see origin: `docs/brainstorms/2026-08-03-document-to-structured-data-requirements.md`). This plan's added framing: the repo is currently empty (greenfield) — every implementation unit below creates new structure rather than modifying existing code, and the plan sequences the ingest pipeline (upload → extract → structure → embed) as one synchronous request-path rather than a background job queue, to avoid adding a worker/queue service on top of an already three-service free-tier footprint (Supabase + Render + static host).

---

## Requirements

- R1-R16 carried from origin — see origin document for full text. This plan's units map to origin requirement groups: Upload & extraction (R1-R4) → U1-U2; Review & correction (R5-R6) → U3; Structured browse & filter (R7-R8) → U5; Natural-language Q&A (R9-R12) → U4, U6; Frontend (all flows, F1-F4) → U7, U9; Hosting & deployment (R13-R16) → U8.

**Origin flows:** F1 (Upload & Extract), F2 (Review & Correct Extracted Fields), F3 (Browse & Filter), F4 (Natural-Language Q&A)
**Origin acceptance examples:** AE1 (covers R4), AE2 (covers R9, R12), AE3 (covers R6), AE4 (covers R10, R11)

---

## Scope Boundaries

### Deferred for later
*(carried from origin)*
- OCR / scanned image document support
- User accounts, login, or multi-tenant data isolation
- Nested or repeating field structures (e.g., line items within an invoice)
- Editing/versioning history of field corrections
- Production hardening: rate limiting, retries, monitoring, autoscaling

### Outside this product's identity
*(carried from origin)*
- A general-purpose enterprise search/connector platform (à la Onyx/Danswer)
- A full AP-automation / workflow-approval product (à la Rossum)
- A dedicated OCR/IDP vendor product (à la Nanonets/Docsumo)

### Deferred to Follow-Up Work
*(plan-local — implementation sequencing, not product scope)*
- Background job queue for ingest (moving extraction/embedding off the request path) — synchronous processing is sufficient at demo scale; revisit only if upload latency becomes a problem
- HNSW/IVFFlat index on the `chunks.embedding` column — exact search is simpler to reason about and fast enough at dozens-of-documents scale
- Automated CI/CD pipeline — manual deploys to Render/Vercel/Supabase are sufficient for a take-home timeline
- Storing/serving original uploaded files (e.g., via a Supabase storage bucket) — no requirement (R1-R16) calls for viewing the original file; only extracted text and structured fields are needed downstream. Revisit only if a future requirement needs the original file rendered or downloaded.

---

## Context & Research

### Relevant Code and Patterns

None — repo is empty (confirmed via direct directory listing; no `AGENTS.md`, `CLAUDE.md`, or `docs/solutions/`). All patterns below come from external research since no local precedent exists.

### External References

- **Go HTTP framework:** stdlib `net/http` (Go 1.22+ method-aware routing) is sufficient for this API's surface; `chi` adds route grouping/middleware chaining as a thin, dependency-free layer directly on `http.Handler` without Gin/Echo/Fiber's own context types. Chosen: chi + stdlib `encoding/json`.
- **pgvector-go:** `github.com/pgvector/pgvector-go` with the `pgx` adapter (`.../pgvector-go/pgx`). Register the vector type via `pgxvec.RegisterTypes` as a pool `AfterConnect` hook. Similarity search uses SQL operators directly (`<=>` cosine, `<->` L2, `<#>` inner product) with `pgvector.NewVector([]float32)` bound as a query parameter.
- **LLM structured extraction:** OpenAI Structured Outputs (`response_format: json_schema`, `strict: true`) constrains generation to a JSON Schema (near-100% schema compliance vs. plain JSON-mode prompting). Must check for a `refusal` field before parsing; model optional fields as nullable, not omitted; keep schemas under ~30 fields.
- **React scaffold:** Vite + React + TypeScript (CRA is deprecated; Next.js SSR is unneeded for a pure SPA against a separate API). Vite's dev-only `server.proxy` does not carry to production — the deployed static build calls the Render API directly, so CORS must allow the deployed frontend origin explicitly (not `*`).
- **Go multipart uploads:** wrap the request body in `http.MaxBytesReader` before `ParseMultipartForm` — `maxMemory` alone is not a hard cap and can buffer arbitrarily large files to disk. Validate MIME/extension server-side; do not trust client `Content-Type`.
- **Free-tier hosting gotchas** (from brainstorm-phase research): Supabase free projects pause after 7 days of inactivity (needs a wake ping before demo); Render free web services spin down after 15 min idle with a ~30-60s cold start on the next request.
- **Prior art validating this shape:** Unstructured.io's "partition into typed elements" preprocessing pattern; Affinda's correction-feedback UX (user edits feed back into extraction display, informing U3's review/edit screen); Onyx/Danswer and PrivateGPT's "cite your sources" bar for RAG answers, informing U6.

---

## Key Technical Decisions

- **chi + stdlib `encoding/json` over Gin/Echo/Fiber:** minimal dependency surface for a small API; avoids framework-specific context types that would need to be learned and documented for a short-timeline build.
- **pgx + pgvector-go/pgx over `database/sql`:** `pgx` is the modern driver of choice for Postgres in Go, required for `pgxpool` pooling against Supabase, and pgvector-go ships a purpose-built pgx adapter.
- **Synchronous ingest pipeline (no queue/worker service):** extract text → LLM field extraction → chunk + embed all happen within the upload request handler. Keeps the free-tier footprint at three services (Supabase, Render, static host) instead of four+. Accepted trade-off: upload requests take several seconds; mitigated by the 20-25MB file size cap (Key Decision below) and by batching embedding calls (see below).
- **The upload request handler — not U2, U3, or U4 individually — owns pipeline orchestration and the final `status` transition:** the handler calls text extraction (U2), then field extraction (U3), then chunking/embedding (U4) in sequence; `status=ready` is set only after all three succeed, and `status=failed` is set immediately by whichever stage fails first. Neither U3 nor U4 sets `status=ready` on its own — doing so from an intermediate stage would mark a document ready before its embeddings exist, breaking Q&A retrieval for that document. Retrying a document (see below) re-invokes this same handler-owned sequence against the stored `raw_text`.
- **Single batched embeddings call per document, not one call per chunk:** OpenAI's embeddings endpoint accepts an array of inputs in one call. Batching bounds the synchronous request handler to one embedding round-trip regardless of chunk count, instead of serializing N round-trips that could push a text-dense document past a host request timeout. Fallback: if a single document's chunk count is unusually large, batch in fixed-size groups rather than one call per chunk.
- **Document `status` field (`processing` / `ready` / `failed`) on the documents table:** makes AE1 (visible failure) and partial-pipeline-failure handling explicit rather than leaving failed extractions silently absent from the table. If any pipeline stage fails, the document row still exists with `status = failed` and an error message — not a missing row.
- **Failed and stuck documents are retryable, not dead ends:** a `POST /documents/{id}/retry` endpoint re-runs the handler-owned pipeline (U3 field extraction → U4 chunk/embed) against the document's already-stored `raw_text`, without requiring the user to re-upload the file. This applies both to `status=failed` documents and to documents visibly stuck in `status=processing` (e.g., after a handler crash mid-pipeline) — the frontend exposes retry for both states rather than treating a stuck-processing document as unrecoverable.
- **OpenAI as the LLM provider** for structured extraction (Structured Outputs / JSON Schema mode), embeddings (`text-embedding-3-small`, 1536-dim, matching the `chunks.embedding vector(1536)` column), and Q&A synthesis — single provider simplifies API key management and avoids reconciling two different structured-output mechanisms (OpenAI's constrained decoding vs. Anthropic's tool-calling) within one small codebase.
- **20-25MB per-file upload cap, enforced via `http.MaxBytesReader`:** protects the synchronous ingest path from pathologically large documents inflating request latency or memory use, consistent with the "dozens of documents" demo-scale assumption from origin.
- **Exact (non-indexed) pgvector similarity search:** no HNSW/IVFFlat index at this scale — simpler to reason about, and index tuning has no benefit below a few thousand rows (see Scope Boundaries: Deferred to Follow-Up Work).
- **"No relevant documents" via a similarity-distance threshold plus a secondary grounding check, not distance alone:** the top-k retrieval step first checks the closest chunk's cosine distance against a threshold (and short-circuits to "no relevant documents found" immediately if retrieval returns zero rows — an empty corpus has no closest-chunk distance to compare). A distance threshold alone can be fooled at small-corpus scale: with only dozens of documents on a narrow set of topics, an out-of-domain query can still land within a generic threshold by chance, producing a fabricated-sounding "relevant" answer instead of the correct no-match response — the exact scenario R12/AE2 exist to prevent. To guard against this, after the distance threshold passes, a lightweight LLM grounding check confirms the retrieved chunk(s) actually support the question before synthesis proceeds; if the check fails, the API still returns "no relevant documents found." Exact distance threshold value remains deferred to implementation (see Open Questions).
- **Structured fields stored as a single JSONB column on `documents`, not a separate `document_fields` table:** origin scope explicitly excludes nested/repeating field structures (Scope Boundaries: Deferred for later), so fields are always a flat key-value map per document — a join table would add query complexity (an extra join on every table/filter read in U5) with no corresponding benefit, since there's never more than one fields-object per document to normalize away.
- **DOCX text extraction is bounded independently of the upload size cap:** DOCX is a ZIP container and can be crafted to decompress to far more text than its on-disk size (a "zip bomb"), which would bypass the 20-25MB upload cap and risk exhausting memory on Render's constrained free-tier instance. `lu4p/cat`'s DOCX extraction is wrapped with a cap on total extracted character count; exceeding it fails the extraction (`status=failed`) rather than continuing to buffer unbounded text.
- **Frontend testing: Vitest + React Testing Library:** the standard pairing for a Vite-scaffolded React app (Vitest shares Vite's config/transform pipeline, avoiding a second build toolchain just for tests) — used for U7's component-level test scenarios (upload status rendering, table filtering, citation rendering).

---

## Open Questions

### Resolved During Planning

- Go HTTP framework: chi + stdlib `encoding/json`
- LLM provider: OpenAI (Structured Outputs, embeddings, chat)
- PDF/DOCX/TXT extraction libraries: `ledongthuc/pdf` for PDF, `lu4p/cat` for DOCX (pure Go, no external process dependencies — important for Render's constrained free-tier environment), `os.ReadFile` for TXT
- pgvector Go integration: `pgvector-go` + `pgx` adapter
- Frontend scaffold: Vite + React + TypeScript, tested with Vitest + React Testing Library
- File size cap: 20-25MB per upload
- Structured fields storage: single JSONB column on `documents` (no separate fields table)

### Deferred to Implementation

- Exact chunk size/overlap for embeddings (start near ~500 tokens with ~50 token overlap per common RAG practice; tune against actual document behavior during implementation)
- Exact similarity-distance threshold for "no relevant documents found" (R12/AE2) — set an initial value, adjust after seeing real query/document pairs
- Exact JSON Schema shape for structured field extraction — depends on iterating against real sample documents during implementation, not knowable from planning alone
- Verify Render's actual free-tier HTTP request/proxy timeout against worst-case synchronous pipeline latency (one batched embeddings call + one extraction call for a document near the 20-25MB cap). If the batched-embeddings commitment above still leaves worst-case latency too close to the timeout, tighten the per-file size cap further before relying on the synchronous design.
- Exact DOCX extracted-character-count cap (see Key Technical Decisions) — set conservatively, tune if legitimate large documents get rejected

---

## Output Structure

    zamp_assignment/
    ├── backend/
    │   ├── cmd/api/main.go
    │   ├── internal/
    │   │   ├── config/            # env var loading
    │   │   ├── db/                # pgxpool setup, pgvector type registration, migrations runner
    │   │   ├── documents/         # upload handler, storage, status tracking
    │   │   ├── extraction/        # LLM structured field extraction
    │   │   ├── embeddings/        # chunking, embedding calls, pgvector persistence + query
    │   │   ├── qa/                # RAG query handler (retrieve + synthesize + cite)
    │   │   └── httpserver/        # chi router, middleware, CORS
    │   ├── migrations/
    │   ├── go.mod
    │   └── render.yaml (or Dockerfile)
    ├── frontend/
    │   ├── src/
    │   │   ├── pages/             # Upload, Review, Table, Ask
    │   │   ├── api/                # typed API client
    │   │   └── components/
    │   ├── package.json
    │   └── vite.config.ts
    └── docs/
        ├── brainstorms/
        └── plans/

---

## High-Level Technical Design

> *This illustrates the intended approach and is directional guidance for review, not implementation specification. The implementing agent should treat it as context, not code to reproduce.*

```mermaid
sequenceDiagram
    participant U as User (browser)
    participant API as Go API (chi)
    participant DB as Supabase Postgres (+pgvector)
    participant LLM as OpenAI

    U->>API: POST /documents (multipart file)
    API->>API: MaxBytesReader cap, extract text (PDF/DOCX/TXT)
    API->>DB: insert document (status=processing)
    API->>LLM: Structured Outputs call (extract fields)
    LLM-->>API: JSON fields (schema-constrained)
    API->>API: chunk extracted text
    API->>LLM: batched embeddings call (all chunks, one request)
    LLM-->>API: embedding vectors
    API->>DB: insert fields (JSONB) + chunks (vector column)
    API->>DB: update document status=ready (only after fields AND chunks both persisted)
    API-->>U: 201 with document + proposed fields

    Note over U,API: Natural-language Q&A
    U->>API: POST /query {question}
    API->>LLM: embed question
    API->>DB: SELECT ... ORDER BY embedding <=> $1 LIMIT k
    DB-->>API: top-k chunks + distances
    alt zero rows returned
        API-->>U: "no relevant documents found"
    else closest distance above threshold
        API-->>U: "no relevant documents found"
    else grounding check fails
        API-->>U: "no relevant documents found"
    else
        API->>LLM: synthesize answer from retrieved chunks + question
        LLM-->>API: answer text
        API-->>U: answer + cited document IDs
    end
```

---

## Implementation Units

- U1. **Backend scaffold, schema & Supabase setup**

**Goal:** Stand up the Go module, chi router skeleton, Supabase Postgres connection, and the core schema (documents, fields, chunks with a `vector` column).

**Requirements:** R1-R16 (foundation for all)

**Dependencies:** None

**Files:**
- Create: `backend/go.mod`, `backend/cmd/api/main.go`, `backend/internal/config/config.go`, `backend/internal/db/pool.go`, `backend/internal/httpserver/router.go`
- Create: `backend/migrations/0001_init.sql`
- Test: `backend/internal/db/pool_test.go`

**Approach:**
- `documents` table: id, filename, status (`processing`/`ready`/`failed`), error_message, raw_text, fields (JSONB), created_at — see Key Technical Decisions for why fields live as JSONB on this table rather than a separate `document_fields` table
- `chunks` table: id, document_id (FK), content, embedding `vector(1536)`, chunk_index
- `CREATE EXTENSION IF NOT EXISTS vector;` in the first migration
- Register pgvector type via `pgxvec.RegisterTypes` as an `AfterConnect` hook on the pgxpool config

**Patterns to follow:** pgvector-go + pgx adapter pattern from research (Context & Research above)

**Test scenarios:**
- Happy path: pool connects successfully against a test Postgres instance with the vector extension enabled
- Error path: pool creation fails clearly (not silently) when connection env vars are missing/invalid
- Integration: running the migration twice is idempotent (no error on second run)

**Verification:**
- `go run ./cmd/api` starts an HTTP server and connects to the DB without error
- Schema exists in the target Postgres instance with the `vector` extension enabled

---

- U2. **Document upload & text extraction**

**Goal:** Accept a file upload, validate/cap its size, extract plain text per file type, and persist the document row with `status=processing` before handing off to extraction.

**Requirements:** R1, R2, R4 · Covers F1 (steps 1-2)

**Dependencies:** U1

**Files:**
- Create: `backend/internal/documents/handler.go`, `backend/internal/documents/extract.go`, `backend/internal/documents/store.go`
- Test: `backend/internal/documents/extract_test.go`, `backend/internal/documents/handler_test.go`

**Approach:**
- `http.MaxBytesReader` wraps the request body at 20-25MB before `ParseMultipartForm`
- Extension/MIME validated server-side against an allowlist (PDF, DOCX, TXT)
- Per-type extraction: `ledongthuc/pdf` for PDF, `lu4p/cat` for DOCX, direct read for TXT
- DOCX extraction enforces a cap on total extracted character count (see Key Technical Decisions) to prevent a crafted small DOCX from decompressing into an unbounded amount of text
- On extraction failure, document row is still created with `status=failed` and a stored error message (not silently dropped) — this is what AE1 verifies

**Test scenarios:**
- Happy path: valid PDF upload → text extracted, document row created with extracted raw_text
- Happy path: valid DOCX and TXT uploads extract correctly
- Edge case: file at exactly the size cap succeeds; file over the cap is rejected with a clear error before parsing
- Error path (Covers AE1): corrupted/unreadable PDF → document row created with `status=failed` and a visible error message, not a blank/missing row
- Error path: disallowed file type (e.g., `.exe`) rejected before extraction is attempted
- Error path: a small DOCX crafted to decompress past the extracted-character cap → extraction fails cleanly with `status=failed`, not an unbounded memory allocation

**Verification:**
- Uploading each supported file type produces a document row with non-empty `raw_text`
- Uploading a corrupted file produces a `failed`-status row with an error message the frontend can render

---

- U3. **LLM structured field extraction + review/edit API**

**Goal:** Send extracted text to the LLM for schema-constrained field extraction, persist proposed fields, and expose endpoints to view and correct them.

**Requirements:** R3, R5, R6 · Covers F1 (step 3), F2

**Dependencies:** U2

**Files:**
- Create: `backend/internal/extraction/client.go`, `backend/internal/extraction/schema.go`
- Modify: `backend/internal/documents/handler.go` (GET/PATCH fields endpoints; invoke `extraction.Client` synchronously from the upload handler's pipeline sequence, after text extraction and before the embedding stage — see Key Technical Decisions on pipeline orchestration)
- Test: `backend/internal/extraction/client_test.go`, `backend/internal/documents/handler_test.go`

**Approach:**
- OpenAI Structured Outputs call (`response_format: json_schema`, `strict: true`) against a schema describing flat key-value field extraction
- Check for a `refusal` field before parsing the response; on refusal or API error, mark `status=failed` with the reason and stop the pipeline (U4 does not run for a failed document)
- On success, persist proposed fields to the document's JSONB column and return control to the handler for the next pipeline stage (U4) — U3 does **not** set `status=ready` itself; the handler sets it only after U4 also succeeds (see Key Technical Decisions)
- `PATCH /documents/{id}/fields` overwrites the JSONB fields with user-corrected values — this is the value read everywhere downstream (table, filters, Q&A context), per origin R6
- `POST /documents/{id}/retry` re-invokes this extraction step (and U4's embedding step) against the document's stored `raw_text`, for documents in `status=failed` or a stuck `status=processing`

**Test scenarios:**
- Happy path: extraction call returns valid JSON matching the schema → fields persisted; status remains `processing` until U4's embedding stage also succeeds
- Error path (Covers AE1): LLM call fails or returns a refusal → document status=failed, error message stored and returned to the client
- Happy path (Covers AE3): user PATCHes a field value → subsequent GET reflects the corrected value, not the original LLM proposal
- Edge case: extraction returns an empty field set (e.g., near-blank document) → document still reaches `status=ready` (once U4 also succeeds) with an empty fields object, not treated as a failure
- Happy path: `POST /documents/{id}/retry` on a `status=failed` document re-runs extraction against the stored `raw_text` and can reach `status=ready` without requiring re-upload

**Verification:**
- A sample document produces a plausible set of extracted fields end-to-end
- Editing a field via PATCH is reflected in a subsequent GET
- A document does not reach `status=ready` until both field extraction and embedding (U4) have succeeded

---

- U4. **Chunking & embedding pipeline (pgvector ingest)**

**Goal:** Split extracted text into chunks, embed each chunk, and persist them into the `chunks` table for later retrieval.

**Requirements:** R10 (retrieval foundation) · Covers F1 (step 3, parallel to field extraction), F4 (retrieval prerequisite)

**Dependencies:** U2

**Files:**
- Create: `backend/internal/embeddings/chunk.go`, `backend/internal/embeddings/client.go`, `backend/internal/embeddings/store.go`
- Modify: `backend/internal/documents/handler.go` (invoke the embeddings pipeline synchronously after U3's field extraction succeeds; on success, set `status=ready`; on any failure in this stage, set `status=failed` with the error — this is the handler's final pipeline step, see Key Technical Decisions)
- Test: `backend/internal/embeddings/chunk_test.go`, `backend/internal/embeddings/store_test.go`

**Approach:**
- Chunk raw text (initial size/overlap per Open Questions: ~500 tokens / ~50 overlap, tunable during implementation)
- Call the OpenAI embeddings API once per document with a batched array of chunk inputs (`text-embedding-3-small`), not one call per chunk — see Key Technical Decisions; fall back to fixed-size batch groups only if a single document's chunk count is unusually large
- Persist each chunk + its `pgvector.NewVector(embedding)` into the `chunks` table via the pgx adapter
- If chunking produces zero chunks, the embeddings API call fails, or any returned embedding has an unexpected vector dimension, do not insert partial chunks — mark the document `status=failed` with the error and stop (this is the failure path the handler's orchestration in Files above reports)
- `POST /documents/{id}/retry` (introduced in U3) re-invokes this stage against the document's stored `raw_text` for `status=failed` or stuck `status=processing` documents

**Test scenarios:**
- Happy path: a multi-paragraph document produces multiple stored chunks, each with a non-empty embedding, via a single batched embeddings call
- Edge case: a very short document (below one chunk's target size) still produces exactly one chunk, not zero
- Error path: the embeddings API call fails → document `status=failed` with an error message, no partial chunks persisted
- Error path: an embedding is returned with the wrong vector dimension → document `status=failed`, not a silent DB insert error
- Integration: chunks inserted for a document are retrievable via a similarity query against a known-similar test vector (proves the embedding round-trip works, not just that insert succeeded)
- Integration: a document only reaches `status=ready` after this stage succeeds, not after U3 alone

**Verification:**
- After ingesting a test document, `SELECT count(*) FROM chunks WHERE document_id = ...` returns the expected chunk count with populated embeddings
- A document's `status` becomes `ready` only once chunks exist for it

---

- U5. **Structured browse & filter API + table view**

**Goal:** List all documents with their structured fields, support filtering/sorting by field values, and render this as a table in the frontend.

**Requirements:** R7, R8 · Covers F3

**Dependencies:** U3

**Files:**
- Create: `backend/internal/documents/list.go`
- Modify: `backend/internal/documents/handler.go` (GET /documents list endpoint with query params)
- Test: `backend/internal/documents/list_test.go`

**Approach:**
- `GET /documents` returns all documents with their fields (JSONB) and status
- Filtering/sorting via query params, matched against JSONB field values server-side (simplest approach given the flat key-value schema; avoids needing a separate search index for this at demo scale)

**Test scenarios:**
- Happy path: listing returns all documents including their current (possibly corrected) field values
- Happy path: filtering by a field value returns only matching documents
- Edge case: a document with `status=failed` still appears in the list (with its error state visible), not silently excluded

**Verification:**
- Uploading several documents with distinct field values and filtering by one of those values returns exactly the matching subset

---

- U6. **Natural-language Q&A (RAG) endpoint with citations**

**Goal:** Accept a natural-language question, retrieve relevant chunks via pgvector similarity search, synthesize an answer, and return it with source document citations — or explicitly report no relevant documents.

**Requirements:** R9, R10, R11, R12 · Covers F4, AE2, AE4

**Dependencies:** U4

**Files:**
- Create: `backend/internal/qa/handler.go`, `backend/internal/qa/retrieve.go`, `backend/internal/qa/synthesize.go`
- Test: `backend/internal/qa/retrieve_test.go`, `backend/internal/qa/handler_test.go`

**Approach:**
- Embed the incoming question (same embedding model as ingest)
- `SELECT ... ORDER BY embedding <=> $1 LIMIT k` against `chunks` (cosine distance)
- If the query returns zero rows (e.g., an empty corpus), short-circuit directly to the "no relevant documents found" response (R12) — there is no closest-chunk distance to compare in this case, so this check runs before the threshold comparison below, not as part of it
- If the corpus is non-empty but the closest chunk's distance exceeds the configured threshold, return the "no relevant documents found" response directly (R12) without an LLM synthesis call
- If the threshold passes, run a lightweight LLM grounding check confirming the retrieved chunk(s) actually support the question before proceeding — a distance threshold alone can be fooled at small-corpus scale (see Key Technical Decisions); if the grounding check fails, still return "no relevant documents found"
- Otherwise, pass retrieved chunks + question to the LLM to synthesize an answer; track which document IDs the retrieved chunks belong to and return them as citations (R11)

**Test scenarios:**
- Happy path (Covers AE4): a question answerable by exactly one uploaded document returns an answer citing only that document
- Happy path (Covers R9, R10): a question answerable across multiple documents returns an answer citing all contributing documents
- Error/edge path (Covers AE2, R12): a question unrelated to any uploaded document, but whose embedding still lands within the distance threshold of an irrelevant chunk, is caught by the grounding check and returns "no relevant information found" rather than a fabricated answer
- Edge case: empty document corpus (no uploads yet) → the zero-rows short-circuit returns the same "no relevant documents" response directly, without attempting a distance comparison

**Verification:**
- With a small fixed set of test documents, a targeted question returns the expected citation(s)
- An out-of-domain question against the same corpus returns the explicit no-match response

---

- U7. **React frontend scaffold + Upload & Review pages**

**Goal:** Stand up the Vite/React/TypeScript app shell and shared API client, and build the Upload and Review pages.

**Requirements:** R1, R2, R4, R5, R6 · Covers F1, F2

**Dependencies:** U2, U3

**Files:**
- Create: `frontend/package.json`, `frontend/vite.config.ts`, `frontend/src/main.tsx`, `frontend/src/App.tsx`
- Create: `frontend/src/api/client.ts`
- Create: `frontend/src/pages/Upload.tsx`, `frontend/src/pages/Review.tsx`
- Test: `frontend/src/pages/Upload.test.tsx`, `frontend/src/pages/Review.test.tsx`

**Approach:**
- Vite + React + TypeScript SPA; `api/client.ts` centralizes fetch calls and the deployed API base URL — this client is shared by U9's pages
- App-level routing includes a per-document Review route (e.g. `/documents/:id`), reached from a Table row (U9) or from an Ask-page citation link (U9)
- Upload page: file picker → POST /documents → shows extraction status (processing/ready/failed) per AE1; a document still `processing` beyond a short threshold on reload shows a distinct "taking longer than expected" state with a retry action, not an indefinite spinner
- Review page renders per document status: `processing` shows a non-editable pending state (with a retry action if stuck); `failed` shows the stored `error_message` with no editable fields and a retry action (`POST /documents/{id}/retry`, see U3/U4 Key Technical Decisions); `ready` shows the proposed fields, editable, PATCHed on save
- Component tests via Vitest + React Testing Library (shares Vite's config/transform pipeline — see Key Technical Decisions)

**Test scenarios:**
- Happy path: uploading a file shows a processing state, then transitions to showing extracted fields once ready
- Error path (Covers AE1): a failed extraction is visibly shown as failed with its error message, not blank
- Happy path: retrying a failed or stuck document via the retry action transitions it toward ready without requiring re-upload
- Happy path (Covers AE3): editing a field on the Review page and saving persists the correction
- Edge case: a document stuck in `processing` past the threshold shows the "taking longer than expected" state with a retry action

**Verification:**
- Manual walkthrough of upload → review → correction against a locally running backend succeeds without console errors
- A stuck or failed document is recoverable from the UI without re-uploading the file

---

- U9. **React frontend — Table & Ask pages**

**Goal:** Build the filterable document table and the natural-language Q&A page, completing the four user-facing flows.

**Requirements:** R7, R8, R9, R11 · Covers F3, F4

**Dependencies:** U5, U6, U7 (shared app shell and API client)

**Files:**
- Create: `frontend/src/pages/Table.tsx`, `frontend/src/pages/Ask.tsx`
- Test: `frontend/src/pages/Table.test.tsx`, `frontend/src/pages/Ask.test.tsx`

**Approach:**
- Table page: filterable/sortable table of all documents' fields, including `status=failed` documents with their error state visible (not excluded); rows link to the per-document Review view (U7)
- Table page empty states: zero documents shows a message directing the user to the Upload page; a filter matching zero rows shows a distinct "no matches" state rather than reusing the same empty-corpus copy
- Ask page: NL question input, renders an answer with citations; each citation is a clickable link that navigates to the cited document's Review view (U7's route), not a static label
- Ask page shows the explicit "no relevant information found" response (R12/AE2) as a distinct state from a loading spinner

**Test scenarios:**
- Happy path (Covers AE3): table lists uploaded documents including corrected field values, and filtering by a field value narrows the list
- Edge case: table with zero documents shows the upload-prompt empty state; a filter matching nothing shows the no-matches state
- Happy path (Covers AE4): submitting a question renders an answer with a clickable citation that navigates to the cited document's Review view
- Edge case (Covers AE2): submitting a question with no relevant documents shows the explicit "no relevant information" message, not a spinner that never resolves

**Verification:**
- Manual walkthrough of browse/filter and ask flows against a locally running backend succeeds without console errors
- CORS is correctly configured so the built static frontend can call the deployed API

---

- U8. **Deployment & hosting wiring**

**Goal:** Deploy all three components to their free-tier hosts and verify the end-to-end system works from public URLs.

**Requirements:** R13, R14, R15, R16

**Dependencies:** U1-U7, U9

**Files:**
- Create: `backend/render.yaml` (or equivalent Render service config)
- Create: `frontend/.env.production` (API base URL) or Vercel/Netlify environment config
- Create: deployment notes (README section) covering Supabase wake / Render cold-start behavior

**Approach:**
- Supabase project: enable `pgvector` extension, run migrations (no file-storage bucket — original files are not persisted, see Scope Boundaries)
- Render: deploy the Go API as a free web service, set environment variables (DB connection string, OpenAI API key, allowed CORS origin — explicit frontend origin, never `*`)
- Vercel/Netlify: deploy the Vite build, pointed at the Render API URL
- Document the operational gotchas from Key Technical Decisions: Supabase pauses after 7 days idle (wake before demo), Render cold-starts after 15 min idle (~30-60s first request)

**Test scenarios:**
- Test expectation: none — deployment configuration, not application behavior; verified operationally below

**Verification:**
- Public frontend URL loads and successfully completes all four flows (upload, review, browse/filter, ask) against the deployed API and DB
- A cold request against an idled Render service succeeds after the expected delay (not a hard failure)

---

## System-Wide Impact

- **Interaction graph:** Upload triggers a single synchronous pipeline (extract text → LLM field extraction → chunk/embed) within U2-U4; no other entry points feed the pipeline.
- **Error propagation:** Any pipeline stage failure sets `status=failed` with a stored error message on the document row (U1 schema, U2/U3 handlers) — errors are visible data, not silent drops or unhandled 500s.
- **State lifecycle risks:** A document can be left in `status=processing` if the request handler crashes mid-pipeline before the final status update — a real risk during a live evaluation (e.g., an OpenAI timeout mid-pipeline), and the first flow (upload) an evaluator exercises. Mitigated by the `POST /documents/{id}/retry` endpoint (Key Technical Decisions) and U7's "taking longer than expected" UI state with a retry action — a stuck document is recoverable, not a dead end.
- **Integration coverage:** U4's embedding round-trip test and U6's retrieval tests are the integration-level checks that prove chunks are both stored and retrievable correctly — unit tests on chunking or embedding calls alone would not catch a mismatched vector dimension or a broken similarity query.
- **Unchanged invariants:** None — greenfield project, no existing behavior to preserve.

---

## Risks & Dependencies

| Risk | Mitigation |
|------|------------|
| RAG answers could be plausible-sounding but wrong despite citations | Citations let the evaluator verify the answer against the source directly (R11); AE2/R12 explicitly guard the no-match case |
| Supabase free project pauses after 7 days idle — app appears broken at demo time | Documented wake step in U8; ping the project shortly before evaluation |
| Render free web service cold-starts after 15 min idle (~30-60s) | Documented in U8; pre-warm with a request before the evaluator opens the link, or accept the visible delay as expected behavior |
| Synchronous ingest pipeline makes upload latency proportional to LLM API round-trips | 20-25MB file cap keeps documents small; acceptable trade-off given "dozens of documents" scale and no queue infra |
| OpenAI API rate limits or transient errors during a live demo | Applies to ingest (U3/U4) AND Q&A (U6) — both depend on the same provider. U2-U4 surface ingest failures visibly with a `POST /documents/{id}/retry` action rather than hanging; U6 surfaces a clear error on Q&A failure. This mitigates transient errors; it does not help during a sustained OpenAI outage or hard rate-limit, which would affect ingest and Q&A simultaneously for the rest of the evaluation window — no cross-provider fallback is in scope (see Scope Boundaries) |

---

## Sources & References

- **Origin document:** [docs/brainstorms/2026-08-03-document-to-structured-data-requirements.md](../brainstorms/2026-08-03-document-to-structured-data-requirements.md)
- pgvector-go: https://github.com/pgvector/pgvector-go
- OpenAI Structured Outputs: https://openai.com/index/introducing-structured-outputs-in-the-api/
- Go multipart upload gotchas: https://github.com/golang/go/issues/53109
