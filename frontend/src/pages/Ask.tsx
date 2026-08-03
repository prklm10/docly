import { useState } from "react";
import type { FormEvent } from "react";
import { Link } from "react-router-dom";
import { askQuestion } from "../api/client";
import type { QueryResponse } from "../api/client";

type Phase = "idle" | "asking" | "answered" | "ask-error";

export default function Ask() {
  const [question, setQuestion] = useState("");
  const [phase, setPhase] = useState<Phase>("idle");
  const [result, setResult] = useState<QueryResponse | null>(null);
  const [askError, setAskError] = useState<string | null>(null);

  async function handleSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (!question.trim()) return;

    setPhase("asking");
    setAskError(null);
    setResult(null);

    try {
      const response = await askQuestion(question);
      setResult(response);
      setPhase("answered");
    } catch (err) {
      setPhase("ask-error");
      setAskError(err instanceof Error ? err.message : "Failed to get an answer");
    }
  }

  return (
    <div>
      <h1>Ask a question</h1>
      <form onSubmit={handleSubmit}>
        <div className="field-row">
          <label htmlFor="question">Question</label>
          <input
            id="question"
            value={question}
            onChange={(e) => setQuestion(e.target.value)}
            placeholder="e.g. What was the total on the Acme invoice?"
          />
        </div>
        <button type="submit" disabled={!question.trim() || phase === "asking"}>
          {phase === "asking" ? "Asking…" : "Ask"}
        </button>
      </form>

      {phase === "asking" && <p role="status">Thinking…</p>}

      {phase === "ask-error" && (
        <div className="error-box">
          <p>{askError}</p>
        </div>
      )}

      {phase === "answered" && result && result.found && (
        <div className="answer-box">
          <p>{result.answer}</p>
          {result.citations && result.citations.length > 0 && (
            <div>
              <strong>Sources:</strong>
              <ul>
                {result.citations.map((docId) => (
                  <li key={docId}>
                    <Link to={`/documents/${docId}`}>Document #{docId}</Link>
                  </li>
                ))}
              </ul>
            </div>
          )}
        </div>
      )}

      {phase === "answered" && result && !result.found && (
        <div className="no-answer-box">
          <p>{result.answer || "No relevant information found in the uploaded documents."}</p>
        </div>
      )}
    </div>
  );
}
