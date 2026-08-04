import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { describe, it, expect, vi, beforeEach } from "vitest";
import Table from "./Table";
import * as apiClient from "../api/client";
import type { Document } from "../api/client";

vi.mock("../api/client");

const mockedListDocuments = vi.mocked(apiClient.listDocuments);

function renderTable() {
  return render(
    <MemoryRouter>
      <Table />
    </MemoryRouter>,
  );
}

function makeDocument(overrides: Partial<Document> = {}): Document {
  return {
    id: 1,
    filename: "invoice.pdf",
    status: "ready",
    fields: { vendor: "Acme Corp", total: "$100.00" },
    created_at: new Date().toISOString(),
    ...overrides,
  };
}

describe("Table page", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("lists uploaded documents and narrows the list when filtering", async () => {
    const allDocs = [
      makeDocument({ id: 1, filename: "invoice-1.pdf", fields: { vendor: "Acme Corp Inc.", total: "$100.00" } }),
      makeDocument({ id: 2, filename: "invoice-2.pdf", fields: { vendor: "Other Co", total: "$50.00" } }),
    ];
    const filteredDocs = [allDocs[0]];

    mockedListDocuments.mockImplementation((params) => {
      if (params?.field === "vendor" && params?.value === "Acme Corp Inc.") {
        return Promise.resolve({ documents: filteredDocs });
      }
      return Promise.resolve({ documents: allDocs });
    });

    renderTable();

    // The table no longer renders one column per extracted field (that
    // exploded into a sparse grid across documents with different field
    // sets) -- it shows filename/status/a field count, so assertions key
    // off filenames rather than field values.
    expect(await screen.findByText("invoice-1.pdf")).toBeInTheDocument();
    expect(screen.getByText("invoice-2.pdf")).toBeInTheDocument();

    // Row links to the per-document Review view.
    const rows = screen.getAllByRole("row");
    expect(rows.length).toBeGreaterThan(1);
    const links = screen.getAllByRole("link");
    expect(links.some((link) => link.getAttribute("href") === "/documents/1")).toBe(true);
    expect(links.some((link) => link.getAttribute("href") === "/documents/2")).toBe(true);

    const user = userEvent.setup();
    await user.selectOptions(screen.getByLabelText(/field/i), "vendor");
    await user.type(screen.getByLabelText(/value/i), "Acme Corp Inc.");
    await user.click(screen.getByRole("button", { name: /^filter$/i }));

    await waitFor(() =>
      expect(mockedListDocuments).toHaveBeenCalledWith(
        expect.objectContaining({ field: "vendor", value: "Acme Corp Inc." }),
      ),
    );

    await waitFor(() => expect(screen.queryByText("invoice-2.pdf")).not.toBeInTheDocument());
    expect(screen.getByText("invoice-1.pdf")).toBeInTheDocument();
  });

  it("shows the upload-prompt empty state with zero documents", async () => {
    mockedListDocuments.mockResolvedValue({ documents: [] });

    renderTable();

    expect(await screen.findByText(/no documents yet/i)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /upload one to get started/i })).toHaveAttribute(
      "href",
      "/",
    );
  });

  it("shows a distinct no-matches state when a filter matches nothing", async () => {
    const allDocs = [makeDocument({ id: 1 })];

    mockedListDocuments.mockImplementation((params) => {
      if (params?.field === "vendor" && params?.value === "Nonexistent") {
        return Promise.resolve({ documents: [] });
      }
      return Promise.resolve({ documents: allDocs });
    });

    renderTable();
    await screen.findByText("invoice.pdf");

    const user = userEvent.setup();
    await user.selectOptions(screen.getByLabelText(/field/i), "vendor");
    await user.type(screen.getByLabelText(/value/i), "Nonexistent");
    await user.click(screen.getByRole("button", { name: /^filter$/i }));

    expect(await screen.findByText(/no documents match that filter/i)).toBeInTheDocument();
    // Distinct copy from the zero-documents empty state.
    expect(screen.queryByText(/no documents yet/i)).not.toBeInTheDocument();
  });

  it("shows a field count linking to the document instead of one column per extracted field", async () => {
    mockedListDocuments.mockResolvedValue({
      documents: [
        makeDocument({ id: 1, fields: { vendor: "Acme Corp", total: "$100.00" } }),
        makeDocument({ id: 2, filename: "empty.pdf", fields: {} }),
      ],
    });

    renderTable();

    const countLink = await screen.findByRole("link", { name: /2 extracted/i });
    expect(countLink).toHaveAttribute("href", "/documents/1");

    // A document with no extracted fields shows a placeholder, not a link.
    expect(screen.queryByRole("link", { name: /0 extracted/i })).not.toBeInTheDocument();

    // Field values themselves are not rendered as table columns.
    expect(screen.queryByText("Acme Corp")).not.toBeInTheDocument();
    expect(screen.queryByText("$100.00")).not.toBeInTheDocument();
  });

  it("includes failed documents with their error state visible, not excluded", async () => {
    mockedListDocuments.mockResolvedValue({
      documents: [
        makeDocument({
          id: 3,
          filename: "bad.pdf",
          status: "failed",
          error_message: "Could not parse PDF",
          fields: {},
        }),
      ],
    });

    renderTable();

    expect(await screen.findByText("bad.pdf")).toBeInTheDocument();
    expect(screen.getByText(/failed/i)).toBeInTheDocument();
    expect(screen.getByText("Could not parse PDF")).toBeInTheDocument();
  });
});
