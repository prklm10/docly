import { useEffect, useRef, useState } from "react";
import type { FormEvent } from "react";
import { useParams } from "react-router-dom";
import { getDocumentFields, updateDocumentFields, retryDocument } from "../api/client";
import type { DocumentFields } from "../api/client";

/** Same stuck-processing threshold as the Upload page (see plan: "same
 * 'taking longer than expected' pattern as Upload"). */
const STUCK_THRESHOLD_MS = 15_000;

type LoadState = "loading" | "loaded" | "load-error";

export default function Review() {
  const { id } = useParams<{ id: string }>();
  const documentId = id ? Number(id) : NaN;

  const [loadState, setLoadState] = useState<LoadState>("loading");
  const [loadError, setLoadError] = useState<string | null>(null);
  const [data, setData] = useState<DocumentFields | null>(null);
  const [formValues, setFormValues] = useState<Record<string, string>>({});
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [saved, setSaved] = useState(false);
  const [stuck, setStuck] = useState(false);
  const [retrying, setRetrying] = useState(false);
  const [retryError, setRetryError] = useState<string | null>(null);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    let cancelled = false;

    async function load() {
      if (Number.isNaN(documentId)) {
        setLoadState("load-error");
        setLoadError("Invalid document id");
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
        setLoadState("load-error");
        setLoadError(err instanceof Error ? err.message : "Failed to load document");
      }
    }

    load();
    return () => {
      cancelled = true;
    };
  }, [documentId]);

  useEffect(() => {
    if (timerRef.current) {
      clearTimeout(timerRef.current);
      timerRef.current = null;
    }
    if (data?.status === "processing") {
      setStuck(false);
      timerRef.current = setTimeout(() => setStuck(true), STUCK_THRESHOLD_MS);
    } else {
      setStuck(false);
    }
    return () => {
      if (timerRef.current) clearTimeout(timerRef.current);
    };
  }, [data?.status]);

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
    } catch (err) {
      setRetryError(err instanceof Error ? err.message : "Retry failed");
    } finally {
      setRetrying(false);
    }
  }

  async function handleSave(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (!data) return;
    setSaving(true);
    setSaveError(null);
    setSaved(false);
    try {
      const result = await updateDocumentFields(data.document_id, formValues);
      setData(result);
      setFormValues(result.fields);
      setSaved(true);
    } catch (err) {
      setSaveError(err instanceof Error ? err.message : "Save failed");
    } finally {
      setSaving(false);
    }
  }

  if (loadState === "loading") {
    return <p role="status">Loading…</p>;
  }

  if (loadState === "load-error" || !data) {
    return <div className="error-box">{loadError ?? "Document not found."}</div>;
  }

  return (
    <div>
      <h1>Document #{data.document_id}</h1>
      <span className={`status-badge status-${data.status}`}>{data.status}</span>

      {data.status === "processing" && (
        <div>
          <p role="status">This document is still processing.</p>
          {stuck && (
            <div className="error-box">
              <p>Taking longer than expected…</p>
              <button onClick={handleRetry} disabled={retrying}>
                {retrying ? "Retrying…" : "Retry"}
              </button>
              {retryError && <p>{retryError}</p>}
            </div>
          )}
        </div>
      )}

      {data.status === "failed" && (
        <div className="error-box">
          <p>{data.error_message ?? "Extraction failed."}</p>
          <button onClick={handleRetry} disabled={retrying}>
            {retrying ? "Retrying…" : "Retry"}
          </button>
          {retryError && <p>{retryError}</p>}
        </div>
      )}

      {data.status === "ready" && (
        <form onSubmit={handleSave}>
          {Object.keys(formValues).length === 0 && (
            <p>No fields were extracted from this document.</p>
          )}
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
          <button type="submit" disabled={saving}>
            {saving ? "Saving…" : "Save"}
          </button>
          {saved && <p role="status">Saved.</p>}
          {saveError && <div className="error-box">{saveError}</div>}
        </form>
      )}
    </div>
  );
}
