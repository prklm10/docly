import { render, screen, waitFor, act, fireEvent } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { describe, it, expect, vi, beforeEach } from "vitest";
import Upload from "./Upload";
import * as apiClient from "../api/client";
import type { Document } from "../api/client";

vi.mock("../api/client");

const mockedUploadDocument = vi.mocked(apiClient.uploadDocument);
const mockedRetryDocument = vi.mocked(apiClient.retryDocument);

function renderUpload() {
  return render(
    <MemoryRouter>
      <Upload />
    </MemoryRouter>,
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

describe("Upload page", () => {
  beforeEach(() => {
    vi.clearAllMocks();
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

  it("shows 'taking longer than expected' with a retry action for a document stuck in processing", async () => {
    vi.useFakeTimers();
    try {
      mockedUploadDocument.mockResolvedValue(makeDocument({ status: "processing" }));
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

      expect(screen.getByText(/still processing/i)).toBeInTheDocument();

      await act(async () => {
        await vi.advanceTimersByTimeAsync(15_000);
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
});
