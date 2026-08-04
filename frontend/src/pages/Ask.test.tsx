import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { describe, it, expect, vi, beforeEach } from "vitest";
import Ask from "./Ask";
import * as apiClient from "../api/client";
import type { QueryResponse } from "../api/client";
import { ToastProvider } from "../components/Toast";

vi.mock("../api/client");

const mockedAskQuestion = vi.mocked(apiClient.askQuestion);

// Ask calls useToast() (see Toast.tsx) -- Layout.tsx normally mounts the
// provider, so tests that render Ask standalone need to supply one.
function renderAsk() {
  return render(
    <ToastProvider>
      <MemoryRouter>
        <Ask />
      </MemoryRouter>
    </ToastProvider>,
  );
}

async function submitQuestion(text: string) {
  const user = userEvent.setup();
  const input = screen.getByLabelText(/question/i);
  await user.clear(input);
  await user.type(input, text);
  await user.click(screen.getByRole("button", { name: /ask/i }));
}

describe("Ask page", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("shows an empty state before any question has been asked", () => {
    renderAsk();
    expect(screen.getByText(/ask anything about your uploaded documents/i)).toBeInTheDocument();
  });

  it("renders the question as a bubble and, once resolved, an answer with a clickable citation linking to the cited document", async () => {
    let resolveAsk!: (res: QueryResponse) => void;
    mockedAskQuestion.mockReturnValue(
      new Promise<QueryResponse>((resolve) => {
        resolveAsk = resolve;
      }),
    );

    renderAsk();
    await submitQuestion("What was the total on the Acme invoice?");

    // The question itself is rendered as its own bubble.
    expect(screen.getByText("What was the total on the Acme invoice?")).toBeInTheDocument();

    // Loading state is distinct and visible while waiting.
    expect(await screen.findByRole("status")).toHaveTextContent(/thinking/i);

    resolveAsk({
      answer: "The total on the Acme invoice was $100.00.",
      found: true,
      citations: [42],
    });

    expect(await screen.findByText(/the total on the acme invoice was \$100\.00/i)).toBeInTheDocument();
    const citationLink = screen.getByRole("link", { name: /document #42/i });
    expect(citationLink).toHaveAttribute("href", "/documents/42");

    // No longer showing the loading spinner once answered.
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
  });

  it("shows the explicit 'no relevant information' message for found: false, distinct from loading and a normal answer", async () => {
    mockedAskQuestion.mockResolvedValue({
      answer: "No relevant documents were found for this question.",
      found: false,
    });

    renderAsk();
    await submitQuestion("What is the capital of France?");

    expect(
      await screen.findByText(/no relevant documents were found for this question/i),
    ).toBeInTheDocument();
    // Not stuck showing the loading spinner.
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
    // No citation links rendered for a no-match response.
    expect(screen.queryByRole("link", { name: /document #/i })).not.toBeInTheDocument();
  });

  it("shows a distinct error panel when the API call itself fails", async () => {
    mockedAskQuestion.mockRejectedValue(new Error("Network error"));

    renderAsk();
    await submitQuestion("What was the total on the Acme invoice?");

    // The same message also fires as a toast (see Ask.tsx), so scope the
    // query to the inline panel to avoid ambiguously matching both.
    await waitFor(() => expect(document.querySelector(".qa-answer .error-box")).not.toBeNull());
    const panel = document.querySelector(".qa-answer .error-box") as HTMLElement;
    expect(within(panel).getByText("Network error")).toBeInTheDocument();
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
  });

  it("preserves conversation history: asking a second question appends a new turn without removing the first", async () => {
    mockedAskQuestion.mockResolvedValueOnce({
      answer: "The total on the Acme invoice was $100.00.",
      found: true,
      citations: [42],
    });

    renderAsk();
    await submitQuestion("What was the total on the Acme invoice?");
    expect(await screen.findByText(/the total on the acme invoice was \$100\.00/i)).toBeInTheDocument();

    mockedAskQuestion.mockResolvedValueOnce({
      answer: "No relevant documents were found for this question.",
      found: false,
    });

    await submitQuestion("What is the capital of France?");
    expect(
      await screen.findByText(/no relevant documents were found for this question/i),
    ).toBeInTheDocument();

    // Both questions and both answers remain visible in the history.
    expect(screen.getByText("What was the total on the Acme invoice?")).toBeInTheDocument();
    expect(screen.getByText("What is the capital of France?")).toBeInTheDocument();
    expect(screen.getByText(/the total on the acme invoice was \$100\.00/i)).toBeInTheDocument();
    expect(screen.getByText(/no relevant documents were found for this question/i)).toBeInTheDocument();
    expect(mockedAskQuestion).toHaveBeenCalledTimes(2);
  });
});
