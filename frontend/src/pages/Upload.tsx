import { useEffect, useRef, useState } from "react";
import type { FormEvent } from "react";
import { Link } from "react-router-dom";
import { uploadDocument, retryDocument } from "../api/client";
import type { Document } from "../api/client";

/** How long a document may sit in "processing" before we treat it as stuck
 * and offer a retry action instead of an indefinite spinner. The plan calls
 * out ~15s as a reasonable short threshold for this demo-scale app. */
const STUCK_THRESHOLD_MS = 15_000;

const ACCEPTED_EXTENSIONS = ".pdf,.doc,.docx,.txt";

type Phase = "idle" | "uploading" | "done" | "upload-error";

export default function Upload() {
  const [file, setFile] = useState<File | null>(null);
  const [phase, setPhase] = useState<Phase>("idle");
  const [document, setDocument] = useState<Document | null>(null);
  const [uploadError, setUploadError] = useState<string | null>(null);
  const [stuck, setStuck] = useState(false);
  const [retrying, setRetrying] = useState(false);
  const [retryError, setRetryError] = useState<string | null>(null);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    return () => {
      if (timerRef.current) clearTimeout(timerRef.current);
    };
  }, []);

  function clearStuckTimer() {
    if (timerRef.current) {
      clearTimeout(timerRef.current);
      timerRef.current = null;
    }
  }

  function armStuckTimer() {
    clearStuckTimer();
    setStuck(false);
    timerRef.current = setTimeout(() => setStuck(true), STUCK_THRESHOLD_MS);
  }

  async function handleSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (!file) return;

    setPhase("uploading");
    setUploadError(null);
    setDocument(null);
    setRetryError(null);
    armStuckTimer();

    try {
      const doc = await uploadDocument(file);
      setDocument(doc);
      setPhase("done");
      if (doc.status === "processing") {
        // Defensive: the backend's ingest pipeline runs synchronously within
        // the upload request today, so a 201 response should already carry
        // status ready/failed. Keeping the stuck-timer armed here covers the
        // documented risk of a document left mid-pipeline (see plan's
        // state-lifecycle risk note) without assuming it can't happen.
        armStuckTimer();
      } else {
        clearStuckTimer();
      }
    } catch (err) {
      clearStuckTimer();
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
      if (updated.status === "processing") {
        armStuckTimer();
      } else {
        clearStuckTimer();
      }
    } catch (err) {
      setRetryError(err instanceof Error ? err.message : "Retry failed");
    } finally {
      setRetrying(false);
    }
  }

  return (
    <div>
      <h1>Upload a document</h1>
      <form onSubmit={handleSubmit}>
        <input
          type="file"
          accept={ACCEPTED_EXTENSIONS}
          aria-label="Choose file"
          onChange={(e) => setFile(e.target.files?.[0] ?? null)}
        />
        <button type="submit" disabled={!file || phase === "uploading"}>
          Upload
        </button>
      </form>

      {phase === "uploading" && !document && !stuck && (
        <p role="status">Uploading and processing…</p>
      )}

      {phase === "uploading" && !document && stuck && (
        <p role="status">Still waiting on the upload…</p>
      )}

      {phase === "upload-error" && (
        <div className="error-box">
          <p>{uploadError}</p>
        </div>
      )}

      {document && (
        <div>
          <p>
            <strong>{document.filename}</strong>{" "}
            <span className={`status-badge status-${document.status}`}>
              {document.status}
            </span>
          </p>

          {document.status === "processing" && !stuck && (
            <p role="status">Still processing…</p>
          )}

          {document.status === "processing" && stuck && (
            <div className="error-box">
              <p>Taking longer than expected…</p>
              <button onClick={handleRetry} disabled={retrying}>
                {retrying ? "Retrying…" : "Retry"}
              </button>
              {retryError && <p>{retryError}</p>}
            </div>
          )}

          {document.status === "failed" && (
            <div className="error-box">
              <p>{document.error_message ?? "Extraction failed."}</p>
              <button onClick={handleRetry} disabled={retrying}>
                {retrying ? "Retrying…" : "Retry"}
              </button>
              {retryError && <p>{retryError}</p>}
            </div>
          )}

          {document.status === "ready" && (
            <div>
              <p>Extraction complete.</p>
              {Object.keys(document.fields).length === 0 ? (
                <p>No fields were extracted from this document.</p>
              ) : (
                <dl>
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
        </div>
      )}
    </div>
  );
}
