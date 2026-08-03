import { useEffect, useState } from "react";
import type { DragEvent, FormEvent } from "react";
import { Link } from "react-router-dom";
import { uploadDocument, retryDocument, getDocumentFields } from "../api/client";
import type { Document } from "../api/client";

/** How often we poll GET /documents/{id}/fields while a document is
 * "processing". Polling is the primary mechanism for detecting completion
 * now that uploads/retries return immediately -- the backend runs
 * extraction+embedding asynchronously after the response. */
const POLL_INTERVAL_MS = 2_000;

/** How long a document may sit in "processing" before we offer a manual
 * Retry escape hatch. This is generous (3 minutes) because polling is
 * expected to organically pick up completion whenever the LLM pipeline
 * finishes -- this threshold only covers the genuinely-stuck case. */
const STUCK_THRESHOLD_MS = 180_000;

const ACCEPTED_EXTENSIONS = ".pdf,.doc,.docx,.txt";

type Phase = "idle" | "uploading" | "done" | "upload-error";

export default function Upload() {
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
    } catch (err) {
      setPhase("upload-error");
      setUploadError(err instanceof Error ? err.message : "Upload failed");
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

  return (
    <section>
      <div className="page-intro">
        <h1>Upload a document</h1>
        <p>
          Upload an invoice, receipt, or contract. We&rsquo;ll extract structured fields
          automatically.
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
          <span className="dropzone-title">Drag and drop a file here, or click to browse</span>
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
          <p className="pipeline-label" role="status">
            Uploading and processing…
          </p>
          <div className="pipeline-track" />
        </section>
      )}

      {phase === "upload-error" && (
        <div className="panel error-box fade-in">
          <p>{uploadError}</p>
        </div>
      )}

      {document && (
        <section className="fade-in">
          <h2>{document.filename}</h2>
          <p>
            <span className={`status-badge status-${document.status}`}>
              {document.status}
            </span>
          </p>

          {document.status === "processing" && !stuck && (
            <div className="pipeline">
              <p className="pipeline-label" role="status">
                Processing — this usually takes under a minute.
              </p>
              <div className="pipeline-track" />
            </div>
          )}

          {document.status === "processing" && stuck && (
            <div className="panel error-box">
              <p>Taking longer than expected…</p>
              <button onClick={handleRetry} disabled={retrying}>
                {retrying ? "Retrying…" : "Retry"}
              </button>
              {retryError && <p>{retryError}</p>}
            </div>
          )}

          {document.status === "failed" && (
            <div className="panel error-box">
              <p>{document.error_message ?? "Extraction failed."}</p>
              <button onClick={handleRetry} disabled={retrying}>
                {retrying ? "Retrying…" : "Retry"}
              </button>
              {retryError && <p>{retryError}</p>}
            </div>
          )}

          {document.status === "ready" && (
            <div className="fade-in">
              <p>Extraction complete.</p>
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
    </section>
  );
}
