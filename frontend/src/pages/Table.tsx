import { useCallback, useEffect, useRef, useState } from "react";
import type { FormEvent } from "react";
import { Link } from "react-router-dom";
import { listDocuments } from "../api/client";
import type { Document } from "../api/client";

type LoadState = "loading" | "loaded" | "load-error";
type SortDirection = "asc" | "desc";

/** The table's fixed columns. Extracted fields are LLM-inferred per
 * document -- an invoice and a resume share no field names -- so rendering
 * one column per field name ever seen (the union across every loaded
 * document) produces a sparse, mostly-empty grid that gets worse with every
 * additional document type uploaded. Filtering by a specific field is still
 * available via the form below; it just isn't every field, all the time,
 * as a column. Open a document (via the date link) to see its full field
 * list on the Review page. */
const BASE_SORT_COLUMNS: { key: string; label: string }[] = [
  { key: "created_at", label: "Uploaded" },
  { key: "filename", label: "Filename" },
  { key: "status", label: "Status" },
];

export default function Table() {
  const [documents, setDocuments] = useState<Document[]>([]);
  const [loadState, setLoadState] = useState<LoadState>("loading");
  const [loadError, setLoadError] = useState<string | null>(null);

  const [filterField, setFilterField] = useState("");
  const [filterValue, setFilterValue] = useState("");
  const [activeFilter, setActiveFilter] = useState<{ field: string; value: string } | null>(null);

  const [sort, setSort] = useState("-created_at");

  // Bumped on every successful load so the table can be re-keyed and replay
  // its fade-in transition whenever the visible rows change (initial load,
  // filter submit/clear, or sort click) -- not just on first mount.
  const [loadVersion, setLoadVersion] = useState(0);

  // The set of field names is derived from whatever documents are currently
  // loaded -- fields are LLM-inferred per document, there is no fixed
  // schema to draw a dropdown from ahead of time.
  const [knownFieldNames, setKnownFieldNames] = useState<string[]>([]);

  // load() is triggered imperatively from several places below (mount,
  // filter submit, clear filter, sort click) rather than from a single
  // effect keyed on filter/sort state, so a request-id ref -- rather than a
  // single per-effect `cancelled` flag -- is what lets every call site share
  // the same stale-response guard: each call captures the id it was issued,
  // and only applies its result if it is still the most recently issued call
  // by the time the response arrives. This mirrors Review.tsx's `cancelled`
  // flag (see its data-loading useEffect), adapted for load() having
  // multiple callers instead of one.
  const loadIdRef = useRef(0);

  const load = useCallback(
    async (filter: { field: string; value: string } | null, sortParam: string) => {
      const loadId = ++loadIdRef.current;
      setLoadState("loading");
      setLoadError(null);
      try {
        const result = await listDocuments({
          field: filter?.field || undefined,
          value: filter?.value || undefined,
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
        setLoadState("load-error");
        setLoadError(err instanceof Error ? err.message : "Failed to load documents");
      }
    },
    [],
  );

  useEffect(() => {
    load(null, "-created_at");
    // Only run once on mount -- subsequent loads are triggered explicitly by
    // filter submission and sort clicks below.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  function handleFilterSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const next = filterField && filterValue ? { field: filterField, value: filterValue } : null;
    setActiveFilter(next);
    load(next, sort);
  }

  function handleClearFilter() {
    setFilterField("");
    setFilterValue("");
    setActiveFilter(null);
    load(null, sort);
  }

  function handleSortClick(column: string) {
    const currentColumn = sort.replace(/^-/, "");
    const currentDirection: SortDirection = sort.startsWith("-") ? "desc" : "asc";
    const nextDirection: SortDirection =
      currentColumn === column && currentDirection === "asc" ? "desc" : "asc";
    const nextSort = nextDirection === "desc" ? `-${column}` : column;
    setSort(nextSort);
    load(activeFilter, nextSort);
  }

  const sortColumn = sort.replace(/^-/, "");
  const sortDirection: SortDirection = sort.startsWith("-") ? "desc" : "asc";

  const hasDocuments = documents.length > 0;
  const isFiltered = activeFilter !== null;

  return (
    <div>
      <div className="page-intro">
        <h1>Documents</h1>
        <p>Browse every uploaded document, filter by an extracted field, and sort the list.</p>
      </div>

      <form onSubmit={handleFilterSubmit} className="filter-form">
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
        <label htmlFor="filter-value">Value</label>
        <input
          id="filter-value"
          value={filterValue}
          onChange={(e) => setFilterValue(e.target.value)}
          placeholder="Value to match"
        />
        <button type="submit" className="btn-primary" disabled={!filterField || !filterValue}>
          Filter
        </button>
        {isFiltered && (
          <button type="button" onClick={handleClearFilter}>
            Clear filter
          </button>
        )}
      </form>

      {loadState === "loading" && <p role="status">Loading documents…</p>}

      {loadState === "load-error" && (
        <div className="panel error-box">
          <p>{loadError}</p>
        </div>
      )}

      {loadState === "loaded" && !hasDocuments && !isFiltered && (
        <div className="empty-state">
          <p>
            No documents yet. <Link to="/">Upload one to get started.</Link>
          </p>
        </div>
      )}

      {loadState === "loaded" && !hasDocuments && isFiltered && (
        <div className="empty-state">
          <p>No documents match that filter. Try a different field or value.</p>
        </div>
      )}

      {loadState === "loaded" && hasDocuments && (
        <table className="documents-table fade-in" key={loadVersion}>
          <thead>
            <tr>
              {BASE_SORT_COLUMNS.map((col) => {
                const isActiveSort = sortColumn === col.key;
                return (
                  <th
                    key={col.key}
                    scope="col"
                    aria-sort={isActiveSort ? (sortDirection === "asc" ? "ascending" : "descending") : "none"}
                  >
                    <button
                      type="button"
                      className="sort-header"
                      onClick={() => handleSortClick(col.key)}
                    >
                      {col.label}
                      {isActiveSort ? (sortDirection === "asc" ? " ▲" : " ▼") : ""}
                    </button>
                  </th>
                );
              })}
              <th scope="col">Fields</th>
            </tr>
          </thead>
          <tbody>
            {documents.map((doc) => {
              const fieldCount = Object.keys(doc.fields).length;
              return (
                <tr key={doc.id}>
                  <td>
                    <Link to={`/documents/${doc.id}`} className="ledger">
                      {new Date(doc.created_at).toLocaleString()}
                    </Link>
                  </td>
                  <td>{doc.filename}</td>
                  <td>
                    <span className={`status-badge status-${doc.status}`}>{doc.status}</span>
                    {doc.status === "failed" && doc.error_message && (
                      <div className="error-box">{doc.error_message}</div>
                    )}
                  </td>
                  <td>
                    {fieldCount > 0 ? (
                      <Link to={`/documents/${doc.id}`} className="field-count-link">
                        {fieldCount} extracted &rsaquo;
                      </Link>
                    ) : (
                      <span className="field-list-empty">&mdash;</span>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
    </div>
  );
}
