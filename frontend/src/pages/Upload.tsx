import { useCallback, useEffect, useState } from "react";
import type { DragEvent, FormEvent } from "react";
import { Link } from "react-router-dom";
import { uploadDocument, retryDocument, getDocumentFields, listDocuments } from "../api/client";
import type { Document } from "../api/client";
import { useToast } from "../components/Toast";
import {
  UploadCloudIcon,
  FolderIcon,
  FileIcon,
  CheckCircleIcon,
  AlertCircleIcon,
  RefreshIcon,
} from "../components/Icons";

/** How often we poll GET /documents/{id}/fields while a document is
 * "processing". Polling is the primary mechanism for detecting completion
 * now that uploads/retries return immediately -- the backend runs
 * extraction+embedding asynchronously after the response. Also reused below
 * for refreshing the "Recent uploads" list while any visible item there is
 * still processing. */
const POLL_INTERVAL_MS = 2_000;

/** How long a document may sit in "processing" before we offer a manual
 * Retry escape hatch. This is generous (3 minutes) because polling is
 * expected to organically pick up completion whenever the LLM pipeline
 * finishes -- this threshold only covers the genuinely-stuck case. */
const STUCK_THRESHOLD_MS = 180_000;

const ACCEPTED_EXTENSIONS = ".pdf,.doc,.docx,.txt";

/** How many of the most recently uploaded documents to show in the "Recent
 * uploads" dashboard section below the dropzone. */
const RECENT_LIMIT = 5;

type Phase = "idle" | "uploading" | "done" | "upload-error";

/** Friendly, short relative timestamp for a document card ("Just now", "5m
 * ago", "3h ago", "2d ago"), falling back to a plain date once it's more
 * than a week old. */
function formatRelativeTime(iso: string): string {
  const then = new Date(iso).getTime();
  if (Number.isNaN(then)) return "";
  const diffSec = Math.round((Date.now() - then) / 1000);

  if (diffSec < 60) return "Just now";
  const diffMin = Math.round(diffSec / 60);
  if (diffMin < 60) return `${diffMin}m ago`;
  const diffHour = Math.round(diffMin / 60);
  if (diffHour < 24) return `${diffHour}h ago`;
  const diffDay = Math.round(diffHour / 24);
  if (diffDay < 7) return `${diffDay}d ago`;
  return new Date(iso).toLocaleDateString();
}

export default function Upload() {
  const { showToast } = useToast();

  const [file, setFile] = useState<File | null>(null);
  const [dragActive, setDragActive] = useState(false);
  const [phase, setPhase] = useState<Phase>("idle");
  const [document, setDocument] = useState<Document | null>(null);
  const [uploadError, setUploadError] = useState<string | null>(null);
  const [stuck, setStuck] = useState(false);
  const [retrying, setRetrying] = useState(false);
  const [retryError, setRetryError] = useState<string | null>(null);
  // Bumped on every manual retry so the poll effect below tears down and
  // re-arms even when the document's id/status haven't changed (e.g.
  // retrying a document that's still reported as "processing").
  const [pollGeneration, setPollGeneration] = useState(0);

  // "Recent uploads" dashboard list -- the last few documents uploaded,
  // independent of whatever the single-document panel above is doing.
  const [recentDocs, setRecentDocs] = useState<Document[]>([]);
  const [recentLoaded, setRecentLoaded] = useState(false);

  const loadRecent = useCallback(async () => {
    try {
      const result = await listDocuments({ sort: "-created_at" });
      setRecentDocs(result.documents.slice(0, RECENT_LIMIT));
    } catch {
      // A transient failure here shouldn't block the rest of the page --
      // just leave whatever recent list we already had in place.
    } finally {
      setRecentLoaded(true);
    }
  }, []);

  // Initial fetch of the recent uploads list on mount.
  useEffect(() => {
    loadRecent();
  }, [loadRecent]);

  // Poll the recent uploads list every 2s while any visible item there is
  // still "processing", so status changes (ready/failed) show up without a
  // manual refresh. Reuses the same interval + cleanup + cancelled-flag
  // pattern as the single-document poll below, just applied to a list
  // refresh instead of a single GET. The dependency is a derived
  // id:status key (not the array itself) so the interval is only torn down
  // and rearmed when a status actually changes -- not on every tick.
  const recentStatusKey = recentDocs.map((d) => `${d.id}:${d.status}`).join(",");
  useEffect(() => {
    const hasProcessing = recentDocs.some((d) => d.status === "processing");
    if (!hasProcessing) return;

    let cancelled = false;
    const intervalId = setInterval(async () => {
      try {
        const result = await listDocuments({ sort: "-created_at" });
        if (cancelled) return;
        setRecentDocs(result.documents.slice(0, RECENT_LIMIT));
      } catch {
        // Transient network hiccup -- keep polling, the next tick will retry.
      }
    }, POLL_INTERVAL_MS);

    return () => {
      cancelled = true;
      clearInterval(intervalId);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [recentStatusKey]);

  // Poll GET /documents/{id}/fields while the document is processing, until
  // it reaches "ready" or "failed". Cleans up on unmount and whenever a new
  // poll sequence starts (dependency change below tears down the previous
  // interval before this effect re-runs). The `cancelled` flag additionally
  // guards every setState inside the interval callback so an in-flight
  // request that resolves after teardown (including React 19 StrictMode's
  // dev-mode double-invoke) is a no-op instead of a leak.
  useEffect(() => {
    if (!document || document.status !== "processing") return;

    let cancelled = false;
    const docId = document.id;
    const startedAt = Date.now();
    setStuck(false);

    const intervalId = setInterval(async () => {
      try {
        const result = await getDocumentFields(docId);
        if (cancelled) return;
        setDocument((prev) =>
          prev && prev.id === docId
            ? {
                ...prev,
                status: result.status,
                fields: result.fields,
                error_message: result.error_message,
              }
            : prev,
        );
        if (result.status === "processing") {
          if (Date.now() - startedAt >= STUCK_THRESHOLD_MS && !cancelled) {
            setStuck(true);
          }
        }
      } catch {
        // Transient network hiccup -- keep polling, the next tick will retry.
      }
    }, POLL_INTERVAL_MS);

    return () => {
      cancelled = true;
      clearInterval(intervalId);
    };
  }, [document?.id, document?.status, pollGeneration]);

  function handleDragOver(e: DragEvent<HTMLLabelElement>) {
    e.preventDefault();
    setDragActive(true);
  }

  function handleDragLeave(e: DragEvent<HTMLLabelElement>) {
    e.preventDefault();
    setDragActive(false);
  }

  function handleDrop(e: DragEvent<HTMLLabelElement>) {
    e.preventDefault();
    setDragActive(false);
    const dropped = e.dataTransfer.files?.[0];
    if (dropped) setFile(dropped);
  }

  async function handleSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (!file) return;

    setPhase("uploading");
    setUploadError(null);
    setDocument(null);
    setRetryError(null);
    setStuck(false);

    try {
      const doc = await uploadDocument(file);
      setDocument(doc);
      setPhase("done");
      showToast("Upload received — processing now", "success");
      // Refresh the recent list right away so the new upload shows up
      // without waiting for its own poll cycle.
      loadRecent();
    } catch (err) {
      const message = err instanceof Error ? err.message : "Upload failed";
      setPhase("upload-error");
      setUploadError(message);
      showToast(message, "error");
    }
  }

  async function handleRetry() {
    if (!document) return;
    setRetrying(true);
    setRetryError(null);
    try {
      const updated = await retryDocument(document.id);
      setDocument(updated);
      setStuck(false);
      setPollGeneration((n) => n + 1);
    } catch (err) {
      setRetryError(err instanceof Error ? err.message : "Retry failed");
    } finally {
      setRetrying(false);
    }
  }

  const hasRecentDocs = recentDocs.length > 0;

  return (
    <section>
      <div className="page-intro">
        <h1>Upload a document</h1>
        <p>
          Upload an invoice, receipt, or contract and we&rsquo;ll pull out the structured
          fields automatically.
        </p>
      </div>

      <form onSubmit={handleSubmit}>
        <label
          className={`dropzone${dragActive ? " drag-active" : ""}`}
          onDragOver={handleDragOver}
          onDragLeave={handleDragLeave}
          onDrop={handleDrop}
        >
          <input
            type="file"
            accept={ACCEPTED_EXTENSIONS}
            aria-label="Choose file"
            onChange={(e) => setFile(e.target.files?.[0] ?? null)}
          />
          <UploadCloudIcon size={40} className="dropzone-icon" />
          <span className="dropzone-title">Drop a document here, or click to browse</span>
          <span className="dropzone-hint">PDF, DOC, DOCX, or TXT</span>
          {file && <span className="dropzone-file">{file.name}</span>}
        </label>

        <button
          type="submit"
          className="btn-primary"
          disabled={!file || phase === "uploading"}
        >
          {phase === "uploading" ? "Uploading…" : "Upload"}
        </button>
      </form>

      {phase === "uploading" && (
        <section className="pipeline fade-in">
          <span className="pipeline-spinner" />
          <p className="pipeline-label" role="status">
            Uploading and processing…
          </p>
        </section>
      )}

      {phase === "upload-error" && (
        <div className="panel error-box fade-in">
          <AlertCircleIcon size={18} />
          <p>{uploadError}</p>
        </div>
      )}

      {document && (
        <section className="card fade-in">
          <h2>{document.filename}</h2>
          <p>
            <span className={`status-badge status-${document.status}`}>
              {document.status === "ready" && <CheckCircleIcon size={14} />}
              {document.status === "failed" && <AlertCircleIcon size={14} />}
              {document.status}
            </span>
          </p>

          {document.status === "processing" && !stuck && (
            <div className="pipeline">
              <span className="pipeline-spinner" />
              <p className="pipeline-label" role="status">
                We&rsquo;re reading through it now — this usually takes under a minute.
              </p>
            </div>
          )}

          {document.status === "processing" && stuck && (
            <div className="panel error-box">
              <AlertCircleIcon size={18} />
              <div>
                <p>Taking longer than expected…</p>
                <button onClick={handleRetry} disabled={retrying}>
                  <RefreshIcon size={16} />
                  {retrying ? "Retrying…" : "Retry"}
                </button>
                {retryError && <p>{retryError}</p>}
              </div>
            </div>
          )}

          {document.status === "failed" && (
            <div className="panel error-box">
              <AlertCircleIcon size={18} />
              <div>
                <p>{document.error_message ?? "Extraction failed."}</p>
                <button onClick={handleRetry} disabled={retrying}>
                  <RefreshIcon size={16} />
                  {retrying ? "Retrying…" : "Retry"}
                </button>
                {retryError && <p>{retryError}</p>}
              </div>
            </div>
          )}

          {document.status === "ready" && (
            <div className="fade-in">
              <p>
                <CheckCircleIcon size={16} /> Extraction complete.
              </p>
              {Object.keys(document.fields).length === 0 ? (
                <p className="field-list-empty">
                  No fields were extracted from this document.
                </p>
              ) : (
                <dl className="field-list">
                  {Object.entries(document.fields).map(([key, value]) => (
                    <div key={key}>
                      <dt>{key}</dt>
                      <dd>{value}</dd>
                    </div>
                  ))}
                </dl>
              )}
              <p>
                <Link to={`/documents/${document.id}`}>
                  View / edit extracted fields
                </Link>
              </p>
            </div>
          )}
        </section>
      )}

      <section className="recent-uploads">
        <h2>Recent uploads</h2>

        {recentLoaded && !hasRecentDocs && (
          <div className="empty-state">
            <FolderIcon size={32} className="empty-state-icon" />
            <p>Nothing uploaded yet. Drop a file above to get started.</p>
          </div>
        )}

        {hasRecentDocs && (
          <div className="doc-grid">
            {recentDocs.map((doc) => (
              <Link key={doc.id} to={`/documents/${doc.id}`} className="doc-card">
                <FileIcon size={22} className="doc-card-icon" />
                <span className="doc-card-name">{doc.filename}</span>
                <span className="doc-card-meta">{formatRelativeTime(doc.created_at)}</span>
                <div className="doc-card-footer">
                  <span className={`status-badge status-${doc.status}`}>
                    {doc.status === "ready" && <CheckCircleIcon size={12} />}
                    {doc.status === "failed" && <AlertCircleIcon size={12} />}
                    {doc.status}
                  </span>
                </div>
              </Link>
            ))}
          </div>
        )}
      </section>
    </section>
  );
}
