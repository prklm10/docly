// Centralized, typed API client for the Go backend. Every backend endpoint
// gets a typed function here, even ones only used by later units (U9's
// Table/Ask pages), per the plan: this is the one shared client file.
//
// The base URL is read from VITE_API_BASE_URL. In local dev it defaults to
// "" (a relative path), which the Vite dev server proxy (see vite.config.ts)
// forwards to the backend -- no CORS setup needed locally. In production the
// built static site sets VITE_API_BASE_URL to the deployed API's absolute
// URL (U8/deployment territory).
const API_BASE_URL: string = import.meta.env.VITE_API_BASE_URL ?? "";

/** Status values a document can be in, per the backend's documents table. */
export type DocumentStatus = "processing" | "ready" | "failed";

/** Shape returned by POST /documents, GET /documents (list items), and
 * PATCH /documents/{id}/fields. */
export interface Document {
  id: number;
  filename: string;
  status: DocumentStatus;
  error_message?: string;
  raw_text?: string;
  fields: Record<string, string>;
  created_at: string; // RFC3339
}

/** Shape returned by GET /documents/{id}/fields. */
export interface DocumentFields {
  document_id: number;
  status: DocumentStatus;
  error_message?: string;
  fields: Record<string, string>;
}

export interface ListDocumentsResponse {
  documents: Document[];
}

export interface ListDocumentsParams {
  /** Field name to filter on, compared against `value` per `op`. */
  field?: string;
  value?: string;
  /** How `value` is compared against the field: exact match, a
   * case-insensitive substring match, or a numeric comparison (after
   * stripping non-numeric characters from both sides, so free-text
   * LLM-extracted amounts like "$4,756.54" can be compared). Defaults to
   * "eq" server-side when omitted -- matches the original exact-match-only
   * behavior. */
  op?: "eq" | "contains" | "gt" | "gte" | "lt" | "lte";
  /** Sortable column name; prefix with "-" for descending. */
  sort?: string;
}

export interface QueryRequest {
  question: string;
}

export interface QueryResponse {
  answer: string;
  found: boolean;
  citations?: number[];
}

/** Raised for any non-2xx API response. Carries the parsed `{"error": ...}`
 * message when available, and the HTTP status for callers that need to
 * branch on it (e.g. 404 vs 409 vs 5xx). */
export class ApiError extends Error {
  status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = "ApiError";
    this.status = status;
  }
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const response = await fetch(`${API_BASE_URL}${path}`, init);

  if (!response.ok) {
    let message = `Request to ${path} failed with status ${response.status}`;
    try {
      const body = (await response.json()) as { error?: string };
      if (body?.error) {
        message = body.error;
      }
    } catch {
      // Body wasn't JSON (or was empty) -- fall back to the generic message.
    }
    throw new ApiError(response.status, message);
  }

  // A 204 or otherwise empty body has nothing to parse.
  const text = await response.text();
  return (text ? JSON.parse(text) : undefined) as T;
}

/**
 * POST /documents -- multipart file upload. Returns 201 with a Document body
 * on success, including extraction failures (those still come back as
 * status: "failed" rather than throwing). Throws ApiError for 4xx validation
 * failures (bad file type, too large, no file).
 */
export async function uploadDocument(file: File): Promise<Document> {
  const formData = new FormData();
  formData.append("file", file);

  return request<Document>("/documents", {
    method: "POST",
    body: formData,
  });
}

/**
 * GET /documents -- lists all documents, optionally filtered by a single
 * field/value pair and/or sorted by a column or field name.
 */
export async function listDocuments(
  params?: ListDocumentsParams,
): Promise<ListDocumentsResponse> {
  const query = new URLSearchParams();
  if (params?.field) query.set("field", params.field);
  if (params?.value) query.set("value", params.value);
  if (params?.op) query.set("op", params.op);
  if (params?.sort) query.set("sort", params.sort);
  const qs = query.toString();

  return request<ListDocumentsResponse>(`/documents${qs ? `?${qs}` : ""}`);
}

/** GET /documents/{id}/fields */
export async function getDocumentFields(id: number): Promise<DocumentFields> {
  return request<DocumentFields>(`/documents/${id}/fields`);
}

/**
 * PATCH /documents/{id}/fields -- overwrites the document's fields with the
 * given map, returning the same shape as getDocumentFields.
 */
export async function updateDocumentFields(
  id: number,
  fields: Record<string, string>,
): Promise<DocumentFields> {
  return request<DocumentFields>(`/documents/${id}/fields`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ fields }),
  });
}

/**
 * POST /documents/{id}/retry -- re-runs extraction+embedding on a failed or
 * stuck-processing document. Returns the updated Document.
 */
export async function retryDocument(id: number): Promise<Document> {
  return request<Document>(`/documents/${id}/retry`, { method: "POST" });
}

/**
 * POST /query -- natural-language Q&A over the document corpus. When `found`
 * is false, `answer` explains that no relevant documents were found and
 * `citations` is absent/empty.
 */
export async function askQuestion(question: string): Promise<QueryResponse> {
  return request<QueryResponse>("/query", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ question } satisfies QueryRequest),
  });
}
