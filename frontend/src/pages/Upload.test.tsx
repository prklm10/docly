import { render, screen, waitFor, act, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { describe, it, expect, vi, beforeEach } from "vitest";
import Upload from "./Upload";
import * as apiClient from "../api/client";
import type { Document } from "../api/client";
import { ToastProvider } from "../components/Toast";

vi.mock("../api/client");

const mockedUploadDocument = vi.mocked(apiClient.uploadDocument);
const mockedRetryDocument = vi.mocked(apiClient.retryDocument);
const mockedListDocuments = vi.mocked(apiClient.listDocuments);

// Upload calls useToast() (see Toast.tsx) -- Layout.tsx normally mounts the
// provider, so tests that render Upload standalone need to supply one.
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
  const button = screen.getByRole("button", { name: /^upload$/i });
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

/** A document whose created_at is well past the 3-minute stuck threshold. */
function makeStuckDocument(overrides: Partial<Document> = {}): Document {
  return makeDocument({
    status: "processing",
    created_at: new Date(Date.now() - 200_000).toISOString(),
    ...overrides,
  });
}

describe("Upload page", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    // The page fetches the "Recent uploads" list on mount (and refetches it
    // after a successful upload). Default to an empty list so tests that
    // don't care about it aren't tripped up by an unmocked rejection.
    mockedListDocuments.mockResolvedValue({ documents: [] });
  });

  it("shows an uploading indicator while the request is in flight, then clears it", async () => {
    let resolveUpload!: (doc: Document) => void;
    mockedUploadDocument.mockReturnValue(
      new Promise<Document>((resolve) => {
        resolveUpload = resolve;
      }),
    );

    renderUpload();
    const file = new File(["hello"], "invoice.pdf", { type: "application/pdf" });
    await selectAndSubmit(file);

    expect(await screen.findByRole("status")).toHaveTextContent(/uploading/i);

    resolveUpload(makeDocument({ status: "processing" }));

    await waitFor(() => expect(screen.queryByText(/^uploading$/i)).not.toBeInTheDocument());
  });

  it("shows an error panel when the upload request itself fails", async () => {
    mockedUploadDocument.mockRejectedValue(new Error("File too large"));

    renderUpload();
    const file = new File(["hello"], "big.pdf", { type: "application/pdf" });
    await selectAndSubmit(file);

    // The same message also fires as a toast, so scope the query to the
    // inline panel (found via class, since the toast has no such wrapper)
    // to avoid ambiguously matching both.
    await waitFor(() => expect(document.querySelector(".error-box")).not.toBeNull());
    const panel = document.querySelector(".error-box") as HTMLElement;
    expect(within(panel).getByText("File too large")).toBeInTheDocument();
  });

  it("no longer polls individual document status here -- that's the Recent uploads list's job", async () => {
    // Upload used to embed its own single-document poll (getDocumentFields).
    // That panel was removed because it duplicated the Recent uploads list
    // directly below it. There is nothing left on this page that calls
    // getDocumentFields at all.
    expect("getDocumentFields" in apiClient).toBe(true);
    mockedUploadDocument.mockResolvedValue(makeDocument({ status: "processing" }));

    renderUpload();
    const file = new File(["hello"], "invoice.pdf", { type: "application/pdf" });
    await selectAndSubmit(file);

    await waitFor(() => expect(mockedListDocuments).toHaveBeenCalledTimes(2));
    expect(vi.mocked(apiClient.getDocumentFields)).not.toHaveBeenCalled();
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
      expect(screen.getByText("beta.pdf").closest("a")).toHaveAttribute("href", "/documents/11");
      expect(mockedListDocuments).toHaveBeenCalledWith({ sort: "-created_at" });
    });

    it("shows an empty state when there are no recent uploads yet", async () => {
      mockedListDocuments.mockResolvedValue({ documents: [] });

      renderUpload();

      expect(await screen.findByText(/nothing uploaded yet/i)).toBeInTheDocument();
    });

    it("refetches the recent uploads list and highlights the new card after a successful upload", async () => {
      mockedListDocuments.mockResolvedValueOnce({ documents: [] }).mockResolvedValueOnce({
        documents: [makeDocument({ id: 42, filename: "invoice.pdf", status: "processing" })],
      });
      mockedUploadDocument.mockResolvedValue(
        makeDocument({ id: 42, filename: "invoice.pdf", status: "processing" }),
      );

      renderUpload();
      await screen.findByText(/nothing uploaded yet/i);
      expect(mockedListDocuments).toHaveBeenCalledTimes(1);

      const file = new File(["hello"], "invoice.pdf", { type: "application/pdf" });
      await selectAndSubmit(file);

      await waitFor(() => expect(mockedListDocuments).toHaveBeenCalledTimes(2));
      const card = (await screen.findByText("invoice.pdf")).closest(".doc-card");
      expect(card).toHaveClass("doc-card--new");
    });

    it("shows failed documents with their error message and a retry action on the card", async () => {
      mockedListDocuments.mockResolvedValue({
        documents: [
          makeDocument({
            id: 5,
            filename: "bad.pdf",
            status: "failed",
            error_message: "Could not parse PDF: corrupted file",
          }),
        ],
      });

      renderUpload();

      expect(await screen.findByText("Could not parse PDF: corrupted file")).toBeInTheDocument();
      expect(screen.getByText(/failed/i)).toBeInTheDocument();

      mockedRetryDocument.mockResolvedValue(makeDocument({ id: 5, status: "processing" }));
      const user = userEvent.setup();
      await user.click(screen.getByRole("button", { name: /^retry$/i }));

      await waitFor(() => expect(mockedRetryDocument).toHaveBeenCalledWith(5));
    });

    it("shows a 'taking a while' state with a retry action for a document stuck in processing", async () => {
      mockedListDocuments.mockResolvedValue({ documents: [makeStuckDocument({ id: 7 })] });

      renderUpload();

      expect(await screen.findByText(/taking a while/i)).toBeInTheDocument();
      const retryButton = screen.getByRole("button", { name: /^retry$/i });

      mockedRetryDocument.mockResolvedValue(makeDocument({ id: 7, status: "processing" }));
      const user = userEvent.setup();
      await user.click(retryButton);

      await waitFor(() => expect(mockedRetryDocument).toHaveBeenCalledWith(7));
    });

    it("does not show a retry action for a document still comfortably within the processing window", async () => {
      mockedListDocuments.mockResolvedValue({ documents: [makeDocument({ id: 8, status: "processing" })] });

      renderUpload();

      await screen.findByText("invoice.pdf");
      expect(screen.queryByRole("button", { name: /^retry$/i })).not.toBeInTheDocument();
      expect(screen.queryByText(/taking a while/i)).not.toBeInTheDocument();
    });

    it("polls the recent list every 2s while anything visible is processing, and stops once nothing is", async () => {
      vi.useFakeTimers();
      try {
        mockedListDocuments
          .mockResolvedValueOnce({ documents: [makeDocument({ id: 1, status: "processing" })] })
          .mockResolvedValueOnce({ documents: [makeDocument({ id: 1, status: "processing" })] })
          .mockResolvedValueOnce({ documents: [makeDocument({ id: 1, status: "ready" })] });

        renderUpload();
        await act(async () => {
          await vi.advanceTimersByTimeAsync(0);
        });
        expect(mockedListDocuments).toHaveBeenCalledTimes(1);

        await act(async () => {
          await vi.advanceTimersByTimeAsync(2_000);
        });
        expect(mockedListDocuments).toHaveBeenCalledTimes(2);

        await act(async () => {
          await vi.advanceTimersByTimeAsync(2_000);
        });
        expect(mockedListDocuments).toHaveBeenCalledTimes(3);

        // The third response is "ready" -- polling should stop, so further
        // time advancement must not trigger a fourth call.
        await act(async () => {
          await vi.advanceTimersByTimeAsync(10_000);
        });
        expect(mockedListDocuments).toHaveBeenCalledTimes(3);
      } finally {
        vi.useRealTimers();
      }
    });

    it("stops polling once the component is unmounted, proving the interval doesn't leak", async () => {
      vi.useFakeTimers();
      try {
        mockedListDocuments.mockResolvedValue({
          documents: [makeDocument({ id: 1, status: "processing" })],
        });

        const { unmount } = renderUpload();
        await act(async () => {
          await vi.advanceTimersByTimeAsync(4_000);
        });
        const callsBeforeUnmount = mockedListDocuments.mock.calls.length;
        expect(callsBeforeUnmount).toBeGreaterThan(0);

        unmount();

        await act(async () => {
          await vi.advanceTimersByTimeAsync(20_000);
        });

        expect(mockedListDocuments).toHaveBeenCalledTimes(callsBeforeUnmount);
      } finally {
        vi.useRealTimers();
      }
    });
  });
});
