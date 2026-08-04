import { render, screen, waitFor, act, fireEvent } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Routes, Route } from "react-router-dom";
import { describe, it, expect, vi, beforeEach } from "vitest";
import Review from "./Review";
import { ToastProvider } from "../components/Toast";
import * as apiClient from "../api/client";
import type { DocumentFields, Document } from "../api/client";

vi.mock("../api/client");

const mockedGetDocumentFields = vi.mocked(apiClient.getDocumentFields);
const mockedUpdateDocumentFields = vi.mocked(apiClient.updateDocumentFields);
const mockedRetryDocument = vi.mocked(apiClient.retryDocument);

// Review calls useToast() for save feedback, which throws outside a
// ToastProvider (see Toast.tsx) -- Layout.tsx normally mounts the provider
// once for the whole app, but Review is tested standalone here, so the
// render helper wraps it the same way Layout does.
function renderReview(id = "1") {
  return render(
    <ToastProvider>
      <MemoryRouter initialEntries={[`/documents/${id}`]}>
        <Routes>
          <Route path="/documents/:id" element={<Review />} />
        </Routes>
      </MemoryRouter>
    </ToastProvider>,
  );
}

function makeFields(overrides: Partial<DocumentFields> = {}): DocumentFields {
  return {
    document_id: 1,
    status: "ready",
    fields: { vendor: "Acme Corp", total: "$100.00" },
    ...overrides,
  };
}

function makeDocument(overrides: Partial<Document> = {}): Document {
  return {
    id: 1,
    filename: "invoice.pdf",
    status: "ready",
    fields: {},
    created_at: new Date().toISOString(),
    ...overrides,
  };
}

describe("Review page", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("shows the failed extraction with its error message, not blank, and no editable fields", async () => {
    mockedGetDocumentFields.mockResolvedValue(
      makeFields({ status: "failed", error_message: "LLM call timed out", fields: {} }),
    );

    renderReview();

    expect(await screen.findByText("LLM call timed out")).toBeInTheDocument();
    expect(screen.queryByRole("textbox")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /^retry$/i })).toBeInTheDocument();
  });

  it("retrying a failed document triggers the retry call", async () => {
    mockedGetDocumentFields.mockResolvedValue(
      makeFields({ status: "failed", error_message: "boom", fields: {} }),
    );
    mockedRetryDocument.mockResolvedValue(
      makeDocument({ status: "ready", fields: { vendor: "Acme" } }),
    );

    renderReview();
    const retryButton = await screen.findByRole("button", { name: /^retry$/i });

    const user = userEvent.setup();
    await user.click(retryButton);

    await waitFor(() => expect(mockedRetryDocument).toHaveBeenCalledWith(1));
    await waitFor(() => expect(screen.getByLabelText("vendor")).toBeInTheDocument());
  });

  it("editing a field and saving calls PATCH with the correction", async () => {
    mockedGetDocumentFields.mockResolvedValue(makeFields());
    mockedUpdateDocumentFields.mockResolvedValue(
      makeFields({ fields: { vendor: "Acme Corp Inc.", total: "$100.00" } }),
    );

    renderReview();

    const vendorInput = await screen.findByLabelText("vendor");
    const user = userEvent.setup();
    await user.clear(vendorInput);
    await user.type(vendorInput, "Acme Corp Inc.");

    await user.click(screen.getByRole("button", { name: /^save$/i }));

    await waitFor(() =>
      expect(mockedUpdateDocumentFields).toHaveBeenCalledWith(1, {
        vendor: "Acme Corp Inc.",
        total: "$100.00",
      }),
    );
    expect(await screen.findByText("Changes saved")).toBeInTheDocument();
  });

  it("shows an error toast when saving fails, without losing the button's own error state", async () => {
    mockedGetDocumentFields.mockResolvedValue(makeFields());
    mockedUpdateDocumentFields.mockRejectedValue(new Error("Save failed: network error"));

    renderReview();

    const vendorInput = await screen.findByLabelText("vendor");
    const user = userEvent.setup();
    await user.clear(vendorInput);
    await user.type(vendorInput, "Acme Corp Inc.");

    const saveButton = screen.getByRole("button", { name: /^save$/i });
    await user.click(saveButton);

    await waitFor(() => expect(mockedUpdateDocumentFields).toHaveBeenCalled());
    // The message appears twice: once in the inline error panel (persistent
    // button-state feedback) and once in the toast (additive feedback).
    const matches = await screen.findAllByText("Save failed: network error");
    expect(matches.length).toBe(2);
    expect(saveButton).not.toBeDisabled();
  });

  it("shows a non-editable pending state for a processing document, with 'taking longer than expected' and a retry action once stuck", async () => {
    vi.useFakeTimers();
    try {
      mockedGetDocumentFields.mockResolvedValue(
        makeFields({ status: "processing", fields: {} }),
      );
      mockedRetryDocument.mockResolvedValue(makeDocument({ status: "ready", fields: {} }));

      renderReview();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });

      expect(screen.getByText(/still processing/i)).toBeInTheDocument();
      expect(screen.queryByRole("textbox")).not.toBeInTheDocument();
      expect(screen.queryByText(/taking longer than expected/i)).not.toBeInTheDocument();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(180_000);
      });

      expect(screen.getByText(/taking longer than expected/i)).toBeInTheDocument();
      const retryButton = screen.getByRole("button", { name: /^retry$/i });

      await act(async () => {
        fireEvent.click(retryButton);
        await vi.advanceTimersByTimeAsync(0);
      });

      expect(mockedRetryDocument).toHaveBeenCalledWith(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("polls GET /documents/{id}/fields and picks up the ready status once the backend finishes", async () => {
    vi.useFakeTimers();
    try {
      mockedGetDocumentFields
        .mockResolvedValueOnce(makeFields({ status: "processing", fields: {} }))
        .mockResolvedValueOnce(makeFields({ status: "processing", fields: {} }))
        .mockResolvedValueOnce(makeFields({ status: "processing", fields: {} }))
        .mockResolvedValueOnce(
          makeFields({ status: "ready", fields: { vendor: "Acme Corp" } }),
        );

      renderReview();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(screen.getByText(/still processing/i)).toBeInTheDocument();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(2_000);
      });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(2_000);
      });
      expect(screen.getByText(/still processing/i)).toBeInTheDocument();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(2_000);
      });

      expect(screen.getByLabelText("vendor")).toBeInTheDocument();
      expect(mockedGetDocumentFields).toHaveBeenCalledWith(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("stops polling once the component is unmounted, proving the interval doesn't leak", async () => {
    vi.useFakeTimers();
    try {
      mockedGetDocumentFields.mockResolvedValue(
        makeFields({ status: "processing", fields: {} }),
      );

      const { unmount } = renderReview();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });

      // Let a couple of poll ticks happen before unmounting.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(4_000);
      });
      const callsBeforeUnmount = mockedGetDocumentFields.mock.calls.length;
      expect(callsBeforeUnmount).toBeGreaterThan(0);

      unmount();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(20_000);
      });

      expect(mockedGetDocumentFields).toHaveBeenCalledTimes(callsBeforeUnmount);
    } finally {
      vi.useRealTimers();
    }
  });
});
