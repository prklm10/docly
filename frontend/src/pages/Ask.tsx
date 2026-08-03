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
      <div className="page-intro">
        <h1>Ask a question</h1>
        <p>Ask in plain language and get an answer grounded in your uploaded documents.</p>
      </div>

      <div className="field-row">
        <label htmlFor="question">Question</label>
      </div>
      <form onSubmit={handleSubmit} className="ask-form">
        <input
          id="question"
          value={question}
          onChange={(e) => setQuestion(e.target.value)}
          placeholder="e.g. What was the total on the Acme invoice?"
        />
        <button type="submit" className="btn-primary" disabled={!question.trim() || phase === "asking"}>
          {phase === "asking" ? "Asking…" : "Ask"}
        </button>
      </form>

      {phase === "asking" && (
        <div className="pipeline">
          <div className="pipeline-track" />
          <p className="pipeline-label" role="status">
            Thinking…
          </p>
        </div>
      )}

      {phase === "ask-error" && (
        <div className="panel error-box">
          <p>{askError}</p>
        </div>
      )}

      {phase === "answered" && result && result.found && (
        <div className="panel answer-box fade-in">
          <p>{result.answer}</p>
          {result.citations && result.citations.length > 0 && (
            <div>
              <strong>Sources</strong>
              <ul className="citation-list">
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
        <div className="panel no-answer-box fade-in">
          <p>{result.answer || "No relevant information found in the uploaded documents."}</p>
        </div>
      )}
    </div>
  );
}
