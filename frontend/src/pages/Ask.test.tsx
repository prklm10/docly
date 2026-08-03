import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { describe, it, expect, vi, beforeEach } from "vitest";
import Ask from "./Ask";
import * as apiClient from "../api/client";
import type { QueryResponse } from "../api/client";

vi.mock("../api/client");

const mockedAskQuestion = vi.mocked(apiClient.askQuestion);

function renderAsk() {
  return render(
    <MemoryRouter>
      <Ask />
    </MemoryRouter>,
  );
}

async function askQuestion(text: string) {
  const user = userEvent.setup();
  await user.type(screen.getByLabelText(/question/i), text);
  await user.click(screen.getByRole("button", { name: /^ask$/i }));
}

describe("Ask page", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("renders an answer with a clickable citation linking to the cited document's Review view", async () => {
    let resolveAsk!: (res: QueryResponse) => void;
    mockedAskQuestion.mockReturnValue(
      new Promise<QueryResponse>((resolve) => {
        resolveAsk = resolve;
      }),
    );

    renderAsk();
    await askQuestion("What was the total on the Acme invoice?");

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
    await askQuestion("What is the capital of France?");

    expect(
      await screen.findByText(/no relevant documents were found for this question/i),
    ).toBeInTheDocument();
    // Not stuck showing the loading spinner.
    expect(screen.queryByRole("status")).not.toBeInTheDocument();
    // No citation links rendered for a no-match response.
    expect(screen.queryByRole("link", { name: /document #/i })).not.toBeInTheDocument();
  });
});
