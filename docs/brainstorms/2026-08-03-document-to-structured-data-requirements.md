---
date: 2026-08-03
topic: document-to-structured-data-system
---

# Document-to-Structured-Data System

## Summary

A web app where a user uploads documents (PDF/Word/text), an LLM auto-extracts structured fields per document (user can review/edit them), and the resulting data is both browsable as a filterable table and queryable via natural-language Q&A with source citations — backed by Postgres + pgvector for storage and semantic retrieval. Go backend, React frontend, deployed on free-tier hosting.

---

## Problem Frame

Organizations accumulate documents — contracts, reports, forms, notes — in formats that aren't queryable: full text, inconsistent structure, no shared schema. Finding a specific fact means opening files one at a time. A system that extracts structured fields on ingest and supports both direct filtering and natural-language questions removes that manual scan.

This specific build is scoped for a full-stack take-home assignment (no written brief from the company; scope self-defined) evaluating full-stack engineering ability, to be built and deployed within a few days. That context drives several boundary decisions below: no auth, small demo scale, and an extraction/retrieval pipeline sized for dozens of documents rather than production volume. The system still needs to behave like a real product end-to-end — upload, extract, correct, browse, and ask questions — not a script.

---

## Key Flows

- F1. Upload & Extract
  - **Trigger:** User uploads a document (PDF, DOCX, or TXT)
  - **Actors:** User
  - **Steps:** File is uploaded and stored; text is extracted from the file; extracted text is sent to an LLM to infer and extract structured fields (key-value pairs); text is chunked and embedded for retrieval; extracted fields and embeddings are persisted.
  - **Outcome:** Document appears in the table with LLM-proposed structured fields, ready for review.
  - **Covered by:** R1, R2, R3, R4, R10

- F2. Review & Correct Extracted Fields
  - **Trigger:** User opens a document's extracted fields after upload
  - **Actors:** User
  - **Steps:** User views proposed fields; edits, adds, or removes field values; saves corrections.
  - **Outcome:** Document's structured fields reflect user corrections; corrected values are what's used in filtering and future answers.
  - **Covered by:** R5, R6

- F3. Browse & Filter
  - **Trigger:** User views the document table
  - **Actors:** User
  - **Steps:** User sees all uploaded documents with their structured fields as columns; user filters/sorts/searches across fields.
  - **Outcome:** User can locate documents matching specific field criteria without opening each one.
  - **Covered by:** R7, R8

- F4. Natural-Language Q&A
  - **Trigger:** User types a question in natural language
  - **Actors:** User
  - **Steps:** Query is embedded; top-matching document chunks are retrieved via pgvector similarity search; retrieved chunks + question are sent to an LLM; LLM synthesizes an answer.
  - **Outcome:** User receives a natural-language answer with citations back to the source document(s) it was drawn from.
  - **Covered by:** R9, R10, R11

---

## Requirements

**Upload & extraction**
- R1. User can upload PDF, DOCX, and TXT files (no OCR/image support).
- R2. On upload, the system extracts plain text from the file.
- R3. The system uses an LLM to infer structured fields (key-value pairs) from the extracted text — no fixed/predefined schema required per document.
- R4. If text extraction or field inference fails for a document, the failure is visible to the user (not a silent no-op).

**Review & correction**
- R5. User can view the LLM-proposed structured fields for any uploaded document.
- R6. User can edit, add, or remove field values for a document; corrected values persist and are used everywhere downstream (table, filters, Q&A context).

**Structured browse & filter**
- R7. User can view all uploaded documents in a table, with structured fields shown as columns.
- R8. User can filter/search/sort the table by field values.

**Natural-language Q&A**
- R9. User can ask a natural-language question and receive an LLM-synthesized answer.
- R10. Answers are grounded in retrieved document content via pgvector semantic similarity search (not the whole corpus stuffed into context).
- R11. Each answer shows which source document(s) it was drawn from (citation).
- R12. If no relevant documents are found for a query, the system says so rather than fabricating an answer.

**Hosting & deployment**
- R13. Frontend deploys to a static hosting free tier (e.g., Vercel, Netlify, or Cloudflare Pages).
- R14. Backend API deploys to a free-tier host (e.g., Render).
- R15. Postgres with pgvector deploys on a free-tier managed provider (e.g., Supabase or Neon).
- R16. No component requires a paid tier to run the demo at small scale (dozens of documents).

---

## Acceptance Examples

- AE1. **Covers R4.** Given a corrupted or unreadable PDF is uploaded, when text extraction fails, the UI shows an explicit error state for that document instead of a blank/silently-missing row.
- AE2. **Covers R9, R12.** Given no uploaded document relates to the user's question, when the user submits the query, the answer explicitly states that no relevant information was found, rather than the LLM inventing a plausible-sounding answer.
- AE3. **Covers R6.** Given a user edits a field value after LLM extraction, when they later filter the table or ask an NL question referencing that field, the corrected value is what's used — not the original LLM-proposed value.
- AE4. **Covers R10, R11.** Given a question that only one uploaded document answers, when the user submits it, the response cites that single document and does not cite unrelated documents purely because they were in the corpus.

---

## Success Criteria

- A reviewer can upload a handful of real documents, see structured fields appear, correct one, filter the table by a field, and ask a natural-language question that gets a correctly cited answer — all without the reviewer needing explanation.
- The deployed app is reachable via a public URL at demo time with no local setup required by the reviewer.
- The system degrades visibly (not silently) when extraction or retrieval fails, rather than presenting blank or wrong data as if it succeeded.
- Downstream planning (ce-plan) can proceed without inventing schema shape, retrieval mechanism, or hosting topology — all are decided here.

---

## Scope Boundaries

### Deferred for later
- OCR / scanned image document support
- User accounts, login, or multi-tenant data isolation
- Nested or repeating field structures (e.g., line items within an invoice)
- Editing/versioning history of field corrections
- Production hardening: rate limiting, retries, monitoring, autoscaling

### Outside this product's identity
- A general-purpose enterprise search/connector platform (à la Onyx/Danswer, which indexes many external systems) — this is a single-upload-surface tool, not a connector hub
- A full AP-automation / workflow-approval product (à la Rossum) — extraction feeds display and Q&A, not a downstream business process
- A dedicated OCR/IDP vendor product (à la Nanonets/Docsumo) — this is a demo-scale full-stack system, not a commercial extraction service

---

## Key Decisions

- **RAG via pgvector over context-stuffing:** Chosen (switching from an initially simpler LLM-context-stuffing approach) to build a more standard retrieval pipeline with headroom past "dozens of documents," and because it's a well-established pattern (see PrivateGPT, Onyx/Danswer) rather than a shortcut. Trade-off accepted: more build risk against the few-day timeline.
- **Supabase over Neon for Postgres+pgvector:** Both support pgvector free; Supabase bundles Postgres, pgvector, and file storage (for the original uploaded documents) in one free-tier service, reducing the number of hosted components versus pairing Neon with a separate file store. Trade-off: Supabase free projects pause after 7 days of inactivity — needs a "wake" ping before evaluation (see Dependencies).
- **Render over Fly.io for the Go API:** Fly.io's free tier was discontinued in 2026 (now requires a credit card after a 7-day trial). Render still offers a genuinely free web service tier, at the cost of a 15-minute idle spin-down and ~30-60s cold start on the next request.
- **Separate FE/BE deploys:** React on a static host, Go API on Render — a more conventional full-stack topology than a single Go-serves-React binary, at the cost of CORS setup and two dashboards to manage.
- **Auto-infer schema + user correction:** No predefined schema per document; the LLM proposes fields, the user corrects them. Chosen because documents are generic/any-type, and because the correction step mirrors a recognized UX pattern (Affinda's "model memory" — user corrections feeding back into extraction) worth citing even though full retraining is out of scope here.
- **Citations included in Q&A responses:** Low-cost addition (track which chunks fed the LLM prompt) that materially raises perceived trustworthiness — matches the "cite your sources" bar set by RAG tools like Onyx/Danswer.

---

## Dependencies / Assumptions

- Requires an LLM API key (e.g., OpenAI, Anthropic, Gemini) for extraction, embedding, and Q&A synthesis — assumed available, with API cost trivial at this scale and paid out of pocket if needed. "Cheap/free" hosting constraint applies to infrastructure, not the LLM API itself.
- Supabase free-tier projects pause after 7 days of inactivity — must be manually "woken" (a request to the project) shortly before any evaluation/demo session, or the app will appear broken.
- Render's free web service spins down after 15 minutes idle; the first request after idle time takes ~30-60s. Worth a heads-up to the evaluator or a pre-warm ping before the demo.
- Assumes "structured fields" means flat key-value pairs per document; deeply nested or repeating structures (tables within documents) are out of scope (see Scope Boundaries).

---

## Outstanding Questions

### Deferred to Planning

- [Affects R3, R9][Technical] Which LLM provider and model to use for extraction, embeddings, and Q&A synthesis (cost, quality, and rate-limit trade-offs).
- [Affects R10][Technical] Chunking strategy for embeddings (chunk size, overlap) given documents are generic and variable in structure.
- [Affects R10][Needs research] Retrieval tuning (top-k value, similarity threshold for "no relevant documents found" in AE2/R12).
- [Affects R4][Technical] Exact PDF/DOCX text-extraction library choice in Go (e.g., ledongthuc/pdf vs unidoc/unipdf; docconv vs lu4p/cat for DOCX).
