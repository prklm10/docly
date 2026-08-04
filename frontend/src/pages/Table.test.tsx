import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { describe, it, expect, vi, beforeEach } from "vitest";
import Table from "./Table";
import * as apiClient from "../api/client";
import type { Document } from "../api/client";
import { ToastProvider } from "../components/Toast";

vi.mock("../api/client");

const mockedListDocuments = vi.mocked(apiClient.listDocuments);

// Documents (Table.tsx) calls useToast() (see Toast.tsx) -- Layout.tsx
// normally mounts the provider, so tests rendering it standalone need one.
function renderTable() {
  return render(
    <ToastProvider>
      <MemoryRouter>
        <Table />
      </MemoryRouter>
    </ToastProvider>,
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

function findCardByHref(href: string) {
  const link = screen.getAllByRole("link").find((el) => el.getAttribute("href") === href);
  if (!link) throw new Error(`No card link found for href ${href}`);
  return link;
}

describe("Table page", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("lists uploaded documents as cards and narrows the list when filtering", async () => {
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

    // The grid no longer renders one column per extracted field (that
    // exploded into a sparse table across documents with different field
    // sets) -- each document is a card showing filename/status/a field
    // count, so assertions key off filenames rather than field values.
    expect(await screen.findByText("invoice-1.pdf")).toBeInTheDocument();
    expect(screen.getByText("invoice-2.pdf")).toBeInTheDocument();

    // Each card links to the per-document Review view.
    expect(findCardByHref("/documents/1")).toBeInTheDocument();
    expect(findCardByHref("/documents/2")).toBeInTheDocument();

    // The operator selector defaults to "Equals" -- left untouched here, so
    // this covers backward compatibility: submitting the filter form without
    // ever touching the operator must behave exactly like the pre-operator
    // exact-match-only filter (both in what's sent, and in the resulting
    // narrowed list).
    expect(screen.getByLabelText(/^operator$/i)).toHaveValue("eq");

    const user = userEvent.setup();
    await user.selectOptions(screen.getByLabelText(/^field$/i), "vendor");
    await user.type(screen.getByLabelText(/^value$/i), "Acme Corp Inc.");
    await user.click(screen.getByRole("button", { name: /^filter$/i }));

    await waitFor(() =>
      expect(mockedListDocuments).toHaveBeenCalledWith(
        expect.objectContaining({ field: "vendor", value: "Acme Corp Inc.", op: "eq" }),
      ),
    );

    await waitFor(() => expect(screen.queryByText("invoice-2.pdf")).not.toBeInTheDocument());
    expect(screen.getByText("invoice-1.pdf")).toBeInTheDocument();
  });

  it("passes the selected operator (e.g. contains) to listDocuments when submitting the filter form", async () => {
    const allDocs = [
      makeDocument({ id: 1, filename: "invoice-1.pdf", fields: { vendor: "Acme Corp Inc." } }),
      makeDocument({ id: 2, filename: "invoice-2.pdf", fields: { vendor: "Other Co" } }),
    ];
    const filteredDocs = [allDocs[0]];

    mockedListDocuments.mockImplementation((params) => {
      if (params?.field === "vendor" && params?.value === "Acme" && params?.op === "contains") {
        return Promise.resolve({ documents: filteredDocs });
      }
      return Promise.resolve({ documents: allDocs });
    });

    renderTable();
    await screen.findByText("invoice-1.pdf");

    const user = userEvent.setup();
    await user.selectOptions(screen.getByLabelText(/^field$/i), "vendor");
    await user.selectOptions(screen.getByLabelText(/^operator$/i), "Contains");
    await user.type(screen.getByLabelText(/^value$/i), "Acme");
    await user.click(screen.getByRole("button", { name: /^filter$/i }));

    await waitFor(() =>
      expect(mockedListDocuments).toHaveBeenCalledWith(
        expect.objectContaining({ field: "vendor", value: "Acme", op: "contains" }),
      ),
    );

    await waitFor(() => expect(screen.queryByText("invoice-2.pdf")).not.toBeInTheDocument());
    expect(screen.getByText("invoice-1.pdf")).toBeInTheDocument();

    // The matched field's value is the "result" of the search -- it should
    // be surfaced on the card, not just the filename, mirroring how
    // Ask.tsx leads with its answer rather than the raw excerpts. Scoped to
    // the result highlight itself since "vendor" also appears as a <select>
    // option in the filter form above.
    const resultBox = document.querySelector(".doc-card-result")!;
    expect(within(resultBox as HTMLElement).getByText("vendor")).toBeInTheDocument();
    expect(within(resultBox as HTMLElement).getByText("Acme Corp Inc.")).toBeInTheDocument();
  });

  it("does not show a result highlight when browsing unfiltered", async () => {
    mockedListDocuments.mockResolvedValue({
      documents: [makeDocument({ id: 1, fields: { vendor: "Acme Corp" } })],
    });

    renderTable();
    await screen.findByText("invoice.pdf");

    expect(screen.queryByText("Acme Corp")).not.toBeInTheDocument();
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
    await user.selectOptions(screen.getByLabelText(/^field$/i), "vendor");
    await user.type(screen.getByLabelText(/^value$/i), "Nonexistent");
    await user.click(screen.getByRole("button", { name: /^filter$/i }));

    expect(await screen.findByText(/no documents match that filter/i)).toBeInTheDocument();
    // Distinct copy from the zero-documents empty state.
    expect(screen.queryByText(/no documents yet/i)).not.toBeInTheDocument();
  });

  it("shows a field count in the card footer instead of one column per extracted field", async () => {
    mockedListDocuments.mockResolvedValue({
      documents: [
        makeDocument({ id: 1, fields: { vendor: "Acme Corp", total: "$100.00" } }),
        makeDocument({ id: 2, filename: "empty.pdf", fields: {} }),
      ],
    });

    renderTable();

    const cardWithFields = await screen.findByText("invoice.pdf").then((el) => el.closest("a")!);
    expect(within(cardWithFields).getByText("2 fields")).toBeInTheDocument();

    // A document with no extracted fields shows a placeholder, not a count.
    const cardWithoutFields = screen.getByText("empty.pdf").closest("a")!;
    expect(within(cardWithoutFields).getByText("No fields yet")).toBeInTheDocument();
    expect(within(cardWithoutFields).queryByText(/^0 fields$/)).not.toBeInTheDocument();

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

  it("sorts by selecting a dropdown option, using the same query-param contract as the old column-header clicks", async () => {
    mockedListDocuments.mockResolvedValue({
      documents: [makeDocument({ id: 1 })],
    });

    renderTable();
    await screen.findByText("invoice.pdf");

    // Initial load uses the default "Newest first" (-created_at) sort.
    expect(mockedListDocuments).toHaveBeenCalledWith(expect.objectContaining({ sort: "-created_at" }));

    const user = userEvent.setup();
    const sortSelect = screen.getByLabelText(/sort by/i);

    await user.selectOptions(sortSelect, "Oldest first");
    await waitFor(() =>
      expect(mockedListDocuments).toHaveBeenLastCalledWith(expect.objectContaining({ sort: "created_at" })),
    );

    await user.selectOptions(sortSelect, "Filename A–Z");
    await waitFor(() =>
      expect(mockedListDocuments).toHaveBeenLastCalledWith(expect.objectContaining({ sort: "filename" })),
    );

    await user.selectOptions(sortSelect, "Status");
    await waitFor(() =>
      expect(mockedListDocuments).toHaveBeenLastCalledWith(expect.objectContaining({ sort: "status" })),
    );

    await user.selectOptions(sortSelect, "Newest first");
    await waitFor(() =>
      expect(mockedListDocuments).toHaveBeenLastCalledWith(expect.objectContaining({ sort: "-created_at" })),
    );
  });
});
