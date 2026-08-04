import { useCallback, useEffect, useRef, useState } from "react";
import type { ChangeEvent, FormEvent } from "react";
import { Link } from "react-router-dom";
import { listDocuments } from "../api/client";
import type { Document, ListDocumentsParams } from "../api/client";
import { FileIcon, FolderIcon, SearchIcon } from "../components/Icons";
import { useToast } from "../components/Toast";

type LoadState = "loading" | "loaded" | "load-error";

/** Sort dropdown options. Each maps directly onto the `sort` query param the
 * backend already understands -- `-` prefix means descending, same contract
 * the old clickable-column-header UI produced. Only the trigger changed. */
const SORT_OPTIONS: { value: string; label: string }[] = [
  { value: "-created_at", label: "Newest first" },
  { value: "created_at", label: "Oldest first" },
  { value: "filename", label: "Filename A–Z" },
  { value: "status", label: "Status" },
];

/** Filter operator dropdown options. Each maps directly onto the `op` query
 * param the backend understands -- see ListDocumentsParams in api/client.ts.
 * "eq" is the default, matching the original exact-match-only behavior. */
const FILTER_OP_OPTIONS: { value: ListDocumentsParams["op"]; label: string }[] = [
  { value: "eq", label: "Equals" },
  { value: "contains", label: "Contains" },
  { value: "gt", label: "Greater than" },
  { value: "gte", label: "Greater than or equal" },
  { value: "lt", label: "Less than" },
  { value: "lte", label: "Less than or equal" },
];

export default function Documents() {
  const { showToast } = useToast();
  const [documents, setDocuments] = useState<Document[]>([]);
  const [loadState, setLoadState] = useState<LoadState>("loading");
  const [loadError, setLoadError] = useState<string | null>(null);

  const [filterField, setFilterField] = useState("");
  const [filterValue, setFilterValue] = useState("");
  const [filterOp, setFilterOp] = useState<NonNullable<ListDocumentsParams["op"]>>("eq");
  const [activeFilter, setActiveFilter] = useState<{
    field: string;
    value: string;
    op: NonNullable<ListDocumentsParams["op"]>;
  } | null>(null);

  const [sort, setSort] = useState("-created_at");

  // Bumped on every successful load so the grid can be re-keyed and replay
  // its fade-in transition whenever the visible cards change (initial load,
  // filter submit/clear, or sort change) -- not just on first mount.
  const [loadVersion, setLoadVersion] = useState(0);

  // The set of field names is derived from whatever documents are currently
  // loaded -- fields are LLM-inferred per document, there is no fixed
  // schema to draw a dropdown from ahead of time.
  const [knownFieldNames, setKnownFieldNames] = useState<string[]>([]);

  // load() is triggered imperatively from several places below (mount,
  // filter submit, clear filter, sort change) rather than from a single
  // effect keyed on filter/sort state, so a request-id ref -- rather than a
  // single per-effect `cancelled` flag -- is what lets every call site share
  // the same stale-response guard: each call captures the id it was issued,
  // and only applies its result if it is still the most recently issued call
  // by the time the response arrives. This mirrors Review.tsx's `cancelled`
  // flag (see its data-loading useEffect), adapted for load() having
  // multiple callers instead of one.
  const loadIdRef = useRef(0);

  const load = useCallback(
    async (
      filter: { field: string; value: string; op: NonNullable<ListDocumentsParams["op"]> } | null,
      sortParam: string,
    ) => {
      const loadId = ++loadIdRef.current;
      setLoadState("loading");
      setLoadError(null);
      try {
        const result = await listDocuments({
          field: filter?.field || undefined,
          value: filter?.value || undefined,
          op: filter?.field ? filter.op : undefined,
          sort: sortParam || undefined,
        });
        if (loadIdRef.current !== loadId) return;
        setDocuments(result.documents);
        setLoadState("loaded");
        setLoadVersion((v) => v + 1);
        setKnownFieldNames((prev) => {
          const names = new Set(prev);
          for (const doc of result.documents) {
            for (const key of Object.keys(doc.fields)) names.add(key);
          }
          return Array.from(names).sort();
        });
      } catch (err) {
        if (loadIdRef.current !== loadId) return;
        const message = err instanceof Error ? err.message : "Failed to load documents";
        setLoadState("load-error");
        setLoadError(message);
        showToast(message, "error");
      }
    },
    [showToast],
  );

  useEffect(() => {
    load(null, "-created_at");
    // Only run once on mount -- subsequent loads are triggered explicitly by
    // filter submission and sort changes below.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  function handleFilterSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const next = filterField && filterValue ? { field: filterField, value: filterValue, op: filterOp } : null;
    setActiveFilter(next);
    load(next, sort);
  }

  function handleClearFilter() {
    setFilterField("");
    setFilterValue("");
    setFilterOp("eq");
    setActiveFilter(null);
    load(null, sort);
  }

  function handleSortChange(e: ChangeEvent<HTMLSelectElement>) {
    const nextSort = e.target.value;
    setSort(nextSort);
    load(activeFilter, nextSort);
  }

  const hasDocuments = documents.length > 0;
  const isFiltered = activeFilter !== null;

  return (
    <div>
      <div className="page-intro">
        <h1>Your documents</h1>
        <p>Browse everything you&rsquo;ve uploaded, filter by an extracted field, and sort the list.</p>
      </div>

      <form onSubmit={handleFilterSubmit} className="filter-form">
        <div className="filter-form-group">
          <label htmlFor="filter-field">Field</label>
          <select
            id="filter-field"
            value={filterField}
            onChange={(e) => setFilterField(e.target.value)}
          >
            <option value="">Select a field…</option>
            {knownFieldNames.map((name) => (
              <option key={name} value={name}>
                {name}
              </option>
            ))}
          </select>
        </div>

        <div className="filter-form-group">
          <label htmlFor="filter-op">Operator</label>
          <select
            id="filter-op"
            value={filterOp}
            onChange={(e) => setFilterOp(e.target.value as NonNullable<ListDocumentsParams["op"]>)}
          >
            {FILTER_OP_OPTIONS.map((opt) => (
              <option key={opt.value} value={opt.value}>
                {opt.label}
              </option>
            ))}
          </select>
        </div>

        <div className="filter-form-group">
          <label htmlFor="filter-value">Value</label>
          <input
            id="filter-value"
            value={filterValue}
            onChange={(e) => setFilterValue(e.target.value)}
            placeholder="Value to match"
          />
        </div>

        <div className="filter-form-actions">
          <button type="submit" className="btn-primary" disabled={!filterField || !filterValue}>
            <SearchIcon size={16} />
            Filter
          </button>
          {isFiltered && (
            <button type="button" onClick={handleClearFilter}>
              Clear filter
            </button>
          )}
        </div>

        <div className="filter-form-group filter-form-sort">
          <label htmlFor="sort-by">Sort by</label>
          <select id="sort-by" value={sort} onChange={handleSortChange}>
            {SORT_OPTIONS.map((opt) => (
              <option key={opt.value} value={opt.value}>
                {opt.label}
              </option>
            ))}
          </select>
        </div>
      </form>

      {loadState === "loading" && <p role="status">Loading documents…</p>}

      {loadState === "load-error" && (
        <div className="panel error-box">
          <p>{loadError}</p>
        </div>
      )}

      {loadState === "loaded" && !hasDocuments && !isFiltered && (
        <div className="empty-state">
          <FolderIcon size={32} className="empty-state-icon" />
          <p>
            No documents yet. <Link to="/">Upload one to get started.</Link>
          </p>
        </div>
      )}

      {loadState === "loaded" && !hasDocuments && isFiltered && (
        <div className="empty-state">
          <FolderIcon size={32} className="empty-state-icon" />
          <p>No documents match that filter. Try a different field or value.</p>
        </div>
      )}

      {loadState === "loaded" && hasDocuments && (
        <div className="doc-grid fade-in" key={loadVersion}>
          {documents.map((doc) => {
            const fieldCount = Object.keys(doc.fields).length;
            // When a filter is active, the field value that matched IS the
            // result the user searched for -- surface it as the card's
            // primary content, the same way Ask.tsx leads with the answer
            // rather than the excerpts it came from. Falls back to the
            // plain filename-first layout when browsing unfiltered (no
            // single "result" to highlight) or when the matched field is
            // somehow absent from this row.
            const matchedValue = activeFilter ? doc.fields[activeFilter.field] : undefined;
            const showResult = isFiltered && matchedValue !== undefined;
            return (
              <Link to={`/documents/${doc.id}`} className="doc-card" key={doc.id}>
                {showResult && (
                  <div className="doc-card-result">
                    <span className="doc-card-result-label">{activeFilter!.field}</span>
                    <span className="doc-card-result-value">{matchedValue}</span>
                  </div>
                )}
                <FileIcon size={24} className="doc-card-icon" />
                <span className="doc-card-name">{doc.filename}</span>
                <span className="doc-card-meta">{new Date(doc.created_at).toLocaleString()}</span>
                {doc.status === "failed" && doc.error_message && (
                  <span className="doc-card-error">{doc.error_message}</span>
                )}
                <div className="doc-card-footer">
                  <span className={`status-badge status-${doc.status}`}>{doc.status}</span>
                  <span className="doc-card-meta">
                    {fieldCount > 0 ? `${fieldCount} field${fieldCount === 1 ? "" : "s"}` : "No fields yet"}
                  </span>
                </div>
              </Link>
            );
          })}
        </div>
      )}
    </div>
  );
}
