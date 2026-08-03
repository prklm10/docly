package extraction

// extractionSystemPrompt instructs the model to extract whatever fields are
// actually present in the document, rather than forcing a fixed business
// schema (invoice vs. contract vs. resume, etc.) — per the plan, this system
// is document-agnostic: "infer whatever fields are present as a flat map of
// string keys to string values."
const extractionSystemPrompt = `You are a document field extraction assistant.
Given the raw text of a document, extract every distinct field present in it
(for example: invoice numbers, dates, amounts, names, addresses, reference
codes) as a flat list of key/value string pairs.

Rules:
- Only extract fields that are actually present in the text. Do not invent,
  guess, or hallucinate values.
- Use short, human-readable, snake_case keys (e.g. "invoice_number",
  "total_amount", "due_date").
- Every value must be a plain string, even if the source value looks
  numeric or date-like (e.g. "42.00", "2024-01-15").
- If the document is blank, unintelligible, or has no extractable fields,
  return an empty fields array. An empty result is a valid, successful
  extraction — not an error.`

// fieldExtractionJSONSchema is the Gemini responseSchema passed via
// generationConfig.responseSchema (with responseMimeType: application/json)
// to constrain the model's output.
//
// Note on "type" casing: Gemini's Schema object uses an uppercase Type enum
// (STRING, OBJECT, ARRAY, ...) rather than lowercase JSON-Schema-style type
// strings — this was confirmed against the current generateContent API
// reference and its documented curl examples before writing this schema.
//
// Deviation from a literal "object with free-form string values" map schema:
// this shape (an array of {key, value} pairs) was originally chosen because
// OpenAI's strict Structured Outputs mode required a fully closed schema
// (every property declared up front, additionalProperties: false) and
// couldn't express a truly open-ended object. Gemini's structured output is
// more lenient — it doesn't require additionalProperties:false and won't
// hard-reject schema keywords it doesn't support, it just ignores them — but
// the array-of-pairs shape is kept anyway: it still cleanly expresses the
// flat, document-agnostic key-value semantics the plan asks for (infer
// whatever fields are present, no fixed per-document-type schema), and it
// keeps this schema portable across both providers. extractionPayload below
// carries that wire shape, and toFields flattens it into the
// map[string]string the rest of the system (JSONB fields column, PATCH
// endpoint, downstream table/filter/Q&A reads) works with.
var fieldExtractionJSONSchema = map[string]any{
	"type": "OBJECT",
	"properties": map[string]any{
		"fields": map[string]any{
			"type":        "ARRAY",
			"description": "Every distinct field found in the document, as a flat list of key/value pairs. Return an empty array if the document has no extractable fields.",
			"items": map[string]any{
				"type": "OBJECT",
				"properties": map[string]any{
					"key":   map[string]any{"type": "STRING"},
					"value": map[string]any{"type": "STRING"},
				},
				"required": []string{"key", "value"},
			},
		},
	},
	"required": []string{"fields"},
}

// fieldEntry is a single key/value pair in the model's structured output
// wire format (see fieldExtractionJSONSchema above).
type fieldEntry struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// extractionPayload is the shape of the JSON the model returns inside
// message.content when the structured-output call succeeds.
type extractionPayload struct {
	Fields []fieldEntry `json:"fields"`
}

// toFields flattens the wire-format field list into the flat
// map[string]string the rest of the system operates on. Always returns a
// non-nil map (even for a zero-length input), so an empty extraction
// persists as an empty JSON object rather than JSON null.
//
// If the model returns duplicate keys (which the schema does not forbid),
// the last occurrence wins — the same "last write wins" semantics as
// assigning into a Go map literal.
func (p extractionPayload) toFields() map[string]string {
	fields := make(map[string]string, len(p.Fields))
	for _, entry := range p.Fields {
		fields[entry.Key] = entry.Value
	}
	return fields
}
