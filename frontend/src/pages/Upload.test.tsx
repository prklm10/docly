import { render, screen, waitFor, act, fireEvent } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { describe, it, expect, vi, beforeEach } from "vitest";
import Upload from "./Upload";
import * as apiClient from "../api/client";
import type { Document, DocumentFields } from "../api/client";
import { ToastProvider } from "../components/Toast";

vi.mock("../api/client");

const mockedUploadDocument = vi.mocked(apiClient.uploadDocument);
const mockedRetryDocument = vi.mocked(apiClient.retryDocument);
const mockedGetDocumentFields = vi.mocked(apiClient.getDocumentFields);
const mockedListDocuments = vi.mocked(apiClient.listDocuments);

// Upload now calls useToast() (see Toast.tsx) -- Layout.tsx normally mounts
// the provider, so tests that render Upload standalone need to supply one.
function renderUpload() {
  return render(
    <ToastProvider>
      <MemoryRouter>
        <Upload />
      </MemoryRouter>
    </ToastProvider>,
  );
}

async function selectAndSubmit(file: File) {
  const user = userEvent.setup();
  const input = screen.getByLabelText(/choose file/i);
  await user.upload(input, file);
  const button = screen.getByRole("button", { name: /upload/i });
  await user.click(button);
}

function makeDocument(overrides: Partial<Document> = {}): Document {
  return {
    id: 1,
    filename: "invoice.pdf",
    status: "processing",
    fields: {},
    created_at: new Date().toISOString(),
    ...overrides,
  };
}

function makeFields(overrides: Partial<DocumentFields> = {}): DocumentFields {
  return {
    document_id: 1,
    status: "processing",
    fields: {},
    ...overrides,
  };
}

describe("Upload page", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    // The page fetches the "Recent uploads" list on mount (and refetches it
    // after a successful upload). Default to an empty list so tests that
    // don't care about it aren't tripped up by an unmocked rejection.
    mockedListDocuments.mockResolvedValue({ documents: [] });
  });

  it("shows a processing state while the upload is in flight, then shows extracted fields once ready", async () => {
    let resolveUpload!: (doc: Document) => void;
    mockedUploadDocument.mockReturnValue(
      new Promise<Document>((resolve) => {
        resolveUpload = resolve;
      }),
    );

    renderUpload();
    const file = new File(["hello"], "invoice.pdf", { type: "application/pdf" });
    await selectAndSubmit(file);

    expect(await screen.findByRole("status")).toHaveTextContent(/uploading and processing/i);

    resolveUpload(
      makeDocument({
        status: "ready",
        fields: { total: "$100.00", vendor: "Acme Corp" },
      }),
    );

    await waitFor(() =>
      expect(screen.getByText(/extraction complete/i)).toBeInTheDocument(),
    );
    expect(screen.getByText("total")).toBeInTheDocument();
    expect(screen.getByText("$100.00")).toBeInTheDocument();
    expect(
      screen.getByRole("link", { name: /view \/ edit extracted fields/i }),
    ).toHaveAttribute("href", "/documents/1");
    // No polling needed -- the upload response already carried the final
    // status, so getDocumentFields should never have been called.
    expect(mockedGetDocumentFields).not.toHaveBeenCalled();
  });

  it("shows a failed extraction with its error message, not blank", async () => {
    mockedUploadDocument.mockResolvedValue(
      makeDocument({
        status: "failed",
        error_message: "Could not parse PDF: corrupted file",
      }),
    );

    renderUpload();
    const file = new File(["hello"], "bad.pdf", { type: "application/pdf" });
    await selectAndSubmit(file);

    expect(
      await screen.findByText("Could not parse PDF: corrupted file"),
    ).toBeInTheDocument();
    expect(screen.getByText(/failed/i)).toBeInTheDocument();
  });

  it("retrying a failed document calls the retry endpoint", async () => {
    mockedUploadDocument.mockResolvedValue(
      makeDocument({ status: "failed", error_message: "LLM refused" }),
    );
    mockedRetryDocument.mockResolvedValue(
      makeDocument({ status: "ready", fields: { total: "$50" } }),
    );

    renderUpload();
    const file = new File(["hello"], "bad.pdf", { type: "application/pdf" });
    await selectAndSubmit(file);

    const user = userEvent.setup();
    const retryButton = await screen.findByRole("button", { name: /^retry$/i });
    await user.click(retryButton);

    await waitFor(() => expect(mockedRetryDocument).toHaveBeenCalledWith(1));
    await waitFor(() =>
      expect(screen.getByText(/extraction complete/i)).toBeInTheDocument(),
    );
  });

  it("polls GET /documents/{id}/fields and picks up the ready status once the backend finishes", async () => {
    vi.useFakeTimers();
    try {
      mockedUploadDocument.mockResolvedValue(makeDocument({ status: "processing" }));
      mockedGetDocumentFields
        .mockResolvedValueOnce(makeFields({ status: "processing" }))
        .mockResolvedValueOnce(makeFields({ status: "processing" }))
        .mockResolvedValueOnce(
          makeFields({ status: "ready", fields: { total: "$100.00" } }),
        );

      renderUpload();
      const file = new File(["hello"], "invoice.pdf", { type: "application/pdf" });
      const input = screen.getByLabelText(/choose file/i);

      await act(async () => {
        fireEvent.change(input, { target: { files: [file] } });
      });
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: /^upload$/i }));
        await vi.advanceTimersByTimeAsync(0);
      });

      expect(screen.getByText(/usually takes under a minute/i)).toBeInTheDocument();

      // Two poll ticks still processing...
      await act(async () => {
        await vi.advanceTimersByTimeAsync(2_000);
      });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(2_000);
      });
      expect(screen.getByText(/usually takes under a minute/i)).toBeInTheDocument();

      // Third tick reports ready.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(2_000);
      });

      expect(screen.getByText(/extraction complete/i)).toBeInTheDocument();
      expect(screen.getByText("$100.00")).toBeInTheDocument();
      expect(mockedGetDocumentFields).toHaveBeenCalledWith(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("shows 'taking longer than expected' with a retry action for a document stuck in processing", async () => {
    vi.useFakeTimers();
    try {
      mockedUploadDocument.mockResolvedValue(makeDocument({ status: "processing" }));
      mockedGetDocumentFields.mockResolvedValue(makeFields({ status: "processing" }));
      mockedRetryDocument.mockResolvedValue(
        makeDocument({ status: "ready", fields: {} }),
      );

      renderUpload();
      const file = new File(["hello"], "slow.pdf", { type: "application/pdf" });
      const input = screen.getByLabelText(/choose file/i);

      await act(async () => {
        fireEvent.change(input, { target: { files: [file] } });
      });
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: /^upload$/i }));
        await vi.advanceTimersByTimeAsync(0);
      });

      expect(screen.getByText(/usually takes under a minute/i)).toBeInTheDocument();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(180_000);
      });

      expect(screen.getByText(/taking longer than expected/i)).toBeInTheDocument();
      const retryButton = screen.getByRole("button", { name: /^retry$/i });
      expect(retryButton).toBeInTheDocument();

      await act(async () => {
        fireEvent.click(retryButton);
        await vi.advanceTimersByTimeAsync(0);
      });

      expect(mockedRetryDocument).toHaveBeenCalledWith(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("stops polling once the component is unmounted, proving the interval doesn't leak", async () => {
    vi.useFakeTimers();
    try {
      mockedUploadDocument.mockResolvedValue(makeDocument({ status: "processing" }));
      mockedGetDocumentFields.mockResolvedValue(makeFields({ status: "processing" }));

      const { unmount } = renderUpload();
      const file = new File(["hello"], "slow.pdf", { type: "application/pdf" });
      const input = screen.getByLabelText(/choose file/i);

      await act(async () => {
        fireEvent.change(input, { target: { files: [file] } });
      });
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: /^upload$/i }));
        await vi.advanceTimersByTimeAsync(0);
      });

      // Let a couple of poll ticks happen before unmounting.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(4_000);
      });
      const callsBeforeUnmount = mockedGetDocumentFields.mock.calls.length;
      expect(callsBeforeUnmount).toBeGreaterThan(0);

      unmount();

      // Advance well past several more poll intervals -- if the interval
      // weren't cleared on unmount, this would trigger more calls (and, in
      // an unguarded implementation, a "set state on unmounted component"
      // warning/crash).
      await act(async () => {
        await vi.advanceTimersByTimeAsync(20_000);
      });

      expect(mockedGetDocumentFields).toHaveBeenCalledTimes(callsBeforeUnmount);
    } finally {
      vi.useRealTimers();
    }
  });

  describe("recent uploads", () => {
    it("renders the last uploaded documents as cards", async () => {
      mockedListDocuments.mockResolvedValue({
        documents: [
          makeDocument({ id: 10, filename: "alpha.pdf", status: "ready" }),
          makeDocument({ id: 11, filename: "beta.pdf", status: "processing" }),
        ],
      });

      renderUpload();

      const alphaName = await screen.findByText("alpha.pdf");
      expect(alphaName.closest("a")).toHaveAttribute("href", "/documents/10");
      expect(screen.getByText("beta.pdf").closest("a")).toHaveAttribute(
        "href",
        "/documents/11",
      );
      expect(mockedListDocuments).toHaveBeenCalledWith({ sort: "-created_at" });
    });

    it("shows an empty state when there are no recent uploads yet", async () => {
      mockedListDocuments.mockResolvedValue({ documents: [] });

      renderUpload();

      expect(await screen.findByText(/nothing uploaded yet/i)).toBeInTheDocument();
    });

    it("refetches the recent uploads list after a new upload succeeds", async () => {
      mockedListDocuments.mockResolvedValue({ documents: [] });
      mockedUploadDocument.mockResolvedValue(makeDocument({ status: "ready", fields: {} }));

      renderUpload();
      await screen.findByText(/nothing uploaded yet/i);
      expect(mockedListDocuments).toHaveBeenCalledTimes(1);

      const file = new File(["hello"], "invoice.pdf", { type: "application/pdf" });
      await selectAndSubmit(file);

      await waitFor(() => expect(mockedListDocuments).toHaveBeenCalledTimes(2));
    });
  });
});
