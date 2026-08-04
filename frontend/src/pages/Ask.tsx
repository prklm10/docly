import { useId, useState } from "react";
import type { FormEvent } from "react";
import { Link } from "react-router-dom";
import { askQuestion } from "../api/client";
import { AlertCircleIcon, ChatIcon, CheckCircleIcon, SendIcon } from "../components/Icons";
import { useToast } from "../components/Toast";

type TurnStatus = "pending" | "done" | "error";

/** One question and its (eventually arriving) answer. Each turn tracks its
 * own status so several questions can be in flight at once without one
 * request's result clobbering another's. */
interface ConversationTurn {
  id: number;
  question: string;
  status: TurnStatus;
  answer?: string;
  found?: boolean;
  citations?: number[];
  errorMessage?: string;
}

let nextTurnId = 0;

export default function Ask() {
  const { showToast } = useToast();
  const [question, setQuestion] = useState("");
  const [conversation, setConversation] = useState<ConversationTurn[]>([]);
  const inputId = useId();

  async function handleSubmit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const trimmed = question.trim();
    if (!trimmed) return;

    const id = nextTurnId++;
    setConversation((prev) => [...prev, { id, question: trimmed, status: "pending" }]);
    setQuestion("");

    try {
      const response = await askQuestion(trimmed);
      setConversation((prev) =>
        prev.map((turn) =>
          turn.id === id
            ? {
                ...turn,
                status: "done",
                answer: response.answer,
                found: response.found,
                citations: response.citations,
              }
            : turn,
        ),
      );
    } catch (err) {
      const message = err instanceof Error ? err.message : "Failed to get an answer";
      setConversation((prev) =>
        prev.map((turn) => (turn.id === id ? { ...turn, status: "error", errorMessage: message } : turn)),
      );
      showToast(message, "error");
    }
  }

  return (
    <div>
      <div className="page-intro">
        <h1>Ask a question</h1>
        <p>Ask in plain language and get an answer grounded in your uploaded documents.</p>
      </div>

      <form onSubmit={handleSubmit} className="ask-form">
        <label htmlFor={inputId} style={{ position: "absolute", width: 1, height: 1, overflow: "hidden", clip: "rect(0 0 0 0)" }}>
          Question
        </label>
        <input
          id={inputId}
          value={question}
          onChange={(e) => setQuestion(e.target.value)}
          placeholder="e.g. What was the total on the Acme invoice?"
          autoComplete="off"
        />
        <button type="submit" className="btn-primary" disabled={!question.trim()} aria-label="Ask">
          <SendIcon size={18} />
        </button>
      </form>

      {conversation.length === 0 ? (
        <div className="empty-state">
          <ChatIcon size={32} className="empty-state-icon" />
          <p>Ask anything about your uploaded documents.</p>
        </div>
      ) : (
        <div className="conversation">
          {conversation.map((turn) => (
            <div className="qa-turn" key={turn.id}>
              <div className="qa-question">{turn.question}</div>

              <div className="qa-answer">
                {turn.status === "pending" && (
                  <div className="pipeline">
                    <div className="pipeline-spinner" />
                    <p className="pipeline-label" role="status">
                      Thinking…
                    </p>
                  </div>
                )}

                {turn.status === "error" && (
                  <div className="panel error-box fade-in">
                    <p>{turn.errorMessage}</p>
                  </div>
                )}

                {turn.status === "done" && turn.found && (
                  <div className="panel answer-box fade-in">
                    <p style={{ display: "flex", alignItems: "flex-start", gap: "0.5rem", marginBottom: 0 }}>
                      <CheckCircleIcon size={18} style={{ flexShrink: 0, marginTop: "0.15rem" }} />
                      <span>{turn.answer}</span>
                    </p>
                    {turn.citations && turn.citations.length > 0 && (
                      <ul className="citation-list">
                        {turn.citations.map((docId) => (
                          <li key={docId}>
                            <Link to={`/documents/${docId}`}>Document #{docId}</Link>
                          </li>
                        ))}
                      </ul>
                    )}
                  </div>
                )}

                {turn.status === "done" && !turn.found && (
                  <div className="panel no-answer-box fade-in">
                    <p style={{ display: "flex", alignItems: "flex-start", gap: "0.5rem", marginBottom: 0 }}>
                      <AlertCircleIcon size={18} style={{ flexShrink: 0, marginTop: "0.15rem" }} />
                      <span>{turn.answer || "No relevant information found in the uploaded documents."}</span>
                    </p>
                  </div>
                )}
              </div>
            </div>
          ))}
        </div>
      )}
    </div>
  );
}
