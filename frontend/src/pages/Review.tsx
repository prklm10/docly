import { useEffect, useState } from "react";
import type { FormEvent } from "react";
import { useParams } from "react-router-dom";
import { getDocumentFields, updateDocumentFields, retryDocument } from "../api/client";
import type { DocumentFields } from "../api/client";
import { useToast } from "../components/Toast";
import { CheckCircleIcon, AlertCircleIcon, RefreshIcon } from "../components/Icons";

/** Same polling cadence and stuck-processing ceiling as the Upload page --
 * see Upload.tsx for the rationale (polling is the primary completion
 * signal now that uploads/retries return immediately). */
const POLL_INTERVAL_MS = 2_000;
const STUCK_THRESHOLD_MS = 180_000;

type LoadState = "loading" | "loaded" | "load-error";

export default function Review() {
  const { id } = useParams<{ id: string }>();
  const documentId = id ? Number(id) : NaN;
  const { showToast } = useToast();

  const [loadState, setLoadState] = useState<LoadState>("loading");
  const [loadError, setLoadError] = useState<string | null>(null);
  const [data, setData] = useState<DocumentFields | null>(null);
  const [formValues, setFormValues] = useState<Record<string, string>>({});
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [stuck, setStuck] = useState(false);
  const [retrying, setRetrying] = useState(false);
  const [retryError, setRetryError] = useState<string | null>(null);
  // Bumped on every manual retry so the poll effect below tears down and
  // re-arms even when status/id haven't changed (e.g. retrying a document
  // that's still reported as "processing").
  const [pollGeneration, setPollGeneration] = useState(0);

  useEffect(() => {
    let cancelled = false;

    async function load() {
      if (Number.isNaN(documentId)) {
        setLoadState("load-error");
        setLoadError("Invalid document id");
        showToast("Invalid document id", "error");
        return;
      }
      setLoadState("loading");
      try {
        const result = await getDocumentFields(documentId);
        if (cancelled) return;
        setData(result);
        setFormValues(result.fields);
        setLoadState("loaded");
      } catch (err) {
        if (cancelled) return;
        const message = err instanceof Error ? err.message : "Failed to load document";
        setLoadState("load-error");
        setLoadError(message);
        showToast(message, "error");
      }
    }

    load();
    return () => {
      cancelled = true;
    };
  }, [documentId]);

  // Poll GET /documents/{id}/fields while the document is processing, until
  // it reaches "ready" or "failed". Cleans up on unmount and whenever a new
  // poll sequence starts. The `cancelled` flag guards every setState inside
  // the interval callback so a request that resolves after teardown
  // (including React 19 StrictMode's dev-mode double-invoke) is a no-op.
  useEffect(() => {
    if (!data || data.status !== "processing") return;

    let cancelled = false;
    const docId = data.document_id;
    const startedAt = Date.now();
    setStuck(false);

    const intervalId = setInterval(async () => {
      try {
        const result = await getDocumentFields(docId);
        if (cancelled) return;
        setData(result);
        if (result.status !== "processing") {
          setFormValues(result.fields);
        } else if (Date.now() - startedAt >= STUCK_THRESHOLD_MS && !cancelled) {
          setStuck(true);
        }
      } catch {
        // Transient network hiccup -- keep polling, the next tick will retry.
      }
    }, POLL_INTERVAL_MS);

    return () => {
      cancelled = true;
      clearInterval(intervalId);
    };
  }, [data?.status, data?.document_id, pollGeneration]);

  async function handleRetry() {
    if (!data) return;
    setRetrying(true);
    setRetryError(null);
    try {
      const updated = await retryDocument(data.document_id);
      setData({
        document_id: updated.id,
        status: updated.status,
        error_message: updated.error_message,
        fields: updated.fields,
      });
      setFormValues(updated.fields);
      setStuck(false);
      setPollGeneration((n) => n + 1);
    } catch (err) {
      const message = err instanceof Error ? err.message : "Retry failed";
      setRetryError(message);
      showToast(message, "error");
    } finally {
      setRetrying(false);
    }
  }

  async function handleSave(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (!data) return;
    setSaving(true);
    setSaveError(null);
    try {
      const result = await updateDocumentFields(data.document_id, formValues);
      setData(result);
      setFormValues(result.fields);
      showToast("Changes saved", "success");
    } catch (err) {
      const message = err instanceof Error ? err.message : "Save failed";
      setSaveError(message);
      showToast(message, "error");
    } finally {
      setSaving(false);
    }
  }

  if (loadState === "loading") {
    return <p role="status">Loading…</p>;
  }

  if (loadState === "load-error" || !data) {
    return (
      <div className="panel error-box fade-in">
        <AlertCircleIcon size={18} />
        <p>{loadError ?? "Document not found."}</p>
      </div>
    );
  }

  return (
    <section className="card fade-in">
      <header>
        <h1>
          Document <span>#{data.document_id}</span>
        </h1>
        <p>
          <span className={`status-badge status-${data.status}`}>
            {data.status === "ready" && <CheckCircleIcon size={14} />}
            {data.status === "failed" && <AlertCircleIcon size={14} />}
            {data.status}
          </span>
        </p>
      </header>

      {data.status === "processing" && !stuck && (
        <section className="pipeline">
          <span className="pipeline-spinner" />
          <p className="pipeline-label" role="status">
            This document is still processing — this usually takes under a minute.
          </p>
        </section>
      )}

      {data.status === "processing" && stuck && (
        <div className="panel error-box">
          <AlertCircleIcon size={18} />
          <div>
            <p>Taking longer than expected. Retry to restart extraction.</p>
            <button onClick={handleRetry} disabled={retrying}>
              <RefreshIcon size={16} />
              {retrying ? "Retrying…" : "Retry"}
            </button>
            {retryError && <p>{retryError}</p>}
          </div>
        </div>
      )}

      {data.status === "failed" && (
        <div className="panel error-box">
          <AlertCircleIcon size={18} />
          <div>
            <p>{data.error_message ?? "Extraction failed."}</p>
            <button onClick={handleRetry} disabled={retrying}>
              <RefreshIcon size={16} />
              {retrying ? "Retrying…" : "Retry"}
            </button>
            {retryError && <p>{retryError}</p>}
          </div>
        </div>
      )}

      {data.status === "ready" && (
        <form onSubmit={handleSave} className="fade-in">
          <h2>Extracted fields</h2>
          {Object.keys(formValues).length === 0 ? (
            <p className="field-list-empty">
              No fields were found in this document — nothing to review yet.
            </p>
          ) : (
            <div className="field-list">
              {Object.entries(formValues).map(([key, value]) => (
                <div className="field-row" key={key}>
                  <label htmlFor={`field-${key}`}>{key}</label>
                  <input
                    id={`field-${key}`}
                    value={value}
                    onChange={(e) =>
                      setFormValues((prev) => ({ ...prev, [key]: e.target.value }))
                    }
                  />
                </div>
              ))}
            </div>
          )}
          <button type="submit" className="btn-primary" disabled={saving}>
            {saving ? "Saving…" : "Save"}
          </button>
          {saveError && (
            <div className="panel error-box">
              <p>{saveError}</p>
            </div>
          )}
        </form>
      )}
    </section>
  );
}
