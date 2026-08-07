import { useCallback, useEffect, useRef, useState } from "react";
import type { DragEvent } from "react";
import { Link } from "react-router-dom";
import { uploadDocument, retryDocument, listDocuments } from "../api/client";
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

/** How often we refresh the Recent uploads list while anything in it is
 * still "processing". Polling this one list is now the only completion
 * signal on this page -- there is no separate single-document panel to
 * duplicate it (that duplication was the actual complaint: uploading used
 * to show a full status panel that repeated exactly what the list below it
 * already showed). */
const POLL_INTERVAL_MS = 2_000;

/** How long a document may sit in "processing" before its card offers a
 * manual Retry action instead of just a spinner. Generous (3 minutes)
 * because polling is expected to organically pick up completion whenever
 * the LLM pipeline finishes -- this only covers the genuinely-stuck case.
 * Measured from the document's own created_at, not from when polling
 * started, so it stays correct even across a page refresh. */
const STUCK_THRESHOLD_MS = 180_000;

const ACCEPTED_EXTENSIONS = ".pdf,.doc,.docx,.txt";

/** How many of the most recently uploaded documents to show. */
const RECENT_LIMIT = 5;

/** How long the just-uploaded card keeps its highlight ring. */
const HIGHLIGHT_MS = 4_000;

type UploadPhase = "idle" | "uploading" | "upload-error";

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

function isStuck(doc: Document): boolean {
  if (doc.status !== "processing") return false;
  const startedAt = new Date(doc.created_at).getTime();
  if (Number.isNaN(startedAt)) return false;
  return Date.now() - startedAt >= STUCK_THRESHOLD_MS;
}

export default function Upload() {
  const { showToast } = useToast();

  const [dragActive, setDragActive] = useState(false);
  const [phase, setPhase] = useState<UploadPhase>("idle");
  const [uploadingName, setUploadingName] = useState<string | null>(null);
  const [uploadError, setUploadError] = useState<string | null>(null);

  const [recentDocs, setRecentDocs] = useState<Document[]>([]);
  const [recentLoaded, setRecentLoaded] = useState(false);
  const [highlightId, setHighlightId] = useState<number | null>(null);
  const [retryingId, setRetryingId] = useState<number | null>(null);
  const highlightTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  const loadRecent = useCallback(async () => {
    try {
      const result = await listDocuments({ sort: "-created_at" });
      setRecentDocs(result.documents.slice(0, RECENT_LIMIT));
    } catch (err) {
      // Leave whatever recent list we already had in place, but this is a
      // one-shot call (mount + post-upload refresh, not the 2s poll tick
      // below) so a toast here is meaningful, not spammy.
      showToast(err instanceof Error ? err.message : "Failed to load recent uploads", "error");
    } finally {
      setRecentLoaded(true);
    }
  }, [showToast]);

  useEffect(() => {
    loadRecent();
  }, [loadRecent]);

  useEffect(() => {
    return () => {
      if (highlightTimerRef.current) clearTimeout(highlightTimerRef.current);
    };
  }, []);

  // Poll the recent list every 2s while anything visible is still
  // "processing", so status changes (ready/failed) show up without a manual
  // refresh. Dependency is a derived id:status key rather than the array
  // itself, so the interval is only torn down/rearmed when a status
  // actually changes, not on every tick.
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
    if (phase === "uploading") return;
    const dropped = e.dataTransfer.files?.[0];
    if (dropped) handleFile(dropped);
  }

  async function handleFile(selected: File) {
    setPhase("uploading");
    setUploadingName(selected.name);
    setUploadError(null);

    try {
      const doc = await uploadDocument(selected);
      setPhase("idle");
      setUploadingName(null);
      showToast("Upload received — processing now", "success");

      setHighlightId(doc.id);
      if (highlightTimerRef.current) clearTimeout(highlightTimerRef.current);
      highlightTimerRef.current = setTimeout(() => setHighlightId(null), HIGHLIGHT_MS);

      // Refresh the recent list right away so the new upload shows up
      // without waiting for its own poll cycle.
      await loadRecent();
    } catch (err) {
      const message = err instanceof Error ? err.message : "Upload failed";
      setPhase("upload-error");
      setUploadingName(null);
      setUploadError(message);
      showToast(message, "error");
    }
  }

  async function handleRetry(id: number) {
    setRetryingId(id);
    try {
      await retryDocument(id);
      await loadRecent();
      showToast("Retrying extraction", "info");
    } catch (err) {
      showToast(err instanceof Error ? err.message : "Retry failed", "error");
    } finally {
      setRetryingId(null);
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

      <label
        className={`dropzone${dragActive ? " drag-active" : ""}${
          phase === "uploading" ? " dropzone-busy" : ""
        }`}
        onDragOver={handleDragOver}
        onDragLeave={handleDragLeave}
        onDrop={handleDrop}
      >
        <input
          type="file"
          accept={ACCEPTED_EXTENSIONS}
          aria-label="Choose file"
          disabled={phase === "uploading"}
          onChange={(e) => {
            const selected = e.target.files?.[0];
            e.target.value = "";
            if (selected) handleFile(selected);
          }}
        />
        {phase === "uploading" ? (
          <>
            <span className="pipeline-spinner" />
            <span className="dropzone-title" role="status">
              Uploading {uploadingName}…
            </span>
          </>
        ) : (
          <>
            <UploadCloudIcon size={40} className="dropzone-icon" />
            <span className="dropzone-title">Drop a document here, or click to browse</span>
            <span className="dropzone-hint">PDF, DOC, DOCX, or TXT — upload starts right away</span>
          </>
        )}
      </label>

      {phase === "upload-error" && (
        <div className="panel error-box fade-in">
          <AlertCircleIcon size={18} />
          <p>{uploadError}</p>
        </div>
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
            {recentDocs.map((doc) => {
              const stuck = isStuck(doc);
              return (
                <div
                  key={doc.id}
                  className={`doc-card${doc.id === highlightId ? " doc-card--new pop-in" : ""}`}
                >
                  <Link to={`/documents/${doc.id}`} className="doc-card-link-area">
                    <FileIcon size={22} className="doc-card-icon" />
                    <span className="doc-card-name">{doc.filename}</span>
                    <span className="doc-card-meta">{formatRelativeTime(doc.created_at)}</span>
                  </Link>
                  <div className="doc-card-footer">
                    <span className={`status-badge status-${doc.status}`}>
                      {doc.status === "processing" && !stuck && <span className="pipeline-spinner" />}
                      {doc.status === "ready" && <CheckCircleIcon size={12} />}
                      {(doc.status === "failed" || stuck) && <AlertCircleIcon size={12} />}
                      {stuck ? "taking a while" : doc.status}
                    </span>
                    {(doc.status === "failed" || stuck) && (
                      <button
                        type="button"
                        className="btn-sm"
                        onClick={() => handleRetry(doc.id)}
                        disabled={retryingId === doc.id}
                      >
                        <RefreshIcon size={13} />
                        {retryingId === doc.id ? "Retrying…" : "Retry"}
                      </button>
                    )}
                  </div>
                  {doc.status === "failed" && doc.error_message && (
                    <p className="doc-card-error">{doc.error_message}</p>
                  )}
                </div>
              );
            })}
          </div>
        )}
      </section>
    </section>
  );
}
