# Deployment Runbook

Practical, numbered steps to deploy the three free-tier services (Supabase,
Render, a static frontend host) and wire them together. See
`docs/plans/2026-08-03-001-feat-document-to-structured-data-system-plan.md`
(U8, Key Technical Decisions) for the reasoning behind this shape.

Nothing in this repo does these steps for you — they require accounts and
credentials on Supabase/Render/Vercel-or-Netlify that only you hold.

---

## 1. Supabase (Postgres + pgvector)

1. Create a new project at https://supabase.com/dashboard (free tier).
2. In the SQL Editor, enable the `vector` extension (also done by the
   migration below, but confirming here catches account/plan issues early):
   ```sql
   create extension if not exists vector;
   ```
3. Run `backend/migrations/0001_init.sql` against the project. Either:
   - Paste its contents into the Supabase SQL Editor and run it, or
   - Run it via `psql`:
     ```sh
     psql "$SUPABASE_CONNECTION_STRING" -f backend/migrations/0001_init.sql
     ```
4. Confirm the `documents` and `chunks` tables exist (Table Editor, or
   `\dt` in `psql`).
5. Get the connection string: Project Settings -> Database -> Connection
   string. Use the pooler's **Session mode** string (port 5432 on the
   pooler host, e.g. `...pooler.supabase.com:5432`) — not the direct
   connection (Supabase's direct host is IPv6-only, which Render's free
   tier cannot reach) and not **Transaction mode** (port 6543): pgx caches
   prepared statements per physical backend connection by default, but
   transaction-mode pooling can hand a client a different backend between
   transactions, so a statement prepared in one transaction may not exist
   in the next — intermittent "prepared statement does not exist" errors
   in practice. Session mode dedicates one backend per client connection
   for its lifetime, which avoids this, and this app's connection volume
   (a handful of pooled connections, per the plan's "small, dozens of
   docs" scope) is well within what session mode is fine for. Save this as
   `DATABASE_URL` for step 2.5.

---

## 2. Render (Go API)

1. Push this repo (branch `feat/document-structured-data-system`, or
   `main` once merged) to GitHub if it isn't already.
2. In the Render dashboard, create a new **Blueprint** and point it at this
   repo — it will pick up `backend/render.yaml`. Alternatively, create a
   **Web Service** manually with:
   - Root directory: `backend`
   - Runtime: Go
   - Build command: `go build -o bin/api ./cmd/api`
   - Start command: `./bin/api`
   - Plan: Free
   - Health check path: `/healthz`
3. Set these environment variables in the Render dashboard (never commit
   real values for these — `render.yaml` intentionally leaves them blank):
   - `DATABASE_URL` — the Supabase pooled connection string from step 1.5
   - `GEMINI_API_KEY` — your Gemini API key, generated at
     https://ai.google.dev/gemini-api/docs/api-key
   - `CORS_ORIGIN` — see step 4 below (chicken-and-egg with the frontend URL)
   - `PORT` — optional; Render sets this automatically, and the app
     defaults to `8080` if unset
4. Deploy. Note the assigned URL (`https://<service-name>.onrender.com`) —
   you'll need it for step 3.

---

## 3. Frontend (Vercel or Netlify)

1. Copy `frontend/.env.production.example` to `frontend/.env.production`
   (or set the equivalent variable in your host's dashboard) and fill in
   the Render URL from step 2.4:
   ```
   VITE_API_BASE_URL=https://<service-name>.onrender.com
   ```
2. Deploy `frontend/` as a static site:
   - Root directory: `frontend`
   - Build command: `npm run build`
   - Publish/output directory: `dist`
   - Plan: Free
3. Set `VITE_API_BASE_URL` as an environment variable in the host's project
   settings (Vercel/Netlify) so it's baked into the production build, if
   you didn't commit `.env.production` directly.
4. Deploy. Note the assigned URL (e.g. `https://your-app.vercel.app`).

---

## 4. Close the CORS loop

The backend's `CORS_ORIGIN` and the frontend's deployed URL depend on each
other — there's an unavoidable ordering choice. Pick one:

- **Option A (recommended):** Deploy the frontend first (step 3) to get its
  URL, then set `CORS_ORIGIN` on Render (step 2.3) to that exact URL, then
  redeploy/restart the Render service so it picks up the new env var.
- **Option B:** Deploy the backend first with a placeholder `CORS_ORIGIN`
  (e.g. `https://placeholder.invalid`), deploy the frontend, then come back
  and update `CORS_ORIGIN` on Render to the real frontend URL and redeploy.

Either way, the final state must have `CORS_ORIGIN` set to the frontend's
**exact** origin (scheme + host, no trailing slash, e.g.
`https://your-app.vercel.app`) — the API never allows a wildcard origin
(see `backend/internal/httpserver/router.go`).

After setting it, verify: open the deployed frontend, open browser
devtools, and confirm a request to the API (e.g. loading the document
table) succeeds without a CORS error in the console.

---

## 5. Pre-demo checklist (operational gotchas)

Both free-tier hosts sleep when idle. Do these **before** any demo or
evaluation session, not during it:

- [ ] **Wake Supabase.** Free Supabase projects pause after 7 days of
      inactivity. Open the Supabase dashboard for the project (or run any
      query against it) a few minutes before the demo to confirm it's
      awake. A paused project needs to be manually unpaused from the
      dashboard before it will accept connections again.
- [ ] **Warm up Render.** Free Render web services spin down after 15
      minutes of no traffic, and the next request triggers a cold start
      (~30-60 seconds). About a minute before the demo, hit the health
      endpoint to warm it up:
      ```sh
      curl https://<service-name>.onrender.com/healthz
      ```
      If you skip this, expect the first real request during the demo
      (e.g. the first upload or page load) to hang for up to a minute
      before responding — this is expected behavior, not a failure.
- [ ] **Do a full dry run.** Load the frontend URL and walk through all
      four flows (upload, review, browse/filter, ask) once, end to end,
      shortly before the demo. This both warms up both services and
      confirms the deployed system actually works, not just that the
      services are reachable.
