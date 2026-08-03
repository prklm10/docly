package extraction

// FieldExtractionSchemaName is the name passed to OpenAI's json_schema
// response_format, identifying this schema in API requests (and echoed back
// in responses).
const FieldExtractionSchemaName = "document_field_extraction"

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

// fieldExtractionJSONSchema is the JSON Schema passed to OpenAI's Structured
// Outputs (response_format: json_schema, strict: true) to constrain the
// model's output.
//
// Deviation from a literal "object with additionalProperties: string" map
// schema: OpenAI's strict Structured Outputs mode requires a fully closed
// schema (every property declared up front, additionalProperties: false) to
// get its near-100% schema-compliance guarantee — the reason the plan chose
// strict Structured Outputs over plain JSON-mode prompting in the first
// place (see plan's Context & Research: "LLM structured extraction"). Truly
// open-ended object keys are not expressible under strict:true. To keep the
// flat, document-agnostic key-value semantics the plan asks for (infer
// whatever fields are present, no fixed per-document-type schema) while
// staying strict-mode-compliant, this schema asks for an array of
// {key, value} string pairs instead of an open object — arrays of a fixed
// item shape ARE expressible in a closed strict schema. extractionPayload
// below carries that wire shape, and toFields flattens it into the
// map[string]string the rest of the system (JSONB fields column, PATCH
// endpoint, downstream table/filter/Q&A reads) works with.
var fieldExtractionJSONSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"fields": map[string]any{
			"type":        "array",
			"description": "Every distinct field found in the document, as a flat list of key/value pairs. Return an empty array if the document has no extractable fields.",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"key":   map[string]any{"type": "string"},
					"value": map[string]any{"type": "string"},
				},
				"required":             []string{"key", "value"},
				"additionalProperties": false,
			},
		},
	},
	"required":             []string{"fields"},
	"additionalProperties": false,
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
